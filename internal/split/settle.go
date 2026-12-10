package split

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
//
// In both cases the execution status is re-derived from all its lines.
// Settlement is idempotent: the same answer twice changes nothing.
func (s *Service) SettleTransferIn(ctx context.Context, tx Tx, reference string, outcome Outcome) (Settlement, error) {
	var want LineStatus
	switch outcome {
	case OutcomeConfirmed:
		want = LineSuccessful
	case OutcomeFailed:
		want = LineFailed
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

	if line.Status != LinePending {
		if line.Status == want {
			return Settlement{LineID: line.ID, ExecutionStatus: exec.Status}, nil
		}
		return Settlement{}, fmt.Errorf("%w: line %s is %s, provider says %s", ErrConflictingOutcome, line.ID, line.Status, outcome)
	}

	credit, err := tx.Credit(ctx, exec.CreditID)
	if err != nil {
		return Settlement{}, err
	}
	acct, err := tx.Accounts(ctx, credit.UserID)
	if err != nil {
		return Settlement{}, err
	}
	var (
		postings []ledger.Posting
		event    JournalEvent
	)
	if outcome == OutcomeConfirmed {
		psp, err := tx.PSPAccount(ctx)
		if err != nil {
			return Settlement{}, err
		}
		postings, err = ledger.ConfirmPayout(acct.InFlight, psp, line.Requested)
		if err != nil {
			return Settlement{}, err
		}
		event = EventPayoutConfirmed
	} else {
		postings, err = ledger.FailPayout(acct.InFlight, acct.Salary, line.Requested)
		if err != nil {
			return Settlement{}, err
		}
		event = EventPayoutFailed
	}
	if err := tx.PostJournal(ctx, line.IdempotencyKey+":"+string(event), event, postings); err != nil {
		return Settlement{}, err
	}

	now := s.clock.Now()
	changed, err := tx.SetLineStatus(ctx, line.ID, want, now)
	if err != nil {
		return Settlement{}, err
	}
	if !changed {
		return Settlement{}, fmt.Errorf("line %s changed while its execution was locked", line.ID)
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

	if outcome == OutcomeFailed {
		if err := s.alertFailedTransfer(ctx, tx, credit.UserID, exec.ID, line); err != nil {
			return Settlement{}, err
		}
	}
	return Settlement{LineID: line.ID, Applied: true, ExecutionStatus: derived}, nil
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
