package postgres_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres"
)

func TestLivenessSessionsBelongToOneUserAtATime(t *testing.T) {
	f := newKYCFixture(t)
	s := postgres.NewLivenessSessionStore(f.pool)
	a, b := f.newUser(t), f.newUser(t)
	pid := func(n string) string { return n + "-" + f.newUser(t) }

	if _, err := s.Current(f.ctx, a); !errors.Is(err, kyc.ErrNoLivenessSession) {
		t.Fatalf("no session yet: %v", err)
	}
	first := pid("vs1")
	must(t, s.Open(f.ctx, a, first))
	rec, err := s.Current(f.ctx, a)
	must(t, err)
	if rec.ProviderID != first || rec.ID == "" {
		t.Fatalf("%+v", rec)
	}
	// Another user has no session, and never sees this one.
	if _, err := s.Current(f.ctx, b); !errors.Is(err, kyc.ErrNoLivenessSession) {
		t.Fatalf("other user: %v", err)
	}

	// A new start replaces the open one; the old one is kept, closed as replaced.
	second := pid("vs2")
	must(t, s.Open(f.ctx, a, second))
	cur, err := s.Current(f.ctx, a)
	must(t, err)
	if cur.ProviderID != second || cur.ID == rec.ID {
		t.Fatalf("%+v", cur)
	}
	if got := f.outcome(t, rec.ID); got != "replaced" {
		t.Fatalf("old session outcome %q", got)
	}

	// A vendor session cannot be attached to a second user.
	if err := s.Open(f.ctx, b, second); err == nil {
		t.Fatal("the same vendor session was attached to two users")
	}
	if _, err := s.Current(f.ctx, b); !errors.Is(err, kyc.ErrNoLivenessSession) {
		t.Fatalf("a refused open left a session: %v", err)
	}

	// Closing records the outcome once; a second close changes nothing.
	must(t, s.Close(f.ctx, cur.ID, kyc.SessionUsed))
	must(t, s.Close(f.ctx, cur.ID, kyc.SessionFailed))
	if got := f.outcome(t, cur.ID); got != "used" {
		t.Fatalf("outcome %q", got)
	}
	if _, err := s.Current(f.ctx, a); !errors.Is(err, kyc.ErrNoLivenessSession) {
		t.Fatalf("closed session still current: %v", err)
	}
	var n int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM kyc_liveness_sessions WHERE user_id = $1::uuid`, a).Scan(&n))
	if n != 2 {
		t.Fatalf("sessions are kept, found %d", n)
	}
	if err := s.Close(f.ctx, cur.ID, "made-up"); err != nil {
		t.Fatalf("closing an already closed session must not fail: %v", err)
	}
	open := pid("vs3")
	must(t, s.Open(f.ctx, a, open))
	rec3, _ := s.Current(f.ctx, a)
	if err := s.Close(f.ctx, rec3.ID, "made-up"); err == nil {
		t.Fatal("an outcome outside the list was accepted")
	}
}

func TestStartsRacingForOneUserLeaveExactlyOneOpenSession(t *testing.T) {
	f := newKYCFixture(t)
	s := postgres.NewLivenessSessionStore(f.pool)
	u := f.newUser(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- s.Open(f.ctx, u, fmt.Sprintf("race-%d-%s", i, u))
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		must(t, err)
	}
	var open, all int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FILTER (WHERE closed_at IS NULL), count(*) FROM kyc_liveness_sessions WHERE user_id = $1::uuid`, u).Scan(&open, &all))
	if open != 1 || all != 8 {
		t.Fatalf("open %d of %d", open, all)
	}
}

func TestLivenessSessionTableRefusesWhatItShould(t *testing.T) {
	f := newKYCFixture(t)
	u := f.newUser(t)
	s := postgres.NewLivenessSessionStore(f.pool)
	must(t, s.Open(f.ctx, u, "guard-"+u))
	for name, stmt := range map[string]string{
		"delete":                  `DELETE FROM kyc_liveness_sessions`,
		"truncate":                `TRUNCATE kyc_liveness_sessions`,
		"closed without outcome":  `UPDATE kyc_liveness_sessions SET closed_at = now() WHERE user_id = $1::uuid`,
		"outcome without closing": `UPDATE kyc_liveness_sessions SET outcome = 'used' WHERE user_id = $1::uuid`,
	} {
		var err error
		if stmt[:6] == "UPDATE" {
			_, err = f.pool.Exec(f.ctx, stmt, u)
		} else {
			_, err = f.pool.Exec(f.ctx, stmt)
		}
		if err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO kyc_liveness_sessions (user_id, provider_session_id) VALUES ($1::uuid, '')`, u); err == nil {
		t.Error("an empty vendor session id was accepted")
	}
}

func (f kycFixture) outcome(t *testing.T, id string) string {
	t.Helper()
	var o *string
	must(t, f.pool.QueryRow(f.ctx, `SELECT outcome FROM kyc_liveness_sessions WHERE id = $1::uuid`, id).Scan(&o))
	if o == nil {
		return ""
	}
	return *o
}
