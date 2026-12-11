package notifications_test

import (
	"context"
	"errors"
	"testing"

	"paysplit/internal/identity"
	"paysplit/internal/notifications"
)

type store struct {
	rows       []notifications.Item
	unread     int
	err        error
	marked     bool
	gotUser    string
	gotUnread  bool
	gotLimit   int
	gotMarkUID string
}

func (s *store) List(_ context.Context, u string, unreadOnly bool, limit, offset int) ([]notifications.Item, error) {
	s.gotUser, s.gotUnread, s.gotLimit = u, unreadOnly, limit
	if s.err != nil {
		return nil, s.err
	}
	r := s.rows
	if offset >= len(r) {
		return nil, nil
	}
	r = r[offset:]
	if len(r) > limit {
		r = r[:limit]
	}
	return r, nil
}
func (s *store) CountUnread(context.Context, string) (int, error) { return s.unread, s.err }
func (s *store) MarkRead(_ context.Context, u, _ string) (bool, error) {
	s.gotMarkUID = u
	return s.marked, s.err
}

var user = identity.Principal{UserID: "u1"}

func TestListPagesCountsUnreadAndUsesTheSessionUser(t *testing.T) {
	s := &store{rows: []notifications.Item{{ID: "a"}, {ID: "b"}, {ID: "c"}}, unread: 2}
	svc := &notifications.Service{Store: s}
	pg, err := svc.List(context.Background(), user, true, 2, 0)
	if err != nil || len(pg.Items) != 2 || !pg.HasMore || pg.Unread != 2 || s.gotUser != "u1" || !s.gotUnread || s.gotLimit != 3 {
		t.Fatalf("%+v %v %+v", pg, err, s)
	}
	pg, _ = svc.List(context.Background(), user, false, 2, 2)
	if len(pg.Items) != 1 || pg.HasMore {
		t.Fatalf("%+v", pg)
	}
	pg, _ = svc.List(context.Background(), user, false, 2, 9)
	if pg.Items == nil || len(pg.Items) != 0 {
		t.Fatalf("empty must be an empty slice: %+v", pg)
	}
}

func TestEverythingNeedsASessionAndStoreErrorsSurface(t *testing.T) {
	svc := &notifications.Service{Store: &store{}}
	if _, err := svc.List(context.Background(), identity.Principal{}, false, 20, 0); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatal(err)
	}
	if err := svc.MarkRead(context.Background(), identity.Principal{}, "x"); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatal(err)
	}
	boom := errors.New("db")
	b := &notifications.Service{Store: &store{err: boom}}
	if _, err := b.List(context.Background(), user, false, 20, 0); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if err := b.MarkRead(context.Background(), user, "x"); !errors.Is(err, boom) {
		t.Fatal(err)
	}
}

func TestMarkReadIsScopedToTheUserAndMissingIsNotFound(t *testing.T) {
	s := &store{marked: true}
	svc := &notifications.Service{Store: s}
	if err := svc.MarkRead(context.Background(), user, "n1"); err != nil || s.gotMarkUID != "u1" {
		t.Fatalf("%v %q", err, s.gotMarkUID)
	}
	s.marked = false
	if err := svc.MarkRead(context.Background(), user, "n1"); !errors.Is(err, notifications.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
}
