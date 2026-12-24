package kyc

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/audit"
)

// LivenessSession is a liveness check the vendor has started. URL is where the
// user takes the check. It carries a secret, so it is handed to that user and
// never logged or stored.
type LivenessSession struct {
	ID        string
	URL       string
	ExpiresAt time.Time
}

// LivenessState is where the vendor's session stands.
type LivenessState string

const (
	LivenessPending LivenessState = "pending" // not taken yet, or tries left
	LivenessPassed  LivenessState = "passed"  // passed and still usable for a face match
	LivenessFailed  LivenessState = "failed"  // every try used
	LivenessExpired LivenessState = "expired" // timed out, or passed but no longer usable
)

// FaceMatchRequest asks the vendor to compare the face of a passed liveness
// session with the record behind the user's BVN. Never log it.
type FaceMatchRequest struct {
	IDNumber  string
	FirstName string
	LastName  string
	SessionID string
	// Reference makes a retry of the same session safe at the vendor.
	Reference string
}

// FaceMatchResult is the answer in our words. Check is CheckPassed only when
// the record was found, the names match, the face matches and the vendor says
// the liveness was real.
type FaceMatchResult struct {
	Check       Check
	ProviderRef string
}

// LivenessProvider is the only thing PaySplit may use to run a liveness check
// and bind it to an identity record. It is separate from Provider so the
// identity lookup and the liveness check can come from different vendors.
type LivenessProvider interface {
	// StartLiveness opens a session. reference is unique per attempt, and
	// returnURL is where the vendor sends the user afterwards.
	StartLiveness(ctx context.Context, reference, returnURL string) (LivenessSession, error)
	// LivenessState reads the session at the vendor. The URL parameters of a
	// redirect are never evidence: only this call is.
	LivenessState(ctx context.Context, sessionID string) (LivenessState, error)
	// FaceMatch consumes a passed session. ErrInvalidInput means the vendor
	// refused the session itself (used, expired, unknown), not the person.
	FaceMatch(ctx context.Context, req FaceMatchRequest) (FaceMatchResult, error)
}

// LivenessRecord is a session we handed to a user.
type LivenessRecord struct {
	ID         string
	ProviderID string
}

// Outcomes a session can be closed with.
const (
	SessionUsed     = "used"     // the face match ran on it
	SessionFailed   = "failed"   // the vendor said every try was used
	SessionExpired  = "expired"  // timed out or no longer usable
	SessionRefused  = "unusable" // the vendor refused it for a face match
	SessionReplaced = "replaced" // the user started a newer one
)

// LivenessSessions remembers which vendor session belongs to which user, so a
// user can finish only their own session. A user has at most one open session.
type LivenessSessions interface {
	// Open records a new session and closes the user's earlier open one as replaced.
	Open(ctx context.Context, userID, providerSessionID string) error
	// Current is the user's open session, or ErrNoLivenessSession.
	Current(ctx context.Context, userID string) (LivenessRecord, error)
	// Close ends a session. Closing a closed session changes nothing.
	Close(ctx context.Context, id, outcome string) error
}

// Identifiers reads back the identifier that passed the identity step.
// postgres.IdentifierVault implements it.
type Identifiers interface {
	Load(ctx context.Context, userID string) (IDType, string, error)
}

var (
	// ErrIdentityNotVerified means the identity step has not passed, so there is
	// no record to match a face against.
	ErrIdentityNotVerified = errors.New("verify your identity first")
	// ErrBVNRequired means the identity that passed is a NIN, which a liveness
	// session cannot be matched against. The user submits a BVN instead.
	ErrBVNRequired = errors.New("a BVN is needed for the liveness check")
	// ErrNoLivenessSession means the user has no open session to finish.
	ErrNoLivenessSession = errors.New("no liveness check in progress")
)

const (
	livenessStartLimit = 5
	faceMatchLimit     = 5
	livenessWindow     = time.Hour
)

// LivenessStart is what a user needs to take the check.
type LivenessStart struct {
	URL       string
	ExpiresAt time.Time
}

// StartLiveness opens a liveness session for a user whose BVN passed. It
// replaces any session the user had open. Needs Liveness, Sessions and
// Identifiers wired; without them it is ErrUnavailable.
func (f *Flow) StartLiveness(ctx context.Context, userID string) (LivenessStart, error) {
	if f.Liveness == nil || f.Sessions == nil || f.Identifiers == nil {
		return LivenessStart{}, ErrUnavailable
	}
	if err := f.livenessAllowed(ctx, userID); err != nil {
		return LivenessStart{}, err
	}
	ok, err := f.Limiter.Allow(ctx, "kyc-liveness:"+userID, livenessStartLimit, livenessWindow)
	if err != nil {
		return LivenessStart{}, fmt.Errorf("kyc rate limit: %w", err)
	}
	if !ok {
		return LivenessStart{}, ErrRateLimited
	}
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return LivenessStart{}, fmt.Errorf("reference: %w", err)
	}
	sess, err := f.Liveness.StartLiveness(ctx, "ps-live-"+hex.EncodeToString(b[:]), f.ReturnURL)
	if errors.Is(err, ErrInvalidInput) {
		// Our own request was refused (for example a return URL the vendor does
		// not accept): not something the user can fix, so it is "unavailable".
		return LivenessStart{}, ErrUnavailable
	}
	if err != nil {
		return LivenessStart{}, err
	}
	if err := f.Sessions.Open(ctx, userID, sess.ID); err != nil {
		return LivenessStart{}, fmt.Errorf("record liveness session: %w", err)
	}
	f.record(ctx, userID, audit.KYCResultRecorded, audit.Meta{"step": string(StepLiveness), "check": "started"})
	return LivenessStart{URL: sess.URL, ExpiresAt: sess.ExpiresAt}, nil
}

// livenessAllowed is the rule for both starting and finishing a liveness
// check: the identity step passed with a BVN, and liveness has not passed yet.
func (f *Flow) livenessAllowed(ctx context.Context, userID string) error {
	p, err := f.Tracker.Profiles.Get(ctx, userID)
	if errors.Is(err, ErrNoProfile) || (err == nil && p.Identity != CheckPassed) {
		return ErrIdentityNotVerified
	}
	if err != nil {
		return err
	}
	if p.Liveness == CheckPassed {
		return ErrAlreadyVerified
	}
	t, _, err := f.Identifiers.Load(ctx, userID)
	if errors.Is(err, ErrNoIdentifier) {
		return ErrIdentityNotVerified
	}
	if err != nil {
		return err
	}
	if t != BVN {
		return ErrBVNRequired
	}
	return nil
}

// CompleteLiveness finishes the user's open liveness session. It asks the
// vendor for the session's state (never trusting a redirect), and only a
// passed session goes on to the face match against the user's own stored BVN.
// A face that matches passes the liveness step; a face that does not match
// fails it, and the user may start a new check (rate limited). A vendor outage
// changes nothing and leaves the session open.
func (f *Flow) CompleteLiveness(ctx context.Context, userID string) (Submission, error) {
	if f.Liveness == nil || f.Sessions == nil || f.Identifiers == nil {
		return Submission{}, ErrUnavailable
	}
	if err := f.livenessAllowed(ctx, userID); err != nil {
		return Submission{}, err
	}
	rec, err := f.Sessions.Current(ctx, userID)
	if err != nil {
		return Submission{}, err
	}
	state, err := f.Liveness.LivenessState(ctx, rec.ProviderID)
	if err != nil {
		return Submission{}, err
	}
	p, err := f.Profile(ctx, userID)
	if err != nil {
		return Submission{}, err
	}
	switch state {
	case LivenessPassed:
	case LivenessPending:
		return Submission{Status: p.Status, Check: CheckNotRun, Message: "The liveness check is not finished. Open the link and complete it."}, nil
	default: // failed, expired, or anything else the adapter should not have passed on
		outcome := SessionExpired
		if state == LivenessFailed {
			outcome = SessionFailed
		}
		if err := f.Sessions.Close(ctx, rec.ID, outcome); err != nil {
			return Submission{}, fmt.Errorf("close liveness session: %w", err)
		}
		f.record(ctx, userID, audit.KYCResultRecorded, audit.Meta{"step": string(StepLiveness), "check": outcome})
		return Submission{Status: p.Status, Check: CheckNotRun, Message: "The liveness check did not pass. Start a new one."}, nil
	}

	ok, err := f.Limiter.Allow(ctx, "kyc-facematch:"+userID, faceMatchLimit, livenessWindow)
	if err != nil {
		return Submission{}, fmt.Errorf("kyc rate limit: %w", err)
	}
	if !ok {
		return Submission{}, ErrRateLimited
	}
	_, enc, err := f.Identifiers.Load(ctx, userID)
	if err != nil {
		return Submission{}, err
	}
	number, err := f.Cipher.Decrypt(enc, IdentifierContext(userID))
	if err != nil {
		return Submission{}, fmt.Errorf("decrypt identifier: %w", err)
	}
	first, last, err := f.Names.Names(ctx, userID)
	if err != nil {
		return Submission{}, fmt.Errorf("look up names: %w", err)
	}
	res, err := f.Liveness.FaceMatch(ctx, FaceMatchRequest{IDNumber: number, FirstName: first, LastName: last,
		SessionID: rec.ProviderID, Reference: "ps-fm-" + rec.ID})
	if errors.Is(err, ErrInvalidInput) {
		// The vendor refused the session itself (already used, too old). Close it
		// so the user can start a new one; this says nothing about the person.
		if err := f.Sessions.Close(ctx, rec.ID, SessionRefused); err != nil {
			return Submission{}, fmt.Errorf("close liveness session: %w", err)
		}
		return Submission{Status: p.Status, Check: CheckNotRun, Message: "That liveness check can no longer be used. Start a new one."}, nil
	}
	if err != nil {
		return Submission{}, err
	}
	status, err := f.Tracker.RecordStep(ctx, userID, StepLiveness, res.Check, res.ProviderRef)
	if err != nil {
		return Submission{}, err
	}
	f.record(ctx, userID, audit.KYCResultRecorded, audit.Meta{"step": string(StepLiveness), "check": string(res.Check), "status": string(status)})
	if err := f.Sessions.Close(ctx, rec.ID, SessionUsed); err != nil {
		return Submission{}, fmt.Errorf("close liveness session: %w", err)
	}
	f.notify(ctx, userID, status)
	msg := "Your liveness check is recorded."
	switch {
	case status == Approved:
		msg = "Your identity is verified."
	case res.Check == CheckFailed:
		msg = "We could not match your face to your records. You can start a new check."
	case res.Check == CheckPending:
		msg = "Your verification is being reviewed."
	}
	return Submission{Status: status, Check: res.Check, Message: msg}, nil
}
