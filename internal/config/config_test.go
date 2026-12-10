package config_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"paysplit/internal/config"
)

var key = base64.StdEncoding.EncodeToString(make([]byte, 32))

func env(over map[string]string) func(string) string {
	m := map[string]string{
		"DATABASE_URL": "postgres://u:pw@h/db", "MONNIFY_BASE_URL": "https://sandbox.monnify.com",
		"MONNIFY_API_KEY": "MK_TEST_X", "MONNIFY_SECRET_KEY": "sekret", "MONNIFY_SOURCE_ACCOUNT": "1234567890",
		"FIELD_ENCRYPTION_KEY": key,
	}
	for k, v := range over {
		m[k] = v
	}
	return func(k string) string { return m[k] }
}

func TestLoadDefaultsAndTrimming(t *testing.T) {
	c, err := config.Load(env(map[string]string{
		"MONNIFY_API_KEY": "  MK_TEST_X\r\n", "MONNIFY_BASE_URL": "https://sandbox.monnify.com\r", "DATABASE_URL": "\tpostgres://u:pw@h/db ",
		"FIELD_ENCRYPTION_KEY": key + "\r\n", "MONNIFY_CONTRACT_CODE": "123\r",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Port != "8080" || c.MonnifyAPIKey != "MK_TEST_X" || c.MonnifyBaseURL != "https://sandbox.monnify.com" ||
		c.DatabaseURL != "postgres://u:pw@h/db" || c.MonnifyContractCode != "123" {
		t.Fatalf("%+v", c)
	}
}

func TestLoadListsEveryProblemWithoutValues(t *testing.T) {
	_, err := config.Load(func(k string) string {
		return map[string]string{"MONNIFY_SECRET_KEY": "super-secret-value", "MONNIFY_BASE_URL": "ftp://x", "PORT": "abc", "FIELD_ENCRYPTION_KEY": "short"}[k]
	})
	if err == nil {
		t.Fatal("must fail")
	}
	msg := err.Error()
	for _, want := range []string{"DATABASE_URL", "MONNIFY_API_KEY", "MONNIFY_SOURCE_ACCOUNT", "MONNIFY_BASE_URL must be", "PORT must be", "FIELD_ENCRYPTION_KEY"} {
		if !strings.Contains(msg, want) {
			t.Errorf("missing %q in %q", want, msg)
		}
	}
	if strings.Contains(msg, "MONNIFY_SECRET_KEY") {
		t.Error("a variable that is set must not be reported")
	}
	for _, leak := range []string{"super-secret-value", "ftp://x", "short"} {
		if strings.Contains(msg, leak) {
			t.Errorf("the error leaked a value: %q", leak)
		}
	}
}

func TestLoadRefusesEachMissingRequiredValue(t *testing.T) {
	for _, name := range []string{"DATABASE_URL", "MONNIFY_BASE_URL", "MONNIFY_API_KEY", "MONNIFY_SECRET_KEY", "MONNIFY_SOURCE_ACCOUNT", "FIELD_ENCRYPTION_KEY"} {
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
