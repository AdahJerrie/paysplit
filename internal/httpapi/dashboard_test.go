package httpapi_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/dashboard"
	"paysplit/internal/history"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/profile"
	"paysplit/internal/salaryacct"
)

type dashFake struct {
	v    dashboard.View
	err  error
	user string
}

func (f *dashFake) Get(_ context.Context, p identity.Principal) (dashboard.View, error) {
	f.user = p.UserID
	return f.v, f.err
}

type profFake struct {
	p       profile.Profile
	found   bool
	err     error
	user    string
	gotC    string
	gotPh   string
	gotDay  int
	saveCnt int
}

func (f *profFake) Get(_ context.Context, p identity.Principal) (profile.Profile, bool, error) {
	f.user = p.UserID
	return f.p, f.found, f.err
}
func (f *profFake) Save(_ context.Context, p identity.Principal, c, ph string, d int) (profile.Profile, error) {
	f.saveCnt++
	f.user, f.gotC, f.gotPh, f.gotDay = p.UserID, c, ph, d
	return profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: d}, f.err
}

func dashRig() (*rig, *dashFake, *profFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	exp := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	df := &dashFake{v: dashboard.View{
		KYCStatus: kyc.Approved, KYCNextStep: "create your salary account", SalaryBalance: 40_000_000, WalletTotal: 10_000_000,
		Salary: &salaryacct.Account{Number: "6254727989", BankName: "Moniepoint", AccountName: "Ada"}, ExpectedSalaryDate: &exp,
		Profile: &profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: 25}, UnreadNotification: 2,
		Recent: []history.Credit{{ID: "c1", AmountKobo: 50_000_000, Status: "successful", Lines: []history.Line{}}},
	}}
	pf := &profFake{p: profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: 25}, found: true}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, Dashboard: df, Profiles: pf, CookieSecure: true})
	return r, df, pf
}

func TestDashboardNeedsASessionAndShowsLedgerFigures(t *testing.T) {
	r, f, _ := dashRig()
	if rec := r.call("GET", "/dashboard", "", false); rec.Code != 401 {
		t.Fatalf("%d", rec.Code)
	}
	rec := r.call("GET", "/dashboard", "", true)
	b := rec.Body.String()
	if rec.Code != 200 || f.user != "u-session" {
		t.Fatalf("%d %s", rec.Code, b)
	}
	for _, w := range []string{`"salary_balance_kobo":40000000`, `"wallet_total_kobo":10000000`, `"expected_salary_date":"2026-12-25"`, `"expected_salary_is_estimate":true`,
		`"account_number":"6254727989"`, `"status":"approved"`, `"unread_notifications":2`, `"credit_id":"c1"`, `"prompts":[]`, `"salary_awaited":false`} {
		if !strings.Contains(b, w) {
			t.Errorf("missing %s in %s", w, b)
		}
	}
}

func TestDashboardForABrandNewUserHasNullsNotMissingKeys(t *testing.T) {
	r, f, _ := dashRig()
	f.v = dashboard.View{KYCStatus: kyc.NotStarted, KYCNextStep: "verify"}
	rec := r.call("GET", "/dashboard", "", true)
	b := rec.Body.String()
	for _, w := range []string{`"profile":null`, `"salary_account":null`, `"expected_salary_date":null`, `"recent_credits":[]`, `"prompts":[]`} {
		if !strings.Contains(b, w) {
			t.Errorf("missing %s in %s", w, b)
		}
	}
	f.err = errors.New("pq: password")
	if rec := r.call("GET", "/dashboard", "", true); rec.Code != 500 || strings.Contains(rec.Body.String(), "password") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestProfileGetAndPut(t *testing.T) {
	r, _, f := dashRig()
	if rec := r.call("GET", "/profile", "", false); rec.Code != 401 {
		t.Fatalf("%d", rec.Code)
	}
	rec := r.call("GET", "/profile", "", true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"expected_salary_day":25`) || f.user != "u-session" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f.found = false
	if rec := r.call("GET", "/profile", "", true); rec.Code != 404 {
		t.Fatalf("no profile yet: %d", rec.Code)
	}
	rec = r.call("PUT", "/profile", `{"country":"NG","phone":"08012345678","expected_salary_day":28}`, true)
	if rec.Code != 200 || f.gotC != "NG" || f.gotPh != "08012345678" || f.gotDay != 28 || f.user != "u-session" || !strings.Contains(rec.Body.String(), `"phone":"+2348012345678"`) {
		t.Fatalf("%d %s %+v", rec.Code, rec.Body, f)
	}
	if rec := r.call("PUT", "/profile", `{"country":"NG","phone":"0801","user_id":"someone"}`, true); rec.Code != 400 {
		t.Fatalf("unknown field gave %d", rec.Code)
	}
	if rec := r.call("PUT", "/profile", `{"country":"NG","phone":"08012345678"}`, true); rec.Code != 200 || f.gotDay != 0 || strings.Contains(rec.Body.String(), `"expected_salary_day":0`) {
		t.Fatalf("omitted day should clear it: %d %s", rec.Code, rec.Body)
	}
}

func TestProfileErrorsMap(t *testing.T) {
	r, _, f := dashRig()
	f.err = &identity.ValidationError{Fields: map[string]string{"phone": "bad"}}
	if rec := r.call("PUT", "/profile", `{"country":"NG","phone":"1"}`, true); rec.Code != 422 || !strings.Contains(rec.Body.String(), `"phone":"bad"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f.err = identity.ErrEmailNotVerified
	if rec := r.call("PUT", "/profile", `{"country":"NG","phone":"08012345678"}`, true); rec.Code != 403 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestDashboardOmitsNextStepWhenThereIsNone(t *testing.T) {
	r, f, _ := dashRig()
	f.v = dashboard.View{KYCStatus: kyc.Approved}
	if b := r.call("GET", "/dashboard", "", true).Body.String(); strings.Contains(b, "next_step") || !strings.Contains(b, `"kyc":{"status":"approved"}`) {
		t.Fatalf("%s", b)
	}
	f.v = dashboard.View{KYCStatus: kyc.InProgress, KYCNextStep: "finish the liveness check"}
	if b := r.call("GET", "/dashboard", "", true).Body.String(); !strings.Contains(b, `"next_step":"finish the liveness check"`) {
		t.Fatalf("%s", b)
	}
}
