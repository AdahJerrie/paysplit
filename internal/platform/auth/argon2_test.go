package auth_test

import (
	"testing"

	"paysplit/internal/platform/auth"
)

// The real argon2id, with the production settings. Runs where x/crypto is
// available (a developer machine or CI), not in the offline sandbox.
func TestRealArgon2idRoundTrip(t *testing.T) {
	h := auth.NewArgon2id()
	enc, err := h.Hash("correct horse 9 battery")
	if err != nil {
		t.Fatal(err)
	}
	if ok, rehash, err := h.Verify("correct horse 9 battery", enc); !ok || rehash || err != nil {
		t.Fatalf("ok=%v rehash=%v err=%v", ok, rehash, err)
	}
	if ok, _, _ := h.Verify("another horse 9 battery", enc); ok {
		t.Fatal("wrong password matched")
	}
}
