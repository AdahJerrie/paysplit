// Package allocation decides how a confirmed salary is split.
// It does not move money, call a provider, or read a clock from the network.
// The same inputs always produce the same lines.
package allocation

import (
	"errors"
	"sort"
	"time"

	"paysplit/internal/money"
)

type Method string

const (
	MethodFixed      Method = "fixed"
	MethodPercentage Method = "percentage"
)

type DestinationType string

const (
	DestinationWallet      DestinationType = "wallet"
	DestinationBeneficiary DestinationType = "beneficiary"
)

type LineStatus string

const (
	LineAllocated                  LineStatus = "allocated"
	LineSkippedInsufficientFunds   LineStatus = "skipped_insufficient_funds"
)

type ExecutionStatus string

const (
	StatusSuccessful         ExecutionStatus = "successful"
	StatusPartiallyCompleted ExecutionStatus = "partially_completed"
	StatusFailed             ExecutionStatus = "failed"
)

var (
	ErrNegativeSalary = errors.New("salary must not be negative")
	ErrBadRule        = errors.New("split rule is invalid")
)

// Rule is one active instruction. Percentage is basis points of the original
// salary (10% = 1000). Priority 1 runs first. Equal priorities break on CreatedAt.
type Rule struct {
	ID               string
	Name             string
	DestinationType  DestinationType
	DestinationID    string
	DestinationLabel string
	Method           Method
	Amount           money.Kobo
	BPS              int
	Priority         int
	CreatedAt        time.Time
}

// Line is the outcome of one rule against the funds still unallocated.
type Line struct {
	Rule             Rule
	Requested        money.Kobo
	Allocated        money.Kobo
	Available        money.Kobo
	Status           LineStatus
}

// Result is the whole pay cycle. Remainder stays in the salary account.
type Result struct {
	Lines          []Line
	Allocated      money.Kobo
	Remainder      money.Kobo
	Status         ExecutionStatus
	WalletTotal    money.Kobo
	BeneficiaryTotal money.Kobo
}

// Execute applies rules in priority order. A rule is skipped, never partially
// paid, when the full requested amount is no longer available. Percentages are
// computed from the original salary, then checked against what remains.
func Execute(salary money.Kobo, rules []Rule) (Result, error) {
	if salary < 0 {
		return Result{}, ErrNegativeSalary
	}
	ordered := append([]Rule(nil), rules...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Priority != ordered[j].Priority {
			return ordered[i].Priority < ordered[j].Priority
		}
		return ordered[i].CreatedAt.Before(ordered[j].CreatedAt)
	})

	out := Result{Remainder: salary, Status: StatusSuccessful}
	remaining := salary
	succeeded := 0
	for _, rule := range ordered {
		requested, err := request(salary, rule)
		if err != nil {
			return Result{}, err
		}
		line := Line{Rule: rule, Requested: requested, Available: remaining}
		if requested <= 0 || remaining < requested {
			line.Status = LineSkippedInsufficientFunds
			out.Lines = append(out.Lines, line)
			continue
		}
		line.Status = LineAllocated
		line.Allocated = requested
		remaining -= requested
		succeeded++
		out.Allocated += requested
		if rule.DestinationType == DestinationWallet {
			out.WalletTotal += requested
		} else {
			out.BeneficiaryTotal += requested
		}
		out.Lines = append(out.Lines, line)
	}
	out.Remainder = remaining
	switch {
	case len(out.Lines) == 0:
		out.Status = StatusSuccessful
	case succeeded == len(out.Lines):
		out.Status = StatusSuccessful
	case succeeded == 0:
		out.Status = StatusFailed
	default:
		out.Status = StatusPartiallyCompleted
	}
	if out.Allocated+out.Remainder != salary {
		return Result{}, errors.New("allocation broke conservation of salary")
	}
	return out, nil
}

func request(salary money.Kobo, rule Rule) (money.Kobo, error) {
	if rule.ID == "" || rule.DestinationID == "" || rule.Name == "" {
		return 0, ErrBadRule
	}
	if rule.Priority < 1 || rule.Priority > 10 {
		return 0, ErrBadRule
	}
	switch rule.DestinationType {
	case DestinationWallet, DestinationBeneficiary:
	default:
		return 0, ErrBadRule
	}
	switch rule.Method {
	case MethodFixed:
		if rule.Amount <= 0 {
			return 0, ErrBadRule
		}
		return rule.Amount, nil
	case MethodPercentage:
		return money.Percentage(salary, rule.BPS)
	default:
		return 0, ErrBadRule
	}
}
