package monnify

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"paysplit/internal/money"
	"paysplit/internal/payment"
)

// Config is everything the client needs. Nothing here is logged or put into
// an error message.
type Config struct {
	// BaseURL is https://sandbox.monnify.com for tests and https://api.monnify.com live.
	BaseURL   string
	APIKey    string
	SecretKey string
	// SourceAccountNumber is the Monnify wallet account number the money is
	// paid from (disbursements page of the dashboard).
	SourceAccountNumber string
	// ContractCode is needed only to reserve salary accounts (Reserve).
	ContractCode string
	// Async asks Monnify to answer "pending" at once and report the final
	// result by webhook, instead of holding the request open.
	Async bool
	// HTTPClient and Now are for tests; the defaults are a 20 s timeout that
	// never follows redirects, and time.Now.
	HTTPClient *http.Client
	Now        func() time.Time
}

// Client implements payment.Provider for Monnify disbursements.
type Client struct {
	base, apiKey, secret, source, contract string
	async                                  bool
	hc                                     *http.Client
	now                                    func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

var _ payment.Provider = (*Client)(nil)

func NewClient(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, errors.New("monnify: base URL must be an http(s) URL")
	}
	if cfg.APIKey == "" || cfg.SecretKey == "" || cfg.SourceAccountNumber == "" {
		return nil, errors.New("monnify: API key, secret key and source account number are all required")
	}
	c := &Client{
		base: strings.TrimRight(cfg.BaseURL, "/"), apiKey: cfg.APIKey, secret: cfg.SecretKey,
		source: cfg.SourceAccountNumber, contract: cfg.ContractCode, async: cfg.Async, hc: cfg.HTTPClient, now: cfg.Now,
	}
	if c.hc == nil {
		c.hc = &http.Client{
			Timeout: 20 * time.Second,
			// A money request must never be silently replayed elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

// envelope is the wrapper around every Monnify response.
type envelope struct {
	RequestSuccessful bool            `json:"requestSuccessful"`
	ResponseMessage   string          `json:"responseMessage"`
	ResponseCode      string          `json:"responseCode"`
	ResponseBody      json.RawMessage `json:"responseBody"`
}

// maxBody caps what we read from a response.
const maxBody = 1 << 20

// ---- authentication ----

// accessToken returns a cached token, logging in again when it is about to
// expire. Callers wait on the lock while one of them logs in.
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Before(c.expires) {
		return c.token, nil
	}
	return c.loginLocked(ctx)
}

func (c *Client) invalidate(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token = ""
	}
}

func (c *Client) loginLocked(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/v1/auth/login", nil)
	if err != nil {
		return "", errors.New("monnify: build login request")
	}
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.apiKey+":"+c.secret)))
	status, raw, err := c.roundTrip(req)
	if err != nil {
		return "", fmt.Errorf("monnify: login: %w", err)
	}
	var env envelope
	var body struct {
		AccessToken string `json:"accessToken"`
		ExpiresIn   int64  `json:"expiresIn"`
	}
	if status != http.StatusOK || json.Unmarshal(raw, &env) != nil || !env.RequestSuccessful ||
		json.Unmarshal(env.ResponseBody, &body) != nil || body.AccessToken == "" || body.ExpiresIn <= 0 {
		// No body or message in the error: it could echo credentials.
		return "", fmt.Errorf("monnify: login failed (HTTP %d, code %q)", status, env.ResponseCode)
	}
	ttl := time.Duration(body.ExpiresIn) * time.Second
	margin := 60 * time.Second
	if ttl < 2*margin {
		margin = ttl / 2
	}
	c.token, c.expires = body.AccessToken, c.now().Add(ttl-margin)
	return c.token, nil
}

// ---- transport ----

// roundTrip sends one request and returns the status and (capped) body. The
// error never contains the URL or headers, which hold the token.
func (c *Client) roundTrip(req *http.Request) (int, []byte, error) {
	resp, err := c.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL
		}
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

// call sends an authenticated request. A 401 means the token went stale, so it
// logs in again and repeats once: an unauthorised request was never processed,
// so repeating it cannot pay twice. Any returned error means the outcome is
// unknown to the caller.
func (c *Client) call(ctx context.Context, method, path string, body any) (int, envelope, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, envelope{}, fmt.Errorf("monnify: encode request: %w", err)
		}
	}
	for attempt := 0; ; attempt++ {
		tok, err := c.accessToken(ctx)
		if err != nil {
			return 0, envelope{}, err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(payload))
		if err != nil {
			return 0, envelope{}, errors.New("monnify: build request")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		status, raw, err := c.roundTrip(req)
		if err != nil {
			return 0, envelope{}, err
		}
		if status == http.StatusUnauthorized && attempt == 0 {
			c.invalidate(tok)
			continue
		}
		var env envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return status, envelope{}, fmt.Errorf("unreadable response (HTTP %d)", status)
		}
		return status, env, nil
	}
}

// detailed carries Monnify's own responseMessage next to an error. Error()
// leaves it out on purpose: the message can echo what was sent (an account
// number, a BVN), so it must never reach a log or a response. Detail is for a
// person running the live sandbox checks.
type detailed struct {
	err error
	msg string
}

func (d *detailed) Error() string { return d.err.Error() }
func (d *detailed) Unwrap() error { return d.err }

func withDetail(err error, env envelope) error {
	m := strings.Join(strings.Fields(env.ResponseMessage), " ")
	if m == "" || err == nil {
		return err
	}
	if len(m) > 200 {
		m = m[:200]
	}
	return &detailed{err: err, msg: m}
}

// Detail returns Monnify's message for a failed call, or "".
func Detail(err error) string {
	var d *detailed
	if errors.As(err, &d) {
		return d.msg
	}
	return ""
}

// ---- transfers ----

type transferBody struct {
	Amount                   json.Number `json:"amount"`
	Reference                string      `json:"reference"`
	Narration                string      `json:"narration"`
	DestinationBankCode      string      `json:"destinationBankCode"`
	DestinationAccountNumber string      `json:"destinationAccountNumber"`
	DestinationAccountName   string      `json:"destinationAccountName"`
	Currency                 string      `json:"currency"`
	SourceAccountNumber      string      `json:"sourceAccountNumber"`
	Async                    bool        `json:"async,omitempty"`
}

type transferResult struct {
	Reference string `json:"reference"`
	Status    string `json:"status"`
}

// nairaDecimal writes kobo as a naira number with two decimals, with integers
// only (Monnify takes naira, and a float could round).
func nairaDecimal(k money.Kobo) string {
	return fmt.Sprintf("%d.%02d", int64(k)/100, int64(k)%100)
}

func invalid(why string) error { return fmt.Errorf("%w: %s", payment.ErrRejected, why) }

// Transfer asks Monnify to pay one beneficiary.
//
// It returns payment.ErrRejected only when Monnify has refused for good and
// moved no money. Every other error means the outcome is unknown: the caller
// must ask TransferStatus before sending again. A "reference already used"
// answer (D05) is not an error here: it means an earlier attempt reached
// Monnify, so the current status of that transfer is returned.
func (c *Client) Transfer(ctx context.Context, req payment.TransferRequest) (payment.TransferStatus, error) {
	d := req.Destination
	switch {
	case req.Reference == "":
		return payment.TransferStatus{}, invalid("reference is required")
	case req.Amount <= 0:
		return payment.TransferStatus{}, invalid("amount must be positive")
	case d.BankCode == "" || d.AccountNumber == "":
		return payment.TransferStatus{}, invalid("bank code and account number are required")
	case strings.TrimSpace(d.AccountName) == "":
		// Monnify answers 400 without a verified account name.
		return payment.TransferStatus{}, invalid("verified destination account name is required")
	}
	narration := req.Narration
	if narration == "" {
		narration = "PaySplit"
	}

	status, env, err := c.call(ctx, http.MethodPost, "/api/v2/disbursements/single", transferBody{
		Amount: json.Number(nairaDecimal(req.Amount)), Reference: req.Reference, Narration: narration,
		DestinationBankCode: d.BankCode, DestinationAccountNumber: d.AccountNumber, DestinationAccountName: d.AccountName,
		Currency: "NGN", SourceAccountNumber: c.source, Async: c.async,
	})
	if err != nil {
		return payment.TransferStatus{}, fmt.Errorf("monnify: transfer outcome unknown: %w", err)
	}

	switch env.ResponseCode {
	case "0":
		if status/100 == 2 {
			return fromResult(env, req.Reference)
		}
	case "D05": // reference already used: ask what happened to it
		st, err := c.TransferStatus(ctx, req.Reference)
		if errors.Is(err, payment.ErrNotFound) {
			err = errors.New("monnify: reference reported as used but not found")
		}
		return st, err
	case "D01", "D02", "D03": // docs: treat as failed; nothing moved
		return payment.TransferStatus{}, withDetail(fmt.Errorf("%w: code %s", payment.ErrRejected, env.ResponseCode), env)
	}
	if status == http.StatusBadRequest {
		return payment.TransferStatus{}, withDetail(fmt.Errorf("%w: HTTP 400 code %q", payment.ErrRejected, env.ResponseCode), env)
	}
	// D04 (our wallet is empty), D06 (IP not whitelisted), D07 (same account
	// and amount within 2 minutes), 99, 5xx, 429 and anything unknown: our own
	// setup or a transient condition, nothing proven about money. Retry later.
	return payment.TransferStatus{}, withDetail(fmt.Errorf("monnify: transfer not accepted (HTTP %d, code %q)", status, env.ResponseCode), env)
}

// TransferStatus asks Monnify what it knows about one of our references.
//
// payment.ErrNotFound is returned only for D02 ("transaction does not exist"),
// because that is the only documented not-found answer. Any other unfamiliar
// reply is a plain error, which keeps the caller from sending blind.
func (c *Client) TransferStatus(ctx context.Context, reference string) (payment.TransferStatus, error) {
	if reference == "" {
		return payment.TransferStatus{}, invalid("reference is required")
	}
	status, env, err := c.call(ctx, http.MethodGet, "/api/v2/disbursements/single/summary?reference="+url.QueryEscape(reference), nil)
	if err != nil {
		return payment.TransferStatus{}, fmt.Errorf("monnify: transfer status: %w", err)
	}
	if env.ResponseCode == "D02" {
		return payment.TransferStatus{}, payment.ErrNotFound
	}
	if env.ResponseCode == "0" && status/100 == 2 {
		return fromResult(env, reference)
	}
	return payment.TransferStatus{}, fmt.Errorf("monnify: transfer status not available (HTTP %d, code %q)", status, env.ResponseCode)
}

func fromResult(env envelope, wantRef string) (payment.TransferStatus, error) {
	var r transferResult
	if err := json.Unmarshal(env.ResponseBody, &r); err != nil {
		return payment.TransferStatus{}, errors.New("monnify: unreadable transfer result")
	}
	if r.Reference != "" && r.Reference != wantRef {
		return payment.TransferStatus{}, errors.New("monnify: result is for a different reference")
	}
	st, err := mapStatus(r.Status)
	if err != nil {
		return payment.TransferStatus{}, err
	}
	return payment.TransferStatus{State: st, Detail: strings.ToUpper(strings.TrimSpace(r.Status))}, nil
}

// mapStatus turns Monnify's status into ours. Pending is never success or
// failure. PENDING_AUTHORIZATION (an OTP is needed) and OTP_EMAIL_DISPATCH_FAILED
// stay pending: the transfer can still complete once someone authorises it,
// and the money stays in flight until it does. REVERSED is deliberately an
// error: money that came back after being sent needs its own ledger entries
// (FR-27, reconciliation), so it must surface and not be guessed.
func mapStatus(raw string) (payment.State, error) {
	switch s := strings.ToUpper(strings.TrimSpace(raw)); s {
	case "SUCCESS", "COMPLETED":
		return payment.StateSuccessful, nil
	case "FAILED", "EXPIRED":
		return payment.StateFailed, nil
	case "PENDING", "IN_PROGRESS", "AWAITING_PROCESSING", "PENDING_AUTHORIZATION",
		"PENDING_BATCH_AUTHORIZATION", "OTP_EMAIL_DISPATCH_FAILED":
		return payment.StatePending, nil
	case "REVERSED":
		return "", fmt.Errorf("monnify: %w; needs reconciliation", payment.ErrReversed)
	default:
		return "", fmt.Errorf("monnify: unsupported transfer status %q", s)
	}
}
