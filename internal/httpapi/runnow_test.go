package httpapi_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/money"
	"paysplit/internal/runnow"
)

type runNowFake struct {
	pv      runnow.Preview
	out     runnow.Outcome
	err     error
	gotUser string
	gotID   string
	gotPlan string
	confirm int
	balance int64
}

func (f *runNowFake) Preview(_ context.Context, p identity.Principal) (runnow.Preview, error) {
	f.gotUser = p.UserID
	return f.pv, f.err
}

func (f *runNowFake) Confirm(_ context.Context, p identity.Principal, id, plan string) (runnow.Outcome, error) {
	f.confirm++
	f.gotUser, f.gotID, f.gotPlan = p.UserID, id, plan
	return f.out, f.err
}

func (f *runNowFake) ConfirmBalance(_ context.Context, p identity.Principal, expected money.Kobo, plan string) (runnow.Outcome, error) {
	f.confirm++
	f.gotUser, f.balance, f.gotPlan = p.UserID, int64(expected), plan
	return f.out, f.err
}

func runNowRig() (*rig, *runNowFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	f := &runNowFake{
		pv: runnow.Preview{CreditID: "c1", Amount: 50_000_000, SettledAt: time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC), Allocated: 10_000_000, Remainder: 40_000_000, Status: "partially_completed", PlanHash: "h1",
			Lines: []runnow.Line{{Rule: "Rent", DestinationType: "wallet", Destination: "Rent", Priority: 1, Requested: 10_000_000, Available: 50_000_000, Status: "allocated"}}},
		out: runnow.Outcome{CreditID: "c1", ExecutionID: "e1", Status: "successful", Remainder: 40_000_000},
	}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, RunNow: f, CookieSecure: true})
	return r, f
}

func TestRunNowNeedsASession(t *testing.T) {
	r, f := runNowRig()
	if rec := r.call("GET", "/run-now/preview", "", false); rec.Code != 401 {
		t.Fatalf("preview %d", rec.Code)
	}
	if rec := r.call("POST", "/run-now", `{"credit_id":"c1","plan_hash":"h1"}`, false); rec.Code != 401 || f.confirm != 0 {
		t.Fatalf("confirm %d", rec.Code)
	}
}

func TestRunNowPreviewShowsThePlanInKobo(t *testing.T) {
	r, f := runNowRig()
	rec := r.call("GET", "/run-now/preview", "", true)
	b := rec.Body.String()
	if rec.Code != 200 || f.gotUser != "u-session" {
		t.Fatalf("%d %s", rec.Code, b)
	}
	for _, w := range []string{`"credit_id":"c1"`, `"amount_kobo":50000000`, `"allocated_kobo":10000000`, `"remainder_kobo":40000000`, `"rule":"Rent"`, `"status":"allocated"`, `"requested_kobo":10000000`, `"plan_hash":"h1"`} {
		if !strings.Contains(b, w) {
			t.Errorf("missing %s in %s", w, b)
		}
	}
}

func TestRunNowConfirmUsesTheSessionUserAndTheNamedCredit(t *testing.T) {
	r, f := runNowRig()
	rec := r.call("POST", "/run-now", `{"credit_id":"c1","plan_hash":"h1"}`, true)
	b := rec.Body.String()
	if rec.Code != 200 || f.gotUser != "u-session" || f.gotID != "c1" || f.gotPlan != "h1" || !strings.Contains(b, `"execution_id":"e1"`) || !strings.Contains(b, `"source":"manual"`) {
		t.Fatalf("%d %s user %q id %q", rec.Code, b, f.gotUser, f.gotID)
	}
	// A user id in the body is refused, never trusted.
	if rec := r.call("POST", "/run-now", `{"credit_id":"c1","plan_hash":"h1","user_id":"someone-else"}`, true); rec.Code != 400 {
		t.Fatalf("unknown field gave %d", rec.Code)
	}
}

func TestRunNowErrorsMap(t *testing.T) {
	tests := []struct {
		err  error
		code int
	}{
		{runnow.ErrNothingToSplit, 404}, {runnow.ErrNoRules, 409}, {runnow.ErrPlanChanged, 409}, {errors.New("pq: password authentication failed"), 500},
	}
	for _, tc := range tests {
		r, f := runNowRig()
		f.err = tc.err
		p := r.call("GET", "/run-now/preview", "", true)
		c := r.call("POST", "/run-now", `{"credit_id":"c1","plan_hash":"h1"}`, true)
		if p.Code != tc.code || c.Code != tc.code || strings.Contains(p.Body.String()+c.Body.String(), "password") {
			t.Errorf("%v: preview %d confirm %d %s", tc.err, p.Code, c.Code, c.Body)
		}
	}
}

func TestRunNowRoutesAbsentWhenNotConfigured(t *testing.T) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u", EmailVerified: true}
	if rec := r.call("GET", "/run-now/preview", "", true); rec.Code != 404 {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestRunNowConfirmBalanceUsesTheReviewedAmount(t *testing.T) {
	r, f := runNowRig()
	f.out.Source = runnow.SourceBalance
	rec := r.call("POST", "/run-now", `{"source":"balance","amount_kobo":4000000,"plan_hash":"h1"}`, true)
	if rec.Code != 200 || f.gotUser != "u-session" || f.balance != 4_000_000 || f.gotPlan != "h1" || f.gotID != "" {
		t.Fatalf("%d %s user %q amount %d", rec.Code, rec.Body.String(), f.gotUser, f.balance)
	}
	if !strings.Contains(rec.Body.String(), `"funds":"balance"`) {
		t.Fatalf("body %s", rec.Body.String())
	}
}

func TestRunNowBalanceChangedIsAConflict(t *testing.T) {
	r, f := runNowRig()
	f.err = runnow.ErrBalanceChanged
	rec := r.call("POST", "/run-now", `{"source":"balance","amount_kobo":4000000,"plan_hash":"h1"}`, true)
	if rec.Code != 409 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

func TestRunNowPlanChangedIsAConflictWithItsOwnCode(t *testing.T) {
	for name, body := range map[string]string{
		"credit":  `{"credit_id":"c1","plan_hash":"old"}`,
		"balance": `{"source":"balance","amount_kobo":4000000,"plan_hash":"old"}`,
	} {
		r, f := runNowRig()
		f.err = runnow.ErrPlanChanged
		rec := r.call("POST", "/run-now", body, true)
		if rec.Code != 409 || !strings.Contains(rec.Body.String(), `"error":"plan_changed"`) {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// A confirm without the preview's hash never reaches the service, whichever
// kind of run it asks for.
func TestRunNowConfirmNeedsThePlanHash(t *testing.T) {
	for name, body := range map[string]string{
		"credit":  `{"credit_id":"c1"}`,
		"balance": `{"source":"balance","amount_kobo":4000000}`,
		"blank":   `{"credit_id":"c1","plan_hash":""}`,
	} {
		r, f := runNowRig()
		rec := r.call("POST", "/run-now", body, true)
		if rec.Code != 422 || f.confirm != 0 || !strings.Contains(rec.Body.String(), `"plan_hash"`) {
			t.Fatalf("%s: %d %s confirms %d", name, rec.Code, rec.Body.String(), f.confirm)
		}
	}
}
