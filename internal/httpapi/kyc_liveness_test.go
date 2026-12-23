package httpapi_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
)

func livenessRig(returnURL string) (*rig, *kycFake) {
	r, k := kycRig(false, true)
	k.start = kyc.LivenessStart{URL: "https://bytid.example/liveness/s1#secret", ExpiresAt: time.Date(2026, 12, 23, 2, 9, 0, 0, time.UTC)}
	k.sub = kyc.Submission{Status: kyc.Approved, Check: kyc.CheckPassed, Message: "Your identity is verified."}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, KYC: k, KYCReturnURL: returnURL, CookieSecure: true})
	return r, k
}

func TestStartLivenessReturnsTheLinkForTheSessionUserOnly(t *testing.T) {
	r, k := livenessRig("")
	rec := r.call("POST", "/kyc/liveness/start", "", true)
	if rec.Code != 201 || k.starts != 1 || k.gotUser != "u-session" {
		t.Fatalf("%d %s user %q", rec.Code, rec.Body, k.gotUser)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["url"] != "https://bytid.example/liveness/s1#secret" || body["expires_at"] != "2026-12-23T02:09:00Z" || body["next_step"] == "" {
		t.Fatalf("%v", body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("the link is a secret and must not be cached: %q", rec.Header().Get("Cache-Control"))
	}
}

func TestLivenessNeedsAVerifiedEmail(t *testing.T) {
	r, k := kycRig(false, false)
	for _, c := range [][2]string{{"POST", "/kyc/liveness/start"}, {"POST", "/kyc/liveness/complete"}, {"GET", "/kyc/liveness/return"}} {
		if rec := r.call(c[0], c[1], "", true); rec.Code != 403 || !strings.Contains(rec.Body.String(), "email_not_verified") {
			t.Errorf("%s %s = %d %s", c[0], c[1], rec.Code, rec.Body)
		}
	}
	if k.starts != 0 || k.completes != 0 {
		t.Fatal("a service ran for an unverified email")
	}
}

func TestCompleteLivenessUsesNothingFromTheRequest(t *testing.T) {
	r, k := livenessRig("")
	rec := r.call("POST", "/kyc/liveness/complete", "", true)
	if rec.Code != 200 || k.completes != 1 || k.gotUser != "u-session" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["status"] != "approved" || body["liveness_check"] != "passed" || body["message"] != "Your identity is verified." {
		t.Fatalf("%v", body)
	}
	// A body with ids or statuses is simply not read: the answer is the same.
	rec = r.call("POST", "/kyc/liveness/complete", `{"liveness_session_id":"someone-elses","status":"passed"}`, true)
	if rec.Code != 200 || k.gotUser != "u-session" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestLivenessErrorsMap(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		body string
	}{
		{kyc.ErrIdentityNotVerified, 409, "identity_required"},
		{kyc.ErrBVNRequired, 409, "bvn_required"},
		{kyc.ErrNoLivenessSession, 409, "no_liveness_session"},
		{kyc.ErrAlreadyVerified, 409, "already verified"},
		{kyc.ErrRateLimited, 429, "rate_limited"},
		{kyc.ErrUnavailable, 503, "verification_unavailable"},
		{identity.ErrUnauthenticated, 401, "unauthenticated"},
		{errors.New("pq: connection refused"), 500, "internal"},
	} {
		for _, call := range [][2]string{{"POST", "/kyc/liveness/start"}, {"POST", "/kyc/liveness/complete"}, {"GET", "/kyc/liveness/return"}} {
			r, k := livenessRig("")
			k.err = tc.err
			rec := r.call(call[0], call[1], "", true)
			if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.body) || strings.Contains(rec.Body.String(), "connection") {
				t.Errorf("%v on %s: %d %s", tc.err, call[1], rec.Code, rec.Body)
			}
		}
	}
}

func TestReturnRouteIgnoresTheQueryAndLandsOnTheConfiguredPage(t *testing.T) {
	r, k := livenessRig("https://app.example/kyc/done")
	rec := r.call("GET", "/kyc/liveness/return?liveness_session_id=someone-elses&status=passed&reference=x", "", true)
	if rec.Code != http.StatusSeeOther || k.completes != 1 || k.gotUser != "u-session" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "https://app.example/kyc/done?kyc_status=approved" {
		t.Fatalf("location %q", loc)
	}
	// Whatever the query says, it is never part of where the user is sent.
	r.cat.err = nil
	rec = r.call("GET", "/kyc/liveness/return?redirect=https://evil.example", "", true)
	if loc := rec.Header().Get("Location"); strings.Contains(loc, "evil") || !strings.HasPrefix(loc, "https://app.example/kyc/done") {
		t.Fatalf("location %q", loc)
	}
	// An existing query on the configured page is kept.
	r2, _ := livenessRig("https://app.example/kyc?tab=id")
	loc := r2.call("GET", "/kyc/liveness/return", "", true).Header().Get("Location")
	if loc != "https://app.example/kyc?kyc_status=approved&tab=id" {
		t.Fatalf("location %q", loc)
	}
}

func TestReturnRouteWithoutAConfiguredPageShowsAPlainPage(t *testing.T) {
	r, k := livenessRig("")
	k.sub = kyc.Submission{Status: kyc.Rejected, Check: kyc.CheckFailed, Message: "We could not match <b>your</b> face."}
	rec := r.call("GET", "/kyc/liveness/return", "", true)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/html") || !strings.Contains(body, "Verification status: rejected") ||
		strings.Contains(body, "<b>") || !strings.Contains(body, "&lt;b&gt;") {
		t.Fatalf("%d %s", rec.Code, body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("headers %v", rec.Header())
	}
	if rec := r.call("GET", "/kyc/liveness/return", "", false); rec.Code != 401 {
		t.Fatalf("no session = %d", rec.Code)
	}
}
