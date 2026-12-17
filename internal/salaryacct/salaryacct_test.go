package salaryacct_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"paysplit/internal/access"
	"paysplit/internal/audit"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/salaryacct"
	"paysplit/internal/secret"
)

const (
	uid = "11111111-1111-1111-1111-111111111111"
	bvn = "22212345678"
)

var acct = salaryacct.Account{Number: "6254727989", BankCode: "50515", BankName: "Moniepoint Microfinance Bank", AccountName: "Ada Obi"}

type gate struct {
	err  error
	seen access.Action
}

func (g *gate) RequireDisbursement(_ context.Context, _ identity.Principal, a access.Action) error {
	g.seen = a
	return g.err
}

type provider struct {
	res   salaryacct.Account
	err   error
	calls int
	got   salaryacct.ReserveRequest
}

func (p *provider) Reserve(_ context.Context, r salaryacct.ReserveRequest) (salaryacct.Account, error) {
	p.calls++
	p.got = r
	return p.res, p.err
}

type store struct {
	rows   map[string]salaryacct.Account
	getErr error
	saves  int
	// raceWith, if set, is what another request stored first.
	raceWith *salaryacct.Account
}

func (s *store) Get(_ context.Context, id string) (salaryacct.Account, error) {
	if s.getErr != nil {
		return salaryacct.Account{}, s.getErr
	}
	if a, ok := s.rows[id]; ok {
		return a, nil
	}
	return salaryacct.Account{}, salaryacct.ErrNotFound
}
func (s *store) Save(_ context.Context, id string, a salaryacct.Account) (salaryacct.Account, error) {
	s.saves++
	if s.raceWith != nil {
		s.rows[id] = *s.raceWith
	}
	if old, ok := s.rows[id]; ok {
		return old, nil
	}
	s.rows[id] = a
	return a, nil
}

type vault struct {
	enc string
	err error
	typ kyc.IDType // zero means a BVN
}

func (v vault) Load(context.Context, string) (kyc.IDType, string, error) {
	if v.typ == "" {
		return kyc.BVN, v.enc, v.err
	}
	return v.typ, v.enc, v.err
}

type customers struct{}

func (customers) Customer(context.Context, string) (salaryacct.Customer, error) {
	return salaryacct.Customer{FirstName: "Ada", LastName: "Obi", Email: "ada@example.com"}, nil
}

type sink struct{ events []identity.AuditEvent }

func (s *sink) Audit(_ context.Context, e identity.AuditEvent) error {
	s.events = append(s.events, e)
	return nil
}

type rig struct {
	svc *salaryacct.Service
	g   *gate
	p   *provider
	st  *store
	au  *sink
	c   *secret.Cipher
}

func newRig(t *testing.T) *rig {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 3)
	}
	c, err := secret.New(key)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := c.Encrypt(bvn, kyc.IdentifierContext(uid))
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{g: &gate{}, p: &provider{res: acct}, st: &store{rows: map[string]salaryacct.Account{}}, au: &sink{}, c: c}
	r.svc = &salaryacct.Service{Gate: r.g, Provider: r.p, Store: r.st, Vault: vault{enc: enc}, Cipher: c,
		Customers: customers{}, Audit: audit.Recorder{Sink: r.au}}
	return r
}

var user = identity.Principal{UserID: uid, EmailVerified: true}

func TestCreateReservesAnAccountForTheSessionUserAndStoresIt(t *testing.T) {
	r := newRig(t)
	got, created, err := r.svc.Create(context.Background(), user)
	if err != nil || !created || got != acct {
		t.Fatalf("%+v created=%v err=%v", got, created, err)
	}
	if r.g.seen != access.CreateSalaryAcct {
		t.Fatalf("gate checked %q", r.g.seen)
	}
	q := r.p.got
	// The reference is the user id, so a pay-in webhook can find the user.
	if q.Reference != uid || q.BVN != bvn || q.CustomerEmail != "ada@example.com" || q.CustomerName != "Ada Obi" || q.AccountName != "Ada Obi" {
		t.Fatalf("request %+v", q)
	}
	if r.st.rows[uid] != acct {
		t.Fatal("account not stored")
	}
}

func TestAUserWhoAlreadyHasAnAccountGetsItWithoutCallingTheProvider(t *testing.T) {
	r := newRig(t)
	r.st.rows[uid] = acct
	got, created, err := r.svc.Create(context.Background(), user)
	if err != nil || created || got != acct || r.p.calls != 0 || r.st.saves != 0 {
		t.Fatalf("%+v created=%v err=%v calls=%d saves=%d", got, created, err, r.p.calls, r.st.saves)
	}
	if len(r.au.events) != 0 {
		t.Fatal("an audit event was written for a read")
	}
}

func TestTheGateStopsEverythingElse(t *testing.T) {
	for _, gateErr := range []error{
		identity.ErrUnauthenticated, identity.ErrEmailNotVerified,
		&access.KYCRequiredError{Action: access.CreateSalaryAcct, Status: kyc.InProgress},
		errors.New("read kyc status: db down"),
	} {
		r := newRig(t)
		r.g.err = gateErr
		if _, _, err := r.svc.Create(context.Background(), user); !errors.Is(err, gateErr) && err != gateErr {
			t.Fatalf("got %v, want %v", err, gateErr)
		}
		if r.p.calls != 0 || r.st.saves != 0 {
			t.Fatalf("work was done after the gate refused: %v", gateErr)
		}
	}
}

func TestProviderFailuresSaveNothingAndAreReportedAsTheyAre(t *testing.T) {
	for _, perr := range []error{salaryacct.ErrRejected, salaryacct.ErrUnavailable} {
		r := newRig(t)
		r.p.err = perr
		_, _, err := r.svc.Create(context.Background(), user)
		if !errors.Is(err, perr) {
			t.Fatalf("got %v, want %v", err, perr)
		}
		if r.st.saves != 0 || len(r.st.rows) != 0 || len(r.au.events) != 0 {
			t.Fatalf("state changed after %v", perr)
		}
	}
}

func TestNoStoredIdentifierMeansNoProviderCall(t *testing.T) {
	r := newRig(t)
	r.svc.Vault = vault{err: kyc.ErrNoIdentifier}
	if _, _, err := r.svc.Create(context.Background(), user); !errors.Is(err, kyc.ErrNoIdentifier) {
		t.Fatalf("got %v", err)
	}
	if r.p.calls != 0 {
		t.Fatal("the provider was called without a number")
	}
}

func TestTheStoredNumberIsBoundToTheUser(t *testing.T) {
	r := newRig(t)
	// An envelope made for another user must not open for this one.
	enc, err := r.c.Encrypt(bvn, kyc.IdentifierContext("22222222-2222-2222-2222-222222222222"))
	if err != nil {
		t.Fatal(err)
	}
	r.svc.Vault = vault{enc: enc}
	_, _, err = r.svc.Create(context.Background(), user)
	if err == nil || r.p.calls != 0 {
		t.Fatalf("err=%v calls=%d", err, r.p.calls)
	}
	if strings.Contains(err.Error(), bvn) {
		t.Fatalf("the error holds the number: %v", err)
	}
}

func TestTwoRequestsThatRaceBothGetTheStoredAccount(t *testing.T) {
	r := newRig(t)
	other := salaryacct.Account{Number: "0123456789", BankCode: "035", BankName: "Wema Bank", AccountName: "Ada Obi"}
	r.st.raceWith = &other
	got, created, err := r.svc.Create(context.Background(), user)
	if err != nil || got != other || created {
		t.Fatalf("%+v created=%v err=%v", got, created, err)
	}
	if len(r.au.events) != 0 {
		t.Fatal("the loser of the race wrote a creation event")
	}
}

func TestCreationIsAuditedWithoutPersonalData(t *testing.T) {
	r := newRig(t)
	if _, _, err := r.svc.Create(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	if len(r.au.events) != 1 || r.au.events[0].Action != "salary_account_created" || r.au.events[0].ActorID != uid {
		t.Fatalf("events %+v", r.au.events)
	}
	for _, v := range r.au.events[0].Metadata {
		if s, _ := v.(string); strings.Contains(s, acct.Number) || strings.Contains(s, bvn) {
			t.Fatalf("metadata leaks: %v", r.au.events[0].Metadata)
		}
	}
}

func TestAnAuditFailureDoesNotUndoTheAccount(t *testing.T) {
	r := newRig(t)
	r.svc.Audit = audit.Recorder{Sink: failingSink{}}
	var told bool
	r.svc.AuditFailed = func(audit.Action, error) { told = true }
	got, created, err := r.svc.Create(context.Background(), user)
	if err != nil || !created || got != acct || !told {
		t.Fatalf("%+v %v %v told=%v", got, created, err, told)
	}
}

type failingSink struct{}

func (failingSink) Audit(context.Context, identity.AuditEvent) error { return errors.New("audit down") }

func TestGetReturnsOnlyTheCallersAccount(t *testing.T) {
	r := newRig(t)
	r.st.rows["someone-else"] = salaryacct.Account{Number: "0000000001", BankCode: "035"}
	if _, err := r.svc.Get(context.Background(), user); !errors.Is(err, salaryacct.ErrNotFound) {
		t.Fatalf("got %v", err)
	}
	r.st.rows[uid] = acct
	if got, err := r.svc.Get(context.Background(), user); err != nil || got != acct {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := r.svc.Get(context.Background(), identity.Principal{}); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("anonymous got %v", err)
	}
}

func TestAVerifiedNINIsSentAsANINNeverAsABVN(t *testing.T) {
	r := newRig(t)
	r.svc.Vault = vault{enc: r.svc.Vault.(vault).enc, typ: kyc.NIN}
	if _, _, err := r.svc.Create(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	if q := r.p.got; q.NIN != bvn || q.BVN != "" {
		t.Fatalf("a NIN must go in the NIN field only: %+v", q)
	}
}
