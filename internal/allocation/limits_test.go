package allocation_test

import (
	"errors"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/money"
)

const naira = money.Kobo(100)

var t0 = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

func bankRule(id string, prio int, n int64) allocation.Rule {
	return allocation.Rule{ID: id, Name: id, DestinationType: allocation.DestinationBeneficiary, DestinationID: "ben-" + id,
		Method: allocation.MethodFixed, Amount: money.Kobo(n) * naira, Priority: prio, CreatedAt: t0.Add(time.Duration(prio) * time.Minute)}
}

func walletRule(id string, prio int, n int64) allocation.Rule {
	r := bankRule(id, prio, n)
	r.DestinationType, r.DestinationID = allocation.DestinationWallet, "w-"+id
	return r
}

func TestLimits(t *testing.T) {
	type want struct {
		status    allocation.LineStatus
		reason    allocation.SkipReason
		available int64 // naira, checked only for skipped lines
	}
	const alloc, skip = allocation.LineAllocated, allocation.LineSkippedInsufficientFunds
	tests := []struct {
		name   string
		salary int64
		rules  []allocation.Rule
		lim    allocation.Limits
		want   map[string]want
	}{
		{"no limits behaves as before", 600_000,
			[]allocation.Rule{bankRule("a", 1, 500_000)}, allocation.Limits{},
			map[string]want{"a": {alloc, "", 0}}},
		{"over the per-transfer cap is skipped whole", 600_000,
			[]allocation.Rule{bankRule("a", 1, 150_000)}, allocation.Limits{PerTransfer: 100_000 * naira},
			map[string]want{"a": {skip, allocation.ReasonTransferLimit, 100_000}}},
		{"exactly at the cap passes", 600_000,
			[]allocation.Rule{bankRule("a", 1, 100_000)}, allocation.Limits{PerTransfer: 100_000 * naira},
			map[string]want{"a": {alloc, "", 0}}},
		{"one over the cap is skipped", 600_000,
			[]allocation.Rule{{ID: "a", Name: "a", DestinationType: allocation.DestinationBeneficiary, DestinationID: "b", Method: allocation.MethodFixed, Amount: 100_000*naira + 1, Priority: 1}},
			allocation.Limits{PerTransfer: 100_000 * naira},
			map[string]want{"a": {skip, allocation.ReasonTransferLimit, 100_000}}},
		{"a wallet is never limited", 600_000,
			[]allocation.Rule{walletRule("w", 1, 500_000)}, allocation.Limits{PerTransfer: 1 * naira, Daily: 1 * naira},
			map[string]want{"w": {alloc, "", 0}}},
		{"the next rule still runs after a limit skip", 600_000,
			[]allocation.Rule{bankRule("big", 1, 300_000), bankRule("small", 2, 50_000), walletRule("w", 3, 100_000)},
			allocation.Limits{PerTransfer: 100_000 * naira},
			map[string]want{"big": {skip, allocation.ReasonTransferLimit, 100_000}, "small": {alloc, "", 0}, "w": {alloc, "", 0}}},
		{"daily headroom counts what was already sent", 600_000,
			[]allocation.Rule{bankRule("a", 1, 80_000), bankRule("b", 2, 40_000)},
			allocation.Limits{Daily: 100_000 * naira, SentToday: 30_000 * naira},
			map[string]want{"a": {skip, allocation.ReasonTransferLimit, 70_000}, "b": {alloc, "", 0}}},
		{"daily headroom also counts earlier lines of the same run", 600_000,
			[]allocation.Rule{bankRule("a", 1, 60_000), bankRule("b", 2, 60_000), bankRule("c", 3, 40_000)},
			allocation.Limits{Daily: 100_000 * naira},
			map[string]want{"a": {alloc, "", 0}, "b": {skip, allocation.ReasonTransferLimit, 40_000}, "c": {alloc, "", 0}}},
		{"a spent day leaves no room", 600_000,
			[]allocation.Rule{bankRule("a", 1, 1_000)},
			allocation.Limits{Daily: 100_000 * naira, SentToday: 100_000 * naira},
			map[string]want{"a": {skip, allocation.ReasonTransferLimit, 0}}},
		{"sent more than the cap (limit lowered later) still leaves zero, never negative", 600_000,
			[]allocation.Rule{bankRule("a", 1, 1_000)},
			allocation.Limits{Daily: 100_000 * naira, SentToday: 250_000 * naira},
			map[string]want{"a": {skip, allocation.ReasonTransferLimit, 0}}},
		{"the tighter of the two caps wins", 600_000,
			[]allocation.Rule{bankRule("a", 1, 90_000)},
			allocation.Limits{PerTransfer: 100_000 * naira, Daily: 150_000 * naira, SentToday: 100_000 * naira},
			map[string]want{"a": {skip, allocation.ReasonTransferLimit, 50_000}}},
		{"short funds are reported as short even when over the limit too", 100_000,
			[]allocation.Rule{bankRule("a", 1, 150_000)}, allocation.Limits{PerTransfer: 100_000 * naira},
			map[string]want{"a": {skip, allocation.ReasonInsufficientFunds, 100_000}}},
		{"the PRD example under the default limits", 600_000,
			[]allocation.Rule{bankRule("mother", 1, 100_000), bankRule("brother", 2, 50_000), walletRule("savings", 3, 200_000)},
			allocation.Limits{PerTransfer: 1_000_000 * naira, Daily: 5_000_000 * naira},
			map[string]want{"mother": {alloc, "", 0}, "brother": {alloc, "", 0}, "savings": {alloc, "", 0}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := allocation.ExecuteWithLimits(money.Kobo(tc.salary)*naira, tc.rules, tc.lim)
			if err != nil {
				t.Fatal(err)
			}
			var total money.Kobo
			for _, l := range res.Lines {
				w, ok := tc.want[l.Rule.ID]
				if !ok {
					t.Fatalf("unexpected line %s", l.Rule.ID)
				}
				if l.Status != w.status || l.Reason != w.reason {
					t.Errorf("%s: status %s reason %q, want %s %q", l.Rule.ID, l.Status, l.Reason, w.status, w.reason)
				}
				if w.status == skip && l.Available != money.Kobo(w.available)*naira {
					t.Errorf("%s: available %d, want %d", l.Rule.ID, l.Available, money.Kobo(w.available)*naira)
				}
				if w.status == alloc && l.Reason != "" {
					t.Errorf("%s: an allocated line must have no skip reason", l.Rule.ID)
				}
				total += l.Allocated
			}
			if total+res.Remainder != money.Kobo(tc.salary)*naira {
				t.Fatalf("conservation: %d + %d != %d", total, res.Remainder, money.Kobo(tc.salary)*naira)
			}
		})
	}
}

func TestNegativeLimitsAreRefused(t *testing.T) {
	for _, l := range []allocation.Limits{{PerTransfer: -1}, {Daily: -1}, {SentToday: -1}} {
		if _, err := allocation.ExecuteWithLimits(100*naira, nil, l); !errors.Is(err, allocation.ErrBadRule) {
			t.Errorf("%+v: %v", l, err)
		}
	}
}

func TestExecuteIsExecuteWithNoLimits(t *testing.T) {
	rules := []allocation.Rule{bankRule("a", 1, 100_000), walletRule("w", 2, 200_000), bankRule("c", 3, 900_000)}
	a, err1 := allocation.Execute(600_000*naira, rules)
	b, err2 := allocation.ExecuteWithLimits(600_000*naira, rules, allocation.Limits{})
	if err1 != nil || err2 != nil || len(a.Lines) != len(b.Lines) || a.Remainder != b.Remainder || a.Status != b.Status {
		t.Fatalf("%+v %v / %+v %v", a, err1, b, err2)
	}
}
