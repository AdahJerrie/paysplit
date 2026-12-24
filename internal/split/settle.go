package split

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/ledger"
	"paysplit/internal/money"
)

// ErrConflictingOutcome means the provider's answer contradicts a final status
// we already hold (for example "failed" for a line already confirmed). Nothing
// is changed: the mismatch must be looked at, not overwritten.
var ErrConflictingOutcome = errors.New("provider outcome conflicts with the recorded final status")

// Outcome is a provider's final answer about one transfer.
type Outcome string

const (
	OutcomeConfirmed Outcome = "confirmed"
	OutcomeFailed    Outcome = "failed"
	// OutcomeReversed: the provider took back money it had paid (FR-27).
	OutcomeReversed Outcome = "reversed"
)

// Settlement reports what SettleTransfer did.
type Settlement struct {
	LineID string
	// Applied is false when the line was already settled the same way (a
	// duplicate webhook, or the worker and a webhook both reporting it).
	Applied         bool
	ExecutionStatus Status
}

// SettleTransfer applies a provider's final answer to the line with that
// transfer reference, in one transaction.
func (s *Service) SettleTransfer(ctx context.Context, reference string, outcome Outcome) (Settlement, error) {
	var out Settlement
	err := s.store.InTx(ctx, func(tx Tx) error {
		var err error
		out, err = s.SettleTransferIn(ctx, tx, reference, outcome)
		return err
	})
	return out, err
}

// SettleTransferIn is SettleTransfer inside a transaction the caller holds.
//
//   - confirmed: line pending -> successful; journal in-flight -> PSP clearing.
//   - failed: line pending -> failed; reversing journal in-flight -> salary;
//     the user is told in app and by email.
//   - reversed: the provider paid and then took the money back. A successful
//     line becomes reversed and a new journal returns the money (PSP clearing ->
//     salary). A line still pending is first confirmed in the same transaction
//     and then reversed, so a reversal that overtakes its success event ends in
//     the same books and history as the right order would. The user is told.
//
// In every case the execution status is re-derived while it is still pending
// (a final execution status never changes). Settlement is idempotent: the same
// answer twice changes nothing, and a late "confirmed" for a line that was
// already reversed is a no-op because the line did pass through successful.
func (s *Service) SettleTransferIn(ctx context.Context, tx Tx, reference string, outcome Outcome) (Settlement, error) {
	switch outcome {
	case OutcomeConfirmed, OutcomeFailed, OutcomeReversed:
	default:
		return Settlement{}, fmt.Errorf("unknown outcome %q", outcome)
	}

	line, err := tx.LineByTransferReference(ctx, reference)
	if err != nil {
		return Settlement{}, err
	}
	// Two lines of one execution can settle at once. Taking the execution's
	// lock serialises them, so the last one sees the other's result and can
	// close the execution. Read the line again once the lock is ours.
	exec, err := tx.LockExecution(ctx, line.ExecutionID)
	if err != nil {
		return Settlement{}, err
	}
	if line, err = tx.LineByTransferReference(ctx, reference); err != nil {
		return Settlement{}, err
	}

	// What does this answer mean for a line in its current state?
	var proceed bool
	switch outcome {
	case OutcomeConfirmed:
		switch line.Status {
		case LinePending:
			proceed = true
		case LineSuccessful, LineReversed: // already confirmed (and maybe reversed since)
		default:
			return Settlement{}, conflict(line, outcome)
		}
	case OutcomeFailed:
		switch line.Status {
		case LinePending:
			proceed = true
		case LineFailed:
		default:
			return Settlement{}, conflict(line, outcome)
		}
	case OutcomeReversed:
		switch line.Status {
		case LinePending, LineSuccessful:
			proceed = true
		case LineReversed:
		default:
			return Settlement{}, conflict(line, outcome)
		}
	}
	if !proceed {
		return Settlement{LineID: line.ID, ExecutionStatus: exec.Status}, nil
	}

	credit, err := tx.Credit(ctx, exec.CreditID)
	if err != nil {
		return Settlement{}, err
	}
	acct, err := tx.Accounts(ctx, credit.UserID)
	if err != nil {
		return Settlement{}, err
	}
	now := s.clock.Now()

	switch outcome {
	case OutcomeConfirmed:
		err = s.confirm(ctx, tx, line, acct, now)
	case OutcomeFailed:
		err = s.fail(ctx, tx, line, acct, now)
	case OutcomeReversed:
		if line.Status == LinePending {
			err = s.confirm(ctx, tx, line, acct, now)
		}
		if err == nil {
			err = s.reverse(ctx, tx, line, acct)
		}
	}
	if err != nil {
		return Settlement{}, err
	}

	statuses, err := tx.LineStatuses(ctx, exec.ID)
	if err != nil {
		return Settlement{}, err
	}
	derived, err := DeriveStatus(statuses)
	if err != nil {
		return Settlement{}, err
	}
	if derived.IsFinal() && exec.Status == StatusPending {
		if _, err := tx.SetExecutionStatus(ctx, exec.ID, derived, now); err != nil {
			return Settlement{}, err
		}
	} else {
		derived = exec.Status
	}

	if outcome == OutcomeConfirmed {
		// A line that is paid and not taken back gets a receipt; one that is
		// confirmed and reversed in one go does not (the money came back).
		err = enqueueReceipt(ctx, tx, credit.UserID, exec.ID, line.IdempotencyKey, line.Requested)
	}
	if err == nil && derived.IsFinal() && exec.Status == StatusPending && derived != StatusFailed {
		err = enqueueSplitCompleted(ctx, tx, credit.UserID, exec.ID, derived)
	}
	if err != nil {
		return Settlement{}, err
	}

	switch outcome {
	case OutcomeFailed:
		err = s.alertFailedTransfer(ctx, tx, credit.UserID, exec.ID, line)
	case OutcomeReversed:
		err = s.alertReversedTransfer(ctx, tx, credit.UserID, exec.ID, line)
	}
	if err != nil {
		return Settlement{}, err
	}
	return Settlement{LineID: line.ID, Applied: true, ExecutionStatus: derived}, nil
}

func conflict(l LineRecord, o Outcome) error {
	return fmt.Errorf("%w: line %s is %s, provider says %s", ErrConflictingOutcome, l.ID, l.Status, o)
}

// confirm: in-flight -> PSP clearing, line pending -> successful.
func (s *Service) confirm(ctx context.Context, tx Tx, l LineRecord, acct Accounts, at time.Time) error {
	psp, err := tx.PSPAccount(ctx)
	if err != nil {
		return err
	}
	postings, err := ledger.ConfirmPayout(acct.InFlight, psp, l.Requested)
	if err != nil {
		return err
	}
	if err := tx.PostJournal(ctx, l.IdempotencyKey+":"+string(EventPayoutConfirmed), EventPayoutConfirmed, postings); err != nil {
		return err
	}
	return s.setStatus(ctx, tx, l, LineSuccessful, at)
}

// fail: in-flight -> salary, line pending -> failed.
func (s *Service) fail(ctx context.Context, tx Tx, l LineRecord, acct Accounts, at time.Time) error {
	postings, err := ledger.FailPayout(acct.InFlight, acct.Salary, l.Requested)
	if err != nil {
		return err
	}
	if err := tx.PostJournal(ctx, l.IdempotencyKey+":"+string(EventPayoutFailed), EventPayoutFailed, postings); err != nil {
		return err
	}
	return s.setStatus(ctx, tx, l, LineFailed, at)
}

// reverse: PSP clearing -> salary, line successful -> reversed. The earlier
// journals stay as they are; this one is added beside them.
func (s *Service) reverse(ctx context.Context, tx Tx, l LineRecord, acct Accounts) error {
	psp, err := tx.PSPAccount(ctx)
	if err != nil {
		return err
	}
	postings, err := ledger.ReversePayout(psp, acct.Salary, l.Requested)
	if err != nil {
		return err
	}
	if err := tx.PostJournal(ctx, l.IdempotencyKey+":"+string(EventPayoutReversed), EventPayoutReversed, postings); err != nil {
		return err
	}
	changed, err := tx.ReverseLine(ctx, l.ID)
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("line %s changed while its execution was locked", l.ID)
	}
	return nil
}

func (s *Service) setStatus(ctx context.Context, tx Tx, l LineRecord, to LineStatus, at time.Time) error {
	changed, err := tx.SetLineStatus(ctx, l.ID, to, at)
	if err != nil {
		return err
	}
	if !changed {
		return fmt.Errorf("line %s changed while its execution was locked", l.ID)
	}
	return nil
}

func (s *Service) alertReversedTransfer(ctx context.Context, tx Tx, userID, execID string, l LineRecord) error {
	err := tx.Notify(ctx, Notification{
		UserID: userID, Kind: NotifyTransferReversed, Title: "Transfer reversed",
		Body:     fmt.Sprintf("A transfer of ₦%s was reversed by the payment provider and returned to your salary account.", money.FormatNaira(l.Requested)),
		Metadata: map[string]any{"execution_id": execID, "line_id": l.ID},
	})
	if err != nil {
		return err
	}
	job, err := json.Marshal(EmailJob{Template: "transfer_reversed", UserID: userID, Data: map[string]any{
		"execution_id": execID, "line_id": l.ID, "amount_kobo": int64(l.Requested),
	}})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, OutboxMessage{Topic: TopicEmail, Key: "email:transfer_reversed:" + l.ID, Payload: job})
}

func (s *Service) alertFailedTransfer(ctx context.Context, tx Tx, userID, execID string, l LineRecord) error {
	err := tx.Notify(ctx, Notification{
		UserID: userID, Kind: NotifyTransferFailed, Title: "Transfer failed",
		Body:     fmt.Sprintf("A transfer of ₦%s failed and was returned to your salary account.", money.FormatNaira(l.Requested)),
		Metadata: map[string]any{"execution_id": execID, "line_id": l.ID},
	})
	if err != nil {
		return err
	}
	job, err := json.Marshal(EmailJob{Template: "transfer_failed", UserID: userID, Data: map[string]any{
		"execution_id": execID, "line_id": l.ID, "amount_kobo": int64(l.Requested),
	}})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, OutboxMessage{Topic: TopicEmail, Key: "email:transfer_failed:" + l.ID, Payload: job})
}
