package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/transactions"
)

// TransactionStore reads a user's flat transaction list.
type TransactionStore struct{ q *sqlcgen.Queries }

var _ transactions.Store = (*TransactionStore)(nil)

func NewTransactionStore(pool *pgxpool.Pool) *TransactionStore {
	return &TransactionStore{q: sqlcgen.New(pool)}
}

func ts(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// likeEscape makes the user's search text literal inside ILIKE (escape char \).
var likeEscape = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func (s *TransactionStore) run(ctx context.Context, userID, id string, q transactions.Query, limit, offset int) ([]transactions.Tx, error) {
	rows, err := s.q.ListTransactions(ctx, sqlcgen.ListTransactionsParams{
		UserID: userID, Type: q.Type, Status: q.Status, DestinationID: q.DestinationID,
		FromTime: ts(q.From), UntilTime: ts(q.Until), Search: likeEscape.Replace(q.Search), ID: id,
		Limit: int32(limit), Offset: int32(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("list transactions: %w", err)
	}
	out := make([]transactions.Tx, 0, len(rows))
	for _, r := range rows {
		out = append(out, transactions.Tx{ID: r.ID, Type: r.Type, Status: r.Status, Reference: r.Reference, AmountKobo: r.AmountKobo,
			OccurredAt: r.OccurredAt.Time, Description: r.Description, DestinationID: r.DestinationID, DestinationName: r.DestinationName,
			CreditID: r.CreditID, RuleName: r.RuleName, ExecutionID: r.ExecutionID})
	}
	return out, nil
}

func (s *TransactionStore) List(ctx context.Context, userID string, q transactions.Query, limit, offset int) ([]transactions.Tx, error) {
	return s.run(ctx, userID, "", q, limit, offset)
}

func (s *TransactionStore) Get(ctx context.Context, userID, id string) (transactions.Tx, error) {
	if id == "" {
		return transactions.Tx{}, transactions.ErrNotFound
	}
	rows, err := s.run(ctx, userID, id, transactions.Query{}, 1, 0)
	if err != nil {
		return transactions.Tx{}, err
	}
	if len(rows) == 0 {
		return transactions.Tx{}, transactions.ErrNotFound
	}
	return rows[0], nil
}
