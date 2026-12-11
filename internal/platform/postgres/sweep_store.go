package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/sweep"
)

// SweepStore finds credits the missed-run sweep can split.
type SweepStore struct{ q *sqlcgen.Queries }

var _ sweep.Store = (*SweepStore)(nil)

func NewSweepStore(pool *pgxpool.Pool) *SweepStore { return &SweepStore{q: sqlcgen.New(pool)} }

func (s *SweepStore) Unsplit(ctx context.Context, notBefore, notAfter time.Time, limit int) ([]sweep.Candidate, error) {
	rows, err := s.q.ListSweepCandidates(ctx, sqlcgen.ListSweepCandidatesParams{
		SettledAt:   pgtype.Timestamptz{Time: notBefore, Valid: true},
		SettledAt_2: pgtype.Timestamptz{Time: notAfter, Valid: true},
		Limit:       int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list sweep candidates: %w", err)
	}
	out := make([]sweep.Candidate, 0, len(rows))
	for _, r := range rows {
		out = append(out, sweep.Candidate{CreditID: r.ID, UserID: r.UserID, SettledAt: r.SettledAt.Time})
	}
	return out, nil
}
