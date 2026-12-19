package httpapi

import (
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Edge holds the protections that sit in front of the router: CORS, a
// cross-site write check and a per-client rate limit. The zero value turns
// all of them off.
type Edge struct {
	// AllowedOrigins are the exact origins (scheme://host[:port]) a browser
	// app may call from. Empty: no CORS headers, and a browser request from
	// another origin is refused on writes.
	AllowedOrigins []string
	// PerMinute is the general limit per client; StrictPerMinute covers the
	// calls that cost money or guess secrets (POST /auth/*, POST /kyc/*,
	// POST /salary-account). 0 turns one off.
	PerMinute       int
	StrictPerMinute int
	// TrustedProxyHops is how many proxies in front of the process append to
	// X-Forwarded-For. 0 means nobody is trusted and the socket address is the
	// client. The address is read that many entries from the right, because a
	// client can write anything at the left.
	TrustedProxyHops int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

const (
	maxBuckets  = 100_000
	idleAfter   = 10 * time.Minute
	sweepEvery  = time.Minute
	preflightMs = 600 // seconds a browser may cache a preflight answer
)

type bucket struct {
	tokens float64
	last   time.Time
}

type limiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	swept   time.Time
}

// allow takes one token from the bucket for key. The bucket holds perMinute
// tokens and refills at perMinute/60 a second. When it is empty it reports how
// long until one token is back.
func (l *limiter) allow(key string, perMinute int, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.buckets == nil {
		l.buckets = map[string]*bucket{}
	}
	if now.Sub(l.swept) >= sweepEvery || len(l.buckets) >= maxBuckets {
		for k, b := range l.buckets {
			if now.Sub(b.last) >= idleAfter {
				delete(l.buckets, k)
			}
		}
		if len(l.buckets) >= maxBuckets {
			// Still full of active clients: start over rather than grow without
			// bound. Everyone gets a fresh bucket, which is the safe side for an
			// outage and costs an attacker nothing they did not already have.
			l.buckets = map[string]*bucket{}
		}
		l.swept = now
	}
	rate := float64(perMinute) / 60
	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: float64(perMinute), last: now}
		l.buckets[key] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens += el * rate
		if b.tokens > float64(perMinute) {
			b.tokens = float64(perMinute)
		}
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / rate * float64(time.Second))
}

// clientKey returns the address a request is counted under. IPv6 clients are
// grouped by /64, since one customer holds a whole /64 and could otherwise
// rotate through addresses.
func clientKey(r *http.Request, hops int) string {
	ip := remoteIP(r)
	if hops > 0 {
		var parts []string
		for _, v := range r.Header.Values("X-Forwarded-For") {
			for _, p := range strings.Split(v, ",") {
				if p = strings.TrimSpace(p); p != "" {
					parts = append(parts, p)
				}
			}
		}
		if len(parts) >= hops {
			if a, err := netip.ParseAddr(parts[len(parts)-hops]); err == nil {
				ip = a.Unmap()
			}
		}
	}
	if !ip.IsValid() {
		return "unknown"
	}
	if ip.Is6() {
		if p, err := ip.Prefix(64); err == nil {
			return p.String()
		}
	}
	return ip.String()
}

func forwardedEntries(r *http.Request) int {
	n := 0
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, p := range strings.Split(v, ",") {
			if strings.TrimSpace(p) != "" {
				n++
			}
		}
	}
	return n
}

func remoteIP(r *http.Request) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return a.Unmap()
}

// strict reports whether a call costs money or guesses secrets.
func strict(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	p := r.URL.Path
	switch {
	case p == "/auth/logout":
		return false
	case strings.HasPrefix(p, "/auth/"), strings.HasPrefix(p, "/kyc/"), p == "/salary-account":
		return true
	}
	return false
}

// exempt paths are never limited: the health check is polled by the platform
// and the webhook comes from the payment provider, which is checked by its signature.
func exempt(p string) bool { return p == "/health" || strings.HasPrefix(p, "/webhooks/") }

func (e Edge) wrap(next http.Handler, h *handlers) http.Handler {
	if len(e.AllowedOrigins) == 0 && e.PerMinute <= 0 && e.StrictPerMinute <= 0 {
		return next
	}
	allowed := map[string]bool{}
	for _, o := range e.AllowedOrigins {
		allowed[o] = true
	}
	now := e.Now
	if now == nil {
		now = time.Now
	}
	general, tight := &limiter{}, &limiter{}
	var warned atomic.Bool

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && !exempt(r.URL.Path) {
			sameHost := false
			if u := strings.TrimPrefix(strings.TrimPrefix(origin, "https://"), "http://"); u == r.Host {
				sameHost = true
			}
			switch {
			case allowed[origin]:
				hd := w.Header()
				hd.Set("Access-Control-Allow-Origin", origin)
				hd.Set("Access-Control-Allow-Credentials", "true")
				hd.Add("Vary", "Origin")
				if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
					hd.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
					hd.Set("Access-Control-Allow-Headers", "Content-Type")
					hd.Set("Access-Control-Max-Age", strconv.Itoa(preflightMs))
					w.WriteHeader(http.StatusNoContent)
					return
				}
			case sameHost:
			case r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions:
				// A write that a browser sent from a page we do not know. The
				// session cookie would ride along, so refuse it here.
				writeJSON(w, http.StatusForbidden, errorBody{Error: "origin_not_allowed"})
				return
			}
		}
		if e.TrustedProxyHops == 0 && !warned.Load() && (e.PerMinute > 0 || e.StrictPerMinute > 0) {
			// A request that already went through a proxy, while no proxy is
			// trusted: every user is being counted as the proxy's address. Say so
			// once, with the number to try. Values are never logged, only a count.
			if n := forwardedEntries(r); n > 0 && warned.CompareAndSwap(false, true) {
				h.Log.Warn("rate limits count every client as one address: requests arrive through a proxy but TRUST_PROXY_HOPS is 0",
					"proxy_address", clientKey(r, 0), "x_forwarded_for_entries", n,
					"hint", "if the caller sent no X-Forwarded-For of its own, set TRUST_PROXY_HOPS to x_forwarded_for_entries")
			}
		}
		if !exempt(r.URL.Path) && r.Method != http.MethodOptions {
			key, per, l := clientKey(r, e.TrustedProxyHops), e.PerMinute, general
			if strict(r) {
				per, l, key = e.StrictPerMinute, tight, "s:"+key
			}
			if per > 0 {
				if ok, wait := l.allow(key, per, now()); !ok {
					secs := int(wait.Seconds()) + 1
					w.Header().Set("Retry-After", strconv.Itoa(secs))
					h.Log.Warn("rate limited", "client", clientKey(r, e.TrustedProxyHops), "method", r.Method, "path", r.URL.Path)
					writeJSON(w, http.StatusTooManyRequests, errorBody{Error: "rate_limited", Message: "too many requests, try again shortly"})
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
