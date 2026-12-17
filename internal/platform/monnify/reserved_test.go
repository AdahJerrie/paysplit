package monnify_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"paysplit/internal/platform/monnify"
	"paysplit/internal/salaryacct"
)

const (
	refID   = "11111111-1111-1111-1111-111111111111"
	theBVN  = "22212345678"
	reserve = "/api/v2/bank-transfer/reserved-accounts"
)

// reserveFake answers login, create (POST) and lookup (GET) of reserved accounts.
type reserveFake struct {
	mu     sync.Mutex
	post   func(body []byte) (int, string)
	get    func(ref string) (int, string)
	posted []byte
	auth   string
	gets   int
}

func (f *reserveFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
	switch {
	case r.URL.Path == "/api/v1/auth/login":
		reply(200, `{"requestSuccessful":true,"responseMessage":"success","responseCode":"0","responseBody":{"accessToken":"tok-1","expiresIn":3599}}`)
	case r.URL.Path == reserve && r.Method == http.MethodPost:
		f.auth = r.Header.Get("Authorization")
		f.posted, _ = io.ReadAll(r.Body)
		reply(f.post(f.posted))
	case strings.HasPrefix(r.URL.Path, reserve+"/") && r.Method == http.MethodGet:
		f.gets++
		reply(f.get(strings.TrimPrefix(r.URL.Path, reserve+"/")))
	default:
		reply(404, ``)
	}
}

const twoBanks = `{"contractCode":"C1","accountReference":"` + refID + `","accounts":[
 {"bankCode":"035","bankName":"Wema Bank","accountNumber":"7000000001","accountName":"Ada Obi"},
 {"bankCode":"50515","bankName":"Moniepoint Microfinance Bank","accountNumber":"6254727989","accountName":"Ada Obi"}],"status":"ACTIVE"}`

func reserveSetup(t *testing.T, f *reserveFake, contract string) *monnify.Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := monnify.NewClient(monnify.Config{BaseURL: srv.URL, APIKey: apiKey, SecretKey: secretKey,
		SourceAccountNumber: source, ContractCode: contract,
		Now: func() time.Time { return time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func rq() salaryacct.ReserveRequest {
	return salaryacct.ReserveRequest{Reference: refID, AccountName: "Ada Obi", CustomerName: "Ada Obi", CustomerEmail: "ada@example.com", BVN: theBVN}
}

func TestReserveSendsTheDocumentedRequest(t *testing.T) {
	f := &reserveFake{post: func([]byte) (int, string) { return 200, ok(twoBanks) }}
	c := reserveSetup(t, f, "CONTRACT1")
	if _, err := c.Reserve(context.Background(), rq()); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(f.posted, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"accountReference": refID, "accountName": "Ada Obi", "currencyCode": "NGN", "contractCode": "CONTRACT1",
		"customerEmail": "ada@example.com", "customerName": "Ada Obi", "bvn": theBVN, "getAllAvailableBanks": true}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if f.auth != "Bearer tok-1" {
		t.Errorf("authorization %q", f.auth)
	}
}

func TestReservePrefersMoniepointElseTheFirstUsableAccount(t *testing.T) {
	f := &reserveFake{post: func([]byte) (int, string) { return 200, ok(twoBanks) }}
	got, err := reserveSetup(t, f, "C").Reserve(context.Background(), rq())
	if err != nil || got.Number != "6254727989" || got.BankCode != "50515" || got.BankName == "" || got.AccountName != "Ada Obi" {
		t.Fatalf("%+v %v", got, err)
	}
	// No Moniepoint, and the first entry has a malformed number: the next usable one wins.
	f.post = func([]byte) (int, string) {
		return 200, ok(`{"accounts":[{"bankCode":"035","bankName":"Wema","accountNumber":"123","accountName":"x"},{"bankCode":"232","bankName":"Sterling","accountNumber":"7000000002","accountName":"Ada Obi"}]}`)
	}
	got, err = reserveSetup(t, f, "C").Reserve(context.Background(), rq())
	if err != nil || got.Number != "7000000002" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestAFailedCreateFallsBackToTheExistingAccount(t *testing.T) {
	// Monnify does not document what a repeated reference returns; whatever it
	// is, an account that already exists for the reference is the answer.
	for name, post := range map[string]func([]byte) (int, string){
		"duplicate reference": func([]byte) (int, string) { return 400, code("99") },
		"server error":        func([]byte) (int, string) { return 500, `oops` },
		"success false":       func([]byte) (int, string) { return 200, code("99") },
	} {
		t.Run(name, func(t *testing.T) {
			f := &reserveFake{post: post, get: func(ref string) (int, string) {
				if ref != refID {
					t.Errorf("looked up %q", ref)
				}
				return 200, ok(twoBanks)
			}}
			got, err := reserveSetup(t, f, "C").Reserve(context.Background(), rq())
			if err != nil || got.Number != "6254727989" || f.gets != 1 {
				t.Fatalf("%+v %v gets=%d", got, err, f.gets)
			}
		})
	}
}

func TestReserveClassifiesFailuresWhenNothingExists(t *testing.T) {
	noAccount := func(string) (int, string) { return 404, code("99") }
	tests := []struct {
		name string
		post func([]byte) (int, string)
		want error
	}{
		{"invalid input is final", func([]byte) (int, string) { return 400, code("99") }, salaryacct.ErrRejected},
		{"validation error is final", func([]byte) (int, string) { return 422, code("99") }, salaryacct.ErrRejected},
		{"bad credentials can be retried", func([]byte) (int, string) { return 401, code("1") }, salaryacct.ErrUnavailable},
		{"rate limit can be retried", func([]byte) (int, string) { return 429, code("99") }, salaryacct.ErrUnavailable},
		{"outage can be retried", func([]byte) (int, string) { return 503, code("99") }, salaryacct.ErrUnavailable},
		{"unreadable reply can be retried", func([]byte) (int, string) { return 200, `<html>` }, salaryacct.ErrUnavailable},
		{"reply without an account can be retried", func([]byte) (int, string) { return 200, ok(`{"accounts":[]}`) }, salaryacct.ErrUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := &reserveFake{post: tc.post, get: noAccount}
			_, err := reserveSetup(t, f, "C").Reserve(context.Background(), rq())
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if errors.Is(err, salaryacct.ErrRejected) == errors.Is(err, salaryacct.ErrUnavailable) {
				t.Fatalf("error must be exactly one of rejected or unavailable: %v", err)
			}
		})
	}
}

func TestReserveErrorsNeverHoldPersonalDataOrMonnifyText(t *testing.T) {
	f := &reserveFake{
		post: func([]byte) (int, string) { return 400, code("99") }, // message holds "free text 0123456789"
		get:  func(string) (int, string) { return 404, code("99") },
	}
	_, err := reserveSetup(t, f, "C").Reserve(context.Background(), rq())
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, leak := range []string{theBVN, "ada@example.com", "Ada Obi", "free text", "0123456789", apiKey, secretKey, "tok-1"} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("error leaks %q: %v", leak, err)
		}
	}
}

func TestReserveNeedsAContractCodeAndTheBasicFields(t *testing.T) {
	f := &reserveFake{post: func([]byte) (int, string) { t.Error("a request was sent"); return 200, ok(twoBanks) }}
	if _, err := reserveSetup(t, f, "").Reserve(context.Background(), rq()); !errors.Is(err, salaryacct.ErrUnavailable) {
		t.Fatalf("no contract code: %v", err)
	}
	for _, mod := range []func(*salaryacct.ReserveRequest){
		func(r *salaryacct.ReserveRequest) { r.Reference = "" },
		func(r *salaryacct.ReserveRequest) { r.CustomerEmail = "" },
		func(r *salaryacct.ReserveRequest) { r.AccountName = "" },
	} {
		r := rq()
		mod(&r)
		if _, err := reserveSetup(t, f, "C").Reserve(context.Background(), r); !errors.Is(err, salaryacct.ErrRejected) {
			t.Fatalf("incomplete request: %v", err)
		}
	}
}

func TestReserveSendsANINInsteadOfABVNWhenThatIsWhatWasVerified(t *testing.T) {
	f := &reserveFake{post: func([]byte) (int, string) { return 200, ok(twoBanks) }}
	c := reserveSetup(t, f, "C")
	q := rq()
	q.BVN, q.NIN = "", "12345678901"
	if _, err := c.Reserve(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(f.posted, &got); err != nil {
		t.Fatal(err)
	}
	if got["nin"] != "12345678901" {
		t.Errorf("nin = %v", got["nin"])
	}
	if _, has := got["bvn"]; has {
		t.Errorf("an empty bvn must not be sent: %v", got["bvn"])
	}
}
