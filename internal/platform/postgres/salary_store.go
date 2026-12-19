package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/salaryacct"
)

// SalaryStore keeps each user's reserved bank account.
type SalaryStore struct {
	pool *pgxpool.Pool
	q    *sqlcgen.Queries
	// provider is recorded with each new account. HePaid unless changed.
	provider string
}

var _ salaryacct.Store = (*SalaryStore)(nil)

func NewSalaryStore(pool *pgxpool.Pool) *SalaryStore {
	return &SalaryStore{pool: pool, q: sqlcgen.New(pool), provider: "hepaid"}
}

// ForProvider returns a store that records the given provider name ("hepaid"; "monnify"
// survives only on rows written before it was retired) with the accounts it creates.
func (s *SalaryStore) ForProvider(name string) *SalaryStore {
	c := *s
	c.provider = name
	return &c
}

func toAccount(r sqlcgen.SalaryAccount) salaryacct.Account {
	return salaryacct.Account{Number: r.AccountNumber, BankCode: r.BankCode, BankName: r.BankName, AccountName: r.AccountName}
}

func (s *SalaryStore) Get(ctx context.Context, userID string) (salaryacct.Account, error) {
	r, err := s.q.GetSalaryAccount(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return salaryacct.Account{}, salaryacct.ErrNotFound
	}
	if err != nil {
		return salaryacct.Account{}, fmt.Errorf("get salary account: %w", err)
	}
	return toAccount(r), nil
}

// Save stores the account unless the user already has one, and returns the one
// that is stored. Two requests that race both get the same answer. In the same
// transaction it opens the user's salary and in-flight ledger accounts (if they
// are missing), because a pay-in cannot be booked without them.
func (s *SalaryStore) Save(ctx context.Context, userID string, a salaryacct.Account) (salaryacct.Account, error) {
	var out salaryacct.Account
	err := RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.EnsureUserSalaryLedgerAccounts(ctx, userID); err != nil {
			return fmt.Errorf("open ledger accounts: %w", err)
		}
		r, err := q.InsertSalaryAccount(ctx, sqlcgen.InsertSalaryAccountParams{
			UserID: userID, AccountNumber: a.Number, BankCode: a.BankCode, BankName: a.BankName, AccountName: a.AccountName, Provider: s.provider,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			r, err = q.GetSalaryAccount(ctx, userID)
		}
		if err != nil {
			return fmt.Errorf("save salary account: %w", err)
		}
		out = toAccount(r)
		return nil
	})
	if err != nil {
		return salaryacct.Account{}, err
	}
	return out, nil
}
