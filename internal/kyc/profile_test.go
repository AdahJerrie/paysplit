package kyc_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"paysplit/internal/kyc"
	"paysplit/internal/testutil/kycstore"
)

type step struct {
	s kyc.Step
	c kyc.Check
}

func TestRecordStepDerivesOverallStatus(t *testing.T) {
	id, lv := kyc.StepIdentity, kyc.StepLiveness
	tests := []struct {
		name  string
		steps []step
		want  kyc.Status
	}{
		{"identity passed only", []step{{id, kyc.CheckPassed}}, kyc.InProgress},
		{"liveness passed only is not approval", []step{{lv, kyc.CheckPassed}}, kyc.NotStarted},
		{"both passed", []step{{id, kyc.CheckPassed}, {lv, kyc.CheckPassed}}, kyc.Approved},
		{"both passed, other order", []step{{lv, kyc.CheckPassed}, {id, kyc.CheckPassed}}, kyc.Approved},
		{"identity not found", []step{{id, kyc.CheckNotFound}}, kyc.ActionRequired},
		{"identity failed", []step{{id, kyc.CheckFailed}}, kyc.Rejected},
		{"liveness failed after identity passed", []step{{id, kyc.CheckPassed}, {lv, kyc.CheckFailed}}, kyc.Rejected},
		{"liveness pending after identity passed", []step{{id, kyc.CheckPassed}, {lv, kyc.CheckPending}}, kyc.PendingReview},
		{"retry after not found", []step{{id, kyc.CheckNotFound}, {id, kyc.CheckPassed}}, kyc.InProgress},
		{"vendor revokes a passed step", []step{{id, kyc.CheckPassed}, {lv, kyc.CheckPassed}, {lv, kyc.CheckFailed}}, kyc.Rejected},
		{"late pending does not undo a pass", []step{{id, kyc.CheckPassed}, {lv, kyc.CheckPassed}, {lv, kyc.CheckPending}}, kyc.Approved},
		{"repeated pass is harmless", []step{{id, kyc.CheckPassed}, {id, kyc.CheckPassed}}, kyc.InProgress},
		{"unknown answer counts as pending", []step{{id, "mystery"}}, kyc.PendingReview},
		{"empty answer counts as pending", []step{{id, ""}}, kyc.PendingReview},
		{"unknown answer cannot approve", []step{{id, kyc.CheckPassed}, {lv, "approved"}}, kyc.PendingReview},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := &kyc.Tracker{Profiles: kycstore.New()}
			var got kyc.Status
			for _, s := range tc.steps {
				var err error
				if got, err = tr.RecordStep(context.Background(), "u1", s.s, s.c, "ref"); err != nil {
					t.Fatal(err)
				}
			}
			if got != tc.want {
				t.Fatalf("status %s, want %s", got, tc.want)
			}
			ok, err := tr.CanDisburse(context.Background(), "u1")
			if err != nil || ok != (tc.want == kyc.Approved) {
				t.Fatalf("CanDisburse=%v err=%v for %s", ok, err, tc.want)
			}
		})
	}
}

func TestNewUserIsNotStartedAndCannotDisburse(t *testing.T) {
	tr := &kyc.Tracker{Profiles: kycstore.New()}
	s, err := tr.Status(context.Background(), "nobody")
	if err != nil || s != kyc.NotStarted {
		t.Fatalf("%s %v", s, err)
	}
	if ok, _ := tr.CanDisburse(context.Background(), "nobody"); ok {
		t.Fatal("a user who never started can disburse")
	}
}

func TestUnreadableStatusMeansNo(t *testing.T) {
	st := kycstore.New()
	st.FailGet = errors.New("db down")
	tr := &kyc.Tracker{Profiles: st}
	ok, err := tr.CanDisburse(context.Background(), "u1")
	if ok || err == nil {
		t.Fatalf("ok=%v err=%v: an unreadable status must fail closed", ok, err)
	}
	st.FailUpdate = errors.New("db down")
	if _, err := tr.RecordStep(context.Background(), "u1", kyc.StepIdentity, kyc.CheckPassed, ""); err == nil {
		t.Fatal("a failed save must be an error")
	}
}

func TestReverificationWithdrawsApproval(t *testing.T) {
	ctx := context.Background()
	tr := &kyc.Tracker{Profiles: kycstore.New()}
	_, _ = tr.RecordStep(ctx, "u1", kyc.StepIdentity, kyc.CheckPassed, "")
	_, _ = tr.RecordStep(ctx, "u1", kyc.StepLiveness, kyc.CheckPassed, "")
	if ok, _ := tr.CanDisburse(ctx, "u1"); !ok {
		t.Fatal("setup: should be approved")
	}
	if err := tr.RequireReverification(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if s, _ := tr.Status(ctx, "u1"); s != kyc.ReverificationRequired {
		t.Fatalf("status %s", s)
	}
	if ok, _ := tr.CanDisburse(ctx, "u1"); ok {
		t.Fatal("approval must be withdrawn")
	}
	// The old passes are gone: one new pass is not enough.
	if s, _ := tr.RecordStep(ctx, "u1", kyc.StepIdentity, kyc.CheckPassed, ""); s != kyc.InProgress {
		t.Fatalf("status %s", s)
	}
	if s, _ := tr.RecordStep(ctx, "u1", kyc.StepLiveness, kyc.CheckPassed, ""); s != kyc.Approved {
		t.Fatalf("status %s", s)
	}
}

func TestStatusChangesAreRecordedOnlyWhenTheyChange(t *testing.T) {
	ctx := context.Background()
	st := kycstore.New()
	tr := &kyc.Tracker{Profiles: st}
	_, _ = tr.RecordStep(ctx, "u1", kyc.StepIdentity, kyc.CheckPassed, "")
	_, _ = tr.RecordStep(ctx, "u1", kyc.StepIdentity, kyc.CheckPassed, "")
	_, _ = tr.RecordStep(ctx, "u1", kyc.StepLiveness, kyc.CheckPassed, "")
	got := st.Changes()
	want := []kycstore.Change{{UserID: "u1", From: "", To: "in_progress"}, {UserID: "u1", From: "in_progress", To: "approved"}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("changes %+v, want %+v", got, want)
	}
}

func TestInvalidInputIsRefused(t *testing.T) {
	tr := &kyc.Tracker{Profiles: kycstore.New()}
	for _, tc := range []struct {
		user string
		step kyc.Step
	}{{"", kyc.StepIdentity}, {"u1", "selfie"}, {"u1", ""}} {
		if _, err := tr.RecordStep(context.Background(), tc.user, tc.step, kyc.CheckPassed, ""); !errors.Is(err, kyc.ErrInvalidInput) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	if err := tr.RequireReverification(context.Background(), ""); !errors.Is(err, kyc.ErrInvalidInput) {
		t.Fatal(err)
	}
}

// An identity result and a liveness result for one user arriving together must
// both land. The store's atomic Update is what guarantees it.
func TestConcurrentStepsBothLand(t *testing.T) {
	for i := 0; i < 50; i++ {
		tr := &kyc.Tracker{Profiles: kycstore.New()}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = tr.RecordStep(context.Background(), "u1", kyc.StepIdentity, kyc.CheckPassed, "")
		}()
		go func() {
			defer wg.Done()
			_, _ = tr.RecordStep(context.Background(), "u1", kyc.StepLiveness, kyc.CheckPassed, "")
		}()
		wg.Wait()
		if s, _ := tr.Status(context.Background(), "u1"); s != kyc.Approved {
			t.Fatalf("round %d: status %s", i, s)
		}
	}
}
