package postgres_test

import (
	"testing"
	"time"

	"paysplit/internal/platform/postgres"
	"paysplit/internal/transactions"
)

func TestTransactionStoreFlatListFiltersSearchAndOwnership(t *testing.T) {
	f := newKYCFixture(t)
	me, other := f.newUser(t), f.newUser(t)
	st := postgres.NewTransactionStore(f.pool)
	base := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)

	walletID, err := postgres.CreateUserAccount(f.ctx, f.pool, me, postgres.AccountWallet)
	must(t, err)
	_, err = f.pool.Exec(f.ctx, `INSERT INTO wallets (id, user_id, name, category) VALUES ($1, $2, '100% Rent_pot', 'rent')`, walletID, me)
	must(t, err)

	credit, exec := f.seedCredit(t, me, 30_000_000, base, "partially_completed")
	f.seedLine(t, exec, "wallet", walletID, 1, 6_000_000, 30_000_000, "successful")
	f.seedLine(t, exec, "beneficiary", "00000000-0000-0000-0000-0000000000aa", 2, 10_000_000, 24_000_000, "pending")
	f.seedLine(t, exec, "wallet", walletID, 3, 90_000_000, 14_000_000, "skipped_insufficient_funds")
	_, otherExec := f.seedCredit(t, other, 99_000_000, base.Add(time.Hour), "successful")
	f.seedLine(t, otherExec, "wallet", walletID, 1, 1_000_000, 99_000_000, "successful")

	all, err := st.List(f.ctx, me, transactions.Query{}, 50, 0)
	must(t, err)
	if len(all) != 3 {
		t.Fatalf("a credit and two lines (skipped is not a transaction), mine only: %+v", all)
	}
	var credTx, walTx, benTx transactions.Tx
	for _, x := range all {
		switch x.Type {
		case "salary_received":
			credTx = x
		case "wallet_allocation":
			walTx = x
		case "beneficiary_transfer":
			benTx = x
		}
	}
	if credTx.ID != "cr_"+credit || credTx.AmountKobo != 30_000_000 || credTx.Status != "successful" || !credTx.OccurredAt.Equal(base) {
		t.Fatalf("%+v", credTx)
	}
	if walTx.Description != "Allocation to 100% Rent_pot" || walTx.DestinationName != "100% Rent_pot" || walTx.CreditID != credit || walTx.ExecutionID != exec || walTx.AmountKobo != 6_000_000 || len(walTx.Reference) != 35 || walTx.Reference[:3] != "ps_" {
		t.Fatalf("%+v", walTx)
	}
	if benTx.Status != "pending" || benTx.Description != "Transfer to removed destination" {
		t.Fatalf("%+v", benTx)
	}

	// Filters.
	if got, _ := st.List(f.ctx, me, transactions.Query{Type: "salary_received"}, 50, 0); len(got) != 1 {
		t.Fatalf("type: %+v", got)
	}
	if got, _ := st.List(f.ctx, me, transactions.Query{Status: "pending"}, 50, 0); len(got) != 1 || got[0].Type != "beneficiary_transfer" {
		t.Fatalf("status: %+v", got)
	}
	if got, _ := st.List(f.ctx, me, transactions.Query{DestinationID: walletID}, 50, 0); len(got) != 1 || got[0].Type != "wallet_allocation" {
		t.Fatalf("destination: %+v", got)
	}
	from, until := base.Add(-time.Hour), base.Add(time.Hour)
	if got, _ := st.List(f.ctx, me, transactions.Query{Type: "salary_received", From: &from, Until: &until}, 50, 0); len(got) != 1 {
		t.Fatalf("date range: %+v", got)
	}
	until = base.Add(-30 * time.Minute)
	if got, _ := st.List(f.ctx, me, transactions.Query{Type: "salary_received", From: &from, Until: &until}, 50, 0); len(got) != 0 {
		t.Fatalf("range before the credit should be empty: %+v", got)
	}

	// Search treats % and _ as plain characters.
	if got, _ := st.List(f.ctx, me, transactions.Query{Search: "100% rent_"}, 50, 0); len(got) != 1 {
		t.Fatalf("literal search: %+v", got)
	}
	if got, _ := st.List(f.ctx, me, transactions.Query{Search: "%"}, 50, 0); len(got) != 1 {
		t.Fatalf("a lone %% must match only descriptions that contain it, got %d", len(got))
	}
	if got, _ := st.List(f.ctx, me, transactions.Query{Search: "1_0"}, 50, 0); len(got) != 0 {
		t.Fatalf("_ must not act as a wildcard: %+v", got)
	}
	if got, _ := st.List(f.ctx, me, transactions.Query{Search: walTx.Reference[:12]}, 50, 0); len(got) != 1 {
		t.Fatalf("reference search: %+v", got)
	}

	// Detail and ownership.
	if got, err := st.Get(f.ctx, me, walTx.ID); err != nil || got.Reference != walTx.Reference {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := st.Get(f.ctx, other, walTx.ID); err != transactions.ErrNotFound {
		t.Fatalf("another user's transaction must be not found, got %v", err)
	}
	if _, err := st.Get(f.ctx, me, "ln_nope"); err != transactions.ErrNotFound {
		t.Fatalf("%v", err)
	}
	if _, err := st.Get(f.ctx, me, ""); err != transactions.ErrNotFound {
		t.Fatalf("%v", err)
	}
}
