package postgres_test

import (
	"errors"
	"sync"
	"testing"

	"paysplit/internal/allocation"
	"paysplit/internal/money"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/split"
	"paysplit/internal/transactions"
)

// leftoverFixture pays ₦600,000 in under a ₦100k bank rule and a ₦200k
// savings rule, then fails the bank transfer: ₦300k stays as remainder and
// ₦100k comes back, so ₦400,000 sits in the salary account and no execution
// can ever touch it again through the credit.
func leftoverFixture(t *testing.T) *whFixture {
	t.Helper()
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	_, err = w.send(disb("FAILED_DISBURSEMENT", w.transferRef(t, w.creditID(t, txRef))))
	must(t, err)
	wantBooks(t, w.books(t), 400_000, 0, 200_000, 0)
	return w
}

func TestBalanceRunSplitsTheLeftoverSalaryBalance(t *testing.T) {
	w := leftoverFixture(t)
	res, err := w.svc.ExecuteBalance(w.ctx, w.user, 400_000*100, w.rules)
	must(t, err)
	if res.Status != split.StatusPending { // the bank line waits for the provider
		t.Fatalf("status %s", res.Status)
	}
	// Salary 400k -> bank 100k in flight, savings +200k, 100k left.
	wantBooks(t, w.books(t), 100_000, 100_000, 400_000, 0)

	var src string
	must(t, w.pool.QueryRow(w.ctx, `SELECT source FROM split_executions WHERE id=$1`, res.ExecutionID).Scan(&src))
	if src != "manual" {
		t.Fatalf("source %s, want manual", src)
	}
	// The run is traceable to its source funds and is not income.
	if n := w.count(t, `SELECT count(*) FROM salary_credits c JOIN split_executions e ON e.salary_credit_id=c.id
		WHERE e.id=$1 AND c.provider=$2 AND c.amount_kobo=40000000`, res.ExecutionID, split.BalanceProvider); n != 1 {
		t.Fatal("balance run has no credit row of its own")
	}
	if n := w.count(t, `SELECT count(*) FROM journals WHERE reference LIKE 'payin:%' AND reference LIKE '%' || $1 || '%'`, w.user); n > 1 {
		t.Fatalf("a balance run must not post a pay-in journal (found %d)", n)
	}
	// Salary-received lists leave it out: one credit, the real one.
	list, err := postgres.NewTransactionStore(w.pool).List(w.ctx, w.user, transactions.Query{Type: "salary_received"}, 50, 0)
	must(t, err)
	if len(list) != 1 {
		t.Fatalf("salary received rows = %d, want 1", len(list))
	}
	// The run's own lines are visible, with their own references.
	all, err := postgres.NewTransactionStore(w.pool).List(w.ctx, w.user, transactions.Query{}, 50, 0)
	must(t, err)
	if len(all) < 4 {
		t.Fatalf("transactions = %d", len(all))
	}
}

func TestBalanceRunPercentagesAreOfTheAmountBeingSplit(t *testing.T) {
	w := leftoverFixture(t)
	half := w.rule(t, 1, allocation.DestinationWallet, w.savings, allocation.MethodPercentage, 0, 5000)
	_, err := w.svc.ExecuteBalance(w.ctx, w.user, 400_000*100, []allocation.Rule{half})
	must(t, err)
	// 50% of ₦400,000 = ₦200,000, not 50% of the original ₦600,000.
	wantBooks(t, w.books(t), 200_000, 0, 400_000, 0)
}

// Two Run Now confirmations at once must not allocate the same money twice.
func TestConcurrentBalanceRunsAllocateTheMoneyOnce(t *testing.T) {
	w := leftoverFixture(t)
	const n = 4
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := w.svc.ExecuteBalance(w.ctx, w.user, 400_000*100, w.rules)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	ok, changed := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, split.ErrBalanceChanged):
			changed++
		default:
			t.Fatalf("unexpected error %v", err)
		}
	}
	if ok != 1 || changed != n-1 {
		t.Fatalf("succeeded %d, balance changed %d", ok, changed)
	}
	wantBooks(t, w.books(t), 100_000, 100_000, 400_000, 0)
	if got := w.books(t)[0]; got < 0 {
		t.Fatalf("salary account went negative: %d", got)
	}
}

func TestBalanceRunWaitsForCreditsThatAreNotSplitYet(t *testing.T) {
	w := leftoverFixture(t)
	w.rules = nil // the next salary arrives while the user has no active rules
	_, err := w.send(w.payInBody("MNFY|"+w.uuid(t), "300000.00"))
	must(t, err)
	w.rules = []allocation.Rule{w.bank}
	_, err = w.svc.ExecuteBalance(w.ctx, w.user, 700_000*100, w.rules)
	if !errors.Is(err, split.ErrUnsplitCreditsFirst) {
		t.Fatalf("got %v", err)
	}
	wantBooks(t, w.books(t), 700_000, 0, 200_000, 0)
}

func TestBalanceRunRefusesAChangedOrEmptyBalance(t *testing.T) {
	w := leftoverFixture(t)
	if _, err := w.svc.ExecuteBalance(w.ctx, w.user, 399_999*100, w.rules); !errors.Is(err, split.ErrBalanceChanged) {
		t.Fatalf("stale amount: %v", err)
	}
	wantBooks(t, w.books(t), 400_000, 0, 200_000, 0)

	empty := newSvcFixture(t)
	if _, err := empty.svc.ExecuteBalance(empty.ctx, empty.user, money.Kobo(100), []allocation.Rule{empty.toWallet(t, 1, empty.savings, 1)}); !errors.Is(err, split.ErrNoBalance) {
		t.Fatalf("empty balance: %v", err)
	}
}

func TestSalaryFundsReportsBalanceAndWaitingCredits(t *testing.T) {
	w := leftoverFixture(t)
	bal, unsplit, err := w.svc.SalaryFunds(w.ctx, w.user)
	must(t, err)
	if bal != 400_000*100 || unsplit != 0 {
		t.Fatalf("balance %d unsplit %d", bal, unsplit)
	}
}
