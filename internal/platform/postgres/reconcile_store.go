package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/money"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/reconcile"
)

// ReconcileStore is reconcile.Store on PostgreSQL. Ages are measured by the
// database's clock.
type ReconcileStore struct{ q *sqlcgen.Queries }

var _ reconcile.Store = (*ReconcileStore)(nil)

func NewReconcileStore(pool *pgxpool.Pool) *ReconcileStore {
	return &ReconcileStore{q: sqlcgen.New(pool)}
}

const nilUUID = "00000000-0000-0000-0000-000000000000"

func (s *ReconcileStore) StalePending(ctx context.Context, minAge time.Duration, afterID string, limit int) ([]reconcile.PendingLine, error) {
	if afterID == "" {
		afterID = nilUUID
	}
	rows, err := s.q.ListStalePendingTransfers(ctx, sqlcgen.ListStalePendingTransfersParams{
		MinAgeSeconds: minAge.Seconds(), AfterID: afterID, RowLimit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("list stale pending transfers: %w", err)
	}
	out := make([]reconcile.PendingLine, len(rows))
	for i, r := range rows {
		out[i] = reconcile.PendingLine{
			LineID: r.LineID, ExecutionID: r.ExecutionID, UserID: r.UserID, Reference: r.Reference,
			Amount:  money.Kobo(r.RequestedKobo),
			Age:     time.Duration(r.AgeSeconds * float64(time.Second)),
			Message: reconcile.MessageStatus(r.MessageStatus),
		}
	}
	return out, nil
}

func (s *ReconcileStore) UnreportedReversals(ctx context.Context, limit int) ([]reconcile.Reversal, error) {
	rows, err := s.q.ListUnreportedReversals(ctx, int32(limit))
	if err != nil {
		return nil, fmt.Errorf("list unreported reversals: %w", err)
	}
	out := make([]reconcile.Reversal, len(rows))
	for i, r := range rows {
		out[i] = reconcile.Reversal{EventID: r.EventID, Reference: r.Reference}
	}
	return out, nil
}

// RecordIssue inserts one row per (kind, reference); a repeat changes nothing.
func (s *ReconcileStore) RecordIssue(ctx context.Context, i reconcile.Issue) error {
	var line *string
	if i.LineID != "" {
		line = &i.LineID
	}
	if err := s.q.InsertReconciliationIssue(ctx, sqlcgen.InsertReconciliationIssueParams{
		Kind: string(i.Kind), Reference: i.Reference, LineID: line, Detail: i.Detail,
	}); err != nil {
		return fmt.Errorf("record reconciliation issue: %w", err)
	}
	return nil
}
