package httpapi

import (
	"net/http"
	"strings"

	"paysplit/internal/identity"
)

// hstsMaxAge is one year, the value a browser needs before a domain can be
// preloaded. It is sent only to a request that already arrived over TLS, and
// deliberately without includeSubDomains: that would pin every subdomain of
// whatever apex this is served from to https for a year, including subdomains
// this service knows nothing about, and it cannot be taken back quickly.
const hstsMaxAge = "max-age=31536000"

// secured sets the headers every answer carries and records which client asked,
// so the identity service can count attempts per client as well as per email
// address. It wraps everything, including the edge, so a 403 or a 429 carries
// the same headers as a 200.
//
// The API answers only JSON and serves no HTML, no scripts and no frames, so
// the policy is "nothing": a browser that is tricked into loading a response as
// a document can do nothing with it.
func secured(next http.Handler, hops int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Permissions-Policy", "geolocation=(), camera=(), microphone=(), payment=()")
		// Answers carry the session cookie, money and personal data. None of it
		// may rest in a shared cache or a browser's back-forward store.
		hd.Set("Cache-Control", "no-store")
		if overTLS(r) {
			hd.Set("Strict-Transport-Security", hstsMaxAge)
		}
		next.ServeHTTP(w, r.WithContext(identity.WithClient(r.Context(), clientKey(r, hops))))
	})
}

// overTLS reports whether the request reached the proxy or this process over
// https. X-Forwarded-Proto is the client's own claim when no proxy is in
// front, but it decides nothing except whether this answer carries HSTS, and a
// client that asks for HSTS binds only itself.
func overTLS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	for _, v := range r.Header.Values("X-Forwarded-Proto") {
		for _, p := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(p), "https") {
				return true
			}
		}
	}
	return false
}
