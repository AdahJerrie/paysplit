package kyc_test

import (
	"context"
	"errors"
	"testing"

	"paysplit/internal/kyc"
)

type notifier struct {
	got []kyc.Status
	err error
}

func (n *notifier) KYCResult(_ context.Context, _ string, s kyc.Status) error {
	n.got = append(n.got, s)
	return n.err
}

func TestAnApprovalAndARejectionAreToldToTheUser(t *testing.T) {
	r := newRig(t)
	n := &notifier{}
	r.f.Notifier = n
	ctx := context.Background()
	if _, err := r.f.SandboxApproveLiveness(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if len(n.got) != 0 {
		t.Fatalf("a half-finished verification was announced: %v", n.got)
	}
	if _, err := r.f.SubmitIdentity(ctx, "u1", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
	if len(n.got) != 1 || n.got[0] != kyc.Approved {
		t.Fatalf("approval: %v", n.got)
	}

	r2 := newRig(t)
	n2 := &notifier{}
	r2.f.Notifier = n2
	r2.prov.res = kyc.Result{Check: kyc.CheckFailed, ProviderRef: "r"}
	if _, err := r2.f.SubmitIdentity(ctx, "u2", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
	if len(n2.got) != 1 || n2.got[0] != kyc.Rejected {
		t.Fatalf("rejection: %v", n2.got)
	}
}

func TestStatesInTheMiddleAreNotAnnounced(t *testing.T) {
	for _, c := range []kyc.Check{kyc.CheckPassed, kyc.CheckNotFound, kyc.CheckPending} {
		r := newRig(t)
		n := &notifier{}
		r.f.Notifier = n
		r.prov.res = kyc.Result{Check: c, ProviderRef: "r"}
		if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err != nil {
			t.Fatal(err)
		}
		if len(n.got) != 0 {
			t.Errorf("%s: announced %v", c, n.got)
		}
	}
}

func TestAFailedNoticeNeverChangesTheResult(t *testing.T) {
	r := newRig(t)
	boom := errors.New("db down")
	var told []error
	r.f.Notifier = &notifier{err: boom}
	r.f.NotifyFailed = func(_ string, err error) { told = append(told, err) }
	r.prov.res = kyc.Result{Check: kyc.CheckFailed, ProviderRef: "r"}
	sub, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn)
	if err != nil || sub.Status != kyc.Rejected {
		t.Fatalf("%+v %v", sub, err)
	}
	if len(told) != 1 || !errors.Is(told[0], boom) {
		t.Fatalf("the failure was not reported: %v", told)
	}
	if p, _ := r.f.Profile(context.Background(), "u1"); p.Status != kyc.Rejected {
		t.Fatalf("recorded status %q", p.Status)
	}
}

func TestNoNotifierIsFine(t *testing.T) {
	r := newRig(t)
	if _, err := r.f.SandboxApproveLiveness(context.Background(), "u1"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.f.SubmitIdentity(context.Background(), "u1", kyc.BVN, bvn); err != nil {
		t.Fatal(err)
	}
}
