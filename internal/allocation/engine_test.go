package allocation

import (
	"testing"
	"time"

	"paysplit/internal/money"
)

func naira(n int64) money.Kobo { return money.Kobo(n * 100) }

func TestBriefExampleConservesSalary(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rules := []Rule{
		rule("tithe", DestinationBeneficiary, "b-tithe", "Tithe", MethodPercentage, 0, 1000, 1, base),
		rule("mother", DestinationBeneficiary, "b-mother", "Mother", MethodFixed, naira(100_000), 0, 2, base.Add(time.Minute)),
		rule("brother", DestinationBeneficiary, "b-brother", "Brother", MethodFixed, naira(50_000), 0, 3, base.Add(2*time.Minute)),
		rule("savings", DestinationWallet, "w-save", "Savings", MethodFixed, naira(200_000), 0, 4, base.Add(3*time.Minute)),
	}
	got, err := Execute(naira(600_000), rules)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusSuccessful {
		t.Fatalf("status %s", got.Status)
	}
	if got.Allocated != naira(410_000) || got.Remainder != naira(190_000) {
		t.Fatalf("allocated %d remainder %d", got.Allocated, got.Remainder)
	}
	if got.WalletTotal != naira(200_000) || got.BeneficiaryTotal != naira(210_000) {
		t.Fatalf("wallet %d beneficiary %d", got.WalletTotal, got.BeneficiaryTotal)
	}
	if got.Lines[0].Allocated != naira(60_000) {
		t.Fatalf("tithe %d", got.Lines[0].Allocated)
	}
}

func TestPercentageUsesOriginalSalaryNotRemainder(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rules := []Rule{
		rule("rent", DestinationWallet, "w", "Rent", MethodFixed, naira(80_000), 0, 1, base),
		rule("tithe", DestinationBeneficiary, "b", "Tithe", MethodPercentage, 0, 1000, 2, base),
	}
	got, err := Execute(naira(100_000), rules)
	if err != nil {
		t.Fatal(err)
	}
	// 10% of the original 100,000 is 10,000, even though 80,000 already moved.
	if got.Lines[1].Requested != naira(10_000) || got.Lines[1].Status != LineAllocated {
		t.Fatalf("tithe line %+v", got.Lines[1])
	}
	if got.Remainder != naira(10_000) {
		t.Fatalf("remainder %d", got.Remainder)
	}
}

func TestShortRuleIsSkippedAndLaterRulesContinue(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rules := []Rule{
		rule("savings", DestinationWallet, "w", "Savings", MethodFixed, naira(200_000), 0, 1, base),
		rule("brother", DestinationBeneficiary, "b1", "Brother", MethodFixed, naira(50_000), 0, 2, base),
		rule("tithe", DestinationBeneficiary, "b2", "Tithe", MethodPercentage, 0, 1000, 3, base),
		rule("mother", DestinationBeneficiary, "b3", "Mother", MethodFixed, naira(100_000), 0, 4, base),
	}
	got, err := Execute(naira(100_000), rules)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusPartiallyCompleted {
		t.Fatalf("status %s", got.Status)
	}
	assertLine(t, got.Lines[0], LineSkippedInsufficientFunds, naira(200_000), 0)
	assertLine(t, got.Lines[1], LineAllocated, naira(50_000), naira(50_000))
	assertLine(t, got.Lines[2], LineAllocated, naira(10_000), naira(10_000))
	assertLine(t, got.Lines[3], LineSkippedInsufficientFunds, naira(100_000), 0)
	if got.Remainder != naira(40_000) || got.Allocated != naira(60_000) {
		t.Fatalf("allocated %d remainder %d", got.Allocated, got.Remainder)
	}
}

func TestAllSkippedIsFailed(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rules := []Rule{rule("rent", DestinationWallet, "w", "Rent", MethodFixed, naira(50_000), 0, 1, base)}
	got, err := Execute(naira(10_000), rules)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusFailed || got.Remainder != naira(10_000) {
		t.Fatalf("%+v", got)
	}
}

func TestEqualPriorityBreaksOnCreatedAt(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rules := []Rule{
		rule("later", DestinationWallet, "w2", "Later", MethodFixed, naira(80), 0, 1, base.Add(time.Hour)),
		rule("earlier", DestinationWallet, "w1", "Earlier", MethodFixed, naira(80), 0, 1, base),
	}
	got, err := Execute(naira(100), rules)
	if err != nil {
		t.Fatal(err)
	}
	if got.Lines[0].Rule.ID != "earlier" || got.Lines[0].Status != LineAllocated {
		t.Fatalf("first line %+v", got.Lines[0])
	}
	if got.Lines[1].Rule.ID != "later" || got.Lines[1].Status != LineSkippedInsufficientFunds {
		t.Fatalf("second line %+v", got.Lines[1])
	}
}

func TestNoRulesLeavesSalaryUntouched(t *testing.T) {
	t.Parallel()
	got, err := Execute(naira(600_000), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusSuccessful || got.Remainder != naira(600_000) || len(got.Lines) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestInputOrderDoesNotMatter(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := rule("a", DestinationWallet, "w", "A", MethodFixed, naira(10), 0, 2, base)
	b := rule("b", DestinationBeneficiary, "b", "B", MethodFixed, naira(10), 0, 1, base)
	left, err := Execute(naira(100), []Rule{a, b})
	if err != nil {
		t.Fatal(err)
	}
	right, err := Execute(naira(100), []Rule{b, a})
	if err != nil {
		t.Fatal(err)
	}
	if left.Lines[0].Rule.ID != "b" || right.Lines[0].Rule.ID != "b" {
		t.Fatalf("order not deterministic: %s %s", left.Lines[0].Rule.ID, right.Lines[0].Rule.ID)
	}
}

func rule(id string, dest DestinationType, destID, name string, method Method, amount money.Kobo, bps, priority int, at time.Time) Rule {
	return Rule{
		ID: id, Name: name, DestinationType: dest, DestinationID: destID, DestinationLabel: name,
		Method: method, Amount: amount, BPS: bps, Priority: priority, CreatedAt: at,
	}
}

func assertLine(t *testing.T, line Line, status LineStatus, requested, allocated money.Kobo) {
	t.Helper()
	if line.Status != status || line.Requested != requested || line.Allocated != allocated {
		t.Fatalf("line %s: got status %s requested %d allocated %d", line.Rule.ID, line.Status, line.Requested, line.Allocated)
	}
}
