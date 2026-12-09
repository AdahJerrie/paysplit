package kyc

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// fake is a stand-in for any vendor. It proves the service needs only the interface.
type fake struct {
	res   Result
	err   error
	calls int
}

func (f *fake) StartKYC(context.Context, Request) (Result, error) { f.calls++; return f.res, f.err }
func (f *fake) GetStatus(context.Context, string, Step) (Result, error) {
	return f.res, f.err
}
func (f *fake) HandleWebhook(context.Context, http.Header, []byte) (Event, error) {
	return Event{}, f.err
}

var _ Provider = (*fake)(nil)

func req() Request { return Request{UserID: "u1", IDType: BVN, IDNumber: "22222222222"} }

func TestStartIdentity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		res     Result
		err     error
		want    Status
		wantErr error
	}{
		{"successful", Result{Check: CheckPassed, ProviderRef: "r1"}, nil, InProgress, nil},
		{"failed", Result{Check: CheckFailed}, nil, Rejected, nil},
		{"missing identifier", Result{Check: CheckNotFound}, nil, ActionRequired, nil},
		{"vendor still deciding", Result{Check: CheckPending}, nil, PendingReview, nil},
		{"unknown answer is not success", Result{Check: "weird"}, nil, PendingReview, nil},
		{"unavailable", Result{}, ErrUnavailable, "", ErrUnavailable},
		{"unavailable, wrapped", Result{}, errors.Join(errors.New("timeout"), ErrUnavailable), "", ErrUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NewService(&fake{res: tc.res, err: tc.err}).StartIdentity(context.Background(), req())
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err %v, want %v", err, tc.wantErr)
			}
			if got.Status != tc.want {
				t.Fatalf("status %q, want %q", got.Status, tc.want)
			}
			if strings.Contains(got.Reason, "22222222222") {
				t.Fatal("reason leaks the identifier")
			}
		})
	}
}

func TestUnavailableDoesNotRejectOrApprove(t *testing.T) {
	t.Parallel()
	got, _ := NewService(&fake{err: ErrUnavailable}).StartIdentity(context.Background(), req())
	if got.Status == Rejected || got.Status == Approved || CanDisburse(got.Status) {
		t.Fatalf("outage produced %q", got.Status)
	}
}

func TestBadInputNeverReachesTheVendor(t *testing.T) {
	t.Parallel()
	for name, r := range map[string]Request{
		"no user":      {IDType: BVN, IDNumber: "22222222222"},
		"short number": {UserID: "u", IDType: BVN, IDNumber: "123"},
		"letters":      {UserID: "u", IDType: NIN, IDNumber: "1234567890a"},
		"unknown type": {UserID: "u", IDType: "passport", IDNumber: "22222222222"},
		"empty number": {UserID: "u", IDType: BVN},
	} {
		f := &fake{res: Result{Check: CheckPassed}}
		if _, err := NewService(f).StartIdentity(context.Background(), r); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: got %v", name, err)
		}
		if f.calls != 0 {
			t.Fatalf("%s: vendor was called", name)
		}
	}
}

func TestOverall(t *testing.T) {
	t.Parallel()
	const none Check = ""
	cases := []struct {
		id, live Check
		want     Status
	}{
		{CheckPassed, CheckPassed, Approved},
		{CheckPassed, none, InProgress},
		{CheckPassed, CheckPending, PendingReview},
		{CheckPassed, CheckFailed, Rejected},
		{CheckFailed, none, Rejected},
		{CheckNotFound, none, ActionRequired},
		{CheckPending, none, PendingReview},
		{none, none, NotStarted},
		{none, CheckPassed, NotStarted}, // liveness alone never approves
		{CheckPassed, "weird", InProgress},
	}
	for _, tc := range cases {
		if got := Overall(tc.id, tc.live); got != tc.want {
			t.Errorf("Overall(%q,%q) = %q, want %q", tc.id, tc.live, got, tc.want)
		}
	}
}

func TestOnlyApprovedCanDisburse(t *testing.T) {
	t.Parallel()
	for _, s := range []Status{NotStarted, InProgress, PendingReview, ActionRequired, Rejected, ReverificationRequired} {
		if CanDisburse(s) {
			t.Errorf("%q can disburse", s)
		}
	}
	if !CanDisburse(Approved) {
		t.Error("approved cannot disburse")
	}
}
