package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres/sqlcgen"
)

// LivenessSessionStore is kyc.LivenessSessions on PostgreSQL.
type LivenessSessionStore struct{ pool *pgxpool.Pool }

var _ kyc.LivenessSessions = (*LivenessSessionStore)(nil)

func NewLivenessSessionStore(pool *pgxpool.Pool) *LivenessSessionStore {
	return &LivenessSessionStore{pool: pool}
}

// Open closes the user's open session as replaced and records the new one, in
// one transaction. Two starts for one user take turns on an advisory lock, so
// the one-open-session rule never turns a race into an error.
func (s *LivenessSessionStore) Open(ctx context.Context, userID, providerSessionID string) error {
	return RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kyc-liveness:' || $1::text, 0))`, userID); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		q := sqlcgen.New(tx)
		if err := q.CloseOpenLivenessSessions(ctx, userID); err != nil {
			return fmt.Errorf("close open liveness sessions: %w", err)
		}
		if err := q.InsertLivenessSession(ctx, sqlcgen.InsertLivenessSessionParams{UserID: userID, ProviderSessionID: providerSessionID}); err != nil {
			return fmt.Errorf("insert liveness session: %w", err)
		}
		return nil
	})
}

// Current is the user's open session, or kyc.ErrNoLivenessSession.
func (s *LivenessSessionStore) Current(ctx context.Context, userID string) (kyc.LivenessRecord, error) {
	r, err := sqlcgen.New(s.pool).GetOpenLivenessSession(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return kyc.LivenessRecord{}, kyc.ErrNoLivenessSession
	}
	if err != nil {
		return kyc.LivenessRecord{}, fmt.Errorf("get liveness session: %w", err)
	}
	return kyc.LivenessRecord{ID: r.ID, ProviderID: r.ProviderSessionID}, nil
}

// Close ends a session with an outcome; closing a closed session changes nothing.
func (s *LivenessSessionStore) Close(ctx context.Context, id, outcome string) error {
	err := sqlcgen.New(s.pool).CloseLivenessSession(ctx, sqlcgen.CloseLivenessSessionParams{ID: id, Outcome: pgtype.Text{String: outcome, Valid: true}})
	if err != nil {
		return fmt.Errorf("close liveness session: %w", err)
	}
	return nil
}
