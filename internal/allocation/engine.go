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
	LineAllocated                LineStatus = "allocated"
	LineSkippedInsufficientFunds LineStatus = "skipped_insufficient_funds"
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

// SkipReason says why a line was skipped. It is for the message the user
// gets; the stored status is the same either way.
type SkipReason string

const (
	ReasonInsufficientFunds SkipReason = "insufficient_funds"
	// ReasonTransferLimit means the funds were there but sending them would
	// pass the user's per-transfer or 24-hour limit.
	ReasonTransferLimit SkipReason = "transfer_limit"
)

// Limits caps what one user may send to beneficiaries. Wallet allocations stay
// inside PaySplit and are never limited. A zero cap means no cap.
type Limits struct {
	PerTransfer money.Kobo // most one beneficiary line may send
	Daily       money.Kobo // most beneficiary lines may send in 24 hours
	SentToday   money.Kobo // already sent or in flight in the last 24 hours
}

func (l Limits) active() bool { return l.PerTransfer > 0 || l.Daily > 0 }

// headroom is the most one more beneficiary line may send, given what this
// run has already allocated to beneficiaries. ok is false when there is no cap.
func (l Limits) headroom(allocatedNow money.Kobo) (room money.Kobo, ok bool) {
	if !l.active() {
		return 0, false
	}
	room = money.Kobo(1<<62 - 1)
	if l.PerTransfer > 0 {
		room = l.PerTransfer
	}
	if l.Daily > 0 {
		left := l.Daily - l.SentToday - allocatedNow
		if left < 0 {
			left = 0
		}
		if left < room {
			room = left
		}
	}
	return room, true
}

// Line is the outcome of one rule against the funds still unallocated.
// For a line skipped by a limit, Available is the room the limit left.
type Line struct {
	Rule      Rule
	Requested money.Kobo
	Allocated money.Kobo
	Available money.Kobo
	Status    LineStatus
	Reason    SkipReason // set only on skipped lines
}

// Result is the whole pay cycle. Remainder stays in the salary account.
type Result struct {
	Lines            []Line
	Allocated        money.Kobo
	Remainder        money.Kobo
	Status           ExecutionStatus
	WalletTotal      money.Kobo
	BeneficiaryTotal money.Kobo
}

// Execute applies rules in priority order. A rule is skipped, never partially
// paid, when the full requested amount is no longer available. Percentages are
// computed from the original salary, then checked against what remains.
func Execute(salary money.Kobo, rules []Rule) (Result, error) {
	return ExecuteWithLimits(salary, rules, Limits{})
}

// ExecuteWithLimits is Execute with transfer limits applied to beneficiary
// rules. A beneficiary line that would pass a limit is skipped whole, like a
// shortfall, and the rules after it still run. Funds being short is decided
// first: a line that is both short and over the limit is reported as short.
func ExecuteWithLimits(salary money.Kobo, rules []Rule, lim Limits) (Result, error) {
	if lim.PerTransfer < 0 || lim.Daily < 0 || lim.SentToday < 0 {
		return Result{}, ErrBadRule
	}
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
			line.Status, line.Reason = LineSkippedInsufficientFunds, ReasonInsufficientFunds
			out.Lines = append(out.Lines, line)
			continue
		}
		if rule.DestinationType == DestinationBeneficiary {
			if room, capped := lim.headroom(out.BeneficiaryTotal); capped && requested > room {
				line.Status, line.Reason, line.Available = LineSkippedInsufficientFunds, ReasonTransferLimit, room
				out.Lines = append(out.Lines, line)
				continue
			}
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
