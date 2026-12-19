package httpapi_test

import (
	"context"
	"crypto/tls"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
)

// Every answer carries the same headers, whatever the route and whatever the
// status, because the wrapper sits outside the edge as well as the router.
func TestSecurityHeadersAreOnEveryAnswer(t *testing.T) {
	want := map[string]string{
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
		"Referrer-Policy":         "no-referrer",
		"Cache-Control":           "no-store",
	}
	c := &clock{t: time.Unix(1_000_000, 0)}
	h := edgeServer(httpapi.Edge{PerMinute: 1, AllowedOrigins: []string{"https://app.example.com"}, Now: c.now})

	// 200 (health), 404 (no such route), 405 (wrong method), 403 (origin) and
	// 429 (rate limited) all pass through it.
	answers := []*httptest.ResponseRecorder{
		req(h, "GET", "/health", "203.0.113.5:1", nil),
		req(h, "GET", "/nothing-here", "203.0.113.6:1", nil),
		req(h, "GET", "/webhooks/hepaid", "203.0.113.7:1", nil),
		req(h, "POST", "/me", "203.0.113.8:1", map[string]string{"Origin": "https://evil.example.net"}),
		req(h, "GET", "/me", "203.0.113.9:1", nil),
		req(h, "GET", "/me", "203.0.113.9:1", nil), // over the limit of 1
	}
	codes := map[int]bool{}
	for _, rec := range answers {
		codes[rec.Code] = true
		for k, v := range want {
			if got := rec.Header().Get(k); got != v {
				t.Errorf("%d: %s = %q, want %q", rec.Code, k, got, v)
			}
		}
	}
	for _, code := range []int{200, 403, 404, 405, 429} {
		if !codes[code] {
			t.Errorf("no answer with status %d was exercised (got %v)", code, codes)
		}
	}
}

// HSTS binds a domain to https for a year, so it is sent only where the request
// really arrived over https. A plain-http local run must not be bound.
func TestHSTSOnlyOverTLS(t *testing.T) {
	h := edgeServer(httpapi.Edge{})
	if got := req(h, "GET", "/health", "203.0.113.5:1", nil).Header().Get("Strict-Transport-Security"); got != "" {
		t.Errorf("plain http carried HSTS: %q", got)
	}
	for _, proto := range []string{"https", "HTTPS", "https, http"} {
		rec := req(h, "GET", "/health", "203.0.113.5:1", map[string]string{"X-Forwarded-Proto": proto})
		if got := rec.Header().Get("Strict-Transport-Security"); !strings.HasPrefix(got, "max-age=31536000") {
			t.Errorf("X-Forwarded-Proto %q: HSTS = %q", proto, got)
		}
	}
	r := httptest.NewRequest("GET", "/health", nil)
	r.RemoteAddr = "203.0.113.5:1"
	r.TLS = &tls.ConnectionState{}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if got := rec.Header().Get("Strict-Transport-Security"); got == "" {
		t.Error("a TLS request carried no HSTS")
	}
}

// clientSpy records the client the identity service would count an attempt
// under, which is what keeps one person's failures off another person's budget.
type clientSpy struct {
	idFake
	seen []string
}

func (c *clientSpy) Login(ctx context.Context, email, password string) (identity.LoginResult, error) {
	c.seen = append(c.seen, identity.ClientOf(ctx))
	return identity.LoginResult{}, identity.ErrInvalidCredentials
}

// Without this wiring the attempt limits fall back to one bucket per email
// address, which is the lockout this exists to prevent. So the router must set
// the client on every request, and two clients must not look like one.
func TestTheRouterTellsIdentityWhichClientAsked(t *testing.T) {
	spy := &clientSpy{}
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: spy})
	body := `{"email":"a@example.com","password":"wrong password 1"}`
	for _, remote := range []string{"203.0.113.9:1111", "203.0.113.9:2222", "198.51.100.4:1"} {
		r := httptest.NewRequest("POST", "/auth/login", strings.NewReader(body))
		r.RemoteAddr = remote
		r.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	if len(spy.seen) != 3 {
		t.Fatalf("%d logins reached the service", len(spy.seen))
	}
	// The port is not part of the client; the address is.
	if spy.seen[0] != "203.0.113.9" || spy.seen[1] != "203.0.113.9" || spy.seen[2] != "198.51.100.4" {
		t.Fatalf("clients = %v", spy.seen)
	}
	if spy.seen[0] == identity.UnknownClient {
		t.Fatal("the router did not record the client at all")
	}
}
