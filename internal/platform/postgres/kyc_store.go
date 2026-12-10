package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres/sqlcgen"
)

// KYCStore is kyc.Profiles on PostgreSQL.
type KYCStore struct{ pool *pgxpool.Pool }

var _ kyc.Profiles = (*KYCStore)(nil)

func NewKYCStore(pool *pgxpool.Pool) *KYCStore { return &KYCStore{pool: pool} }

func toProfile(r sqlcgen.KycProfile) kyc.Profile {
	return kyc.Profile{
		UserID: r.UserID, Identity: kyc.Check(r.IdentityCheck), Liveness: kyc.Check(r.LivenessCheck),
		Status: kyc.Status(r.Status), IdentityRef: r.IdentityRef, LivenessRef: r.LivenessRef,
	}
}

func (s *KYCStore) Get(ctx context.Context, userID string) (kyc.Profile, error) {
	r, err := sqlcgen.New(s.pool).GetKYCProfile(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return kyc.Profile{}, kyc.ErrNoProfile
	}
	if err != nil {
		return kyc.Profile{}, fmt.Errorf("get kyc profile: %w", err)
	}
	return toProfile(r), nil
}

// Update locks the user's row for the length of the transaction, so an
// identity result and a liveness result arriving together are applied one
// after the other. A change of status is written to the audit log in the same
// transaction. A user with no row yet gets one, and fn sees the zero Profile.
func (s *KYCStore) Update(ctx context.Context, userID string, fn func(kyc.Profile) kyc.Profile) (kyc.Profile, kyc.Profile, error) {
	var before, after kyc.Profile
	err := RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		_, err := q.InsertKYCProfileIfAbsent(ctx, userID)
		created := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("create kyc profile: %w", err)
		}
		row, err := q.LockKYCProfile(ctx, userID)
		if err != nil {
			return fmt.Errorf("lock kyc profile: %w", err)
		}
		current := toProfile(row)
		before = current
		if created {
			before = kyc.Profile{}
		}
		after = fn(before)
		after.UserID = userID
		if err := q.UpdateKYCProfile(ctx, sqlcgen.UpdateKYCProfileParams{
			UserID: userID, IdentityCheck: string(after.Identity), LivenessCheck: string(after.Liveness),
			Status: string(after.Status), IdentityRef: after.IdentityRef, LivenessRef: after.LivenessRef,
		}); err != nil {
			return fmt.Errorf("update kyc profile: %w", err)
		}
		if before.Status == after.Status {
			return nil
		}
		meta, err := json.Marshal(map[string]any{"from": string(before.Status), "to": string(after.Status)})
		if err != nil {
			return err
		}
		return q.InsertAudit(ctx, sqlcgen.InsertAuditParams{ActorID: &userID, Action: "kyc_status_changed", Metadata: meta})
	})
	if err != nil {
		return kyc.Profile{}, kyc.Profile{}, err
	}
	return before, after, nil
}
