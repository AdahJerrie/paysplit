package ledger

import (
	"errors"
	"testing"

	"paysplit/internal/money"
)

func TestJournalsBalanceAndBalancesAreSums(t *testing.T) {
	t.Parallel()
	const (
		psp      = "psp"
		salary   = "salary"
		wallet   = "wallet"
		inFlight = "flight"
	)
	amount := money.Kobo(60_000_000)

	payin, err := PayIn(psp, salary, amount)
	if err != nil {
		t.Fatal(err)
	}
	alloc, err := AllocateToWallet(salary, wallet, 20_000_000)
	if err != nil {
		t.Fatal(err)
	}
	start, err := StartPayout(salary, inFlight, 10_000_000)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := ConfirmPayout(inFlight, psp, 10_000_000)
	if err != nil {
		t.Fatal(err)
	}

	var all []Posting
	all = append(all, payin...)
	all = append(all, alloc...)
	all = append(all, start...)
	all = append(all, ok...)

	pspBal, err := Balance(NormalAsset, filter(all, psp))
	if err != nil {
		t.Fatal(err)
	}
	salBal, err := Balance(NormalLiability, filter(all, salary))
	if err != nil {
		t.Fatal(err)
	}
	walBal, err := Balance(NormalLiability, filter(all, wallet))
	if err != nil {
		t.Fatal(err)
	}
	flyBal, err := Balance(NormalLiability, filter(all, inFlight))
	if err != nil {
		t.Fatal(err)
	}
	// Asset 60m in, 10m out. Salary 60m - 20m - 10m. Wallet 20m. In-flight closed.
	if pspBal != 50_000_000 || salBal != 30_000_000 || walBal != 20_000_000 || flyBal != 0 {
		t.Fatalf("psp %d salary %d wallet %d flight %d", pspBal, salBal, walBal, flyBal)
	}
	if pspBal != salBal+walBal+flyBal {
		t.Fatalf("liabilities do not equal psp asset")
	}
}

func TestFailedPayoutRestoresSalaryWithoutEditingHistory(t *testing.T) {
	t.Parallel()
	start, err := StartPayout("salary", "flight", 5_000)
	if err != nil {
		t.Fatal(err)
	}
	rev, err := FailPayout("flight", "salary", 5_000)
	if err != nil {
		t.Fatal(err)
	}
	combined := append(append([]Posting{}, start...), rev...)
	if len(combined) != 4 {
		t.Fatalf("reversal must append, got %d postings", len(combined))
	}
	sal, err := Balance(NormalLiability, filter(combined, "salary"))
	if err != nil {
		t.Fatal(err)
	}
	fly, err := Balance(NormalLiability, filter(combined, "flight"))
	if err != nil {
		t.Fatal(err)
	}
	if sal != 0 || fly != 0 {
		t.Fatalf("salary %d flight %d", sal, fly)
	}
}

// A payout that was confirmed and then reversed by the provider leaves the
// books where they started, with all three journals still in the history.
func TestReversedPayoutRestoresSalaryAndPSPWithoutEditingHistory(t *testing.T) {
	t.Parallel()
	start, _ := StartPayout("salary", "flight", 5_000)
	confirm, _ := ConfirmPayout("flight", "psp", 5_000)
	rev, err := ReversePayout("psp", "salary", 5_000)
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(rev); err != nil {
		t.Fatal(err)
	}
	all := append(append(append([]Posting{}, start...), confirm...), rev...)
	if len(all) != 6 {
		t.Fatalf("history must only grow, got %d postings", len(all))
	}
	// The salary account started with 10_000 of liability before the payout.
	pre, _ := PayIn("psp", "salary", 10_000)
	sal, _ := Balance(NormalLiability, filter(append(pre, all...), "salary"))
	fly, _ := Balance(NormalLiability, filter(all, "flight"))
	psp, _ := Balance(NormalAsset, filter(append(pre, all...), "psp"))
	if sal != 10_000 || fly != 0 || psp != 10_000 {
		t.Fatalf("salary %d flight %d psp %d", sal, fly, psp)
	}
}

func TestRejectsUnbalancedAndNonIntegerShape(t *testing.T) {
	t.Parallel()
	err := Validate([]Posting{
		{AccountID: "a", Direction: Debit, Amount: 10, Currency: money.CurrencyNGN},
		{AccountID: "b", Direction: Credit, Amount: 9, Currency: money.CurrencyNGN},
	})
	if !errors.Is(err, ErrUnbalanced) {
		t.Fatalf("got %v", err)
	}
	if _, err := PayIn("psp", "salary", 0); err == nil {
		t.Fatal("expected zero amount to fail")
	}
}

func filter(all []Posting, account string) []Posting {
	var out []Posting
	for _, p := range all {
		if p.AccountID == account {
			out = append(out, p)
		}
	}
	return out
}
