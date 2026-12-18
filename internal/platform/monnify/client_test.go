package monnify_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/platform/monnify"
)

const (
	apiKey    = "MK_TEST_KEY"
	secretKey = "SECRET_KEY_VALUE"
	source    = "9624937372"
	acctNo    = "0123456789"
)

// fake is a Monnify stand-in that records what it was asked.
type fake struct {
	mu       sync.Mutex
	logins   int
	tokenSeq int
	expires  int64 // expiresIn seconds in the login answer
	// transfer and status produce the reply: HTTP status and raw body.
	transfer func(body []byte) (int, string)
	status   func(ref string) (int, string)
	// validate answers the name enquiry: query values in, status and body out.
	validate func(account, bank string) (int, string)
	last     []byte // last transfer body
	calls    int    // transfer + status calls
	authSeen []string
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
	switch {
	case r.URL.Path == "/api/v1/auth/login":
		f.logins++
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(apiKey+":"+secretKey))
		if r.Method != http.MethodPost || r.Header.Get("Authorization") != want {
			reply(401, `{"requestSuccessful":false,"responseMessage":"bad credentials","responseCode":"1"}`)
			return
		}
		f.tokenSeq++
		reply(200, fmt.Sprintf(`{"requestSuccessful":true,"responseMessage":"success","responseCode":"0","responseBody":{"accessToken":"tok-%d","expiresIn":%d}}`, f.tokenSeq, f.expires))
	default:
		auth := r.Header.Get("Authorization")
		f.authSeen = append(f.authSeen, auth)
		if auth != fmt.Sprintf("Bearer tok-%d", f.tokenSeq) {
			reply(401, ``)
			return
		}
		f.calls++
		switch {
		case r.URL.Path == "/api/v2/disbursements/single" && r.Method == http.MethodPost:
			f.last, _ = io.ReadAll(r.Body)
			reply(f.transfer(f.last))
		case r.URL.Path == "/api/v2/disbursements/single/summary" && r.Method == http.MethodGet:
			reply(f.status(r.URL.Query().Get("reference")))
		case r.URL.Path == "/api/v2/disbursements/account/validate" && r.Method == http.MethodGet:
			q := r.URL.Query()
			reply(f.validate(q.Get("accountNumber"), q.Get("bankCode")))
		case r.URL.Path == "/api/v1/disbursements/account/validate":
			// What the real sandbox answered on 2026-12-18.
			reply(422, `{"requestSuccessful":false,"responseMessage":"This API endpoint has been deprecated and is no longer available. Please migrate to the more secure endpoint: /api/v2/disbursements/account/validate","responseCode":"99"}`)
		default:
			reply(404, ``)
		}
	}
}

func ok(body string) string {
	return `{"requestSuccessful":true,"responseMessage":"success","responseCode":"0","responseBody":` + body + `}`
}
func code(c string) string {
	return `{"requestSuccessful":false,"responseMessage":"free text 0123456789","responseCode":"` + c + `"}`
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func setup(t *testing.T, f *fake, mod func(*monnify.Config)) (*monnify.Client, *clock) {
	t.Helper()
	if f.expires == 0 {
		f.expires = 3599
	}
	if f.transfer == nil {
		f.transfer = func([]byte) (int, string) { return 200, ok(`{"reference":"ps_x","status":"PENDING"}`) }
	}
	if f.status == nil {
		f.status = func(string) (int, string) { return 200, ok(`{"reference":"ps_x","status":"SUCCESS"}`) }
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	clk := &clock{t: time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)}
	cfg := monnify.Config{BaseURL: srv.URL, APIKey: apiKey, SecretKey: secretKey, SourceAccountNumber: source, Async: true, Now: clk.Now}
	if mod != nil {
		mod(&cfg)
	}
	c, err := monnify.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c, clk
}

func req() payment.TransferRequest {
	return payment.TransferRequest{
		Reference: "ps_x", Amount: 100_000 * 100, Narration: "Rent",
		Destination: payment.Destination{BankCode: "058", AccountNumber: acctNo, AccountName: "ADA OBI"},
	}
}

func TestTransferRequestShape(t *testing.T) {
	f := &fake{}
	c, _ := setup(t, f, nil)
	if _, err := c.Transfer(context.Background(), req()); err != nil {
		t.Fatal(err)
	}
	// The amount must be a JSON number with two decimals, written from integers.
	body := string(f.last)
	if !strings.Contains(body, `"amount":100000.00,`) {
		t.Fatalf("amount not written as a naira number: %s", body)
	}
	var got map[string]any
	if err := json.Unmarshal(f.last, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"reference": "ps_x", "narration": "Rent", "destinationBankCode": "058", "destinationAccountNumber": acctNo,
		"destinationAccountName": "ADA OBI", "currency": "NGN", "sourceAccountNumber": source, "async": true,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
}

func TestSyncModeOmitsAsync(t *testing.T) {
	f := &fake{}
	c, _ := setup(t, f, func(c *monnify.Config) { c.Async = false })
	if _, err := c.Transfer(context.Background(), req()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(f.last), "async") {
		t.Fatalf("async sent when disabled: %s", f.last)
	}
}

func TestAmountsAreWrittenFromIntegers(t *testing.T) {
	for kobo, want := range map[money.Kobo]string{1: `0.01`, 100: `1.00`, 12345: `123.45`, 50: `0.50`, 10_000_000: `100000.00`, 9_007_199_254_740_993: `90071992547409.93`} {
		f := &fake{}
		c, _ := setup(t, f, nil)
		r := req()
		r.Amount = kobo
		if _, err := c.Transfer(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(f.last), `"amount":`+want+`,`) {
			t.Errorf("%d kobo: want amount %s in %s", kobo, want, f.last)
		}
	}
}

func TestTokenIsCachedAndRefreshedBeforeExpiry(t *testing.T) {
	f := &fake{expires: 3600}
	c, clk := setup(t, f, nil)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, err := c.TransferStatus(ctx, "ps_x"); err != nil {
			t.Fatal(err)
		}
	}
	if f.logins != 1 {
		t.Fatalf("%d logins for 3 calls, want 1", f.logins)
	}
	clk.add(59 * time.Minute) // inside the 60 s safety margin of a 1 h token
	if _, err := c.TransferStatus(ctx, "ps_x"); err != nil {
		t.Fatal(err)
	}
	if f.logins != 2 || f.authSeen[len(f.authSeen)-1] != "Bearer tok-2" {
		t.Fatalf("logins %d, last auth %q", f.logins, f.authSeen[len(f.authSeen)-1])
	}
}

func TestStaleTokenIsRefreshedOnceAndTheCallRepeated(t *testing.T) {
	f := &fake{}
	c, _ := setup(t, f, nil)
	ctx := context.Background()
	if _, err := c.TransferStatus(ctx, "ps_x"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.tokenSeq++ // Monnify rotated the token behind our back: ours is now rejected
	f.mu.Unlock()
	if _, err := c.TransferStatus(ctx, "ps_x"); err != nil {
		t.Fatalf("a 401 should trigger one re-login and a repeat, got %v", err)
	}
	if f.logins != 2 {
		t.Fatalf("%d logins", f.logins)
	}
}

func TestBadCredentialsFailWithoutLeakingThem(t *testing.T) {
	f := &fake{}
	c, _ := setup(t, f, func(c *monnify.Config) { c.SecretKey = "WRONG_SECRET_VALUE" })
	_, err := c.Transfer(context.Background(), req())
	if err == nil || errors.Is(err, payment.ErrRejected) {
		t.Fatalf("a login failure is an unknown outcome, not a rejection: %v", err)
	}
	for _, leak := range []string{"WRONG_SECRET_VALUE", apiKey, acctNo, source} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}
	if f.calls != 0 {
		t.Fatal("a transfer was sent without a token")
	}
}

func TestTransferOutcomes(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		wantState payment.State
		rejected  bool
		err       bool
	}{
		{"pending", 200, ok(`{"reference":"ps_x","status":"PENDING"}`), payment.StatePending, false, false},
		{"in progress", 200, ok(`{"reference":"ps_x","status":"IN_PROGRESS"}`), payment.StatePending, false, false},
		{"otp needed stays pending", 200, ok(`{"reference":"ps_x","status":"PENDING_AUTHORIZATION"}`), payment.StatePending, false, false},
		{"success", 200, ok(`{"reference":"ps_x","status":"SUCCESS"}`), payment.StateSuccessful, false, false},
		{"failed status in a 0 answer", 200, ok(`{"reference":"ps_x","status":"FAILED"}`), payment.StateFailed, false, false},
		{"D01 refused", 200, code("D01"), "", true, true},
		{"D02 refused", 200, code("D02"), "", true, true},
		{"D03 bad account refused", 200, code("D03"), "", true, true},
		{"400 refused", 400, code("99"), "", true, true},
		{"D04 our wallet empty is retryable", 200, code("D04"), "", false, true},
		{"D06 ip not whitelisted is retryable", 200, code("D06"), "", false, true},
		{"D07 duplicate window is retryable", 200, code("D07"), "", false, true},
		{"99 unexpected is unknown", 200, code("99"), "", false, true},
		{"500 is unknown", 500, `oops`, "", false, true},
		{"429 is retryable", 429, code("429"), "", false, true},
		{"garbage body is unknown", 200, `not json`, "", false, true},
		{"reversed needs a person", 200, ok(`{"reference":"ps_x","status":"REVERSED"}`), "", false, true},
		{"unknown status", 200, ok(`{"reference":"ps_x","status":"WEIRD"}`), "", false, true},
		{"answer for another reference", 200, ok(`{"reference":"ps_other","status":"SUCCESS"}`), "", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{transfer: func([]byte) (int, string) { return tc.status, tc.body }}
			c, _ := setup(t, f, nil)
			st, err := c.Transfer(context.Background(), req())
			if tc.err != (err != nil) {
				t.Fatalf("err = %v, want error %v", err, tc.err)
			}
			if got := errors.Is(err, payment.ErrRejected); got != tc.rejected {
				t.Fatalf("rejected = %v, want %v (%v)", got, tc.rejected, err)
			}
			if err == nil && st.State != tc.wantState {
				t.Fatalf("state %s, want %s", st.State, tc.wantState)
			}
			if err != nil {
				for _, leak := range []string{"free text", acctNo, secretKey, "tok-"} {
					if strings.Contains(err.Error(), leak) {
						t.Fatalf("error leaks %q: %v", leak, err)
					}
				}
			}
		})
	}
}

// A timeout may hide a transfer Monnify did accept: it must come back as an
// unknown outcome, never as a rejection.
func TestTransferTimeoutIsAnUnknownOutcome(t *testing.T) {
	f := &fake{transfer: func([]byte) (int, string) { time.Sleep(300 * time.Millisecond); return 200, ok(`{"status":"PENDING"}`) }}
	c, _ := setup(t, f, func(c *monnify.Config) { c.HTTPClient = &http.Client{Timeout: 50 * time.Millisecond} })
	// Log in first, outside the slow call, using the status path.
	f.status = func(string) (int, string) { return 200, ok(`{"reference":"ps_x","status":"PENDING"}`) }
	if _, err := c.TransferStatus(context.Background(), "ps_x"); err != nil {
		t.Fatal(err)
	}
	_, err := c.Transfer(context.Background(), req())
	if err == nil || errors.Is(err, payment.ErrRejected) {
		t.Fatalf("got %v", err)
	}
}

// D05 means an earlier attempt reached Monnify. The answer is that transfer's
// real status, so a lost reply can be retried without paying twice.
func TestReferenceAlreadyUsedReturnsTheExistingTransfersStatus(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   payment.State
	}{{"SUCCESS", payment.StateSuccessful}, {"PENDING", payment.StatePending}, {"FAILED", payment.StateFailed}} {
		f := &fake{
			transfer: func([]byte) (int, string) { return 200, code("D05") },
			status:   func(string) (int, string) { return 200, ok(`{"reference":"ps_x","status":"` + tc.status + `"}`) },
		}
		c, _ := setup(t, f, nil)
		st, err := c.Transfer(context.Background(), req())
		if err != nil || st.State != tc.want {
			t.Fatalf("%s: %+v %v", tc.status, st, err)
		}
	}
	// If the reference is "used" but unknown to the status endpoint, that is a
	// contradiction: report it, never call it not-found.
	f := &fake{
		transfer: func([]byte) (int, string) { return 200, code("D05") },
		status:   func(string) (int, string) { return 200, code("D02") },
	}
	c, _ := setup(t, f, nil)
	if _, err := c.Transfer(context.Background(), req()); err == nil || errors.Is(err, payment.ErrNotFound) || errors.Is(err, payment.ErrRejected) {
		t.Fatalf("got %v", err)
	}
}

func TestTransferStatusMapping(t *testing.T) {
	tests := []struct {
		raw  string
		want payment.State
		err  bool
	}{
		{"SUCCESS", payment.StateSuccessful, false}, {"COMPLETED", payment.StateSuccessful, false}, {"success", payment.StateSuccessful, false},
		{"FAILED", payment.StateFailed, false}, {"EXPIRED", payment.StateFailed, false},
		{"PENDING", payment.StatePending, false}, {"IN_PROGRESS", payment.StatePending, false}, {"AWAITING_PROCESSING", payment.StatePending, false},
		{"PENDING_AUTHORIZATION", payment.StatePending, false}, {"PENDING_BATCH_AUTHORIZATION", payment.StatePending, false},
		{"OTP_EMAIL_DISPATCH_FAILED", payment.StatePending, false},
		{"REVERSED", "", true}, {"", "", true}, {"???", "", true},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			f := &fake{status: func(string) (int, string) { return 200, ok(`{"reference":"ps_x","status":"` + tc.raw + `"}`) }}
			c, _ := setup(t, f, nil)
			st, err := c.TransferStatus(context.Background(), "ps_x")
			if tc.err != (err != nil) || (err == nil && st.State != tc.want) {
				t.Fatalf("%+v %v", st, err)
			}
			if got := errors.Is(err, payment.ErrReversed); got != (tc.raw == "REVERSED") {
				t.Fatalf("ErrReversed = %v for %q (%v)", got, tc.raw, err)
			}
			if err == nil && st.Detail != strings.ToUpper(tc.raw) {
				t.Fatalf("detail %q", st.Detail)
			}
		})
	}
}

func TestTransferStatusNotFoundOnlyForD02(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		found  bool // want ErrNotFound
	}{
		"D02":                  {200, code("D02"), true},
		"D02 with HTTP 404":    {404, code("D02"), true},
		"D03 is not not-found": {200, code("D03"), false},
		"D01 is not not-found": {200, code("D01"), false},
		"D06 is not not-found": {200, code("D06"), false},
		"bare 404":             {404, ``, false},
		"404 with other code":  {404, code("99"), false},
		"400":                  {400, code("99"), false},
		"500":                  {500, `oops`, false},
		"success false, no id": {200, `{"requestSuccessful":false,"responseCode":"99"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake{status: func(string) (int, string) { return tc.status, tc.body }}
			c, _ := setup(t, f, nil)
			_, err := c.TransferStatus(context.Background(), "ps_x")
			if err == nil || errors.Is(err, payment.ErrNotFound) != tc.found {
				t.Fatalf("got %v, want not-found %v", err, tc.found)
			}
		})
	}
}

func TestReferenceIsEscapedInTheQuery(t *testing.T) {
	var got string
	f := &fake{status: func(ref string) (int, string) { got = ref; return 200, ok(`{"status":"PENDING"}`) }}
	c, _ := setup(t, f, nil)
	if _, err := c.TransferStatus(context.Background(), "a b&c=d"); err != nil {
		t.Fatal(err)
	}
	if got != "a b&c=d" {
		t.Fatalf("server saw %q", got)
	}
}

func TestInvalidRequestsNeverReachMonnify(t *testing.T) {
	for name, mod := range map[string]func(*payment.TransferRequest){
		"no reference":    func(r *payment.TransferRequest) { r.Reference = "" },
		"zero amount":     func(r *payment.TransferRequest) { r.Amount = 0 },
		"negative amount": func(r *payment.TransferRequest) { r.Amount = -5 },
		"no bank code":    func(r *payment.TransferRequest) { r.Destination.BankCode = "" },
		"no account":      func(r *payment.TransferRequest) { r.Destination.AccountNumber = "" },
		"no account name": func(r *payment.TransferRequest) { r.Destination.AccountName = "  " },
	} {
		t.Run(name, func(t *testing.T) {
			f := &fake{}
			c, _ := setup(t, f, nil)
			r := req()
			mod(&r)
			if _, err := c.Transfer(context.Background(), r); !errors.Is(err, payment.ErrRejected) {
				t.Fatalf("got %v", err)
			}
			if f.logins != 0 || f.calls != 0 {
				t.Fatal("an invalid request used the network")
			}
		})
	}
}

func TestNewClientValidatesConfig(t *testing.T) {
	good := monnify.Config{BaseURL: "https://sandbox.monnify.com", APIKey: "k", SecretKey: "s", SourceAccountNumber: "1"}
	if _, err := monnify.NewClient(good); err != nil {
		t.Fatal(err)
	}
	for name, mod := range map[string]func(*monnify.Config){
		"no base url":   func(c *monnify.Config) { c.BaseURL = "" },
		"bad scheme":    func(c *monnify.Config) { c.BaseURL = "ftp://x" },
		"no host":       func(c *monnify.Config) { c.BaseURL = "https://" },
		"no api key":    func(c *monnify.Config) { c.APIKey = "" },
		"no secret":     func(c *monnify.Config) { c.SecretKey = "" },
		"no source acc": func(c *monnify.Config) { c.SourceAccountNumber = "" },
	} {
		cfg := good
		mod(&cfg)
		if _, err := monnify.NewClient(cfg); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// The default client must not follow redirects: a money request is never
// silently re-sent somewhere else.
func TestDefaultClientDoesNotFollowRedirects(t *testing.T) {
	var hits int
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, err := monnify.NewClient(monnify.Config{BaseURL: srv.URL, APIKey: "k", SecretKey: "s", SourceAccountNumber: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.TransferStatus(context.Background(), "ps_x"); err == nil {
		t.Fatal("want an error")
	}
	if hits != 0 {
		t.Fatal("the redirect was followed")
	}
}

func TestConcurrentCallsShareOneLogin(t *testing.T) {
	f := &fake{}
	c, _ := setup(t, f, nil)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.TransferStatus(context.Background(), "ps_x"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if f.logins != 1 {
		t.Fatalf("%d logins for 20 concurrent calls", f.logins)
	}
}

func TestResolveAccountReturnsTheBanksName(t *testing.T) {
	f := &fake{validate: func(a, b string) (int, string) {
		return 200, ok(`{"accountNumber":"` + a + `","accountName":"  ADA   OBI ","bankCode":"` + b + `"}`)
	}}
	c, _ := setup(t, f, nil)
	name, err := c.ResolveAccount(context.Background(), "058", acctNo)
	if err != nil || name != "ADA OBI" {
		t.Fatalf("%q %v", name, err)
	}
}

func TestResolveAccountSendsAnEscapedQuery(t *testing.T) {
	var a, b string
	f := &fake{validate: func(acc, bank string) (int, string) {
		a, b = acc, bank
		return 200, ok(`{"accountNumber":"` + acc + `","accountName":"X","bankCode":"` + bank + `"}`)
	}}
	c, _ := setup(t, f, nil)
	_, _ = c.ResolveAccount(context.Background(), "05&8", "01 23")
	if a != "01 23" || b != "05&8" {
		t.Fatalf("server saw %q %q", a, b)
	}
}

func TestResolveAccountOutcomes(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		notFound bool
		wantErr  bool
	}{
		{"a wrong number, as the real sandbox answers", 404, `{"requestSuccessful":false,"responseMessage":"Invalid account details supplied","responseCode":"99"}`, true, true},
		{"the same message on a 422", 422, `{"requestSuccessful":false,"responseMessage":"Invalid account details supplied","responseCode":"99"}`, true, true},
		{"an unknown client error is not a missing account", 400, code("D01"), false, true},
		{"unprocessable, unknown code", 422, code("D01"), false, true},
		{"code 99 alone is not a missing account", 422, code("99"), false, true},
		{"the deprecated-endpoint answer", 422, `{"requestSuccessful":false,"responseMessage":"This API endpoint has been deprecated and is no longer available.","responseCode":"99"}`, false, true},
		{"a 404 json error page", 404, `{"timestamp":"x","status":404,"error":"Not Found","path":"/api/v2/x"}`, false, true},
		{"a bare 404", 404, code("D01"), false, true},
		{"server error", 500, ``, false, true},
		{"rate limited", 429, ``, false, true},
		{"gateway", 502, `<html>`, false, true},
		{"ok but not code 0", 200, code("99"), false, true},
		{"ok without a name", 200, ok(`{"accountNumber":"` + acctNo + `","accountName":"","bankCode":"058"}`), false, true},
		{"unreadable body", 200, ok(`"oops"`), false, true},
		{"answer for another account", 200, ok(`{"accountNumber":"9999999999","accountName":"X","bankCode":"058"}`), false, true},
		{"answer for another bank", 200, ok(`{"accountNumber":"` + acctNo + `","accountName":"X","bankCode":"044"}`), false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &fake{validate: func(string, string) (int, string) { return tc.status, tc.body }}
			c, _ := setup(t, f, nil)
			_, err := c.ResolveAccount(context.Background(), "058", acctNo)
			if (err != nil) != tc.wantErr || errors.Is(err, payment.ErrAccountNotFound) != tc.notFound {
				t.Fatalf("err=%v notFound=%v", err, tc.notFound)
			}
			if err != nil && strings.Contains(err.Error(), acctNo) {
				t.Fatalf("the account number must not appear in errors: %v", err)
			}
		})
	}
}

func TestResolveAccountTimeoutIsNotAMissingAccount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	f := &fake{validate: func(string, string) (int, string) { time.Sleep(200 * time.Millisecond); return 200, ok(`{}`) }}
	c, _ := setup(t, f, nil)
	if _, err := c.ResolveAccount(ctx, "058", acctNo); err == nil || errors.Is(err, payment.ErrAccountNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestResolveAccountRequiresBothValues(t *testing.T) {
	c, _ := setup(t, &fake{}, nil)
	for _, in := range [][2]string{{"", acctNo}, {"058", ""}} {
		if _, err := c.ResolveAccount(context.Background(), in[0], in[1]); err == nil || errors.Is(err, payment.ErrAccountNotFound) {
			t.Fatalf("%v", err)
		}
	}
}

func TestProviderMessageIsAvailableButNeverInTheErrorText(t *testing.T) {
	f := &fake{validate: func(string, string) (int, string) {
		return 404, `{"requestSuccessful":false,"responseMessage":"Invalid  account details supplied for ` + acctNo + `","responseCode":"99"}`
	}}
	c, _ := setup(t, f, nil)
	_, err := c.ResolveAccount(context.Background(), "058", acctNo)
	if err == nil {
		t.Fatal("want an error")
	}
	if got := monnify.Detail(err); got != "Invalid account details supplied for "+acctNo {
		t.Fatalf("detail = %q", got)
	}
	if strings.Contains(err.Error(), "Invalid") || strings.Contains(err.Error(), acctNo) {
		t.Fatalf("the message must stay out of Error(): %v", err)
	}
	if !errors.Is(err, payment.ErrAccountNotFound) {
		t.Fatal("wrapping the detail must not change which error it is")
	}
	if monnify.Detail(errors.New("plain")) != "" {
		t.Fatal("no detail for a plain error")
	}
}

func TestResolveAccountDoesNotUseTheDeprecatedV1Endpoint(t *testing.T) {
	f := &fake{validate: func(a, b string) (int, string) {
		return 200, ok(`{"accountNumber":"` + a + `","accountName":"ADA OBI","bankCode":"` + b + `","bankName":"GTBank"}`)
	}}
	c, _ := setup(t, f, nil)
	name, err := c.ResolveAccount(context.Background(), "058", acctNo)
	if err != nil || name != "ADA OBI" {
		t.Fatalf("%q %v: the client must call /api/v2, because v1 now answers 422 'deprecated'", name, err)
	}
}
