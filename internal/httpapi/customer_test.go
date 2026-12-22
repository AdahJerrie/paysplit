package httpapi_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/catalog"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
)

// ---- fakes ----

type idFake struct {
	loginRes  identity.LoginResult
	err       error // returned by every call that can fail
	authErr   error
	principal identity.Principal

	registered identity.RegisterInput
	loggedOut  string
	authTokens []string
	calls      int
}

func (f *idFake) Register(_ context.Context, in identity.RegisterInput) error {
	f.calls++
	f.registered = in
	return f.err
}
func (f *idFake) VerifyEmail(context.Context, string) error { f.calls++; return f.err }
func (f *idFake) ResendVerification(context.Context, string) error {
	f.calls++
	return f.err
}
func (f *idFake) Login(context.Context, string, string) (identity.LoginResult, error) {
	f.calls++
	return f.loginRes, f.err
}
func (f *idFake) Authenticate(_ context.Context, token string) (identity.Principal, error) {
	f.authTokens = append(f.authTokens, token)
	if f.authErr != nil {
		return identity.Principal{}, f.authErr
	}
	return f.principal, nil
}
func (f *idFake) Logout(_ context.Context, _ identity.Principal, token string) error {
	f.calls++
	f.loggedOut = token
	return f.err
}
func (f *idFake) RequestPasswordReset(context.Context, string) error { f.calls++; return f.err }
func (f *idFake) ResetPassword(context.Context, string, string, string) error {
	f.calls++
	return f.err
}

type catFake struct {
	err       error
	gotUser   string
	gotID     string
	gotRule   catalog.RuleInput
	gotBen    catalog.BeneficiaryInput
	ben       catalog.Beneficiary
	calls     int
	wallets   []catalog.WalletView
	detail    catalog.WalletDetail
	benDetail catalog.BeneficiaryDetail
	ruleDet   catalog.RuleDetail
	listRules []catalog.Rule
}

func (f *catFake) note(p identity.Principal, id string) { f.calls++; f.gotUser, f.gotID = p.UserID, id }

func (f *catFake) CreateWallet(_ context.Context, p identity.Principal, in catalog.WalletInput) (catalog.Wallet, error) {
	f.note(p, "")
	return catalog.Wallet{ID: "w1", Name: in.Name, Category: in.Category, Target: 5}, f.err
}
func (f *catFake) ListWallets(_ context.Context, p identity.Principal) ([]catalog.WalletView, error) {
	f.note(p, "")
	return f.wallets, f.err
}
func (f *catFake) GetWallet(_ context.Context, p identity.Principal, id string) (catalog.WalletDetail, error) {
	f.note(p, id)
	return f.detail, f.err
}
func (f *catFake) UpdateWallet(_ context.Context, p identity.Principal, id string, in catalog.WalletInput) (catalog.Wallet, error) {
	f.note(p, id)
	return catalog.Wallet{ID: id, Name: in.Name}, f.err
}
func (f *catFake) DeleteWallet(_ context.Context, p identity.Principal, id string) error {
	f.note(p, id)
	return f.err
}
func (f *catFake) CreateBeneficiary(_ context.Context, p identity.Principal, in catalog.BeneficiaryInput) (catalog.Beneficiary, error) {
	f.note(p, "")
	f.gotBen = in
	return f.ben, f.err
}
func (f *catFake) ListBeneficiaries(_ context.Context, p identity.Principal) ([]catalog.Beneficiary, error) {
	f.note(p, "")
	return []catalog.Beneficiary{f.ben}, f.err
}
func (f *catFake) GetBeneficiary(_ context.Context, p identity.Principal, id string) (catalog.BeneficiaryDetail, error) {
	f.note(p, id)
	return f.benDetail, f.err
}
func (f *catFake) GetRule(_ context.Context, p identity.Principal, id string) (catalog.RuleDetail, error) {
	f.note(p, id)
	return f.ruleDet, f.err
}
func (f *catFake) UpdateBeneficiary(_ context.Context, p identity.Principal, id string, in catalog.BeneficiaryInput) (catalog.Beneficiary, error) {
	f.note(p, id)
	f.gotBen = in
	return f.ben, f.err
}
func (f *catFake) DeleteBeneficiary(_ context.Context, p identity.Principal, id string) error {
	f.note(p, id)
	return f.err
}
func (f *catFake) CreateRule(_ context.Context, p identity.Principal, in catalog.RuleInput) (catalog.Rule, error) {
	f.note(p, "")
	f.gotRule = in
	return catalog.Rule{ID: "r1", Name: in.Name, Method: in.Method, Amount: 0, Status: catalog.RuleDraft}, f.err
}
func (f *catFake) ListRules(_ context.Context, p identity.Principal) ([]catalog.Rule, error) {
	f.note(p, "")
	return f.listRules, f.err
}
func (f *catFake) UpdateRule(_ context.Context, p identity.Principal, id string, in catalog.RuleInput) (catalog.Rule, error) {
	f.note(p, id)
	f.gotRule = in
	return catalog.Rule{ID: id}, f.err
}
func (f *catFake) ActivateRule(_ context.Context, p identity.Principal, id string) (catalog.Rule, error) {
	f.note(p, id)
	return catalog.Rule{ID: id, Status: catalog.RuleActive}, f.err
}
func (f *catFake) PauseRule(_ context.Context, p identity.Principal, id string) (catalog.Rule, error) {
	f.note(p, id)
	return catalog.Rule{ID: id, Status: catalog.RulePaused}, f.err
}
func (f *catFake) DeleteRule(_ context.Context, p identity.Principal, id string) error {
	f.note(p, id)
	return f.err
}

type rig struct {
	h   http.Handler
	id  *idFake
	cat *catFake
}

func newRig(secure bool) *rig {
	id := &idFake{principal: identity.Principal{UserID: "u-session", EmailVerified: true},
		loginRes: identity.LoginResult{Token: "SECRET-TOKEN", UserID: "u-session"}}
	cat := &catFake{ben: catalog.Beneficiary{ID: "b1", Name: "Mum", Category: catalog.BenFamily, BankCode: "058",
		BankName: "GTBank", AccountLast4: "6789", AccountName: "A MUM", CreatedAt: time.Unix(0, 0)}}
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: id, Catalog: cat, CookieSecure: secure})
	return &rig{h: h, id: id, cat: cat}
}

func (r *rig) call(method, path, body string, signedIn bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if signedIn {
		req.AddCookie(&http.Cookie{Name: httpapi.SessionCookie, Value: "tok"})
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

// ---- auth ----

func TestLoginSetsAHardenedCookieAndNeverReturnsTheToken(t *testing.T) {
	r := newRig(true)
	rec := r.call("POST", "/auth/login", `{"email":"a@b.co","password":"pw"}`, false)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SECRET-TOKEN") {
		t.Fatalf("token in body: %s", rec.Body)
	}
	cs := rec.Result().Cookies()
	if len(cs) != 1 {
		t.Fatalf("cookies = %v", cs)
	}
	c := cs[0]
	if c.Name != httpapi.SessionCookie || c.Value != "SECRET-TOKEN" || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.MaxAge <= 0 {
		t.Fatalf("cookie not hardened: %+v", c)
	}
}

func TestCookieIsNotSecureOnlyWhenConfiguredSo(t *testing.T) {
	rec := newRig(false).call("POST", "/auth/login", `{"email":"a@b.co","password":"pw"}`, false)
	if rec.Result().Cookies()[0].Secure {
		t.Fatal("Secure set although CookieSecure is false")
	}
}

func TestCrossSiteCookieIsSameSiteNoneOnlyWhenAskedAndSecure(t *testing.T) {
	for _, tc := range []struct {
		name          string
		secure, cross bool
		want          http.SameSite
	}{
		{"default", true, false, http.SameSiteLaxMode},
		{"asked and secure", true, true, http.SameSiteNoneMode},
		{"asked but not secure: browsers reject None without Secure", false, true, http.SameSiteLaxMode},
	} {
		id := &idFake{principal: identity.Principal{UserID: "u-session", EmailVerified: true},
			loginRes: identity.LoginResult{Token: "SECRET-TOKEN", UserID: "u-session"}}
		r := &rig{id: id, h: httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: id,
			CookieSecure: tc.secure, CrossSiteCookie: tc.cross})}
		rec := r.call("POST", "/auth/login", `{"email":"a@b.co","password":"pw"}`, false)
		if got := rec.Result().Cookies()[0].SameSite; got != tc.want {
			t.Fatalf("%s: SameSite = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAuthErrorsMapToStatuses(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"wrong password", identity.ErrInvalidCredentials, 401, "invalid_credentials"},
		{"unverified", identity.ErrEmailNotVerified, 403, "email_not_verified"},
		{"rate limited", identity.ErrRateLimited, 429, "rate_limited"},
		{"bad token", identity.ErrInvalidToken, 400, "invalid_token"},
		{"validation", &identity.ValidationError{Fields: map[string]string{"password": "too short"}}, 422, "validation"},
		{"internal", errors.New("pq: connection to 10.0.0.5 refused"), 500, "internal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(true)
			r.id.err = tc.err
			rec := r.call("POST", "/auth/login", `{"email":"a@b.co","password":"pw"}`, false)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"error":"`+tc.code+`"`) {
				t.Fatalf("got %d %s", rec.Code, rec.Body)
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Fatal("a failed login set a cookie")
			}
			if strings.Contains(rec.Body.String(), "10.0.0.5") {
				t.Fatalf("internal error text leaked: %s", rec.Body)
			}
		})
	}
}

func TestValidationFieldsReachTheClient(t *testing.T) {
	r := newRig(true)
	r.id.err = &identity.ValidationError{Fields: map[string]string{"email": "is not a valid address"}}
	rec := r.call("POST", "/auth/register", `{"email":"x"}`, false)
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), `"email":"is not a valid address"`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestRegisterAnswers202WhateverTheEmailState(t *testing.T) {
	r := newRig(true)
	rec := r.call("POST", "/auth/register",
		`{"first_name":"A","last_name":"B","email":"a@b.co","password":"pw","confirm_password":"pw"}`, false)
	if rec.Code != 202 || r.id.registered.Email != "a@b.co" || r.id.registered.ConfirmPassword != "pw" {
		t.Fatalf("got %d %s %+v", rec.Code, rec.Body, r.id.registered)
	}
	for _, p := range []string{"/auth/resend-verification", "/auth/forgot-password"} {
		if rec := r.call("POST", p, `{"email":"a@b.co"}`, false); rec.Code != 202 {
			t.Fatalf("%s = %d", p, rec.Code)
		}
	}
}

func TestBodiesAreStrict(t *testing.T) {
	tests := []struct {
		name, ctype, body string
		status            int
	}{
		{"not json type", "text/plain", `{"email":"a@b.co","password":"pw"}`, 400},
		{"form type", "application/x-www-form-urlencoded", `email=a`, 400},
		{"unknown field", "application/json", `{"email":"a@b.co","password":"pw","is_admin":true}`, 400},
		{"two objects", "application/json", `{"email":"a@b.co","password":"pw"}{}`, 400},
		{"not json", "application/json", `nope`, 400},
		{"too large", "application/json", `{"email":"` + strings.Repeat("a", 70<<10) + `"}`, 413},
		{"charset parameter is fine", "application/json; charset=utf-8", `{"email":"a@b.co","password":"pw"}`, 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(true)
			req := httptest.NewRequest("POST", "/auth/login", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.ctype)
			rec := httptest.NewRecorder()
			r.h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.status, rec.Body)
			}
			if tc.status != 200 && r.id.calls != 0 {
				t.Fatal("the service ran for a refused body")
			}
		})
	}
}

func TestLogoutRevokesThatSessionAndClearsTheCookie(t *testing.T) {
	r := newRig(true)
	rec := r.call("POST", "/auth/logout", "", true)
	if rec.Code != 204 || r.id.loggedOut != "tok" {
		t.Fatalf("got %d, revoked %q", rec.Code, r.id.loggedOut)
	}
	cs := rec.Result().Cookies()
	if len(cs) != 1 || cs[0].MaxAge >= 0 || cs[0].Value != "" {
		t.Fatalf("cookie not cleared: %+v", cs)
	}
}

func TestNoSessionMeansNoServiceCall(t *testing.T) {
	r := newRig(true)
	for _, c := range []struct{ m, p, b string }{
		{"POST", "/auth/logout", ""}, {"GET", "/me", ""}, {"GET", "/wallets", ""}, {"POST", "/wallets", `{}`},
		{"GET", "/wallets/w1", ""}, {"PATCH", "/wallets/w1", `{}`}, {"DELETE", "/wallets/w1", ""},
		{"GET", "/beneficiaries", ""}, {"GET", "/beneficiaries/b1", ""}, {"GET", "/rules/r1", ""}, {"POST", "/beneficiaries", `{}`}, {"PATCH", "/beneficiaries/b1", `{}`}, {"DELETE", "/beneficiaries/b1", ""},
		{"GET", "/rules", ""}, {"POST", "/rules", `{}`}, {"PATCH", "/rules/r1", `{}`}, {"DELETE", "/rules/r1", ""},
		{"POST", "/rules/r1/activate", ""}, {"POST", "/rules/r1/pause", ""},
	} {
		rec := r.call(c.m, c.p, c.b, false)
		if rec.Code != 401 {
			t.Errorf("%s %s = %d, want 401", c.m, c.p, rec.Code)
		}
	}
	if r.cat.calls != 0 || r.id.calls != 0 {
		t.Fatalf("a service ran without a session: cat=%d id=%d", r.cat.calls, r.id.calls)
	}
	if len(r.id.authTokens) != 0 {
		t.Fatal("Authenticate was called without a cookie")
	}
}

func TestADeadSessionIs401(t *testing.T) {
	r := newRig(true)
	r.id.authErr = identity.ErrUnauthenticated
	if rec := r.call("GET", "/wallets", "", true); rec.Code != 401 || r.cat.calls != 0 {
		t.Fatalf("got %d, catalog calls %d", rec.Code, r.cat.calls)
	}
}

// ---- customer ----

func TestTheUserComesFromTheSessionNeverTheBody(t *testing.T) {
	r := newRig(true)
	if rec := r.call("POST", "/wallets", `{"name":"Rent","category":"rent","user_id":"someone-else"}`, true); rec.Code != 400 {
		t.Fatalf("a user_id in the body was accepted: %d", rec.Code)
	}
	rec := r.call("POST", "/wallets", `{"name":"Rent","category":"rent"}`, true)
	if rec.Code != 201 || r.cat.gotUser != "u-session" {
		t.Fatalf("got %d, acted as %q", rec.Code, r.cat.gotUser)
	}
}

func TestPathIDReachesTheService(t *testing.T) {
	r := newRig(true)
	for _, c := range []struct{ m, p, b string }{
		{"PATCH", "/wallets/w-9", `{"name":"x","category":"rent"}`}, {"DELETE", "/wallets/w-9", ""},
		{"PATCH", "/beneficiaries/w-9", `{"name":"x"}`}, {"DELETE", "/beneficiaries/w-9", ""},
		{"PATCH", "/rules/w-9", `{"name":"x"}`}, {"DELETE", "/rules/w-9", ""},
		{"POST", "/rules/w-9/activate", ""}, {"POST", "/rules/w-9/pause", ""},
	} {
		r.cat.gotID = ""
		if rec := r.call(c.m, c.p, c.b, true); rec.Code >= 300 || r.cat.gotID != "w-9" {
			t.Errorf("%s %s: status %d, id %q", c.m, c.p, rec.Code, r.cat.gotID)
		}
	}
}

func TestOtherPeoplesResourcesLookExactlyLikeMissingOnes(t *testing.T) {
	r := newRig(true)
	r.cat.err = access.ErrNotFound
	rec := r.call("DELETE", "/wallets/not-mine", "", true)
	if rec.Code != 404 || strings.TrimSpace(rec.Body.String()) != `{"error":"not_found"}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
}

func TestKYCRefusalTellsTheNextStep(t *testing.T) {
	r := newRig(true)
	r.cat.err = &access.KYCRequiredError{Action: access.ActivateRule, Status: kyc.InProgress}
	rec := r.call("POST", "/rules/r1/activate", "", true)
	body := rec.Body.String()
	if rec.Code != 403 || !strings.Contains(body, `"error":"kyc_required"`) ||
		!strings.Contains(body, `"kyc_status":"in_progress"`) || !strings.Contains(body, access.NextStep(kyc.InProgress)) {
		t.Fatalf("got %d %s", rec.Code, body)
	}
}

func TestConflictsAre409WithTheReason(t *testing.T) {
	r := newRig(true)
	r.cat.err = &catalog.ConflictError{Reason: "a rule still sends money to this wallet; delete the rule first"}
	rec := r.call("DELETE", "/wallets/w1", "", true)
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "delete the rule first") {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	r.cat.err = catalog.ErrDuplicateDestination
	if rec := r.call("POST", "/rules", `{"name":"x"}`, true); rec.Code != 409 {
		t.Fatalf("duplicate destination = %d", rec.Code)
	}
}

func TestBeneficiaryResponsesCarryOnlyTheMaskedAccount(t *testing.T) {
	r := newRig(true)
	const full = "0123456789"
	body := `{"name":"Mum","category":"family","bank_code":"058","bank_name":"GTBank","account_number":"` + full + `","account_name":"A MUM"}`
	for _, c := range []struct{ m, p string }{{"POST", "/beneficiaries"}, {"PATCH", "/beneficiaries/b1"}, {"GET", "/beneficiaries"}} {
		b := body
		if c.m == "GET" {
			b = ""
		}
		rec := r.call(c.m, c.p, b, true)
		if rec.Code >= 300 {
			t.Fatalf("%s %s = %d %s", c.m, c.p, rec.Code, rec.Body)
		}
		if strings.Contains(rec.Body.String(), full) || !strings.Contains(rec.Body.String(), `"account_number":"******6789"`) {
			t.Fatalf("%s %s: %s", c.m, c.p, rec.Body)
		}
	}
	if r.cat.gotBen.AccountNumber != full {
		t.Fatalf("the service did not receive the number: %q", r.cat.gotBen.AccountNumber)
	}
}

func TestMoneyIsIntegerKoboOnTheWire(t *testing.T) {
	r := newRig(true)
	good := `{"name":"Rent","destination_type":"wallet","destination_id":"w1","method":"fixed","amount_kobo":5000000,"priority":1}`
	rec := r.call("POST", "/rules", good, true)
	if rec.Code != 201 || int64(r.cat.gotRule.Amount) != 5000000 || r.cat.gotRule.DestinationType != allocation.DestinationWallet {
		t.Fatalf("got %d %s %+v", rec.Code, rec.Body, r.cat.gotRule)
	}
	for _, bad := range []string{`"amount_kobo":50000.5`, `"amount_kobo":"5000"`, `"amount_kobo":1e3`} {
		n := r.cat.calls
		rec := r.call("POST", "/rules", `{"name":"Rent",`+bad+`}`, true)
		if rec.Code != 400 || r.cat.calls != n {
			t.Errorf("%s: status %d, service called %v", bad, rec.Code, r.cat.calls != n)
		}
	}
}

func TestWalletListShowsBalanceInKobo(t *testing.T) {
	r := newRig(true)
	r.cat.wallets = []catalog.WalletView{{Wallet: catalog.Wallet{ID: "w1", Name: "Rent", Category: catalog.WalletRent}, Balance: 123456}}
	rec := r.call("GET", "/wallets", "", true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"balance_kobo":123456`) {
		t.Fatalf("got %d %s", rec.Code, rec.Body)
	}
	if rec := r.call("GET", "/rules", "", true); !strings.Contains(rec.Body.String(), `"rules":[]`) {
		t.Fatalf("an empty list must be [], got %s", rec.Body)
	}
}

func TestRoutesExistOnlyWhenTheirServicesAreWired(t *testing.T) {
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}})
	for _, p := range []string{"/wallets", "/me", "/rules"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != 404 {
			t.Errorf("%s = %d without services", p, rec.Code)
		}
	}
}

func TestNameEnquiryOutageIs503AndNotACreated(t *testing.T) {
	r := newRig(true)
	r.cat.err = fmt.Errorf("%w: boom", catalog.ErrNameEnquiryUnavailable)
	body := `{"name":"Mum","category":"family","bank_code":"058","bank_name":"GTBank","account_number":"0123456789"}`
	rec := r.call("POST", "/beneficiaries", body, true)
	if rec.Code != 503 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "name_enquiry_unavailable") || strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestBeneficiaryBodyNoLongerNeedsAnAccountName(t *testing.T) {
	r := newRig(true)
	body := `{"name":"Mum","category":"family","bank_code":"058","bank_name":"GTBank","account_number":"0123456789"}`
	if rec := r.call("POST", "/beneficiaries", body, true); rec.Code >= 300 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
