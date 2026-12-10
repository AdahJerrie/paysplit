package split_test

import (
	"errors"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/money"
	"paysplit/internal/split"
)

var allStatuses = []split.Status{
	split.StatusPending, split.StatusSuccessful, split.StatusPartiallyCompleted, split.StatusFailed,
}

var allLineStatuses = []split.LineStatus{
	split.LinePending, split.LineSuccessful, split.LineFailed, split.LineSkippedInsufficientFunds, split.LineReversed,
}

func TestCanTransition(t *testing.T) {
	tests := []struct {
		name     string
		from, to split.Status
		want     error // nil means allowed
	}{
		{"pending stays pending", split.StatusPending, split.StatusPending, nil},
		{"pending to successful", split.StatusPending, split.StatusSuccessful, nil},
		{"pending to partial", split.StatusPending, split.StatusPartiallyCompleted, nil},
		{"pending to failed", split.StatusPending, split.StatusFailed, nil},

		{"successful replay is a no-op", split.StatusSuccessful, split.StatusSuccessful, nil},
		{"failed replay is a no-op", split.StatusFailed, split.StatusFailed, nil},
		{"partial replay is a no-op", split.StatusPartiallyCompleted, split.StatusPartiallyCompleted, nil},

		{"successful cannot revert to pending", split.StatusSuccessful, split.StatusPending, split.ErrFinalState},
		{"failed cannot revert to pending", split.StatusFailed, split.StatusPending, split.ErrFinalState},
		{"partial cannot revert to pending", split.StatusPartiallyCompleted, split.StatusPending, split.ErrFinalState},
		{"successful cannot become failed", split.StatusSuccessful, split.StatusFailed, split.ErrFinalState},
		{"failed cannot become successful", split.StatusFailed, split.StatusSuccessful, split.ErrFinalState},
		{"partial cannot become successful", split.StatusPartiallyCompleted, split.StatusSuccessful, split.ErrFinalState},
		{"successful cannot become partial", split.StatusSuccessful, split.StatusPartiallyCompleted, split.ErrFinalState},

		{"unknown from", split.Status("done"), split.StatusFailed, split.ErrInvalidStatus},
		{"unknown to", split.StatusPending, split.Status("done"), split.ErrInvalidStatus},
		{"empty to", split.StatusPending, split.Status(""), split.ErrInvalidStatus},
		{"display label is not a status", split.StatusPending, split.Status("Partially Completed"), split.ErrInvalidStatus},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := split.CanTransition(tc.from, tc.to)
			if !errors.Is(got, tc.want) {
				t.Fatalf("CanTransition(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
			}
		})
	}
}

// The rule the whole phase exists for: whatever the final status is, nothing
// but itself is reachable from it.
func TestFinalExecutionStatusNeverRegresses(t *testing.T) {
	for _, from := range allStatuses {
		if !from.IsFinal() {
			continue
		}
		for _, to := range allStatuses {
			err := split.CanTransition(from, to)
			switch {
			case to == from && err != nil:
				t.Errorf("%s -> %s should be a no-op, got %v", from, to, err)
			case to != from && !errors.Is(err, split.ErrFinalState):
				t.Errorf("%s -> %s must be ErrFinalState, got %v", from, to, err)
			}
		}
	}
}

func TestCanTransitionLine(t *testing.T) {
	tests := []struct {
		name     string
		from, to split.LineStatus
		want     error
	}{
		{"pending stays pending", split.LinePending, split.LinePending, nil},
		{"pending to successful", split.LinePending, split.LineSuccessful, nil},
		{"pending to failed", split.LinePending, split.LineFailed, nil},
		{"pending cannot become skipped", split.LinePending, split.LineSkippedInsufficientFunds, split.ErrIllegalTransition},

		{"successful replay is a no-op", split.LineSuccessful, split.LineSuccessful, nil},
		{"failed replay is a no-op", split.LineFailed, split.LineFailed, nil},
		{"skipped replay is a no-op", split.LineSkippedInsufficientFunds, split.LineSkippedInsufficientFunds, nil},

		{"successful can be reversed by the provider", split.LineSuccessful, split.LineReversed, nil},
		{"reversed replay is a no-op", split.LineReversed, split.LineReversed, nil},
		{"pending cannot jump to reversed", split.LinePending, split.LineReversed, split.ErrIllegalTransition},
		{"failed cannot be reversed", split.LineFailed, split.LineReversed, split.ErrFinalState},
		{"skipped cannot be reversed", split.LineSkippedInsufficientFunds, split.LineReversed, split.ErrFinalState},
		{"reversed cannot become successful again", split.LineReversed, split.LineSuccessful, split.ErrFinalState},
		{"reversed cannot become failed", split.LineReversed, split.LineFailed, split.ErrFinalState},
		{"reversed cannot revert to pending", split.LineReversed, split.LinePending, split.ErrFinalState},
		{"successful cannot revert to pending", split.LineSuccessful, split.LinePending, split.ErrFinalState},
		{"failed cannot revert to pending", split.LineFailed, split.LinePending, split.ErrFinalState},
		{"skipped cannot revert to pending", split.LineSkippedInsufficientFunds, split.LinePending, split.ErrFinalState},
		{"successful cannot become failed", split.LineSuccessful, split.LineFailed, split.ErrFinalState},
		{"failed cannot become successful", split.LineFailed, split.LineSuccessful, split.ErrFinalState},
		{"skipped cannot become successful", split.LineSkippedInsufficientFunds, split.LineSuccessful, split.ErrFinalState},

		{"unknown from", split.LineStatus("sent"), split.LineFailed, split.ErrInvalidStatus},
		{"unknown to", split.LinePending, split.LineStatus("sent"), split.ErrInvalidStatus},
		{"display label is not a status", split.LinePending, split.LineStatus("Skipped — Insufficient Funds"), split.ErrInvalidStatus},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := split.CanTransitionLine(tc.from, tc.to)
			if !errors.Is(got, tc.want) {
				t.Fatalf("CanTransitionLine(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
			}
		})
	}
}

func TestFinalLineStatusNeverRegresses(t *testing.T) {
	for _, from := range allLineStatuses {
		if !from.IsFinal() {
			continue
		}
		for _, to := range allLineStatuses {
			err := split.CanTransitionLine(from, to)
			switch {
			case from == split.LineSuccessful && to == split.LineReversed:
				if err != nil { // the one move out of a final line status
					t.Errorf("successful -> reversed must be allowed, got %v", err)
				}
			case to == from && err != nil:
				t.Errorf("%s -> %s should be a no-op, got %v", from, to, err)
			case to != from && !errors.Is(err, split.ErrFinalState):
				t.Errorf("%s -> %s must be ErrFinalState, got %v", from, to, err)
			}
		}
	}
}

func TestIsFinal(t *testing.T) {
	for _, s := range allStatuses {
		if want := s != split.StatusPending; s.IsFinal() != want {
			t.Errorf("Status(%q).IsFinal() = %v, want %v", s, s.IsFinal(), want)
		}
	}
	for _, s := range allLineStatuses {
		if want := s != split.LinePending; s.IsFinal() != want {
			t.Errorf("LineStatus(%q).IsFinal() = %v, want %v", s, s.IsFinal(), want)
		}
	}
	if split.Status("nope").IsFinal() || split.LineStatus("nope").IsFinal() {
		t.Error("an unknown status must not count as final")
	}
}

func TestDeriveStatus(t *testing.T) {
	const (
		p = split.LinePending
		s = split.LineSuccessful
		f = split.LineFailed
		k = split.LineSkippedInsufficientFunds
		r = split.LineReversed
	)
	tests := []struct {
		name  string
		lines []split.LineStatus
		want  split.Status
	}{
		{"all successful", []split.LineStatus{s, s, s}, split.StatusSuccessful},
		{"no lines", nil, split.StatusSuccessful},
		{"all skipped", []split.LineStatus{k, k}, split.StatusFailed},
		{"all failed", []split.LineStatus{f, f}, split.StatusFailed},
		{"failed and skipped", []split.LineStatus{f, k}, split.StatusFailed},
		{"one skipped", []split.LineStatus{s, s, k}, split.StatusPartiallyCompleted},
		{"one failed", []split.LineStatus{s, f}, split.StatusPartiallyCompleted},
		{"reversed counts as not successful", []split.LineStatus{s, r}, split.StatusPartiallyCompleted},
		{"all reversed", []split.LineStatus{r, r}, split.StatusFailed},
		{"pending beats reversed", []split.LineStatus{r, p}, split.StatusPending},
		{"only pending", []split.LineStatus{p}, split.StatusPending},
		{"pending beats success", []split.LineStatus{s, p}, split.StatusPending},
		{"pending beats failure", []split.LineStatus{f, k, p}, split.StatusPending},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := split.DeriveStatus(tc.lines)
			if err != nil || got != tc.want {
				t.Fatalf("DeriveStatus(%v) = %q, %v; want %q", tc.lines, got, err, tc.want)
			}
		})
	}

	t.Run("unknown line status", func(t *testing.T) {
		// Even when a pending line would otherwise decide the answer.
		_, err := split.DeriveStatus([]split.LineStatus{p, "sent"})
		if !errors.Is(err, split.ErrInvalidStatus) {
			t.Fatalf("got %v, want ErrInvalidStatus", err)
		}
	})
}

// With no provider in the picture, DeriveStatus must agree with the allocation
// engine, so the two packages cannot drift on what Successful or Partially
// Completed means. Includes the ₦600k shortfall shape.
func TestDeriveStatusAgreesWithAllocationEngine(t *testing.T) {
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rule := func(id string, prio int, m allocation.Method, amount money.Kobo, bps int) allocation.Rule {
		return allocation.Rule{
			ID: id, Name: id, DestinationType: allocation.DestinationWallet, DestinationID: "d-" + id,
			Method: m, Amount: amount, BPS: bps, Priority: prio, CreatedAt: base,
		}
	}
	const naira = money.Kobo(100)
	tests := []struct {
		name   string
		salary money.Kobo
		rules  []allocation.Rule
	}{
		{"600k, everything fits", 600_000 * naira, []allocation.Rule{
			rule("tithe", 1, allocation.MethodPercentage, 0, 1000),
			rule("mother", 2, allocation.MethodFixed, 100_000*naira, 0),
			rule("brother", 3, allocation.MethodFixed, 50_000*naira, 0),
			rule("savings", 4, allocation.MethodFixed, 200_000*naira, 0),
		}},
		{"600k, savings does not fit", 600_000 * naira, []allocation.Rule{
			rule("tithe", 1, allocation.MethodPercentage, 0, 1000),
			rule("mother", 2, allocation.MethodFixed, 300_000*naira, 0),
			rule("savings", 3, allocation.MethodFixed, 300_000*naira, 0),
		}},
		{"nothing fits", 1_000 * naira, []allocation.Rule{
			rule("rent", 1, allocation.MethodFixed, 5_000*naira, 0),
			rule("bills", 2, allocation.MethodFixed, 2_000*naira, 0),
		}},
		{"no rules", 600_000 * naira, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := allocation.Execute(tc.salary, tc.rules)
			if err != nil {
				t.Fatal(err)
			}
			lines := make([]split.LineStatus, 0, len(res.Lines))
			for _, l := range res.Lines {
				switch l.Status {
				case allocation.LineAllocated:
					lines = append(lines, split.LineSuccessful)
				case allocation.LineSkippedInsufficientFunds:
					lines = append(lines, split.LineSkippedInsufficientFunds)
				default:
					t.Fatalf("engine returned an unmapped line status %q", l.Status)
				}
			}
			got, err := split.DeriveStatus(lines)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(res.Status) {
				t.Fatalf("DeriveStatus = %q, engine says %q", got, res.Status)
			}
		})
	}
}
