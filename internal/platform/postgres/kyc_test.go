package postgres_test

import (
	"errors"
	"sync"
	"testing"

	"paysplit/internal/access"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres"
)

type kycFixture struct {
	idFixture
	profiles *postgres.KYCStore
	tracker  *kyc.Tracker
}

// pass records a passed step for a user.
func (f kycFixture) pass(t *testing.T, uid string, step kyc.Step, ref string) {
	t.Helper()
	if _, err := f.tracker.RecordStep(f.ctx, uid, step, kyc.CheckPassed, ref); err != nil {
		t.Fatal(err)
	}
}

func newKYCFixture(t *testing.T) kycFixture {
	f := newIDFixture(t)
	p := postgres.NewKYCStore(f.pool)
	return kycFixture{idFixture: f, profiles: p, tracker: &kyc.Tracker{Profiles: p}}
}

func (f kycFixture) newUser(t *testing.T) string {
	email := f.email(t)
	must(t, f.register(t, email))
	return f.userID(t, email)
}

func TestKYCStatusFlowOnPostgres(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)

	if _, err := f.profiles.Get(f.ctx, uid); !errors.Is(err, kyc.ErrNoProfile) {
		t.Fatalf("no profile yet: %v", err)
	}
	s, err := f.tracker.Status(f.ctx, uid)
	must(t, err)
	if s != kyc.NotStarted {
		t.Fatalf("status %q", s)
	}
	if ok, err := f.tracker.CanDisburse(f.ctx, uid); err != nil || ok {
		t.Fatalf("a new user must not disburse: %v %v", ok, err)
	}

	f.pass(t, uid, kyc.StepIdentity, "id-ref")
	if ok, _ := f.tracker.CanDisburse(f.ctx, uid); ok {
		t.Fatal("identity alone must not approve")
	}
	f.pass(t, uid, kyc.StepLiveness, "live-ref")
	if ok, err := f.tracker.CanDisburse(f.ctx, uid); err != nil || !ok {
		t.Fatalf("both passed must approve: %v %v", ok, err)
	}
	p, err := f.profiles.Get(f.ctx, uid)
	must(t, err)
	if p.IdentityRef != "id-ref" || p.LivenessRef != "live-ref" || p.Status != kyc.Approved {
		t.Fatalf("%+v", p)
	}

	// Status changes are audited, with the from/to pair only.
	var n int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_log WHERE action='kyc_status_changed' AND actor_id=$1`, uid).Scan(&n))
	if n != 2 {
		t.Fatalf("%d audit rows, want 2 (not_started->in_progress, ->approved)", n)
	}
	var meta string
	must(t, f.pool.QueryRow(f.ctx, `SELECT metadata::text FROM audit_log WHERE action='kyc_status_changed' AND actor_id=$1 ORDER BY id DESC LIMIT 1`, uid).Scan(&meta))
	if meta != `{"to": "approved", "from": "in_progress"}` && meta != `{"from": "in_progress", "to": "approved"}` {
		t.Fatalf("metadata %s", meta)
	}

	// Recording the same result again changes nothing and audits nothing.
	f.pass(t, uid, kyc.StepLiveness, "live-ref")
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_log WHERE action='kyc_status_changed' AND actor_id=$1`, uid).Scan(&n))
	if n != 2 {
		t.Fatalf("an unchanged status was audited: %d", n)
	}

	must(t, f.tracker.RequireReverification(f.ctx, uid))
	if ok, _ := f.tracker.CanDisburse(f.ctx, uid); ok {
		t.Fatal("reverification must withdraw approval")
	}
}

func TestKYCConcurrentStepsBothLand(t *testing.T) {
	f := newKYCFixture(t)
	for round := 0; round < 10; round++ {
		uid := f.newUser(t)
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for _, step := range []kyc.Step{kyc.StepIdentity, kyc.StepLiveness} {
			wg.Add(1)
			go func(s kyc.Step) {
				defer wg.Done()
				_, err := f.tracker.RecordStep(f.ctx, uid, s, kyc.CheckPassed, "r")
				errs <- err
			}(step)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			must(t, err)
		}
		if ok, err := f.tracker.CanDisburse(f.ctx, uid); err != nil || !ok {
			t.Fatalf("round %d: a result was lost: %v %v", round, ok, err)
		}
	}
}

func TestKYCDatabaseRefusesApprovalWithoutBothSteps(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	f.pass(t, uid, kyc.StepIdentity, "")
	_, err := f.pool.Exec(f.ctx, `UPDATE kyc_profiles SET status='approved' WHERE user_id=$1`, uid)
	if err == nil {
		t.Fatal("approved with liveness not passed must be refused by the database")
	}
}

func TestKYCProfilesAreNeverDeleted(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	f.pass(t, uid, kyc.StepIdentity, "")
	if _, err := f.pool.Exec(f.ctx, `DELETE FROM kyc_profiles WHERE user_id=$1`, uid); err == nil {
		t.Fatal("delete must be refused")
	}
	if _, err := f.pool.Exec(f.ctx, `TRUNCATE kyc_profiles`); err == nil {
		t.Fatal("truncate must be refused")
	}
}

// The guard on top of the real store: an unapproved user is refused, an
// approved one passes, and the refusal is on the audit log.
func TestAccessGuardOnPostgres(t *testing.T) {
	f := newKYCFixture(t)
	uid := f.newUser(t)
	g := access.Guard{KYC: f.tracker, Audit: access.StoreAuditor{Store: f.st}}
	p := identity.Principal{UserID: uid, SessionID: "s", EmailVerified: true}

	var ke *access.KYCRequiredError
	if err := g.RequireDisbursement(f.ctx, p, access.RunNow); !errors.As(err, &ke) || ke.Status != kyc.NotStarted {
		t.Fatalf("%v", err)
	}
	if n := f.count(t, `SELECT count(*) FROM audit_log WHERE action=$1 AND actor_id=$2`, access.AuditDeniedKYC, uid); n != 1 {
		t.Fatalf("%d denial rows", n)
	}
	f.pass(t, uid, kyc.StepIdentity, "")
	f.pass(t, uid, kyc.StepLiveness, "")
	if err := g.RequireDisbursement(f.ctx, p, access.RunNow); err != nil {
		t.Fatal(err)
	}
	if err := g.Owns(f.ctx, p, "wallet", f.newUser(t)); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if n := f.count(t, `SELECT count(*) FROM audit_log WHERE action=$1 AND actor_id=$2`, access.AuditDeniedOwnership, uid); n != 1 {
		t.Fatalf("%d ownership rows", n)
	}
}
