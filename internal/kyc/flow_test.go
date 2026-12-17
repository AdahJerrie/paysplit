package kyc_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"paysplit/internal/audit"
	"paysplit/internal/kyc"
	"paysplit/internal/secret"
)

type provider struct {
	res   kyc.Result
	err   error
	calls int
	got   kyc.Request
}

func (p *provider) StartKYC(_ context.Context, r kyc.Request) (kyc.Result, error) {
	p.calls++
	p.got = r
	return p.res, p.err
}
func (p *provider) GetStatus(context.Context, string, kyc.Step) (kyc.Result, error) {
	return kyc.Result{}, nil
}
func (p *provider) HandleWebhook(context.Context, http.Header, []byte) (kyc.Event, error) {
	return kyc.Event{}, nil
}

// memProfiles is an in-memory kyc.Profiles.
type memProfiles struct {
	p    map[string]kyc.Profile
	fail error
}

func (m *memProfiles) Get(_ context.Context, id string) (kyc.Profile, error) {
	if m.fail != nil {
		return kyc.Profile{}, m.fail
	}
	p, ok := m.p[id]
	if !ok {
		return kyc.Profile{}, kyc.ErrNoProfile
	}
	return p, nil
}
func (m *memProfiles) Update(_ context.Context, id string, fn func(kyc.Profile) kyc.Profile) (kyc.Profile, kyc.Profile, error) {
	before := m.p[id]
	after := fn(before)
	after.UserID = id
	m.p[id] = after
	return before, after, nil
}

type names struct{ first, last string }

func (n names) Names(context.Context, string) (string, string, error) { return n.first, n.last, nil }

type vault struct {
	saved  map[string]string
	types  map[string]kyc.IDType
	owner  map[string]string // type|hash -> user
	err    error
	raceTo string // when set, Taken says no but Save loses the race to this user
}

func (v *vault) Save(_ context.Context, id string, t kyc.IDType, enc, hash string) error {
	if v.err != nil {
		return v.err
	}
	key := string(t) + "|" + hash
	if o, ok := v.owner[key]; (ok && o != id) || v.raceTo != "" {
		return kyc.ErrIdentifierInUse
	}
	if v.owner == nil {
		v.owner, v.types = map[string]string{}, map[string]kyc.IDType{}
	}
	v.saved[id], v.owner[key], v.types[id] = enc, id, t
	return nil
}

func (v *vault) Taken(_ context.Context, id string, t kyc.IDType, hash string) (bool, error) {
	o, ok := v.owner[string(t)+"|"+hash]
	return ok && o != id, nil
}

type limiter struct {
	allow bool
	keys  []string
}

func (l *limiter) Allow(_ context.Context, key string, _ int, _ time.Duration) (bool, error) {
	l.keys = append(l.keys, key)
	return l.allow, nil
}

type recorder struct {
	events []audit.Meta
	acts   []audit.Action
}

func (r *recorder) Record(_ context.Context, _ string, a audit.Action, m audit.Meta) error {
	r.acts = append(r.acts, a)
	r.events = append(r.events, m)
	return nil
}

type rig struct {
	f    *kyc.Flow
	prov *provider
	prof *memProfiles
	v    *vault
	lim  *limiter
	rec  *recorder
	c    *secret.Cipher
}

const bvn = "22212345678"

func newRig(t *testing.T) *rig {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	c, err := secret.New(key)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{prov: &provider{res: kyc.Result{Check: kyc.CheckPassed, ProviderRef: "ref_1"}},
		prof: &memProfiles{p: map[string]kyc.Profile{}}, v: &vault{saved: map[string]string{}},
		lim: &limiter{allow: true}, rec: &recorder{}, c: c}
	r.f = &kyc.Flow{Service: kyc.NewService(r.prov), Tracker: &kyc.Tracker{Profiles: r.prof}, Names: names{"Ada", "Obi"},
		Vault: r.v, Cipher: c, Limiter: r.lim, Audit: r.rec}
	return r
}

func TestAPassStoresTheNumberEncryptedAndRecordsTheStep(t *testing.T) {
	r := newRig(t)
	sub, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Status != kyc.InProgress || sub.Check != kyc.CheckPassed {
		t.Fatalf("%+v", sub)
	}
	enc := r.v.saved["u1"]
	if enc == "" || strings.Contains(enc, bvn) {
		t.Fatalf("stored value %q", enc)
	}
	if got, err := r.c.Decrypt(enc, kyc.IdentifierContext("u1")); err != nil || got != bvn {
		t.Fatalf("decrypt: %q %v", got, err)
	}
	if _, err := r.c.Decrypt(enc, kyc.IdentifierContext("u2")); err == nil {
		t.Fatal("the value opened under another user's context")
	}
	if p := r.prof.p["u1"]; p.Identity != kyc.CheckPassed || p.IdentityRef != "ref_1" {
		t.Fatalf("profile %+v", p)
	}
	if r.prov.got.FirstName != "Ada" || r.prov.got.LastName != "Obi" || r.prov.got.IDType != kyc.BVN {
		t.Fatalf("vendor request %+v", r.prov.got)
	}
}

func TestOnlyAPassIsStored(t *testing.T) {
	for _, c := range []kyc.Check{kyc.CheckFailed, kyc.CheckNotFound, kyc.CheckPending} {
		r := newRig(t)
		r.prov.res = kyc.Result{Check: c}
		sub, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn)
		if err != nil || len(r.v.saved) != 0 || sub.Check != c {
			t.Fatalf("%s: stored %v, %+v, %v", c, r.v.saved, sub, err)
		}
		if sub.Status == kyc.Approved || sub.Status == kyc.InProgress {
			t.Fatalf("%s gave %s", c, sub.Status)
		}
	}
}

func TestAnOutageChangesNothing(t *testing.T) {
	r := newRig(t)
	r.prov.err = kyc.ErrUnavailable
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); !errors.Is(err, kyc.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if len(r.prof.p) != 0 || len(r.v.saved) != 0 || len(r.rec.acts) != 0 {
		t.Fatal("state changed on an outage")
	}
}

func TestBadNumbersNeverReachTheVendor(t *testing.T) {
	for _, n := range []string{"", "123", "2221234567a", "222123456789"} {
		r := newRig(t)
		if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, n); !errors.Is(err, kyc.ErrInvalidInput) || r.prov.calls != 0 {
			t.Errorf("%q: %v calls %d", n, err, r.prov.calls)
		}
	}
}

func TestAnAlreadyVerifiedUserCannotSwapTheNumber(t *testing.T) {
	r := newRig(t)
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
	first := r.v.saved["u1"]
	r.prov.calls = 0
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, "22299999999"); !errors.Is(err, kyc.ErrAlreadyVerified) {
		t.Fatalf("err = %v", err)
	}
	if r.prov.calls != 0 || r.v.saved["u1"] != first {
		t.Fatal("the vendor was called or the stored number changed")
	}
}

func TestRateLimitStopsBeforeTheVendor(t *testing.T) {
	r := newRig(t)
	r.lim.allow = false
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); !errors.Is(err, kyc.ErrRateLimited) || r.prov.calls != 0 {
		t.Fatalf("err %v calls %d", err, r.prov.calls)
	}
	if len(r.lim.keys) != 1 || r.lim.keys[0] != "kyc:u1" {
		t.Fatalf("keys %v", r.lim.keys)
	}
}

func TestIfStoringFailsNothingIsRecordedAsPassed(t *testing.T) {
	r := newRig(t)
	r.v.err = errors.New("db down")
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err == nil {
		t.Fatal("want an error")
	}
	if p := r.prof.p["u1"]; p.Identity == kyc.CheckPassed {
		t.Fatal("the step was recorded as passed although the number was not stored")
	}
}

func TestAuditMetadataHasNoIdentifier(t *testing.T) {
	r := newRig(t)
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
	if len(r.rec.acts) != 1 || r.rec.acts[0] != audit.KYCResultRecorded {
		t.Fatalf("acts %v", r.rec.acts)
	}
	for _, v := range r.rec.events[0] {
		if s, _ := v.(string); strings.Contains(s, bvn) {
			t.Fatal("the number is in the audit metadata")
		}
	}
}

func TestSandboxApprovalAloneNeverApproves(t *testing.T) {
	r := newRig(t)
	st, err := r.f.SandboxApproveLiveness(context.Background(), "u1")
	if err != nil || st == kyc.Approved {
		t.Fatalf("liveness alone gave %q %v", st, err)
	}
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
	if p, _ := r.f.Profile(context.Background(), "u1"); p.Status != kyc.Approved {
		t.Fatalf("with both steps: %q", p.Status)
	}
	var found bool
	for _, a := range r.rec.acts {
		found = found || a == audit.KYCSandboxApproved
	}
	if !found {
		t.Fatal("the sandbox approval was not audited")
	}
}

func TestProfileOfAnUnstartedUser(t *testing.T) {
	r := newRig(t)
	p, err := r.f.Profile(context.Background(), "u9")
	if err != nil || p.Status != kyc.NotStarted || p.Identity != kyc.CheckNotRun {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestANumberHeldByAnotherAccountIsRefusedAfterTheVendorPasses(t *testing.T) {
	r := newRig(t)
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
	r.prov.calls = 0
	_, err := r.f.SubmitIdentity(context.Background(), "u2", kyc.BVN, bvn)
	if !errors.Is(err, kyc.ErrIdentifierInUse) {
		t.Fatalf("err = %v", err)
	}
	if r.prov.calls != 1 {
		t.Fatalf("the vendor must be asked first (names must match), calls = %d", r.prov.calls)
	}
	if _, ok := r.v.saved["u2"]; ok {
		t.Fatal("a refused number was stored")
	}
	if p, _ := r.prof.Get(context.Background(), "u2"); p.Identity == kyc.CheckPassed {
		t.Fatalf("a refused number must not pass the step: %+v", p)
	}
	last := r.rec.events[len(r.rec.events)-1]
	if last["check"] != "duplicate" {
		t.Fatalf("the attempt must be audited: %v", last)
	}
	for _, e := range r.rec.events {
		for _, v := range e {
			if s, ok := v.(string); ok && strings.Contains(s, bvn) {
				t.Fatalf("the number reached the audit log: %v", e)
			}
		}
	}
}

func TestAWrongPersonCannotLearnWhichNumbersAreTaken(t *testing.T) {
	r := newRig(t)
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
	// The vendor says the names do not match this number: the answer is the
	// normal "failed", exactly as for a number nobody holds.
	r.prov.res = kyc.Result{Check: kyc.CheckFailed}
	sub, err := r.f.SubmitIdentity(context.Background(), "u2", kyc.BVN, bvn)
	if err != nil || sub.Check != kyc.CheckFailed {
		t.Fatalf("%+v %v", sub, err)
	}
}

func TestTwoRequestsRacingForOneNumberCannotBothWin(t *testing.T) {
	r := newRig(t)
	r.v.raceTo = "u9" // Taken says free, then the database index says no
	if _, err := r.f.SubmitIdentity(context.Background(), "u2", kyc.BVN, bvn); !errors.Is(err, kyc.ErrIdentifierInUse) {
		t.Fatalf("err = %v", err)
	}
	if p, _ := r.prof.Get(context.Background(), "u2"); p.Identity == kyc.CheckPassed {
		t.Fatal("the step passed although the number was not stored")
	}
}

func TestANINIsCheckedAndStoredAsANIN(t *testing.T) {
	r := newRig(t)
	sub, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.NIN, bvn)
	if err != nil || sub.Check != kyc.CheckPassed {
		t.Fatalf("%+v %v", sub, err)
	}
	if r.prov.got.IDType != kyc.NIN || r.v.types["u1"] != kyc.NIN {
		t.Fatalf("vendor saw %q, vault saved %q", r.prov.got.IDType, r.v.types["u1"])
	}
	// The same digits as a BVN are a different identity.
	if _, err := r.f.SubmitIdentity(context.Background(), "u2", kyc.BVN, bvn); err != nil {
		t.Fatalf("a BVN equal in digits to someone's NIN is not a duplicate: %v", err)
	}
	if _, err := r.f.SubmitIdentity(context.Background(), "u3", kyc.IDType("passport"), bvn); !errors.Is(err, kyc.ErrInvalidInput) {
		t.Fatalf("unknown type: %v", err)
	}
}
