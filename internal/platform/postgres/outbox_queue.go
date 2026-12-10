package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/split"
	"paysplit/internal/worker"
)

// OutboxQueue is worker.Queue on PostgreSQL.
type OutboxQueue struct{ q *sqlcgen.Queries }

var _ worker.Queue = (*OutboxQueue)(nil)

func NewOutboxQueue(pool *pgxpool.Pool) *OutboxQueue { return &OutboxQueue{q: sqlcgen.New(pool)} }

// Claim is a single UPDATE ... FOR UPDATE SKIP LOCKED, so two workers never
// get the same message, and a message whose lease ran out is handed out again.
func (o *OutboxQueue) Claim(ctx context.Context, topics []string, now time.Time, lease time.Duration) (worker.Message, bool, error) {
	until := now.Add(lease)
	m, err := o.q.ClaimOutbox(ctx, sqlcgen.ClaimOutboxParams{
		LeaseUntil: timestamptz(&until), Topics: topics, Now: timestamptz(&now),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return worker.Message{}, false, nil
	}
	if err != nil {
		return worker.Message{}, false, fmt.Errorf("claim outbox: %w", err)
	}
	return worker.Message{ID: m.ID, Topic: m.Topic, Key: m.IdempotencyKey, Payload: m.Payload, Attempts: int(m.Attempts)}, true, nil
}

func (o *OutboxQueue) Complete(ctx context.Context, id string, now time.Time) error {
	return o.q.CompleteOutbox(ctx, sqlcgen.CompleteOutboxParams{ID: id, CompletedAt: timestamptz(&now)})
}

func (o *OutboxQueue) Retry(ctx context.Context, id string, next time.Time, lastErr string) error {
	return o.q.RetryOutbox(ctx, sqlcgen.RetryOutboxParams{ID: id, NextAttemptAt: timestamptz(&next), LastError: lastErr})
}

func (o *OutboxQueue) Fail(ctx context.Context, id string, lastErr string, now time.Time) error {
	return o.q.FailOutbox(ctx, sqlcgen.FailOutboxParams{ID: id, LastError: lastErr, CompletedAt: timestamptz(&now)})
}

// InAppNotifier is worker.Notifier on PostgreSQL (for notifications written
// outside a business transaction, such as "transfer retrying").
type InAppNotifier struct{ q *sqlcgen.Queries }

var _ worker.Notifier = (*InAppNotifier)(nil)

func NewInAppNotifier(pool *pgxpool.Pool) *InAppNotifier { return &InAppNotifier{q: sqlcgen.New(pool)} }

func (n *InAppNotifier) Notify(ctx context.Context, x split.Notification) error {
	return insertNotification(ctx, n.q, x)
}
