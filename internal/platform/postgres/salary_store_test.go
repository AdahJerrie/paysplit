package postgres_test

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"paysplit/internal/access"
	"paysplit/internal/audit"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/salaryacct"
	"paysplit/internal/secret"
)

// newAcct returns an account with a number no other test has used: the test
// database keeps its rows between tests, and a bank account is unique.
func newAcct() salaryacct.Account {
	return salaryacct.Account{Number: fmt.Sprintf("%010d", rand.Int64N(10_000_000_000)), BankCode: "035", BankName: "Wema Bank", AccountName: "Ada Obi"}
}

func TestSalaryStoreKeepsTheFirstAccountPerUser(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	st := postgres.NewSalaryStore(f.pool)
	wema := newAcct()

	if _, err := st.Get(f.ctx, uid); !errors.Is(err, salaryacct.ErrNotFound) {
		t.Fatalf("nothing stored yet: %v", err)
	}
	got, err := st.Save(f.ctx, uid, wema)
	if err != nil || got != wema {
		t.Fatalf("%+v %v", got, err)
	}
	// A second save (a request that lost a race) gets the stored account back.
	other := newAcct()
	got, err = st.Save(f.ctx, uid, other)
	if err != nil || got != wema {
		t.Fatalf("second save returned %+v %v", got, err)
	}
	if got, err := st.Get(f.ctx, uid); err != nil || got != wema {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestSalaryAccountsTableRefusesWhatItShould(t *testing.T) {
	f := newKYCFixture(t)
	u1, u2 := f.newUser(t), f.newUser(t)
	st := postgres.NewSalaryStore(f.pool)
	wema := newAcct()

	if _, err := st.Save(f.ctx, "00000000-0000-0000-0000-000000000000", wema); err == nil {
		t.Fatal("an account for a user that does not exist was accepted")
	}
	for _, bad := range []string{"123", "12345678901", "70000000AB", ""} {
		a := wema
		a.Number = bad
		if _, err := st.Save(f.ctx, u1, a); err == nil {
			t.Fatalf("number %q was accepted", bad)
		}
	}
	noBank := wema
	noBank.BankCode = ""
	if _, err := st.Save(f.ctx, u1, noBank); err == nil {
		t.Fatal("an empty bank code was accepted")
	}
	if _, err := st.Save(f.ctx, u1, wema); err != nil {
		t.Fatal(err)
	}
	// The same bank account cannot belong to two users.
	if _, err := st.Save(f.ctx, u2, wema); err == nil {
		t.Fatal("one bank account was given to two users")
	}
	for _, stmt := range []string{`DELETE FROM salary_accounts`, `TRUNCATE salary_accounts`} {
		if _, err := f.pool.Exec(f.ctx, stmt); err == nil {
			t.Fatalf("%s was allowed", stmt)
		}
	}
	if got, err := st.Get(f.ctx, u1); err != nil || got != wema {
		t.Fatalf("account lost: %+v %v", got, err)
	}
}

type fixedProvider struct {
	acct  salaryacct.Account
	calls int
}

func (p *fixedProvider) Reserve(context.Context, salaryacct.ReserveRequest) (salaryacct.Account, error) {
	p.calls++
	return p.acct, nil
}

type openGate struct{}

func (openGate) RequireDisbursement(context.Context, identity.Principal, access.Action) error {
	return nil
}

func TestCreateSalaryAccountEndToEndOnPostgres(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	key := make([]byte, 32)
	_, _ = crand.Read(key) // fresh per run: identifier fingerprints must not collide with earlier runs
	c, err := secret.New(key)
	must(t, err)
	vault := postgres.NewIdentifierVault(f.pool)
	wema := newAcct()
	prov := &fixedProvider{acct: wema}
	svc := &salaryacct.Service{
		Gate: openGate{}, Provider: prov, Store: postgres.NewSalaryStore(f.pool), Vault: vault, Cipher: c,
		Customers: postgres.NewUserDirectory(f.pool), Audit: audit.Recorder{Sink: nopSink{}},
	}
	p := identity.Principal{UserID: uid, EmailVerified: true}

	// No verified number on file yet.
	if _, _, err := svc.Create(f.ctx, p); !errors.Is(err, kyc.ErrNoIdentifier) {
		t.Fatalf("without a stored identifier: %v", err)
	}
	enc, err := c.Encrypt("22212345678", kyc.IdentifierContext(uid))
	must(t, err)
	must(t, vault.Save(f.ctx, uid, kyc.BVN, enc, c.Blind(secret.IdentifierIndexContext("bvn"), "22212345678")))

	got, created, err := svc.Create(f.ctx, p)
	if err != nil || !created || got != wema {
		t.Fatalf("%+v %v %v", got, created, err)
	}
	got, created, err = svc.Create(f.ctx, p)
	if err != nil || created || got != wema || prov.calls != 1 {
		t.Fatalf("repeat: %+v created=%v err=%v provider calls=%d", got, created, err, prov.calls)
	}
}

type nopSink struct{}

func (nopSink) Audit(context.Context, identity.AuditEvent) error { return nil }

func TestSavingASalaryAccountOpensTheLedgerAccountsAPayInNeeds(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	st := postgres.NewSalaryStore(f.pool)
	count := func() int {
		var n int
		must(t, f.pool.QueryRow(f.ctx,
			`SELECT count(*) FROM ledger_accounts WHERE user_id = $1 AND kind IN ('salary', 'in_flight')`, uid).Scan(&n))
		return n
	}
	if count() != 0 {
		t.Fatal("a new user must not have ledger accounts yet")
	}
	// A rejected save (bad number) must not leave half of the work behind.
	bad := newAcct()
	bad.Number = "123"
	if _, err := st.Save(f.ctx, uid, bad); err == nil {
		t.Fatal("a bad number was accepted")
	}
	if count() != 0 {
		t.Fatal("a failed save left ledger accounts behind")
	}
	a := newAcct()
	if _, err := st.Save(f.ctx, uid, a); err != nil {
		t.Fatal(err)
	}
	if count() != 2 {
		t.Fatalf("want a salary and an in-flight account, have %d", count())
	}
	// Saving again, even with another account, changes nothing and adds nothing.
	if got, err := st.Save(f.ctx, uid, newAcct()); err != nil || got != a || count() != 2 {
		t.Fatalf("%+v %v accounts=%d", got, err, count())
	}
}

func TestSalaryStoreRecordsTheProviderAndTheDatabaseKnowsOnlyRealOnes(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	st := postgres.NewSalaryStore(f.pool).ForProvider("hepaid")
	if _, err := st.Save(f.ctx, uid, newAcct()); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := f.pool.QueryRow(f.ctx, `SELECT provider FROM salary_accounts WHERE user_id = $1`, uid).Scan(&got); err != nil || got != "hepaid" {
		t.Fatalf("provider = %q, %v", got, err)
	}
	// The default store says hepaid.
	u2 := f.newUser(t)
	if _, err := postgres.NewSalaryStore(f.pool).Save(f.ctx, u2, newAcct()); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT provider FROM salary_accounts WHERE user_id = $1`, u2).Scan(&got); err != nil || got != "hepaid" {
		t.Fatalf("default provider = %q, %v", got, err)
	}
	// An unknown provider is refused by the database itself.
	u3 := f.newUser(t)
	if _, err := postgres.NewSalaryStore(f.pool).ForProvider("carrier-pigeon").Save(f.ctx, u3, newAcct()); err == nil {
		t.Fatal("an unknown provider was accepted")
	}
}

func TestInboxAcceptsHepaidEventsAndKeepsProvidersApart(t *testing.T) {
	f := newKYCFixture(t)
	id := "evt_" + fmt.Sprint(rand.Int64())
	// "monnify" stays valid in the database for rows written before it was retired.
	for _, p := range []string{"hepaid", "monnify"} {
		if _, err := f.pool.Exec(f.ctx,
			`INSERT INTO webhook_inbox (provider, event_id, event_type, payload) VALUES ($1, $2, 'ping', '{}')`, p, id); err != nil {
			t.Fatalf("%s: the same event id under another provider must be accepted: %v", p, err)
		}
	}
	// The same event twice from one provider is the idempotency key doing its job.
	if _, err := f.pool.Exec(f.ctx,
		`INSERT INTO webhook_inbox (provider, event_id, event_type, payload) VALUES ('hepaid', $1, 'ping', '{}')`, id); err == nil {
		t.Fatal("a repeated hepaid event id was accepted")
	}
	if _, err := f.pool.Exec(f.ctx,
		`INSERT INTO webhook_inbox (provider, event_id, event_type, payload) VALUES ('stripe', $1, 'ping', '{}')`, id); err == nil {
		t.Fatal("an unknown provider was accepted")
	}
}
