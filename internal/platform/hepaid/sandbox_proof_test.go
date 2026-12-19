package hepaid_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"paysplit/internal/payment"
	"paysplit/internal/platform/hepaid"
	"paysplit/internal/salaryacct"
)

// Sandbox proof for HePaid. These tests call the real HePaid TEST server with
// your own key, so they run only through
//
//	make live-hepaid     (reads .env)
//
// and each one logs what HePaid actually answered. They refuse to run with a
// live key.
//
// Needs HEPAID_BASE_URL and HEPAID_SECRET_KEY (hp_test_sk_…). Optional:
//
//	HEPAID_TEST_BANK_CODE, HEPAID_TEST_ACCOUNT   an account to resolve and pay (both required for the transfer test)
//	LIVE_BVN                                     a test BVN for the salary account (default: the docs' sample)
//	LIVE_TRANSFER=yes                            also send a ₦100 TEST transfer and wait for its final state
func liveHepaid(t *testing.T) *hepaid.Client {
	t.Helper()
	if os.Getenv("LIVE_SANDBOX") != "yes" {
		t.Skip("live HePaid checks run only through make live-hepaid")
	}
	key := os.Getenv("HEPAID_SECRET_KEY")
	if key == "" {
		t.Skip("HEPAID_SECRET_KEY not set")
	}
	if !strings.HasPrefix(key, "hp_test_sk_") {
		t.Fatal("refusing to run live checks: HEPAID_SECRET_KEY is not a test secret key (hp_test_sk_…)")
	}
	c, err := hepaid.NewClient(hepaid.Config{BaseURL: os.Getenv("HEPAID_BASE_URL"), SecretKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLiveNameEnquiry(t *testing.T) {
	c := liveHepaid(t)
	bank, acct := os.Getenv("HEPAID_TEST_BANK_CODE"), os.Getenv("HEPAID_TEST_ACCOUNT")
	if bank == "" || acct == "" {
		t.Skip("HEPAID_TEST_BANK_CODE and HEPAID_TEST_ACCOUNT not set")
	}
	name, err := c.ResolveAccount(context.Background(), bank, acct)
	if err != nil {
		t.Fatalf("a real account must resolve: %v (HePaid said: %q)", err, hepaid.Detail(err))
	}
	t.Logf("resolved bank %s account %s to name %q", bank, acct, name)

	_, err = c.ResolveAccount(context.Background(), bank, "0000000001")
	t.Logf("made-up account: err=%v detail=%q notFound=%v", err, hepaid.Detail(err), errors.Is(err, payment.ErrAccountNotFound))
	if !errors.Is(err, payment.ErrAccountNotFound) {
		t.Errorf("a made-up account must answer ErrAccountNotFound")
	}
}

func TestLiveSalaryAccount(t *testing.T) {
	c := liveHepaid(t)
	bvn := os.Getenv("LIVE_BVN")
	if bvn == "" {
		bvn = "22222222222" // the sample in HePaid's documentation
	}
	ref := fmt.Sprintf("probe-va-%d", time.Now().UnixNano())
	rq := salaryacct.ReserveRequest{
		Reference: ref, AccountName: "PaySplit Probe", CustomerName: "PaySplit Probe",
		CustomerEmail: fmt.Sprintf("probe+%d@example.com", time.Now().UnixNano()), BVN: bvn,
	}
	a, err := c.Reserve(context.Background(), rq)
	if err != nil {
		t.Fatalf("reserve: %v (HePaid said: %q)", err, hepaid.Detail(err))
	}
	t.Logf("account: bank %s (%s) number %s name %q", a.BankCode, a.BankName, a.Number, a.AccountName)
	// The same reference again must give the same account, with no new one made.
	b, err := c.Reserve(context.Background(), rq)
	if err != nil {
		t.Fatalf("second reserve: %v (HePaid said: %q)", err, hepaid.Detail(err))
	}
	if a != b {
		t.Errorf("a repeated reference gave a different account: %+v vs %+v", a, b)
	}
}

func TestLiveTransfer(t *testing.T) {
	c := liveHepaid(t)
	if os.Getenv("LIVE_TRANSFER") != "yes" {
		t.Skip("set LIVE_TRANSFER=yes to send a ₦100 test transfer")
	}
	bank, acct := os.Getenv("HEPAID_TEST_BANK_CODE"), os.Getenv("HEPAID_TEST_ACCOUNT")
	if bank == "" || acct == "" {
		t.Skip("HEPAID_TEST_BANK_CODE and HEPAID_TEST_ACCOUNT not set")
	}
	ctx := context.Background()
	name, err := c.ResolveAccount(ctx, bank, acct)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	ref := fmt.Sprintf("probe-%d", time.Now().Unix())
	rq := payment.TransferRequest{
		Reference: ref, Amount: 10000, Narration: "PaySplit probe",
		Destination: payment.Destination{BankCode: bank, AccountNumber: acct, AccountName: name},
	}
	st, err := c.Transfer(ctx, rq)
	if err != nil {
		t.Fatalf("transfer: %v (HePaid said: %q)", err, hepaid.Detail(err))
	}
	t.Logf("first answer: %+v", st)

	// The same reference again must not send money twice.
	again, err := c.Transfer(ctx, rq)
	t.Logf("repeat with the same reference: %+v err=%v detail=%q", again, err, hepaid.Detail(err))

	deadline := time.Now().Add(60 * time.Second)
	for st.State == payment.StatePending && time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		if st, err = c.TransferStatus(ctx, ref); err != nil {
			t.Fatalf("status: %v", err)
		}
	}
	t.Logf("final: %+v", st)
	if st.State != payment.StateSuccessful {
		t.Errorf("state = %s, want successful", st.State)
	}
	if _, err := c.TransferStatus(ctx, "probe-never-sent-"+ref); !errors.Is(err, payment.ErrNotFound) {
		t.Errorf("an unknown reference must be ErrNotFound, got %v", err)
	}
}
