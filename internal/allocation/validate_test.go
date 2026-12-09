package allocation

import (
	"errors"
	"testing"
	"time"

	"paysplit/internal/money"
)

func TestValidateActive(t *testing.T) {
	t.Parallel()
	pct := func(dest string, bps int) Rule {
		return rule(dest, DestinationWallet, dest, dest, MethodPercentage, 0, bps, 1, time.Time{})
	}
	fixed := func(dest string, n int64) Rule {
		return rule(dest, DestinationWallet, dest, dest, MethodFixed, naira(n), 0, 1, time.Time{})
	}
	cases := []struct {
		name      string
		rules     []Rule
		available money.Kobo
		want      error
	}{
		{"exactly 100 percent", []Rule{pct("a", 6000), pct("b", 4000)}, 0, nil},
		{"over 100 percent, amount unknown", []Rule{pct("a", 6000), pct("b", 4001)}, 0, ErrPercentageOver100},
		{"exactly the available amount", []Rule{pct("a", 5000), fixed("b", 50)}, naira(100), nil},
		{"fixed plus percentage too big", []Rule{pct("a", 5000), fixed("b", 51)}, naira(100), ErrOverAllocated},
		{"big fixed, amount unknown", []Rule{fixed("a", 1_000_000)}, 0, nil},
		{"same destination twice", []Rule{fixed("a", 1), pct("a", 100)}, 0, ErrDuplicateDestination},
		{"invalid rule", []Rule{pct("a", 0)}, 0, money.ErrPercentRange},
		{"negative amount", nil, -1, ErrNegativeSalary},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateActive(tc.rules, tc.available); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}
