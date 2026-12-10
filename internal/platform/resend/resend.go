// Package resend sends email through the Resend HTTP API.
package resend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"paysplit/internal/email"
)

// DefaultBaseURL is Resend's API.
const DefaultBaseURL = "https://api.resend.com"

// Config is what the client needs. BaseURL and HTTP are for tests.
type Config struct {
	APIKey  string
	From    string // "PaySplit <noreply@yourdomain>"
	BaseURL string
	HTTP    *http.Client
}

// Client implements email.Sender.
type Client struct{ cfg Config }

var _ email.Sender = (*Client)(nil)

func NewClient(cfg Config) (*Client, error) {
	cfg.APIKey, cfg.From = strings.TrimSpace(cfg.APIKey), strings.TrimSpace(cfg.From)
	if cfg.APIKey == "" || cfg.From == "" {
		return nil, errors.New("resend: api key and from address are required")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{cfg: cfg}, nil
}

// Send posts one email. The idempotency key makes a retried send a no-op at
// Resend. Errors say only what happened (status or "request failed"): never
// the address, the body, or the API key.
func (c *Client) Send(ctx context.Context, m email.Message) error {
	payload, err := json.Marshal(map[string]any{
		"from": c.cfg.From, "to": []string{m.To}, "subject": m.Subject, "text": m.Text,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/emails", bytes.NewReader(payload))
	if err != nil {
		return errors.New("resend: could not build request")
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	if m.Key != "" {
		req.Header.Set("Idempotency-Key", m.Key)
	}
	resp, err := c.cfg.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("resend: request failed")
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode == http.StatusConflict, resp.StatusCode >= 500:
		return fmt.Errorf("resend: temporary failure, status %d", resp.StatusCode)
	default:
		return fmt.Errorf("%w: status %d", email.ErrRejected, resp.StatusCode)
	}
}
