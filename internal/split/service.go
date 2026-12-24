package split

import (
	"context"
	"encoding/json"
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
	// ErrLineNotFound means no execution line has that transfer reference.
	ErrLineNotFound = errors.New("no execution line for this transfer reference")
	// ErrUnsplitCreditsFirst means a settled credit still has no execution.
	// It is split on its own terms (percentages of that payment) before any
	// leftover balance is touched.
	ErrUnsplitCreditsFirst = errors.New("a salary credit is still waiting to be split")
	// ErrNoBalance means the salary account holds nothing to split.
	ErrNoBalance = errors.New("no salary balance to split")
	// ErrBalanceChanged means the balance is no longer the amount the user
	// reviewed, so nothing was done.
	ErrBalanceChanged = errors.New("salary balance changed since it was reviewed")
	// ErrUnknownWallet means a wallet rule points at a wallet account that is not
	// the user's. Nothing is written.
	ErrUnknownWallet = errors.New("wallet account not found for user")
)

// BalanceProvider and BalanceRefPrefix mark a credit row that stands for money
// already in the salary account being offered for splitting again (leftover
// remainder, refunded transfers). It is not income: no pay-in journal exists
// for it, and lists of salary received leave it out.
const (
	BalanceProvider  = "paysplit"
	BalanceRefPrefix = "balance:"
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
	EventPayIn            JournalEvent = "pay_in"
	EventWalletAllocation JournalEvent = "wallet_allocation"
	EventPayoutStarted    JournalEvent = "payout_started"
	EventPayoutConfirmed  JournalEvent = "payout_confirmed"
	EventPayoutFailed     JournalEvent = "payout_failed"
	EventPayoutReversed   JournalEvent = "payout_reversed"
	EventProviderFee      JournalEvent = "provider_fee"
)

// Outbox topics. A message is committed in the same transaction as the work
// that needs it, so a crash cannot lose a transfer or an email.
const (
	TopicTransfer = "disbursement.transfer"
	TopicEmail    = "email.send"
)

// Kinds of in-app notification.
const (
	NotifySalaryReceived    = "salary_received"
	NotifySplitExecuted     = "split_executed"
	NotifyInsufficientFunds = "insufficient_funds"
	NotifyTransferRetrying  = "transfer_retrying"
	NotifyTransferFailed    = "transfer_failed"
	NotifyTransferReversed  = "transfer_reversed"
)

// OutboxMessage is work to do after the transaction commits. Key makes the
// enqueue idempotent: the same key is never queued twice.
type OutboxMessage struct {
	Topic   string
	Key     string
	Payload []byte
}

// Notification is an in-app notification.
type Notification struct {
	UserID   string
	Kind     string
	Title    string
	Body     string
	Metadata map[string]any
}

// TransferJob is the payload of a TopicTransfer message.
type TransferJob struct {
	Reference     string `json:"reference"`
	LineKey       string `json:"line_key"`
	ExecutionID   string `json:"execution_id"`
	UserID        string `json:"user_id"`
	DestinationID string `json:"destination_id"`
	AmountKobo    int64  `json:"amount_kobo"`
}

// EmailJob is the payload of a TopicEmail message. Rendering and sending are
// the email adapter's job (Phase 8).
type EmailJob struct {
	Template string         `json:"template"`
	UserID   string         `json:"user_id"`
	Data     map[string]any `json:"data,omitempty"`
}

// ExecutionRecord and LineRecord are what settlement reads back.
type ExecutionRecord struct {
	ID       string
	CreditID string
	Status   Status
}

type LineRecord struct {
	ID             string
	ExecutionID    string
	IdempotencyKey string
	Requested      money.Kobo
	Status         LineStatus
}

// Clock is the only source of time in this package.
type Clock interface{ Now() time.Time }

// Credit is a settled salary credit, as the service needs it.
type Credit struct {
	ID     string
	UserID string
	Amount money.Kobo
}

// ErrNoAccounts means the user has no ledger accounts (or does not exist).
var ErrNoAccounts = errors.New("user has no ledger accounts")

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
	// SkipReason is set only on a skipped line: why it was skipped.
	SkipReason string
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
	// PSPAccount is the single PSP clearing account.
	PSPAccount(ctx context.Context) (string, error)
	// Enqueue adds an outbox message; a repeated Key is ignored.
	Enqueue(ctx context.Context, m OutboxMessage) error
	Notify(ctx context.Context, n Notification) error

	// LockUser takes a lock, held until the transaction ends, that serialises
	// balance runs and limit checks of one user.
	LockUser(ctx context.Context, userID string) error
	// BeneficiaryOutflow is what the user's beneficiary transfers of the last
	// 24 hours hold: lines still pending or successful. Failed, reversed and
	// skipped lines gave the money back (or never took it) and do not count.
	BeneficiaryOutflow(ctx context.Context, userID string) (money.Kobo, error)
	// SalaryBalance is the balance of a salary ledger account.
	SalaryBalance(ctx context.Context, accountID string) (money.Kobo, error)
	// UnsplitCredits counts the user's credits that have no execution.
	UnsplitCredits(ctx context.Context, userID string) (int, error)
	// InsertBalanceCredit records the credit row of a balance run and returns
	// its id. No ledger journal is posted: the money is already there.
	InsertBalanceCredit(ctx context.Context, userID string, amount money.Kobo, at time.Time) (string, error)

	// LockExecution takes a row lock on the execution until the transaction
	// ends, so settlements of its lines run one at a time.
	LockExecution(ctx context.Context, id string) (ExecutionRecord, error)
	// LineByTransferReference returns ErrLineNotFound when there is none.
	LineByTransferReference(ctx context.Context, reference string) (LineRecord, error)
	LineStatuses(ctx context.Context, executionID string) ([]LineStatus, error)
	// SetLineStatus moves a pending line to a final status. changed is false
	// when the line was no longer pending (compare-and-set).
	SetLineStatus(ctx context.Context, lineID string, to LineStatus, at time.Time) (changed bool, err error)
	SetExecutionStatus(ctx context.Context, id string, to Status, at time.Time) (changed bool, err error)
	// ReverseLine moves a successful line to reversed. changed is false when
	// the line was not successful (compare-and-set). Its completion time is kept.
	ReverseLine(ctx context.Context, lineID string) (changed bool, err error)
}

// Service turns one settled credit into one execution.
type Service struct {
	store Store
	clock Clock
	// perTransfer and daily cap what one user may send to beneficiaries (kobo,
	// 0 = no cap). See WithLimits.
	perTransfer, daily money.Kobo
}

func NewService(store Store, clock Clock) *Service {
	return &Service{store: store, clock: clock}
}

// WithLimits sets the verified-tier transfer limits: the most one beneficiary
// transfer may send, and the most all of a user's beneficiary transfers may
// send in 24 hours. A line over a limit is skipped whole and the user is told
// why. Zero means no limit. Call it while wiring, before the service is shared.
func (s *Service) WithLimits(perTransfer, daily money.Kobo) *Service {
	s.perTransfer, s.daily = perTransfer, daily
	return s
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
	var out Result
	err := s.store.InTx(ctx, func(tx Tx) error {
		var err error
		out, err = s.ExecuteIn(ctx, tx, creditID, rules, trigger)
		return err
	})
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

// ExecuteIn is Execute inside a transaction the caller already holds, so
// webhook ingestion can record the credit, the pay-in journal and the split in
// one commit.
func (s *Service) ExecuteIn(ctx context.Context, tx Tx, creditID string, rules []allocation.Rule, trigger Trigger) (Result, error) {
	if trigger != TriggerAutomatic && trigger != TriggerManual {
		return Result{}, fmt.Errorf("unknown trigger %q", trigger)
	}
	credit, err := tx.Credit(ctx, creditID)
	if err != nil {
		return Result{}, err
	}
	var lim allocation.Limits
	if s.perTransfer > 0 || s.daily > 0 {
		// Two runs of one user must not both see the same headroom.
		if err := tx.LockUser(ctx, credit.UserID); err != nil {
			return Result{}, err
		}
		sent, err := tx.BeneficiaryOutflow(ctx, credit.UserID)
		if err != nil {
			return Result{}, err
		}
		lim = allocation.Limits{PerTransfer: s.perTransfer, Daily: s.daily, SentToday: sent}
	}
	plan, err := allocation.ExecuteWithLimits(credit.Amount, rules, lim)
	if err != nil {
		return Result{}, fmt.Errorf("allocate: %w", err)
	}
	acct, err := tx.Accounts(ctx, credit.UserID)
	if err != nil {
		return Result{}, err
	}

	// Decide everything before writing anything.
	type step struct {
		line    NewLine
		reason  allocation.SkipReason
		name    string
		journal []ledger.Posting
		event   JournalEvent
	}
	steps := make([]step, 0, len(plan.Lines))
	statuses := make([]LineStatus, 0, len(plan.Lines))
	for _, l := range plan.Lines {
		key, err := LineIdempotencyKey(credit.ID, l.Rule.ID)
		if err != nil {
			return Result{}, err
		}
		st := step{name: l.Rule.Name, reason: l.Reason, line: NewLine{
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
			st.line.SkipReason = string(l.Reason)
		case l.Rule.DestinationType == allocation.DestinationWallet:
			wallet, err := tx.WalletAccount(ctx, credit.UserID, l.Rule.DestinationID)
			if err != nil {
				return Result{}, err
			}
			if st.journal, err = ledger.AllocateToWallet(acct.Salary, wallet, l.Allocated); err != nil {
				return Result{}, err
			}
			st.event, st.line.Status = EventWalletAllocation, LineSuccessful
		default:
			if st.journal, err = ledger.StartPayout(acct.Salary, acct.InFlight, l.Allocated); err != nil {
				return Result{}, err
			}
			st.event, st.line.Status = EventPayoutStarted, LinePending
		}
		statuses = append(statuses, st.line.Status)
		steps = append(steps, st)
	}
	status, err := DeriveStatus(statuses)
	if err != nil {
		return Result{}, err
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
		return Result{}, err
	}
	out := Result{ExecutionID: execID, Status: status, Remainder: plan.Remainder}
	paidNow, inFlight := 0, 0
	for _, st := range steps {
		st.line.ExecutionID = execID
		st.line.CompletedAt = doneAt(st.line.Status.IsFinal())
		if err := tx.InsertLine(ctx, st.line); err != nil {
			return Result{}, err
		}
		if st.journal != nil {
			ref := st.line.IdempotencyKey + ":" + string(st.event)
			if err := tx.PostJournal(ctx, ref, st.event, st.journal); err != nil {
				return Result{}, err
			}
		}
		switch st.line.Status {
		case LineSuccessful:
			paidNow++
			// An internal move is paid at once, so its receipt goes now.
			if err := enqueueReceipt(ctx, tx, credit.UserID, execID, st.line.IdempotencyKey, st.line.Requested); err != nil {
				return Result{}, err
			}
		case LinePending:
			// The transfer is queued in this same commit; the worker sends it.
			inFlight++
			job, err := json.Marshal(TransferJob{
				Reference: TransferReference(st.line.IdempotencyKey), LineKey: st.line.IdempotencyKey,
				ExecutionID: execID, UserID: credit.UserID, DestinationID: st.line.DestinationID,
				AmountKobo: int64(st.line.Requested),
			})
			if err != nil {
				return Result{}, err
			}
			if err := tx.Enqueue(ctx, OutboxMessage{Topic: TopicTransfer, Key: st.line.IdempotencyKey, Payload: job}); err != nil {
				return Result{}, err
			}
		case LineSkippedInsufficientFunds:
			if err := s.alertSkipped(ctx, tx, credit, execID, st.line, st.name, st.reason); err != nil {
				return Result{}, err
			}
		}
		out.Lines = append(out.Lines, LineResult{
			RuleID: st.line.RuleID, Status: st.line.Status,
			Requested: st.line.Requested, Available: st.line.Available,
		})
	}

	// A split that ended at once and paid something is complete now. One that
	// has transfers in flight is announced when its last transfer settles.
	if status.IsFinal() && paidNow > 0 {
		if err := enqueueSplitCompleted(ctx, tx, credit.UserID, execID, status); err != nil {
			return Result{}, err
		}
	}

	body := fmt.Sprintf("₦%s received: %d of %s paid, %s in progress.",
		money.FormatNaira(credit.Amount), paidNow, count(len(steps), "rule", "rules"), count(inFlight, "transfer", "transfers"))
	if err := tx.Notify(ctx, Notification{
		UserID: credit.UserID, Kind: NotifySplitExecuted, Title: "Salary split", Body: body,
		Metadata: map[string]any{"execution_id": execID, "status": string(status)},
	}); err != nil {
		return Result{}, err
	}
	return out, nil
}

// SalaryFunds is what a balance run could split now: the salary account
// balance, and how many credits must be split first.
func (s *Service) SalaryFunds(ctx context.Context, userID string) (balance money.Kobo, unsplit int, err error) {
	err = s.store.InTx(ctx, func(tx Tx) error {
		acct, err := tx.Accounts(ctx, userID)
		if err != nil {
			return err
		}
		if unsplit, err = tx.UnsplitCredits(ctx, userID); err != nil {
			return err
		}
		balance, err = tx.SalaryBalance(ctx, acct.Salary)
		return err
	})
	return balance, unsplit, err
}

// ExecuteBalance splits the money sitting in the user's salary account (what
// earlier splits left over, and what failed transfers gave back) by the given
// rules. expected is the balance the user reviewed; if the balance is
// different now nothing is done. Percentages are of the amount being split.
//
// One transaction takes the user's lock, checks that no credit is waiting,
// reads the balance, writes the credit row of the run and splits it like any
// other credit, as a manual execution. Two runs at once cannot both see the
// same money: the second waits for the lock and then finds nothing.
func (s *Service) ExecuteBalance(ctx context.Context, userID string, expected money.Kobo, rules []allocation.Rule) (Result, error) {
	var out Result
	err := s.store.InTx(ctx, func(tx Tx) error {
		if err := tx.LockUser(ctx, userID); err != nil {
			return err
		}
		acct, err := tx.Accounts(ctx, userID)
		if err != nil {
			return err
		}
		n, err := tx.UnsplitCredits(ctx, userID)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrUnsplitCreditsFirst
		}
		bal, err := tx.SalaryBalance(ctx, acct.Salary)
		if err != nil {
			return err
		}
		if bal <= 0 {
			return ErrNoBalance
		}
		if bal != expected {
			return ErrBalanceChanged
		}
		id, err := tx.InsertBalanceCredit(ctx, userID, bal, s.clock.Now())
		if err != nil {
			return err
		}
		out, err = s.ExecuteIn(ctx, tx, id, rules, TriggerManual)
		return err
	})
	if err != nil {
		return Result{}, err
	}
	return out, nil
}

// alertSkipped tells the user, in app and by email, that a rule was skipped.
func (s *Service) alertSkipped(ctx context.Context, tx Tx, credit Credit, execID string, l NewLine, ruleName string, reason allocation.SkipReason) error {
	title := "Rule skipped: insufficient funds"
	body := fmt.Sprintf("%q needed ₦%s but only ₦%s was available, so nothing was sent.",
		ruleName, money.FormatNaira(l.Requested), money.FormatNaira(l.Available))
	if reason == allocation.ReasonTransferLimit {
		title = "Rule skipped: transfer limit"
		body = fmt.Sprintf("%q would send ₦%s, but your transfer limit only leaves room for ₦%s, so nothing was sent. The money stays in your salary account.",
			ruleName, money.FormatNaira(l.Requested), money.FormatNaira(l.Available))
	}
	err := tx.Notify(ctx, Notification{
		UserID: credit.UserID, Kind: NotifyInsufficientFunds, Title: title, Body: body,
		Metadata: map[string]any{"execution_id": execID, "rule_id": l.RuleID, "reason": string(reasonOrDefault(reason))},
	})
	if err != nil {
		return err
	}
	job, err := json.Marshal(EmailJob{Template: "insufficient_funds", UserID: credit.UserID, Data: map[string]any{
		"execution_id": execID, "rule_id": l.RuleID, "rule_name": ruleName,
		"requested_kobo": int64(l.Requested), "available_kobo": int64(l.Available), "reason": string(reasonOrDefault(reason)),
	}})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, OutboxMessage{Topic: TopicEmail, Key: "email:insufficient_funds:" + l.IdempotencyKey, Payload: job})
}

// enqueueReceipt queues the receipt for one paid line. The names the receipt
// shows are looked up when the email is sent.
func enqueueReceipt(ctx context.Context, tx Tx, userID, execID, lineKey string, amount money.Kobo) error {
	job, err := json.Marshal(EmailJob{Template: "transfer_receipt", UserID: userID, Data: map[string]any{
		"execution_id": execID, "line_key": lineKey, "amount_kobo": int64(amount),
	}})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, OutboxMessage{Topic: TopicEmail, Key: "email:transfer_receipt:" + lineKey, Payload: job})
}

// enqueueSplitCompleted queues the "your split is done" email. The counts it
// shows are read when the email is sent, so they match what the user sees then.
func enqueueSplitCompleted(ctx context.Context, tx Tx, userID, execID string, status Status) error {
	job, err := json.Marshal(EmailJob{Template: "split_completed", UserID: userID, Data: map[string]any{
		"execution_id": execID, "status": string(status),
	}})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, OutboxMessage{Topic: TopicEmail, Key: "email:split_completed:" + execID, Payload: job})
}

// count writes "1 rule", "2 rules".
func count(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func reasonOrDefault(r allocation.SkipReason) allocation.SkipReason {
	if r == "" {
		return allocation.ReasonInsufficientFunds
	}
	return r
}
