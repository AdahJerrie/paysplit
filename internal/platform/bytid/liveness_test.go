package bytid_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/bytid"
)

const sessURL = "https://bytid.com/liveness/957e1f27#SECRETFRAGMENT"

func sessionBody(status string, usable bool) string {
	u := "false"
	if usable {
		u = "true"
	}
	return `{"success":true,"data":{"id":"957e1f27","reference":"ps-live-x","environment":"test","status":"` + status + `","live":true,"score":97,
	"usable_for_face_match":` + u + `,"duplicates":null,"expires_at":"2026-12-23T02:09:12.203Z","url":"` + sessURL + `"}}`
}

func faceBody(status, first, last, face, liveness string) string {
	b := func(s string) string {
		if s == "" {
			return "null"
		}
		return s
	}
	fm := "null"
	if face != "" {
		fm = `{"status":"` + face + `","score":92,"liveness":"` + liveness + `","liveness_session_id":"957e1f27"}`
	}
	return `{"success":true,"data":{"id":"e5885f2c","reference":"ps-fm-s1","service":"bvn_face_match","status":"` + status + `",
	"field_matches":{"first_name":` + b(first) + `,"last_name":` + b(last) + `,"date_of_birth":null},"face_match":` + fm + `,
	"duplicate_check":null,"aml_screening":null,
	"data":{"id_number":"` + bvn + `","first_name":"ADAEZE","last_name":"OKAFOR","date_of_birth":"15-Jan-1990","phone_number":"08000000000"}}}`
}

func TestStartLivenessCreatesASessionAndReturnsItsURL(t *testing.T) {
	c, got, body := server(t, 200, sessionBody("pending", false))
	s, err := c.StartLiveness(context.Background(), "ps-live-x", "https://api.example/kyc/liveness/return")
	if err != nil || s.ID != "957e1f27" || s.URL != sessURL || !s.ExpiresAt.Equal(time.Date(2026, 12, 23, 2, 9, 12, 203000000, time.UTC)) {
		t.Fatalf("%+v %v", s, err)
	}
	if got.Method != "POST" || got.URL.Path != "/v1/liveness/sessions" || got.Header.Get("Authorization") != "Bearer "+key {
		t.Fatalf("%s %s auth %q", got.Method, got.URL.Path, got.Header.Get("Authorization"))
	}
	var in map[string]string
	if err := json.Unmarshal(*body, &in); err != nil || in["reference"] != "ps-live-x" || in["redirect_url"] != "https://api.example/kyc/liveness/return" || len(in) != 2 {
		t.Fatalf("body %s", *body)
	}
}

func TestStartLivenessFailsClosed(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"bad key", 401, `{}`, kyc.ErrUnavailable},
		{"server error", 500, `{}`, kyc.ErrUnavailable},
		{"vendor refuses the request", 422, `{}`, kyc.ErrInvalidInput},
		{"not json", 200, `<html>`, kyc.ErrUnavailable},
		{"success false", 200, `{"success":false}`, kyc.ErrUnavailable},
		{"no id", 200, strings.Replace(sessionBody("pending", false), `"id":"957e1f27"`, `"id":""`, 1), kyc.ErrUnavailable},
		{"a non-https url is not handed to a user", 200, strings.Replace(sessionBody("pending", false), "https://bytid.com", "http://bytid.com", 1), kyc.ErrUnavailable},
		{"a javascript url", 200, strings.Replace(sessionBody("pending", false), sessURL, "javascript:alert(1)", 1), kyc.ErrUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := server(t, tc.status, tc.body)
			if _, err := c.StartLiveness(context.Background(), "ps-live-x", ""); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	c, _, _ := server(t, 200, sessionBody("pending", false))
	if _, err := c.StartLiveness(context.Background(), "", ""); !errors.Is(err, kyc.ErrInvalidInput) {
		t.Fatalf("empty reference: %v", err)
	}
	if _, err := c.StartLiveness(context.Background(), strings.Repeat("x", 101), ""); !errors.Is(err, kyc.ErrInvalidInput) {
		t.Fatalf("long reference: %v", err)
	}
}

func TestLivenessStateMapsTheSessionStatus(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   kyc.LivenessState
		err    error
	}{
		{"pending", 200, sessionBody("pending", false), kyc.LivenessPending, nil},
		{"passed and usable", 200, sessionBody("passed", true), kyc.LivenessPassed, nil},
		{"passed but already used or too old", 200, sessionBody("passed", false), kyc.LivenessExpired, nil},
		{"failed", 200, sessionBody("failed", false), kyc.LivenessFailed, nil},
		{"expired", 200, sessionBody("expired", false), kyc.LivenessExpired, nil},
		{"unknown to the vendor", 404, `{}`, kyc.LivenessExpired, nil},
		{"a status we do not know", 200, sessionBody("approved", true), "", kyc.ErrUnavailable},
		{"server error", 502, `{}`, "", kyc.ErrUnavailable},
		{"not json", 200, `nope`, "", kyc.ErrUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, got, _ := server(t, tc.status, tc.body)
			st, err := c.LivenessState(context.Background(), "957e1f27")
			if st != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("got %q %v, want %q %v", st, err, tc.want, tc.err)
			}
			if got.Method != "GET" || got.URL.Path != "/v1/liveness/sessions/957e1f27" {
				t.Fatalf("%s %s", got.Method, got.URL.Path)
			}
		})
	}
	// The id goes into the path escaped, never as extra path or query.
	c, got, _ := server(t, 200, sessionBody("pending", false))
	_, _ = c.LivenessState(context.Background(), "../x?y=1")
	if got.URL.RawQuery != "" || !strings.HasPrefix(got.URL.EscapedPath(), "/v1/liveness/sessions/") || strings.Count(got.URL.EscapedPath(), "/") != 4 {
		t.Fatalf("session id was not escaped: path %q query %q", got.URL.EscapedPath(), got.URL.RawQuery)
	}
}

func faceReq() kyc.FaceMatchRequest {
	return kyc.FaceMatchRequest{IDNumber: bvn, FirstName: "Adaeze", LastName: "Okafor", SessionID: "957e1f27", Reference: "ps-fm-s1"}
}

func TestFaceMatchSendsTheSessionAndMapsTheAnswer(t *testing.T) {
	c, got, body := server(t, 200, faceBody("verified", "true", "true", "matched", "passed"))
	res, err := c.FaceMatch(context.Background(), faceReq())
	if err != nil || res.Check != kyc.CheckPassed || res.ProviderRef != "ps-fm-s1" {
		t.Fatalf("%+v %v", res, err)
	}
	if got.URL.Path != "/v1/identity/bvn/face-match" || got.Method != "POST" {
		t.Fatalf("%s %s", got.Method, got.URL.Path)
	}
	var in map[string]string
	if err := json.Unmarshal(*body, &in); err != nil || in["liveness_session_id"] != "957e1f27" || in["id_number"] != bvn || in["reference"] != "ps-fm-s1" || in["first_name"] != "Adaeze" {
		t.Fatalf("body %s", *body)
	}
	if _, has := in["selfie_image"]; has {
		t.Fatal("a selfie must never be sent: only a liveness session binds the face")
	}
}

func TestFaceMatchPassesOnlyWhenEverythingMatches(t *testing.T) {
	tests := []struct {
		name string
		body string
		want kyc.Check
	}{
		{"all good", faceBody("verified", "true", "true", "matched", "passed"), kyc.CheckPassed},
		{"face not matched", faceBody("verified", "true", "true", "not_matched", "passed"), kyc.CheckFailed},
		{"matched but liveness not passed", faceBody("verified", "true", "true", "matched", "not_checked"), kyc.CheckPending},
		{"matched with no liveness field", faceBody("verified", "true", "true", "matched", ""), kyc.CheckPending},
		{"first name differs", faceBody("verified", "false", "true", "matched", "passed"), kyc.CheckFailed},
		{"last name null", faceBody("verified", "true", "", "matched", "passed"), kyc.CheckFailed},
		{"no face_match object", faceBody("verified", "true", "true", "", ""), kyc.CheckPending},
		{"an unknown face status", faceBody("verified", "true", "true", "maybe", "passed"), kyc.CheckPending},
		{"record not found", faceBody("not_found", "", "", "", ""), kyc.CheckNotFound},
		{"an unknown status", faceBody("processing", "true", "true", "matched", "passed"), kyc.CheckPending},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := server(t, 200, tc.body)
			res, err := c.FaceMatch(context.Background(), faceReq())
			if err != nil || res.Check != tc.want {
				t.Fatalf("got %+v %v, want %s", res, err, tc.want)
			}
		})
	}
}

func TestFaceMatchVendorTroubleNeverRejectsOrApproves(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"face match unavailable", 200, faceBody("verified", "true", "true", "unavailable", "passed"), kyc.ErrUnavailable},
		{"vendor registry outage (status failed)", 200, faceBody("failed", "", "", "", ""), kyc.ErrUnavailable},
		{"bad key or plan", 403, `{}`, kyc.ErrUnavailable},
		{"rate limited", 429, `{}`, kyc.ErrUnavailable},
		{"server error", 500, `{}`, kyc.ErrUnavailable},
		{"not json", 200, `<html>`, kyc.ErrUnavailable},
		{"success false", 200, `{"success":false}`, kyc.ErrUnavailable},
		{"the session is refused", 400, `{}`, kyc.ErrInvalidInput},
		{"the session is refused (422)", 422, `{}`, kyc.ErrInvalidInput},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := server(t, tc.status, tc.body)
			if res, err := c.FaceMatch(context.Background(), faceReq()); !errors.Is(err, tc.want) || res.Check != "" {
				t.Fatalf("got %+v %v, want %v", res, err, tc.want)
			}
		})
	}
	for name, mutate := range map[string]func(*kyc.FaceMatchRequest){
		"no number":     func(r *kyc.FaceMatchRequest) { r.IDNumber = "" },
		"no session":    func(r *kyc.FaceMatchRequest) { r.SessionID = "" },
		"no first name": func(r *kyc.FaceMatchRequest) { r.FirstName = " " },
		"no last name":  func(r *kyc.FaceMatchRequest) { r.LastName = "" },
	} {
		c, got, _ := server(t, 200, faceBody("verified", "true", "true", "matched", "passed"))
		*got = http.Request{}
		r := faceReq()
		mutate(&r)
		if _, err := c.FaceMatch(context.Background(), r); !errors.Is(err, kyc.ErrInvalidInput) || got.URL != nil {
			t.Fatalf("%s: %v (the vendor must not be called)", name, err)
		}
	}
}

func TestNothingSensitiveLeaksFromTheLivenessCalls(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(`{"error":"` + bvn + ` Adaeze ` + sessURL + `"}`))
	}))
	defer srv.Close()
	c, _ := bytid.NewClient(bytid.Config{BaseURL: srv.URL, APIKey: key})
	_, e1 := c.FaceMatch(context.Background(), faceReq())
	_, e2 := c.StartLiveness(context.Background(), "ps-live-x", "")
	_, e3 := c.LivenessState(context.Background(), "957e1f27")
	for _, err := range []error{e1, e2, e3} {
		if err == nil || strings.Contains(err.Error(), bvn) || strings.Contains(err.Error(), "SECRETFRAGMENT") || strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "Adaeze") {
			t.Fatalf("error leaks: %v", err)
		}
	}
}
