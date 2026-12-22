// Package catalog is what a user sets up before salary arrives: wallets,
// beneficiaries and split rules. It owns the rules about them (who may touch
// what, when a rule may go live, what may be deleted) and nothing else: no SQL,
// no HTTP.
package catalog

import (
	"context"
	"errors"
	"math"
	"math/big"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/money"
	"paysplit/internal/secret"
)

// ConflictError is a refusal that is the user's to fix: a wallet that still has
// money, a rule that already exists for the destination, percentages over 100.
// The HTTP layer answers 409 and shows Reason.
type ConflictError struct{ Reason string }

func (e *ConflictError) Error() string { return e.Reason }

// ErrDuplicateDestination is returned by a store when the database's one-live-
// rule-per-destination index fires.
var ErrDuplicateDestination = errors.New("catalog: destination already has a rule")

type WalletCategory string

const (
	WalletSavings    WalletCategory = "savings"
	WalletEmergency  WalletCategory = "emergency"
	WalletRent       WalletCategory = "rent"
	WalletBills      WalletCategory = "bills"
	WalletEducation  WalletCategory = "education"
	WalletTravel     WalletCategory = "travel"
	WalletInvestment WalletCategory = "investment"
	WalletOther      WalletCategory = "other"
)

var walletCategories = map[WalletCategory]bool{WalletSavings: true, WalletEmergency: true, WalletRent: true,
	WalletBills: true, WalletEducation: true, WalletTravel: true, WalletInvestment: true, WalletOther: true}

type BeneficiaryCategory string

const (
	BenFamily    BeneficiaryCategory = "family"
	BenPersonal  BeneficiaryCategory = "personal"
	BenRent      BeneficiaryCategory = "rent"
	BenUtilities BeneficiaryCategory = "utilities"
	BenEducation BeneficiaryCategory = "education"
	BenBills     BeneficiaryCategory = "bills"
	BenOther     BeneficiaryCategory = "other"
)

var beneficiaryCategories = map[BeneficiaryCategory]bool{BenFamily: true, BenPersonal: true, BenRent: true,
	BenUtilities: true, BenEducation: true, BenBills: true, BenOther: true}

type RuleStatus string

const (
	RuleDraft  RuleStatus = "draft"
	RuleActive RuleStatus = "active"
	RulePaused RuleStatus = "paused"
)

// Wallet is a named pot of money. Its ID is also its ledger account's ID.
// Target is informational (0 means none).
type Wallet struct {
	ID          string
	UserID      string
	Name        string
	Category    WalletCategory
	Target      money.Kobo
	Description string
	CreatedAt   time.Time
}

// WalletView adds the balance, read from the ledger.
type WalletView struct {
	Wallet
	Balance money.Kobo
}

// WalletTotals is what the ledger says about one wallet, read in one statement
// so the three numbers agree: what salary splits put in, what the user moved
// back to the salary account, and the balance.
type WalletTotals struct {
	Allocated money.Kobo
	MovedBack money.Kobo
	Balance   money.Kobo
}

// WalletDetail is one wallet as the detail view shows it (PRD FR-10). Rule is
// the one rule that sends money here, nil when there is none.
type WalletDetail struct {
	Wallet
	WalletTotals
	Rule *Rule
}

// TargetProgressBPS is the balance against the target in basis points (5000 is
// half way), and false when no target is set. It can pass 10000: the target is
// informational, it does not cap or lock anything.
func (d WalletDetail) TargetProgressBPS() (int64, bool) {
	if d.Target <= 0 {
		return 0, false
	}
	if d.Balance <= 0 {
		return 0, true
	}
	n := new(big.Int).Mul(big.NewInt(int64(d.Balance)), big.NewInt(10_000))
	n.Quo(n, big.NewInt(int64(d.Target)))
	if !n.IsInt64() {
		return math.MaxInt64, true
	}
	return n.Int64(), true
}

// Beneficiary is a bank account the user pays. The account number is never in
// this struct: it is stored encrypted, shown as AccountLast4, and decrypted only
// by the transfer path (platform/postgres BeneficiaryResolver).
type Beneficiary struct {
	ID           string
	UserID       string
	Name         string
	Category     BeneficiaryCategory
	BankCode     string
	BankName     string
	AccountLast4 string
	AccountName  string // as returned by the bank's name enquiry
	Narration    string
	CreatedAt    time.Time
}

// MaskedAccount is what API responses show.
func (b Beneficiary) MaskedAccount() string { return secret.Mask(b.AccountLast4) }

// RuleRun is one time a rule was evaluated for a salary credit (an execution
// line). Status is the line's stored status; SkipReason says why a skipped line
// was skipped. TransactionID is empty for a skipped line, which moved no money
// and so has no transaction. Deleting a rule never removes its runs.
type RuleRun struct {
	ExecutionID   string
	CreditID      string
	TransactionID string
	Status        string
	SkipReason    string
	RequestedKobo int64
	AvailableKobo int64
	At            time.Time
}

// Blocker is one reason a rule is not fully operational right now.
type Blocker struct {
	Code    string
	Message string
}

// RuleDetail is one rule as the detail view shows it (PRD FR-17): the whole
// configuration, where it pays, whether it can run and what stops it, and its
// latest runs. Operational is true only for an active rule with no blocker.
type RuleDetail struct {
	Rule
	DestinationName string
	Operational     bool
	Blockers        []Blocker
	Runs            []RuleRun
}

// BeneficiaryDetail is one beneficiary as the detail view shows it (PRD FR-13).
// Rule is the one rule that pays this beneficiary, nil when there is none.
// TransferInProgress is true while a transfer to it is being paid out, which is
// when an edit or a delete is refused.
type BeneficiaryDetail struct {
	Beneficiary
	TransferInProgress bool
	Rule               *Rule
}

// Rule is one split instruction.
type Rule struct {
	ID              string
	UserID          string
	Name            string
	DestinationType allocation.DestinationType
	DestinationID   string
	Method          allocation.Method
	Amount          money.Kobo // fixed rules
	BPS             int        // percentage rules, basis points of the salary
	Priority        int        // 1 (first) to 10
	Status          RuleStatus
	CreatedAt       time.Time
}

func (r Rule) toAllocation() allocation.Rule {
	return allocation.Rule{ID: r.ID, Name: r.Name, DestinationType: r.DestinationType, DestinationID: r.DestinationID,
		Method: r.Method, Amount: r.Amount, BPS: r.BPS, Priority: r.Priority, CreatedAt: r.CreatedAt}
}

// TopicEmail is the outbox topic the email worker reads, and
// TemplateBeneficiaryChanged the email it renders for a changed account.
const (
	TopicEmail                 = "email.send"
	TemplateBeneficiaryChanged = "beneficiary_changed"
)

// OutboxMessage is one row of the transactional outbox. A change to where money
// goes and the email that tells its owner commit together or not at all.
type OutboxMessage struct {
	Topic   string
	Key     string
	Payload []byte
}

// EmailJob is the payload of an email.send message; the shape the other
// contexts queue and internal/email renders.
type EmailJob struct {
	Template string         `json:"template"`
	UserID   string         `json:"user_id"`
	Data     map[string]any `json:"data,omitempty"`
}

// Store runs work in one transaction.
type Store interface {
	RunInTx(ctx context.Context, fn func(Tx) error) error
}

// Tx is everything the service needs from storage. Get methods return
// access.ErrNotFound for a row that does not exist or is deleted; they do not
// filter by owner, because the service checks ownership (and audits a refusal).
type Tx interface {
	// LockUser serialises changes to one user's catalog, so two rule
	// activations cannot each pass the 100% check and together break it.
	LockUser(ctx context.Context, userID string) error

	InsertWallet(ctx context.Context, w Wallet) (Wallet, error) // creates the ledger account too
	GetWallet(ctx context.Context, id string) (Wallet, error)
	ListWallets(ctx context.Context, userID string) ([]WalletView, error)
	UpdateWallet(ctx context.Context, w Wallet) error
	WalletBalance(ctx context.Context, id string) (money.Kobo, error)
	// WalletTotals reads a wallet's allocated, moved-back and balance totals from the ledger.
	WalletTotals(ctx context.Context, id string) (WalletTotals, error)
	DeleteWallet(ctx context.Context, id string) error

	InsertBeneficiary(ctx context.Context, b Beneficiary, accountEnc string) error
	GetBeneficiary(ctx context.Context, id string) (Beneficiary, error)
	ListBeneficiaries(ctx context.Context, userID string) ([]Beneficiary, error)
	// UpdateBeneficiary saves the details; accountEnc is nil to keep the stored number.
	UpdateBeneficiary(ctx context.Context, b Beneficiary, accountEnc *string) error
	BeneficiaryHasPendingTransfer(ctx context.Context, id string) (bool, error)
	DeleteBeneficiary(ctx context.Context, id string) error

	InsertRule(ctx context.Context, r Rule) (Rule, error) // ErrDuplicateDestination
	GetRule(ctx context.Context, id string) (Rule, error)
	// RuleRuns is the latest runs of one rule for this user, newest first.
	RuleRuns(ctx context.Context, userID, ruleID string, limit int) ([]RuleRun, error)
	ListRules(ctx context.Context, userID string) ([]Rule, error)
	UpdateRule(ctx context.Context, r Rule) error // everything except identity; includes Status
	DeleteRule(ctx context.Context, id string) error

	// LastSalary is the amount of the user's latest salary credit, 0 if none.
	LastSalary(ctx context.Context, userID string) (money.Kobo, error)

	// Enqueue adds an outbox message inside this transaction.
	Enqueue(ctx context.Context, m OutboxMessage) error
}
