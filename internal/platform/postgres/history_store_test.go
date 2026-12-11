package postgres_test

import (
	"fmt"
	"testing"
	"time"

	"paysplit/internal/history"
	"paysplit/internal/identity"
	"paysplit/internal/platform/postgres"
)

// seedCredit inserts a credit for a user, optionally with an execution.
func (f kycFixture) seedCredit(t *testing.T, uid string, amount int64, settled time.Time, execStatus string) (creditID, execID string) {
	t.Helper()
	ref := fmt.Sprintf("hist-%d-%d", amount, settled.UnixNano())
	must(t, f.pool.QueryRow(f.ctx,
		`INSERT INTO salary_credits (user_id, provider, provider_reference, amount_kobo, settled_at)
		 VALUES ($1, 'monnify', $2, $3, $4) RETURNING id`, uid, ref+uid, amount, settled).Scan(&creditID))
	if execStatus == "" {
		return creditID, ""
	}
	must(t, f.pool.QueryRow(f.ctx,
		`INSERT INTO split_executions (salary_credit_id, source, status, completed_at)
		 VALUES ($1, 'automatic', $2, CASE WHEN $2 = 'pending' THEN NULL ELSE now() END) RETURNING id`, creditID, execStatus).Scan(&execID))
	return creditID, execID
}

func (f kycFixture) seedLine(t *testing.T, execID, destType, destID string, prio int, requested, available int64, status string) {
	t.Helper()
	_, err := f.pool.Exec(f.ctx,
		`INSERT INTO execution_lines (execution_id, rule_id, destination_type, destination_id, priority, requested_kobo, available_kobo, status, idempotency_key, completed_at)
		 VALUES ($1, gen_random_uuid(), $2, $3, $4, $5, $6, $7, $8, CASE WHEN $7 = 'pending' THEN NULL ELSE now() END)`,
		execID, destType, destID, prio, requested, available, status, fmt.Sprintf("hist-line-%s-%d", execID, prio))
	must(t, err)
}

func TestHistoryStoreReturnsOnlyTheUsersCreditsNewestFirstWithTheirLines(t *testing.T) {
	f := newKYCFixture(t)
	me, other := f.newUser(t), f.newUser(t)
	st := postgres.NewHistoryStore(f.pool)
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

	// A wallet with a name, so the destination can be shown.
	walletID, err := postgres.CreateUserAccount(f.ctx, f.pool, me, postgres.AccountWallet)
	must(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO wallets (id, user_id, name, category) VALUES ($1, $2, 'Rent pot', 'rent')`, walletID, me)
	must(t, err)

	old, _ := f.seedCredit(t, me, 20_000_000, base, "")                                   // never split
	mid, midExec := f.seedCredit(t, me, 30_000_000, base.Add(24*time.Hour), "successful") // split
	f.seedLine(t, midExec, "wallet", walletID, 2, 6_000_000, 30_000_000, "successful")
	f.seedLine(t, midExec, "beneficiary", "00000000-0000-0000-0000-0000000000aa", 1, 10_000_000, 30_000_000, "pending")
	f.seedLine(t, midExec, "wallet", walletID, 3, 90_000_000, 14_000_000, "skipped_insufficient_funds")
	_, otherExec := f.seedCredit(t, other, 99_000_000, base.Add(48*time.Hour), "successful")
	f.seedLine(t, otherExec, "wallet", walletID, 1, 1_000_000, 99_000_000, "successful")

	rows, err := st.ListCredits(f.ctx, me, 10, 0)
	must(t, err)
	if len(rows) != 2 || rows[0].ID != mid || rows[1].ID != old {
		t.Fatalf("want newest first and only mine: %+v", rows)
	}
	if rows[0].ExecutionID != midExec || rows[0].Status != "successful" || rows[0].Source != "automatic" || rows[1].ExecutionID != "" || rows[1].Status != "" {
		t.Fatalf("executions: %+v", rows)
	}
	if rows[0].AmountKobo != 30_000_000 || !rows[0].SettledAt.Equal(base.Add(24*time.Hour)) {
		t.Fatalf("amount or time: %+v", rows[0])
	}

	// Paging.
	page, err := st.ListCredits(f.ctx, me, 1, 1)
	must(t, err)
	if len(page) != 1 || page[0].ID != old {
		t.Fatalf("second page: %+v", page)
	}

	lines, err := st.ListLines(f.ctx, me, []string{midExec})
	must(t, err)
	if len(lines) != 3 || lines[0].Priority != 1 || lines[1].Priority != 2 || lines[2].Priority != 3 {
		t.Fatalf("lines should come in priority order: %+v", lines)
	}
	if lines[1].DestinationName != "Rent pot" || lines[1].Status != "successful" || lines[1].CompletedAt == nil || lines[1].RequestedKobo != 6_000_000 {
		t.Fatalf("wallet line: %+v", lines[1])
	}
	if lines[0].DestinationName != "" || lines[0].Status != "pending" || lines[0].CompletedAt != nil {
		t.Fatalf("a destination that cannot be named stays visible with an empty name: %+v", lines[0])
	}
	if lines[2].Status != "skipped_insufficient_funds" || lines[2].AvailableKobo != 14_000_000 {
		t.Fatalf("skipped line: %+v", lines[2])
	}

	// Asking for another user's execution returns nothing.
	if got, err := st.ListLines(f.ctx, me, []string{otherExec}); err != nil || len(got) != 0 {
		t.Fatalf("another user's lines leaked: %+v %v", got, err)
	}
	if got, err := st.ListLines(f.ctx, other, []string{midExec}); err != nil || len(got) != 0 {
		t.Fatalf("my lines leaked to another user: %+v %v", got, err)
	}

	// The service on top of the real store.
	pg, err := (&history.Service{Store: st}).List(f.ctx, identity.Principal{UserID: me}, 20, 0)
	must(t, err)
	if len(pg.Credits) != 2 || pg.Credits[0].AllocatedKobo != 16_000_000 || pg.Credits[0].RemainderKobo != 14_000_000 || pg.Credits[1].Status != history.NotSplit {
		t.Fatalf("%+v", pg)
	}
}

func TestUnsplitCreditsAreTheUsersOwnWithNoExecutionOldestFirst(t *testing.T) {
	f := newKYCFixture(t)
	me, other := f.newUser(t), f.newUser(t)
	st := postgres.NewHistoryStore(f.pool)
	base := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)

	newer, _ := f.seedCredit(t, me, 2_000_000, base.Add(48*time.Hour), "")
	older, _ := f.seedCredit(t, me, 1_000_000, base, "")
	f.seedCredit(t, me, 3_000_000, base.Add(24*time.Hour), "successful") // already split
	f.seedCredit(t, other, 9_000_000, base, "")                          // someone else's

	got, err := st.Unsplit(f.ctx, me)
	must(t, err)
	if len(got) != 2 || got[0].ID != older || got[1].ID != newer || got[0].Amount != 1_000_000 || !got[0].SettledAt.Equal(base) {
		t.Fatalf("%+v", got)
	}
	if none, err := st.Unsplit(f.ctx, f.newUser(t)); err != nil || len(none) != 0 {
		t.Fatalf("%+v %v", none, err)
	}
}
