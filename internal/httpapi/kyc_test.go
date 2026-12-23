package httpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"paysplit/internal/access"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
)

type kycFake struct {
	sub               kyc.Submission
	profile           kyc.Profile
	err               error
	gotUser           string
	gotBVN            string
	gotType           kyc.IDType
	submits           int
	approves          int
	starts, completes int
	start             kyc.LivenessStart
}

func (f *kycFake) SubmitIdentity(_ context.Context, userID string, t kyc.IDType, number string) (kyc.Submission, error) {
	f.submits++
	f.gotUser, f.gotBVN, f.gotType = userID, number, t
	return f.sub, f.err
}
func (f *kycFake) Profile(_ context.Context, userID string) (kyc.Profile, error) {
	f.gotUser = userID
	return f.profile, f.err
}
func (f *kycFake) SandboxApproveLiveness(_ context.Context, userID string) (kyc.Status, error) {
	f.approves++
	f.gotUser = userID
	return kyc.InProgress, f.err
}

func (f *kycFake) StartLiveness(_ context.Context, userID string) (kyc.LivenessStart, error) {
	f.starts++
	f.gotUser = userID
	return f.start, f.err
}
func (f *kycFake) CompleteLiveness(_ context.Context, userID string) (kyc.Submission, error) {
	f.completes++
	f.gotUser = userID
	return f.sub, f.err
}

func kycRig(sandbox, verified bool) (*rig, *kycFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: verified}
	k := &kycFake{sub: kyc.Submission{Status: kyc.InProgress, Check: kyc.CheckPassed, Message: "Identity confirmed."},
		profile: kyc.Profile{Status: kyc.InProgress, Identity: kyc.CheckPassed, Liveness: kyc.CheckNotRun}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, KYC: k, KYCSandbox: sandbox, CookieSecure: true})
	return r, k
}

const sampleBVN = "22212345678"

func TestKYCNeedsASession(t *testing.T) {
	r, k := kycRig(true, true)
	for _, c := range []struct{ m, p, b string }{
		{"GET", "/kyc/status", ""}, {"POST", "/kyc/identity", `{"bvn":"` + sampleBVN + `"}`}, {"POST", "/kyc/sandbox-approve", ""},
		{"POST", "/kyc/liveness/start", ""}, {"POST", "/kyc/liveness/complete", ""}, {"GET", "/kyc/liveness/return", ""},
	} {
		if rec := r.call(c.m, c.p, c.b, false); rec.Code != 401 {
			t.Errorf("%s %s = %d", c.m, c.p, rec.Code)
		}
	}
	if k.submits != 0 || k.approves != 0 || k.starts != 0 || k.completes != 0 || k.gotUser != "" {
		t.Fatal("a service ran without a session")
	}
}

func TestIdentitySubmissionUsesTheSessionUserAndNeverEchoesTheNumber(t *testing.T) {
	r, k := kycRig(false, true)
	rec := r.call("POST", "/kyc/identity", `{"bvn":"`+sampleBVN+`"}`, true)
	if rec.Code != 200 || k.gotUser != "u-session" || k.gotBVN != sampleBVN {
		t.Fatalf("%d %s user %q bvn %q", rec.Code, rec.Body, k.gotUser, k.gotBVN)
	}
	body := rec.Body.String()
	if strings.Contains(body, sampleBVN) || !strings.Contains(body, `"status":"in_progress"`) ||
		!strings.Contains(body, `"identity_check":"passed"`) || !strings.Contains(body, access.NextStep(kyc.InProgress)) {
		t.Fatalf("body %s", body)
	}
	if rec := r.call("POST", "/kyc/identity", `{"bvn":"`+sampleBVN+`","user_id":"someone-else"}`, true); rec.Code != 400 {
		t.Fatalf("a user_id in the body gave %d", rec.Code)
	}
}

func TestAFailedCheckIsAnAnswerNotAnError(t *testing.T) {
	r, k := kycRig(false, true)
	k.sub = kyc.Submission{Status: kyc.Rejected, Check: kyc.CheckFailed, Message: "We could not verify your identity."}
	rec := r.call("POST", "/kyc/identity", `{"bvn":"`+sampleBVN+`"}`, true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"identity_check":"failed"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestIdentityNeedsAVerifiedEmail(t *testing.T) {
	r, k := kycRig(true, false)
	for _, p := range []string{"/kyc/identity", "/kyc/sandbox-approve"} {
		rec := r.call("POST", p, `{"bvn":"`+sampleBVN+`"}`, true)
		if rec.Code != 403 || !strings.Contains(rec.Body.String(), "email_not_verified") {
			t.Errorf("%s = %d %s", p, rec.Code, rec.Body)
		}
	}
	if k.submits != 0 || k.approves != 0 {
		t.Fatal("the service ran for an unverified email")
	}
}

func TestKYCErrorsMapToStatuses(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"bad number", kyc.ErrInvalidInput, 422, "validation"},
		{"vendor down", kyc.ErrUnavailable, 503, "verification_unavailable"},
		{"too many", kyc.ErrRateLimited, 429, "rate_limited"},
		{"already verified", kyc.ErrAlreadyVerified, 409, "conflict"},
		{"number held by another account", kyc.ErrIdentifierInUse, 422, "validation"},
		{"internal", errors.New("pq: password authentication failed for user paysplit"), 500, "internal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, k := kycRig(false, true)
			k.err = tc.err
			rec := r.call("POST", "/kyc/identity", `{"bvn":"`+sampleBVN+`"}`, true)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"error":"`+tc.code+`"`) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if tc.status == 503 && rec.Header().Get("Retry-After") == "" {
				t.Error("no Retry-After on 503")
			}
			if strings.Contains(rec.Body.String(), "password authentication") || strings.Contains(rec.Body.String(), sampleBVN) {
				t.Fatalf("leak: %s", rec.Body)
			}
		})
	}
}

func TestKYCStatusShowsStatusStepsAndNextStep(t *testing.T) {
	r, k := kycRig(false, true)
	rec := r.call("GET", "/kyc/status", "", true)
	body := rec.Body.String()
	if rec.Code != 200 || k.gotUser != "u-session" || !strings.Contains(body, `"status":"in_progress"`) ||
		!strings.Contains(body, `"liveness_check":"not_run"`) || !strings.Contains(body, access.NextStep(kyc.InProgress)) {
		t.Fatalf("%d %s", rec.Code, body)
	}
}

func TestSandboxApproveExistsOnlyWhenEnabled(t *testing.T) {
	off, koff := kycRig(false, true)
	if rec := off.call("POST", "/kyc/sandbox-approve", "", true); rec.Code != 404 || koff.approves != 0 {
		t.Fatalf("disabled: %d, approvals %d", rec.Code, koff.approves)
	}
	on, kon := kycRig(true, true)
	rec := on.call("POST", "/kyc/sandbox-approve", "", true)
	if rec.Code != 200 || kon.approves != 1 || kon.gotUser != "u-session" || !strings.Contains(rec.Body.String(), "Sandbox only") {
		t.Fatalf("enabled: %d %s", rec.Code, rec.Body)
	}
}

func TestKYCRoutesExistOnlyWhenWired(t *testing.T) {
	r := newRig(true) // no KYC dependency
	for _, p := range []string{"/kyc/status", "/kyc/identity"} {
		req := httptest.NewRequest("GET", p, nil)
		req.AddCookie(&http.Cookie{Name: httpapi.SessionCookie, Value: "tok"})
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, req)
		if rec.Code != 404 {
			t.Errorf("%s = %d without KYC wired", p, rec.Code)
		}
	}
}

func TestIdentityAcceptsABVNOrANINButNotBothOrNeither(t *testing.T) {
	r, k := kycRig(false, true)
	if rec := r.call("POST", "/kyc/identity", `{"nin":"`+sampleBVN+`"}`, true); rec.Code != 200 || k.gotType != kyc.NIN || k.gotBVN != sampleBVN {
		t.Fatalf("nin: %d %s type %q", rec.Code, rec.Body, k.gotType)
	}
	if rec := r.call("POST", "/kyc/identity", `{"bvn":"`+sampleBVN+`"}`, true); rec.Code != 200 || k.gotType != kyc.BVN {
		t.Fatalf("bvn: %d %s type %q", rec.Code, rec.Body, k.gotType)
	}
	k.submits = 0
	for _, body := range []string{`{}`, `{"bvn":"","nin":""}`, `{"bvn":"` + sampleBVN + `","nin":"` + sampleBVN + `"}`} {
		if rec := r.call("POST", "/kyc/identity", body, true); rec.Code != 422 {
			t.Errorf("%s = %d %s", body, rec.Code, rec.Body)
		}
	}
	if k.submits != 0 {
		t.Fatal("an ambiguous request reached the service")
	}
}

func TestADuplicateNumberAnswerNamesNoOneAndEchoesNothing(t *testing.T) {
	r, k := kycRig(false, true)
	k.err = kyc.ErrIdentifierInUse
	rec := r.call("POST", "/kyc/identity", `{"nin":"`+sampleBVN+`"}`, true)
	if rec.Code != 422 || strings.Contains(rec.Body.String(), sampleBVN) || strings.Contains(rec.Body.String(), "u-") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
