package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/history"
	"paysplit/internal/money"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/runnow"
)

// HistoryStore reads a user's credits and how each was split.
type HistoryStore struct{ q *sqlcgen.Queries }

var _ history.Store = (*HistoryStore)(nil)

func NewHistoryStore(pool *pgxpool.Pool) *HistoryStore { return &HistoryStore{q: sqlcgen.New(pool)} }

func (s *HistoryStore) ListCredits(ctx context.Context, userID string, limit, offset int) ([]history.CreditRow, error) {
	rows, err := s.q.ListHistoryCredits(ctx, sqlcgen.ListHistoryCreditsParams{UserID: userID, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, fmt.Errorf("list credits: %w", err)
	}
	out := make([]history.CreditRow, 0, len(rows))
	for _, r := range rows {
		c := history.CreditRow{ID: r.ID, AmountKobo: r.AmountKobo, SettledAt: r.SettledAt.Time}
		if r.ExecutionID != nil {
			c.ExecutionID = *r.ExecutionID
			if r.ExecutionStatus != nil {
				c.Status = *r.ExecutionStatus
			}
			if r.ExecutionSource != nil {
				c.Source = *r.ExecutionSource
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func (s *HistoryStore) ListLines(ctx context.Context, userID string, executionIDs []string) ([]history.LineRow, error) {
	rows, err := s.q.ListHistoryLines(ctx, sqlcgen.ListHistoryLinesParams{UserID: userID, ExecutionIds: executionIDs})
	if err != nil {
		return nil, fmt.Errorf("list execution lines: %w", err)
	}
	out := make([]history.LineRow, 0, len(rows))
	for _, r := range rows {
		l := history.LineRow{
			ExecutionID: r.ExecutionID, RuleName: r.RuleName, DestinationType: r.DestinationType, DestinationName: r.DestinationName,
			Priority: int(r.Priority), RequestedKobo: r.RequestedKobo, AvailableKobo: r.AvailableKobo, Status: r.Status,
			SkipReason: r.SkipReason.String,
		}
		if r.CompletedAt.Valid {
			t := r.CompletedAt.Time
			l.CompletedAt = &t
		}
		out = append(out, l)
	}
	return out, nil
}

// Unsplit implements runnow.Credits: credits with no execution, oldest first.
func (s *HistoryStore) Unsplit(ctx context.Context, userID string) ([]runnow.Credit, error) {
	rows, err := s.q.ListUnsplitCredits(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list unsplit credits: %w", err)
	}
	out := make([]runnow.Credit, 0, len(rows))
	for _, r := range rows {
		out = append(out, runnow.Credit{ID: r.ID, Amount: money.Kobo(r.AmountKobo), SettledAt: r.SettledAt.Time})
	}
	return out, nil
}

// SalaryBalance implements dashboard.Balances: the salary ledger account balance.
func (s *HistoryStore) SalaryBalance(ctx context.Context, userID string) (int64, error) {
	n, err := s.q.SalaryAccountBalance(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("salary balance: %w", err)
	}
	return n, nil
}

// WalletTotal implements dashboard.Balances: all live wallets together.
func (s *HistoryStore) WalletTotal(ctx context.Context, userID string) (int64, error) {
	n, err := s.q.WalletsTotalBalance(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("wallet total: %w", err)
	}
	return n, nil
}
