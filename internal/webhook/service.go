package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/split"
)

// Inbox statuses. received and failed are worked on; processed and ignored
// are final, and a repeat of such an event is acknowledged and dropped.
const (
	InboxReceived  = "received"
	InboxProcessed = "processed"
	InboxIgnored   = "ignored"
	InboxFailed    = "failed"
)

// ErrUnknownAccount: money arrived for a reserved account we cannot map to a
// user. It is an error, not an ignore: someone's money is unaccounted for.
var ErrUnknownAccount = errors.New("webhook: no user for this account reference")

// NewCredit is a settled pay-in. (Provider, ProviderRef) is unique.
type NewCredit struct {
	UserID      string
	Provider    string
	ProviderRef string
	Amount      money.Kobo
	SettledAt   time.Time
}

// Tx is everything ingestion does in one transaction, on top of what a split
// and a settlement need.
type Tx interface {
	split.Tx

	// ClaimInbox records the event as received, or finds the row that is
	// already there, and locks it until the transaction ends. A second delivery
	// of the same event waits here until the first commits, then sees its
	// final status.
	ClaimInbox(ctx context.Context, provider, eventID, eventType string, payload []byte) (status string, err error)
	// FinishInbox sets the status of the row ClaimInbox locked.
	FinishInbox(ctx context.Context, provider, eventID, status, note string, at time.Time) error
	// RaiseIssue records something a person must look at, once per
	// (kind, reference). It commits or rolls back with the event.
	RaiseIssue(ctx context.Context, kind, reference, lineID, detail string) error
	// InsertCredit returns created=false, and the existing id, if the provider
	// reference was already credited.
	InsertCredit(ctx context.Context, c NewCredit) (id string, created bool, err error)
	// ProviderFeesAccount is the single expense account that provider fees are
	// booked to.
	ProviderFeesAccount(ctx context.Context) (string, error)
}

// Store runs fn in one transaction.
type Store interface {
	InTx(ctx context.Context, fn func(Tx) error) error
	// RecordFailure keeps a trace of an event whose processing rolled back.
	// It never touches an event that is already processed or ignored.
	RecordFailure(ctx context.Context, provider, eventID, eventType string, payload []byte, message string, at time.Time) error
}

// Rules supplies a user's active split rules.
type Rules interface {
	ActiveRules(ctx context.Context, userID string) ([]allocation.Rule, error)
}

// Eligibility says whether a user may have money moved out for them. When it
// is set and says no, a pay-in is still recorded (the money has arrived and
// must be on the books) but nothing is split or sent: FR-06, saved
// configurations do not execute while verification is missing. kyc.Tracker
// implements it.
type Eligibility interface {
	CanDisburse(ctx context.Context, userID string) (bool, error)
}

// Result says what Handle did, for logs and tests.
type Result struct {
	Duplicate   bool
	Kind        Kind
	Note        string
	CreditID    string
	ExecutionID string
}

// Service is webhook ingestion.
type Service struct {
	parser Parser
	store  Store
	rules  Rules
	split  *split.Service
	clock  split.Clock
	elig   Eligibility
}

func NewService(p Parser, st Store, r Rules, s *split.Service, c split.Clock) *Service {
	return &Service{parser: p, store: st, rules: r, split: s, clock: c}
}

// WithEligibility makes automatic splits wait for KYC approval. Without it,
// every credit is split (tests and tools that have no KYC).
func (s *Service) WithEligibility(e Eligibility) *Service {
	s.elig = e
	return s
}

// Handle verifies, records and acts on one webhook body.
//
// Order matters: the signature is checked before anything touches the
// database. Then one transaction claims the inbox row, does the work and
// finishes the row, so either all of it is visible or none of it is. If it
// fails, a second small transaction notes the failure and the original error
// is returned (the provider will retry; a retry reprocesses from scratch).
func (s *Service) Handle(ctx context.Context, body []byte, signature string) (Result, error) {
	if err := s.parser.Verify(body, signature); err != nil {
		return Result{}, err
	}
	ev, err := s.parser.Parse(body)
	if err != nil {
		return Result{}, err
	}

	// Anything that reads through the connection pool is read here, before the
	// transaction takes its own connection. Reading it inside the transaction
	// needs a second connection per webhook; when every pooled connection is
	// held by a webhook waiting for a second one, nothing can finish.
	var pre preflight
	if ev.Kind == KindPayIn {
		pre = s.preflightPayIn(ctx, ev.AccountRef)
	}

	var res Result
	err = s.store.InTx(ctx, func(tx Tx) error {
		res = Result{Kind: ev.Kind, Note: ev.Note}
		status, err := tx.ClaimInbox(ctx, ev.Provider, ev.EventID, ev.Type, body)
		if err != nil {
			return err
		}
		if status == InboxProcessed || status == InboxIgnored {
			res.Duplicate = true
			return nil
		}
		switch ev.Kind {
		case KindPayIn:
			return s.payIn(ctx, tx, ev, pre, &res)
		case KindTransferSettled:
			return s.settled(ctx, tx, ev, &res)
		default:
			return tx.FinishInbox(ctx, ev.Provider, ev.EventID, InboxIgnored, ev.Note, s.clock.Now())
		}
	})
	if err != nil {
		// Best effort: the original error is what the caller needs.
		_ = s.store.RecordFailure(ctx, ev.Provider, ev.EventID, ev.Type, body, err.Error(), s.clock.Now())
		return Result{}, err
	}
	return res, nil
}

func (s *Service) payIn(ctx context.Context, tx Tx, ev Event, pre preflight, res *Result) error {
	now := s.clock.Now()
	userID := ev.AccountRef
	acct, err := tx.Accounts(ctx, userID)
	if errors.Is(err, split.ErrNoAccounts) {
		return fmt.Errorf("%w: %q", ErrUnknownAccount, ev.AccountRef)
	}
	if err != nil {
		return err
	}
	if acct.Salary == "" {
		return fmt.Errorf("%w: %q", ErrUnknownAccount, ev.AccountRef)
	}

	creditID, created, err := tx.InsertCredit(ctx, NewCredit{
		UserID: userID, Provider: ev.Provider, ProviderRef: ev.TransactionRef, Amount: ev.Amount, SettledAt: now,
	})
	if err != nil {
		return err
	}
	res.CreditID = creditID
	if !created {
		// Already credited under another event id: the credit and its journal
		// were committed together, so there is nothing left to do.
		res.Duplicate = true
		return tx.FinishInbox(ctx, ev.Provider, ev.EventID, InboxProcessed, "credit already recorded", now)
	}

	psp, err := tx.PSPAccount(ctx)
	if err != nil {
		return err
	}
	postings, err := ledger.PayIn(psp, acct.Salary, ev.Amount)
	if err != nil {
		return err
	}
	if err := tx.PostJournal(ctx, "payin:"+ev.Provider+":"+ev.TransactionRef, split.EventPayIn, postings); err != nil {
		return err
	}
	if ev.Fee > 0 {
		// Same transaction as the pay-in, and a reference that repeats with it.
		feesAcct, err := tx.ProviderFeesAccount(ctx)
		if err != nil {
			return err
		}
		fp, err := ledger.ProviderFee(feesAcct, psp, ev.Fee)
		if err != nil {
			return err
		}
		if err := tx.PostJournal(ctx, "fee:"+ev.Provider+":"+ev.TransactionRef, split.EventProviderFee, fp); err != nil {
			return err
		}
	}

	if err := tx.Notify(ctx, split.Notification{
		UserID: userID, Kind: split.NotifySalaryReceived, Title: "Salary received",
		Body:     fmt.Sprintf("₦%s arrived in your salary account.", money.FormatNaira(ev.Amount)),
		Metadata: map[string]any{"credit_id": creditID},
	}); err != nil {
		return err
	}
	if err := enqueueEmail(ctx, tx, "salary_received", "email:salary_received:"+creditID, userID,
		map[string]any{"credit_id": creditID, "amount_kobo": int64(ev.Amount)}); err != nil {
		return err
	}

	// Eligibility fails closed: if the status could not be read the whole event
	// rolls back and the provider's retry decides again, rather than splitting
	// for a user who may not be approved. Both reads were made before the
	// transaction opened (see Handle).
	if s.elig != nil {
		if pre.eligErr != nil {
			return fmt.Errorf("check eligibility: %w", pre.eligErr)
		}
		if !pre.eligible {
			return tx.FinishInbox(ctx, ev.Provider, ev.EventID, InboxProcessed,
				"identity verification not approved; credit left unallocated", now)
		}
	}

	if pre.rulesErr != nil {
		return pre.rulesErr
	}
	rules := pre.rules
	note := ""
	if len(rules) == 0 {
		// One execution per credit is allowed, ever. With nothing to split,
		// leave the credit unallocated so a later Run Now can still use it.
		note = "no active rules; credit left unallocated"
	} else {
		out, err := s.split.ExecuteIn(ctx, tx, creditID, rules, split.TriggerAutomatic)
		if err != nil {
			return err
		}
		res.ExecutionID = out.ExecutionID
	}
	return tx.FinishInbox(ctx, ev.Provider, ev.EventID, InboxProcessed, note, now)
}

// preflight holds what a pay-in needs from the pool. Errors are kept, not
// returned, so that the order of failures inside the transaction is unchanged
// (an unknown account is still reported before an eligibility error).
type preflight struct {
	eligible bool
	eligErr  error
	rules    []allocation.Rule
	rulesErr error
}

func (s *Service) preflightPayIn(ctx context.Context, userID string) preflight {
	var p preflight
	p.eligible = true
	if s.elig != nil {
		p.eligible, p.eligErr = s.elig.CanDisburse(ctx, userID)
		if p.eligErr != nil || !p.eligible {
			return p
		}
	}
	p.rules, p.rulesErr = s.rules.ActiveRules(ctx, userID)
	return p
}

func (s *Service) settled(ctx context.Context, tx Tx, ev Event, res *Result) error {
	out, err := s.split.SettleTransferIn(ctx, tx, ev.TransferRef, ev.Outcome)
	switch {
	case errors.Is(err, split.ErrLineNotFound):
		res.Note = "unknown transfer reference"
		return tx.FinishInbox(ctx, ev.Provider, ev.EventID, InboxIgnored, res.Note, s.clock.Now())
	case errors.Is(err, split.ErrConflictingOutcome):
		return s.conflict(ctx, tx, ev, err, res)
	case err != nil:
		return err
	}
	res.Duplicate = !out.Applied
	return tx.FinishInbox(ctx, ev.Provider, ev.EventID, InboxProcessed, "", s.clock.Now())
}

// conflict handles a provider answer that contradicts a final line, for
// example SUCCESSFUL_DISBURSEMENT after the line failed and the salary was
// handed back. Returning an error would roll the event back and make the
// provider retry it for ever, and nothing would tell a person. Nothing was
// booked for the event (the check comes before any posting), so the books stay
// as they are, a reconciliation issue is recorded in the same transaction and
// the event is acknowledged.
func (s *Service) conflict(ctx context.Context, tx Tx, ev Event, cause error, res *Result) error {
	lineID := ""
	if l, err := tx.LineByTransferReference(ctx, ev.TransferRef); err == nil {
		lineID = l.ID
	}
	detail := fmt.Sprintf("%s webhook %s contradicts the recorded final status: %v", ev.Provider, ev.EventID, cause)
	if err := tx.RaiseIssue(ctx, string(conflictingOutcomeKind), ev.TransferRef, lineID, detail); err != nil {
		return err
	}
	res.Note = "conflicting outcome; reconciliation issue raised"
	return tx.FinishInbox(ctx, ev.Provider, ev.EventID, InboxProcessed, res.Note, s.clock.Now())
}

// conflictingOutcomeKind matches reconcile.IssueConflictingOutcome. It is
// spelled here so this package does not import reconcile; a test in the
// postgres package keeps the two equal.
const conflictingOutcomeKind = "conflicting_outcome"

func enqueueEmail(ctx context.Context, tx Tx, template, key, userID string, data map[string]any) error {
	job, err := json.Marshal(split.EmailJob{Template: template, UserID: userID, Data: data})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, split.OutboxMessage{Topic: split.TopicEmail, Key: key, Payload: job})
}
