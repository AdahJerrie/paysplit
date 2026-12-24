package identity_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"paysplit/internal/identity"
)

type burst struct{ scope, user string }

func burstRig(t *testing.T) (*rig, *[]burst) {
	r := newRig(t)
	var got []burst
	r.svc.OnBurst = func(scope, user string) { got = append(got, burst{scope, user}) }
	return r, &got
}

func fail(t *testing.T, r *rig, email, client string) {
	t.Helper()
	ctx := identity.WithClient(r.ctx, client)
	if _, err := r.svc.Login(ctx, email, "wrong password 1"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("%s from %s: %v", email, client, err)
	}
}

func TestGuessingAtOneAccountRaisesOneAlertPerWindow(t *testing.T) {
	r, got := burstRig(t)
	r.verified("a@example.com")
	for i := 0; i < 8; i++ {
		fail(t, r, "a@example.com", fmt.Sprintf("203.0.113.%d", i))
	}
	if len(*got) != 0 {
		t.Fatalf("alarm at 8 failures: %v", *got)
	}
	fail(t, r, "a@example.com", "203.0.113.50")
	if len(*got) != 1 || (*got)[0].scope != "one_account" || (*got)[0].user == "" {
		t.Fatalf("after the 9th failure: %v", *got)
	}
	for i := 0; i < 5; i++ {
		fail(t, r, "a@example.com", fmt.Sprintf("198.51.100.%d", i))
	}
	if len(*got) != 1 {
		t.Fatalf("the same window must tell once: %v", *got)
	}
	r.st.Advance(16 * time.Minute)
	for i := 0; i < 9; i++ {
		fail(t, r, "a@example.com", fmt.Sprintf("192.0.2.%d", i))
	}
	if len(*got) != 2 {
		t.Fatalf("a new window tells again: %v", *got)
	}
}

func TestGuessingAcrossAccountsRaisesTheGlobalAlert(t *testing.T) {
	r, got := burstRig(t)
	for i := 0; i < 30; i++ {
		fail(t, r, fmt.Sprintf("nobody%d@example.com", i), "203.0.113.9")
	}
	if len(*got) != 0 {
		t.Fatalf("alarm at 30 failures: %v", *got)
	}
	fail(t, r, "nobody99@example.com", "203.0.113.9")
	if len(*got) != 1 || (*got)[0].scope != "all_accounts" || (*got)[0].user != "" {
		t.Fatalf("%v", *got)
	}
}

func TestSuccessfulSignInsAndMissingHookChangeNothing(t *testing.T) {
	r, got := burstRig(t)
	r.verified("a@example.com")
	for i := 0; i < 20; i++ {
		ctx := identity.WithClient(r.ctx, fmt.Sprintf("203.0.113.%d", i))
		if _, err := r.svc.Login(ctx, "a@example.com", pw); err != nil {
			t.Fatal(err)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("good sign-ins raised an alarm: %v", *got)
	}
	r2 := newRig(t) // no hook set: the answers are the same and nothing panics
	for i := 0; i < 40; i++ {
		fail(t, r2, fmt.Sprintf("x%d@example.com", i), "203.0.113.9")
	}
}
