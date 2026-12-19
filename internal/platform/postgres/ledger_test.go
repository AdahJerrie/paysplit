package postgres_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/platform/postgres"
)

// These tests share one insert-only database and one PSP account,
// so they do not use t.Parallel and they compare balance changes.

type fixture struct {
	ctx                 context.Context
	pool                *pgxpool.Pool
	psp, salary, wallet string
}

func setup(t *testing.T) fixture {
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

	f := fixture{ctx: ctx, pool: pool}
	user := newID(t, f)
	f.psp, err = postgres.PSPAccountID(ctx, pool)
	must(t, err)
	f.salary, err = postgres.CreateUserAccount(ctx, pool, user, postgres.AccountSalary)
	must(t, err)
	f.wallet, err = postgres.CreateUserAccount(ctx, pool, user, postgres.AccountWallet)
	must(t, err)
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newID(t *testing.T, f fixture) string {
	t.Helper()
	var id string
	must(t, f.pool.QueryRow(f.ctx, `SELECT gen_random_uuid()::text`).Scan(&id))
	return id
}

func balance(t *testing.T, f fixture, account string) money.Kobo {
	t.Helper()
	b, err := postgres.AccountBalance(f.ctx, f.pool, account)
	must(t, err)
	return b
}

func post(f fixture, ref string, event postgres.Event, p []ledger.Posting) error {
	return postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		return postgres.PostJournal(f.ctx, tx, ref, event, p)
	})
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != code {
		t.Fatalf("want SQLSTATE %s, got %v", code, err)
	}
}

func TestBalancesComeFromPostings(t *testing.T) {
	f := setup(t)
	pspBefore := balance(t, f, f.psp)

	payIn, err := ledger.PayIn(f.psp, f.salary, 60_000_000)
	must(t, err)
	must(t, post(f, newID(t, f), postgres.EventPayIn, payIn))

	alloc, err := ledger.AllocateToWallet(f.salary, f.wallet, 20_000_000)
	must(t, err)
	must(t, post(f, newID(t, f), postgres.EventWalletAllocation, alloc))

	if got := balance(t, f, f.psp) - pspBefore; got != 60_000_000 {
		t.Fatalf("psp change %d", got)
	}
	if s, w := balance(t, f, f.salary), balance(t, f, f.wallet); s != 40_000_000 || w != 20_000_000 {
		t.Fatalf("salary %d wallet %d", s, w)
	}
}

func TestDuplicateReferenceCreditsOnce(t *testing.T) {
	f := setup(t)
	ref := newID(t, f)
	payIn, err := ledger.PayIn(f.psp, f.salary, 5_000)
	must(t, err)
	must(t, post(f, ref, postgres.EventPayIn, payIn))

	if err := post(f, ref, postgres.EventPayIn, payIn); !errors.Is(err, postgres.ErrDuplicateJournal) {
		t.Fatalf("want ErrDuplicateJournal, got %v", err)
	}
	if got := balance(t, f, f.salary); got != 5_000 {
		t.Fatalf("salary %d", got)
	}
}

// Raw SQL skips the Go validation, proving the database protects itself.
func TestTriggerRejectsBadJournals(t *testing.T) {
	f := setup(t)
	type line struct {
		account, direction string
		amount             int64
	}
	cases := map[string][]line{
		"unbalanced":  {{f.psp, "debit", 100}, {f.salary, "credit", 99}},
		"one sided":   {{f.psp, "debit", 100}},
		"no postings": nil,
	}
	for name, lines := range cases {
		t.Run(name, func(t *testing.T) {
			ref := newID(t, f)
			err := postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error {
				var id string
				if err := tx.QueryRow(f.ctx,
					`INSERT INTO journals (reference, event) VALUES ($1, 'pay_in') RETURNING id::text`,
					ref).Scan(&id); err != nil {
					return err
				}
				for _, l := range lines {
					if _, err := tx.Exec(f.ctx,
						`INSERT INTO postings (journal_id, account_id, direction, amount_kobo, currency)
						 VALUES ($1, $2, $3, $4, 'NGN')`,
						id, l.account, l.direction, l.amount); err != nil {
						return err
					}
				}
				return nil
			})
			wantCode(t, err, "23514")

			var n int
			must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM journals WHERE reference = $1`, ref).Scan(&n))
			if n != 0 {
				t.Fatal("rejected journal was still saved")
			}
		})
	}
}

func TestLedgerIsInsertOnly(t *testing.T) {
	f := setup(t)
	payIn, err := ledger.PayIn(f.psp, f.salary, 100)
	must(t, err)
	must(t, post(f, newID(t, f), postgres.EventPayIn, payIn))

	for _, sql := range []string{
		`UPDATE postings SET amount_kobo = 1`,
		`DELETE FROM postings`,
		`TRUNCATE postings`,
		`UPDATE journals SET event = 'pay_in'`,
		`DELETE FROM ledger_accounts`,
	} {
		_, err := f.pool.Exec(f.ctx, sql)
		wantCode(t, err, "23001")
	}
}

func TestFailureRollsBackEveryJournal(t *testing.T) {
	f := setup(t)
	payIn, err := ledger.PayIn(f.psp, f.salary, 700)
	must(t, err)
	boom := errors.New("boom")

	err = postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		if err := postgres.PostJournal(f.ctx, tx, newID(t, f), postgres.EventPayIn, payIn); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	if got := balance(t, f, f.salary); got != 0 {
		t.Fatalf("salary %d after rollback", got)
	}
}

func TestSecondSalaryAccountRejected(t *testing.T) {
	f := setup(t)
	user := newID(t, f)
	_, err := postgres.CreateUserAccount(f.ctx, f.pool, user, postgres.AccountSalary)
	must(t, err)
	_, err = postgres.CreateUserAccount(f.ctx, f.pool, user, postgres.AccountSalary)
	wantCode(t, err, "23505")
}

// The ledger being insert-only still left one hole: a *balanced pair* of
// postings added to a journal that was committed long ago passes the balance
// check, because the journal still sums to zero. That would rewrite what a
// settled transaction says, so a posting may only join a journal being written
// in the same transaction.
func TestAPostingCannotJoinACommittedJournal(t *testing.T) {
	f := setup(t)
	ref := newID(t, f)
	payIn, err := ledger.PayIn(f.psp, f.salary, 7_000)
	must(t, err)
	must(t, post(f, ref, postgres.EventPayIn, payIn))

	var journalID string
	must(t, f.pool.QueryRow(f.ctx, `SELECT id::text FROM journals WHERE reference = $1`, ref).Scan(&journalID))
	salaryBefore := balance(t, f, f.salary)

	// A balanced pair, so only the new guard can refuse it.
	err = postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		for _, p := range []struct {
			account, direction string
		}{{f.psp, "debit"}, {f.salary, "credit"}} {
			if _, e := tx.Exec(f.ctx,
				`INSERT INTO postings (journal_id, account_id, direction, amount_kobo, currency)
				 VALUES ($1, $2, $3, 1000, 'NGN')`, journalID, p.account, p.direction); e != nil {
				return e
			}
		}
		return nil
	})
	wantCode(t, err, "23001")
	if got := balance(t, f, f.salary); got != salaryBefore {
		t.Fatalf("salary moved from %d to %d", salaryBefore, got)
	}
}

// A balance PaySplit holds for a person may never go below zero: that would say
// the person owes PaySplit money, which no flow in the product can produce. The
// check is deferred, so taking money out and putting it back inside one
// transaction is still fine.
func TestAUserAccountCannotBeOverdrawn(t *testing.T) {
	f := setup(t)
	payIn, err := ledger.PayIn(f.psp, f.salary, 5_000)
	must(t, err)
	must(t, post(f, newID(t, f), postgres.EventPayIn, payIn))
	salary := balance(t, f, f.salary)

	tooMuch, err := ledger.AllocateToWallet(f.salary, f.wallet, money.Kobo(salary)+1)
	must(t, err)
	wantCode(t, post(f, newID(t, f), postgres.EventWalletAllocation, tooMuch), "23514")
	if got := balance(t, f, f.salary); got != salary {
		t.Fatalf("salary moved from %d to %d", salary, got)
	}

	// Exactly the balance is allowed, and so is spending it and getting it back
	// before the transaction commits.
	all, err := ledger.AllocateToWallet(f.salary, f.wallet, money.Kobo(salary))
	must(t, err)
	must(t, post(f, newID(t, f), postgres.EventWalletAllocation, all))
	back, err := ledger.WalletToSalary(f.wallet, f.salary, money.Kobo(salary))
	must(t, err)
	out, err := ledger.AllocateToWallet(f.salary, f.wallet, money.Kobo(salary))
	must(t, err)
	ref1, ref2 := newID(t, f), newID(t, f)
	must(t, postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		if e := postgres.PostJournal(f.ctx, tx, ref1, postgres.EventWalletToSalary, back); e != nil {
			return e
		}
		return postgres.PostJournal(f.ctx, tx, ref2, postgres.EventWalletAllocation, out)
	}))
	if got := balance(t, f, f.salary); got != 0 {
		t.Fatalf("salary = %d, want 0", got)
	}
}

// The platform's own accounts are not covered: clearing swings either way by
// design (money is out with the provider between a payout and its confirmation).
func TestThePlatformAccountsAreNotCappedAtZero(t *testing.T) {
	f := setup(t)
	user := newID(t, f)
	inFlight, err := postgres.CreateUserAccount(f.ctx, f.pool, user, postgres.AccountInFlight)
	must(t, err)
	salary, err := postgres.CreateUserAccount(f.ctx, f.pool, user, postgres.AccountSalary)
	must(t, err)
	payIn, err := ledger.PayIn(f.psp, salary, 3_000)
	must(t, err)
	must(t, post(f, newID(t, f), postgres.EventPayIn, payIn))
	start, err := ledger.StartPayout(salary, inFlight, 3_000)
	must(t, err)
	must(t, post(f, newID(t, f), postgres.EventPayoutStarted, start))
	// Confirming debits in-flight and credits clearing, taking clearing below
	// what this test put in. It must be allowed.
	done, err := ledger.ConfirmPayout(inFlight, f.psp, 3_000)
	must(t, err)
	must(t, post(f, newID(t, f), postgres.EventPayoutConfirmed, done))
	if got := balance(t, f, inFlight); got != 0 {
		t.Fatalf("in-flight = %d", got)
	}
}

// Restoring a backup loads journals and postings with the timestamps the dump
// carries, and row triggers fire during COPY. The guard above must let that
// through, or a restore fails until somebody knows to disable the trigger.
func TestARestoreShapedLoadIsAccepted(t *testing.T) {
	f := setup(t)
	journalID, ref := newID(t, f), newID(t, f)
	const when = "2026-01-02T03:04:05Z"
	must(t, postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(f.ctx,
			`INSERT INTO journals (id, reference, event, created_at) VALUES ($1, $2, 'pay_in', $3)`,
			journalID, ref, when); err != nil {
			return err
		}
		for _, p := range []struct{ account, direction string }{{f.psp, "debit"}, {f.salary, "credit"}} {
			if _, err := tx.Exec(f.ctx,
				`INSERT INTO postings (journal_id, account_id, direction, amount_kobo, currency, created_at)
				 VALUES ($1, $2, $3, 2500, 'NGN', $4)`, journalID, p.account, p.direction, when); err != nil {
				return err
			}
		}
		return nil
	}))
	if got := balance(t, f, f.salary); got < 2500 {
		t.Fatalf("the restored postings did not land: salary = %d", got)
	}
}
