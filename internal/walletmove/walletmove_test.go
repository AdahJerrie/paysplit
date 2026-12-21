package walletmove_test

import (
	"context"
	"errors"
	"testing"

	"paysplit/internal/access"
	"paysplit/internal/audit"
	"paysplit/internal/identity"
	"paysplit/internal/money"
	"paysplit/internal/walletmove"
)

const (
	wallet = "0b2c1f10-7d0a-4a52-9a0e-6f3d6a1c9e11"
	key    = "move-2026-12-21-a"
)

var user = identity.Principal{UserID: "u1", EmailVerified: true}

type guard struct {
	gateErr error
	gated   []access.Action
	owns    int // calls to Owns: a wallet that was not the user's
}

func (g *guard) RequireDisbursement(_ context.Context, _ identity.Principal, a access.Action) error {
	g.gated = append(g.gated, a)
	return g.gateErr
}

func (g *guard) Owns(_ context.Context, _ identity.Principal, resource, owner string) error {
	g.owns++
	if resource != "wallet" || owner != "" {
		panic("the service must ask for a wallet with no owner")
	}
	return access.ErrNotFound
}

type store struct {
	calls              int
	gotUser, gotWallet string
	gotKey             string
	gotAmount          money.Kobo
	res                walletmove.Result
	err                error
}

func (s *store) Move(_ context.Context, u, w, k string, a money.Kobo) (walletmove.Result, error) {
	s.calls++
	s.gotUser, s.gotWallet, s.gotKey, s.gotAmount = u, w, k, a
	return s.res, s.err
}

type sink struct{ events []identity.AuditEvent }

func (k *sink) Audit(_ context.Context, e identity.AuditEvent) error {
	k.events = append(k.events, e)
	return nil
}

func rig() (*walletmove.Service, *guard, *store, *sink) {
	g, st, sk := &guard{}, &store{res: walletmove.Result{ID: "m1", WalletID: wallet, Amount: 5_000_00, Status: walletmove.StatusSuccessful}}, &sink{}
	return &walletmove.Service{Guard: g, Store: st, Audit: audit.Recorder{Sink: sk}}, g, st, sk
}

func TestMoveRunsThroughTheGateThenTheStoreAndIsAudited(t *testing.T) {
	s, g, st, sk := rig()
	res, err := s.Move(context.Background(), user, wallet, key, 5_000_00)
	if err != nil || res.ID != "m1" || res.Replayed {
		t.Fatalf("%+v %v", res, err)
	}
	if len(g.gated) != 1 || g.gated[0] != access.WalletToSalary {
		t.Fatalf("gate %v", g.gated)
	}
	if st.calls != 1 || st.gotUser != "u1" || st.gotWallet != wallet || st.gotKey != key || st.gotAmount != 5_000_00 {
		t.Fatalf("store %+v", st)
	}
	if len(sk.events) != 1 || sk.events[0].Action != string(audit.WalletToSalary) || sk.events[0].ActorID != "u1" {
		t.Fatalf("audit %+v", sk.events)
	}
}

// A retry is answered from the first request and is not a second event.
func TestAReplayIsNotAuditedAgain(t *testing.T) {
	s, _, st, sk := rig()
	st.res.Replayed = true
	res, err := s.Move(context.Background(), user, wallet, key, 5_000_00)
	if err != nil || !res.Replayed || len(sk.events) != 0 {
		t.Fatalf("%+v %v audit %d", res, err, len(sk.events))
	}
}

func TestMoveRefusals(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name   string
		setup  func(*guard, *store)
		wallet string
		key    string
		amount money.Kobo
		want   error
		field  string // a validation error naming this field, when set
		owns   int
	}{
		{"not approved", func(g *guard, _ *store) { g.gateErr = &access.KYCRequiredError{Action: access.WalletToSalary} }, wallet, key, 100, &access.KYCRequiredError{}, "", 0},
		{"zero amount", func(*guard, *store) {}, wallet, key, 0, nil, "amount_kobo", 0},
		{"negative amount", func(*guard, *store) {}, wallet, key, -5, nil, "amount_kobo", 0},
		{"no key", func(*guard, *store) {}, wallet, "", 100, nil, "idempotency_key", 0},
		{"short key", func(*guard, *store) {}, wallet, "abc", 100, nil, "idempotency_key", 0},
		{"key with a space", func(*guard, *store) {}, wallet, "move 2026 12 21", 100, nil, "idempotency_key", 0},
		{"key too long", func(*guard, *store) {}, wallet, string(make([]byte, 65)), 100, nil, "idempotency_key", 0},
		{"wallet id is not a uuid", func(*guard, *store) {}, "../../etc", key, 100, access.ErrNotFound, "", 1},
		{"wallet is not the user's", func(_ *guard, st *store) { st.err = walletmove.ErrWalletNotFound }, wallet, key, 100, access.ErrNotFound, "", 1},
		{"wallet holds less", func(_ *guard, st *store) { st.err = walletmove.ErrInsufficientFunds }, wallet, key, 100, walletmove.ErrInsufficientFunds, "", 0},
		{"key used for another move", func(_ *guard, st *store) { st.err = walletmove.ErrKeyReused }, wallet, key, 100, walletmove.ErrKeyReused, "", 0},
		{"no salary account", func(_ *guard, st *store) { st.err = walletmove.ErrNoSalaryAccount }, wallet, key, 100, walletmove.ErrNoSalaryAccount, "", 0},
		{"store error passes through", func(_ *guard, st *store) { st.err = boom }, wallet, key, 100, boom, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, g, st, sk := rig()
			tc.setup(g, st)
			_, err := s.Move(context.Background(), user, tc.wallet, tc.key, tc.amount)
			var val *identity.ValidationError
			var kycE *access.KYCRequiredError
			switch {
			case tc.field != "":
				if !errors.As(err, &val) || val.Fields[tc.field] == "" {
					t.Fatalf("want a validation error on %s, got %v", tc.field, err)
				}
			case errors.As(tc.want, &kycE):
				if !errors.As(err, &kycE) {
					t.Fatalf("got %v", err)
				}
			case !errors.Is(err, tc.want):
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if g.owns != tc.owns {
				t.Fatalf("ownership asked %d times, want %d", g.owns, tc.owns)
			}
			if len(sk.events) != 0 {
				t.Fatalf("a refused move must not be audited as a move: %+v", sk.events)
			}
			// Nothing validated or gated reaches the store.
			if (tc.field != "" || tc.want == nil || errors.As(tc.want, &kycE) || tc.wallet != wallet) && st.calls != 0 {
				t.Fatalf("store reached %d times", st.calls)
			}
		})
	}
}

// The gate runs before anything else, so an unapproved user learns nothing
// about their input or their wallets.
func TestTheGateComesFirst(t *testing.T) {
	s, g, st, _ := rig()
	g.gateErr = &access.KYCRequiredError{Action: access.WalletToSalary}
	_, err := s.Move(context.Background(), user, "not-a-uuid", "", -1)
	var kycE *access.KYCRequiredError
	if !errors.As(err, &kycE) || st.calls != 0 || g.owns != 0 {
		t.Fatalf("%v store %d owns %d", err, st.calls, g.owns)
	}
}

func TestAnAuditFailureDoesNotUndoTheMove(t *testing.T) {
	s, _, _, _ := rig()
	s.Audit = audit.Recorder{Sink: failingSink{}}
	var told audit.Action
	s.AuditFailed = func(a audit.Action, _ error) { told = a }
	res, err := s.Move(context.Background(), user, wallet, key, 5_000_00)
	if err != nil || res.ID != "m1" || told != audit.WalletToSalary {
		t.Fatalf("%+v %v told %q", res, err, told)
	}
}

type failingSink struct{}

func (failingSink) Audit(context.Context, identity.AuditEvent) error { return errors.New("log down") }
