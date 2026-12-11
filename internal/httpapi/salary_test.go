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
	"paysplit/internal/salaryacct"
)

type salaryFake struct {
	acct    salaryacct.Account
	created bool
	err     error
	gotUser string
	calls   int
}

func (f *salaryFake) Create(_ context.Context, p identity.Principal) (salaryacct.Account, bool, error) {
	f.calls++
	f.gotUser = p.UserID
	return f.acct, f.created, f.err
}
func (f *salaryFake) Get(_ context.Context, p identity.Principal) (salaryacct.Account, error) {
	f.calls++
	f.gotUser = p.UserID
	return f.acct, f.err
}

func salaryRig() (*rig, *salaryFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	s := &salaryFake{created: true, acct: salaryacct.Account{Number: "6254727989", BankCode: "50515", BankName: "Moniepoint Microfinance Bank", AccountName: "Ada Obi"}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, Salary: s, CookieSecure: true})
	return r, s
}

func TestSalaryAccountNeedsASession(t *testing.T) {
	r, s := salaryRig()
	for _, m := range []string{"GET", "POST"} {
		if rec := r.call(m, "/salary-account", "", false); rec.Code != 401 {
			t.Errorf("%s = %d", m, rec.Code)
		}
	}
	if s.calls != 0 {
		t.Fatal("the service ran without a session")
	}
}

func TestCreateReturns201ThenTheSameAccountWith200(t *testing.T) {
	r, s := salaryRig()
	rec := r.call("POST", "/salary-account", "", true)
	body := rec.Body.String()
	if rec.Code != 201 || s.gotUser != "u-session" || !strings.Contains(body, `"account_number":"6254727989"`) ||
		!strings.Contains(body, `"bank_name":"Moniepoint Microfinance Bank"`) || !strings.Contains(body, `"account_name":"Ada Obi"`) {
		t.Fatalf("%d %s", rec.Code, body)
	}
	s.created = false
	if rec := r.call("POST", "/salary-account", "", true); rec.Code != 200 {
		t.Fatalf("repeat gave %d", rec.Code)
	}
}

func TestSalaryAccountIgnoresAnyUserIDInTheRequest(t *testing.T) {
	r, s := salaryRig()
	rec := r.call("POST", "/salary-account", `{"user_id":"someone-else"}`, true)
	if rec.Code != 201 || s.gotUser != "u-session" {
		t.Fatalf("%d user %q", rec.Code, s.gotUser)
	}
}

func TestGetShowsTheAccountOr404(t *testing.T) {
	r, s := salaryRig()
	if rec := r.call("GET", "/salary-account", "", true); rec.Code != 200 || !strings.Contains(rec.Body.String(), "6254727989") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s.err = salaryacct.ErrNotFound
	if rec := r.call("GET", "/salary-account", "", true); rec.Code != 404 || !strings.Contains(rec.Body.String(), `"error":"not_found"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestSalaryErrorsMapToStatuses(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"kyc not approved", &access.KYCRequiredError{Action: access.CreateSalaryAcct, Status: kyc.InProgress}, 403, "kyc_required"},
		{"email not verified", identity.ErrEmailNotVerified, 403, "email_not_verified"},
		{"provider refused", salaryacct.ErrRejected, 422, "salary_account_rejected"},
		{"provider down", salaryacct.ErrUnavailable, 503, "salary_account_unavailable"},
		{"no identifier", kyc.ErrNoIdentifier, 409, "conflict"},
		{"internal", errors.New("pq: password authentication failed for user paysplit"), 500, "internal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, s := salaryRig()
			s.err = tc.err
			rec := r.call("POST", "/salary-account", "", true)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"error":"`+tc.code+`"`) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if tc.status == 503 && rec.Header().Get("Retry-After") == "" {
				t.Error("no Retry-After on 503")
			}
			if strings.Contains(rec.Body.String(), "password authentication") {
				t.Fatalf("leak: %s", rec.Body)
			}
		})
	}
}

func TestSalaryRoutesAreAbsentWhenNotConfigured(t *testing.T) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u", EmailVerified: true}
	if rec := r.call("POST", "/salary-account", "", true); rec.Code != 404 {
		t.Fatalf("got %d", rec.Code)
	}
}
