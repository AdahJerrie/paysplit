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
	prefs     notifications.Preferences
	patch     notifications.PreferencesPatch
	patched   int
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

func (f *notifFake) Preferences(_ context.Context, p identity.Principal) (notifications.Preferences, error) {
	f.gotUser = p.UserID
	return f.prefs, f.err
}

func (f *notifFake) UpdatePreferences(_ context.Context, p identity.Principal, patch notifications.PreferencesPatch) (notifications.Preferences, error) {
	f.gotUser, f.patch = p.UserID, patch
	f.patched++
	if patch.Empty() {
		return notifications.Preferences{}, notifications.ErrEmptyPatch
	}
	f.prefs = patch.Apply(f.prefs)
	return f.prefs, f.err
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

func TestPreferencesNeedASession(t *testing.T) {
	r, f := notifRig()
	if rec := r.call("GET", "/me/notification-preferences", "", false); rec.Code != 401 {
		t.Fatalf("%d", rec.Code)
	}
	if rec := r.call("PATCH", "/me/notification-preferences", `{"email_receipts":false}`, false); rec.Code != 401 || f.patched != 0 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestPreferencesGetAndPatch(t *testing.T) {
	r, f := notifRig()
	f.prefs = notifications.DefaultPreferences()
	rec := r.call("GET", "/me/notification-preferences", "", true)
	if rec.Code != 200 || f.gotUser != "u-session" || !strings.Contains(rec.Body.String(), `"email_receipts":true`) ||
		!strings.Contains(rec.Body.String(), `"email_summaries":true`) || !strings.Contains(rec.Body.String(), `"email_reminders":true`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	rec = r.call("PATCH", "/me/notification-preferences", `{"email_summaries":false}`, true)
	b := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(b, `"email_summaries":false`) || !strings.Contains(b, `"email_receipts":true`) ||
		f.patch.EmailSummaries == nil || f.patch.EmailReceipts != nil || f.patch.EmailReminders != nil {
		t.Fatalf("%d %s %+v", rec.Code, b, f.patch)
	}
}

func TestPreferencesRefuseBadBodies(t *testing.T) {
	r, f := notifRig()
	for name, body := range map[string]string{
		"unknown field": `{"email_everything":false}`,
		"not a bool":    `{"email_receipts":"no"}`,
		"not json":      `nope`,
	} {
		if rec := r.call("PATCH", "/me/notification-preferences", body, true); rec.Code != 400 || f.patched != 0 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	rec := r.call("PATCH", "/me/notification-preferences", `{}`, true)
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "email_receipts") {
		t.Fatalf("empty patch: %d %s", rec.Code, rec.Body)
	}
}

func TestPreferencesStoreFailureIsAnOpaque500(t *testing.T) {
	r, f := notifRig()
	f.err = errors.New("pq: secret detail")
	rec := r.call("GET", "/me/notification-preferences", "", true)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
