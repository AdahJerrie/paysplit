package kyc

import (
	"context"
	"errors"
)

// Profile is what PaySplit remembers about a user's verification: the outcome
// of each mandatory step and the overall status derived from them. The
// identifier itself (BVN or NIN) is never part of it.
type Profile struct {
	UserID      string
	Identity    Check // CheckNotRun until the identity step has an answer
	Liveness    Check
	Status      Status
	IdentityRef string // the vendor's id for the identity check
	LivenessRef string
}

// CheckNotRun is a step that has no answer yet. It can never approve.
const CheckNotRun Check = "not_run"

// Profiles persists profiles. Update is the only writer, so two events for one
// user (an identity result and a liveness result arriving together) cannot
// overwrite each other: the store locks the user's row, hands the current
// profile (the zero Profile, with an empty UserID, for a new user) to fn, and
// saves what fn returns.
// When the status changed, the store records that in the audit log in the same
// transaction.
type Profiles interface {
	// Get returns ErrNoProfile for a user who has never started.
	Get(ctx context.Context, userID string) (Profile, error)
	Update(ctx context.Context, userID string, fn func(Profile) Profile) (before, after Profile, err error)
}

// ErrNoProfile means the user has no verification record yet.
var ErrNoProfile = errors.New("kyc: no profile")

// Tracker keeps profiles current and answers the one question every money
// action asks: may this user disburse?
type Tracker struct{ Profiles Profiles }

func emptyProfile(userID string) Profile {
	return Profile{UserID: userID, Identity: CheckNotRun, Liveness: CheckNotRun, Status: NotStarted}
}

// Status is the user's overall status. A user who never started is NotStarted.
func (t *Tracker) Status(ctx context.Context, userID string) (Status, error) {
	p, err := t.Profiles.Get(ctx, userID)
	if errors.Is(err, ErrNoProfile) {
		return NotStarted, nil
	}
	if err != nil {
		return "", err
	}
	return p.Status, nil
}

// CanDisburse is true only for an approved user. Any error means "no": the
// caller must treat an unreadable status as not approved.
func (t *Tracker) CanDisburse(ctx context.Context, userID string) (bool, error) {
	s, err := t.Status(ctx, userID)
	if err != nil {
		return false, err
	}
	return CanDisburse(s), nil
}

// RecordStep stores the outcome of one step and recomputes the overall status.
//
// A step that passed is never moved back to pending by a late or repeated
// event (events arrive out of order), but a vendor may still turn it into a
// failure. Approved is reachable only through Overall, that is, with both
// steps passed. Unknown or empty checks are treated as pending.
func (t *Tracker) RecordStep(ctx context.Context, userID string, step Step, check Check, ref string) (Status, error) {
	if userID == "" || (step != StepIdentity && step != StepLiveness) {
		return "", ErrInvalidInput
	}
	switch check {
	case CheckPassed, CheckFailed, CheckNotFound, CheckPending:
	default:
		check = CheckPending
	}
	_, after, err := t.Profiles.Update(ctx, userID, func(p Profile) Profile {
		if p.UserID == "" {
			p = emptyProfile(userID)
		}
		cur, curRef := &p.Identity, &p.IdentityRef
		if step == StepLiveness {
			cur, curRef = &p.Liveness, &p.LivenessRef
		}
		if *cur == CheckPassed && check == CheckPending {
			return p // no regress
		}
		*cur = check
		if ref != "" {
			*curRef = ref
		}
		p.Status = Overall(p.Identity, p.Liveness)
		return p
	})
	if err != nil {
		return "", err
	}
	return after.Status, nil
}

// RequireReverification clears both steps and withdraws approval. The user
// must pass verification again before any money action.
func (t *Tracker) RequireReverification(ctx context.Context, userID string) error {
	if userID == "" {
		return ErrInvalidInput
	}
	_, _, err := t.Profiles.Update(ctx, userID, func(p Profile) Profile {
		p = emptyProfile(userID)
		p.Status = ReverificationRequired
		return p
	})
	return err
}
