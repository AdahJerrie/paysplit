// Package payment is the port to a payment provider. The core depends on this
// interface only; a vendor adapter (internal/platform/monnify) implements it.
package payment

import (
	"context"
	"errors"

	"paysplit/internal/money"
)

var (
	// ErrNotFound means the provider has no transfer with that reference, so
	// it is safe to send it. It is only trustworthy as a definite answer.
	ErrNotFound = errors.New("provider has no transfer with this reference")
	// ErrRejected means the provider refused the transfer for good and moved
	// no money (bad account, invalid request). Nothing was sent.
	ErrRejected = errors.New("provider rejected the transfer")
	// ErrReversed means the provider says a transfer was reversed: the money
	// went out and came back. What that does to the books is a decision for
	// reconciliation, never something an adapter or a retry loop may settle.
	ErrReversed = errors.New("provider reversed the transfer")
	// ErrAccountNotFound means the provider says no such account exists at that
	// bank. Any other error from ResolveAccount means the answer is unknown.
	ErrAccountNotFound = errors.New("no such bank account")
)

// AccountResolver is the provider's name enquiry: it returns the name the bank
// holds for an account. That name, and only that name, goes into a transfer.
type AccountResolver interface {
	ResolveAccount(ctx context.Context, bankCode, accountNumber string) (accountName string, err error)
}

// State is what the provider says about one transfer.
type State string

const (
	// StatePending covers every not-yet-final answer (pending, in progress,
	// waiting for authorisation). It is never success and never failure.
	StatePending    State = "pending"
	StateSuccessful State = "successful"
	StateFailed     State = "failed"
)

// Destination is where the money goes. The account name must be the verified
// name from the provider's name enquiry.
type Destination struct {
	BankCode      string
	AccountNumber string
	AccountName   string
}

type TransferRequest struct {
	// Reference is the deterministic, provider-unique reference for this line.
	Reference   string
	Amount      money.Kobo
	Destination Destination
	Narration   string
}

type TransferStatus struct {
	State  State
	Detail string
}

// Provider is the transfer side of a payment provider.
//
// Transfer may be called again with the same reference only after
// TransferStatus has been asked first. Any error other than ErrRejected means
// the outcome is unknown: money may or may not have moved.
type Provider interface {
	Transfer(ctx context.Context, req TransferRequest) (TransferStatus, error)
	// TransferStatus returns ErrNotFound when the provider has never seen the reference.
	TransferStatus(ctx context.Context, reference string) (TransferStatus, error)
}
