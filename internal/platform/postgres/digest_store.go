package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/digest"
	"paysplit/internal/email"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/split"
)

// DigestStore is digest.Store on PostgreSQL.
type DigestStore struct{ q *sqlcgen.Queries }

var _ digest.Store = (*DigestStore)(nil)

func NewDigestStore(pool *pgxpool.Pool) *DigestStore { return &DigestStore{q: sqlcgen.New(pool)} }

func (s *DigestStore) MonthlySummaries(ctx context.Context, from, to time.Time, afterID string, limit int) ([]digest.Summary, error) {
	rows, err := s.q.MonthlySummaries(ctx, sqlcgen.MonthlySummariesParams{
		From: pgtype.Timestamptz{Time: from, Valid: true}, To: pgtype.Timestamptz{Time: to, Valid: true},
		AfterID: orNil(afterID), Limit: int32(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("monthly summaries: %w", err)
	}
	out := make([]digest.Summary, 0, len(rows))
	for _, r := range rows {
		out = append(out, digest.Summary{UserID: r.UserID, ReceivedKobo: r.ReceivedKobo, Credits: int(r.Credits), MovedKobo: r.MovedKobo})
	}
	return out, nil
}

func (s *DigestStore) ReminderUsers(ctx context.Context, day int, lastDay bool, afterID string, limit int) ([]string, error) {
	ids, err := s.q.ReminderUsers(ctx, sqlcgen.ReminderUsersParams{Day: int32(day), LastDay: lastDay, AfterID: orNil(afterID), Limit: int32(limit)})
	if err != nil {
		return nil, fmt.Errorf("reminder users: %w", err)
	}
	return ids, nil
}

// Enqueue queues one email; a repeated key is one message.
func (s *DigestStore) Enqueue(ctx context.Context, key string, j email.Job) error {
	payload, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return s.q.EnqueueOutbox(ctx, sqlcgen.EnqueueOutboxParams{Topic: split.TopicEmail, IdempotencyKey: key, Payload: payload})
}

// orNil turns "start from the beginning" into the smallest uuid, so a keyset
// query needs no special case for the first page.
func orNil(afterID string) string {
	if afterID == "" {
		return "00000000-0000-0000-0000-000000000000"
	}
	return afterID
}
