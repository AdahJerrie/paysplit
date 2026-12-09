package split

import (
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
