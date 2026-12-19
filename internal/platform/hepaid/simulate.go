package hepaid

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"paysplit/internal/money"
)

var simKey = regexp.MustCompile(`^[A-Za-z0-9-]{1,32}$`)

// SimulatedDeposit is a deposit that did not happen at a bank: a
// virtual_account.credited event built and signed by us, for the one
// situation where HePaid's test server gives no way to make a real one. It is
// the same shape HePaid documents, so it goes through exactly the code a real
// event does. Its event id starts with SimulatedPrefix so it is recognisable
// in the inbox, and a live-mode server ignores it.
type SimulatedDeposit struct {
	// Account is the salary account's reference (the user id).
	Account string
	Amount  money.Kobo
	// Fee is what HePaid is taken to keep; it must be below Amount.
	Fee money.Kobo
	// Key makes the event and transaction ids repeatable (1 to 32 letters,
	// digits or dashes), so the same deposit can be sent twice to show that a
	// replay changes nothing. Empty means a fresh random id.
	Key string
	At  time.Time
}

// Build returns the JSON body and the HePaid-Signature value for secret.
func (d SimulatedDeposit) Build(secret string) (body []byte, signature string, err error) {
	switch {
	case d.Account == "":
		return nil, "", errors.New("account reference is required")
	case d.Amount <= 0:
		return nil, "", errors.New("amount must be positive")
	case d.Fee < 0 || d.Fee >= d.Amount:
		return nil, "", errors.New("fee must be zero or more and below the amount")
	}
	suffix := d.Key
	if suffix == "" {
		var n [8]byte
		if _, err := rand.Read(n[:]); err != nil {
			return nil, "", fmt.Errorf("no randomness: %w", err)
		}
		suffix = hex.EncodeToString(n[:])
	} else if !simKey.MatchString(suffix) {
		return nil, "", errors.New("key must be 1 to 32 letters, digits or dashes")
	}
	at := d.At.UTC()
	ev := map[string]any{
		"id":        SimulatedPrefix + suffix,
		"type":      "virtual_account.credited",
		"createdAt": at.Format(time.RFC3339),
		"mode":      ModeTest,
		"data": map[string]any{
			"transaction": map[string]any{
				"id": "sim-txn-" + suffix, "reference": "SIM-" + suffix, "status": "Succeeded",
				"amount": int64(d.Amount), "amountPaid": int64(d.Amount), "fee": int64(d.Fee),
				"paymentMethod": "BankTransfer", "source": "VirtualAccount", "paidAt": at.Format(time.RFC3339),
			},
			"virtualAccount": map[string]any{"reference": d.Account, "currency": "NGN"},
		},
	}
	body, err = json.Marshal(ev)
	if err != nil {
		return nil, "", err
	}
	return body, Sign(secret, at, body), nil
}
