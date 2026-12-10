package split

import (
	"context"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
)

var (
	// ErrAlreadyExecuted means this credit already has an execution. The payment
	// is never split twice; nothing was written by the losing attempt.
	ErrAlreadyExecuted = errors.New("salary credit already has an execution")
	// ErrCreditNotFound means there is no salary credit with that id.
	ErrCreditNotFound = errors.New("salary credit not found")
	// ErrUnknownWallet means a wallet rule points at a wallet account that is not
	// the user's. Nothing is written.
	ErrUnknownWallet = errors.New("wallet account not found for user")
)

// Trigger records why an execution ran. Run Now is recorded as manual.
type Trigger string

const (
	TriggerAutomatic Trigger = "automatic"
	TriggerManual    Trigger = "manual"
)

// JournalEvent names the kind of ledger journal. The store maps it to its own type.
type JournalEvent string

const (
	EventWalletAllocation JournalEvent = "wallet_allocation"
	EventPayoutStarted    JournalEvent = "payout_started"
)

// Clock is the only source of time in this package.
type Clock interface{ Now() time.Time }

// Credit is a settled salary credit, as the service needs it.
type Credit struct {
	ID     string
	UserID string
	Amount money.Kobo
}

// Accounts are the user's ledger accounts that every split touches.
type Accounts struct {
	Salary   string
	InFlight string
}

// NewExecution and NewLine are what the service asks the store to write.
// CompletedAt is nil exactly while the status is pending.
type NewExecution struct {
	CreditID    string
	Trigger     Trigger
	Status      Status
	CompletedAt *time.Time
}

type NewLine struct {
	ExecutionID     string
	RuleID          string
	DestinationType allocation.DestinationType
	DestinationID   string
	Priority        int
	Requested       money.Kobo
	Available       money.Kobo
	Status          LineStatus
	IdempotencyKey  string
	CompletedAt     *time.Time
}

// Store runs fn in one transaction: everything fn does commits together, or
// none of it does. The Postgres implementation is a single RunInTx.
type Store interface {
	InTx(ctx context.Context, fn func(Tx) error) error
}

// Tx is the small set of operations one split needs. It is only valid inside
// the InTx call that made it. After any error the transaction is unusable:
// return the error from fn.
type Tx interface {
	// Credit returns ErrCreditNotFound when there is none.
	Credit(ctx context.Context, id string) (Credit, error)
	Accounts(ctx context.Context, userID string) (Accounts, error)
	// WalletAccount returns the ledger account of one of the user's wallets,
	// or ErrUnknownWallet.
	WalletAccount(ctx context.Context, userID, walletID string) (string, error)
	// InsertExecution returns ErrAlreadyExecuted if the credit has one.
	InsertExecution(ctx context.Context, e NewExecution) (executionID string, err error)
	InsertLine(ctx context.Context, l NewLine) error
	// PostJournal's reference must be deterministic so a replay collides.
	PostJournal(ctx context.Context, reference string, event JournalEvent, postings []ledger.Posting) error
}

// Service turns one settled credit into one execution.
type Service struct {
	store Store
	clock Clock
}

func NewService(store Store, clock Clock) *Service {
	return &Service{store: store, clock: clock}
}

// LineResult is one rule's outcome as recorded.
type LineResult struct {
	RuleID    string
	Status    LineStatus
	Requested money.Kobo
	Available money.Kobo
}

// Result is what was recorded for the credit.
type Result struct {
	ExecutionID string
	Status      Status
	Lines       []LineResult
	// Remainder stays in the salary account.
	Remainder money.Kobo
}

// Execute splits a settled credit by the given active rules, atomically:
//
//  1. allocation.Execute decides every line (pure, all-or-nothing per rule).
//  2. The execution row is written first, so a second attempt on the same
//     credit fails on its unique constraint before it posts anything.
//  3. A wallet line is posted salary -> wallet and is successful at once.
//  4. A beneficiary line is posted salary -> in-flight and stays pending until
//     the provider answers (Phase 5). No provider call is made here.
//  5. A skipped line posts nothing and stores requested and available.
//
// The execution's status is derived from its lines, so it is pending while any
// transfer is outstanding and final otherwise. Any error rolls everything back.
func (s *Service) Execute(ctx context.Context, creditID string, rules []allocation.Rule, trigger Trigger) (Result, error) {
	if trigger != TriggerAutomatic && trigger != TriggerManual {
		return Result{}, fmt.Errorf("unknown trigger %q", trigger)
	}
	var out Result
	err := s.store.InTx(ctx, func(tx Tx) error {
		credit, err := tx.Credit(ctx, creditID)
		if err != nil {
			return err
		}
		plan, err := allocation.Execute(credit.Amount, rules)
		if err != nil {
			return fmt.Errorf("allocate: %w", err)
		}
		acct, err := tx.Accounts(ctx, credit.UserID)
		if err != nil {
			return err
		}

		// Decide everything before writing anything.
		type step struct {
			line    NewLine
			journal []ledger.Posting
			event   JournalEvent
		}
		steps := make([]step, 0, len(plan.Lines))
		statuses := make([]LineStatus, 0, len(plan.Lines))
		for _, l := range plan.Lines {
			key, err := LineIdempotencyKey(credit.ID, l.Rule.ID)
			if err != nil {
				return err
			}
			st := step{line: NewLine{
				RuleID:          l.Rule.ID,
				DestinationType: l.Rule.DestinationType,
				DestinationID:   l.Rule.DestinationID,
				Priority:        l.Rule.Priority,
				Requested:       l.Requested,
				Available:       l.Available,
				IdempotencyKey:  key,
			}}
			switch {
			case l.Status == allocation.LineSkippedInsufficientFunds:
				st.line.Status = LineSkippedInsufficientFunds
			case l.Rule.DestinationType == allocation.DestinationWallet:
				wallet, err := tx.WalletAccount(ctx, credit.UserID, l.Rule.DestinationID)
				if err != nil {
					return err
				}
				if st.journal, err = ledger.AllocateToWallet(acct.Salary, wallet, l.Allocated); err != nil {
					return err
				}
				st.event, st.line.Status = EventWalletAllocation, LineSuccessful
			default:
				if st.journal, err = ledger.StartPayout(acct.Salary, acct.InFlight, l.Allocated); err != nil {
					return err
				}
				st.event, st.line.Status = EventPayoutStarted, LinePending
			}
			statuses = append(statuses, st.line.Status)
			steps = append(steps, st)
		}
		status, err := DeriveStatus(statuses)
		if err != nil {
			return err
		}

		now := s.clock.Now()
		doneAt := func(final bool) *time.Time {
			if !final {
				return nil
			}
			return &now
		}

		execID, err := tx.InsertExecution(ctx, NewExecution{
			CreditID: credit.ID, Trigger: trigger, Status: status, CompletedAt: doneAt(status.IsFinal()),
		})
		if err != nil {
			return err
		}
		out = Result{ExecutionID: execID, Status: status, Remainder: plan.Remainder}
		for _, st := range steps {
			st.line.ExecutionID = execID
			st.line.CompletedAt = doneAt(st.line.Status.IsFinal())
			if err := tx.InsertLine(ctx, st.line); err != nil {
				return err
			}
			if st.journal != nil {
				ref := st.line.IdempotencyKey + ":" + string(st.event)
				if err := tx.PostJournal(ctx, ref, st.event, st.journal); err != nil {
					return err
				}
			}
			out.Lines = append(out.Lines, LineResult{
				RuleID: st.line.RuleID, Status: st.line.Status,
				Requested: st.line.Requested, Available: st.line.Available,
			})
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return out, nil
}
