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
	"time"

	"paysplit/internal/secret"
)

// Config is everything the API process needs.
type Config struct {
	Port        string
	DatabaseURL string

	// HePaid is the payment provider. The secret key (hp_test_sk_… or hp_live_sk_…) decides the mode;
	// the webhook secret (whsec_…) is the endpoint's signing secret. The
	// previous secret is accepted too while one is being rotated.
	HepaidBaseURL               string
	HepaidSecretKey             string
	HepaidWebhookSecret         string
	HepaidWebhookSecretPrevious string
	HepaidWebhookTolerance      time.Duration

	// ReconcileMinAge is how old a pending transfer must be before the sweep
	// asks the provider about it, and ReconcileEvery is the time between
	// sweeps. The sweep is what settles transfers when no webhook arrives, so
	// the defaults are short: 10s and 15s.
	ReconcileMinAge time.Duration
	ReconcileEvery  time.Duration

	// AllowLivePayments must be true (ALLOW_LIVE_PAYMENTS=yes) before the
	// process will start with a live key, so real money can only move on purpose.
	AllowLivePayments bool

	// Email is optional as a group: set all three or none. With none, email
	// jobs stay pending in the outbox.
	ResendAPIKey string
	EmailFrom    string
	AppBaseURL   string // the web app's address, no trailing slash

	// KYC: BytidAPIKey is optional (without it the verification endpoints are
	// off). KYCSandboxApprove turns on the sandbox-only liveness shortcut and
	// is refused unless the HePaid key is a test key.
	BytidBaseURL string
	BytidAPIKey  string
	// APIPublicURL is this API's own public address, where the liveness vendor
	// sends the user back. Without it the real liveness check is off.
	// KYCReturnURL is where the user lands afterwards; optional.
	APIPublicURL      string
	KYCReturnURL      string
	KYCSandboxApprove bool

	// PasswordBreachCheck asks Have I Been Pwned whether a password has been
	// exposed elsewhere, before accepting it. On unless PASSWORD_BREACH_CHECK
	// is off. HIBPBaseURL overrides the public range API, for tests.
	PasswordBreachCheck bool
	HIBPBaseURL         string

	// Verified-tier transfer limits, in kobo: the most one beneficiary transfer
	// may send, and the most one user's beneficiary transfers may send in 24
	// hours. 0 turns a limit off. Defaults: ₦1,000,000 and ₦5,000,000.
	MaxTransferKobo      int64
	MaxDailyTransferKobo int64

	// Edge protections (see httpapi.Edge). AllowedOrigins is the list from
	// ALLOWED_ORIGINS; RateLimitPerMin and AuthRateLimitPerMin default to 120
	// and 10, 0 turns one off; TrustedProxyHops is how many proxies append to
	// X-Forwarded-For (0: none).
	AllowedOrigins      []string
	RateLimitPerMin     int
	AuthRateLimitPerMin int
	TrustedProxyHops    int

	// MaxWallets and MaxBeneficiaries cap what one user may keep (ADR-049).
	// Defaults 20 and 50; 0 turns a cap off.
	MaxWallets       int
	MaxBeneficiaries int

	// CookieSecure is true unless COOKIE_SECURE is "false" (local http only).
	CookieSecure bool
	// CookieSameSite is "lax" (default) or "none". None lets a web app on a
	// different site send the session cookie; it needs COOKIE_SECURE and a
	// non-empty ALLOWED_ORIGINS, because only the origin check then stands
	// between a foreign page and a write.
	CookieSameSite string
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
		DatabaseURL:                 need("DATABASE_URL"),
		Port:                        clean(getenv("PORT")),
		HepaidBaseURL:               strings.TrimRight(need("HEPAID_BASE_URL"), "/"),
		HepaidSecretKey:             need("HEPAID_SECRET_KEY"),
		HepaidWebhookSecret:         need("HEPAID_WEBHOOK_SECRET"),
		HepaidWebhookSecretPrevious: clean(getenv("HEPAID_WEBHOOK_SECRET_PREVIOUS")),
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
	for name, dst := range map[string]*string{"API_PUBLIC_URL": &c.APIPublicURL, "KYC_RETURN_URL": &c.KYCReturnURL} {
		*dst = strings.TrimRight(clean(getenv(name)), "/")
		if u, err := url.Parse(*dst); *dst != "" && (err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Fragment != "") {
			problems = append(problems, name+" must be an http(s) URL with no credentials or fragment")
		}
	}
	switch strings.ToLower(clean(getenv("KYC_SANDBOX_APPROVE"))) {
	case "", "false", "0":
	case "true", "1":
		c.KYCSandboxApprove = true
		if !c.TestRail() {
			problems = append(problems, "KYC_SANDBOX_APPROVE may only be true with a HePaid test key (hp_test_sk_…)")
		}
	default:
		problems = append(problems, "KYC_SANDBOX_APPROVE must be true or false")
	}
	c.PasswordBreachCheck = true
	switch strings.ToLower(clean(getenv("PASSWORD_BREACH_CHECK"))) {
	case "", "on", "true", "1":
	case "off", "false", "0":
		c.PasswordBreachCheck = false
	default:
		problems = append(problems, "PASSWORD_BREACH_CHECK must be on or off")
	}
	c.HIBPBaseURL = strings.TrimRight(clean(getenv("HIBP_BASE_URL")), "/")
	if c.HIBPBaseURL != "" {
		if u, err := url.Parse(c.HIBPBaseURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			problems = append(problems, "HIBP_BASE_URL must be an http(s) URL")
		}
	}
	limit := func(name string, def int64) int64 {
		raw := clean(getenv(name))
		if raw == "" {
			return def
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 0 || n > 1<<50 {
			problems = append(problems, name+" must be a whole number of kobo, 0 or more")
			return def
		}
		return n
	}
	c.MaxTransferKobo = limit("MAX_TRANSFER_KOBO", 100_000_000)
	c.MaxDailyTransferKobo = limit("MAX_DAILY_TRANSFER_KOBO", 500_000_000)
	if c.MaxTransferKobo > 0 && c.MaxDailyTransferKobo > 0 && c.MaxDailyTransferKobo < c.MaxTransferKobo {
		problems = append(problems, "MAX_DAILY_TRANSFER_KOBO must not be below MAX_TRANSFER_KOBO")
	}
	for _, o := range strings.Split(clean(getenv("ALLOWED_ORIGINS")), ",") {
		if o = clean(o); o == "" {
			continue
		}
		if u, err := url.Parse(o); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil || strings.Contains(o, "*") {
			problems = append(problems, "ALLOWED_ORIGINS must be exact origins like https://app.example.com, separated by commas (no path, no *)")
			break
		}
		c.AllowedOrigins = append(c.AllowedOrigins, strings.ToLower(o))
	}
	count := func(name string, def, max int) int {
		raw := clean(getenv(name))
		if raw == "" {
			return def
		}
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > max {
			problems = append(problems, name+" must be a whole number from 0 to "+strconv.Itoa(max))
			return def
		}
		return n
	}
	c.RateLimitPerMin = count("RATE_LIMIT_PER_MIN", 120, 100_000)
	c.AuthRateLimitPerMin = count("AUTH_RATE_LIMIT_PER_MIN", 10, 100_000)
	c.TrustedProxyHops = count("TRUST_PROXY_HOPS", 0, 5)
	c.MaxWallets = count("MAX_WALLETS_PER_USER", 20, 1000)
	c.MaxBeneficiaries = count("MAX_BENEFICIARIES_PER_USER", 50, 1000)
	c.CookieSecure = true
	switch strings.ToLower(clean(getenv("COOKIE_SECURE"))) {
	case "", "true", "1":
	case "false", "0":
		c.CookieSecure = false
	default:
		problems = append(problems, "COOKIE_SECURE must be true or false")
	}
	c.CookieSameSite = "lax"
	switch v := strings.ToLower(clean(getenv("COOKIE_SAMESITE"))); v {
	case "", "lax":
	case "none":
		if !c.CookieSecure || len(c.AllowedOrigins) == 0 {
			problems = append(problems, "COOKIE_SAMESITE=none needs COOKIE_SECURE=true and ALLOWED_ORIGINS set")
		}
		c.CookieSameSite = "none"
	default:
		problems = append(problems, "COOKIE_SAMESITE must be lax or none")
	}
	if c.Port == "" {
		c.Port = "8080"
	}
	if n, err := strconv.Atoi(c.Port); err != nil || n < 1 || n > 65535 {
		problems = append(problems, "PORT must be a number from 1 to 65535")
	}
	c.checkHepaid(getenv, &problems)
	c.ReconcileMinAge, c.ReconcileEvery = 10*time.Second, 15*time.Second
	for name, dst := range map[string]*time.Duration{"RECONCILE_MIN_AGE": &c.ReconcileMinAge, "RECONCILE_INTERVAL": &c.ReconcileEvery} {
		if raw := clean(getenv(name)); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d < 5*time.Second || d > time.Hour {
				problems = append(problems, name+" must be a duration from 5s to 1h, such as 30s")
				continue
			}
			*dst = d
		}
	}
	switch strings.ToLower(clean(getenv("ALLOW_LIVE_PAYMENTS"))) {
	case "", "no", "false", "0":
	case "yes", "true", "1":
		c.AllowLivePayments = true
	default:
		problems = append(problems, "ALLOW_LIVE_PAYMENTS must be yes or no")
	}
	if c.HepaidMode() == "Live" && !c.AllowLivePayments {
		problems = append(problems, "ALLOW_LIVE_PAYMENTS=yes is required to run with a live HePaid key")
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

// HepaidMode is "Test" or "Live" from the secret key, or "" when the key is
// not a HePaid secret key.
func (c Config) HepaidMode() string {
	switch {
	case strings.HasPrefix(c.HepaidSecretKey, "hp_test_sk_"):
		return "Test"
	case strings.HasPrefix(c.HepaidSecretKey, "hp_live_sk_"):
		return "Live"
	}
	return ""
}

// TestRail reports whether the payment provider is in test mode (a HePaid test
// key). It is false whenever that cannot be told, so an odd value is treated as live.
func (c Config) TestRail() bool { return c.HepaidMode() == "Test" }

func (c *Config) checkHepaid(getenv func(string) string, problems *[]string) {
	if c.HepaidBaseURL != "" {
		u, err := url.Parse(c.HepaidBaseURL)
		local := err == nil && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
		if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || (u.Scheme != "https" && !(u.Scheme == "http" && local)) {
			*problems = append(*problems, "HEPAID_BASE_URL must be an https URL (http only for localhost)")
		}
	}
	if c.HepaidSecretKey != "" && c.HepaidMode() == "" {
		*problems = append(*problems, "HEPAID_SECRET_KEY must be a secret key (hp_test_sk_… or hp_live_sk_…), not a public key")
	}
	for name, v := range map[string]string{"HEPAID_WEBHOOK_SECRET": c.HepaidWebhookSecret, "HEPAID_WEBHOOK_SECRET_PREVIOUS": c.HepaidWebhookSecretPrevious} {
		if v != "" && (!strings.HasPrefix(v, "whsec_") || len(v) < 12) {
			*problems = append(*problems, name+" must be the endpoint's signing secret (starts with whsec_)")
		}
	}
	c.HepaidWebhookTolerance = 5 * time.Minute
	if raw := clean(getenv("HEPAID_WEBHOOK_TOLERANCE")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 30*time.Second || d > time.Hour {
			*problems = append(*problems, "HEPAID_WEBHOOK_TOLERANCE must be a duration from 30s to 1h, such as 5m")
			return
		}
		c.HepaidWebhookTolerance = d
	}
}
