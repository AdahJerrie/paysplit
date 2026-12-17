package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/secret"
)

type stubVendor struct{ res kyc.Result }

func (s stubVendor) StartKYC(context.Context, kyc.Request) (kyc.Result, error) { return s.res, nil }
func (s stubVendor) GetStatus(context.Context, string, kyc.Step) (kyc.Result, error) {
	return kyc.Result{}, nil
}
func (s stubVendor) HandleWebhook(context.Context, http.Header, []byte) (kyc.Event, error) {
	return kyc.Event{}, nil
}

type allowAll struct{}

func (allowAll) Allow(context.Context, string, int, time.Duration) (bool, error) { return true, nil }

func TestIdentifierVaultKeepsOnlyTheEncryptedEnvelope(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	vault := postgres.NewIdentifierVault(f.pool)

	if _, _, err := vault.Load(f.ctx, uid); !errors.Is(err, kyc.ErrNoIdentifier) {
		t.Fatalf("nothing stored yet: %v", err)
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key) // a fresh key per run keeps fingerprints from colliding with rows of earlier runs
	c, err := secret.New(key)
	must(t, err)
	enc, err := c.Encrypt("22212345678", kyc.IdentifierContext(uid))
	must(t, err)
	must(t, vault.Save(f.ctx, uid, kyc.BVN, enc, c.Blind(secret.IdentifierIndexContext("bvn"), "22212345678")))

	typ, got, err := vault.Load(f.ctx, uid)
	if err != nil || typ != kyc.BVN || got != enc || strings.Contains(got, "22212345678") {
		t.Fatalf("loaded %q %q %v", typ, got, err)
	}
	// A later pass replaces the value.
	enc2, _ := c.Encrypt("22299999999", kyc.IdentifierContext(uid))
	must(t, vault.Save(f.ctx, uid, kyc.BVN, enc2, c.Blind(secret.IdentifierIndexContext("bvn"), "22299999999")))
	if _, got, _ := vault.Load(f.ctx, uid); got != enc2 {
		t.Fatal("the new value did not replace the old one")
	}
}

// freshHash is a valid, never-before-used fingerprint: identifier rows are
// never deleted, so tests must not share one across runs.
func freshHash(t *testing.T) string {
	t.Helper()
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func TestIdentifierTableRefusesWhatItShould(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	hashA := freshHash(t)
	vault := postgres.NewIdentifierVault(f.pool)
	if err := vault.Save(f.ctx, "00000000-0000-0000-0000-000000000000", kyc.BVN, "v1:abc", hashA); err == nil {
		t.Fatal("a row for a user that does not exist was accepted")
	}
	if err := vault.Save(f.ctx, uid, kyc.BVN, "22212345678", hashA); err == nil {
		t.Fatal("a plain-text identifier was accepted")
	}
	if err := vault.Save(f.ctx, uid, kyc.IDType("passport"), "v1:abc", hashA); err == nil {
		t.Fatal("an unknown identifier type was accepted")
	}
	if err := vault.Save(f.ctx, uid, kyc.BVN, "v1:abc", "not-a-hash"); err == nil {
		t.Fatal("a malformed hash was accepted")
	}
	must(t, vault.Save(f.ctx, uid, kyc.BVN, "v1:abc", hashA))
	for _, stmt := range []string{`DELETE FROM kyc_identifiers`, `TRUNCATE kyc_identifiers`} {
		if _, err := f.pool.Exec(f.ctx, stmt); err == nil {
			t.Fatalf("%s was allowed", stmt)
		}
	}
}

func TestSubmitIdentityOnPostgres(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	key := make([]byte, 32)
	_, _ = rand.Read(key) // a fresh key per run keeps fingerprints from colliding with rows of earlier runs
	c, err := secret.New(key)
	must(t, err)
	vault := postgres.NewIdentifierVault(f.pool)
	flow := &kyc.Flow{
		Service: kyc.NewService(stubVendor{kyc.Result{Check: kyc.CheckPassed, ProviderRef: "ref_x"}}), Tracker: f.tracker,
		Names: postgres.NewUserDirectory(f.pool), Vault: vault, Cipher: c, Limiter: allowAll{},
	}
	sub, err := flow.SubmitIdentity(f.ctx, uid, kyc.BVN, "22212345678")
	if err != nil || sub.Status != kyc.InProgress {
		t.Fatalf("%+v %v", sub, err)
	}
	_, enc, err := vault.Load(f.ctx, uid)
	must(t, err)
	if got, err := c.Decrypt(enc, kyc.IdentifierContext(uid)); err != nil || got != "22212345678" {
		t.Fatalf("decrypt: %q %v", got, err)
	}
	p, err := f.profiles.Get(f.ctx, uid)
	if err != nil || p.Identity != kyc.CheckPassed || p.IdentityRef != "ref_x" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := flow.SubmitIdentity(f.ctx, uid, kyc.BVN, "22299999999"); !errors.Is(err, kyc.ErrAlreadyVerified) {
		t.Fatalf("second submit: %v", err)
	}
	// Names come from registration.
	first, last, err := postgres.NewUserDirectory(f.pool).Names(f.ctx, uid)
	if err != nil || first == "" || last == "" {
		t.Fatalf("names %q %q %v", first, last, err)
	}
	if _, _, err := postgres.NewUserDirectory(f.pool).Names(f.ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, kyc.ErrInvalidInput) {
		t.Fatalf("missing user: %v", err)
	}
}

func TestOneNumberBelongsToOneUserOnPostgres(t *testing.T) {
	f := newKYCFixture(t)
	a, b := f.newUser(t), f.newUser(t)
	hashA, hashB := freshHash(t), freshHash(t)
	vault := postgres.NewIdentifierVault(f.pool)
	must(t, vault.Save(f.ctx, a, kyc.BVN, "v1:a", hashA))

	if taken, err := vault.Taken(f.ctx, b, kyc.BVN, hashA); err != nil || !taken {
		t.Fatalf("taken for another user = %v %v", taken, err)
	}
	if taken, err := vault.Taken(f.ctx, a, kyc.BVN, hashA); err != nil || taken {
		t.Fatalf("a user's own number is not 'taken' for them: %v %v", taken, err)
	}
	if err := vault.Save(f.ctx, b, kyc.BVN, "v1:b", hashA); !errors.Is(err, kyc.ErrIdentifierInUse) {
		t.Fatalf("second user, same number: %v", err)
	}
	if _, _, err := vault.Load(f.ctx, b); !errors.Is(err, kyc.ErrNoIdentifier) {
		t.Fatalf("the refused number must not be stored: %v", err)
	}
	// The same digits as a NIN are a different identity; the owner may re-save theirs.
	must(t, vault.Save(f.ctx, b, kyc.NIN, "v1:b", hashA))
	must(t, vault.Save(f.ctx, a, kyc.BVN, "v1:a2", hashA))
	// Another number is fine.
	must(t, vault.Save(f.ctx, b, kyc.NIN, "v1:b2", hashB))
}

func TestRacingSavesOfOneNumberHaveExactlyOneWinner(t *testing.T) {
	f := newKYCFixture(t)
	vault := postgres.NewIdentifierVault(f.pool)
	hashA := freshHash(t)
	const n = 8
	users := make([]string, n)
	for i := range users {
		users[i] = f.newUser(t)
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range users {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = vault.Save(f.ctx, users[i], kyc.BVN, "v1:x", hashA) }()
	}
	wg.Wait()
	wins := 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case !errors.Is(err, kyc.ErrIdentifierInUse):
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d users stored the same number, want exactly 1", wins)
	}
}

func TestSubmitIdentityRefusesANumberAnotherUserHolds(t *testing.T) {
	f := newKYCFixture(t)
	a, b := f.newUser(t), f.newUser(t)
	num := fmt.Sprintf("%011d", time.Now().UnixNano()%100000000000) // unique per run: rows are never deleted
	key := make([]byte, 32)
	_, _ = rand.Read(key) // a fresh key per run keeps fingerprints from colliding with rows of earlier runs
	c, err := secret.New(key)
	must(t, err)
	flow := &kyc.Flow{
		Service: kyc.NewService(stubVendor{kyc.Result{Check: kyc.CheckPassed, ProviderRef: "ref"}}), Tracker: f.tracker,
		Names: postgres.NewUserDirectory(f.pool), Vault: postgres.NewIdentifierVault(f.pool), Cipher: c, Limiter: allowAll{},
	}
	if _, err := flow.SubmitIdentity(f.ctx, a, kyc.NIN, num); err != nil {
		t.Fatal(err)
	}
	if _, err := flow.SubmitIdentity(f.ctx, b, kyc.NIN, num); !errors.Is(err, kyc.ErrIdentifierInUse) {
		t.Fatalf("err = %v", err)
	}
	if p, err := f.profiles.Get(f.ctx, b); err == nil && p.Identity == kyc.CheckPassed {
		t.Fatalf("the refused user must not pass identity: %+v", p)
	}
}
