package money

import "testing"

func TestPercentageFloorsAndNeverExceedsSalary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		salary Kobo
		bps    int
		want   Kobo
	}{
		{60_000_000, 1000, 6_000_000},   // 10% of 600,000 naira
		{100, 1, 0},                     // 0.01% of 1 naira floors to 0
		{10_001, 3333, 3333},            // floor, not round-half-up (3333.333 -> 3333)
		{1, 10000, 1},                   // 100%
	}
	for _, tc := range cases {
		got, err := Percentage(tc.salary, tc.bps)
		if err != nil {
			t.Fatalf("Percentage(%d, %d): %v", tc.salary, tc.bps, err)
		}
		if got != tc.want {
			t.Fatalf("Percentage(%d, %d) = %d, want %d", tc.salary, tc.bps, got, tc.want)
		}
		if got > tc.salary {
			t.Fatalf("percentage %d exceeded salary %d", got, tc.salary)
		}
	}
}

func TestPercentageRejectsBadInput(t *testing.T) {
	t.Parallel()
	if _, err := Percentage(-1, 1000); err != ErrNegative {
		t.Fatalf("negative salary: got %v", err)
	}
	if _, err := Percentage(100, 0); err != ErrPercentRange {
		t.Fatalf("zero bps: got %v", err)
	}
	if _, err := Percentage(100, 10001); err != ErrPercentRange {
		t.Fatalf("bps over 100%%: got %v", err)
	}
}

func TestParseKoboRejectsFractions(t *testing.T) {
	t.Parallel()
	if _, err := ParseKobo("600000.5"); err != ErrNotInteger {
		t.Fatalf("fraction: got %v", err)
	}
	if _, err := ParseKobo("-1"); err != ErrNegative {
		t.Fatalf("negative: got %v", err)
	}
	got, err := ParseKobo("60000000")
	if err != nil || got != 60_000_000 {
		t.Fatalf("parse: %d %v", got, err)
	}
}

func TestFormatNaira(t *testing.T) {
	t.Parallel()
	if got := FormatNaira(60_000_000); got != "600000.00" {
		t.Fatalf("got %s", got)
	}
	if got := FormatNaira(199); got != "1.99" {
		t.Fatalf("got %s", got)
	}
}
