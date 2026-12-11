package access_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"paysplit/internal/access"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
)

type statusFake struct {
	status kyc.Status
	err    error
	calls  int
}

func (f *statusFake) Status(context.Context, string) (kyc.Status, error) {
	f.calls++
	return f.status, f.err
}

type auditFake struct{ events []identity.AuditEvent }

func (a *auditFake) Audit(_ context.Context, e identity.AuditEvent) error {
	a.events = append(a.events, e)
	return nil
}

func verified(id string) identity.Principal {
	return identity.Principal{UserID: id, SessionID: "s", EmailVerified: true}
}

func TestOwnership(t *testing.T) {
	tests := []struct {
		name     string
		p        identity.Principal
		owner    string
		allowed  bool
		wantAudt int
	}{
		{"own resource", verified("u1"), "u1", true, 0},
		{"someone else's", verified("u1"), "u2", false, 1},
		{"no owner recorded", verified("u1"), "", false, 1},
		{"nobody signed in, no owner", identity.Principal{}, "", false, 1},
		{"nobody signed in, owned resource", identity.Principal{}, "u1", false, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &auditFake{}
			err := access.Guard{Audit: a}.Owns(context.Background(), tc.p, "wallet", tc.owner)
			if tc.allowed != (err == nil) || (!tc.allowed && !errors.Is(err, access.ErrNotFound)) {
				t.Fatalf("err %v", err)
			}
			if len(a.events) != tc.wantAudt {
				t.Fatalf("%d audit events", len(a.events))
			}
		})
	}
}

func TestOwnershipDenialLooksLikeMissingAndLeaksNothing(t *testing.T) {
	a := &auditFake{}
	err := access.Guard{Audit: a}.Owns(context.Background(), verified("u1"), "beneficiary", "u2-secret-owner")
	if err.Error() != access.ErrNotFound.Error() {
		t.Fatal("must read exactly like a missing resource")
	}
	e := a.events[0]
	if e.Action != access.AuditDeniedOwnership || e.ActorID != "u1" || e.Metadata["resource"] != "beneficiary" {
		t.Fatalf("event %+v", e)
	}
	if strings.Contains(strings.Join([]string{e.Action, e.ActorID, toString(e.Metadata)}, " "), "u2-secret-owner") {
		t.Fatal("the other user's id must not be recorded against the actor")
	}
}

func toString(m map[string]any) string {
	var b strings.Builder
	for k, v := range m {
		b.WriteString(k + "=" + v.(string) + " ")
	}
	return b.String()
}

func TestOnlyApprovedUsersPassTheDisbursementGate(t *testing.T) {
	statuses := []kyc.Status{kyc.NotStarted, kyc.InProgress, kyc.PendingReview, kyc.ActionRequired,
		kyc.Approved, kyc.Rejected, kyc.ReverificationRequired, "something_new", ""}
	actions := []access.Action{access.ActivateRule, access.RunNow, access.ExternalTransfer, access.WalletToSalary, access.CreateSalaryAcct}
	for _, s := range statuses {
		for _, act := range actions {
			a := &auditFake{}
			g := access.Guard{KYC: &statusFake{status: s}, Audit: a}
			err := g.RequireDisbursement(context.Background(), verified("u1"), act)
			if s == kyc.Approved {
				if err != nil || len(a.events) != 0 {
					t.Fatalf("approved user refused for %s: %v", act, err)
				}
				continue
			}
			var ke *access.KYCRequiredError
			if !errors.As(err, &ke) || ke.Status != s || ke.Action != act {
				t.Fatalf("status %q action %s: got %v", s, act, err)
			}
			if len(a.events) != 1 || a.events[0].Action != access.AuditDeniedKYC || a.events[0].Metadata["status"] != string(s) {
				t.Fatalf("status %q: audit %+v", s, a.events)
			}
		}
	}
}

func TestGateFailsClosed(t *testing.T) {
	st := &statusFake{err: errors.New("db down"), status: kyc.Approved}
	err := access.Guard{KYC: st}.RequireDisbursement(context.Background(), verified("u1"), access.RunNow)
	if err == nil {
		t.Fatal("an unreadable status must not pass, even if a value came back with the error")
	}
	var ke *access.KYCRequiredError
	if errors.As(err, &ke) {
		t.Fatal("an outage is not a verification verdict")
	}
}

func TestEmailAndSessionComeBeforeKYC(t *testing.T) {
	st := &statusFake{status: kyc.Approved}
	a := &auditFake{}
	g := access.Guard{KYC: st, Audit: a}
	if err := g.RequireDisbursement(context.Background(), identity.Principal{}, access.RunNow); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("got %v", err)
	}
	unverified := identity.Principal{UserID: "u1", EmailVerified: false}
	if err := g.RequireDisbursement(context.Background(), unverified, access.RunNow); !errors.Is(err, identity.ErrEmailNotVerified) {
		t.Fatalf("got %v", err)
	}
	if st.calls != 0 {
		t.Fatal("KYC must not be read for someone who is not signed in or verified")
	}
	if len(a.events) != 1 || a.events[0].Action != access.AuditDeniedEmail {
		t.Fatalf("audit %+v", a.events)
	}
}

func TestAnApprovedUserIsToldToCreateTheSalaryAccount(t *testing.T) {
	if got := access.NextStep(kyc.Approved); got != "create your salary account" {
		t.Fatalf("next step %q", got)
	}
}

func TestEveryStatusHasANextStep(t *testing.T) {
	for _, s := range []kyc.Status{kyc.NotStarted, kyc.InProgress, kyc.PendingReview, kyc.ActionRequired, kyc.Rejected, kyc.ReverificationRequired, kyc.Approved, "unknown"} {
		if access.NextStep(s) == "" {
			t.Errorf("no next step for %q", s)
		}
	}
	e := &access.KYCRequiredError{Action: access.RunNow, Status: kyc.PendingReview}
	if !strings.Contains(e.Error(), "run_now") || !strings.Contains(e.Error(), "reviewed") {
		t.Fatalf("message %q", e.Error())
	}
}

func TestGuardWorksWithoutAnAuditor(t *testing.T) {
	g := access.Guard{KYC: &statusFake{status: kyc.NotStarted}}
	if err := g.Owns(context.Background(), verified("u1"), "wallet", "u2"); !errors.Is(err, access.ErrNotFound) {
		t.Fatal(err)
	}
	if err := g.RequireDisbursement(context.Background(), verified("u1"), access.RunNow); err == nil {
		t.Fatal("must still refuse")
	}
}
