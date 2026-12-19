package hepaid_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/platform/hepaid"
	"paysplit/internal/salaryacct"
	"paysplit/internal/split"
	"paysplit/internal/webhook"
)

const testKey = "hp_test_sk_abcdef123456"

type call struct {
	method, path, query, auth, idem, body string
}

// fake serves canned answers and records what it was sent.
type fake struct {
	t     *testing.T
	calls []call
	reply func(c call) (int, string)
	srv   *httptest.Server
}

func newFake(t *testing.T, reply func(c call) (int, string)) (*fake, *hepaid.Client) {
	t.Helper()
	f := &fake{t: t, reply: reply}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c := call{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), r.Header.Get("Idempotency-Key"), string(b)}
		f.calls = append(f.calls, c)
		code, body := f.reply(c)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(f.srv.Close)
	var n atomic.Int64
	c, err := hepaid.NewClient(hepaid.Config{
		BaseURL: f.srv.URL + "/v1", SecretKey: testKey,
		NewKey: func() string { return fmt.Sprintf("key-%d", n.Add(1)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func ok(data string) string { return `{"success":true,"data":` + data + `,"error":null}` }
func fail(code, msg string) string {
	return `{"success":false,"data":null,"error":{"code":"` + code + `","message":"` + msg + `"}}`
}

func TestNewClientValidatesKeyAndURL(t *testing.T) {
	for _, tc := range []struct {
		name, url, key string
		ok             bool
		mode           string
	}{
		{"test key", "https://x.example/v1", "hp_test_sk_abcd", true, hepaid.ModeTest},
		{"live key", "https://x.example/v1", "hp_live_sk_abcd", true, hepaid.ModeLive},
		{"public key", "https://x.example/v1", "hp_test_pk_abcd", false, ""},
		{"webhook secret", "https://x.example/v1", "whsec_abcdefgh", false, ""},
		{"empty key", "https://x.example/v1", "", false, ""},
		{"no scheme", "x.example/v1", "hp_test_sk_abcd", false, ""},
		{"ftp", "ftp://x.example/v1", "hp_test_sk_abcd", false, ""},
		{"credentials in url", "https://u:p@x.example/v1", "hp_test_sk_abcd", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := hepaid.NewClient(hepaid.Config{BaseURL: tc.url, SecretKey: tc.key})
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && strings.Contains(err.Error(), tc.key) && tc.key != "" {
				t.Fatalf("error leaks the key: %v", err)
			}
			if tc.ok && c.Mode() != tc.mode {
				t.Fatalf("mode = %s, want %s", c.Mode(), tc.mode)
			}
		})
	}
}

func TestResolveAccount(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		wantName string
		wantErr  error // nil: success. errAny: any error that is not ErrAccountNotFound.
		notFound bool
	}{
		{name: "found", status: 200, body: ok(`{"bankCode":"232","accountNumber":"0068687503","accountName":"  DAMILARE   SAMUEL OGUNNAIKE "}`), wantName: "DAMILARE SAMUEL OGUNNAIKE"},
		{name: "no such account", status: 422, body: fail("invalid_recipient", "Invalid account details supplied"), notFound: true},
		{name: "unauthorized is unknown", status: 401, body: fail("unauthorized", "bad key"), wantErr: errors.New("x")},
		{name: "rate limited is unknown", status: 429, body: fail("rate_limited", "slow"), wantErr: errors.New("x")},
		{name: "no gateway is unknown", status: 422, body: fail("no_gateway_available", "none"), wantErr: errors.New("x")},
		{name: "server error is unknown", status: 500, body: fail("internal_error", "boom"), wantErr: errors.New("x")},
		{name: "html is unknown", status: 502, body: "<html>bad gateway</html>", wantErr: errors.New("x")},
		{name: "different account echoed", status: 200, body: ok(`{"bankCode":"232","accountNumber":"1111111111","accountName":"SOMEONE"}`), wantErr: errors.New("x")},
		{name: "empty name", status: 200, body: ok(`{"bankCode":"232","accountNumber":"0068687503","accountName":"  "}`), wantErr: errors.New("x")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFake(t, func(call) (int, string) { return tc.status, tc.body })
			name, err := c.ResolveAccount(context.Background(), "232", "0068687503")
			switch {
			case tc.notFound:
				if !errors.Is(err, payment.ErrAccountNotFound) {
					t.Fatalf("err = %v, want ErrAccountNotFound", err)
				}
			case tc.wantErr != nil:
				if err == nil || errors.Is(err, payment.ErrAccountNotFound) {
					t.Fatalf("err = %v, want a plain error", err)
				}
			default:
				if err != nil || name != tc.wantName {
					t.Fatalf("got %q, %v", name, err)
				}
			}
			if err != nil && strings.Contains(err.Error(), "0068687503") {
				t.Fatalf("error leaks the account number: %v", err)
			}
			c0 := f.calls[0]
			if c0.method != "GET" || c0.path != "/v1/banks/resolve" || c0.auth != "Bearer "+testKey {
				t.Fatalf("unexpected request %+v", c0)
			}
			if !strings.Contains(c0.query, "bankCode=232") || !strings.Contains(c0.query, "currency=NGN") {
				t.Fatalf("query = %s", c0.query)
			}
		})
	}
}

func TestErrorsNeverCarryProviderMessageButDetailDoes(t *testing.T) {
	_, c := newFake(t, func(call) (int, string) { return 422, fail("invalid_recipient", "No account 0068687503 at bank") })
	_, err := c.ResolveAccount(context.Background(), "232", "0068687503")
	if strings.Contains(err.Error(), "No account") {
		t.Fatalf("Error() leaks provider message: %v", err)
	}
	if d := hepaid.Detail(err); !strings.Contains(d, "No account") {
		t.Fatalf("Detail = %q", d)
	}
}

func goodRequest() payment.TransferRequest {
	return payment.TransferRequest{
		Reference: "ps_0123456789abcdef0123456789abcdef", Amount: 10000, Narration: "PaySplit",
		Destination: payment.Destination{BankCode: "232", AccountNumber: "0068687503", AccountName: "ADA OBI"},
	}
}

func TestTransferSendsTheRightRequest(t *testing.T) {
	f, c := newFake(t, func(call) (int, string) {
		return 200, ok(`{"reference":"ps_0123456789abcdef0123456789abcdef","status":"Pending","fee":0}`)
	})
	st, err := c.Transfer(context.Background(), goodRequest())
	if err != nil || st.State != payment.StatePending {
		t.Fatalf("got %+v, %v", st, err)
	}
	r := f.calls[0]
	if r.method != "POST" || r.path != "/v1/transfers" || r.idem == "" {
		t.Fatalf("request = %+v", r)
	}
	for _, want := range []string{`"reference":"ps_0123456789abcdef0123456789abcdef"`, `"amount":10000`, `"currency":"NGN"`, `"bankCode":"232"`, `"accountName":"ADA OBI"`} {
		if !strings.Contains(r.body, want) {
			t.Errorf("body %s lacks %s", r.body, want)
		}
	}
}

func TestEveryTransferAttemptUsesAFreshIdempotencyKey(t *testing.T) {
	// A fixed key would make HePaid replay one stored refusal forever.
	f, c := newFake(t, func(call) (int, string) { return 422, fail("insufficient_balance", "low") })
	for i := 0; i < 2; i++ {
		if _, err := c.Transfer(context.Background(), goodRequest()); err == nil {
			t.Fatal("want an error")
		}
	}
	if f.calls[0].idem == f.calls[1].idem {
		t.Fatalf("idempotency key reused: %s", f.calls[0].idem)
	}
}

func TestTransferOutcomes(t *testing.T) {
	const ref = "ps_0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		want      payment.State
		rejected  bool
		reversed  bool
		plainFail bool
	}{
		{name: "succeeded", status: 200, body: ok(`{"reference":"` + ref + `","status":"Succeeded"}`), want: payment.StateSuccessful},
		{name: "processing is pending", status: 200, body: ok(`{"reference":"` + ref + `","status":"Processing"}`), want: payment.StatePending},
		{name: "failed", status: 200, body: ok(`{"reference":"` + ref + `","status":"Failed","failureReason":"Bank refused"}`), want: payment.StateFailed},
		{name: "reversed", status: 200, body: ok(`{"reference":"` + ref + `","status":"Reversed"}`), reversed: true},
		{name: "unknown status", status: 200, body: ok(`{"reference":"` + ref + `","status":"Teleported"}`), plainFail: true},
		{name: "answer for another transfer", status: 200, body: ok(`{"reference":"ps_other","status":"Succeeded"}`), plainFail: true},
		{name: "validation failed is definite", status: 400, body: fail("validation_failed", "bad"), rejected: true},
		{name: "insufficient balance is retryable", status: 422, body: fail("insufficient_balance", "low"), plainFail: true},
		{name: "product disabled is retryable", status: 422, body: fail("product_disabled", "off"), plainFail: true},
		{name: "unauthorized is retryable", status: 401, body: fail("unauthorized", "x"), plainFail: true},
		{name: "idempotency in progress is unknown", status: 409, body: fail("idempotency_in_progress", "x"), plainFail: true},
		{name: "idempotency reused is unknown", status: 422, body: fail("idempotency_key_reused", "x"), plainFail: true},
		{name: "server error is unknown", status: 503, body: fail("unavailable", "x"), plainFail: true},
		{name: "html is unknown", status: 502, body: "oops", plainFail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := newFake(t, func(call) (int, string) { return tc.status, tc.body })
			st, err := c.Transfer(context.Background(), goodRequest())
			switch {
			case tc.rejected:
				if !errors.Is(err, payment.ErrRejected) {
					t.Fatalf("err = %v, want ErrRejected", err)
				}
			case tc.reversed:
				if !errors.Is(err, payment.ErrReversed) {
					t.Fatalf("err = %v, want ErrReversed", err)
				}
			case tc.plainFail:
				if err == nil || errors.Is(err, payment.ErrRejected) {
					t.Fatalf("err = %v, want a plain (unknown) error, never ErrRejected", err)
				}
			default:
				if err != nil || st.State != tc.want {
					t.Fatalf("got %+v, %v want %s", st, err, tc.want)
				}
			}
		})
	}
}

func TestDuplicateReferenceReportsWhatHePaidKnows(t *testing.T) {
	const ref = "ps_0123456789abcdef0123456789abcdef"
	f, c := newFake(t, func(r call) (int, string) {
		if r.method == "POST" {
			return 409, fail("duplicate_reference", "exists")
		}
		return 200, ok(`{"reference":"` + ref + `","status":"Succeeded"}`)
	})
	st, err := c.Transfer(context.Background(), goodRequest())
	if err != nil || st.State != payment.StateSuccessful {
		t.Fatalf("got %+v, %v", st, err)
	}
	if len(f.calls) != 2 || f.calls[1].path != "/v1/transfers/"+ref {
		t.Fatalf("calls = %+v", f.calls)
	}
}

func TestTransferIsCheckedLocallyBeforeAnythingIsSent(t *testing.T) {
	for name, mut := range map[string]func(*payment.TransferRequest){
		"zero amount":     func(r *payment.TransferRequest) { r.Amount = 0 },
		"negative amount": func(r *payment.TransferRequest) { r.Amount = money.Kobo(-1) },
		"bad reference":   func(r *payment.TransferRequest) { r.Reference = "has space" },
		"long reference":  func(r *payment.TransferRequest) { r.Reference = strings.Repeat("a", 101) },
		"short account":   func(r *payment.TransferRequest) { r.Destination.AccountNumber = "123" },
		"no name":         func(r *payment.TransferRequest) { r.Destination.AccountName = " " },
		"no bank":         func(r *payment.TransferRequest) { r.Destination.BankCode = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f, c := newFake(t, func(call) (int, string) { return 200, ok(`{}`) })
			rq := goodRequest()
			mut(&rq)
			if _, err := c.Transfer(context.Background(), rq); !errors.Is(err, payment.ErrRejected) {
				t.Fatalf("err = %v, want ErrRejected", err)
			}
			if len(f.calls) != 0 {
				t.Fatal("a request was sent")
			}
		})
	}
}

func TestNarrationIsCutToHundredCharacters(t *testing.T) {
	f, c := newFake(t, func(call) (int, string) { return 200, ok(`{"status":"Pending"}`) })
	rq := goodRequest()
	rq.Narration = strings.Repeat("é", 150)
	if _, err := c.Transfer(context.Background(), rq); err != nil {
		t.Fatal(err)
	}
	if strings.Count(f.calls[0].body, "é") != 100 {
		t.Fatalf("narration not cut to 100 runes: %s", f.calls[0].body)
	}
}

func TestTransferStatus(t *testing.T) {
	const ref = "ps_0123456789abcdef0123456789abcdef"
	_, c := newFake(t, func(r call) (int, string) {
		switch {
		case strings.HasSuffix(r.path, "/missing"):
			return 404, fail("not_found", "no")
		case strings.HasSuffix(r.path, "/boom"):
			return 500, fail("internal_error", "no")
		}
		return 200, ok(`{"reference":"` + ref + `","status":"Succeeded"}`)
	})
	if st, err := c.TransferStatus(context.Background(), ref); err != nil || st.State != payment.StateSuccessful {
		t.Fatalf("got %+v, %v", st, err)
	}
	if _, err := c.TransferStatus(context.Background(), "missing"); !errors.Is(err, payment.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	// An error that is not a clear 404 must never look like "never sent".
	if _, err := c.TransferStatus(context.Background(), "boom"); err == nil || errors.Is(err, payment.ErrNotFound) {
		t.Fatalf("err = %v, want unknown", err)
	}
	if _, err := c.TransferStatus(context.Background(), "has space"); err == nil || errors.Is(err, payment.ErrNotFound) {
		t.Fatalf("err = %v, want a plain error", err)
	}
}

func TestMapStatus(t *testing.T) {
	for in, want := range map[string]payment.State{
		"Pending": payment.StatePending, "processing": payment.StatePending,
		"SUCCEEDED": payment.StateSuccessful, "Failed": payment.StateFailed,
	} {
		if st, err := hepaid.MapStatus(in, ""); err != nil || st.State != want {
			t.Errorf("%s: got %+v, %v", in, st, err)
		}
	}
	if _, err := hepaid.MapStatus("Reversed", ""); !errors.Is(err, payment.ErrReversed) {
		t.Error("Reversed must wrap ErrReversed")
	}
	if _, err := hepaid.MapStatus("", ""); err == nil {
		t.Error("empty status must be an error")
	}
}

func reserveReq() salaryacct.ReserveRequest {
	return salaryacct.ReserveRequest{Reference: "7b0e9f4a-1111-4222-8333-444455556666", AccountName: "Ada Obi", CustomerName: "Ada Obi", CustomerEmail: "ada@example.com", BVN: "22222222222"}
}

const activeVA = `{"reference":"7b0e9f4a-1111-4222-8333-444455556666","status":"Active","accounts":[{"bankCode":"232","bankName":"Sterling  Bank","accountNumber":"1234567890","accountName":"Pay"},{"bankCode":"035","bankName":"Wema","accountNumber":"0987654321","accountName":"Pay"}]}`

func TestReserve(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   func(call) (int, string)
		want    string // account number
		wantErr error
		calls   int
	}{
		{name: "active", reply: func(call) (int, string) { return 200, ok(activeVA) }, want: "1234567890", calls: 1},
		{name: "pending then lookup finds it", reply: func(r call) (int, string) {
			if r.method == "POST" {
				return 200, ok(`{"reference":"7b0e9f4a-1111-4222-8333-444455556666","status":"Pending","accounts":[]}`)
			}
			return 200, ok(activeVA)
		}, want: "1234567890", calls: 2},
		{name: "duplicate reference uses lookup", reply: func(r call) (int, string) {
			if r.method == "POST" {
				return 409, fail("duplicate_reference", "x")
			}
			return 200, ok(activeVA)
		}, want: "1234567890", calls: 2},
		{name: "still pending is unavailable", reply: func(r call) (int, string) {
			return 200, ok(`{"status":"Pending","accounts":[]}`)
		}, wantErr: salaryacct.ErrUnavailable, calls: 2},
		{name: "gateway refused is rejected", reply: func(call) (int, string) { return 422, fail("gateway_refused", "cannot reserve more than 1") }, wantErr: salaryacct.ErrRejected, calls: 1},
		{name: "validation failed is rejected", reply: func(call) (int, string) { return 400, fail("validation_failed", "x") }, wantErr: salaryacct.ErrRejected, calls: 1},
		{name: "no gateway is unavailable", reply: func(call) (int, string) { return 422, fail("no_gateway_available", "x") }, wantErr: salaryacct.ErrUnavailable, calls: 1},
		{name: "rate limit is unavailable", reply: func(call) (int, string) { return 429, fail("rate_limited", "x") }, wantErr: salaryacct.ErrUnavailable, calls: 1},
		{name: "failed account is not used", reply: func(call) (int, string) {
			return 200, ok(`{"status":"Failed","accounts":[{"bankCode":"232","accountNumber":"1234567890"}]}`)
		}, wantErr: salaryacct.ErrUnavailable, calls: 2},
		{name: "reference mismatch is not used", reply: func(call) (int, string) {
			return 200, ok(`{"reference":"someone-else","status":"Active","accounts":[{"bankCode":"232","accountNumber":"1234567890"}]}`)
		}, wantErr: salaryacct.ErrUnavailable, calls: 2},
		{name: "bad account number is skipped", reply: func(call) (int, string) {
			return 200, ok(`{"status":"Active","accounts":[{"bankCode":"232","accountNumber":"12345"},{"bankCode":"035","accountNumber":"0987654321"}]}`)
		}, want: "0987654321", calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := newFake(t, tc.reply)
			a, err := c.Reserve(context.Background(), reserveReq())
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				for _, s := range []string{"22222222222", "ada@example.com"} {
					if strings.Contains(err.Error(), s) {
						t.Fatalf("error leaks %s", s)
					}
				}
			} else if err != nil || a.Number != tc.want {
				t.Fatalf("got %+v, %v", a, err)
			}
			if len(f.calls) != tc.calls {
				t.Fatalf("calls = %d, want %d", len(f.calls), tc.calls)
			}
		})
	}
}

func TestReserveRequestBody(t *testing.T) {
	f, c := newFake(t, func(call) (int, string) { return 200, ok(activeVA) })
	a, err := c.Reserve(context.Background(), reserveReq())
	if err != nil {
		t.Fatal(err)
	}
	if a.BankName != "Sterling Bank" || a.BankCode != "232" {
		t.Fatalf("account = %+v", a)
	}
	b := f.calls[0].body
	for _, want := range []string{`"reference":"7b0e9f4a-1111-4222-8333-444455556666"`, `"email":"ada@example.com"`, `"type":"Bvn"`, `"number":"22222222222"`, `"currency":"NGN"`} {
		if !strings.Contains(b, want) {
			t.Errorf("body %s lacks %s", b, want)
		}
	}
	// A NIN holder sends a Nin identity.
	f2, c2 := newFake(t, func(call) (int, string) { return 200, ok(activeVA) })
	rq := reserveReq()
	rq.BVN, rq.NIN = "", "33333333333"
	if _, err := c2.Reserve(context.Background(), rq); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f2.calls[0].body, `"type":"Nin"`) {
		t.Errorf("body = %s", f2.calls[0].body)
	}
}

func TestReserveRejectsIncompleteRequestsWithoutCalling(t *testing.T) {
	f, c := newFake(t, func(call) (int, string) { return 200, ok(activeVA) })
	rq := reserveReq()
	rq.CustomerEmail = ""
	if _, err := c.Reserve(context.Background(), rq); !errors.Is(err, salaryacct.ErrRejected) || len(f.calls) != 0 {
		t.Fatalf("err = %v calls = %d", err, len(f.calls))
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	var hits atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	defer srv.Close()
	c, _ := hepaid.NewClient(hepaid.Config{BaseURL: srv.URL + "/v1", SecretKey: testKey})
	if _, err := c.ResolveAccount(context.Background(), "232", "0068687503"); err == nil {
		t.Fatal("want an error")
	}
	if hits.Load() != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestNetworkErrorDoesNotLeakKeyOrURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c, _ := hepaid.NewClient(hepaid.Config{BaseURL: url + "/v1", SecretKey: testKey})
	_, err := c.Transfer(context.Background(), goodRequest())
	if err == nil || errors.Is(err, payment.ErrRejected) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), testKey) || strings.Contains(err.Error(), url) {
		t.Fatalf("error leaks: %v", err)
	}
}

func TestOversizedResponseIsCapped(t *testing.T) {
	_, c := newFake(t, func(call) (int, string) { return 200, `{"success":true,"data":"` + strings.Repeat("a", 2<<20) + `"}` })
	if _, err := c.ResolveAccount(context.Background(), "232", "0068687503"); err == nil {
		t.Fatal("want an error for a truncated body")
	}
}

// ---- webhooks ----

const whSecret = "whsec_0123456789abcdef"

var epoch = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

func newParser(t *testing.T, mut func(*hepaid.ParserConfig)) *hepaid.Parser {
	t.Helper()
	cfg := hepaid.ParserConfig{Secret: whSecret, Mode: hepaid.ModeTest, Now: func() time.Time { return epoch }}
	if mut != nil {
		mut(&cfg)
	}
	p, err := hepaid.NewParser(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNewParserValidates(t *testing.T) {
	for name, cfg := range map[string]hepaid.ParserConfig{
		"no whsec prefix":   {Secret: "abcdefghijklmnop", Mode: hepaid.ModeTest},
		"too short":         {Secret: "whsec_", Mode: hepaid.ModeTest},
		"bad previous":      {Secret: whSecret, PreviousSecret: "nope", Mode: hepaid.ModeTest},
		"missing mode":      {Secret: whSecret},
		"unknown mode text": {Secret: whSecret, Mode: "Staging"},
	} {
		if _, err := hepaid.NewParser(cfg); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestVerify(t *testing.T) {
	body := []byte(`{"id":"evt_1"}`)
	p := newParser(t, nil)
	good := hepaid.Sign(whSecret, epoch, body)
	ts := fmt.Sprint(epoch.Unix())
	old := hepaid.Sign(whSecret, epoch.Add(-10*time.Minute), body)
	future := hepaid.Sign(whSecret, epoch.Add(10*time.Minute), body)
	other := hepaid.Sign("whsec_someoneelse1234", epoch, body)
	for name, tc := range map[string]struct {
		body   []byte
		header string
		ok     bool
	}{
		"valid":                {body, good, true},
		"valid with spaces":    {body, strings.Replace(good, ",", ", ", 1), true},
		"v1 before t":          {body, "v1=" + strings.Split(good, "v1=")[1] + ",t=" + ts, true},
		"edge of tolerance":    {body, hepaid.Sign(whSecret, epoch.Add(-5*time.Minute), body), true},
		"tampered body":        {[]byte(`{"id":"evt_2"}`), good, false},
		"wrong secret":         {body, other, false},
		"too old (replay)":     {body, old, false},
		"too far in future":    {body, future, false},
		"empty header":         {body, "", false},
		"no signature":         {body, "t=" + ts, false},
		"no timestamp":         {body, "v1=" + strings.Split(good, "v1=")[1], false},
		"non numeric time":     {body, "t=abc,v1=00", false},
		"timestamp swapped":    {body, strings.Replace(good, ts, fmt.Sprint(epoch.Unix()+1), 1), false},
		"uppercase hex is not": {body, strings.ToUpper(good), false},
	} {
		t.Run(name, func(t *testing.T) {
			err := p.Verify(tc.body, tc.header)
			if tc.ok && err != nil {
				t.Fatalf("err = %v", err)
			}
			if !tc.ok && !errors.Is(err, webhook.ErrInvalidSignature) {
				t.Fatalf("err = %v, want ErrInvalidSignature", err)
			}
		})
	}
}

func TestVerifyAcceptsPreviousSecretDuringRotation(t *testing.T) {
	body := []byte(`{}`)
	p := newParser(t, func(c *hepaid.ParserConfig) { c.PreviousSecret = "whsec_previous123456" })
	if err := p.Verify(body, hepaid.Sign("whsec_previous123456", epoch, body)); err != nil {
		t.Fatalf("previous secret refused: %v", err)
	}
	if err := p.Verify(body, hepaid.Sign(whSecret, epoch, body)); err != nil {
		t.Fatalf("current secret refused: %v", err)
	}
	if err := newParser(t, nil).Verify(body, hepaid.Sign("whsec_previous123456", epoch, body)); err == nil {
		t.Fatal("previous secret must be refused once rotation is over")
	}
}

func evt(id, typ, mode, data string) []byte {
	return []byte(fmt.Sprintf(`{"id":%q,"type":%q,"createdAt":"2026-12-19T12:00:00Z","mode":%q,"data":%s}`, id, typ, mode, data))
}

const payInData = `{"transaction":{"id":"t1","reference":"TXN-1","status":"Succeeded","amount":2300000,"amountPaid":2300000,"fee":46000,"source":"VirtualAccount"},"virtualAccount":{"reference":"7b0e9f4a-1111-4222-8333-444455556666","currency":"NGN"}}`

func TestParsePayIn(t *testing.T) {
	p := newParser(t, nil)
	ev, err := p.Parse(evt("evt_1", "virtual_account.credited", "Test", payInData))
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != webhook.KindPayIn || ev.Provider != "hepaid" || ev.EventID != "evt_1" ||
		ev.AccountRef != "7b0e9f4a-1111-4222-8333-444455556666" || ev.TransactionRef != "TXN-1" || ev.Amount != 2300000 {
		t.Fatalf("event = %+v", ev)
	}
}

func TestParsePayInEdgeCases(t *testing.T) {
	p := newParser(t, nil)
	pay := func(old, new string) string { return strings.Replace(payInData, old, new, 1) }
	for name, tc := range map[string]struct {
		data      string
		malformed bool
		ignored   bool
	}{
		"not succeeded":       {data: pay(`"Succeeded"`, `"Pending"`), ignored: true},
		"other source":        {data: pay(`"VirtualAccount"`, `"Card"`), ignored: true},
		"not naira":           {data: pay(`"NGN"`, `"USD"`), ignored: true},
		"fractional amount":   {data: pay(`"amountPaid":2300000`, `"amountPaid":23000.5`), malformed: true},
		"exponent amount":     {data: pay(`"amountPaid":2300000`, `"amountPaid":2.3e6`), malformed: true},
		"zero amount":         {data: pay(`"amountPaid":2300000`, `"amountPaid":0`), malformed: true},
		"negative amount":     {data: pay(`"amountPaid":2300000`, `"amountPaid":-5`), malformed: true},
		"missing amount":      {data: pay(`"amountPaid":2300000,`, ``), malformed: true},
		"no account ref":      {data: pay(`"reference":"7b0e9f4a-1111-4222-8333-444455556666"`, `"reference":""`), malformed: true},
		"no transaction ref":  {data: pay(`"reference":"TXN-1"`, `"reference":""`), malformed: true},
		"data is not objects": {data: `"nope"`, malformed: true},
	} {
		t.Run(name, func(t *testing.T) {
			ev, err := p.Parse(evt("evt_x", "virtual_account.credited", "Test", tc.data))
			switch {
			case tc.malformed:
				if !errors.Is(err, webhook.ErrMalformed) {
					t.Fatalf("err = %v, want ErrMalformed", err)
				}
			case tc.ignored:
				if err != nil || ev.Kind != webhook.KindIgnored || ev.Note == "" {
					t.Fatalf("got %+v, %v", ev, err)
				}
			}
		})
	}
}

func TestParseTransfers(t *testing.T) {
	p := newParser(t, nil)
	const ref = "ps_0123456789abcdef0123456789abcdef"
	for typ, tc := range map[string]struct {
		status string
		want   split.Outcome
	}{
		"transfer.succeeded": {"Succeeded", split.OutcomeConfirmed},
		"transfer.failed":    {"Failed", split.OutcomeFailed},
		"transfer.reversed":  {"Reversed", split.OutcomeReversed},
	} {
		t.Run(typ, func(t *testing.T) {
			ev, err := p.Parse(evt("evt_t", typ, "Test", `{"reference":"`+ref+`","status":"`+tc.status+`"}`))
			if err != nil || ev.Kind != webhook.KindTransferSettled || ev.Outcome != tc.want || ev.TransferRef != ref {
				t.Fatalf("got %+v, %v", ev, err)
			}
		})
	}
	// A status that contradicts the event type is refused, not guessed.
	if _, err := p.Parse(evt("e", "transfer.succeeded", "Test", `{"reference":"`+ref+`","status":"Failed"}`)); !errors.Is(err, webhook.ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
	// A transfer that is not ours is recorded and ignored.
	ev, err := p.Parse(evt("e", "transfer.succeeded", "Test", `{"reference":"someone-elses","status":"Succeeded"}`))
	if err != nil || ev.Kind != webhook.KindIgnored || ev.Note == "" {
		t.Fatalf("got %+v, %v", ev, err)
	}
	if _, err := p.Parse(evt("e", "transfer.succeeded", "Test", `{}`)); !errors.Is(err, webhook.ErrMalformed) {
		t.Fatalf("err = %v, want ErrMalformed", err)
	}
}

func TestParseEnvelope(t *testing.T) {
	p := newParser(t, nil)
	for name, body := range map[string]string{
		"not json":   `{`,
		"no id":      `{"type":"ping","mode":"Test","data":{}}`,
		"no type":    `{"id":"e","mode":"Test","data":{}}`,
		"no mode":    `{"id":"e","type":"ping","data":{}}`,
		"empty body": ``,
	} {
		if _, err := p.Parse([]byte(body)); !errors.Is(err, webhook.ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
	ev, err := p.Parse(evt("evt_ping", "ping", "Test", `{}`))
	if err != nil || ev.Kind != webhook.KindIgnored || ev.EventID != "evt_ping" || ev.Note == "" {
		t.Fatalf("ping: %+v, %v", ev, err)
	}
}

func TestEventsForTheOtherModeAreIgnored(t *testing.T) {
	// A live event must never credit a test server, and the reverse.
	for _, tc := range []struct{ server, event string }{{hepaid.ModeTest, "Live"}, {hepaid.ModeLive, "Test"}} {
		p := newParser(t, func(c *hepaid.ParserConfig) { c.Mode = tc.server })
		ev, err := p.Parse(evt("evt_m", "virtual_account.credited", tc.event, payInData))
		if err != nil || ev.Kind != webhook.KindIgnored || !strings.Contains(ev.Note, "mode") {
			t.Fatalf("server %s event %s: got %+v, %v", tc.server, tc.event, ev, err)
		}
	}
}

func TestParsePayInFee(t *testing.T) {
	p := newParser(t, nil)
	ev, err := p.Parse(evt("evt_f", "virtual_account.credited", "Test", payInData))
	if err != nil || ev.Fee != 46000 || ev.Amount != 2300000 {
		t.Fatalf("%+v %v", ev, err)
	}
	noFee := strings.Replace(payInData, `"fee":46000,`, ``, 1)
	if ev, err := p.Parse(evt("evt_g", "virtual_account.credited", "Test", noFee)); err != nil || ev.Fee != 0 {
		t.Fatalf("absent fee: %+v %v", ev, err)
	}
	for name, fee := range map[string]string{"negative": `-1`, "fractional": `460.5`, "as large as the amount": `2300000`, "larger": `2300001`} {
		bad := strings.Replace(payInData, `"fee":46000`, `"fee":`+fee, 1)
		if _, err := p.Parse(evt("evt_h", "virtual_account.credited", "Test", bad)); !errors.Is(err, webhook.ErrMalformed) {
			t.Errorf("%s: err = %v, want ErrMalformed", name, err)
		}
	}
}

func TestSimulatedEventsAreRefusedOnALiveServer(t *testing.T) {
	live := newParser(t, func(c *hepaid.ParserConfig) { c.Mode = hepaid.ModeLive })
	ev, err := live.Parse(evt(hepaid.SimulatedPrefix+"1", "virtual_account.credited", "Live", payInData))
	if err != nil || ev.Kind != webhook.KindIgnored || !strings.Contains(ev.Note, "simulated") {
		t.Fatalf("%+v %v", ev, err)
	}
	test := newParser(t, nil)
	if ev, err := test.Parse(evt(hepaid.SimulatedPrefix+"1", "virtual_account.credited", "Test", payInData)); err != nil || ev.Kind != webhook.KindPayIn {
		t.Fatalf("a test server must accept it: %+v %v", ev, err)
	}
}
