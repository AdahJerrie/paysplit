package httpapi_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/history"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
)

type historyFake struct {
	page    history.Page
	err     error
	calls   int
	gotUser string
	limit   int
	offset  int
}

func (f *historyFake) List(_ context.Context, p identity.Principal, limit, offset int) (history.Page, error) {
	f.calls++
	f.gotUser, f.limit, f.offset = p.UserID, limit, offset
	return f.page, f.err
}

func historyRig() (*rig, *historyFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	done := time.Date(2026, 12, 11, 9, 5, 0, 0, time.UTC)
	f := &historyFake{page: history.Page{Limit: 20, HasMore: true, Credits: []history.Credit{{
		ID: "c1", AmountKobo: 50_000_000, SettledAt: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC), Status: "partially_completed", Source: "automatic",
		AllocatedKobo: 20_000_000, RemainderKobo: 30_000_000,
		Lines: []history.Line{
			{Rule: "Mum", DestinationType: "beneficiary", Destination: "Mum", Priority: 1, RequestedKobo: 10_000_000, AvailableKobo: 50_000_000, Status: "pending"},
			{Rule: "Rent pot", DestinationType: "wallet", Destination: "Rent", Priority: 2, RequestedKobo: 10_000_000, AvailableKobo: 40_000_000, Status: "successful", CompletedAt: &done},
			{Rule: "Big", DestinationType: "beneficiary", Destination: "Mum", Priority: 3, RequestedKobo: 99_000_000, AvailableKobo: 30_000_000, Status: "skipped_insufficient_funds", SkipReason: "transfer_limit"},
		}}}}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, History: f, CookieSecure: true})
	return r, f
}

func TestHistoryNeedsASession(t *testing.T) {
	r, f := historyRig()
	if rec := r.call("GET", "/history", "", false); rec.Code != 401 {
		t.Fatalf("got %d", rec.Code)
	}
	if f.calls != 0 {
		t.Fatal("the service ran without a session")
	}
}

func TestHistoryShowsCreditsLinesAndMoneyAsKobo(t *testing.T) {
	r, f := historyRig()
	rec := r.call("GET", "/history", "", true)
	b := rec.Body.String()
	if rec.Code != 200 || f.gotUser != "u-session" || f.limit != 20 || f.offset != 0 {
		t.Fatalf("%d user %q limit %d offset %d", rec.Code, f.gotUser, f.limit, f.offset)
	}
	for _, want := range []string{`"credit_id":"c1"`, `"amount_kobo":50000000`, `"status":"partially_completed"`, `"allocated_kobo":20000000`,
		`"remainder_kobo":30000000`, `"rule":"Mum"`, `"destination":"Rent"`, `"status":"pending"`, `"completed_at":"2026-12-11T09:05:00Z"`,
		`"has_more":true`, `"limit":20`, `"offset":0`, `"skip_reason":"transfer_limit"`} {
		if !strings.Contains(b, want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
	if strings.Contains(b, ".00") || strings.Contains(b, "e+") {
		t.Fatalf("money must be whole kobo: %s", b)
	}
	if strings.Count(b, "skip_reason") != 1 {
		t.Fatalf("only the skipped line has a reason: %s", b)
	}
}

func TestHistoryACreditWithNoLinesHasAnEmptyLinesArray(t *testing.T) {
	r, f := historyRig()
	f.page.Credits = []history.Credit{{ID: "c9", AmountKobo: 1_000_000, Status: history.NotSplit, RemainderKobo: 1_000_000, Lines: []history.Line{}}}
	rec := r.call("GET", "/history", "", true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"lines":[]`) || !strings.Contains(rec.Body.String(), `"status":"awaiting_split"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	// Even if a service returned nil lines, the JSON must still be an array.
	f.page.Credits[0].Lines = nil
	if rec := r.call("GET", "/history", "", true); !strings.Contains(rec.Body.String(), `"lines":[]`) {
		t.Fatalf("nil lines became %s", rec.Body)
	}
}

func TestHistoryAnEmptyListIsAnArrayNotNull(t *testing.T) {
	r, f := historyRig()
	f.page = history.Page{Credits: []history.Credit{}, Limit: 20}
	rec := r.call("GET", "/history", "", true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"history":[]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestHistoryReadsLimitAndOffsetAndRefusesBadOnes(t *testing.T) {
	r, f := historyRig()
	if rec := r.call("GET", "/history?limit=5&offset=10", "", true); rec.Code != 200 || f.limit != 5 || f.offset != 10 {
		t.Fatalf("%d limit %d offset %d", rec.Code, f.limit, f.offset)
	}
	for _, q := range []string{"limit=0", "limit=101", "limit=abc", "limit=-1", "limit=2.5", "offset=-1", "offset=x", "limit=" + strings.Repeat("9", 30)} {
		f.calls = 0
		rec := r.call("GET", "/history?"+q, "", true)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), `"error":"bad_request"`) || f.calls != 0 {
			t.Errorf("%s = %d %s calls=%d", q, rec.Code, rec.Body, f.calls)
		}
	}
	if rec := r.call("GET", "/history?limit=100", "", true); rec.Code != 200 {
		t.Fatalf("the maximum limit gave %d", rec.Code)
	}
}

func TestHistoryErrorsDoNotLeak(t *testing.T) {
	r, f := historyRig()
	f.err = errors.New("pq: password authentication failed for user paysplit")
	rec := r.call("GET", "/history", "", true)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "password") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestHistoryRouteIsAbsentWhenNotConfigured(t *testing.T) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u", EmailVerified: true}
	if rec := r.call("GET", "/history", "", true); rec.Code != 404 {
		t.Fatalf("got %d", rec.Code)
	}
}
