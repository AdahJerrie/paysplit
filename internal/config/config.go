// Package config reads the process environment once, at start-up, and refuses
// to start on a missing or malformed value. Secrets come only from the
// environment, never from the repository.
package config

import (
	"fmt"
	"net/mail"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"paysplit/internal/secret"
)

// Config is everything the API process needs.
type Config struct {
	Port        string
	DatabaseURL string

	MonnifyBaseURL       string
	MonnifyAPIKey        string
	MonnifySecretKey     string
	MonnifySourceAccount string
	MonnifyContractCode  string // optional until reserved accounts are created by the app

	// Email is optional as a group: set all three or none. With none, email
	// jobs stay pending in the outbox.
	ResendAPIKey string
	EmailFrom    string
	AppBaseURL   string // the web app's address, no trailing slash

	// KYC: BytidAPIKey is optional (without it the verification endpoints are
	// off). KYCSandboxApprove turns on the sandbox-only liveness shortcut and
	// is refused unless Monnify points at a sandbox.
	BytidBaseURL      string
	BytidAPIKey       string
	KYCSandboxApprove bool

	// CookieSecure is true unless COOKIE_SECURE is "false" (local http only).
	CookieSecure bool
}

// EmailEnabled reports whether the email settings were given.
func (c Config) EmailEnabled() bool { return c.ResendAPIKey != "" }

// clean removes spaces, tabs and \r\n around a value. Values pasted into a
// dashboard or a Windows-edited .env often carry them, and a stray \r in an API
// key or URL fails in ways that are very hard to see.
func clean(s string) string { return strings.TrimSpace(s) }

// Load reads and checks the environment. getenv is os.Getenv in production.
// The error lists every problem by variable name, never by value.
func Load(getenv func(string) string) (Config, error) {
	var problems []string
	need := func(name string) string {
		v := clean(getenv(name))
		if v == "" {
			problems = append(problems, name+" is required")
		}
		return v
	}
	c := Config{
		DatabaseURL:          need("DATABASE_URL"),
		MonnifyBaseURL:       need("MONNIFY_BASE_URL"),
		MonnifyAPIKey:        need("MONNIFY_API_KEY"),
		MonnifySecretKey:     need("MONNIFY_SECRET_KEY"),
		MonnifySourceAccount: need("MONNIFY_SOURCE_ACCOUNT"),
		MonnifyContractCode:  clean(getenv("MONNIFY_CONTRACT_CODE")),
		Port:                 clean(getenv("PORT")),
	}
	c.ResendAPIKey = clean(getenv("RESEND_API_KEY"))
	c.EmailFrom = clean(getenv("EMAIL_FROM"))
	c.AppBaseURL = strings.TrimRight(clean(getenv("APP_BASE_URL")), "/")
	if c.ResendAPIKey != "" || c.EmailFrom != "" || c.AppBaseURL != "" {
		for name, v := range map[string]string{"RESEND_API_KEY": c.ResendAPIKey, "EMAIL_FROM": c.EmailFrom, "APP_BASE_URL": c.AppBaseURL} {
			if v == "" {
				problems = append(problems, name+" is required when email is configured")
			}
		}
		if _, err := mail.ParseAddress(c.EmailFrom); c.EmailFrom != "" && err != nil {
			problems = append(problems, "EMAIL_FROM must be an address such as PaySplit <noreply@yourdomain>")
		}
		if u, err := url.Parse(c.AppBaseURL); c.AppBaseURL != "" && (err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "") {
			problems = append(problems, "APP_BASE_URL must be an http(s) URL")
		}
	}
	c.BytidAPIKey = clean(getenv("BYTID_API_KEY"))
	c.BytidBaseURL = strings.TrimRight(clean(getenv("BYTID_BASE_URL")), "/")
	if c.BytidBaseURL == "" {
		c.BytidBaseURL = "https://api.bytid.com/v1"
	}
	if u, err := url.Parse(c.BytidBaseURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		problems = append(problems, "BYTID_BASE_URL must be an http(s) URL")
	}
	switch strings.ToLower(clean(getenv("KYC_SANDBOX_APPROVE"))) {
	case "", "false", "0":
	case "true", "1":
		c.KYCSandboxApprove = true
		if u, err := url.Parse(c.MonnifyBaseURL); err != nil || !strings.Contains(strings.ToLower(u.Hostname()), "sandbox") {
			problems = append(problems, "KYC_SANDBOX_APPROVE may only be true when MONNIFY_BASE_URL is a sandbox address")
		}
	default:
		problems = append(problems, "KYC_SANDBOX_APPROVE must be true or false")
	}
	c.CookieSecure = true
	switch strings.ToLower(clean(getenv("COOKIE_SECURE"))) {
	case "", "true", "1":
	case "false", "0":
		c.CookieSecure = false
	default:
		problems = append(problems, "COOKIE_SECURE must be true or false")
	}
	if c.Port == "" {
		c.Port = "8080"
	}
	if n, err := strconv.Atoi(c.Port); err != nil || n < 1 || n > 65535 {
		problems = append(problems, "PORT must be a number from 1 to 65535")
	}
	if c.MonnifyBaseURL != "" {
		if u, err := url.Parse(c.MonnifyBaseURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			problems = append(problems, "MONNIFY_BASE_URL must be an http(s) URL")
		}
	}
	if _, err := secret.ParseKey(getenv(secret.KeyEnv)); err != nil {
		problems = append(problems, secret.KeyEnv+" must be 32 random bytes, base64 encoded (openssl rand -base64 32)")
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return Config{}, fmt.Errorf("configuration: %s", strings.Join(problems, "; "))
	}
	return c, nil
}
