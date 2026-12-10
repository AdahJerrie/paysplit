package auth_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"strings"
	"testing"

	"paysplit/internal/platform/auth"
)

// fakeKDF is not argon2. It mixes every input into the output so a change to
// the password, salt or any parameter changes the key, which is all the
// encoding and comparison code relies on.
func fakeKDF(password, salt []byte, time, mem uint32, threads uint8, keyLen uint32) []byte {
	var p [9]byte
	binary.BigEndian.PutUint32(p[0:], time)
	binary.BigEndian.PutUint32(p[4:], mem)
	p[8] = threads
	out := make([]byte, 0, keyLen)
	for ctr := byte(0); uint32(len(out)) < keyLen; ctr++ {
		h := sha256.Sum256(bytes.Join([][]byte{password, salt, p[:], {ctr}}, []byte{0}))
		out = append(out, h[:]...)
	}
	return out[:keyLen]
}

func hasher() auth.Argon2id { return auth.Argon2id{KDF: fakeKDF} }

func TestHashVerifyRoundTrip(t *testing.T) {
	h := hasher()
	enc, err := h.Hash("correct horse 9 battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=19456,t=2,p=1$") || strings.Contains(enc, "correct horse") {
		t.Fatalf("unexpected encoding %q", enc)
	}
	for _, tc := range []struct {
		pw string
		ok bool
	}{
		{"correct horse 9 battery", true},
		{"correct horse 9 batterY", false},
		{"", false},
		{"correct horse 9 battery ", false},
	} {
		ok, rehash, err := h.Verify(tc.pw, enc)
		if err != nil || ok != tc.ok || rehash {
			t.Errorf("%q: ok=%v rehash=%v err=%v, want ok=%v", tc.pw, ok, rehash, err, tc.ok)
		}
	}
}

func TestSaltsAreUniquePerHash(t *testing.T) {
	h := hasher()
	a, _ := h.Hash("same password 1")
	b, _ := h.Hash("same password 1")
	if a == b {
		t.Fatal("two hashes of one password must differ")
	}
}

func TestLongAndUnicodePasswords(t *testing.T) {
	h := hasher()
	for _, pw := range []string{strings.Repeat("a", 128), "pässwörd✓12", "密码密码密码密码12"} {
		enc, err := h.Hash(pw)
		if err != nil {
			t.Fatal(err)
		}
		if ok, _, err := h.Verify(pw, enc); !ok || err != nil {
			t.Errorf("%q did not verify: %v", pw, err)
		}
	}
}

func TestRehashIsRequestedWhenSettingsChange(t *testing.T) {
	old := auth.Argon2id{KDF: fakeKDF, Time: 1, MemoryKiB: 8192, Threads: 1}
	enc, _ := old.Hash("some password 12")
	ok, rehash, err := hasher().Verify("some password 12", enc)
	if err != nil || !ok || !rehash {
		t.Fatalf("ok=%v rehash=%v err=%v: a correct password on old settings must ask for an upgrade", ok, rehash, err)
	}
	// A wrong password never asks for a rehash: nothing about it is trusted.
	if ok, rehash, _ := hasher().Verify("wrong password 12", enc); ok || rehash {
		t.Fatal("wrong password must not match or request a rehash")
	}
}

func TestMalformedHashesAreErrorsNotMatches(t *testing.T) {
	h := hasher()
	good, _ := h.Hash("some password 12")
	parts := strings.Split(good, "$")
	bad := []string{
		"",
		"plaintext",
		"h:some password 12",
		"$argon2i$v=19$m=19456,t=2,p=1$" + parts[4] + "$" + parts[5],
		"$argon2id$v=18$m=19456,t=2,p=1$" + parts[4] + "$" + parts[5],
		"$argon2id$v=19$m=19456,t=2$" + parts[4] + "$" + parts[5],
		"$argon2id$v=19$m=0,t=2,p=1$" + parts[4] + "$" + parts[5],
		"$argon2id$v=19$m=19456,t=0,p=1$" + parts[4] + "$" + parts[5],
		"$argon2id$v=19$m=19456,t=2,p=0$" + parts[4] + "$" + parts[5],
		"$argon2id$v=19$m=x,t=2,p=1$" + parts[4] + "$" + parts[5],
		"$argon2id$v=19$m=19456,t=2,p=1$!!!$" + parts[5],
		"$argon2id$v=19$m=19456,t=2,p=1$" + parts[4] + "$",
		"$argon2id$v=19$m=19456,t=2,p=1$" + parts[4],
		good + "$extra",
		// A stored row asking for absurd work must be refused, not run.
		"$argon2id$v=19$m=4294967295,t=2,p=1$" + parts[4] + "$" + parts[5],
		"$argon2id$v=19$m=19456,t=4000000,p=1$" + parts[4] + "$" + parts[5],
		"$argon2id$v=19$m=19456,t=2,p=200$" + parts[4] + "$" + parts[5],
	}
	for _, enc := range bad {
		ok, _, err := h.Verify("some password 12", enc)
		if ok || err == nil {
			t.Errorf("%q: ok=%v err=%v, want an error", enc, ok, err)
		}
	}
}

func TestCustomSettingsAreEncoded(t *testing.T) {
	h := auth.Argon2id{KDF: fakeKDF, Time: 3, MemoryKiB: 65536, Threads: 2, KeyLen: 24, SaltLen: 12}
	enc, _ := h.Hash("some password 12")
	if !strings.HasPrefix(enc, "$argon2id$v=19$m=65536,t=3,p=2$") {
		t.Fatalf("settings not recorded: %q", enc)
	}
	if ok, rehash, err := h.Verify("some password 12", enc); !ok || rehash || err != nil {
		t.Fatalf("ok=%v rehash=%v err=%v", ok, rehash, err)
	}
}
