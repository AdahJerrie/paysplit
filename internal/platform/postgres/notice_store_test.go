package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"paysplit/internal/digest"
	"paysplit/internal/email"
	"paysplit/internal/kyc"
	"paysplit/internal/notifications"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/worker"
)

// outboxFor returns the email jobs queued for a user whose key starts with prefix.
func (f kycFixture) outboxFor(t *testing.T, uid, prefix string) []email.Job {
	t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT payload FROM outbox_messages WHERE topic = 'email.send' AND idempotency_key LIKE $1 ORDER BY id`, prefix+uid+"%")
	must(t, err)
	defer rows.Close()
	var out []email.Job
	for rows.Next() {
		var raw []byte
		must(t, rows.Scan(&raw))
		var j email.Job
		must(t, json.Unmarshal(raw, &j))
		out = append(out, j)
	}
	must(t, rows.Err())
	return out
}

func TestPreferencesDefaultToOnPersistAndDecideWhichEmailsAreAllowed(t *testing.T) {
	f := newKYCFixture(t)
	uid, other := f.newUser(t), f.newUser(t)
	ns := postgres.NewNotificationStore(f.pool)
	notice := postgres.NewNoticeStore(f.pool)

	p, err := ns.Preferences(f.ctx, uid)
	must(t, err)
	if p != notifications.DefaultPreferences() {
		t.Fatalf("a user who never chose: %+v", p)
	}
	for _, c := range []string{email.CategoryReceipts, email.CategorySummaries, email.CategoryReminders} {
		if ok, err := notice.Allows(f.ctx, uid, c); err != nil || !ok {
			t.Fatalf("%s default: %v %v", c, ok, err)
		}
	}

	must(t, ns.SetPreferences(f.ctx, uid, notifications.Preferences{EmailReceipts: true, EmailSummaries: false, EmailReminders: true}))
	if p, _ := ns.Preferences(f.ctx, uid); p != (notifications.Preferences{EmailReceipts: true, EmailSummaries: false, EmailReminders: true}) {
		t.Fatalf("saved: %+v", p)
	}
	must(t, ns.SetPreferences(f.ctx, uid, notifications.Preferences{EmailReceipts: false, EmailSummaries: false, EmailReminders: true})) // update, not a second row
	want := map[string]bool{email.CategoryReceipts: false, email.CategorySummaries: false, email.CategoryReminders: true}
	for c, w := range want {
		if ok, err := notice.Allows(f.ctx, uid, c); err != nil || ok != w {
			t.Fatalf("%s: %v %v, want %v", c, ok, err, w)
		}
	}
	// One user's choice never touches another's.
	if ok, _ := notice.Allows(f.ctx, other, email.CategoryReceipts); !ok {
		t.Fatal("another user was opted out")
	}
	var n int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM notification_preferences WHERE user_id = $1`, uid).Scan(&n))
	if n != 1 {
		t.Fatalf("%d rows", n)
	}
	if _, err := notice.Allows(f.ctx, uid, "bogus"); err == nil {
		t.Fatal("an unknown category must be an error, not a silent yes")
	}
}

func TestOnlyANetworkNotSeenBeforeRaisesTheAlertAndOnlyItsDigestIsStored(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	notice := postgres.NewNoticeStore(f.pool)
	at := time.Date(2026, 12, 24, 22, 30, 0, 0, time.UTC)

	must(t, notice.Seen(f.ctx, uid, "203.0.113.7", at))
	if got := f.outboxFor(t, uid, "email:new_login:"); len(got) != 0 {
		t.Fatalf("the first sign-in only sets the baseline: %+v", got)
	}
	must(t, notice.Seen(f.ctx, uid, "203.0.113.7", at.Add(time.Hour)))
	if got := f.outboxFor(t, uid, "email:new_login:"); len(got) != 0 {
		t.Fatalf("the same network again: %+v", got)
	}
	must(t, notice.Seen(f.ctx, uid, "198.51.100.9", at.Add(2*time.Hour)))
	got := f.outboxFor(t, uid, "email:new_login:")
	if len(got) != 1 || got[0].Template != "new_login" || got[0].UserID != uid ||
		got[0].Data["network"] != "198.51.100.9" || got[0].Data["at"] != "2026-12-25T00:30:00Z" {
		t.Fatalf("%+v", got)
	}
	// Coming back from either network is now known.
	must(t, notice.Seen(f.ctx, uid, "198.51.100.9", at.Add(3*time.Hour)))
	must(t, notice.Seen(f.ctx, uid, "203.0.113.7", at.Add(4*time.Hour)))
	if got := f.outboxFor(t, uid, "email:new_login:"); len(got) != 1 {
		t.Fatalf("known networks alerted: %d", len(got))
	}

	rows, err := f.pool.Query(f.ctx, `SELECT fingerprint FROM login_devices WHERE user_id = $1`, uid)
	must(t, err)
	defer rows.Close()
	n := 0
	for rows.Next() {
		var fp string
		must(t, rows.Scan(&fp))
		n++
		if len(fp) != 32 || strings.Contains(fp, "203") && strings.Contains(fp, ".") {
			t.Fatalf("fingerprint %q", fp)
		}
	}
	if n != 2 {
		t.Fatalf("%d networks stored", n)
	}
	// The same address for another user is a different fingerprint.
	other := f.newUser(t)
	must(t, notice.Seen(f.ctx, other, "203.0.113.7", at))
	var same int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(DISTINCT fingerprint) FROM login_devices WHERE user_id IN ($1, $2)`, uid, other).Scan(&same))
	if same != 3 {
		t.Fatalf("a fingerprint is shared between users (%d distinct)", same)
	}
}

func TestOnlyTheNewestNetworksAreRemembered(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	notice := postgres.NewNoticeStore(f.pool)
	at := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	for i := 0; i < 25; i++ {
		must(t, notice.Seen(f.ctx, uid, fmt.Sprintf("198.51.100.%d", i), at.Add(time.Duration(i)*time.Minute)))
	}
	var n int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM login_devices WHERE user_id = $1`, uid).Scan(&n))
	if n != 20 {
		t.Fatalf("%d networks kept, want 20", n)
	}
}

func TestAVerificationResultIsToldOnceInAppAndByEmail(t *testing.T) {
	f := newKYCFixture(t)
	uid, other := f.newUser(t), f.newUser(t)
	notice := postgres.NewNoticeStore(f.pool)
	count := func(u, kind string) int {
		var n int
		must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM in_app_notifications WHERE user_id = $1 AND kind = $2`, u, kind).Scan(&n))
		return n
	}

	for i := 0; i < 3; i++ {
		must(t, notice.KYCResult(f.ctx, uid, kyc.Approved))
	}
	if count(uid, "kyc_status") != 1 {
		t.Fatalf("%d in-app notices", count(uid, "kyc_status"))
	}
	got := f.outboxFor(t, uid, "email:kyc_result:")
	if len(got) != 1 || got[0].Template != "kyc_result" || got[0].Data["status"] != "approved" {
		t.Fatalf("%+v", got)
	}
	// A different outcome is a different notice; other users are untouched.
	must(t, notice.KYCResult(f.ctx, uid, kyc.Rejected))
	if count(uid, "kyc_status") != 2 || len(f.outboxFor(t, uid, "email:kyc_result:")) != 2 || count(other, "kyc_status") != 0 {
		t.Fatal("a second outcome was not told, or another user was")
	}
	var title, body string
	must(t, f.pool.QueryRow(f.ctx, `SELECT title, body FROM in_app_notifications WHERE user_id = $1 AND metadata->>'status' = 'approved'`, uid).Scan(&title, &body))
	if title == "" || body == "" || strings.Contains(strings.ToLower(body), "bvn") {
		t.Fatalf("%q %q", title, body)
	}
}

func TestReceiptDetailsAreFoundForTheOwnerOnly(t *testing.T) {
	f := newKYCFixture(t)
	me, other := f.newUser(t), f.newUser(t)
	notice := postgres.NewNoticeStore(f.pool)

	walletID, err := postgres.CreateUserAccount(f.ctx, f.pool, me, postgres.AccountWallet)
	must(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO wallets (id, user_id, name, category) VALUES ($1, $2, 'Rent pot', 'rent')`, walletID, me)
	must(t, err)
	_, execID := f.seedCredit(t, me, 50_000_000, time.Date(2031, 5, 1, 9, 0, 0, 0, time.UTC), "partially_completed")
	f.seedLine(t, execID, "wallet", walletID, 1, 10_000_000, 50_000_000, "successful")
	f.seedLine(t, execID, "wallet", walletID, 2, 5_000_000, 40_000_000, "successful")
	f.seedLine(t, execID, "wallet", walletID, 3, 90_000_000, 35_000_000, "skipped_insufficient_funds")
	key := fmt.Sprintf("hist-line-%s-%d", execID, 1)

	li, err := notice.Line(f.ctx, me, key)
	must(t, err)
	if li.Destination != "Rent pot" {
		t.Fatalf("%+v", li)
	}
	if _, err := notice.Line(f.ctx, other, key); !errors.Is(err, email.ErrNoDetails) {
		t.Fatalf("another user read my receipt: %v", err)
	}
	if _, err := notice.Line(f.ctx, me, "no-such-line"); !errors.Is(err, email.ErrNoDetails) {
		t.Fatal(err)
	}

	ei, err := notice.Execution(f.ctx, me, execID)
	must(t, err)
	if ei != (email.ExecutionInfo{Status: "partially_completed", CreditedKobo: 50_000_000, MovedKobo: 15_000_000, Paid: 2, Total: 3}) {
		t.Fatalf("%+v", ei)
	}
	if _, err := notice.Execution(f.ctx, other, execID); !errors.Is(err, email.ErrNoDetails) {
		t.Fatalf("another user read my split: %v", err)
	}
}

func TestMonthlySummariesSumOnlyPaidLinesInTheWindowAndPage(t *testing.T) {
	f := newKYCFixture(t)
	ds := postgres.NewDigestStore(f.pool)
	// A window nobody else's test uses.
	base := time.Date(2033, 3, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(time.Now().UnixNano()%100_000) * time.Hour)
	from, to := base, base.Add(30*24*time.Hour)

	a, b, outside := f.newUser(t), f.newUser(t), f.newUser(t)
	walletID, err := postgres.CreateUserAccount(f.ctx, f.pool, a, postgres.AccountWallet)
	must(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO wallets (id, user_id, name, category) VALUES ($1, $2, 'Pot', 'savings')`, walletID, a)
	must(t, err)
	_, e1 := f.seedCredit(t, a, 60_000_000, from.Add(time.Hour), "successful")
	f.seedLine(t, e1, "wallet", walletID, 1, 10_000_000, 60_000_000, "successful")
	f.seedLine(t, e1, "wallet", walletID, 2, 20_000_000, 50_000_000, "failed")
	f.seedLine(t, e1, "wallet", walletID, 3, 5_000_000, 30_000_000, "successful")
	_, e2 := f.seedCredit(t, a, 1_000_000, from.Add(48*time.Hour), "pending")
	f.seedLine(t, e2, "wallet", walletID, 1, 400_000, 1_000_000, "pending")
	f.seedCredit(t, b, 7_000_000, from.Add(2*time.Hour), "") // never split
	f.seedCredit(t, outside, 9_000_000, to, "")              // exactly at the end: not in [from, to)
	f.seedCredit(t, outside, 9_000_000, from.Add(-time.Second), "")

	all, err := ds.MonthlySummaries(f.ctx, from, to, "", 100)
	must(t, err)
	byUser := map[string]digest.Summary{}
	for _, r := range all {
		byUser[r.UserID] = r
	}
	if len(all) != 2 {
		t.Fatalf("%d users in a private window: %+v", len(all), all)
	}
	if got := byUser[a]; got.ReceivedKobo != 61_000_000 || got.Credits != 2 || got.MovedKobo != 15_000_000 {
		t.Fatalf("a: %+v", got)
	}
	if got := byUser[b]; got.ReceivedKobo != 7_000_000 || got.Credits != 1 || got.MovedKobo != 0 {
		t.Fatalf("b: %+v", got)
	}
	if _, ok := byUser[outside]; ok {
		t.Fatal("a credit outside the window was counted")
	}
	// Paging by user id reaches everyone exactly once.
	first, err := ds.MonthlySummaries(f.ctx, from, to, "", 1)
	must(t, err)
	second, err := ds.MonthlySummaries(f.ctx, from, to, first[0].UserID, 1)
	must(t, err)
	third, err := ds.MonthlySummaries(f.ctx, from, to, second[0].UserID, 1)
	must(t, err)
	if len(first) != 1 || len(second) != 1 || len(third) != 0 || first[0].UserID == second[0].UserID {
		t.Fatalf("%+v %+v %+v", first, second, third)
	}
}

func TestReminderUsersAreApprovedAndExpectTheDay(t *testing.T) {
	f := newKYCFixture(t)
	ds := postgres.NewDigestStore(f.pool)
	mk := func(day int, approved bool) string {
		uid := f.newUser(t)
		_, err := f.pool.Exec(f.ctx, `INSERT INTO user_profiles (user_id, country, phone, expected_salary_day) VALUES ($1, 'NG', '+2348012345678', $2)`, uid, day)
		must(t, err)
		if approved {
			f.approve(t, uid)
		}
		return uid
	}
	d25, d25b, d25unapproved, d26, d31 := mk(25, true), mk(25, true), mk(25, false), mk(26, true), mk(31, true)
	noDay := f.newUser(t)
	f.approve(t, noDay)

	has := func(ids []string, u string) bool {
		for _, id := range ids {
			if id == u {
				return true
			}
		}
		return false
	}
	got, err := ds.ReminderUsers(f.ctx, 25, false, "", 1000)
	must(t, err)
	if !has(got, d25) || !has(got, d25b) || has(got, d25unapproved) || has(got, d26) || has(got, d31) || has(got, noDay) {
		t.Fatalf("day 25: %v", got)
	}
	// On the last day of a 30-day month, day 31 is due too.
	got, err = ds.ReminderUsers(f.ctx, 30, true, "", 1000)
	must(t, err)
	if !has(got, d31) || has(got, d25) {
		t.Fatalf("last day: %v", got)
	}
	got, _ = ds.ReminderUsers(f.ctx, 30, false, "", 1000)
	if has(got, d31) {
		t.Fatal("day 31 was reminded on a day that is not the last of the month")
	}
	// Keyset paging.
	all, _ := ds.ReminderUsers(f.ctx, 25, false, "", 1000)
	one, err := ds.ReminderUsers(f.ctx, 25, false, "", 1)
	must(t, err)
	if len(one) != 1 || one[0] != all[0] {
		t.Fatalf("%v vs %v", one, all)
	}
	next, _ := ds.ReminderUsers(f.ctx, 25, false, one[0], 1)
	if len(all) > 1 && (len(next) != 1 || next[0] != all[1]) {
		t.Fatalf("%v vs %v", next, all)
	}
}

func TestDigestEnqueueIsOncePerKey(t *testing.T) {
	f := newKYCFixture(t)
	ds := postgres.NewDigestStore(f.pool)
	uid := f.newUser(t)
	key := "email:split_reminder:" + uid + ":2033-01-01"
	for i := 0; i < 3; i++ {
		must(t, ds.Enqueue(f.ctx, key, email.Job{Template: "split_reminder", UserID: uid, Data: map[string]any{"date": "2033-01-01"}}))
	}
	var n int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM outbox_messages WHERE idempotency_key = $1`, key).Scan(&n))
	if n != 1 {
		t.Fatalf("%d messages", n)
	}
}

func TestNotificationTablesRejectMalformedRows(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO login_devices (user_id, fingerprint) VALUES ($1, 'short')`, uid); err == nil {
		t.Fatal("a fingerprint of the wrong length was accepted")
	}
}

type captureSender struct{ sent []email.Message }

func (c *captureSender) Send(_ context.Context, m email.Message) error {
	c.sent = append(c.sent, m)
	return nil
}

type oneUser struct{ r email.Recipient }

func (o oneUser) Recipient(context.Context, string) (email.Recipient, error) { return o.r, nil }

// The real preferences and receipt lookups behind the real email handler.
func TestTheEmailHandlerHonoursSavedPreferencesAndAddsReceiptNames(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	notice := postgres.NewNoticeStore(f.pool)
	s := &captureSender{}
	h := &email.Handler{Users: oneUser{email.Recipient{Email: "ada@example.com", FirstName: "Ada"}}, Sender: s, BaseURL: "https://a.example", Prefs: notice, Details: notice}

	walletID, err := postgres.CreateUserAccount(f.ctx, f.pool, uid, postgres.AccountWallet)
	must(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO wallets (id, user_id, name, category) VALUES ($1, $2, 'Holiday', 'savings')`, walletID, uid)
	must(t, err)
	_, execID := f.seedCredit(t, uid, 9_000_000, time.Date(2031, 6, 1, 9, 0, 0, 0, time.UTC), "successful")
	f.seedLine(t, execID, "wallet", walletID, 1, 1_000_000, 9_000_000, "successful")
	lineKey := fmt.Sprintf("hist-line-%s-%d", execID, 1)
	payload, _ := json.Marshal(email.Job{Template: "transfer_receipt", UserID: uid, Data: map[string]any{"amount_kobo": 1_000_000, "line_key": lineKey}})
	msg := worker.Message{ID: "m", Topic: "email.send", Key: "k", Payload: payload}

	must(t, h.Handle(f.ctx, msg))
	if len(s.sent) != 1 || !strings.Contains(s.sent[0].Text, "To: Holiday") {
		t.Fatalf("%+v", s.sent)
	}
	must(t, postgres.NewNotificationStore(f.pool).SetPreferences(f.ctx, uid, notifications.Preferences{EmailReceipts: false, EmailSummaries: true, EmailReminders: true}))
	must(t, h.Handle(f.ctx, msg))
	if len(s.sent) != 1 {
		t.Fatalf("a receipt was sent to a user who turned receipts off (%d sent)", len(s.sent))
	}
	login, _ := json.Marshal(email.Job{Template: "new_login", UserID: uid, Data: map[string]any{"at": "2026-12-24T22:30:00Z", "network": "203.0.113.7"}})
	must(t, h.Handle(f.ctx, worker.Message{ID: "m2", Topic: "email.send", Key: "k2", Payload: login}))
	if len(s.sent) != 2 {
		t.Fatalf("the sign-in alert must ignore preferences (%d sent)", len(s.sent))
	}
}
