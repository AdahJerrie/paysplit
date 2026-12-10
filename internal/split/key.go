package split

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// ErrEmptyKeyPart means a credit or rule id was empty.
var ErrEmptyKeyPart = errors.New("idempotency key needs a credit id and a rule id")

// LineIdempotencyKey is the key for one execution line. It depends only on the
// salary credit and the rule, so a retry, a replayed webhook or a second worker
// computes the same key and collides on execution_lines.idempotency_key
// instead of paying twice. One rule per destination, and one execution per
// credit, make the pair unique.
func LineIdempotencyKey(salaryCreditID, ruleID string) (string, error) {
	if strings.TrimSpace(salaryCreditID) == "" || strings.TrimSpace(ruleID) == "" {
		return "", ErrEmptyKeyPart
	}
	return "split:" + salaryCreditID + ":" + ruleID, nil
}

// TransferReference is the reference sent to the payment provider for a line:
// "ps_" and the first 32 hex characters of the SHA-256 of the line's
// idempotency key (35 characters). It depends only on the key, so every retry
// sends the same reference and the provider refuses a duplicate. The database
// has a unique index on the same expression, which lets a provider webhook
// find its line; a test keeps the two in step.
func TransferReference(idempotencyKey string) string {
	sum := sha256.Sum256([]byte(idempotencyKey))
	return "ps_" + hex.EncodeToString(sum[:])[:32]
}
