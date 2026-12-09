package allocation

import (
	"errors"

	"paysplit/internal/money"
)

var (
	ErrDuplicateDestination = errors.New("destination already has a rule")
	ErrPercentageOver100    = errors.New("percentage rules exceed 100%")
	ErrOverAllocated        = errors.New("rules exceed the available amount")
)

// ValidateActive checks a set of rules that would be active together.
// available is the last salary or preview amount; 0 means neither is known,
// so only the checks that do not need an amount run.
func ValidateActive(rules []Rule, available money.Kobo) error {
	if available < 0 {
		return ErrNegativeSalary
	}
	seen := make(map[string]bool, len(rules))
	totalBPS := 0
	left := available
	for _, r := range rules {
		requested, err := request(available, r)
		if err != nil {
			return err
		}
		key := string(r.DestinationType) + ":" + r.DestinationID
		if seen[key] {
			return ErrDuplicateDestination
		}
		seen[key] = true

		if r.Method == MethodPercentage {
			totalBPS += r.BPS
			if totalBPS > 10000 {
				return ErrPercentageOver100
			}
		}
		if available > 0 {
			// Subtracting, rather than adding up, cannot overflow.
			if requested > left {
				return ErrOverAllocated
			}
			left -= requested
		}
	}
	return nil
}
