package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/notifications"
	"paysplit/internal/platform/postgres/sqlcgen"
)

// NotificationStore reads and marks a user's in-app notifications.
type NotificationStore struct{ q *sqlcgen.Queries }

var _ notifications.Store = (*NotificationStore)(nil)

func NewNotificationStore(pool *pgxpool.Pool) *NotificationStore {
	return &NotificationStore{q: sqlcgen.New(pool)}
}

func (s *NotificationStore) List(ctx context.Context, userID string, unreadOnly bool, limit, offset int) ([]notifications.Item, error) {
	rows, err := s.q.ListNotifications(ctx, sqlcgen.ListNotificationsParams{UserID: userID, UnreadOnly: unreadOnly, Limit: int32(limit), Offset: int32(offset)})
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	out := make([]notifications.Item, 0, len(rows))
	for _, r := range rows {
		out = append(out, notifications.Item{ID: r.ID, Kind: r.Kind, Title: r.Title, Body: r.Body, Read: r.ReadAt.Valid, CreatedAt: r.CreatedAt.Time})
	}
	return out, nil
}

func (s *NotificationStore) CountUnread(ctx context.Context, userID string) (int, error) {
	n, err := s.q.CountUnreadNotifications(ctx, userID)
	if err != nil {
		return 0, fmt.Errorf("count unread: %w", err)
	}
	return int(n), nil
}

func (s *NotificationStore) MarkRead(ctx context.Context, userID, id string) (bool, error) {
	n, err := s.q.MarkNotificationRead(ctx, sqlcgen.MarkNotificationReadParams{ID: id, UserID: userID})
	if err != nil {
		return false, fmt.Errorf("mark read: %w", err)
	}
	return n > 0, nil
}
