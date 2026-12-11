package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/email"
	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres/sqlcgen"
)

// UserDirectory is email.Users on PostgreSQL.
type UserDirectory struct{ q *sqlcgen.Queries }

var (
	_ email.Users    = (*UserDirectory)(nil)
	_ kyc.NameSource = (*UserDirectory)(nil)
)

func NewUserDirectory(pool *pgxpool.Pool) *UserDirectory { return &UserDirectory{q: sqlcgen.New(pool)} }

func (d *UserDirectory) Recipient(ctx context.Context, userID string) (email.Recipient, error) {
	u, err := d.q.GetUserByID(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return email.Recipient{}, email.ErrUserNotFound
	}
	if err != nil {
		return email.Recipient{}, err
	}
	return email.Recipient{Email: u.Email, FirstName: u.FirstName}, nil
}

// Names returns the first and last name a user registered with.
func (d *UserDirectory) Names(ctx context.Context, userID string) (string, string, error) {
	u, err := d.q.GetUserByID(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", kyc.ErrInvalidInput
	}
	if err != nil {
		return "", "", err
	}
	return u.FirstName, u.LastName, nil
}
