package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres/sqlcgen"
)

// IdentifierVault keeps the encrypted BVN or NIN that passed verification.
// It stores and returns the envelope exactly as given: encrypting and
// decrypting is the caller's job (internal/secret), so this file never sees
// the number.
type IdentifierVault struct{ q *sqlcgen.Queries }

var _ kyc.Vault = (*IdentifierVault)(nil)

func NewIdentifierVault(pool *pgxpool.Pool) *IdentifierVault {
	return &IdentifierVault{q: sqlcgen.New(pool)}
}

func (v *IdentifierVault) Save(ctx context.Context, userID string, t kyc.IDType, encrypted string) error {
	if err := v.q.UpsertKYCIdentifier(ctx, sqlcgen.UpsertKYCIdentifierParams{UserID: userID, IDType: string(t), IDEnc: encrypted}); err != nil {
		return fmt.Errorf("save identifier: %w", err)
	}
	return nil
}

// Load returns the stored envelope, or kyc.ErrNoIdentifier.
func (v *IdentifierVault) Load(ctx context.Context, userID string) (kyc.IDType, string, error) {
	r, err := v.q.GetKYCIdentifier(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", kyc.ErrNoIdentifier
	}
	if err != nil {
		return "", "", fmt.Errorf("load identifier: %w", err)
	}
	return kyc.IDType(r.IDType), r.IDEnc, nil
}
