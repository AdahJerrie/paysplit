package monnify_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"paysplit/internal/payment"
	"paysplit/internal/platform/monnify"
)

// Live check against the Monnify SANDBOX. It sends no money: it logs in and
// asks about a reference that cannot exist. It exists to settle one thing the
// docs do not say: what the status endpoint returns for an unknown reference.
// Skipped unless MONNIFY_API_KEY is set.
//
//	MONNIFY_BASE_URL (default https://sandbox.monnify.com)
//	MONNIFY_API_KEY, MONNIFY_SECRET_KEY, MONNIFY_SOURCE_ACCOUNT
func TestLiveSandboxLoginAndUnknownReference(t *testing.T) {
	key := os.Getenv("MONNIFY_API_KEY")
	if os.Getenv("LIVE_SANDBOX") != "yes" || key == "" {
		t.Skip("live sandbox checks run only through make live, with MONNIFY_API_KEY set")
	}
	base := os.Getenv("MONNIFY_BASE_URL")
	if base == "" {
		base = "https://sandbox.monnify.com"
	}
	c, err := monnify.NewClient(monnify.Config{
		BaseURL: base, APIKey: key, SecretKey: os.Getenv("MONNIFY_SECRET_KEY"),
		SourceAccountNumber: os.Getenv("MONNIFY_SOURCE_ACCOUNT"), Async: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err = c.TransferStatus(ctx, "ps_00000000000000000000000000000000")
	switch {
	case errors.Is(err, payment.ErrNotFound):
		t.Log("OK: an unknown reference is reported as not found (D02)")
	case err != nil:
		// Login worked if the error is about the status call; either way, this
		// is the shape the docs omit. Paste the line below back to the developer.
		t.Fatalf("unknown reference did not map to ErrNotFound: %v", err)
	default:
		t.Fatal("an unknown reference unexpectedly returned a status")
	}
}
