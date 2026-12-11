// Package export gathers everything PaySplit holds about one user into a
// single document the user can download (data portability).
//
// It only reads, through the same services the API uses, so it can show
// nothing the user could not already see one endpoint at a time, and it can
// only ever be asked about the signed-in user. It deliberately leaves out
// what must stay on our side or is not the user's to hand around: password
// hash, sessions and tokens, identity numbers and documents, full beneficiary
// account numbers (only the last four digits are kept), provider payloads
// and the internal ledger.
//
// A source that cannot be read fails the whole export. An export that looks
// complete but silently lacks a section would be worse than an error.
package export

import (
	"context"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/audit"
	"paysplit/internal/catalog"
	"paysplit/internal/email"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/notifications"
	"paysplit/internal/profile"
	"paysplit/internal/salaryacct"
	"paysplit/internal/transactions"
)

const (
	// Caps keep one download bounded. When a cap is hit the matching
	// Truncated flag is set; nothing is dropped silently.
	MaxTransactions  = 5000
	MaxNotifications = 1000
	pageSize         = 100
)

// Excluded is written into every export so the reader knows what is not in it.
var Excluded = []string{
	"password and login sessions",
	"identity numbers (BVN, NIN) and verification documents",
	"full beneficiary account numbers (only the last four digits are kept)",
	"payment provider payloads and the internal ledger",
}

type Users interface {
	Recipient(ctx context.Context, userID string) (email.Recipient, error)
	Names(ctx context.Context, userID string) (first, last string, err error)
}

type Profiles interface {
	Get(ctx context.Context, p identity.Principal) (profile.Profile, bool, error)
}

type Verification interface {
	Status(ctx context.Context, userID string) (kyc.Status, error)
}

type Salary interface {
	Get(ctx context.Context, p identity.Principal) (salaryacct.Account, error)
}

type Catalog interface {
	ListWallets(ctx context.Context, p identity.Principal) ([]catalog.WalletView, error)
	ListBeneficiaries(ctx context.Context, p identity.Principal) ([]catalog.Beneficiary, error)
	ListRules(ctx context.Context, p identity.Principal) ([]catalog.Rule, error)
}

type Transactions interface {
	List(ctx context.Context, p identity.Principal, f transactions.Filter, limit, offset int) (transactions.Page, error)
}

type Notifications interface {
	List(ctx context.Context, p identity.Principal, unreadOnly bool, limit, offset int) (notifications.Page, error)
}

type Clock interface{ Now() time.Time }

// Service builds exports.
type Service struct {
	Users         Users
	Profiles      Profiles
	Verification  Verification
	Salary        Salary
	Catalog       Catalog
	Transactions  Transactions
	Notifications Notifications
	Clock         Clock
	Audit         audit.Recorder
	AuditFailed   func(audit.Action, error)
}

// ---- the document ----

type Account struct {
	Email     string `json:"email"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

type Profile struct {
	Country           string `json:"country"`
	Phone             string `json:"phone"`
	ExpectedSalaryDay *int   `json:"expected_salary_day"`
}

type SalaryAccount struct {
	AccountNumber string `json:"account_number"`
	BankName      string `json:"bank_name"`
	AccountName   string `json:"account_name"`
}

type Wallet struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Category    string    `json:"category"`
	TargetKobo  int64     `json:"target_kobo"`
	BalanceKobo int64     `json:"balance_kobo"`
	Description string    `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
}

type Beneficiary struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Category      string    `json:"category"`
	BankCode      string    `json:"bank_code"`
	BankName      string    `json:"bank_name"`
	AccountMasked string    `json:"account_masked"`
	AccountName   string    `json:"account_name"`
	Narration     string    `json:"narration"`
	CreatedAt     time.Time `json:"created_at"`
}

type Rule struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	DestinationType string    `json:"destination_type"`
	DestinationID   string    `json:"destination_id"`
	Method          string    `json:"method"`
	AmountKobo      int64     `json:"amount_kobo"`
	BPS             int       `json:"bps"`
	Priority        int       `json:"priority"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
}

type Transaction struct {
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	Status          string    `json:"status"`
	Reference       string    `json:"reference"`
	AmountKobo      int64     `json:"amount_kobo"`
	OccurredAt      time.Time `json:"occurred_at"`
	Description     string    `json:"description"`
	DestinationName string    `json:"destination_name"`
	RuleName        string    `json:"rule_name"`
}

type Notification struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	Read      bool      `json:"read"`
	CreatedAt time.Time `json:"created_at"`
}

// Bundle is the whole export. Slices are never null, so a reader can loop
// over them without checking.
type Bundle struct {
	ExportedAt             time.Time      `json:"exported_at"`
	Currency               string         `json:"currency"`
	Account                Account        `json:"account"`
	Profile                *Profile       `json:"profile"`
	VerificationStatus     string         `json:"verification_status"`
	SalaryAccount          *SalaryAccount `json:"salary_account"`
	Wallets                []Wallet       `json:"wallets"`
	Beneficiaries          []Beneficiary  `json:"beneficiaries"`
	Rules                  []Rule         `json:"rules"`
	Transactions           []Transaction  `json:"transactions"`
	TransactionsTruncated  bool           `json:"transactions_truncated"`
	Notifications          []Notification `json:"notifications"`
	NotificationsTruncated bool           `json:"notifications_truncated"`
	Excluded               []string       `json:"not_included"`
}

// Export builds the signed-in user's export.
func (s *Service) Export(ctx context.Context, p identity.Principal) (Bundle, error) {
	if p.UserID == "" {
		return Bundle{}, identity.ErrUnauthenticated
	}
	b := Bundle{Currency: "NGN", Excluded: Excluded}

	rec, err := s.Users.Recipient(ctx, p.UserID)
	if err != nil {
		return Bundle{}, fmt.Errorf("export account: %w", err)
	}
	first, last, err := s.Users.Names(ctx, p.UserID)
	if err != nil {
		return Bundle{}, fmt.Errorf("export account: %w", err)
	}
	b.Account = Account{Email: rec.Email, FirstName: first, LastName: last}

	pr, found, err := s.Profiles.Get(ctx, p)
	if err != nil {
		return Bundle{}, fmt.Errorf("export profile: %w", err)
	}
	if found {
		j := &Profile{Country: pr.Country, Phone: pr.Phone}
		if pr.ExpectedSalaryDay > 0 {
			d := pr.ExpectedSalaryDay
			j.ExpectedSalaryDay = &d
		}
		b.Profile = j
	}

	st, err := s.Verification.Status(ctx, p.UserID)
	if err != nil {
		return Bundle{}, fmt.Errorf("export verification: %w", err)
	}
	b.VerificationStatus = string(st)

	switch acct, err := s.Salary.Get(ctx, p); {
	case errors.Is(err, salaryacct.ErrNotFound):
	case err != nil:
		return Bundle{}, fmt.Errorf("export salary account: %w", err)
	default:
		b.SalaryAccount = &SalaryAccount{AccountNumber: acct.Number, BankName: acct.BankName, AccountName: acct.AccountName}
	}

	if err := s.catalog(ctx, p, &b); err != nil {
		return Bundle{}, err
	}
	if err := s.history(ctx, p, &b); err != nil {
		return Bundle{}, err
	}

	b.ExportedAt = s.Clock.Now().UTC()
	if err := s.Audit.Record(ctx, p.UserID, audit.DataExported, audit.Meta{
		"transactions": len(b.Transactions), "notifications": len(b.Notifications),
	}); err != nil && s.AuditFailed != nil {
		s.AuditFailed(audit.DataExported, err)
	}
	return b, nil
}

func (s *Service) catalog(ctx context.Context, p identity.Principal, b *Bundle) error {
	ws, err := s.Catalog.ListWallets(ctx, p)
	if err != nil {
		return fmt.Errorf("export wallets: %w", err)
	}
	b.Wallets = make([]Wallet, 0, len(ws))
	for _, w := range ws {
		b.Wallets = append(b.Wallets, Wallet{ID: w.ID, Name: w.Name, Category: string(w.Category), TargetKobo: int64(w.Target),
			BalanceKobo: int64(w.Balance), Description: w.Description, CreatedAt: w.CreatedAt})
	}
	bs, err := s.Catalog.ListBeneficiaries(ctx, p)
	if err != nil {
		return fmt.Errorf("export beneficiaries: %w", err)
	}
	b.Beneficiaries = make([]Beneficiary, 0, len(bs))
	for _, x := range bs {
		b.Beneficiaries = append(b.Beneficiaries, Beneficiary{ID: x.ID, Name: x.Name, Category: string(x.Category), BankCode: x.BankCode,
			BankName: x.BankName, AccountMasked: x.MaskedAccount(), AccountName: x.AccountName, Narration: x.Narration, CreatedAt: x.CreatedAt})
	}
	rs, err := s.Catalog.ListRules(ctx, p)
	if err != nil {
		return fmt.Errorf("export rules: %w", err)
	}
	b.Rules = make([]Rule, 0, len(rs))
	for _, r := range rs {
		b.Rules = append(b.Rules, Rule{ID: r.ID, Name: r.Name, DestinationType: string(r.DestinationType), DestinationID: r.DestinationID,
			Method: string(r.Method), AmountKobo: int64(r.Amount), BPS: r.BPS, Priority: r.Priority, Status: string(r.Status), CreatedAt: r.CreatedAt})
	}
	return nil
}

func (s *Service) history(ctx context.Context, p identity.Principal, b *Bundle) error {
	b.Transactions = []Transaction{}
	for offset := 0; ; offset += pageSize {
		pg, err := s.Transactions.List(ctx, p, transactions.Filter{}, pageSize, offset)
		if err != nil {
			return fmt.Errorf("export transactions: %w", err)
		}
		for _, t := range pg.Items {
			if len(b.Transactions) == MaxTransactions {
				b.TransactionsTruncated = true
				break
			}
			b.Transactions = append(b.Transactions, Transaction{ID: t.ID, Type: t.Type, Status: t.Status, Reference: t.Reference,
				AmountKobo: t.AmountKobo, OccurredAt: t.OccurredAt, Description: t.Description, DestinationName: t.DestinationName, RuleName: t.RuleName})
		}
		if b.TransactionsTruncated || !pg.HasMore {
			break
		}
	}

	b.Notifications = []Notification{}
	for offset := 0; ; offset += pageSize {
		pg, err := s.Notifications.List(ctx, p, false, pageSize, offset)
		if err != nil {
			return fmt.Errorf("export notifications: %w", err)
		}
		for _, n := range pg.Items {
			if len(b.Notifications) == MaxNotifications {
				b.NotificationsTruncated = true
				break
			}
			b.Notifications = append(b.Notifications, Notification{ID: n.ID, Kind: n.Kind, Title: n.Title, Body: n.Body, Read: n.Read, CreatedAt: n.CreatedAt})
		}
		if b.NotificationsTruncated || !pg.HasMore {
			break
		}
	}
	return nil
}
