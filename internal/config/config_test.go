package config_test

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"paysplit/internal/config"
)

var key = base64.StdEncoding.EncodeToString(make([]byte, 32))

func env(over map[string]string) func(string) string {
	m := map[string]string{
		"DATABASE_URL": "postgres://u:pw@h/db", "FIELD_ENCRYPTION_KEY": key,
		"HEPAID_BASE_URL": "https://hepaid.example/v1", "HEPAID_SECRET_KEY": "hp_test_sk_abcdef123456",
		"HEPAID_WEBHOOK_SECRET": "whsec_0123456789abcdef",
	}
	for k, v := range over {
		m[k] = v
	}
	return func(k string) string { return m[k] }
}

func TestLoadDefaultsAndTrimming(t *testing.T) {
	c, err := config.Load(env(map[string]string{
		"HEPAID_SECRET_KEY": "  hp_test_sk_abcdef123456\r\n", "HEPAID_BASE_URL": "https://hepaid.example/v1\r", "DATABASE_URL": "\tpostgres://u:pw@h/db ",
		"FIELD_ENCRYPTION_KEY": key + "\r\n", "HEPAID_WEBHOOK_SECRET": "whsec_0123456789abcdef\r",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != "8080" || c.HepaidSecretKey != "hp_test_sk_abcdef123456" || c.HepaidBaseURL != "https://hepaid.example/v1" ||
		c.DatabaseURL != "postgres://u:pw@h/db" || c.HepaidWebhookSecret != "whsec_0123456789abcdef" ||
		c.HepaidMode() != "Test" || !c.TestRail() || c.HepaidWebhookTolerance != 5*time.Minute {
		t.Fatalf("%+v", c)
	}
}

func TestLoadListsEveryProblemWithoutValues(t *testing.T) {
	_, err := config.Load(func(k string) string {
		return map[string]string{"HEPAID_WEBHOOK_SECRET": "super-secret-value", "HEPAID_BASE_URL": "ftp://x", "PORT": "abc", "FIELD_ENCRYPTION_KEY": "short"}[k]
	})
	if err == nil {
		t.Fatal("must fail")
	}
	msg := err.Error()
	for _, want := range []string{"DATABASE_URL", "HEPAID_SECRET_KEY", "HEPAID_BASE_URL must be", "HEPAID_WEBHOOK_SECRET must be", "PORT must be", "FIELD_ENCRYPTION_KEY"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in %q", want, msg)
		}
	}
	for _, leak := range []string{"super-secret-value", "ftp://x", "short"} {
		if strings.Contains(msg, leak) {
			t.Errorf("the error leaked a value: %q", leak)
		}
	}
}

func TestLoadRefusesEachMissingRequiredValue(t *testing.T) {
	for _, name := range []string{"DATABASE_URL", "HEPAID_BASE_URL", "HEPAID_SECRET_KEY", "HEPAID_WEBHOOK_SECRET", "FIELD_ENCRYPTION_KEY"} {
		for _, blank := range []string{"", "  ", "\r\n"} {
			if _, err := config.Load(env(map[string]string{name: blank})); err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: %v", name, blank, err)
			}
		}
	}
	if _, err := config.Load(env(map[string]string{"PORT": "70000"})); err == nil {
		t.Error("port out of range")
	}
	if c, err := config.Load(env(map[string]string{"PORT": "10000"})); err != nil || c.Port != "10000" {
		t.Errorf("%v", err)
	}
}

func TestCookieSecureDefaultsOnAndOnlyFalseTurnsItOff(t *testing.T) {
	tests := []struct {
		val    string
		secure bool
		bad    bool
	}{{"", true, false}, {"true", true, false}, {"1", true, false}, {" FALSE\r", false, false}, {"0", false, false}, {"nope", false, true}}
	for _, tc := range tests {
		m := map[string]string{"COOKIE_SECURE": tc.val}
		c, err := config.Load(env(m))
		if tc.bad {
			if err == nil || !strings.Contains(err.Error(), "COOKIE_SECURE") || strings.Contains(err.Error(), tc.val) {
				t.Errorf("%q: err = %v", tc.val, err)
			}
			continue
		}
		if err != nil || c.CookieSecure != tc.secure {
			t.Errorf("%q: secure=%v err=%v, want %v", tc.val, c.CookieSecure, err, tc.secure)
		}
	}
}

func TestEmailSettingsComeAsAGroup(t *testing.T) {
	full := map[string]string{"RESEND_API_KEY": " re_x\r", "EMAIL_FROM": "PaySplit <noreply@example.com>", "APP_BASE_URL": "https://app.example.com/ "}
	c, err := config.Load(env(full))
	if err != nil || !c.EmailEnabled() || c.ResendAPIKey != "re_x" || c.AppBaseURL != "https://app.example.com" {
		t.Fatalf("full: %+v %v", c, err)
	}
	if c, err := config.Load(env(nil)); err != nil || c.EmailEnabled() {
		t.Fatalf("none: %+v %v", c, err)
	}
	for _, drop := range []string{"RESEND_API_KEY", "EMAIL_FROM", "APP_BASE_URL"} {
		m := map[string]string{}
		for k, v := range full {
			if k != drop {
				m[k] = v
			}
		}
		if _, err := config.Load(env(m)); err == nil || !strings.Contains(err.Error(), drop) {
			t.Errorf("without %s: %v", drop, err)
		}
	}
	for name, m := range map[string]map[string]string{
		"bad from": {"RESEND_API_KEY": "re_SECRETVALUE", "EMAIL_FROM": "not an address", "APP_BASE_URL": "https://a.example"},
		"bad url":  {"RESEND_API_KEY": "re_SECRETVALUE", "EMAIL_FROM": "a@b.co", "APP_BASE_URL": "app.example.com"},
	} {
		_, err := config.Load(env(m))
		if err == nil || strings.Contains(err.Error(), "re_SECRETVALUE") || strings.Contains(err.Error(), "not an address") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestKYCSettings(t *testing.T) {
	c, err := config.Load(env(nil))
	if err != nil || c.BytidAPIKey != "" || c.BytidBaseURL != "https://api.bytid.com/v1" || c.KYCSandboxApprove {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = config.Load(env(map[string]string{"BYTID_API_KEY": " uvk_x\r", "BYTID_BASE_URL": "https://bytid.example/v1/"}))
	if err != nil || c.BytidAPIKey != "uvk_x" || c.BytidBaseURL != "https://bytid.example/v1" {
		t.Fatalf("set: %+v %v", c, err)
	}
	if _, err := config.Load(env(map[string]string{"BYTID_BASE_URL": "bytid.example"})); err == nil || !strings.Contains(err.Error(), "BYTID_BASE_URL") {
		t.Fatalf("bad url: %v", err)
	}
}

func TestPerUserCaps(t *testing.T) {
	c, err := config.Load(env(nil))
	if err != nil || c.MaxWallets != 20 || c.MaxBeneficiaries != 50 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = config.Load(env(map[string]string{"MAX_WALLETS_PER_USER": "5", "MAX_BENEFICIARIES_PER_USER": "0"}))
	if err != nil || c.MaxWallets != 5 || c.MaxBeneficiaries != 0 {
		t.Fatalf("set: %+v %v", c, err)
	}
	for _, k := range []string{"MAX_WALLETS_PER_USER", "MAX_BENEFICIARIES_PER_USER"} {
		for _, v := range []string{"-1", "many", "1001"} {
			if _, err := config.Load(env(map[string]string{k: v})); err == nil || !strings.Contains(err.Error(), k) {
				t.Errorf("%s=%s: %v", k, v, err)
			}
		}
	}
}

func TestLivenessURLs(t *testing.T) {
	c, err := config.Load(env(nil))
	if err != nil || c.APIPublicURL != "" || c.KYCReturnURL != "" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = config.Load(env(map[string]string{"API_PUBLIC_URL": " https://api.example.com/\r", "KYC_RETURN_URL": "https://app.example.com/kyc/done?tab=id"}))
	if err != nil || c.APIPublicURL != "https://api.example.com" || c.KYCReturnURL != "https://app.example.com/kyc/done?tab=id" {
		t.Fatalf("set: %+v %v", c, err)
	}
	for name, v := range map[string]string{
		"no scheme": "api.example.com", "ftp": "ftp://api.example.com", "credentials": "https://user:pw@api.example.com",
		"fragment": "https://api.example.com/#x", "no host": "https://",
	} {
		for _, key := range []string{"API_PUBLIC_URL", "KYC_RETURN_URL"} {
			if _, err := config.Load(env(map[string]string{key: v})); err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "pw") {
				t.Errorf("%s %s: %v", key, name, err)
			}
		}
	}
}

func TestSandboxApproveIsRefusedUnlessTheKeyIsATestKey(t *testing.T) {
	if c, err := config.Load(env(map[string]string{"KYC_SANDBOX_APPROVE": "true"})); err != nil || !c.KYCSandboxApprove {
		t.Fatalf("test key: %+v %v", c, err)
	}
	_, err := config.Load(env(map[string]string{"KYC_SANDBOX_APPROVE": "true", "HEPAID_SECRET_KEY": "hp_live_sk_abcdef123456", "ALLOW_LIVE_PAYMENTS": "yes"}))
	if err == nil || !strings.Contains(err.Error(), "KYC_SANDBOX_APPROVE") {
		t.Fatalf("live key with the shortcut: %v", err)
	}
	if _, err := config.Load(env(map[string]string{"KYC_SANDBOX_APPROVE": "yes"})); err == nil || !strings.Contains(err.Error(), "KYC_SANDBOX_APPROVE") {
		t.Fatalf("junk value: %v", err)
	}
	if c, err := config.Load(env(map[string]string{"KYC_SANDBOX_APPROVE": "false", "HEPAID_SECRET_KEY": "hp_live_sk_abcdef123456", "ALLOW_LIVE_PAYMENTS": "yes"})); err != nil || c.KYCSandboxApprove {
		t.Fatalf("off against live: %+v %v", c, err)
	}
}

func TestTransferLimitsDefaultAndAreChecked(t *testing.T) {
	c, err := config.Load(env(nil))
	if err != nil || c.MaxTransferKobo != 100_000_000 || c.MaxDailyTransferKobo != 500_000_000 {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = config.Load(env(map[string]string{"MAX_TRANSFER_KOBO": " 5000000\r", "MAX_DAILY_TRANSFER_KOBO": "0"}))
	if err != nil || c.MaxTransferKobo != 5_000_000 || c.MaxDailyTransferKobo != 0 {
		t.Fatalf("a limit set to 0 is off: %+v %v", c, err)
	}
	for name, over := range map[string]map[string]string{
		"not a number":             {"MAX_TRANSFER_KOBO": "a lot"},
		"negative":                 {"MAX_DAILY_TRANSFER_KOBO": "-5"},
		"decimal":                  {"MAX_TRANSFER_KOBO": "1000.50"},
		"daily below per-transfer": {"MAX_TRANSFER_KOBO": "900", "MAX_DAILY_TRANSFER_KOBO": "100"},
	} {
		_, err := config.Load(env(over))
		if err == nil || !strings.Contains(err.Error(), "TRANSFER_KOBO") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestLoadEdgeSettings(t *testing.T) {
	c, err := config.Load(env(nil))
	if err != nil || c.RateLimitPerMin != 120 || c.AuthRateLimitPerMin != 10 || c.TrustedProxyHops != 0 || len(c.AllowedOrigins) != 0 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = config.Load(env(map[string]string{
		"ALLOWED_ORIGINS": " https://App.example.com , http://localhost:5173 ", "RATE_LIMIT_PER_MIN": "0", "AUTH_RATE_LIMIT_PER_MIN": "5", "TRUST_PROXY_HOPS": "2",
	}))
	if err != nil || len(c.AllowedOrigins) != 2 || c.AllowedOrigins[0] != "https://app.example.com" || c.AllowedOrigins[1] != "http://localhost:5173" ||
		c.RateLimitPerMin != 0 || c.AuthRateLimitPerMin != 5 || c.TrustedProxyHops != 2 {
		t.Fatalf("set: %+v %v", c, err)
	}
	for name, val := range map[string]string{
		"ALLOWED_ORIGINS": "*", "RATE_LIMIT_PER_MIN": "-1", "AUTH_RATE_LIMIT_PER_MIN": "ten", "TRUST_PROXY_HOPS": "9",
	} {
		_, err := config.Load(env(map[string]string{name: val}))
		if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), "ten") {
			t.Fatalf("%s=%q: %v", name, val, err)
		}
	}
	for _, bad := range []string{"https://app.example.com/", "https://app.example.com/path", "app.example.com", "https://*.example.com", "ftp://x.example.com"} {
		if _, err := config.Load(env(map[string]string{"ALLOWED_ORIGINS": bad})); err == nil {
			t.Fatalf("%q should be refused", bad)
		}
	}
}

func TestLoadCookieSameSite(t *testing.T) {
	c, err := config.Load(env(nil))
	if err != nil || c.CookieSameSite != "lax" {
		t.Fatalf("default: %+v %v", c, err)
	}
	c, err = config.Load(env(map[string]string{"COOKIE_SAMESITE": "None", "ALLOWED_ORIGINS": "https://app.example.com"}))
	if err != nil || c.CookieSameSite != "none" {
		t.Fatalf("none with an origin: %+v %v", c, err)
	}
	for name, vars := range map[string]map[string]string{
		"none without origins": {"COOKIE_SAMESITE": "none"},
		"none without secure":  {"COOKIE_SAMESITE": "none", "ALLOWED_ORIGINS": "https://app.example.com", "COOKIE_SECURE": "false"},
		"unknown value":        {"COOKIE_SAMESITE": "strict-ish"},
	} {
		if _, err := config.Load(env(vars)); err == nil || !strings.Contains(err.Error(), "COOKIE_SAMESITE") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestHepaidSettingsAreChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		over map[string]string
		want string
	}{
		"missing secret key":       {map[string]string{"HEPAID_SECRET_KEY": ""}, "HEPAID_SECRET_KEY is required"},
		"missing webhook secret":   {map[string]string{"HEPAID_WEBHOOK_SECRET": ""}, "HEPAID_WEBHOOK_SECRET is required"},
		"missing base url":         {map[string]string{"HEPAID_BASE_URL": ""}, "HEPAID_BASE_URL is required"},
		"public key refused":       {map[string]string{"HEPAID_SECRET_KEY": "hp_test_pk_abcdef123456"}, "HEPAID_SECRET_KEY must be a secret key"},
		"webhook secret as key":    {map[string]string{"HEPAID_SECRET_KEY": "whsec_0123456789abcdef"}, "HEPAID_SECRET_KEY must be a secret key"},
		"key as webhook secret":    {map[string]string{"HEPAID_WEBHOOK_SECRET": "hp_test_sk_abcdef123456"}, "HEPAID_WEBHOOK_SECRET must be"},
		"bad previous secret":      {map[string]string{"HEPAID_WEBHOOK_SECRET_PREVIOUS": "nope"}, "HEPAID_WEBHOOK_SECRET_PREVIOUS must be"},
		"plain http to a host":     {map[string]string{"HEPAID_BASE_URL": "http://hepaid.example/v1"}, "HEPAID_BASE_URL must be an https URL"},
		"credentials in url":       {map[string]string{"HEPAID_BASE_URL": "https://u:p@hepaid.example/v1"}, "HEPAID_BASE_URL must be an https URL"},
		"tolerance too small":      {map[string]string{"HEPAID_WEBHOOK_TOLERANCE": "1s"}, "HEPAID_WEBHOOK_TOLERANCE"},
		"tolerance not a time":     {map[string]string{"HEPAID_WEBHOOK_TOLERANCE": "soon"}, "HEPAID_WEBHOOK_TOLERANCE"},
		"live flag is a yes or no": {map[string]string{"ALLOW_LIVE_PAYMENTS": "maybe"}, "ALLOW_LIVE_PAYMENTS must be yes or no"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := config.Load(env(tc.over))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			for _, leak := range []string{"hp_test_sk_abcdef123456", "whsec_0123456789abcdef", "hp_test_pk_abcdef123456"} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("error leaks a secret: %v", err)
				}
			}
		})
	}
	if _, err := config.Load(env(map[string]string{"HEPAID_BASE_URL": "http://localhost:9000/v1"})); err != nil {
		t.Fatalf("localhost over http: %v", err)
	}
	c, err := config.Load(env(map[string]string{"HEPAID_WEBHOOK_TOLERANCE": "2m", "HEPAID_WEBHOOK_SECRET_PREVIOUS": "whsec_previous123456", "HEPAID_BASE_URL": "https://hepaid.example/v1/"}))
	if err != nil || c.HepaidWebhookTolerance != 2*time.Minute || c.HepaidWebhookSecretPrevious == "" || c.HepaidBaseURL != "https://hepaid.example/v1" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestReconcileTimingDefaultsAreShortAndCanBeSet(t *testing.T) {
	c, err := config.Load(env(nil))
	if err != nil || c.ReconcileMinAge != 10*time.Second || c.ReconcileEvery != 15*time.Second {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = config.Load(env(map[string]string{"RECONCILE_MIN_AGE": "30s", "RECONCILE_INTERVAL": "1m"}))
	if err != nil || c.ReconcileMinAge != 30*time.Second || c.ReconcileEvery != time.Minute {
		t.Fatalf("set: %+v %v", c, err)
	}
	for _, v := range []string{"1s", "2h", "soon"} {
		if _, err := config.Load(env(map[string]string{"RECONCILE_INTERVAL": v})); err == nil || !strings.Contains(err.Error(), "RECONCILE_INTERVAL") {
			t.Errorf("%q accepted: %v", v, err)
		}
	}
}

func TestALiveKeyNeedsAnExplicitYes(t *testing.T) {
	live := map[string]string{"HEPAID_SECRET_KEY": "hp_live_sk_abcdef123456"}
	_, err := config.Load(env(live))
	if err == nil || !strings.Contains(err.Error(), "ALLOW_LIVE_PAYMENTS=yes is required") {
		t.Fatalf("live key without the flag: %v", err)
	}
	live["ALLOW_LIVE_PAYMENTS"] = "yes"
	c, err := config.Load(env(live))
	if err != nil || c.HepaidMode() != "Live" || c.TestRail() || !c.AllowLivePayments {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestThePasswordBreachCheckIsOnUnlessTurnedOff(t *testing.T) {
	c, err := config.Load(env(nil))
	if err != nil || !c.PasswordBreachCheck || c.HIBPBaseURL != "" {
		t.Fatalf("default: %+v %v", c, err)
	}
	for _, v := range []string{"off", "false", "0"} {
		if c, err := config.Load(env(map[string]string{"PASSWORD_BREACH_CHECK": v})); err != nil || c.PasswordBreachCheck {
			t.Errorf("%q: %+v %v", v, c, err)
		}
	}
	if _, err := config.Load(env(map[string]string{"PASSWORD_BREACH_CHECK": "maybe"})); err == nil || !strings.Contains(err.Error(), "PASSWORD_BREACH_CHECK") {
		t.Errorf("junk accepted: %v", err)
	}
	if _, err := config.Load(env(map[string]string{"HIBP_BASE_URL": "pwnedpasswords.com"})); err == nil || !strings.Contains(err.Error(), "HIBP_BASE_URL") {
		t.Errorf("a base url without a scheme was accepted: %v", err)
	}
}
