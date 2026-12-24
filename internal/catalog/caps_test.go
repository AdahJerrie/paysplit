package catalog_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"paysplit/internal/catalog"
)

func TestWalletsAreCappedPerUser(t *testing.T) {
	e := newEnv(t)
	e.svc.MaxWallets = 3
	for _, n := range []string{"a", "b", "c"} {
		e.wallet(t, e.me, n)
	}
	_, err := e.svc.CreateWallet(context.Background(), e.me, catalog.WalletInput{Name: "d", Category: catalog.WalletSavings})
	var ce *catalog.ConflictError
	if !errors.As(err, &ce) || !strings.Contains(ce.Reason, "at most 3 wallets") {
		t.Fatalf("over the cap: %v", err)
	}
	// Another user is not affected, and a freed slot can be used again.
	e.wallet(t, e.as("u2"), "mine")
	ws, _ := e.svc.ListWallets(context.Background(), e.me)
	if err := e.svc.DeleteWallet(context.Background(), e.me, ws[0].ID); err != nil {
		t.Fatal(err)
	}
	e.wallet(t, e.me, "d")
}

func TestBeneficiariesAreCappedBeforeAnyNameEnquiry(t *testing.T) {
	e := newEnv(t)
	e.svc.MaxBeneficiaries = 2
	e.ben(t, e.me, "one")
	e.ben(t, e.me, "two")
	asked := e.names.calls
	_, err := e.svc.CreateBeneficiary(context.Background(), e.me, catalog.BeneficiaryInput{Name: "three", Category: catalog.BenFamily,
		BankCode: "058", BankName: "GTBank", AccountNumber: "0123456789"})
	var ce *catalog.ConflictError
	if !errors.As(err, &ce) || !strings.Contains(ce.Reason, "at most 2 beneficiaries") {
		t.Fatalf("over the cap: %v", err)
	}
	if e.names.calls != asked {
		t.Fatal("the bank was asked about an account that could not be saved")
	}
	if got := countAction(e.log, "beneficiary_added"); got != 2 {
		t.Fatalf("audit says %d added", got)
	}
	e.ben(t, e.as("u2"), "other user")
}

func TestNoCapMeansNoLimit(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 30; i++ {
		e.wallet(t, e.me, "w"+string(rune('a'+i)))
	}
}
