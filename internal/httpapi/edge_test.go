package httpapi_test

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"paysplit/internal/httpapi"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func edgeServer(e httpapi.Edge) http.Handler {
	return httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Edge: e})
}

func req(h http.Handler, method, path, remote string, hdr map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(""))
	r.RemoteAddr = remote
	r.Host = "api.example.com"
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

func TestRateLimitIsPerClientAndRefills(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	h := edgeServer(httpapi.Edge{PerMinute: 3, Now: c.now})
	for i := 0; i < 3; i++ {
		if rec := req(h, "GET", "/me", "203.0.113.5:1000", nil); rec.Code == 429 {
			t.Fatalf("request %d limited too early", i)
		}
	}
	rec := req(h, "GET", "/me", "203.0.113.5:1001", nil)
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "rate_limited") {
		t.Fatalf("fourth request: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if rec := req(h, "GET", "/me", "203.0.113.6:1000", nil); rec.Code == 429 {
		t.Fatal("another client must have its own bucket")
	}
	c.t = c.t.Add(21 * time.Second) // 3 a minute refills one every 20 s
	if rec := req(h, "GET", "/me", "203.0.113.5:1002", nil); rec.Code == 429 {
		t.Fatal("the bucket must refill")
	}
	if rec := req(h, "GET", "/me", "203.0.113.5:1003", nil); rec.Code != 429 {
		t.Fatal("one token only")
	}
}

func TestHealthAndWebhookAreNeverLimited(t *testing.T) {
	h := edgeServer(httpapi.Edge{PerMinute: 1, StrictPerMinute: 1, Now: (&clock{t: time.Unix(1, 0)}).now})
	for i := 0; i < 20; i++ {
		if rec := req(h, "GET", "/health", "203.0.113.5:1", nil); rec.Code != 200 {
			t.Fatalf("health %d: %d", i, rec.Code)
		}
		if rec := req(h, "POST", "/webhooks/monnify", "203.0.113.5:1", nil); rec.Code == 429 {
			t.Fatalf("webhook %d was limited", i)
		}
	}
}

func TestStrictLimitCoversSecretGuessingAndPaidCalls(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: nil, Edge: httpapi.Edge{PerMinute: 100, StrictPerMinute: 2, Now: c.now}})
	// Routes need not exist for the limiter to count them: it sits in front.
	for _, p := range []string{"/auth/login", "/kyc/identity", "/salary-account"} {
		cl := "198.51.100." + string(rune('1'+len(p)%9)) + ":9"
		for i := 0; i < 2; i++ {
			if rec := req(h, "POST", p, cl, nil); rec.Code == 429 {
				t.Fatalf("%s %d limited early", p, i)
			}
		}
		if rec := req(h, "POST", p, cl, nil); rec.Code != 429 {
			t.Fatalf("%s third call: %d, want 429", p, rec.Code)
		}
	}
	// A GET on the same client is on the general bucket, not the strict one.
	if rec := req(h, "GET", "/salary-account", "198.51.100.9:9", nil); rec.Code == 429 {
		t.Fatal("reads use the general limit")
	}
	// Logout is not a secret-guessing call.
	for i := 0; i < 5; i++ {
		if rec := req(h, "POST", "/auth/logout", "198.51.100.8:9", nil); rec.Code == 429 {
			t.Fatal("logout must not use the strict bucket")
		}
	}
}

func TestForwardedForIsReadFromTheTrustedEnd(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	// One proxy in front, and it appends the address it saw.
	h := edgeServer(httpapi.Edge{PerMinute: 2, TrustedProxyHops: 1, Now: c.now})
	proxy := "10.0.0.1:5000"
	for i := 0; i < 2; i++ {
		req(h, "GET", "/me", proxy, map[string]string{"X-Forwarded-For": "198.51.100.7"})
	}
	// The same real client writes a different made-up address at the left each time.
	rec := req(h, "GET", "/me", proxy, map[string]string{"X-Forwarded-For": "1.2.3.4, 198.51.100.7"})
	if rec.Code != 429 {
		t.Fatalf("a spoofed left-hand address must not buy a new bucket: %d", rec.Code)
	}
	if rec := req(h, "GET", "/me", proxy, map[string]string{"X-Forwarded-For": "198.51.100.8"}); rec.Code == 429 {
		t.Fatal("a different real client must have its own bucket")
	}

	// With no trust configured the header is ignored and the socket decides.
	h0 := edgeServer(httpapi.Edge{PerMinute: 2, Now: c.now})
	for i := 0; i < 2; i++ {
		req(h0, "GET", "/me", proxy, map[string]string{"X-Forwarded-For": "5.5.5." + string(rune('0'+i))})
	}
	if rec := req(h0, "GET", "/me", proxy, map[string]string{"X-Forwarded-For": "6.6.6.6"}); rec.Code != 429 {
		t.Fatalf("with hops 0 the header must be ignored: %d", rec.Code)
	}
}

func TestIPv6ClientsShareABucketPerSlash64(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	h := edgeServer(httpapi.Edge{PerMinute: 2, Now: c.now})
	req(h, "GET", "/me", "[2001:db8:1:2::1]:1", nil)
	req(h, "GET", "/me", "[2001:db8:1:2::2]:1", nil)
	if rec := req(h, "GET", "/me", "[2001:db8:1:2:ffff::9]:1", nil); rec.Code != 429 {
		t.Fatalf("rotating inside one /64 must not help: %d", rec.Code)
	}
	if rec := req(h, "GET", "/me", "[2001:db8:1:3::1]:1", nil); rec.Code == 429 {
		t.Fatal("another /64 is another client")
	}
}

func TestCORSAllowsOnlyListedOriginsWithCredentials(t *testing.T) {
	h := edgeServer(httpapi.Edge{AllowedOrigins: []string{"https://app.example.com"}})
	pre := req(h, "OPTIONS", "/auth/login", "203.0.113.5:1", map[string]string{
		"Origin": "https://app.example.com", "Access-Control-Request-Method": "POST"})
	hd := pre.Header()
	if pre.Code != 204 || hd.Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		hd.Get("Access-Control-Allow-Credentials") != "true" || !strings.Contains(hd.Get("Access-Control-Allow-Headers"), "Content-Type") || hd.Get("Vary") == "" {
		t.Fatalf("preflight: %d %v", pre.Code, hd)
	}
	ok := req(h, "GET", "/health", "203.0.113.5:1", map[string]string{"Origin": "https://app.example.com"})
	if ok.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("the health check is not a browser endpoint and gets no CORS headers")
	}
	me := req(h, "GET", "/me", "203.0.113.5:1", map[string]string{"Origin": "https://app.example.com"})
	if me.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("listed origin: %v", me.Header())
	}
	other := req(h, "GET", "/me", "203.0.113.5:1", map[string]string{"Origin": "https://evil.example.net"})
	if other.Header().Get("Access-Control-Allow-Origin") != "" || other.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("unlisted origin got CORS headers: %v", other.Header())
	}
	if p := req(h, "OPTIONS", "/auth/login", "203.0.113.5:1", map[string]string{
		"Origin": "https://evil.example.net", "Access-Control-Request-Method": "POST"}); p.Code == 204 || p.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unlisted preflight: %d %v", p.Code, p.Header())
	}
}

func TestWritesFromUnknownBrowserOriginsAreRefused(t *testing.T) {
	h := edgeServer(httpapi.Edge{AllowedOrigins: []string{"https://app.example.com"}})
	bad := req(h, "POST", "/auth/logout", "203.0.113.5:1", map[string]string{"Origin": "https://evil.example.net"})
	if bad.Code != 403 || !strings.Contains(bad.Body.String(), "origin_not_allowed") {
		t.Fatalf("cross-site write: %d %s", bad.Code, bad.Body)
	}
	same := req(h, "POST", "/auth/logout", "203.0.113.5:1", map[string]string{"Origin": "https://api.example.com"})
	if same.Code == 403 {
		t.Fatal("a page served from the API's own host must work")
	}
	none := req(h, "POST", "/auth/logout", "203.0.113.5:1", nil)
	if none.Code == 403 {
		t.Fatal("no Origin (curl, server to server) must work")
	}
	wh := req(h, "POST", "/webhooks/monnify", "203.0.113.5:1", map[string]string{"Origin": "https://evil.example.net"})
	if wh.Code == 403 {
		t.Fatal("the webhook is signed, not origin-checked")
	}
	// The same check applies when no origin is listed at all.
	h2 := edgeServer(httpapi.Edge{PerMinute: 100})
	if r := req(h2, "POST", "/auth/logout", "203.0.113.5:1", map[string]string{"Origin": "https://evil.example.net"}); r.Code != 403 {
		t.Fatalf("with no allow-list a cross-origin write is still refused: %d", r.Code)
	}
}

func TestRateLimitedAnswerStillCarriesCORS(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	h := edgeServer(httpapi.Edge{AllowedOrigins: []string{"https://app.example.com"}, PerMinute: 1, Now: c.now})
	hdr := map[string]string{"Origin": "https://app.example.com"}
	req(h, "GET", "/me", "203.0.113.5:1", hdr)
	rec := req(h, "GET", "/me", "203.0.113.5:1", hdr)
	if rec.Code != 429 || rec.Header().Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("a browser must be able to read the 429: %d %v", rec.Code, rec.Header())
	}
}

func TestZeroEdgeChangesNothing(t *testing.T) {
	h := edgeServer(httpapi.Edge{})
	for i := 0; i < 50; i++ {
		if rec := req(h, "POST", "/auth/logout", "203.0.113.5:1", map[string]string{"Origin": "https://evil.example.net"}); rec.Code == 429 || rec.Code == 403 {
			t.Fatalf("zero Edge must leave the router alone: %d", rec.Code)
		}
	}
}

func TestWarnsOnceWhenAProxyIsInFrontButNoneIsTrusted(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	h := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Log: log,
		Edge: httpapi.Edge{PerMinute: 100, StrictPerMinute: 10}})
	req(h, "GET", "/me", "10.0.0.1:1", nil)
	if buf.Len() != 0 {
		t.Fatalf("no proxy header, no warning: %s", buf.String())
	}
	req(h, "GET", "/me", "10.0.0.1:1", map[string]string{"X-Forwarded-For": "198.51.100.7, 172.16.0.3"})
	req(h, "GET", "/me", "10.0.0.1:1", map[string]string{"X-Forwarded-For": "198.51.100.8, 172.16.0.3"})
	out := buf.String()
	if strings.Count(out, "TRUST_PROXY_HOPS is 0") != 1 || !strings.Contains(out, "x_forwarded_for_entries=2") || !strings.Contains(out, "proxy_address=10.0.0.1") {
		t.Fatalf("want exactly one warning naming 2 entries: %s", out)
	}
	if strings.Contains(out, "198.51.100") {
		t.Fatalf("client addresses must not be logged in the warning: %s", out)
	}

	buf.Reset()
	trusted := httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Log: log,
		Edge: httpapi.Edge{PerMinute: 100, TrustedProxyHops: 2}})
	req(trusted, "GET", "/me", "10.0.0.1:1", map[string]string{"X-Forwarded-For": "198.51.100.7, 172.16.0.3"})
	if buf.Len() != 0 {
		t.Fatalf("a configured proxy needs no warning: %s", buf.String())
	}
}
