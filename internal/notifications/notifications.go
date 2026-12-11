// Package notifications lists a user's in-app notifications and marks them
// read. The rows are written elsewhere (the split and settlement code); this
// only reads them. No SQL or HTTP code lives here.
package notifications

import (
	"context"
	"errors"
	"time"

	"paysplit/internal/identity"
)

const (
	DefaultLimit = 20
	MaxLimit     = 100
)

// ErrNotFound means there is no such notification for this user.
var ErrNotFound = errors.New("notification not found")

type Item struct {
	ID        string
	Kind      string
	Title     string
	Body      string
	Read      bool
	CreatedAt time.Time
}

type Page struct {
	Items   []Item
	Unread  int
	Limit   int
	Offset  int
	HasMore bool
}

// Store reads and updates one user's notifications. Every method takes the
// user id, so one user can never touch another's rows.
type Store interface {
	List(ctx context.Context, userID string, unreadOnly bool, limit, offset int) ([]Item, error)
	CountUnread(ctx context.Context, userID string) (int, error)
	// MarkRead sets read_at once; false means no such unread-or-read row of this user.
	MarkRead(ctx context.Context, userID, id string) (bool, error)
}

type Service struct{ Store Store }

func (s *Service) List(ctx context.Context, p identity.Principal, unreadOnly bool, limit, offset int) (Page, error) {
	if p.UserID == "" {
		return Page{}, identity.ErrUnauthenticated
	}
	rows, err := s.Store.List(ctx, p.UserID, unreadOnly, limit+1, offset)
	if err != nil {
		return Page{}, err
	}
	pg := Page{Limit: limit, Offset: offset, Items: rows}
	if len(rows) > limit {
		pg.HasMore = true
		pg.Items = rows[:limit]
	}
	if pg.Items == nil {
		pg.Items = []Item{}
	}
	if pg.Unread, err = s.Store.CountUnread(ctx, p.UserID); err != nil {
		return Page{}, err
	}
	return pg, nil
}

func (s *Service) MarkRead(ctx context.Context, p identity.Principal, id string) error {
	if p.UserID == "" {
		return identity.ErrUnauthenticated
	}
	ok, err := s.Store.MarkRead(ctx, p.UserID, id)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}
