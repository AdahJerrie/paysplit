package bytid

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"paysplit/internal/kyc"
)

// sessionResponse holds only what PaySplit uses of a liveness session.
type sessionResponse struct {
	Success bool `json:"success"`
	Data    struct {
		ID                 string `json:"id"`
		URL                string `json:"url"`
		Status             string `json:"status"`
		UsableForFaceMatch bool   `json:"usable_for_face_match"`
		ExpiresAt          string `json:"expires_at"`
	} `json:"data"`
}

// StartLiveness opens a Bytid liveness session. The session's URL carries a
// secret in its fragment, so it is returned to the caller and never logged.
// Only an https URL is accepted back: it is shown to the user to open.
func (c *Client) StartLiveness(ctx context.Context, reference, returnURL string) (kyc.LivenessSession, error) {
	if reference == "" || len(reference) > 100 {
		return kyc.LivenessSession{}, kyc.ErrInvalidInput
	}
	req := map[string]string{"reference": reference}
	if returnURL != "" {
		req["redirect_url"] = returnURL
	}
	body, err := json.Marshal(req)
	if err != nil {
		return kyc.LivenessSession{}, err
	}
	status, raw, err := c.send(ctx, http.MethodPost, "/liveness/sessions", body)
	if err != nil {
		return kyc.LivenessSession{}, err
	}
	if status == http.StatusBadRequest || status == http.StatusUnprocessableEntity {
		return kyc.LivenessSession{}, kyc.ErrInvalidInput
	}
	var r sessionResponse
	if status < 200 || status > 299 || json.Unmarshal(raw, &r) != nil || !r.Success || r.Data.ID == "" {
		return kyc.LivenessSession{}, kyc.ErrUnavailable
	}
	if u, err := url.Parse(r.Data.URL); err != nil || u.Scheme != "https" || u.Host == "" {
		return kyc.LivenessSession{}, kyc.ErrUnavailable
	}
	out := kyc.LivenessSession{ID: r.Data.ID, URL: r.Data.URL}
	if t, err := time.Parse(time.RFC3339, r.Data.ExpiresAt); err == nil {
		out.ExpiresAt = t
	}
	return out, nil
}

// LivenessState reads a session. "passed" counts only while Bytid says the
// session can still be used for a face match: a passed session that is spent
// or older than an hour is expired for our purposes. A status we do not know
// is ErrUnavailable, never a guess.
func (c *Client) LivenessState(ctx context.Context, sessionID string) (kyc.LivenessState, error) {
	if sessionID == "" {
		return "", kyc.ErrInvalidInput
	}
	status, raw, err := c.send(ctx, http.MethodGet, "/liveness/sessions/"+url.PathEscape(sessionID), nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return kyc.LivenessExpired, nil // Bytid does not know it: it can never be finished
	}
	var r sessionResponse
	if status < 200 || status > 299 || json.Unmarshal(raw, &r) != nil || !r.Success {
		return "", kyc.ErrUnavailable
	}
	switch strings.ToLower(strings.TrimSpace(r.Data.Status)) {
	case "pending":
		return kyc.LivenessPending, nil
	case "passed":
		if r.Data.UsableForFaceMatch {
			return kyc.LivenessPassed, nil
		}
		return kyc.LivenessExpired, nil
	case "failed":
		return kyc.LivenessFailed, nil
	case "expired":
		return kyc.LivenessExpired, nil
	}
	return "", kyc.ErrUnavailable
}

// faceMatchResponse holds only what PaySplit uses. The reply also carries the
// person's record (date of birth, phone, address): none of it is decoded,
// kept or logged.
type faceMatchResponse struct {
	Success bool `json:"success"`
	Data    struct {
		ID           string `json:"id"`
		Reference    string `json:"reference"`
		Status       string `json:"status"`
		FieldMatches struct {
			FirstName *bool `json:"first_name"`
			LastName  *bool `json:"last_name"`
		} `json:"field_matches"`
		FaceMatch *struct {
			Status   string `json:"status"`
			Liveness string `json:"liveness"`
		} `json:"face_match"`
	} `json:"data"`
}

// FaceMatch compares the face of a passed liveness session with the record
// behind a BVN. Fail-closed: CheckPassed needs the record verified, BOTH names
// matching, the face "matched" and the liveness "passed". A face that is
// "not_matched", or names that do not match, is CheckFailed. A face match Bytid
// reports "unavailable", Bytid's status "failed" (its registry outage) and any vendor
// trouble are ErrUnavailable and never reject. A 400/422 means Bytid refused
// the session (used, expired, unknown) and is ErrInvalidInput. Anything
// unclear is CheckPending, which never approves.
func (c *Client) FaceMatch(ctx context.Context, req kyc.FaceMatchRequest) (kyc.FaceMatchResult, error) {
	if req.IDNumber == "" || req.SessionID == "" || strings.TrimSpace(req.FirstName) == "" || strings.TrimSpace(req.LastName) == "" {
		return kyc.FaceMatchResult{}, kyc.ErrInvalidInput
	}
	in := map[string]string{"id_number": req.IDNumber, "first_name": strings.TrimSpace(req.FirstName),
		"last_name": strings.TrimSpace(req.LastName), "liveness_session_id": req.SessionID}
	if req.Reference != "" {
		in["reference"] = req.Reference
	}
	body, err := json.Marshal(in)
	if err != nil {
		return kyc.FaceMatchResult{}, err
	}
	status, raw, err := c.send(ctx, http.MethodPost, "/identity/bvn/face-match", body)
	if err != nil {
		return kyc.FaceMatchResult{}, err
	}
	switch {
	case status == http.StatusNotFound:
		return kyc.FaceMatchResult{Check: kyc.CheckNotFound}, nil
	case status == http.StatusBadRequest, status == http.StatusUnprocessableEntity:
		return kyc.FaceMatchResult{}, kyc.ErrInvalidInput
	case status < 200 || status > 299:
		return kyc.FaceMatchResult{}, kyc.ErrUnavailable
	}
	var r faceMatchResponse
	if err := json.Unmarshal(raw, &r); err != nil || !r.Success {
		return kyc.FaceMatchResult{}, kyc.ErrUnavailable
	}
	ref := r.Data.Reference
	if ref == "" {
		ref = r.Data.ID
	}
	out := kyc.FaceMatchResult{ProviderRef: ref, Check: kyc.CheckPending}
	switch strings.ToLower(strings.TrimSpace(r.Data.Status)) {
	case "verified":
	case "not_found":
		out.Check = kyc.CheckNotFound
		return out, nil
	case "failed":
		return kyc.FaceMatchResult{}, kyc.ErrUnavailable
	default:
		return out, nil
	}
	m := r.Data.FieldMatches
	if m.FirstName == nil || !*m.FirstName || m.LastName == nil || !*m.LastName {
		out.Check = kyc.CheckFailed
		return out, nil
	}
	if r.Data.FaceMatch == nil {
		return out, nil
	}
	switch strings.ToLower(strings.TrimSpace(r.Data.FaceMatch.Status)) {
	case "matched":
		if strings.ToLower(strings.TrimSpace(r.Data.FaceMatch.Liveness)) == "passed" {
			out.Check = kyc.CheckPassed
		}
	case "not_matched":
		out.Check = kyc.CheckFailed
	case "unavailable":
		return kyc.FaceMatchResult{}, kyc.ErrUnavailable
	}
	return out, nil
}
