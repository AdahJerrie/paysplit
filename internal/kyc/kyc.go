// Package kyc holds PaySplit's own view of identity verification.
// It knows nothing about any vendor: an adapter (for example Bytid) turns the
// vendor's replies into the types here. Swapping vendors means writing a new
// adapter, not changing this package or its callers.
package kyc

import (
	"context"
	"errors"
	"net/http"
)

// Status is the user's overall KYC state. The values are fixed by the PRD (FR-05).
type Status string

const (
	NotStarted             Status = "not_started"
	InProgress             Status = "in_progress"
	PendingReview          Status = "pending_review"
	ActionRequired         Status = "action_required"
	Approved               Status = "approved"
	Rejected               Status = "rejected"
	ReverificationRequired Status = "reverification_required"
)

type IDType string

const (
	BVN IDType = "bvn"
	NIN IDType = "nin"
)

// Check is the outcome of one verification step, in our words, not a vendor's.
type Check string

const (
	CheckPassed   Check = "passed"
	CheckFailed   Check = "failed"    // the vendor looked and the check did not pass
	CheckNotFound Check = "not_found" // the identifier does not exist
	CheckPending  Check = "pending"   // the vendor needs more time or a human
)

var (
	// ErrUnavailable means the vendor could not answer: timeout, outage, 5xx.
	// It says nothing about the user, so it must never reject or approve them.
	ErrUnavailable  = errors.New("verification provider unavailable")
	ErrInvalidInput = errors.New("invalid verification input")
)

// Request carries the identifier. Never log it or put it in an error message.
type Request struct {
	UserID   string
	IDType   IDType
	IDNumber string
	// FirstName and LastName are the names the user registered with; the
	// vendor checks them against the record behind the number.
	FirstName string
	LastName  string
}

// Result is what every adapter must return.
type Result struct {
	Check       Check
	ProviderRef string // the vendor's id for this check, for reconciliation
}

// Event is a vendor webhook after the adapter has verified its signature.
type Event struct {
	ProviderRef string
	Step        Step
	Check       Check
}

type Step string

const (
	StepIdentity Step = "identity"
	StepLiveness Step = "liveness"
)

// Provider is the only thing the rest of PaySplit may use to verify identity.
type Provider interface {
	StartKYC(ctx context.Context, req Request) (Result, error)
	GetStatus(ctx context.Context, providerRef string, step Step) (Result, error)
	// HandleWebhook checks the vendor's signature itself and returns ErrInvalidInput if it is bad.
	HandleWebhook(ctx context.Context, header http.Header, body []byte) (Event, error)
}
