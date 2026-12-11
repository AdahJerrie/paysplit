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
type SalaryStore struct{ q *sqlcgen.Queries }

var _ salaryacct.Store = (*SalaryStore)(nil)

func NewSalaryStore(pool *pgxpool.Pool) *SalaryStore { return &SalaryStore{q: sqlcgen.New(pool)} }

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
// that is stored. Two requests that race both get the same answer.
func (s *SalaryStore) Save(ctx context.Context, userID string, a salaryacct.Account) (salaryacct.Account, error) {
	r, err := s.q.InsertSalaryAccount(ctx, sqlcgen.InsertSalaryAccountParams{
		UserID: userID, AccountNumber: a.Number, BankCode: a.BankCode, BankName: a.BankName, AccountName: a.AccountName,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return s.Get(ctx, userID)
	}
	if err != nil {
		return salaryacct.Account{}, fmt.Errorf("save salary account: %w", err)
	}
	return toAccount(r), nil
}
