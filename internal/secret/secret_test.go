package secret_test

import (
	"bytes"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"paysplit/internal/secret"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func newCipher(t *testing.T, b byte) *secret.Cipher {
	t.Helper()
	c, err := secret.New(key(b))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRoundTripAndRandomNonce(t *testing.T) {
	c := newCipher(t, 1)
	for _, plain := range []string{"0123456789", "", "22222222222", "ünïcode ✓", strings.Repeat("x", 10_000)} {
		a, err := c.Encrypt(plain, "beneficiary.account:b1")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := c.Encrypt(plain, "beneficiary.account:b1")
		if a == b {
			t.Fatal("two encryptions of one value must differ (fresh nonce)")
		}
		if !strings.HasPrefix(a, "v1:") || (plain != "" && strings.Contains(a, plain)) {
			t.Fatalf("unexpected envelope %q", a)
		}
		got, err := c.Decrypt(a, "beneficiary.account:b1")
		if err != nil || got != plain {
			t.Fatalf("got %q, %v", got, err)
		}
	}
}

func TestDecryptRefusesEverythingThatIsNotTheOriginal(t *testing.T) {
	c := newCipher(t, 1)
	good, _ := c.Encrypt("0123456789", "beneficiary.account:b1")
	raw, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(good, "v1:"))
	flip := func(i int) string {
		d := append([]byte(nil), raw...)
		d[i] ^= 1
		return "v1:" + base64.RawURLEncoding.EncodeToString(d)
	}
	tests := []struct {
		name, value, ctx string
		c                *secret.Cipher
	}{
		{"another row's context", good, "beneficiary.account:b2", c},
		{"another field's context", good, "kyc.bvn:b1", c},
		{"empty context", good, "", c},
		{"another key", good, "beneficiary.account:b1", newCipher(t, 2)},
		{"flipped nonce bit", flip(0), "beneficiary.account:b1", c},
		{"flipped ciphertext bit", flip(15), "beneficiary.account:b1", c},
		{"flipped tag bit", flip(len(raw) - 1), "beneficiary.account:b1", c},
		{"truncated", "v1:" + base64.RawURLEncoding.EncodeToString(raw[:10]), "beneficiary.account:b1", c},
		{"unknown version", "v2:" + strings.TrimPrefix(good, "v1:"), "beneficiary.account:b1", c},
		{"no version", strings.TrimPrefix(good, "v1:"), "beneficiary.account:b1", c},
		{"not base64", "v1:!!!", "beneficiary.account:b1", c},
		{"empty", "", "beneficiary.account:b1", c},
		{"plaintext stored by mistake", "0123456789", "beneficiary.account:b1", c},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.c.Decrypt(tc.value, tc.ctx)
			if !errors.Is(err, secret.ErrDecrypt) || got != "" {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestEncryptNeedsAContext(t *testing.T) {
	if _, err := newCipher(t, 1).Encrypt("x", ""); err == nil {
		t.Fatal("an empty context binds nothing and must be refused")
	}
}

func TestKeyParsing(t *testing.T) {
	k := key(7)
	std := base64.StdEncoding.EncodeToString(k)
	tests := []struct {
		name, in string
		ok       bool
	}{
		{"standard base64", std, true},
		{"unpadded", base64.RawStdEncoding.EncodeToString(k), true},
		{"url alphabet", base64.URLEncoding.EncodeToString(k), true},
		{"windows line ending", std + "\r\n", true},
		{"spaces around", "  " + std + " \t", true},
		{"empty", "", false},
		{"only whitespace", " \r\n", false},
		{"too short", base64.StdEncoding.EncodeToString(k[:16]), false},
		{"too long", base64.StdEncoding.EncodeToString(append(k, 1)), false},
		{"not base64", "this is not a key", false},
		{"raw 32 characters", strings.Repeat("a", 32), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := secret.ParseKey(tc.in)
			if tc.ok != (err == nil) || (tc.ok && !bytes.Equal(got, k)) {
				t.Fatalf("%v %v", got, err)
			}
			if err != nil && (!errors.Is(err, secret.ErrBadKey) || strings.Contains(err.Error(), tc.in) && tc.in != "") {
				t.Fatalf("error must be ErrBadKey and not echo the input: %v", err)
			}
		})
	}
}

func TestFromEnv(t *testing.T) {
	env := map[string]string{secret.KeyEnv: base64.StdEncoding.EncodeToString(key(3)) + "\r"}
	c, err := secret.FromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	v, _ := c.Encrypt("a", "ctx")
	if got, err := newCipher(t, 3).Decrypt(v, "ctx"); err != nil || got != "a" {
		t.Fatalf("env key must be the same key: %q %v", got, err)
	}
	if _, err := secret.FromEnv(func(string) string { return "" }); err == nil || !strings.Contains(err.Error(), secret.KeyEnv) {
		t.Fatalf("a missing key must fail and name the variable: %v", err)
	}
	if _, err := secret.New(key(1)[:31]); !errors.Is(err, secret.ErrBadKey) {
		t.Fatalf("%v", err)
	}
}

func TestLast4AndMask(t *testing.T) {
	tests := []struct{ in, last4, mask string }{
		{"0123456789", "6789", "******6789"},
		{"1234", "1234", "******1234"},
		{"12", "12", "******12"},
		{"", "", "******"},
	}
	for _, tc := range tests {
		if got := secret.Last4(tc.in); got != tc.last4 || secret.Mask(got) != tc.mask {
			t.Errorf("%q: %q %q", tc.in, got, secret.Mask(got))
		}
	}
}

func TestBlindIsStableKeyedAndSeparatedByContext(t *testing.T) {
	c1, _ := secret.New(bytes.Repeat([]byte{1}, 32))
	c2, _ := secret.New(bytes.Repeat([]byte{2}, 32))
	a := c1.Blind("kyc.id-index:bvn", "22212345678")
	if a != c1.Blind("kyc.id-index:bvn", "22212345678") || len(a) != 64 {
		t.Fatalf("not stable: %q", a)
	}
	if a == c1.Blind("kyc.id-index:nin", "22212345678") {
		t.Fatal("the context must change the fingerprint")
	}
	if a == c1.Blind("kyc.id-index:bvn", "22212345679") {
		t.Fatal("a different value must differ")
	}
	if a == c2.Blind("kyc.id-index:bvn", "22212345678") {
		t.Fatal("a different key must differ")
	}
	if strings.Contains(a, "22212345678") {
		t.Fatal("the value must not appear in its fingerprint")
	}
	if c1.Blind("a", "bc") == c1.Blind("ab", "c") {
		t.Fatal("context and value must not run together")
	}
}
