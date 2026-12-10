package postgres_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/split"
)

// Each test makes its own user and accounts, so tests do not share balances.
// Like the other DB tests, they never clean up: the ledger is insert-only.

type fixedNow time.Time

func (c fixedNow) Now() time.Time { return time.Time(c) }

type svcFixture struct {
	ctx              context.Context
	pool             *pgxpool.Pool
	q                *sqlcgen.Queries
	user, psp        string
	salary, inFlight string
	savings, rent    string
	store            *postgres.SplitStore
	svc              *split.Service
}

func newSvcFixture(t *testing.T) svcFixture {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL must be set in CI")
		}
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	must(t, err)
	t.Cleanup(pool.Close)

	f := svcFixture{ctx: ctx, pool: pool, q: sqlcgen.New(pool)}
	must(t, pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&f.user))
	f.psp, err = postgres.PSPAccountID(ctx, pool)
	must(t, err)
	for kind, dst := range map[postgres.AccountKind]*string{
		postgres.AccountSalary: &f.salary, postgres.AccountInFlight: &f.inFlight, postgres.AccountWallet: &f.savings,
	} {
		*dst, err = postgres.CreateUserAccount(ctx, pool, f.user, kind)
		must(t, err)
	}
	f.rent, err = postgres.CreateUserAccount(ctx, pool, f.user, postgres.AccountWallet)
	must(t, err)

	f.store = postgres.NewSplitStore(pool)
	f.svc = split.NewService(f.store, fixedNow(time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)))
	return f
}

func (f svcFixture) uuid(t *testing.T) string {
	t.Helper()
	var id string
	must(t, f.pool.QueryRow(f.ctx, `SELECT gen_random_uuid()::text`).Scan(&id))
	return id
}

// credit makes a settled credit and posts its pay-in, as webhook ingestion will in Phase 5.
func (f svcFixture) credit(t *testing.T, salaryNaira int64) sqlcgen.SalaryCredit {
	t.Helper()
	amount := money.Kobo(salaryNaira) * 100
	c, err := f.q.InsertSalaryCredit(f.ctx, sqlcgen.InsertSalaryCreditParams{
		UserID: f.user, Provider: "monnify", ProviderReference: "ref-" + f.uuid(t),
		AmountKobo: int64(amount), SettledAt: tstz(time.Now()),
	})
	must(t, err)
	payIn, err := ledger.PayIn(f.psp, f.salary, amount)
	must(t, err)
	must(t, postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		return postgres.PostJournal(f.ctx, tx, "payin:"+c.ID, postgres.EventPayIn, payIn)
	}))
	return c
}

func (f svcFixture) rule(t *testing.T, prio int, dt allocation.DestinationType, dest string, m allocation.Method, amountNaira int64, bps int) allocation.Rule {
	t.Helper()
	return allocation.Rule{
		ID: f.uuid(t), Name: "rule", DestinationType: dt, DestinationID: dest, Method: m,
		Amount: money.Kobo(amountNaira) * 100, BPS: bps, Priority: prio,
		CreatedAt: time.Date(2026, 12, 1, 0, prio, 0, 0, time.UTC),
	}
}

func (f svcFixture) toWallet(t *testing.T, prio int, wallet string, naira int64) allocation.Rule {
	return f.rule(t, prio, allocation.DestinationWallet, wallet, allocation.MethodFixed, naira, 0)
}

func (f svcFixture) toBank(t *testing.T, prio int, naira int64) allocation.Rule {
	return f.rule(t, prio, allocation.DestinationBeneficiary, f.uuid(t), allocation.MethodFixed, naira, 0)
}

func (f svcFixture) bal(t *testing.T, account string) money.Kobo {
	t.Helper()
	b, err := postgres.AccountBalance(f.ctx, f.pool, account)
	must(t, err)
	return b
}

// books is salary, in-flight, savings and rent, in that order.
func (f svcFixture) books(t *testing.T) [4]money.Kobo {
	t.Helper()
	return [4]money.Kobo{f.bal(t, f.salary), f.bal(t, f.inFlight), f.bal(t, f.savings), f.bal(t, f.rent)}
}

func wantBooks(t *testing.T, got [4]money.Kobo, salary, inFlight, savings, rent int64) {
	t.Helper()
	want := [4]money.Kobo{money.Kobo(salary) * 100, money.Kobo(inFlight) * 100, money.Kobo(savings) * 100, money.Kobo(rent) * 100}
	if got != want {
		t.Fatalf("salary/in-flight/savings/rent = %v, want %v (kobo)", got, want)
	}
}

func TestServiceSixHundredThousand(t *testing.T) {
	f := newSvcFixture(t)
	credit := f.credit(t, 600_000)
	tithe := f.rule(t, 1, allocation.DestinationBeneficiary, f.uuid(t), allocation.MethodPercentage, 0, 1000)
	rules := []allocation.Rule{tithe, f.toBank(t, 2, 100_000), f.toBank(t, 3, 50_000), f.toWallet(t, 4, f.savings, 200_000)}

	res, err := f.svc.Execute(f.ctx, credit.ID, rules, split.TriggerAutomatic)
	must(t, err)
	if res.Status != split.StatusPending {
		t.Fatalf("status %s, want pending while transfers are outstanding", res.Status)
	}

	// Savings posted at once; ₦210k reserved in flight; the rest stays in salary.
	books := f.books(t)
	wantBooks(t, books, 190_000, 210_000, 200_000, 0)
	if books[0]+books[1]+books[2]+books[3] != money.Kobo(credit.AmountKobo) {
		t.Fatal("the books do not add back up to the credit")
	}

	exec, err := f.q.GetExecutionByCredit(f.ctx, credit.ID)
	must(t, err)
	if exec.ID != res.ExecutionID || exec.Status != "pending" || exec.CompletedAt.Valid || exec.Source != "automatic" {
		t.Fatalf("execution row %+v", exec)
	}
	lines, err := f.q.ListExecutionLines(f.ctx, exec.ID)
	must(t, err)
	if len(lines) != 4 {
		t.Fatalf("%d lines", len(lines))
	}
	counts := map[string]int{}
	for i, l := range lines {
		counts[l.Status]++
		key, err := split.LineIdempotencyKey(credit.ID, l.RuleID)
		must(t, err)
		if l.IdempotencyKey != key {
			t.Errorf("line key %q, want %q", l.IdempotencyKey, key)
		}
		if l.Priority != int16(i+1) {
			t.Errorf("line %d has priority %d", i, l.Priority)
		}
	}
	if counts["pending"] != 3 || counts["successful"] != 1 {
		t.Fatalf("line statuses %v", counts)
	}
}

func TestServiceShortfallIsPartiallyCompleted(t *testing.T) {
	f := newSvcFixture(t)
	credit := f.credit(t, 300_000)
	skipped := f.toBank(t, 2, 150_000) // only ₦100k left: skipped, never partly paid
	rules := []allocation.Rule{f.toWallet(t, 1, f.savings, 200_000), skipped, f.toWallet(t, 3, f.rent, 50_000)}

	res, err := f.svc.Execute(f.ctx, credit.ID, rules, split.TriggerManual)
	must(t, err)
	if res.Status != split.StatusPartiallyCompleted {
		t.Fatalf("status %s", res.Status)
	}
	wantBooks(t, f.books(t), 50_000, 0, 200_000, 50_000)

	exec, err := f.q.GetExecutionByCredit(f.ctx, credit.ID)
	must(t, err)
	if exec.Status != "partially_completed" || !exec.CompletedAt.Valid || exec.Source != "manual" {
		t.Fatalf("execution row %+v", exec)
	}
	key, _ := split.LineIdempotencyKey(credit.ID, skipped.ID)
	line, err := f.q.GetExecutionLineByIdempotencyKey(f.ctx, key)
	must(t, err)
	if line.Status != "skipped_insufficient_funds" || line.RequestedKobo != 15_000_000 || line.AvailableKobo != 10_000_000 {
		t.Fatalf("skipped line %+v", line)
	}
}

func TestServiceNeverSplitsACreditTwice(t *testing.T) {
	f := newSvcFixture(t)
	credit := f.credit(t, 600_000)
	rules := []allocation.Rule{f.toBank(t, 1, 100_000), f.toWallet(t, 2, f.savings, 200_000)}
	_, err := f.svc.Execute(f.ctx, credit.ID, rules, split.TriggerAutomatic)
	must(t, err)
	before := f.books(t)

	for _, trig := range []split.Trigger{split.TriggerAutomatic, split.TriggerManual} {
		_, err := f.svc.Execute(f.ctx, credit.ID, rules, trig)
		if !errors.Is(err, split.ErrAlreadyExecuted) {
			t.Fatalf("%s replay: got %v, want ErrAlreadyExecuted", trig, err)
		}
	}
	if after := f.books(t); after != before {
		t.Fatalf("a refused replay moved money: %v -> %v", before, after)
	}
}

// Many attempts at once on one credit: the unique constraint lets exactly one
// through, and the others fail cleanly with nothing written.
func TestServiceRaceSplitsOnce(t *testing.T) {
	f := newSvcFixture(t)
	credit := f.credit(t, 600_000)
	rules := []allocation.Rule{f.toBank(t, 1, 100_000), f.toWallet(t, 2, f.savings, 200_000)}

	const racers = 8
	errs := make([]error, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = f.svc.Execute(f.ctx, credit.ID, rules, split.TriggerAutomatic)
		}()
	}
	close(start)
	wg.Wait()

	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, split.ErrAlreadyExecuted):
			t.Fatalf("a loser must fail with ErrAlreadyExecuted, got %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d attempts succeeded, want exactly 1", won)
	}
	wantBooks(t, f.books(t), 300_000, 100_000, 200_000, 0)

	exec, err := f.q.GetExecutionByCredit(f.ctx, credit.ID)
	must(t, err)
	lines, err := f.q.ListExecutionLines(f.ctx, exec.ID)
	must(t, err)
	if len(lines) != 2 {
		t.Fatalf("%d lines, want 2", len(lines))
	}
}

var errInjected = errors.New("injected failure")

// failingStore makes the nth journal post of a transaction fail.
type failingStore struct {
	split.Store
	failOn int
}

func (s failingStore) InTx(ctx context.Context, fn func(split.Tx) error) error {
	return s.Store.InTx(ctx, func(tx split.Tx) error {
		return fn(&failingTx{Tx: tx, failOn: s.failOn})
	})
}

type failingTx struct {
	split.Tx
	failOn, posts int
}

func (t *failingTx) PostJournal(ctx context.Context, ref string, ev split.JournalEvent, ps []ledger.Posting) error {
	t.posts++
	if t.posts == t.failOn {
		return errInjected
	}
	return t.Tx.PostJournal(ctx, ref, ev, ps)
}

// A failure after the execution, two lines and one journal are written leaves
// nothing behind, and the same credit can then be split normally.
func TestServiceRollsBackEverythingOnFailure(t *testing.T) {
	f := newSvcFixture(t)
	credit := f.credit(t, 600_000)
	first := f.toWallet(t, 1, f.savings, 200_000)
	rules := []allocation.Rule{first, f.toBank(t, 2, 100_000), f.toWallet(t, 3, f.rent, 50_000)}
	before := f.books(t)

	broken := split.NewService(failingStore{Store: f.store, failOn: 2}, fixedNow(time.Now()))
	_, err := broken.Execute(f.ctx, credit.ID, rules, split.TriggerAutomatic)
	if !errors.Is(err, errInjected) {
		t.Fatalf("got %v", err)
	}

	if _, err := f.q.GetExecutionByCredit(f.ctx, credit.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an execution row survived the rollback: %v", err)
	}
	key, _ := split.LineIdempotencyKey(credit.ID, first.ID)
	if _, err := f.q.GetExecutionLineByIdempotencyKey(f.ctx, key); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a line survived the rollback: %v", err)
	}
	var journals int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM journals WHERE reference LIKE $1`, key+"%").Scan(&journals))
	if journals != 0 {
		t.Fatalf("%d journals survived the rollback", journals)
	}
	if after := f.books(t); after != before {
		t.Fatalf("balances moved: %v -> %v", before, after)
	}

	// Nothing was left to collide with.
	res, err := f.svc.Execute(f.ctx, credit.ID, rules, split.TriggerAutomatic)
	must(t, err)
	if res.Status != split.StatusPending {
		t.Fatalf("status %s", res.Status)
	}
	wantBooks(t, f.books(t), 250_000, 100_000, 200_000, 50_000)
}

func TestServiceRefusesAnotherUsersWallet(t *testing.T) {
	f := newSvcFixture(t)
	other := newSvcFixture(t)
	credit := f.credit(t, 100_000)
	before := f.books(t)

	rules := []allocation.Rule{f.toWallet(t, 1, f.savings, 10_000), f.toWallet(t, 2, other.savings, 10_000)}
	_, err := f.svc.Execute(f.ctx, credit.ID, rules, split.TriggerAutomatic)
	if !errors.Is(err, split.ErrUnknownWallet) {
		t.Fatalf("got %v, want ErrUnknownWallet", err)
	}
	if _, err := f.q.GetExecutionByCredit(f.ctx, credit.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an execution was written: %v", err)
	}
	if after := f.books(t); after != before || other.bal(t, other.savings) != 0 {
		t.Fatal("money moved")
	}
}

func TestServiceUnknownCredit(t *testing.T) {
	f := newSvcFixture(t)
	_, err := f.svc.Execute(f.ctx, f.uuid(t), nil, split.TriggerAutomatic)
	if !errors.Is(err, split.ErrCreditNotFound) {
		t.Fatalf("got %v", err)
	}
}
