// Package reconcile checks our books against the payment provider and repairs
// only what the provider has settled beyond doubt.
//
// A beneficiary transfer is sent by the outbox worker and normally settled by a
// webhook. Both can fail to finish the job: a webhook can be lost, the worker
// can run out of attempts, the provider can sit on a pending transfer. Until
// one of those is resolved the money stays in the in-flight account. The
// sweep asks the provider about every such line and then does exactly one of:
//
//   - the provider says successful or failed: settle the line (the same
//     idempotent path the webhook uses, so racing a webhook is safe);
//   - the provider says pending: leave it, and after StuckAfter raise an issue;
//   - the provider says the transfer was reversed (paid, then taken back): book
//     the reversal, which returns the money to the salary account (FR-27);
//   - the provider has no record and our send message has failed for good: the
//     money never left, so fail the line and return it to the salary account;
//   - anything else (no record but we believe we handed it over, a
//     contradiction): record an issue for a person. Never guess, never re-send.
//
// An answer the provider did not give clearly is never turned into "failed".
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/split"
)

// IssueKind names what needs a person.
type IssueKind string

const (
	IssueStuckPending       IssueKind = "transfer_stuck_pending"
	IssueUnknownToProvider  IssueKind = "unknown_to_provider"
	IssueConflictingOutcome IssueKind = "conflicting_outcome"
	// IssueReversedDisbursement is a REVERSED_DISBURSEMENT webhook that was
	// stored as ignored before reversals were handled. Nothing was booked for it.
	IssueReversedDisbursement IssueKind = "reversed_disbursement"
)

// Issue is one finding. Store.RecordIssue keeps one per (Kind, Reference).
type Issue struct {
	Kind      IssueKind
	Reference string
	LineID    string // empty when there is no line
	Detail    string
}

// MessageStatus is the state of the outbox message that sends a transfer.
// Empty means there is no such message.
type MessageStatus string

const (
	MessagePending   MessageStatus = "pending"
	MessageInFlight  MessageStatus = "in_flight"
	MessageCompleted MessageStatus = "completed"
	MessageFailed    MessageStatus = "failed"
)

// PendingLine is a beneficiary line still waiting for the provider's answer.
type PendingLine struct {
	LineID, ExecutionID, UserID string
	Reference                   string
	Amount                      money.Kobo
	// Age is how long ago the line was created, by the database's clock.
	Age     time.Duration
	Message MessageStatus
}

// Reversal is an ignored REVERSED_DISBURSEMENT webhook we have not yet reported.
type Reversal struct{ EventID, Reference string }

// Store is what the sweep reads and writes. Ages come from the database's
// clock so a host with a skewed clock cannot mis-time anything.
type Store interface {
	// StalePending lists pending beneficiary lines at least minAge old, in a
	// stable order, whose id is greater than afterID.
	StalePending(ctx context.Context, minAge time.Duration, afterID string, limit int) ([]PendingLine, error)
	UnreportedReversals(ctx context.Context, limit int) ([]Reversal, error)
	// RecordIssue is idempotent per (Kind, Reference).
	RecordIssue(ctx context.Context, i Issue) error
}

// Settler applies a provider's final answer (split.Service implements it).
type Settler interface {
	SettleTransfer(ctx context.Context, reference string, outcome split.Outcome) (split.Settlement, error)
}

// Reconciler runs sweeps. Zero values take the defaults noted.
type Reconciler struct {
	Store    Store
	Payments payment.Provider
	Settler  Settler

	// MinAge: lines younger than this are left to the worker and the webhook.
	// Default 5 minutes.
	MinAge time.Duration
	// StuckAfter: a transfer the provider still reports pending this long
	// after we created it is raised as an issue. Default 24 hours. (A sandbox
	// wallet with OTP on keeps every transfer pending until someone approves.)
	StuckAfter time.Duration
	// UnsentAfter: a line may be failed as "never sent" only once it is at
	// least this old, a wide margin over any in-flight request. Default 1 hour.
	UnsentAfter time.Duration
	// Batch is the page size when listing. Default 100.
	Batch int

	// OnSweep, if set, is called after each sweep of Run.
	OnSweep func(Report, error)
}

// Report counts what one sweep did.
type Report struct {
	Checked       int // lines asked about
	Confirmed     int // settled as successful
	Failed        int // settled as failed on the provider's word
	Reversed      int // settled as reversed on the provider's word
	FailedUnsent  int // settled as failed because the provider never had it
	StillPending  int // provider says pending
	Skipped       int // left alone (not our turn, or no clear answer)
	IssuesRaised  int
	Errors        int
	ReversalsSeen int
}

func (r *Reconciler) cfg() (minAge, stuck, unsent time.Duration, batch int) {
	minAge, stuck, unsent, batch = r.MinAge, r.StuckAfter, r.UnsentAfter, r.Batch
	if minAge == 0 {
		minAge = 5 * time.Minute
	}
	if stuck == 0 {
		stuck = 24 * time.Hour
	}
	if unsent == 0 {
		unsent = time.Hour
	}
	if batch <= 0 {
		batch = 100
	}
	return
}

// nilUUID sorts before every uuid: the start of a keyset scan.
const nilUUID = "00000000-0000-0000-0000-000000000000"

// Sweep checks every stale pending line once. It keeps going past a problem
// with one line and returns all of them together; the Report is always valid.
func (r *Reconciler) Sweep(ctx context.Context) (Report, error) {
	minAge, stuck, unsent, batch := r.cfg()
	var rep Report
	var errs []error
	fail := func(err error) { rep.Errors++; errs = append(errs, err) }

	// Reversal webhooks first: they are cheap and say nothing about a line.
	revs, err := r.Store.UnreportedReversals(ctx, batch)
	if err != nil {
		fail(fmt.Errorf("list reversals: %w", err))
	}
	for _, rv := range revs {
		rep.ReversalsSeen++
		if err := r.raise(ctx, &rep, Issue{
			Kind: IssueReversedDisbursement, Reference: rv.Reference,
			Detail: "REVERSED_DISBURSEMENT webhook was stored as ignored before reversals were handled; check that the books reflect it",
		}); err != nil {
			fail(err)
		}
	}

	after := nilUUID
	for {
		if err := ctx.Err(); err != nil {
			return rep, errors.Join(append(errs, err)...)
		}
		lines, err := r.Store.StalePending(ctx, minAge, after, batch)
		if err != nil {
			fail(fmt.Errorf("list pending lines: %w", err))
			break
		}
		for _, l := range lines {
			rep.Checked++
			if err := r.check(ctx, &rep, l, stuck, unsent); err != nil {
				fail(fmt.Errorf("line %s: %w", l.LineID, err))
			}
			after = l.LineID
		}
		if len(lines) < batch {
			break
		}
	}
	return rep, errors.Join(errs...)
}

func (r *Reconciler) raise(ctx context.Context, rep *Report, i Issue) error {
	if err := r.Store.RecordIssue(ctx, i); err != nil {
		return fmt.Errorf("record %s issue: %w", i.Kind, err)
	}
	rep.IssuesRaised++
	return nil
}

func (r *Reconciler) check(ctx context.Context, rep *Report, l PendingLine, stuck, unsent time.Duration) error {
	st, err := r.Payments.TransferStatus(ctx, l.Reference)
	switch {
	case err == nil:
		return r.apply(ctx, rep, l, st, stuck)

	case errors.Is(err, payment.ErrNotFound):
		return r.notFound(ctx, rep, l, unsent)

	case errors.Is(err, payment.ErrReversed):
		// Paid and taken back. For a pending line settlement books both steps.
		applied, err := r.settle(ctx, rep, l, split.OutcomeReversed)
		if applied {
			rep.Reversed++
		}
		return err

	default:
		// No clear answer (network, 5xx, unfamiliar reply): do nothing now,
		// ask again next sweep.
		rep.Skipped++
		return err
	}
}

func (r *Reconciler) apply(ctx context.Context, rep *Report, l PendingLine, st payment.TransferStatus, stuck time.Duration) error {
	switch st.State {
	case payment.StateSuccessful:
		applied, err := r.settle(ctx, rep, l, split.OutcomeConfirmed)
		if err != nil {
			return err
		}
		if applied {
			rep.Confirmed++
		}
	case payment.StateFailed:
		applied, err := r.settle(ctx, rep, l, split.OutcomeFailed)
		if err != nil {
			return err
		}
		if applied {
			rep.Failed++
		}
	case payment.StatePending:
		rep.StillPending++
		if l.Age >= stuck {
			return r.raise(ctx, rep, Issue{
				Kind: IssueStuckPending, Reference: l.Reference, LineID: l.LineID,
				Detail: fmt.Sprintf("provider still reports %q after %s; money remains in flight", st.Detail, l.Age.Round(time.Minute)),
			})
		}
	default:
		rep.Skipped++
		return fmt.Errorf("unsupported provider state %q", st.State)
	}
	return nil
}

// settle applies a provider's final answer and reports whether it did. A
// contradiction with a line that is already final is an issue for a person,
// not an error to retry (and not counted as settled). A webhook that got there
// first makes this a harmless no-op, also not counted.
func (r *Reconciler) settle(ctx context.Context, rep *Report, l PendingLine, o split.Outcome) (bool, error) {
	st, err := r.Settler.SettleTransfer(ctx, l.Reference, o)
	if errors.Is(err, split.ErrConflictingOutcome) {
		return false, r.raise(ctx, rep, Issue{
			Kind: IssueConflictingOutcome, Reference: l.Reference, LineID: l.LineID,
			Detail: fmt.Sprintf("provider says %s but the line is already final", o),
		})
	}
	return err == nil && st.Applied, err
}

// notFound decides what "the provider has no such transfer" means.
func (r *Reconciler) notFound(ctx context.Context, rep *Report, l PendingLine, unsent time.Duration) error {
	switch l.Message {
	case MessagePending, MessageInFlight:
		// The worker has not given up: it will send or retry. Not our turn.
		rep.Skipped++
		return nil

	case MessageFailed:
		// We gave up sending and the provider has nothing: the money never
		// left. Wait out a wide margin first so a slow in-flight request
		// cannot make us refund money that is about to go out.
		if l.Age < unsent {
			rep.Skipped++
			return nil
		}
		applied, err := r.settle(ctx, rep, l, split.OutcomeFailed)
		if applied {
			rep.FailedUnsent++
		}
		return err

	default: // completed, or no message at all
		return r.raise(ctx, rep, Issue{
			Kind: IssueUnknownToProvider, Reference: l.Reference, LineID: l.LineID,
			Detail: fmt.Sprintf("provider has no record, but the send message is %q; not retried or refunded automatically", string(l.Message)),
		})
	}
}

// Run sweeps every interval until ctx ends. The loop never stops on a failed
// sweep: it reports it through OnSweep and tries again.
func (r *Reconciler) Run(ctx context.Context, interval time.Duration) error {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		rep, err := r.Sweep(ctx)
		if r.OnSweep != nil {
			r.OnSweep(rep, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}
