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
		// These two check the length boundary, so the samples avoid the
		// repetition and in-order rules that would refuse them for other reasons.
		{"exactly minimum", "zebra7kett", true},
		{"one short", "zebra7ket", false},
		{"no digit", "abcdefghijkl", false},
		{"no letter", "1234567890123", false},
		{"empty", "", false},
		{"unicode letters count", "pässwörd12", true},
		{"max length", strings.Repeat("abcde9", 21) + "x", true},
		{"over max length", strings.Repeat("abcde9", 21) + "xyz", false},
	}
	for _, tc := range tests {
		if got := identity.PasswordProblem(tc.pw) == ""; got != tc.ok {
			t.Errorf("%s: acceptable=%v, want %v (%q)", tc.name, got, tc.ok, identity.PasswordProblem(tc.pw))
		}
	}
}

// The two shapes that pass every length and variety rule and are guessed
// first. They are the floor under the breach check, which needs the network.
func TestPasswordProblemRefusesRepetitionAndSequences(t *testing.T) {
	// A trailing character must not rescue any of these.
	for _, p := range []string{
		"aaaaaaaaaa1", "1111111111", "aaaaaaaaab1", "abababab12",
		"0123456789", "9876543210", "abcdefghij1", "x9abcdefgh", "zz987654zz",
	} {
		if got := identity.PasswordProblem(p); got == "" {
			t.Errorf("%q was accepted", p)
		}
	}
	for _, p := range []string{"correct horse 9 battery", "zebra7kettle", "Lagos-Rain-42"} {
		if got := identity.PasswordProblem(p); got != "" {
			t.Errorf("%q was refused: %s", p, got)
		}
	}
}

// A password holding its owner's own name or the front of their email address
// is what anybody who knows them tries first, and no length rule sees it.
func TestPersonalPasswordProblem(t *testing.T) {
	const first, last, email = "Ada", "Okonkwo", "ada.okonkwo@example.com"
	for _, p := range []string{"okonkwo1234", "OKONKWO-2026", "x ada.okonkwo 9", "paysplit2026"} {
		if got := identity.PersonalPasswordProblem(p, first, last, email); got == "" {
			t.Errorf("%q was accepted", p)
		}
	}
	// "Ada" is three characters, which turns up inside ordinary words, and the
	// domain is not the person.
	for _, p := range []string{"adamant river 7", "example9things", "correct horse 9 battery"} {
		if got := identity.PersonalPasswordProblem(p, first, last, email); got != "" {
			t.Errorf("%q was refused: %s", p, got)
		}
	}
}
