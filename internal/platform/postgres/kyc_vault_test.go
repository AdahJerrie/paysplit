package postgres_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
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
	key[0] = 7
	c, err := secret.New(key)
	must(t, err)
	enc, err := c.Encrypt("22212345678", kyc.IdentifierContext(uid))
	must(t, err)
	must(t, vault.Save(f.ctx, uid, kyc.BVN, enc))

	typ, got, err := vault.Load(f.ctx, uid)
	if err != nil || typ != kyc.BVN || got != enc || strings.Contains(got, "22212345678") {
		t.Fatalf("loaded %q %q %v", typ, got, err)
	}
	// A later pass replaces the value.
	enc2, _ := c.Encrypt("22299999999", kyc.IdentifierContext(uid))
	must(t, vault.Save(f.ctx, uid, kyc.BVN, enc2))
	if _, got, _ := vault.Load(f.ctx, uid); got != enc2 {
		t.Fatal("the new value did not replace the old one")
	}
}

func TestIdentifierTableRefusesWhatItShould(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	vault := postgres.NewIdentifierVault(f.pool)
	if err := vault.Save(f.ctx, "00000000-0000-0000-0000-000000000000", kyc.BVN, "v1:abc"); err == nil {
		t.Fatal("a row for a user that does not exist was accepted")
	}
	if err := vault.Save(f.ctx, uid, kyc.BVN, "22212345678"); err == nil {
		t.Fatal("a plain-text identifier was accepted")
	}
	if err := vault.Save(f.ctx, uid, kyc.IDType("passport"), "v1:abc"); err == nil {
		t.Fatal("an unknown identifier type was accepted")
	}
	must(t, vault.Save(f.ctx, uid, kyc.BVN, "v1:abc"))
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
	key[0] = 9
	c, err := secret.New(key)
	must(t, err)
	vault := postgres.NewIdentifierVault(f.pool)
	flow := &kyc.Flow{
		Service: kyc.NewService(stubVendor{kyc.Result{Check: kyc.CheckPassed, ProviderRef: "ref_x"}}), Tracker: f.tracker,
		Names: postgres.NewUserDirectory(f.pool), Vault: vault, Cipher: c, Limiter: allowAll{},
	}
	sub, err := flow.SubmitIdentity(f.ctx, uid, "22212345678")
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
	if _, err := flow.SubmitIdentity(f.ctx, uid, "22299999999"); !errors.Is(err, kyc.ErrAlreadyVerified) {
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
