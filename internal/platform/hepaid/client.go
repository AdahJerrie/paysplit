// Package hepaid is the adapter for HePaid (https://hepaid-docs.tobee.dev):
// name enquiry, bank transfers, salary (virtual) accounts and webhooks. The
// core never imports it; cmd/api wires it in behind the ports in
// internal/payment, internal/salaryacct and internal/webhook.
package hepaid

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"paysplit/internal/payment"
)

const (
	// Provider is the name stored with inbox rows, credits and salary accounts.
	Provider = "hepaid"
	// SignatureHeader carries "t=<unix seconds>,v1=<hex>" on every webhook.
	SignatureHeader = "HePaid-Signature"

	// maxBody caps what we read from a response.
	maxBody = 1 << 20
)

// Modes. HePaid decides the mode from the API key, and says it in every
// webhook, so a test server can never be fed live events or the reverse.
const (
	ModeTest = "Test"
	ModeLive = "Live"
)

var secretKeyRe = regexp.MustCompile(`^hp_(test|live)_sk_[A-Za-z0-9_-]{4,}$`)

// KeyMode returns the mode a secret key belongs to, or "" when the text is not
// a HePaid secret key at all (a public key, a webhook secret, a typo).
func KeyMode(secretKey string) string {
	m := secretKeyRe.FindStringSubmatch(secretKey)
	switch {
	case m == nil:
		return ""
	case m[1] == "test":
		return ModeTest
	default:
		return ModeLive
	}
}

// Config is everything the client needs. Nothing here is logged or put into an
// error message.
type Config struct {
	// BaseURL ends in /v1, for example
	// https://hepaid-be-dev-14573850302.europe-west1.run.app/v1.
	BaseURL string
	// SecretKey is hp_test_sk_… or hp_live_sk_…. A public key cannot move money.
	SecretKey string
	// HTTPClient and NewKey are for tests. The defaults are a 20 s timeout that
	// never follows redirects, and random idempotency keys.
	HTTPClient *http.Client
	NewKey     func() string
}

// Client implements payment.Provider, payment.AccountResolver and
// salaryacct.Provider for HePaid.
type Client struct {
	base, key string
	mode      string
	hc        *http.Client
	newKey    func() string
}

var (
	_ payment.Provider        = (*Client)(nil)
	_ payment.AccountResolver = (*Client)(nil)
)

func NewClient(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return nil, errors.New("hepaid: base URL must be an http(s) URL")
	}
	mode := KeyMode(cfg.SecretKey)
	if mode == "" {
		return nil, errors.New("hepaid: secret key must look like hp_test_sk_… or hp_live_sk_…")
	}
	c := &Client{base: strings.TrimRight(cfg.BaseURL, "/"), key: cfg.SecretKey, mode: mode, hc: cfg.HTTPClient, newKey: cfg.NewKey}
	if c.hc == nil {
		c.hc = &http.Client{
			Timeout: 20 * time.Second,
			// A money request must never be silently replayed elsewhere, and a
			// redirect would carry the key to another host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if c.newKey == nil {
		c.newKey = randomKey
	}
	return c, nil
}

// Mode is ModeTest or ModeLive, from the key.
func (c *Client) Mode() string { return c.mode }

func randomKey() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("hepaid: no randomness: " + err.Error()) // cannot happen on a working system
	}
	return "ps-" + hex.EncodeToString(b[:])
}

// envelope is the wrapper around every response: success, data, error.
type envelope struct {
	Success bool            `json:"success"`
	Data    json.RawMessage `json:"data"`
	Error   *apiError       `json:"error"`
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e envelope) code() string {
	if e.Error == nil {
		return ""
	}
	return e.Error.Code
}

// call sends one request. Every write carries a fresh Idempotency-Key.
//
// Why fresh: HePaid stores a 4xx answer under the key and replays it, so a
// fixed key would turn one transient refusal (an empty balance, a gateway that
// is not ready) into a permanent one. Duplicate payments are stopped by the
// unique `reference`, which HePaid enforces (409 duplicate_reference), and by
// the caller asking for the status before it sends again. Any error returned
// means the outcome is unknown to the caller.
func (c *Client) call(ctx context.Context, method, path string, body any) (int, envelope, error) {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, envelope{}, fmt.Errorf("hepaid: encode request: %w", err)
		}
		payload = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, payload)
	if err != nil {
		return 0, envelope{}, errors.New("hepaid: build request")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", c.newKey())
	}
	status, raw, err := c.roundTrip(req)
	if err != nil {
		return 0, envelope{}, err
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return status, envelope{}, fmt.Errorf("hepaid: unreadable response (HTTP %d)", status)
	}
	return status, env, nil
}

// roundTrip returns the status and the capped body. The error never contains
// the URL or the headers, which hold the key.
func (c *Client) roundTrip(req *http.Request) (int, []byte, error) {
	resp, err := c.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL
		}
		return 0, nil, fmt.Errorf("hepaid: request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("hepaid: read response: %w", err)
	}
	return resp.StatusCode, raw, nil
}

// detailed carries HePaid's own error message next to an error. Error() leaves
// it out on purpose: a message can echo what was sent (an account number, a
// reference), so it must never reach a log or an API response. Detail is for a
// person running the live sandbox checks.
type detailed struct {
	err error
	msg string
}

func (d *detailed) Error() string { return d.err.Error() }
func (d *detailed) Unwrap() error { return d.err }

func withDetail(err error, env envelope) error {
	if env.Error == nil || err == nil {
		return err
	}
	m := strings.Join(strings.Fields(env.Error.Message), " ")
	if m == "" {
		return err
	}
	if utf8.RuneCountInString(m) > 200 {
		m = string([]rune(m)[:200])
	}
	return &detailed{err: err, msg: m}
}

// Detail returns HePaid's message for a failed call, or "".
func Detail(err error) string {
	var d *detailed
	if errors.As(err, &d) {
		return d.msg
	}
	return ""
}

// truncateRunes cuts s to at most n characters (not bytes).
func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
