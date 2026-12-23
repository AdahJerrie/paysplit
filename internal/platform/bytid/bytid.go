// Package bytid adapts Bytid to PaySplit's verification ports: the BVN and NIN
// lookup (kyc.Provider), and the liveness session with BVN face match
// (kyc.LivenessProvider).
package bytid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"paysplit/internal/kyc"
)

// DefaultBaseURL is Bytid's API root.
const DefaultBaseURL = "https://api.bytid.com/v1"

// Config is what the client needs. HTTP is for tests.
type Config struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

// Client implements kyc.Provider.
type Client struct{ cfg Config }

var (
	_ kyc.Provider         = (*Client)(nil)
	_ kyc.LivenessProvider = (*Client)(nil)
)

func NewClient(cfg Config) (*Client, error) {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	if cfg.APIKey == "" {
		return nil, errors.New("bytid: api key is required")
	}
	if u, err := url.Parse(cfg.BaseURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("bytid: base url must be an http(s) URL")
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 20 * time.Second}
	}
	return &Client{cfg: cfg}, nil
}

// send makes one authenticated request and returns the status and the body
// (capped). An error is always kyc.ErrUnavailable, or the context's error when
// the caller gave up: a network failure says nothing about the user.
func (c *Client) send(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	hr, err := http.NewRequestWithContext(ctx, method, c.cfg.BaseURL+path, rd)
	if err != nil {
		return 0, nil, kyc.ErrUnavailable
	}
	hr.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	if body != nil {
		hr.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.cfg.HTTP.Do(hr)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}
		return 0, nil, kyc.ErrUnavailable
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return 0, nil, kyc.ErrUnavailable
	}
	return resp.StatusCode, raw, nil
}

// maxResponse is far above any real reply; a larger body is not read further.
const maxResponse = 1 << 20

// lookupResponse holds only what PaySplit uses. The reply also carries the
// person's date of birth, phone number and more; none of it is decoded, kept
// or logged.
type lookupResponse struct {
	Success bool `json:"success"`
	Data    struct {
		ID           string `json:"id"`
		Reference    string `json:"reference"`
		Status       string `json:"status"`
		FieldMatches struct {
			FirstName *bool `json:"first_name"`
			LastName  *bool `json:"last_name"`
		} `json:"field_matches"`
	} `json:"data"`
}

// lookupPath is the Bytid endpoint for each ID type; both take the same body
// and answer in the same shape.
var lookupPath = map[kyc.IDType]string{kyc.BVN: "/identity/bvn", kyc.NIN: "/identity/nin"}

// StartKYC looks the BVN or NIN up and checks the registered names against it.
//
// Fail-closed rules: only "verified" with BOTH names matching passes (a null
// or false match fails); an unknown status is pending, which never approves;
// vendor trouble of any kind (outage, bad key, quota, unreadable reply, and
// Bytid's own status "failed", which its docs define as "the registry was
// unreachable") is ErrUnavailable, which never rejects the user either. Errors and results
// never contain the number, the names or the reply body.
func (c *Client) StartKYC(ctx context.Context, req kyc.Request) (kyc.Result, error) {
	path, known := lookupPath[req.IDType]
	if !known || req.IDNumber == "" || strings.TrimSpace(req.FirstName) == "" || strings.TrimSpace(req.LastName) == "" {
		return kyc.Result{}, kyc.ErrInvalidInput
	}
	body, err := json.Marshal(map[string]string{
		"id_number": req.IDNumber, "first_name": strings.TrimSpace(req.FirstName), "last_name": strings.TrimSpace(req.LastName),
	})
	if err != nil {
		return kyc.Result{}, err
	}
	status, raw, err := c.send(ctx, http.MethodPost, path, body)
	if err != nil {
		return kyc.Result{}, err
	}

	switch {
	case status == http.StatusNotFound:
		return kyc.Result{Check: kyc.CheckNotFound}, nil
	case status == http.StatusBadRequest, status == http.StatusUnprocessableEntity:
		return kyc.Result{}, kyc.ErrInvalidInput
	case status < 200 || status > 299:
		// 401/402/403 (our key or plan), 429 and 5xx say nothing about the user.
		return kyc.Result{}, kyc.ErrUnavailable
	}
	var r lookupResponse
	if err := json.Unmarshal(raw, &r); err != nil || !r.Success {
		return kyc.Result{}, kyc.ErrUnavailable
	}
	if strings.ToLower(strings.TrimSpace(r.Data.Status)) == "failed" {
		return kyc.Result{}, kyc.ErrUnavailable
	}
	ref := r.Data.Reference
	if ref == "" {
		ref = r.Data.ID
	}
	return kyc.Result{Check: checkFor(r), ProviderRef: ref}, nil
}

func checkFor(r lookupResponse) kyc.Check {
	switch strings.ToLower(strings.TrimSpace(r.Data.Status)) {
	case "verified":
		m := r.Data.FieldMatches
		if m.FirstName != nil && *m.FirstName && m.LastName != nil && *m.LastName {
			return kyc.CheckPassed
		}
		return kyc.CheckFailed
	case "not_found":
		return kyc.CheckNotFound
	case "unverified", "not_verified", "mismatch", "rejected", "invalid":
		return kyc.CheckFailed
	default: // "pending", "processing", and anything unknown: never approves
		return kyc.CheckPending
	}
}

// GetStatus is not supported: the BVN lookup is answered at once.
func (c *Client) GetStatus(context.Context, string, kyc.Step) (kyc.Result, error) {
	return kyc.Result{}, fmt.Errorf("%w: bytid status polling is not supported", kyc.ErrInvalidInput)
}

// HandleWebhook refuses everything: no Bytid webhook is accepted until its
// signature scheme and event bodies have been seen and mapped.
func (c *Client) HandleWebhook(context.Context, http.Header, []byte) (kyc.Event, error) {
	return kyc.Event{}, fmt.Errorf("%w: bytid webhooks are not accepted", kyc.ErrInvalidInput)
}
