package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"paysplit/internal/httpapi"
	"paysplit/internal/webhook"
)

type pinger struct{ err error }

func (p pinger) Ping(context.Context) error { return p.err }

type whFake struct {
	res  webhook.Result
	err  error
	body []byte
	sig  string
	n    int
}

func (f *whFake) Handle(_ context.Context, body []byte, sig string) (webhook.Result, error) {
	f.n++
	f.body, f.sig = body, sig
	return f.res, f.err
}

func do(t *testing.T, h http.Handler, method, path string, body []byte, sig string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if sig != "" {
		req.Header.Set(httpapi.SignatureHeader, sig)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return m
}

func TestHealth(t *testing.T) {
	up := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}})
	if rec := do(t, up, "GET", "/health", nil, ""); rec.Code != 200 || decode(t, rec)["status"] != "ok" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	down := httpapi.New(httpapi.Deps{DB: pinger{err: errors.New("dial tcp 10.0.0.1:5432: secret-host unreachable")}, Webhook: &whFake{}})
	rec := do(t, down, "GET", "/health", nil, "")
	if rec.Code != 503 || strings.Contains(rec.Body.String(), "secret-host") {
		t.Fatalf("%d %s: the body must not explain", rec.Code, rec.Body)
	}
}

func TestWebhookStatusCodes(t *testing.T) {
	tests := []struct {
		name string
		res  webhook.Result
		err  error
		want int
	}{
		{"handled", webhook.Result{Kind: webhook.KindPayIn}, nil, 200},
		{"duplicate", webhook.Result{Duplicate: true}, nil, 200},
		{"bad signature", webhook.Result{}, webhook.ErrInvalidSignature, 401},
		{"bad signature, wrapped", webhook.Result{}, fmt.Errorf("x: %w", webhook.ErrInvalidSignature), 401},
		{"malformed", webhook.Result{}, webhook.ErrMalformed, 400},
		{"unknown account, retry later", webhook.Result{}, webhook.ErrUnknownAccount, 500},
		{"database trouble, retry later", webhook.Result{}, errors.New("pq: connection refused to db-host-secret"), 500},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{res: tc.res, err: tc.err}, Log: slog.New(slog.NewTextHandler(&logs, nil))})
			rec := do(t, h, "POST", "/webhooks/hepaid", []byte(`{"a":1}`), "sig")
			if rec.Code != tc.want {
				t.Fatalf("%d, want %d", rec.Code, tc.want)
			}
			if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "pq:") {
				t.Fatalf("the response explained the failure: %s", rec.Body)
			}
		})
	}
}

func TestWebhookPassesBodyAndSignatureUntouched(t *testing.T) {
	f := &whFake{}
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: f})
	body := []byte("{\"eventType\": \"X\",  \"n\": 1.50}\n")
	do(t, h, "POST", "/webhooks/hepaid", body, "abc123")
	if !bytes.Equal(f.body, body) || f.sig != "abc123" {
		t.Fatalf("the signature covers the exact bytes: %q %q", f.body, f.sig)
	}
	do(t, h, "POST", "/webhooks/hepaid", body, "")
	if f.sig != "" {
		t.Fatal("a missing signature must reach the service as empty")
	}
}

func TestWebhookDuplicateFlagIsReported(t *testing.T) {
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{res: webhook.Result{Duplicate: true}}})
	if m := decode(t, do(t, h, "POST", "/webhooks/hepaid", []byte("{}"), "s")); m["duplicate"] != true || m["received"] != true {
		t.Fatalf("%v", m)
	}
}

func TestOversizedBodyIsRefusedWithoutCallingTheService(t *testing.T) {
	f := &whFake{}
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: f})
	rec := do(t, h, "POST", "/webhooks/hepaid", bytes.Repeat([]byte("a"), (1<<20)+1), "s")
	if rec.Code != 413 || f.n != 0 {
		t.Fatalf("%d, service called %d times", rec.Code, f.n)
	}
	if rec := do(t, h, "POST", "/webhooks/hepaid", bytes.Repeat([]byte("a"), 1<<20), "s"); rec.Code != 200 {
		t.Fatalf("a body at the limit is fine: %d", rec.Code)
	}
}

func TestMethodsAndUnknownPaths(t *testing.T) {
	f := &whFake{}
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: f})
	if rec := do(t, h, "GET", "/webhooks/hepaid", nil, ""); rec.Code != 405 {
		t.Fatalf("%d", rec.Code)
	}
	if rec := do(t, h, "POST", "/health", nil, ""); rec.Code != 405 {
		t.Fatalf("%d", rec.Code)
	}
	if rec := do(t, h, "GET", "/nope", nil, ""); rec.Code != 404 {
		t.Fatalf("%d", rec.Code)
	}
	if f.n != 0 {
		t.Fatal("the service must not be called")
	}
}

func TestLogsCarryNoBodyOrSignature(t *testing.T) {
	var logs bytes.Buffer
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{err: errors.New("boom")}, Log: slog.New(slog.NewTextHandler(&logs, nil))})
	do(t, h, "POST", "/webhooks/hepaid", []byte(`{"customerEmail":"ada@example.com","accountNumber":"0123456789"}`), "topsecretsignature")
	for _, leak := range []string{"ada@example.com", "0123456789", "topsecretsignature"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("the log contains %q: %s", leak, logs.String())
		}
	}
}

func TestOnlyTheActiveProvidersWebhookRouteExists(t *testing.T) {
	wh := &whFake{res: webhook.Result{Kind: webhook.KindPayIn}}
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: wh, WebhookProvider: "hepaid", WebhookSignatureHeader: "HePaid-Signature"})

	req := httptest.NewRequest("POST", "/webhooks/hepaid", strings.NewReader(`{}`))
	req.Header.Set("HePaid-Signature", "t=1,v1=abc")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || wh.sig != "t=1,v1=abc" || wh.n != 1 {
		t.Fatalf("hepaid route: %d sig=%q calls=%d", rec.Code, wh.sig, wh.n)
	}
	// The retired Monnify route is gone: its webhooks are not accepted.
	if rec := do(t, h, "POST", "/webhooks/monnify", []byte(`{}`), "x"); rec.Code != 404 || wh.n != 1 {
		t.Fatalf("the retired monnify route: %d calls=%d", rec.Code, wh.n)
	}
	// A signature in the wrong header is not read.
	wh2 := &whFake{}
	h2 := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: wh2, WebhookProvider: "hepaid", WebhookSignatureHeader: "HePaid-Signature"})
	wrong := httptest.NewRequest("POST", "/webhooks/hepaid", strings.NewReader(`{}`))
	wrong.Header.Set("X-Other-Signature", "wrong-header")
	h2.ServeHTTP(httptest.NewRecorder(), wrong)
	if wh2.sig != "" {
		t.Fatalf("read the signature from the wrong header: %q", wh2.sig)
	}
}
