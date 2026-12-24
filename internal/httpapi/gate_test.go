package httpapi_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"paysplit/internal/access"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
)

// gateFake refuses with the status it is given and records every ask.
type gateFake struct {
	status kyc.Status
	err    error
	asked  []access.Action
	users  []string
}

func (g *gateFake) RequireDisbursement(_ context.Context, p identity.Principal, a access.Action) error {
	g.asked = append(g.asked, a)
	g.users = append(g.users, p.UserID)
	if g.err != nil {
		return g.err
	}
	if !kyc.CanDisburse(g.status) {
		return &access.KYCRequiredError{Action: a, Status: g.status}
	}
	return nil
}

func gateRig(g httpapi.Gate) *rig {
	r := newRig(true)
	r.h = httpapi.New(httpapi.Deps{
		DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, Gate: g, CookieSecure: true,
		KYC:       &kycFake{profile: kyc.Profile{Status: kyc.NotStarted}},
		Dashboard: &dashFake{}, Profiles: &profFake{found: true}, Transactions: &txFake{}, History: &historyFake{},
		Notifications: &notifFake{}, Export: &exportFake{}, RunNow: &runNowFake{}, WalletMove: &walletMoveFake{}, Salary: &salaryFake{},
	})
	return r
}

// blocked lists every money-related route: an unapproved user gets 403
// kyc_required with the next step, whatever the path or method.
var blocked = []struct{ m, p, b string }{
	{"GET", "/wallets", ""}, {"POST", "/wallets", `{"name":"x"}`}, {"GET", "/wallets/w1", ""}, {"PATCH", "/wallets/w1", `{}`}, {"DELETE", "/wallets/w1", ""},
	{"POST", "/wallets/w1/move-to-salary", `{"amount_kobo":1}`},
	{"GET", "/beneficiaries", ""}, {"POST", "/beneficiaries", `{}`}, {"GET", "/beneficiaries/b1", ""}, {"PATCH", "/beneficiaries/b1", `{}`}, {"DELETE", "/beneficiaries/b1", ""},
	{"GET", "/rules", ""}, {"POST", "/rules", `{}`}, {"GET", "/rules/r1", ""}, {"PATCH", "/rules/r1", `{}`}, {"DELETE", "/rules/r1", ""},
	{"POST", "/rules/r1/activate", ""}, {"POST", "/rules/r1/pause", ""},
	{"GET", "/run-now/preview", ""}, {"POST", "/run-now", `{}`},
	{"GET", "/salary-account", ""}, {"POST", "/salary-account", ""},
	{"GET", "/history", ""}, {"GET", "/dashboard", ""},
	{"GET", "/transactions", ""}, {"GET", "/transactions/t1", ""}, {"GET", "/transactions/t1/receipt", ""}, {"GET", "/statements", ""},
}

// open lists what an unapproved user must still reach: that is how they become
// approved, and how they keep their own data.
var open = []struct{ m, p, b string }{
	{"GET", "/me", ""}, {"GET", "/me/export", ""}, {"GET", "/kyc/status", ""}, {"GET", "/profile", ""},
	{"GET", "/notifications", ""}, {"GET", "/me/notification-preferences", ""}, {"PATCH", "/me/notification-preferences", `{"email_receipts":false}`},
}

func TestUnapprovedUsersAreBlockedFromEveryMoneyRoute(t *testing.T) {
	for _, st := range []kyc.Status{kyc.NotStarted, kyc.InProgress, kyc.PendingReview, kyc.ActionRequired, kyc.Rejected, kyc.ReverificationRequired} {
		g := &gateFake{status: st}
		r := gateRig(g)
		for _, c := range blocked {
			rec := r.call(c.m, c.p, c.b, true)
			if rec.Code != 403 || !strings.Contains(rec.Body.String(), `"kyc_required"`) || !strings.Contains(rec.Body.String(), `"`+string(st)+`"`) ||
				!strings.Contains(rec.Body.String(), "next_step") {
				t.Errorf("%s %s with %s = %d %s", c.m, c.p, st, rec.Code, rec.Body)
			}
		}
		if len(g.asked) != len(blocked) {
			t.Errorf("%s: the gate was asked %d times for %d routes", st, len(g.asked), len(blocked))
		}
		for i, a := range g.asked {
			if a != access.UseService || g.users[i] != "u-session" {
				t.Errorf("asked %q for %q", a, g.users[i])
			}
		}
	}
}

func TestTheGateWorksBeforeTheHandlerRuns(t *testing.T) {
	g := &gateFake{status: kyc.Rejected}
	r := gateRig(g)
	r.call("POST", "/wallets", `{"name":"Rent","category":"rent"}`, true)
	r.call("DELETE", "/beneficiaries/b1", "", true)
	if r.cat.calls != 0 {
		t.Fatalf("a catalog service ran for a refused user: %d calls", r.cat.calls)
	}
}

func TestUnapprovedUsersKeepTheRoutesThatLetThemBecomeApproved(t *testing.T) {
	g := &gateFake{status: kyc.InProgress}
	r := gateRig(g)
	for _, c := range open {
		if rec := r.call(c.m, c.p, c.b, true); rec.Code == 403 || rec.Code == 401 {
			t.Errorf("%s %s = %d %s", c.m, c.p, rec.Code, rec.Body)
		}
	}
	if len(g.asked) != 0 {
		t.Fatalf("the gate was asked on open routes: %v", g.asked)
	}
}

func TestApprovedUsersPassAndNoSessionIsStillA401(t *testing.T) {
	g := &gateFake{status: kyc.Approved}
	r := gateRig(g)
	for _, c := range blocked {
		if rec := r.call(c.m, c.p, c.b, true); rec.Code == 403 {
			t.Errorf("%s %s refused an approved user: %s", c.m, c.p, rec.Body)
		}
	}
	g2 := &gateFake{status: kyc.Approved}
	r2 := gateRig(g2)
	for _, c := range blocked {
		if rec := r2.call(c.m, c.p, c.b, false); rec.Code != 401 {
			t.Errorf("%s %s without a session = %d", c.m, c.p, rec.Code)
		}
	}
	if len(g2.asked) != 0 {
		t.Fatal("the gate ran without a session")
	}
}

func TestAGateThatCannotReadTheStatusFailsClosed(t *testing.T) {
	g := &gateFake{err: errors.New("pq: connection refused to 10.0.0.9")}
	r := gateRig(g)
	rec := r.call("GET", "/wallets", "", true)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "10.0.0.9") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestAnUnverifiedEmailIsRefusedByTheGate(t *testing.T) {
	g := &gateFake{err: identity.ErrEmailNotVerified}
	r := gateRig(g)
	if rec := r.call("GET", "/dashboard", "", true); rec.Code != 403 || !strings.Contains(rec.Body.String(), "email_not_verified") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
