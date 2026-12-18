package monnify_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"paysplit/internal/payment"
	"paysplit/internal/platform/monnify"
	"paysplit/internal/salaryacct"
)

// Sandbox proof for fix 7. These tests call the real Monnify SANDBOX with your
// own keys, so they are skipped unless MONNIFY_API_KEY is set. Run them with
//
//	make live            (reads .env)
//
// and paste the whole output back. Each test logs what Monnify actually
// answered, which is the point: the name enquiry, the reserved account and the
// transfer request were built from Monnify's documentation and fake servers.
//
// Needs MONNIFY_BASE_URL (a sandbox address), MONNIFY_API_KEY, MONNIFY_SECRET_KEY,
// MONNIFY_SOURCE_ACCOUNT, MONNIFY_CONTRACT_CODE. Optional:
//
//	LIVE_ENQUIRY_ACCOUNT, LIVE_ENQUIRY_BANK   an account to look up (default: Monnify's documented sandbox sample)
//	LIVE_BVN                                  a sandbox BVN to send with the reserved account (none is sent when unset)
//	LIVE_TRANSFER=yes                         also send a ₦10 SANDBOX transfer (stays pending while OTP is on)
func liveClient(t *testing.T) *monnify.Client {
	t.Helper()
	if os.Getenv("LIVE_SANDBOX") != "yes" {
		t.Skip("live sandbox checks run only through make live")
	}
	if os.Getenv("MONNIFY_API_KEY") == "" {
		t.Skip("MONNIFY_API_KEY not set")
	}
	base := os.Getenv("MONNIFY_BASE_URL")
	if base == "" {
		base = "https://sandbox.monnify.com"
	}
	if u := base; len(u) < 8 || !contains(u, "sandbox") {
		t.Fatalf("refusing to run live checks against %q: it is not a sandbox address", base)
	}
	c, err := monnify.NewClient(monnify.Config{
		BaseURL: base, APIKey: os.Getenv("MONNIFY_API_KEY"), SecretKey: os.Getenv("MONNIFY_SECRET_KEY"),
		SourceAccountNumber: os.Getenv("MONNIFY_SOURCE_ACCOUNT"), ContractCode: os.Getenv("MONNIFY_CONTRACT_CODE"), Async: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func nonce(t *testing.T) string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func TestLiveNameEnquiry(t *testing.T) {
	c := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	acct, bank := envOr("LIVE_ENQUIRY_ACCOUNT", "0068687503"), envOr("LIVE_ENQUIRY_BANK", "232")
	name, err := c.ResolveAccount(ctx, bank, acct)
	if err != nil {
		t.Fatalf("name enquiry failed: %v\n  Monnify says: %q", err, monnify.Detail(err))
	}
	t.Logf("OK: bank %s account %s resolved to %q", bank, acct, name)

	_, err = c.ResolveAccount(ctx, bank, "0000000000")
	t.Logf("a made-up account answered: %v (not-found=%v) Monnify says: %q", err, errorsIs(err, payment.ErrAccountNotFound), monnify.Detail(err))
}

func errorsIs(err, target error) bool {
	for err != nil {
		if err == target {
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestLiveReservedAccount(t *testing.T) {
	c := liveClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	ref := "live-" + nonce(t)
	// Monnify allows one reserved account per customer email (error R42), so
	// every run uses a fresh address.
	email := "livecheck+" + ref + "@example.com"
	req := salaryacct.ReserveRequest{
		Reference: ref, AccountName: "PaySplit Live Check", CustomerName: "PaySplit Live Check",
		CustomerEmail: email, BVN: os.Getenv("LIVE_BVN"),
	}
	if req.BVN == "" {
		t.Log("no LIVE_BVN set: the request carries no BVN")
	}
	acct, err := c.Reserve(ctx, req)
	if err != nil {
		t.Fatalf("reserve failed: %v\n  Monnify says: %q", err, monnify.Detail(err))
	}
	t.Logf("OK: reserved %s at %s (%s) for reference %s", acct.Number, acct.BankName, acct.BankCode, ref)

	again, err := c.Reserve(ctx, req)
	if err != nil || again.Number != acct.Number {
		t.Fatalf("a repeated reference must return the same account: %+v %v", again, err)
	}
	t.Log("OK: a repeated reference returned the same account")
}

func TestLiveTransferRequest(t *testing.T) {
	c := liveClient(t)
	if os.Getenv("LIVE_TRANSFER") != "yes" {
		t.Skip("set LIVE_TRANSFER=yes to send a ₦10 sandbox transfer")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	bank, acct := envOr("LIVE_ENQUIRY_BANK", "232"), envOr("LIVE_ENQUIRY_ACCOUNT", "0068687503")
	name, err := c.ResolveAccount(ctx, bank, acct)
	if err != nil {
		t.Fatalf("name enquiry failed: %v", err)
	}
	ref := "live-" + nonce(t)
	st, err := c.Transfer(ctx, payment.TransferRequest{
		Reference: ref, Amount: 1000, Narration: "PaySplit live check",
		Destination: payment.Destination{BankCode: bank, AccountNumber: acct, AccountName: name},
	})
	if err != nil {
		t.Fatalf("transfer request failed: %v\n  Monnify says: %q", err, monnify.Detail(err))
	}
	t.Logf("transfer %s accepted: state=%s detail=%q", ref, st.State, st.Detail)
	switch st.State {
	case payment.StateSuccessful:
		t.Log("PROVEN: a sandbox transfer completed (OTP is off).")
	case payment.StatePending:
		t.Log("NOT COMPLETED: the transfer is waiting (Monnify's OTP step is on). The request itself is proven; completion is not.")
	default:
		t.Fatalf("unexpected state %s", st.State)
	}
	again, err := c.TransferStatus(ctx, ref)
	t.Logf("status lookup: %+v err=%v", again, err)
}
