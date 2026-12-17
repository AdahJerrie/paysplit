package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres/sqlcgen"
)

// IdentifierVault keeps the encrypted BVN or NIN that passed verification.
// It stores and returns the envelope exactly as given: encrypting and
// decrypting is the caller's job (internal/secret), so this file never sees
// the number.
type IdentifierVault struct {
	q    *sqlcgen.Queries
	pool *pgxpool.Pool
}

var _ kyc.Vault = (*IdentifierVault)(nil)

func NewIdentifierVault(pool *pgxpool.Pool) *IdentifierVault {
	return &IdentifierVault{q: sqlcgen.New(pool), pool: pool}
}

// Save stores the envelope and its blind-index hash. A number already held by
// another user is refused with kyc.ErrIdentifierInUse (the unique index is the
// final word, so two requests racing for one number cannot both win).
func (v *IdentifierVault) Save(ctx context.Context, userID string, t kyc.IDType, encrypted, hash string) error {
	err := v.q.UpsertKYCIdentifier(ctx, sqlcgen.UpsertKYCIdentifierParams{UserID: userID, IDType: string(t), IDEnc: encrypted, IDHash: hash})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "kyc_identifiers_id_hash_key" {
		return kyc.ErrIdentifierInUse
	}
	if err != nil {
		return fmt.Errorf("save identifier: %w", err)
	}
	return nil
}

// Taken reports whether a different user already holds this number.
func (v *IdentifierVault) Taken(ctx context.Context, userID string, t kyc.IDType, hash string) (bool, error) {
	var n int
	err := v.pool.QueryRow(ctx, `SELECT count(*) FROM kyc_identifiers WHERE id_type = $1 AND id_hash = $2 AND user_id <> $3::uuid`,
		string(t), hash, userID).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("check identifier: %w", err)
	}
	return n > 0, nil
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
