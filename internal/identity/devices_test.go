package identity_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"paysplit/internal/identity"
)

type seen struct {
	user, client string
	at           time.Time
}

type deviceBook struct {
	calls []seen
	err   error
}

func (d *deviceBook) Seen(_ context.Context, user, client string, at time.Time) error {
	d.calls = append(d.calls, seen{user, client, at})
	return d.err
}

func deviceRig(t *testing.T) (*rig, *deviceBook) {
	r := newRig(t)
	d := &deviceBook{}
	r.svc.Devices = d
	r.svc.Now = func() time.Time { return time.Date(2026, 12, 24, 22, 30, 0, 0, time.UTC) }
	return r, d
}

func TestASuccessfulSignInRecordsTheNetworkAndTheTime(t *testing.T) {
	r, d := deviceRig(t)
	r.verified("a@example.com")
	ctx := identity.WithClient(r.ctx, "203.0.113.7")
	res, err := r.svc.Login(ctx, "a@example.com", pw)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.calls) != 1 || d.calls[0].user != res.UserID || d.calls[0].client != "203.0.113.7" ||
		!d.calls[0].at.Equal(time.Date(2026, 12, 24, 22, 30, 0, 0, time.UTC)) {
		t.Fatalf("%+v", d.calls)
	}
}

func TestAFailedOrUnverifiedSignInRecordsNothing(t *testing.T) {
	r, d := deviceRig(t)
	ctx := identity.WithClient(r.ctx, "203.0.113.7")
	must(t, r.register("b@example.com")) // not verified yet
	if _, err := r.svc.Login(ctx, "b@example.com", pw); !errors.Is(err, identity.ErrEmailNotVerified) {
		t.Fatal(err)
	}
	r.verified("a@example.com")
	if _, err := r.svc.Login(ctx, "a@example.com", "wrong password 1"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if _, err := r.svc.Login(ctx, "nobody@example.com", pw); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatal(err)
	}
	if len(d.calls) != 0 {
		t.Fatalf("recorded %+v", d.calls)
	}
}

func TestWithoutAKnownClientNothingIsRecorded(t *testing.T) {
	r, d := deviceRig(t)
	r.verified("a@example.com")
	if _, err := r.svc.Login(r.ctx, "a@example.com", pw); err != nil {
		t.Fatal(err)
	}
	if len(d.calls) != 0 {
		t.Fatalf("an unknown client was recorded: %+v", d.calls)
	}
}

func TestAFailingDeviceBookNeverBlocksTheSignIn(t *testing.T) {
	r, d := deviceRig(t)
	d.err = errors.New("db down")
	var told []string
	r.svc.DevicesFailed = func(user string, err error) { told = append(told, user) }
	r.verified("a@example.com")
	res, err := r.svc.Login(identity.WithClient(r.ctx, "203.0.113.7"), "a@example.com", pw)
	if err != nil || res.Token == "" {
		t.Fatalf("%v %+v", err, res)
	}
	if len(told) != 1 || told[0] != res.UserID {
		t.Fatalf("the failure was not reported: %v", told)
	}
}

func TestSignInWorksWithoutADeviceBook(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	if _, err := r.svc.Login(identity.WithClient(r.ctx, "203.0.113.7"), "a@example.com", pw); err != nil {
		t.Fatal(err)
	}
}
