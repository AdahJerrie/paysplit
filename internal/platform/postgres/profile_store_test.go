package postgres_test

import (
	"testing"

	"paysplit/internal/platform/postgres"
	"paysplit/internal/profile"
)

func TestProfileStoreSavesReplacesAndScopesToTheUser(t *testing.T) {
	f := newKYCFixture(t)
	me, other := f.newUser(t), f.newUser(t)
	st := postgres.NewProfileStore(f.pool)

	if _, found, err := st.Get(f.ctx, me); err != nil || found {
		t.Fatalf("new user has no profile: %v %v", found, err)
	}
	must(t, st.Save(f.ctx, me, profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: 25}))
	got, found, err := st.Get(f.ctx, me)
	if err != nil || !found || got.ExpectedSalaryDay != 25 || got.Phone != "+2348012345678" || got.Country != "NG" {
		t.Fatalf("%+v %v %v", got, found, err)
	}
	must(t, st.Save(f.ctx, me, profile.Profile{Country: "GB", Phone: "+447911123456"}))
	got, _, _ = st.Get(f.ctx, me)
	if got.Country != "GB" || got.ExpectedSalaryDay != 0 {
		t.Fatalf("replace should clear the day: %+v", got)
	}
	if _, found, _ := st.Get(f.ctx, other); found {
		t.Fatal("profile leaked to another user")
	}
	if err := st.Save(f.ctx, other, profile.Profile{Country: "NG", Phone: "08012345678"}); err == nil {
		t.Fatal("the table should refuse a phone that is not E.164")
	}
}

func TestDashboardBalancesComeFromTheLedger(t *testing.T) {
	f := newKYCFixture(t)
	me := f.newUser(t)
	st := postgres.NewHistoryStore(f.pool)
	if n, err := st.SalaryBalance(f.ctx, me); err != nil || n != 0 {
		t.Fatalf("empty salary balance: %d %v", n, err)
	}
	if n, err := st.WalletTotal(f.ctx, me); err != nil || n != 0 {
		t.Fatalf("empty wallet total: %d %v", n, err)
	}
}
