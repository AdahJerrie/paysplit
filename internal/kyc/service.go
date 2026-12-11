package kyc

import (
	"context"
	"errors"
	"fmt"
	"regexp"
)

var elevenDigits = regexp.MustCompile(`^[0-9]{11}$`)

// Service is the business logic around a Provider.
type Service struct{ p Provider }

func NewService(p Provider) *Service { return &Service{p: p} }

// Outcome is the identity-step result in PaySplit's terms.
type Outcome struct {
	Check       Check
	Status      Status
	ProviderRef string
	Reason      string // safe to show the user; never contains the identifier
}

// StartIdentity runs the BVN or NIN check.
// Passing only moves the user to in_progress: approval also needs liveness (PRD FR-04).
// When the vendor is unavailable it returns ErrUnavailable and the caller keeps
// the user's existing status. Failing to reach a vendor is never a rejection and never an approval.
func (s *Service) StartIdentity(ctx context.Context, req Request) (Outcome, error) {
	if req.UserID == "" || (req.IDType != BVN && req.IDType != NIN) || !elevenDigits.MatchString(req.IDNumber) {
		return Outcome{}, ErrInvalidInput
	}
	res, err := s.p.StartKYC(ctx, req)
	if err != nil {
		if errors.Is(err, ErrUnavailable) {
			return Outcome{}, ErrUnavailable
		}
		return Outcome{}, fmt.Errorf("start kyc: %w", err)
	}
	return fromIdentity(res), nil
}

func fromIdentity(r Result) Outcome {
	o := Outcome{ProviderRef: r.ProviderRef, Check: r.Check}
	switch r.Check {
	case CheckPassed:
		o.Status = InProgress
		o.Reason = "Identity confirmed. Complete the liveness check to finish."
	case CheckNotFound:
		o.Status = ActionRequired
		o.Reason = "We could not find that number. Check it and try again."
	case CheckFailed:
		o.Status = Rejected
		o.Reason = "We could not verify your identity."
	case CheckPending:
		o.Status = PendingReview
		o.Reason = "Your verification is being reviewed."
	default:
		// An unknown answer is treated as pending, never as success.
		o.Check = CheckPending
		o.Status = PendingReview
		o.Reason = "Your verification is being reviewed."
	}
	return o
}

// Overall combines the two mandatory steps. Approved needs both to have passed.
// A step that has not run, or that returned anything unknown, cannot approve.
func Overall(identity, liveness Check) Status {
	switch {
	case identity == CheckFailed || liveness == CheckFailed:
		return Rejected
	case identity == CheckNotFound:
		return ActionRequired
	case identity == CheckPassed && liveness == CheckPassed:
		return Approved
	case identity == CheckPending || liveness == CheckPending:
		return PendingReview
	case identity == CheckPassed:
		return InProgress
	default:
		return NotStarted
	}
}

// CanDisburse is the one gate every money action must call.
func CanDisburse(s Status) bool { return s == Approved }
