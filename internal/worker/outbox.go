// Package worker drains the transactional outbox. A message is written in the
// same transaction as the business change that needs it, so a crash can lose
// neither the change nor the message. Delivery is at-least-once; handlers are
// written so doing the same message twice does the same thing once.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/split"
)

// ErrPermanent wraps an error that retrying cannot fix. The message is marked
// failed at once.
var ErrPermanent = errors.New("permanent failure")

// Message is one claimed outbox row.
type Message struct {
	ID      string
	Topic   string
	Key     string
	Payload []byte
	// Attempts counts claims including this one, so the first try is 1.
	Attempts int
}

// Queue is the claim side of the outbox. Claim must hand one message to one
// worker at a time, and may hand out a message again once its lease expires
// (a worker that crashed mid-send).
//
// Every time here is a length of time, never a clock reading: the queue's own
// clock (the database's now()) stamps leases, retries and completions, so a
// worker host with a skewed clock cannot make messages due early or late.
type Queue interface {
	Claim(ctx context.Context, topics []string, lease time.Duration) (Message, bool, error)
	Complete(ctx context.Context, id string) error
	// Retry makes the message due again after delay.
	Retry(ctx context.Context, id string, delay time.Duration, lastErr string) error
	Fail(ctx context.Context, id string, lastErr string) error
}

// Handler does the work of one message. Return nil when done, an error
// wrapping ErrPermanent to stop retrying, any other error to retry later.
type Handler func(ctx context.Context, m Message) error

// Worker claims messages and runs their handlers.
type Worker struct {
	Queue       Queue
	Handlers    map[string]Handler // by topic; only these topics are claimed
	Lease       time.Duration      // default 2m
	MaxAttempts int                // default 6
}

// Backoff is 30s doubling per attempt, capped at 15 minutes.
func Backoff(attempts int) time.Duration {
	d := 30 * time.Second
	for i := 1; i < attempts && d < 15*time.Minute; i++ {
		d *= 2
	}
	if d > 15*time.Minute {
		d = 15 * time.Minute
	}
	return d
}

func (w *Worker) topics() []string {
	t := make([]string, 0, len(w.Handlers))
	for k := range w.Handlers {
		t = append(t, k)
	}
	return t
}

// ProcessOne handles at most one message. It reports whether it found one.
func (w *Worker) ProcessOne(ctx context.Context) (bool, error) {
	lease, max := w.Lease, w.MaxAttempts
	if lease == 0 {
		lease = 2 * time.Minute
	}
	if max == 0 {
		max = 6
	}
	m, ok, err := w.Queue.Claim(ctx, w.topics(), lease)
	if err != nil || !ok {
		return false, err
	}
	herr := w.Handlers[m.Topic](ctx, m)
	switch {
	case herr == nil:
		return true, w.Queue.Complete(ctx, m.ID)
	case errors.Is(herr, ErrPermanent) || m.Attempts >= max:
		return true, w.Queue.Fail(ctx, m.ID, herr.Error())
	default:
		return true, w.Queue.Retry(ctx, m.ID, Backoff(m.Attempts), herr.Error())
	}
}

// Run polls until ctx ends, sleeping idle between empty polls.
func (w *Worker) Run(ctx context.Context, idle time.Duration) error {
	for {
		found, err := w.ProcessOne(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !found {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(idle):
			}
		}
	}
}

// ErrNoBeneficiary means the destination can no longer be resolved to bank
// details; the transfer cannot ever be sent.
var ErrNoBeneficiary = errors.New("beneficiary not found")

// BeneficiaryResolver turns a rule's destination into verified bank details.
// The beneficiaries table arrives in Phase 8.
type BeneficiaryResolver interface {
	Resolve(ctx context.Context, userID, destinationID string) (payment.Destination, error)
}

// Settler applies a provider's final answer (split.Service implements it).
type Settler interface {
	SettleTransfer(ctx context.Context, reference string, outcome split.Outcome) (split.Settlement, error)
}

// Notifier writes an in-app notification outside any other transaction.
type Notifier interface {
	Notify(ctx context.Context, n split.Notification) error
}

// TransferHandler sends one transfer.
//
// The rule that keeps money safe: a transfer whose first attempt may have
// reached the provider is never sent again blind. From the second attempt on,
// ask the provider what it knows about our reference first (reconcile before
// retry). The reference is deterministic, so even a lost answer cannot make
// the provider pay twice: a repeat is refused as a duplicate.
//
// Returning nil after a send means "handed to the provider". The line stays
// pending until the provider's final answer arrives by webhook (or a later
// status check) and settles it.
type TransferHandler struct {
	Payments      payment.Provider
	Beneficiaries BeneficiaryResolver
	Settler       Settler
	Notifier      Notifier
}

func (h *TransferHandler) Handle(ctx context.Context, m Message) error {
	var job split.TransferJob
	if err := json.Unmarshal(m.Payload, &job); err != nil {
		return fmt.Errorf("%w: bad transfer payload: %v", ErrPermanent, err)
	}
	if job.Reference == "" || job.Reference != split.TransferReference(job.LineKey) {
		return fmt.Errorf("%w: reference does not match line key", ErrPermanent)
	}

	if m.Attempts > 1 {
		st, err := h.Payments.TransferStatus(ctx, job.Reference)
		switch {
		case err == nil:
			return h.apply(ctx, job.Reference, st.State)
		case errors.Is(err, payment.ErrNotFound):
			// Definitely never sent: safe to send now.
		default:
			return err // unknown, so do not send; ask again later
		}
	}

	dest, err := h.Beneficiaries.Resolve(ctx, job.UserID, job.DestinationID)
	switch {
	case errors.Is(err, ErrNoBeneficiary):
		return h.settleFailed(ctx, job.Reference)
	case err != nil:
		return err
	}

	st, err := h.Payments.Transfer(ctx, payment.TransferRequest{
		Reference: job.Reference, Amount: money.Kobo(job.AmountKobo), Destination: dest, Narration: "PaySplit",
	})
	switch {
	case errors.Is(err, payment.ErrRejected):
		return h.settleFailed(ctx, job.Reference)
	case err != nil:
		// Outcome unknown. Tell the user once, then retry via the status check.
		if m.Attempts == 1 && h.Notifier != nil {
			_ = h.Notifier.Notify(ctx, split.Notification{
				UserID: job.UserID, Kind: split.NotifyTransferRetrying, Title: "Transfer delayed",
				Body:     fmt.Sprintf("A transfer of ₦%s is taking longer than expected. We are retrying.", money.FormatNaira(money.Kobo(job.AmountKobo))),
				Metadata: map[string]any{"execution_id": job.ExecutionID},
			})
		}
		return err
	}
	return h.apply(ctx, job.Reference, st.State)
}

func (h *TransferHandler) apply(ctx context.Context, ref string, st payment.State) error {
	switch st {
	case payment.StateSuccessful:
		return h.settle(ctx, ref, split.OutcomeConfirmed)
	case payment.StateFailed:
		return h.settleFailed(ctx, ref)
	default:
		return nil // pending: the final answer comes by webhook
	}
}

func (h *TransferHandler) settleFailed(ctx context.Context, ref string) error {
	return h.settle(ctx, ref, split.OutcomeFailed)
}

// settle retries database errors, but not answers that will never change: a
// line that contradicts the provider needs a human, not another attempt.
func (h *TransferHandler) settle(ctx context.Context, ref string, o split.Outcome) error {
	_, err := h.Settler.SettleTransfer(ctx, ref, o)
	if errors.Is(err, split.ErrConflictingOutcome) || errors.Is(err, split.ErrLineNotFound) {
		return fmt.Errorf("%w: %v", ErrPermanent, err)
	}
	return err
}
