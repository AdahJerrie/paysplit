// Package hibp asks Have I Been Pwned whether a password has been exposed in a
// breach somewhere else, which is the attack no rule about length or variety
// can see: people reuse passwords, and the lists are public.
//
// The password never leaves this process. Only the first five hex characters
// of its SHA-1 are sent, and the answer holds every suffix that shares them —
// around eight hundred of them — so the service is told which of roughly a
// million buckets was asked about and nothing more. The comparison happens
// here. SHA-1 is what the API is keyed by; it is not used to protect anything.
package hibp

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultBaseURL is the public range API. No key is needed for it.
const DefaultBaseURL = "https://api.pwnedpasswords.com"

const (
	// maxBody caps a reply. A padded range answer is a few tens of kilobytes.
	maxBody = 1 << 20
	// timeout is short on purpose: this sits in front of registration, and a
	// slow answer is the same as none.
	timeout = 3 * time.Second
)

// Client asks the range API.
type Client struct {
	base string
	http *http.Client
}

// New returns a client for base, or DefaultBaseURL when base is empty.
func New(base string, h *http.Client) (*Client, error) {
	if base == "" {
		base = DefaultBaseURL
	}
	base = strings.TrimRight(base, "/")
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		return nil, errors.New("hibp: base url must be http or https")
	}
	if h == nil {
		h = &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	return &Client{base: base, http: h}, nil
}

// Breached reports whether the password appears in the breach corpus.
func (c *Client) Breached(ctx context.Context, password string) (bool, error) {
	if password == "" {
		return false, nil
	}
	sum := sha1.Sum([]byte(password))
	full := strings.ToUpper(hex.EncodeToString(sum[:]))
	prefix, suffix := full[:5], full[5:]

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/range/"+prefix, nil)
	if err != nil {
		return false, fmt.Errorf("hibp: build request: %w", err)
	}
	// Padding makes every answer about the same size, so the length of this
	// exchange says nothing about how common the password is.
	req.Header.Set("Add-Padding", "true")
	req.Header.Set("User-Agent", "paysplit")

	res, err := c.http.Do(req)
	if err != nil {
		// The URL holds the prefix of a password hash, so it is not repeated.
		return false, errors.New("hibp: request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("hibp: status %d", res.StatusCode)
	}

	sc := bufio.NewScanner(io.LimitReader(res.Body, maxBody))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		tail, count, ok := strings.Cut(line, ":")
		// Padding entries are real suffixes with a count of zero. Treating one
		// as a hit would reject a password nobody has ever breached.
		if !ok || strings.TrimSpace(count) == "0" {
			continue
		}
		if strings.EqualFold(tail, suffix) {
			return true, nil
		}
	}
	if err := sc.Err(); err != nil {
		return false, errors.New("hibp: reading the answer failed")
	}
	return false, nil
}
