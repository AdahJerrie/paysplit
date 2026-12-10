// Package config reads the process environment once, at start-up, and refuses
// to start on a missing or malformed value. Secrets come only from the
// environment, never from the repository.
package config

import (
	"fmt"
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

	// CookieSecure is true unless COOKIE_SECURE is "false" (local http only).
	CookieSecure bool
}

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
