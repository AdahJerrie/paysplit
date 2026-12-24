package kyc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/audit"
	"paysplit/internal/secret"
)

var (
	// ErrAlreadyVerified means the identity step already passed. The number
	// that passed is the one the salary account is tied to, so it is not replaced.
	ErrAlreadyVerified = errors.New("identity is already verified")
	// ErrNoIdentifier means no verified identifier is stored for the user.
	ErrNoIdentifier = errors.New("no verified identifier stored")
	// ErrIdentifierInUse means another account already holds this number. The
	// answer is deliberately the same whoever holds it.
	ErrIdentifierInUse = errors.New("this number cannot be used for verification")
	// ErrRateLimited means too many identity submissions for this user.
	ErrRateLimited = errors.New("too many verification attempts, try again later")
)

const (
	submitLimit  = 5
	submitWindow = time.Hour
)

// IdentifierContext binds an encrypted identifier to its owner (AAD): a stored
// value copied into another user's row cannot be decrypted there.
func IdentifierContext(userID string) string { return "kyc.bvn:" + userID }

// NameSource returns the names a user registered with.
type NameSource interface {
	Names(ctx context.Context, userID string) (first, last string, err error)
}

// Vault keeps the encrypted identifier, so the salary account can be created
// later without asking for it again. Save replaces any earlier value.
type Vault interface {
	// Save returns ErrIdentifierInUse when another user already holds the
	// number (hash is its blind-index fingerprint, see secret.Cipher.Blind).
	Save(ctx context.Context, userID string, t IDType, encrypted, hash string) error
	// Taken reports whether a different user already holds the number.
	Taken(ctx context.Context, userID string, t IDType, hash string) (bool, error)
}

// Limiter is the per-key attempt counter (identity.Limiter has this shape).
type Limiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, error)
}

// Recorder writes audit events (audit.Recorder has this shape).
type Recorder interface {
	Record(ctx context.Context, actorID string, a audit.Action, meta audit.Meta) error
}

// Flow is what the KYC endpoints call: it checks the identifier with the
// vendor, stores it encrypted when it passes, and records the step.
type Flow struct {
	Service *Service
	Tracker *Tracker
	Names   NameSource
	Vault   Vault
	Cipher  *secret.Cipher
	Limiter Limiter
	Audit   Recorder
	// Liveness, Sessions and Identifiers turn on the real liveness check; ReturnURL
	// is where the vendor sends the user afterwards. Without them StartLiveness and
	// CompleteLiveness are ErrUnavailable.
	Liveness    LivenessProvider
	Sessions    LivenessSessions
	Identifiers Identifiers
	ReturnURL   string
	// AuditFailed is told when an event could not be written. Optional.
	AuditFailed func(a audit.Action, err error)
	// Notifier tells the user, in app and by email, when their verification is
	// approved or rejected. Optional. A notice that cannot be written never
	// changes the verification result; NotifyFailed hears about it.
	Notifier     Notifier
	NotifyFailed func(userID string, err error)
}

// Notifier writes the notice for a final verification result. It must be
// idempotent per user and status: the same result twice is one notice.
type Notifier interface {
	KYCResult(ctx context.Context, userID string, status Status) error
}

// notify sends the notice for an Approved or Rejected status, nothing for the
// states in between (the API answer already tells the user those).
func (f *Flow) notify(ctx context.Context, userID string, status Status) {
	if f.Notifier == nil || (status != Approved && status != Rejected) {
		return
	}
	if err := f.Notifier.KYCResult(ctx, userID, status); err != nil && f.NotifyFailed != nil {
		f.NotifyFailed(userID, err)
	}
}

// Submission is the answer to a user: the overall status, the identity check
// result, and a message that never contains the number.
type Submission struct {
	Status  Status
	Check   Check
	Message string
}

// SubmitIdentity verifies a BVN or NIN for the user. A vendor outage returns
// ErrUnavailable and changes nothing. Only a pass stores the number, and the
// number is stored before the pass is recorded, so an approved user always
// has a stored number.
//
// One number, one account: after the vendor confirms the number AND the
// user's names, a number already held by another account is refused with
// ErrIdentifierInUse and nothing is recorded. The check comes after the
// vendor on purpose: only someone whose names match the record can learn
// that a number is taken, so the endpoint is no lookup for random numbers.
func (f *Flow) SubmitIdentity(ctx context.Context, userID string, idType IDType, number string) (Submission, error) {
	if userID == "" || (idType != BVN && idType != NIN) {
		return Submission{}, ErrInvalidInput
	}
	ok, err := f.Limiter.Allow(ctx, "kyc:"+userID, submitLimit, submitWindow)
	if err != nil {
		return Submission{}, fmt.Errorf("kyc rate limit: %w", err)
	}
	if !ok {
		return Submission{}, ErrRateLimited
	}
	if p, err := f.Tracker.Profiles.Get(ctx, userID); err == nil && p.Identity == CheckPassed {
		replace, err := f.mayReplaceNIN(ctx, userID, idType, p)
		if err != nil {
			return Submission{}, err
		}
		if !replace {
			return Submission{}, ErrAlreadyVerified
		}
	} else if err != nil && !errors.Is(err, ErrNoProfile) {
		return Submission{}, err
	}
	first, last, err := f.Names.Names(ctx, userID)
	if err != nil {
		return Submission{}, fmt.Errorf("look up names: %w", err)
	}
	out, err := f.Service.StartIdentity(ctx, Request{UserID: userID, IDType: idType, IDNumber: number, FirstName: first, LastName: last})
	if err != nil {
		return Submission{}, err
	}
	if out.Check == CheckPassed {
		hash := f.Cipher.Blind(secret.IdentifierIndexContext(string(idType)), number)
		taken, err := f.Vault.Taken(ctx, userID, idType, hash)
		if err != nil {
			return Submission{}, fmt.Errorf("check identifier: %w", err)
		}
		if taken {
			f.record(ctx, userID, audit.KYCResultRecorded, audit.Meta{"step": string(StepIdentity), "check": "duplicate"})
			return Submission{}, ErrIdentifierInUse
		}
		enc, err := f.Cipher.Encrypt(number, IdentifierContext(userID))
		if err != nil {
			return Submission{}, fmt.Errorf("encrypt identifier: %w", err)
		}
		if err := f.Vault.Save(ctx, userID, idType, enc, hash); err != nil {
			if errors.Is(err, ErrIdentifierInUse) {
				f.record(ctx, userID, audit.KYCResultRecorded, audit.Meta{"step": string(StepIdentity), "check": "duplicate"})
				return Submission{}, ErrIdentifierInUse
			}
			return Submission{}, fmt.Errorf("store identifier: %w", err)
		}
	}
	status, err := f.Tracker.RecordStep(ctx, userID, StepIdentity, out.Check, out.ProviderRef)
	if err != nil {
		return Submission{}, err
	}
	f.record(ctx, userID, audit.KYCResultRecorded, audit.Meta{"step": string(StepIdentity), "check": string(out.Check), "status": string(status)})
	f.notify(ctx, userID, status)
	msg := out.Reason
	if status == Approved {
		msg = "Your identity is verified."
	}
	return Submission{Status: status, Check: out.Check, Message: msg}, nil
}

// mayReplaceNIN is true when the identity that passed is a NIN, the user now
// sends a BVN, and liveness has not passed. A liveness session can be matched
// only against a BVN, so a NIN user would otherwise be stuck. Nothing is tied
// to the NIN yet: the salary account needs an approved user.
func (f *Flow) mayReplaceNIN(ctx context.Context, userID string, sent IDType, p Profile) (bool, error) {
	if sent != BVN || p.Liveness == CheckPassed || f.Identifiers == nil {
		return false, nil
	}
	t, _, err := f.Identifiers.Load(ctx, userID)
	if errors.Is(err, ErrNoIdentifier) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return t == NIN, nil
}

// Profile returns the user's verification record; a user who never started
// gets the not-started profile.
func (f *Flow) Profile(ctx context.Context, userID string) (Profile, error) {
	p, err := f.Tracker.Profiles.Get(ctx, userID)
	if errors.Is(err, ErrNoProfile) {
		return emptyProfile(userID), nil
	}
	return p, err
}

// SandboxApproveLiveness marks the liveness step passed without a liveness
// check. It exists only so a sandbox demo can reach "approved" while the
// vendor's liveness sandbox is unproven; the caller must only expose it in a
// sandbox. The identity step still has to pass for real.
func (f *Flow) SandboxApproveLiveness(ctx context.Context, userID string) (Status, error) {
	status, err := f.Tracker.RecordStep(ctx, userID, StepLiveness, CheckPassed, "sandbox")
	if err != nil {
		return "", err
	}
	f.record(ctx, userID, audit.KYCSandboxApproved, audit.Meta{"step": string(StepLiveness), "status": string(status)})
	f.notify(ctx, userID, status)
	return status, nil
}

func (f *Flow) record(ctx context.Context, userID string, a audit.Action, m audit.Meta) {
	if f.Audit == nil {
		return
	}
	if err := f.Audit.Record(ctx, userID, a, m); err != nil && f.AuditFailed != nil {
		f.AuditFailed(a, err)
	}
}
