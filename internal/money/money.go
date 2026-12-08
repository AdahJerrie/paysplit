// Package money is the only representation of value in PaySplit.
// Amounts are integer kobo. Naira floats never enter the ledger or the engine.
package money

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const CurrencyNGN = "NGN"

// Kobo is a Nigerian naira minor unit. 100 kobo = 1 naira.
type Kobo int64

var (
	ErrNegative     = errors.New("amount must not be negative")
	ErrNotInteger   = errors.New("amount must be a whole number of kobo")
	ErrNotPositive  = errors.New("amount must be greater than zero")
	ErrPercentRange = errors.New("percentage must be between 0 and 100 exclusive of 0")
)

// Percentage returns floor(salary * bps / 10000).
// Basis points keep the percentage exact: 10% is 1000, 10.5% is 1050.
// Floor, never half-up, so a set of rules cannot allocate more than the salary
// they were calculated from.
func Percentage(salary Kobo, bps int) (Kobo, error) {
	if salary < 0 {
		return 0, ErrNegative
	}
	if bps <= 0 || bps > 10000 {
		return 0, ErrPercentRange
	}
	return Kobo(int64(salary) * int64(bps) / 10000), nil
}

// ParseKobo accepts a base-10 integer. A decimal point is rejected so a JSON
// number that arrived as a string cannot smuggle a fraction.
func ParseKobo(raw string) (Kobo, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, ".eE+") {
		return 0, ErrNotInteger
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, ErrNotInteger
	}
	if n < 0 {
		return 0, ErrNegative
	}
	return Kobo(n), nil
}

// FormatNaira renders kobo for statements. It is display only.
func FormatNaira(k Kobo) string {
	sign := ""
	if k < 0 {
		sign = "-"
		k = -k
	}
	naira := int64(k) / 100
	rem := int64(k) % 100
	return fmt.Sprintf("%s%d.%02d", sign, naira, rem)
}
