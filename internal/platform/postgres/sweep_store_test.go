package postgres_test

import (
	"fmt"
	"testing"
	"time"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres"
)

// addRule gives a user a wallet and one rule in the given state.
func (f kycFixture) addRule(t *testing.T, uid, status string, deleted bool) {
	t.Helper()
	walletID, err := postgres.CreateUserAccount(f.ctx, f.pool, uid, postgres.AccountWallet)
	must(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO wallets (id, user_id, name, category) VALUES ($1, $2, 'Pot', 'savings')`, walletID, uid)
	must(t, err)
	del := "NULL"
	if deleted {
		del = "now()"
	}
	_, err = f.pool.Exec(f.ctx, fmt.Sprintf(
		`INSERT INTO split_rules (user_id, name, wallet_id, method, bps, priority, status, deleted_at)
		 VALUES ($1, 'r', $2, 'percentage', 1000, 1, $3, %s)`, del), uid, walletID, status)
	must(t, err)
}

func (f kycFixture) approve(t *testing.T, uid string) {
	t.Helper()
	f.pass(t, uid, kyc.StepIdentity, "sweep-id")
	f.pass(t, uid, kyc.StepLiveness, "sweep-live")
}

func TestSweepCandidatesAreUnsplitCreditsOfApprovedUsersWithActiveRules(t *testing.T) {
	f := newKYCFixture(t)
	st := postgres.NewSweepStore(f.pool)
	// A window nobody else's test uses, so shared rows cannot interfere. The
	// test database keeps every earlier run's credits, so the start is spread
	// over about 60 years: two runs land in the same 25-hour window only by
	// bad luck, however many runs the database has seen.
	base := time.Date(2100, 1, 1, 9, 0, 0, 0, time.UTC).Add(time.Duration(time.Now().UnixNano()%2_000_000_000) * time.Second)

	ready, readyLater := f.newUser(t), f.newUser(t)
	f.approve(t, ready)
	f.addRule(t, ready, "active", false)
	f.approve(t, readyLater)
	f.addRule(t, readyLater, "active", false)

	noRules := f.newUser(t)
	f.approve(t, noRules)
	notApproved := f.newUser(t)
	f.addRule(t, notApproved, "active", false)
	paused := f.newUser(t)
	f.approve(t, paused)
	f.addRule(t, paused, "paused", false)
	removed := f.newUser(t)
	f.approve(t, removed)
	f.addRule(t, removed, "active", true)
	done := f.newUser(t)
	f.approve(t, done)
	f.addRule(t, done, "active", false)

	first, _ := f.seedCredit(t, ready, 1_000_000, base, "")
	second, _ := f.seedCredit(t, readyLater, 2_000_000, base.Add(time.Hour), "")
	f.seedCredit(t, ready, 3_000_000, base.Add(-48*time.Hour), "")        // older than the window
	f.seedCredit(t, ready, 4_000_000, base.Add(48*time.Hour), "")         // newer than the window
	f.seedCredit(t, done, 5_000_000, base.Add(2*time.Hour), "successful") // already split
	for _, u := range []string{noRules, notApproved, paused, removed} {
		f.seedCredit(t, u, 6_000_000, base.Add(3*time.Hour), "")
	}

	from, to := base.Add(-time.Hour), base.Add(24*time.Hour)
	got, err := st.Unsplit(f.ctx, from, to, 10)
	must(t, err)
	if len(got) != 2 || got[0].CreditID != first || got[1].CreditID != second {
		t.Fatalf("candidates = %+v, want only %s then %s", got, first, second)
	}
	if got[0].UserID != ready || !got[0].SettledAt.Equal(base) {
		t.Fatalf("first candidate = %+v", got[0])
	}

	// The limit applies after ordering, so the oldest come first.
	one, err := st.Unsplit(f.ctx, from, to, 1)
	must(t, err)
	if len(one) != 1 || one[0].CreditID != first {
		t.Fatalf("limit 1 = %+v", one)
	}
}
