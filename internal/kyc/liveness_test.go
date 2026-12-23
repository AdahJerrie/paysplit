package kyc_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"paysplit/internal/kyc"
)

// Load makes the shared vault fake an Identifiers.
func (v *vault) Load(_ context.Context, id string) (kyc.IDType, string, error) {
	enc, ok := v.saved[id]
	if !ok {
		return "", "", kyc.ErrNoIdentifier
	}
	return v.types[id], enc, nil
}

type liveProv struct {
	start    kyc.LivenessSession
	startErr error
	state    kyc.LivenessState
	stateErr error
	fm       kyc.FaceMatchResult
	fmErr    error

	startCalls, stateCalls, fmCalls int
	gotRef, gotReturn               string
	gotFM                           kyc.FaceMatchRequest
	gotStateID                      string
}

func (p *liveProv) StartLiveness(_ context.Context, ref, ret string) (kyc.LivenessSession, error) {
	p.startCalls++
	p.gotRef, p.gotReturn = ref, ret
	return p.start, p.startErr
}
func (p *liveProv) LivenessState(_ context.Context, id string) (kyc.LivenessState, error) {
	p.stateCalls++
	p.gotStateID = id
	return p.state, p.stateErr
}
func (p *liveProv) FaceMatch(_ context.Context, r kyc.FaceMatchRequest) (kyc.FaceMatchResult, error) {
	p.fmCalls++
	p.gotFM = r
	return p.fm, p.fmErr
}

type memSessions struct {
	open    map[string]kyc.LivenessRecord // user -> open session
	closed  map[string]string             // record id -> outcome
	n       int
	openErr error
}

func (m *memSessions) Open(_ context.Context, userID, providerID string) error {
	if m.openErr != nil {
		return m.openErr
	}
	if old, ok := m.open[userID]; ok {
		m.closed[old.ID] = kyc.SessionReplaced
	}
	m.n++
	m.open[userID] = kyc.LivenessRecord{ID: fmt.Sprintf("s%d", m.n), ProviderID: providerID}
	return nil
}
func (m *memSessions) Current(_ context.Context, userID string) (kyc.LivenessRecord, error) {
	r, ok := m.open[userID]
	if !ok {
		return kyc.LivenessRecord{}, kyc.ErrNoLivenessSession
	}
	return r, nil
}
func (m *memSessions) Close(_ context.Context, id, outcome string) error {
	if _, done := m.closed[id]; done {
		return nil
	}
	m.closed[id] = outcome
	for u, r := range m.open {
		if r.ID == id {
			delete(m.open, u)
		}
	}
	return nil
}

type liveRig struct {
	*rig
	lp   *liveProv
	sess *memSessions
}

// newLiveRig is a user "u1" whose BVN identity step has passed.
func newLiveRig(t *testing.T) *liveRig {
	t.Helper()
	r := newRig(t)
	lr := &liveRig{rig: r, sess: &memSessions{open: map[string]kyc.LivenessRecord{}, closed: map[string]string{}},
		lp: &liveProv{start: kyc.LivenessSession{ID: "vs_1", URL: "https://bytid.example/liveness/vs_1#secret", ExpiresAt: time.Date(2026, 12, 23, 2, 9, 0, 0, time.UTC)},
			state: kyc.LivenessPassed, fm: kyc.FaceMatchResult{Check: kyc.CheckPassed, ProviderRef: "fm_1"}}}
	r.f.Liveness, r.f.Sessions, r.f.Identifiers, r.f.ReturnURL = lr.lp, lr.sess, r.v, "https://api.example/kyc/liveness/return"
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
	r.lim.keys = nil
	return lr
}

func TestStartLivenessOpensASessionForAUserWhoseBVNPassed(t *testing.T) {
	r := newLiveRig(t)
	st, err := r.f.StartLiveness(context.Background(), "u1")
	if err != nil || st.URL != r.lp.start.URL || !st.ExpiresAt.Equal(r.lp.start.ExpiresAt) {
		t.Fatalf("%+v %v", st, err)
	}
	if rec := r.sess.open["u1"]; rec.ProviderID != "vs_1" {
		t.Fatalf("session not recorded: %+v", r.sess.open)
	}
	if !strings.HasPrefix(r.lp.gotRef, "ps-live-") || len(r.lp.gotRef) > 100 || strings.Contains(r.lp.gotRef, "u1") || r.lp.gotReturn != "https://api.example/kyc/liveness/return" {
		t.Fatalf("reference %q return %q", r.lp.gotRef, r.lp.gotReturn)
	}
	// A new start replaces the old session, and each attempt has its own reference.
	first := r.lp.gotRef
	r.lp.start.ID = "vs_2"
	if _, err := r.f.StartLiveness(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	if r.sess.closed["s1"] != kyc.SessionReplaced || r.sess.open["u1"].ProviderID != "vs_2" || r.lp.gotRef == first {
		t.Fatalf("closed %v open %v refs %q %q", r.sess.closed, r.sess.open, first, r.lp.gotRef)
	}
}

func TestStartLivenessRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("identity step not passed", func(t *testing.T) {
		r := newLiveRig(t)
		for _, u := range []string{"nobody"} {
			if _, err := r.f.StartLiveness(ctx, u); !errors.Is(err, kyc.ErrIdentityNotVerified) {
				t.Fatalf("%s: %v", u, err)
			}
		}
		r.prof.p["u1"] = kyc.Profile{UserID: "u1", Identity: kyc.CheckFailed, Liveness: kyc.CheckNotRun, Status: kyc.Rejected}
		if _, err := r.f.StartLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrIdentityNotVerified) {
			t.Fatalf("failed identity: %v", err)
		}
		if r.lp.startCalls != 0 {
			t.Fatal("the vendor was called")
		}
	})
	t.Run("a NIN cannot be matched", func(t *testing.T) {
		r := newLiveRig(t)
		r.v.types["u1"] = kyc.NIN
		if _, err := r.f.StartLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrBVNRequired) || r.lp.startCalls != 0 {
			t.Fatalf("%v, vendor calls %d", err, r.lp.startCalls)
		}
	})
	t.Run("already passed", func(t *testing.T) {
		r := newLiveRig(t)
		p := r.prof.p["u1"]
		p.Liveness = kyc.CheckPassed
		r.prof.p["u1"] = p
		if _, err := r.f.StartLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrAlreadyVerified) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("rate limited", func(t *testing.T) {
		r := newLiveRig(t)
		r.lim.allow = false
		if _, err := r.f.StartLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrRateLimited) || r.lp.startCalls != 0 {
			t.Fatalf("%v, vendor calls %d", err, r.lp.startCalls)
		}
		if len(r.lim.keys) != 1 || r.lim.keys[0] != "kyc-liveness:u1" {
			t.Fatalf("limiter keys %v", r.lim.keys)
		}
	})
	t.Run("vendor outage records nothing", func(t *testing.T) {
		r := newLiveRig(t)
		r.lp.startErr = kyc.ErrUnavailable
		if _, err := r.f.StartLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrUnavailable) || len(r.sess.open) != 0 {
			t.Fatalf("%v %v", err, r.sess.open)
		}
	})
	t.Run("not wired", func(t *testing.T) {
		r := newLiveRig(t)
		r.f.Liveness = nil
		if _, err := r.f.StartLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrUnavailable) {
			t.Fatalf("%v", err)
		}
		if _, err := r.f.CompleteLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrUnavailable) {
			t.Fatalf("%v", err)
		}
	})
}

func TestACompletedLivenessCheckApprovesAfterAFaceMatchOnTheUsersOwnBVN(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	if _, err := r.f.StartLiveness(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	sub, err := r.f.CompleteLiveness(ctx, "u1")
	if err != nil || sub.Status != kyc.Approved || sub.Check != kyc.CheckPassed || sub.Message != "Your identity is verified." {
		t.Fatalf("%+v %v", sub, err)
	}
	if r.lp.gotStateID != "vs_1" || r.lp.gotFM.SessionID != "vs_1" || r.lp.gotFM.IDNumber != bvn || r.lp.gotFM.FirstName != "Ada" ||
		r.lp.gotFM.LastName != "Obi" || r.lp.gotFM.Reference != "ps-fm-s1" {
		t.Fatalf("state id %q, face match %+v", r.lp.gotStateID, r.lp.gotFM)
	}
	if p := r.prof.p["u1"]; p.Liveness != kyc.CheckPassed || p.LivenessRef != "fm_1" || p.Status != kyc.Approved {
		t.Fatalf("profile %+v", p)
	}
	if r.sess.closed["s1"] != kyc.SessionUsed || len(r.sess.open) != 0 {
		t.Fatalf("session: closed %v open %v", r.sess.closed, r.sess.open)
	}
	// Finished: a second call has nothing to do, and the vendor is not asked again.
	calls := r.lp.fmCalls
	if _, err := r.f.CompleteLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrAlreadyVerified) || r.lp.fmCalls != calls {
		t.Fatalf("second complete: %v, face matches %d -> %d", err, calls, r.lp.fmCalls)
	}
	// No audit record carries the number.
	for _, e := range r.rec.events {
		for k, v := range e {
			if strings.Contains(fmt.Sprint(k, v), bvn) {
				t.Fatalf("audit meta has the identifier: %v", e)
			}
		}
	}
}

func TestAFaceThatDoesNotMatchFailsTheStepAndAllowsANewCheck(t *testing.T) {
	r := newLiveRig(t)
	ctx := context.Background()
	r.lp.fm = kyc.FaceMatchResult{Check: kyc.CheckFailed, ProviderRef: "fm_bad"}
	if _, err := r.f.StartLiveness(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	sub, err := r.f.CompleteLiveness(ctx, "u1")
	if err != nil || sub.Status != kyc.Rejected || sub.Check != kyc.CheckFailed || !strings.Contains(sub.Message, "start a new check") {
		t.Fatalf("%+v %v", sub, err)
	}
	if r.sess.closed["s1"] != kyc.SessionUsed {
		t.Fatalf("closed %v", r.sess.closed)
	}
	if _, err := r.f.CompleteLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrNoLivenessSession) {
		t.Fatalf("a used session cannot be finished twice: %v", err)
	}
	// A new check can be started and, with a matching face, approves.
	r.lp.fm = kyc.FaceMatchResult{Check: kyc.CheckPassed, ProviderRef: "fm_ok"}
	r.lp.start.ID = "vs_2"
	if _, err := r.f.StartLiveness(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if sub, err := r.f.CompleteLiveness(ctx, "u1"); err != nil || sub.Status != kyc.Approved {
		t.Fatalf("%+v %v", sub, err)
	}
}

func TestOnlyAPassedSessionReachesTheFaceMatch(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		state   kyc.LivenessState
		outcome string // "" = stays open
	}{
		{kyc.LivenessPending, ""},
		{kyc.LivenessFailed, kyc.SessionFailed},
		{kyc.LivenessExpired, kyc.SessionExpired},
		{kyc.LivenessState("something new"), kyc.SessionExpired},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			r := newLiveRig(t)
			r.lp.state = tc.state
			if _, err := r.f.StartLiveness(ctx, "u1"); err != nil {
				t.Fatal(err)
			}
			before := r.prof.p["u1"]
			sub, err := r.f.CompleteLiveness(ctx, "u1")
			if err != nil || sub.Check != kyc.CheckNotRun || sub.Status != before.Status || sub.Message == "" {
				t.Fatalf("%+v %v", sub, err)
			}
			if r.lp.fmCalls != 0 || r.prof.p["u1"] != before {
				t.Fatalf("face matches %d, profile %+v -> %+v", r.lp.fmCalls, before, r.prof.p["u1"])
			}
			if got := r.sess.closed["s1"]; got != tc.outcome {
				t.Fatalf("session closed as %q, want %q", got, tc.outcome)
			}
			if (tc.outcome == "") != (len(r.sess.open) == 1) {
				t.Fatalf("open sessions %v", r.sess.open)
			}
		})
	}
}

func TestVendorTroubleDuringCompletionChangesNothing(t *testing.T) {
	ctx := context.Background()
	t.Run("state outage", func(t *testing.T) {
		r := newLiveRig(t)
		_, _ = r.f.StartLiveness(ctx, "u1")
		r.lp.stateErr = kyc.ErrUnavailable
		if _, err := r.f.CompleteLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrUnavailable) || len(r.sess.open) != 1 || r.lp.fmCalls != 0 {
			t.Fatalf("%v open %v", err, r.sess.open)
		}
	})
	t.Run("face match outage keeps the session open and records nothing", func(t *testing.T) {
		r := newLiveRig(t)
		_, _ = r.f.StartLiveness(ctx, "u1")
		before := r.prof.p["u1"]
		r.lp.fmErr = kyc.ErrUnavailable
		if _, err := r.f.CompleteLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrUnavailable) || len(r.sess.open) != 1 || r.prof.p["u1"] != before {
			t.Fatalf("%v open %v profile %+v", err, r.sess.open, r.prof.p["u1"])
		}
		// Retrying uses the same reference, so the vendor does not charge twice.
		ref := r.lp.gotFM.Reference
		r.lp.fmErr = nil
		if sub, err := r.f.CompleteLiveness(ctx, "u1"); err != nil || sub.Status != kyc.Approved || r.lp.gotFM.Reference != ref {
			t.Fatalf("%+v %v refs %q %q", sub, err, ref, r.lp.gotFM.Reference)
		}
	})
	t.Run("a session the vendor refuses is closed, the person is not judged", func(t *testing.T) {
		r := newLiveRig(t)
		_, _ = r.f.StartLiveness(ctx, "u1")
		before := r.prof.p["u1"]
		r.lp.fmErr = kyc.ErrInvalidInput
		sub, err := r.f.CompleteLiveness(ctx, "u1")
		if err != nil || r.sess.closed["s1"] != kyc.SessionRefused || r.prof.p["u1"] != before || !strings.Contains(sub.Message, "Start a new one") {
			t.Fatalf("%+v %v closed %v", sub, err, r.sess.closed)
		}
	})
	t.Run("an unclear answer never approves", func(t *testing.T) {
		r := newLiveRig(t)
		_, _ = r.f.StartLiveness(ctx, "u1")
		r.lp.fm = kyc.FaceMatchResult{Check: kyc.CheckPending}
		sub, err := r.f.CompleteLiveness(ctx, "u1")
		if err != nil || sub.Status != kyc.PendingReview || r.prof.p["u1"].Liveness != kyc.CheckPending {
			t.Fatalf("%+v %v", sub, err)
		}
	})
}

func TestCompletionRefusals(t *testing.T) {
	ctx := context.Background()
	t.Run("no session", func(t *testing.T) {
		r := newLiveRig(t)
		if _, err := r.f.CompleteLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrNoLivenessSession) || r.lp.stateCalls != 0 {
			t.Fatalf("%v", err)
		}
	})
	t.Run("rate limit stops before the face match", func(t *testing.T) {
		r := newLiveRig(t)
		_, _ = r.f.StartLiveness(ctx, "u1")
		r.lim.allow = false
		if _, err := r.f.CompleteLiveness(ctx, "u1"); !errors.Is(err, kyc.ErrRateLimited) || r.lp.fmCalls != 0 {
			t.Fatalf("%v", err)
		}
	})
	t.Run("a user can finish only their own session", func(t *testing.T) {
		r := newLiveRig(t)
		_, _ = r.f.StartLiveness(ctx, "u1")
		// u2 passed identity too, but never started a session.
		if _, err := r.f.SubmitIdentity(ctx, "u2", kyc.BVN, "22212345679"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.f.CompleteLiveness(ctx, "u2"); !errors.Is(err, kyc.ErrNoLivenessSession) {
			t.Fatalf("%v", err)
		}
		if r.lp.stateCalls != 0 || r.lp.fmCalls != 0 || r.prof.p["u2"].Liveness == kyc.CheckPassed {
			t.Fatal("another user's session was used")
		}
	})
	t.Run("identity must have passed", func(t *testing.T) {
		r := newLiveRig(t)
		if _, err := r.f.CompleteLiveness(ctx, "stranger"); !errors.Is(err, kyc.ErrIdentityNotVerified) {
			t.Fatalf("%v", err)
		}
	})
}

func TestANINUserCanSendABVNUntilLivenessPasses(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.f.Identifiers = r.v
	if _, err := r.f.SubmitIdentity(ctx, "u1", kyc.NIN, "12345678901"); err != nil {
		t.Fatal(err)
	}
	// Same type again is still refused: the number that passed is not swapped.
	if _, err := r.f.SubmitIdentity(ctx, "u1", kyc.NIN, "12345678902"); !errors.Is(err, kyc.ErrAlreadyVerified) {
		t.Fatalf("nin over nin: %v", err)
	}
	sub, err := r.f.SubmitIdentity(ctx, "u1", kyc.BVN, bvn)
	if err != nil || sub.Check != kyc.CheckPassed || r.v.types["u1"] != kyc.BVN {
		t.Fatalf("%+v %v stored type %v", sub, err, r.v.types["u1"])
	}
	// Now it is a BVN: it is final again.
	if _, err := r.f.SubmitIdentity(ctx, "u1", kyc.BVN, "22212345679"); !errors.Is(err, kyc.ErrAlreadyVerified) {
		t.Fatalf("bvn over bvn: %v", err)
	}
	// And a NIN user whose liveness already passed keeps the NIN.
	r2 := newRig(t)
	r2.f.Identifiers = r2.v
	if _, err := r2.f.SubmitIdentity(ctx, "u1", kyc.NIN, "12345678901"); err != nil {
		t.Fatal(err)
	}
	p := r2.prof.p["u1"]
	p.Liveness = kyc.CheckPassed
	r2.prof.p["u1"] = p
	if _, err := r2.f.SubmitIdentity(ctx, "u1", kyc.BVN, bvn); !errors.Is(err, kyc.ErrAlreadyVerified) || r2.v.types["u1"] != kyc.NIN {
		t.Fatalf("%v stored type %v", err, r2.v.types["u1"])
	}
}
