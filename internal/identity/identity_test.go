package identity_test

import (
	"strings"
	"testing"

	"paysplit/internal/identity"
)

func TestNormalizeEmail(t *testing.T) {
	tests := []struct {
		in, want string
		bad      bool
	}{
		{"jerrie@example.com", "jerrie@example.com", false},
		{"  Jerrie@Example.COM ", "jerrie@example.com", false},
		{"a.b+tag@sub.example.co.ke", "a.b+tag@sub.example.co.ke", false},
		{"", "", true},
		{"   ", "", true},
		{"no-at-sign", "", true},
		{"two@@example.com", "", true},
		{"a@nodot", "", true},
		{"a@example.", "", true},
		{"Jerrie <j@example.com>", "", true},
		{"j@example.com, k@example.com", "", true},
		{"@example.com", "", true},
		{strings.Repeat("a", 250) + "@example.com", "", true},
	}
	for _, tc := range tests {
		got, err := identity.NormalizeEmail(tc.in)
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("%q: got %q, %v; want %q (bad=%v)", tc.in, got, err, tc.want, tc.bad)
		}
	}
}

func TestPasswordProblem(t *testing.T) {
	tests := []struct {
		name, pw string
		ok       bool
	}{
		{"good", "correct horse 9 battery", true},
		{"exactly minimum", "abcdefghi1", true},
		{"one short", "abcdefgh1", false},
		{"no digit", "abcdefghijkl", false},
		{"no letter", "1234567890123", false},
		{"empty", "", false},
		{"unicode letters count", "pässwörd12", true},
		{"max length", strings.Repeat("a", 127) + "1", true},
		{"over max length", strings.Repeat("a", 128) + "1", false},
	}
	for _, tc := range tests {
		if got := identity.PasswordProblem(tc.pw) == ""; got != tc.ok {
			t.Errorf("%s: acceptable=%v, want %v (%q)", tc.name, got, tc.ok, identity.PasswordProblem(tc.pw))
		}
	}
}
