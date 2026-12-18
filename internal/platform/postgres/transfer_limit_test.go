package postgres_test

import (
	"strings"
	"sync"
	"testing"

	"paysplit/internal/allocation"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/split"
)

// age moves every line of one execution out of or inside the 24-hour window,
// or into a final status. The guard triggers forbid this by design, so the
// test switches the guard trigger off inside one transaction.
func (f svcFixture) rewrite(t *testing.T, set string, executionID string) {
	t.Helper()
	tx, err := f.pool.Begin(f.ctx)
	must(t, err)
	defer tx.Rollback(f.ctx)
	// The guard trigger forbids these edits, so switch it off for this one
	// transaction. (session_replication_role needs a superuser, which managed
	// databases such as Neon do not give; owning the table is enough here.)
	_, err = tx.Exec(f.ctx, `ALTER TABLE execution_lines DISABLE TRIGGER execution_lines_guard`)
	must(t, err)
	_, err = tx.Exec(f.ctx, `UPDATE execution_lines SET `+set+` WHERE execution_id = $1::uuid`, executionID)
	must(t, err)
	_, err = tx.Exec(f.ctx, `ALTER TABLE execution_lines ENABLE TRIGGER execution_lines_guard`)
	must(t, err)
	must(t, tx.Commit(f.ctx))
}

// skipReasons returns the stored reason of every line of an execution, "" for NULL.
func (f svcFixture) skipReasons(t *testing.T, executionID string) []string {
	t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT COALESCE(skip_reason, '') FROM execution_lines WHERE execution_id = $1::uuid ORDER BY priority`, executionID)
	must(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		must(t, rows.Scan(&s))
		out = append(out, s)
	}
	must(t, rows.Err())
	return out
}

func (f svcFixture) bankLineStatuses(t *testing.T, executionID string) []string {
	t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT status FROM execution_lines WHERE execution_id = $1::uuid ORDER BY priority`, executionID)
	must(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		must(t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func TestDailyLimitCountsOnlyLiveLinesOfTheLast24Hours(t *testing.T) {
	f := newSvcFixture(t)
	f.svc.WithLimits(0, 250_000*100)

	first, err := f.svc.Execute(f.ctx, f.credit(t, 600_000).ID, []allocation.Rule{f.toBank(t, 1, 200_000)}, split.TriggerAutomatic)
	must(t, err)
	if got := f.bankLineStatuses(t, first.ExecutionID); got[0] != "pending" {
		t.Fatalf("first transfer = %v", got)
	}

	// ₦200k is in flight, so only ₦50k of room is left today.
	second, err := f.svc.Execute(f.ctx, f.credit(t, 600_000).ID, []allocation.Rule{f.toBank(t, 1, 100_000)}, split.TriggerAutomatic)
	must(t, err)
	if got := f.bankLineStatuses(t, second.ExecutionID); got[0] != "skipped_insufficient_funds" {
		t.Fatalf("over the daily limit = %v", got)
	}
	if got := f.skipReasons(t, second.ExecutionID); got[0] != "transfer_limit" {
		t.Fatalf("a limit skip must say so: %q", got)
	}
	hl, err := postgres.NewHistoryStore(f.pool).ListLines(f.ctx, f.user, []string{second.ExecutionID})
	must(t, err)
	if len(hl) != 1 || hl[0].Status != "skipped_insufficient_funds" || hl[0].SkipReason != "transfer_limit" {
		t.Fatalf("history must show the reason: %+v", hl)
	}
	if got := f.skipReasons(t, first.ExecutionID); got[0] != "" {
		t.Fatalf("a sent line has no skip reason: %q", got)
	}
	var avail int64
	must(t, f.pool.QueryRow(f.ctx, `SELECT available_kobo FROM execution_lines WHERE execution_id = $1::uuid`, second.ExecutionID).Scan(&avail))
	if avail != 50_000*100 {
		t.Fatalf("the skipped line records the room left, got %d", avail)
	}
	// A skipped line moved no money, so it does not use up room either.
	third, err := f.svc.Execute(f.ctx, f.credit(t, 600_000).ID, []allocation.Rule{f.toBank(t, 1, 50_000)}, split.TriggerAutomatic)
	must(t, err)
	if got := f.bankLineStatuses(t, third.ExecutionID); got[0] != "pending" {
		t.Fatalf("exactly the room that was left = %v", got)
	}

	// Money that came back (failed) stops counting.
	f.rewrite(t, `status = 'failed', completed_at = now()`, first.ExecutionID)
	fourth, err := f.svc.Execute(f.ctx, f.credit(t, 600_000).ID, []allocation.Rule{f.toBank(t, 1, 190_000)}, split.TriggerAutomatic)
	must(t, err)
	if got := f.bankLineStatuses(t, fourth.ExecutionID); got[0] != "pending" {
		t.Fatalf("a failed transfer returns its room = %v", got)
	}

	// Lines older than 24 hours stop counting too.
	f.rewrite(t, `created_at = now() - interval '25 hours'`, third.ExecutionID)
	f.rewrite(t, `created_at = now() - interval '25 hours'`, fourth.ExecutionID)
	fifth, err := f.svc.Execute(f.ctx, f.credit(t, 600_000).ID, []allocation.Rule{f.toBank(t, 1, 250_000)}, split.TriggerAutomatic)
	must(t, err)
	if got := f.bankLineStatuses(t, fifth.ExecutionID); got[0] != "pending" {
		t.Fatalf("a new day starts empty = %v", got)
	}
}

func TestPerTransferLimitAppliesToBeneficiariesNotWallets(t *testing.T) {
	f := newSvcFixture(t)
	f.svc.WithLimits(100_000*100, 0)
	res, err := f.svc.Execute(f.ctx, f.credit(t, 600_000).ID,
		[]allocation.Rule{f.toWallet(t, 1, f.savings, 300_000), f.toBank(t, 2, 150_000), f.toBank(t, 3, 100_000)}, split.TriggerAutomatic)
	must(t, err)
	got := f.bankLineStatuses(t, res.ExecutionID)
	if got[0] != "successful" || got[1] != "skipped_insufficient_funds" || got[2] != "pending" {
		t.Fatalf("wallet unlimited, big transfer skipped, exact-limit transfer sent: %v", got)
	}
	// The skipped transfer left its money in the salary account.
	wantBooks(t, f.books(t), 200_000, 100_000, 300_000, 0)
}

// Several salaries of one user landing at once must not each see the same
// room. The per-user lock makes the limit checks run one at a time.
func TestConcurrentExecutionsCannotShareTheSameDailyRoom(t *testing.T) {
	f := newSvcFixture(t)
	f.svc.WithLimits(0, 250_000*100) // room for exactly two ₦100k transfers
	const n = 6
	type job struct {
		credit string
		rules  []allocation.Rule
	}
	jobs := make([]job, n)
	for i := range jobs {
		jobs[i] = job{f.credit(t, 600_000).ID, []allocation.Rule{f.toBank(t, 1, 100_000)}}
	}
	var wg sync.WaitGroup
	execs := make([]string, n)
	errs := make([]error, n)
	for i := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := f.svc.Execute(f.ctx, jobs[i].credit, jobs[i].rules, split.TriggerAutomatic)
			execs[i], errs[i] = r.ExecutionID, err
		}()
	}
	wg.Wait()
	sent := 0
	for i := range execs {
		must(t, errs[i])
		if f.bankLineStatuses(t, execs[i])[0] == "pending" {
			sent++
		}
	}
	if sent != 2 {
		t.Fatalf("%d of %d transfers went out; the limit allows exactly 2", sent, n)
	}
}

func TestAShortfallSkipSaysInsufficientFundsAndOnlySkippedLinesMayHaveAReason(t *testing.T) {
	f := newSvcFixture(t)
	res, err := f.svc.Execute(f.ctx, f.credit(t, 100_000).ID, []allocation.Rule{f.toBank(t, 1, 150_000)}, split.TriggerAutomatic)
	must(t, err)
	if got := f.skipReasons(t, res.ExecutionID); got[0] != "insufficient_funds" {
		t.Fatalf("shortfall reason = %q", got)
	}

	ok, err := f.svc.Execute(f.ctx, f.credit(t, 100_000).ID, []allocation.Rule{f.toBank(t, 1, 10_000)}, split.TriggerAutomatic)
	must(t, err)
	// The guard trigger is off for this transaction, so only the CHECK is tested.
	tx, err := f.pool.Begin(f.ctx)
	must(t, err)
	defer tx.Rollback(f.ctx)
	_, err = tx.Exec(f.ctx, `ALTER TABLE execution_lines DISABLE TRIGGER execution_lines_guard`)
	must(t, err)
	_, err = tx.Exec(f.ctx, `UPDATE execution_lines SET skip_reason = 'transfer_limit' WHERE execution_id = $1::uuid`, ok.ExecutionID)
	if err == nil || !strings.Contains(err.Error(), "execution_lines_skip_reason_check") {
		t.Fatalf("a pending line must not accept a skip reason: %v", err)
	}
}
