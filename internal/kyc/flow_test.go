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
	saved map[string]string
	err   error
}

func (v *vault) Save(_ context.Context, id string, _ kyc.IDType, enc string) error {
	if v.err != nil {
		return v.err
	}
	v.saved[id] = enc
	return nil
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
	sub, err := r.f.SubmitIdentity(context.Background(), "u1", bvn)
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
		sub, err := r.f.SubmitIdentity(context.Background(), "u1", bvn)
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
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", bvn); !errors.Is(err, kyc.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if len(r.prof.p) != 0 || len(r.v.saved) != 0 || len(r.rec.acts) != 0 {
		t.Fatal("state changed on an outage")
	}
}

func TestBadNumbersNeverReachTheVendor(t *testing.T) {
	for _, n := range []string{"", "123", "2221234567a", "222123456789"} {
		r := newRig(t)
		if _, err := r.f.SubmitIdentity(context.Background(), "u1", n); !errors.Is(err, kyc.ErrInvalidInput) || r.prov.calls != 0 {
			t.Errorf("%q: %v calls %d", n, err, r.prov.calls)
		}
	}
}

func TestAnAlreadyVerifiedUserCannotSwapTheNumber(t *testing.T) {
	r := newRig(t)
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", bvn); err != nil {
		t.Fatal(err)
	}
	first := r.v.saved["u1"]
	r.prov.calls = 0
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", "22299999999"); !errors.Is(err, kyc.ErrAlreadyVerified) {
		t.Fatalf("err = %v", err)
	}
	if r.prov.calls != 0 || r.v.saved["u1"] != first {
		t.Fatal("the vendor was called or the stored number changed")
	}
}

func TestRateLimitStopsBeforeTheVendor(t *testing.T) {
	r := newRig(t)
	r.lim.allow = false
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", bvn); !errors.Is(err, kyc.ErrRateLimited) || r.prov.calls != 0 {
		t.Fatalf("err %v calls %d", err, r.prov.calls)
	}
	if len(r.lim.keys) != 1 || r.lim.keys[0] != "kyc:u1" {
		t.Fatalf("keys %v", r.lim.keys)
	}
}

func TestIfStoringFailsNothingIsRecordedAsPassed(t *testing.T) {
	r := newRig(t)
	r.v.err = errors.New("db down")
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", bvn); err == nil {
		t.Fatal("want an error")
	}
	if p := r.prof.p["u1"]; p.Identity == kyc.CheckPassed {
		t.Fatal("the step was recorded as passed although the number was not stored")
	}
}

func TestAuditMetadataHasNoIdentifier(t *testing.T) {
	r := newRig(t)
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", bvn); err != nil {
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
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", bvn); err != nil {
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
