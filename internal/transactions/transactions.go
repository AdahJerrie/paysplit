// Package transactions presents a user's money movements as one flat list:
// salary received, allocations to wallets, and transfers to beneficiaries. It
// also gives a transaction's detail, its receipt, and a statement for a
// period. Every view comes from the same store query, so they always agree.
// No SQL or HTTP code lives here.
package transactions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"paysplit/internal/identity"
)

const (
	DefaultLimit = 20
	MaxLimit     = 100
	// MaxStatementRows bounds one statement; a longer period must be split.
	MaxStatementRows = 5000
	// MaxStatementDays bounds the period of one statement.
	MaxStatementDays = 366
)

const (
	TypeSalaryReceived      = "salary_received"
	TypeWalletAllocation    = "wallet_allocation"
	TypeBeneficiaryTransfer = "beneficiary_transfer"
	// TypeWalletToSalary is money moved from a wallet back to the salary account.
	TypeWalletToSalary = "wallet_to_salary"

	StatusPending    = "pending"
	StatusSuccessful = "successful"
	StatusFailed     = "failed"
	StatusReversed   = "reversed"
)

var (
	// ErrNotFound means there is no such transaction for this user.
	ErrNotFound = errors.New("transaction not found")
	// ErrNoReceipt means the transaction has not succeeded, so it has no receipt.
	ErrNoReceipt = errors.New("a receipt exists only for a successful transaction")
	// ErrTooLarge means a statement period holds more rows than one statement may.
	ErrTooLarge = errors.New("statement period is too large, choose a shorter one")

	types    = map[string]bool{TypeSalaryReceived: true, TypeWalletAllocation: true, TypeBeneficiaryTransfer: true, TypeWalletToSalary: true}
	statuses = map[string]bool{StatusPending: true, StatusSuccessful: true, StatusFailed: true, StatusReversed: true}
)

// Tx is one movement. AmountKobo is always positive; Type says the direction.
type Tx struct {
	ID              string
	Type            string
	Status          string
	Reference       string
	AmountKobo      int64
	OccurredAt      time.Time
	Description     string
	DestinationID   string
	DestinationName string
	CreditID        string
	RuleName        string
	ExecutionID     string
}

// Filter narrows the list. From and To are calendar dates, both inclusive; the
// service turns them into a half-open time range.
type Filter struct {
	Type          string
	Status        string
	DestinationID string
	From, To      *time.Time
	Query         string
}

// Query is a Filter ready for the store: a half-open time range.
type Query struct {
	Type, Status, DestinationID, Search string
	From, Until                         *time.Time
}

type Store interface {
	// List returns matching transactions newest first.
	List(ctx context.Context, userID string, q Query, limit, offset int) ([]Tx, error)
	// Get returns one transaction of this user, or ErrNotFound.
	Get(ctx context.Context, userID, id string) (Tx, error)
}

type Service struct{ Store Store }

// wat is West Africa Time, a fixed UTC+1; Nigeria has no daylight saving.
var wat = time.FixedZone("WAT", 3600)

// Date reads YYYY-MM-DD as a calendar date in Lagos.
func Date(s string) (time.Time, error) {
	t, err := time.ParseInLocation("2006-01-02", s, wat)
	if err != nil {
		return time.Time{}, fmt.Errorf("use the format YYYY-MM-DD")
	}
	return t, nil
}

func toQuery(f Filter) (Query, error) {
	bad := map[string]string{}
	if f.Type != "" && !types[f.Type] {
		bad["type"] = "use salary_received, wallet_allocation, beneficiary_transfer or wallet_to_salary"
	}
	if f.Status != "" && !statuses[f.Status] {
		bad["status"] = "use pending, successful, failed or reversed"
	}
	if f.From != nil && f.To != nil && f.To.Before(*f.From) {
		bad["to"] = "must not be before from"
	}
	if len(f.Query) > 100 {
		bad["q"] = "use at most 100 characters"
	}
	if len(bad) > 0 {
		return Query{}, &identity.ValidationError{Fields: bad}
	}
	q := Query{Type: f.Type, Status: f.Status, DestinationID: f.DestinationID, Search: strings.TrimSpace(f.Query)}
	if f.From != nil {
		d := f.From.In(wat)
		from := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, wat)
		q.From = &from
	}
	if f.To != nil {
		d := f.To.In(wat)
		until := time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, wat)
		q.Until = &until
	}
	return q, nil
}

// Page is one page of transactions.
type Page struct {
	Items   []Tx
	Limit   int
	Offset  int
	HasMore bool
}

func (s *Service) List(ctx context.Context, p identity.Principal, f Filter, limit, offset int) (Page, error) {
	if p.UserID == "" {
		return Page{}, identity.ErrUnauthenticated
	}
	q, err := toQuery(f)
	if err != nil {
		return Page{}, err
	}
	rows, err := s.Store.List(ctx, p.UserID, q, limit+1, offset)
	if err != nil {
		return Page{}, err
	}
	pg := Page{Items: rows, Limit: limit, Offset: offset}
	if len(rows) > limit {
		pg.HasMore = true
		pg.Items = rows[:limit]
	}
	if pg.Items == nil {
		pg.Items = []Tx{}
	}
	return pg, nil
}

func (s *Service) Get(ctx context.Context, p identity.Principal, id string) (Tx, error) {
	if p.UserID == "" {
		return Tx{}, identity.ErrUnauthenticated
	}
	return s.Store.Get(ctx, p.UserID, id)
}

// Receipt is the record of one successful transaction.
type Receipt struct {
	Number    string // the transaction reference
	Tx        Tx
	IssuedFor string // "salary received", "wallet allocation" or "transfer"
}

func (s *Service) Receipt(ctx context.Context, p identity.Principal, id string) (Receipt, error) {
	t, err := s.Get(ctx, p, id)
	if err != nil {
		return Receipt{}, err
	}
	if t.Status != StatusSuccessful {
		return Receipt{}, ErrNoReceipt
	}
	kind := map[string]string{TypeSalaryReceived: "salary received", TypeWalletAllocation: "wallet allocation", TypeBeneficiaryTransfer: "transfer", TypeWalletToSalary: "wallet to salary movement"}[t.Type]
	return Receipt{Number: t.Reference, Tx: t, IssuedFor: kind}, nil
}

// Statement is every transaction in a period with totals that reconcile to its rows.
type Statement struct {
	From, To       time.Time // inclusive dates
	Rows           []Tx      // oldest first
	TotalReceived  int64     // successful salary received
	TotalAllocated int64     // successful wallet allocations and transfers
	Pending        int64     // allocations and transfers still pending
	TotalMovedBack int64     // successful moves from wallets back to the salary account
}

func (s *Service) Statement(ctx context.Context, p identity.Principal, from, to time.Time) (Statement, error) {
	if p.UserID == "" {
		return Statement{}, identity.ErrUnauthenticated
	}
	if to.Before(from) {
		return Statement{}, &identity.ValidationError{Fields: map[string]string{"to": "must not be before from"}}
	}
	if to.Sub(from) > time.Duration(MaxStatementDays)*24*time.Hour {
		return Statement{}, &identity.ValidationError{Fields: map[string]string{"to": fmt.Sprintf("a statement covers at most %d days", MaxStatementDays)}}
	}
	q, err := toQuery(Filter{From: &from, To: &to})
	if err != nil {
		return Statement{}, err
	}
	rows, err := s.Store.List(ctx, p.UserID, q, MaxStatementRows+1, 0)
	if err != nil {
		return Statement{}, err
	}
	if len(rows) > MaxStatementRows {
		return Statement{}, ErrTooLarge
	}
	st := Statement{From: from, To: to, Rows: make([]Tx, 0, len(rows))}
	for i := len(rows) - 1; i >= 0; i-- { // oldest first
		r := rows[i]
		st.Rows = append(st.Rows, r)
		switch {
		case r.Type == TypeSalaryReceived && r.Status == StatusSuccessful:
			st.TotalReceived += r.AmountKobo
		case r.Type == TypeWalletToSalary && r.Status == StatusSuccessful:
			st.TotalMovedBack += r.AmountKobo
		case r.Type == TypeWalletToSalary:
			// not successful: counts in no total
		case r.Type != TypeSalaryReceived && r.Status == StatusSuccessful:
			st.TotalAllocated += r.AmountKobo
		case r.Type != TypeSalaryReceived && r.Status == StatusPending:
			st.Pending += r.AmountKobo
		}
	}
	return st, nil
}
