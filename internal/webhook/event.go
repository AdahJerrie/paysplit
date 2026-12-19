// Package webhook turns a verified provider notification into ledger changes.
// It never trusts a body until the provider's parser has verified the
// signature, and it records every event once in the inbox before acting.
package webhook

import (
	"errors"

	"paysplit/internal/money"
	"paysplit/internal/split"
)

var (
	// ErrInvalidSignature is returned before any database access.
	ErrInvalidSignature = errors.New("webhook: invalid signature")
	// ErrMalformed means the body is signed but unusable (missing or bad fields).
	ErrMalformed = errors.New("webhook: malformed event")
)

// Kind says what ingestion should do with an event.
type Kind int

const (
	// KindIgnored events are recorded in the inbox and otherwise left alone.
	KindIgnored Kind = iota
	// KindPayIn is money that arrived for a user.
	KindPayIn
	// KindTransferSettled is a provider's final answer about one transfer.
	KindTransferSettled
)

// Event is a provider notification in the shape ingestion needs. It carries
// no provider-specific names, so another provider is another Parser.
type Event struct {
	Provider string
	// EventID is unique per provider; (Provider, EventID) is the inbox key.
	EventID string
	Type    string
	Kind    Kind

	// KindPayIn
	AccountRef     string // the reserved account's reference; maps to a user
	TransactionRef string // the provider's transaction reference
	Amount         money.Kobo
	// Fee is what the provider kept out of Amount. PaySplit bears it: the user
	// is credited Amount and the fee is booked as an expense (ADR-036). Zero
	// when the provider took none or does not say.
	Fee money.Kobo

	// KindTransferSettled
	TransferRef string
	Outcome     split.Outcome

	// Note explains why a KindIgnored event is ignored.
	Note string
}

// Parser verifies and reads one provider's webhooks.
type Parser interface {
	// Verify checks the signature over the raw body. It must not look at the
	// body's meaning.
	Verify(body []byte, signature string) error
	// Parse reads a body that Verify accepted.
	Parse(body []byte) (Event, error)
}
