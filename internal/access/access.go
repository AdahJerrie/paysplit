// Package access decides whether a signed-in user may do something: whether a
// resource is theirs, and whether they may move money. Handlers call it before
// any work, so a direct API request meets the same checks as the interface.
package access

import (
	"context"
	"errors"
	"fmt"

	"paysplit/internal/identity"
	"paysplit/internal/kyc"
)

// ErrNotFound is the answer for a resource that is missing and for one that
// belongs to someone else. The two must be indistinguishable, so ids cannot be
// probed to find out what exists.
var ErrNotFound = errors.New("not found")

// Restricted actions: the ones the PRD (FR-06) holds back until KYC approval.
type Action string

const (
	ActivateRule     Action = "activate_rule"
	RunNow           Action = "run_now"
	ExternalTransfer Action = "external_transfer"
	WalletToSalary   Action = "wallet_to_salary"
	CreateSalaryAcct Action = "create_salary_account"
	// UseService is the gate in front of every money-related area (wallets,
	// beneficiaries, rules, salary account, history, statements). Until KYC is
	// approved a user can only sign in, verify and manage their profile.
	UseService Action = "use_service"
)

// KYCRequiredError says which action was refused, the user's status, and the
// next step, in words the interface can show.
type KYCRequiredError struct {
	Action Action
	Status kyc.Status
}

func (e *KYCRequiredError) Error() string {
	return fmt.Sprintf("%s needs identity verification: %s", e.Action, NextStep(e.Status))
}

// NextStep tells the user what to do from each status. It promises nothing
// about how a retry will go.
func NextStep(s kyc.Status) string {
	switch s {
	case kyc.NotStarted:
		return "start identity verification"
	case kyc.InProgress:
		return "finish the liveness check"
	case kyc.PendingReview:
		return "your verification is being reviewed; we will tell you the result"
	case kyc.ActionRequired:
		return "correct the details we asked about and submit them again"
	case kyc.Rejected:
		return "your verification was not approved; contact support"
	case kyc.ReverificationRequired:
		return "verify your identity again"
	case kyc.Approved:
		return "create your salary account"
	default:
		return "complete identity verification"
	}
}

// StatusReader is the user's KYC status. kyc.Tracker implements it.
type StatusReader interface {
	Status(ctx context.Context, userID string) (kyc.Status, error)
}

// Auditor records an event in its own transaction, so a refusal is on record
// even though the request ends in an error.
type Auditor interface {
	Audit(ctx context.Context, e identity.AuditEvent) error
}

// StoreAuditor audits through an identity.Store.
type StoreAuditor struct{ Store identity.Store }

func (a StoreAuditor) Audit(ctx context.Context, e identity.AuditEvent) error {
	return a.Store.RunInTx(ctx, func(tx identity.Tx) error { return tx.Audit(ctx, e) })
}

// Audit actions written by the guard.
const (
	AuditDeniedOwnership = "access_denied_ownership"
	AuditDeniedKYC       = "access_denied_kyc"
	AuditDeniedEmail     = "access_denied_email_unverified"
)

type Guard struct {
	KYC   StatusReader
	Audit Auditor
}

func (g Guard) record(ctx context.Context, e identity.AuditEvent) {
	if g.Audit != nil {
		_ = g.Audit.Audit(ctx, e) // the refusal stands whether or not the note is written
	}
}

// Owns allows the action only when the resource belongs to the signed-in user.
// resource names the kind ("wallet", "beneficiary", ...) for the audit log; no
// ids or personal data are recorded. A resource with no owner is never owned.
func (g Guard) Owns(ctx context.Context, p identity.Principal, resource, ownerID string) error {
	if p.UserID != "" && ownerID != "" && p.UserID == ownerID {
		return nil
	}
	g.record(ctx, identity.AuditEvent{ActorID: p.UserID, Action: AuditDeniedOwnership, Metadata: map[string]any{"resource": resource}})
	return ErrNotFound
}

// RequireDisbursement is the gate for every restricted action: signed in,
// email verified, and KYC approved. It fails closed: if the status cannot be
// read, the answer is no. KYC approval does not replace the balance, limit and
// authorisation checks that come after it (FR-06).
func (g Guard) RequireDisbursement(ctx context.Context, p identity.Principal, a Action) error {
	if p.UserID == "" {
		return identity.ErrUnauthenticated
	}
	if !p.EmailVerified {
		g.record(ctx, identity.AuditEvent{ActorID: p.UserID, Action: AuditDeniedEmail, Metadata: map[string]any{"action": string(a)}})
		return identity.ErrEmailNotVerified
	}
	s, err := g.KYC.Status(ctx, p.UserID)
	if err != nil {
		return fmt.Errorf("read kyc status: %w", err)
	}
	if !kyc.CanDisburse(s) {
		g.record(ctx, identity.AuditEvent{ActorID: p.UserID, Action: AuditDeniedKYC, Metadata: map[string]any{"action": string(a), "status": string(s)}})
		return &KYCRequiredError{Action: a, Status: s}
	}
	return nil
}
