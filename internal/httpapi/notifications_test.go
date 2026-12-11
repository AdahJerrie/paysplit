package httpapi_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/notifications"
)

type notifFake struct {
	page      notifications.Page
	err       error
	gotUser   string
	gotUnread bool
	limit     int
	offset    int
	markedID  string
	markCalls int
}

func (f *notifFake) List(_ context.Context, p identity.Principal, unread bool, limit, offset int) (notifications.Page, error) {
	f.gotUser, f.gotUnread, f.limit, f.offset = p.UserID, unread, limit, offset
	return f.page, f.err
}

func (f *notifFake) MarkRead(_ context.Context, p identity.Principal, id string) error {
	f.markCalls++
	f.gotUser, f.markedID = p.UserID, id
	return f.err
}

func notifRig() (*rig, *notifFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	f := &notifFake{page: notifications.Page{Unread: 1, Limit: 20, Items: []notifications.Item{
		{ID: "n1", Kind: "salary_received", Title: "Salary received", Body: "₦500,000 arrived", CreatedAt: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)}}}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, Notifications: f, CookieSecure: true})
	return r, f
}

func TestNotificationsNeedASession(t *testing.T) {
	r, f := notifRig()
	if rec := r.call("GET", "/notifications", "", false); rec.Code != 401 {
		t.Fatalf("%d", rec.Code)
	}
	if rec := r.call("POST", "/notifications/n1/read", "", false); rec.Code != 401 || f.markCalls != 0 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestListNotificationsShapeAndParams(t *testing.T) {
	r, f := notifRig()
	rec := r.call("GET", "/notifications?unread=true&limit=5&offset=2", "", true)
	b := rec.Body.String()
	if rec.Code != 200 || f.gotUser != "u-session" || !f.gotUnread || f.limit != 5 || f.offset != 2 {
		t.Fatalf("%d %s", rec.Code, b)
	}
	for _, w := range []string{`"id":"n1"`, `"kind":"salary_received"`, `"read":false`, `"unread":1`, `"has_more":false`} {
		if !strings.Contains(b, w) {
			t.Errorf("missing %s in %s", w, b)
		}
	}
	for _, q := range []string{"unread=maybe", "limit=0", "limit=101", "offset=-1"} {
		if rec := r.call("GET", "/notifications?"+q, "", true); rec.Code != 400 {
			t.Errorf("%s gave %d", q, rec.Code)
		}
	}
	f.page.Items = nil
	if rec := r.call("GET", "/notifications", "", true); !strings.Contains(rec.Body.String(), `"notifications":[]`) {
		t.Fatalf("%s", rec.Body)
	}
}

func TestMarkNotificationRead(t *testing.T) {
	r, f := notifRig()
	if rec := r.call("POST", "/notifications/n1/read", "", true); rec.Code != 204 || f.markedID != "n1" || f.gotUser != "u-session" {
		t.Fatalf("%d id %q user %q", rec.Code, f.markedID, f.gotUser)
	}
	f.err = notifications.ErrNotFound
	if rec := r.call("POST", "/notifications/zzz/read", "", true); rec.Code != 404 {
		t.Fatalf("%d", rec.Code)
	}
	f.err = errors.New("pq: password")
	if rec := r.call("POST", "/notifications/n1/read", "", true); rec.Code != 500 || strings.Contains(rec.Body.String(), "password") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
