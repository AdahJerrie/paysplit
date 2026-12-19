// Package hepaidevent builds signed HePaid webhook bodies for tests, so the
// webhook, database and HTTP tests all speak the real provider's format.
package hepaidevent

import (
	"fmt"
	"time"

	"paysplit/internal/platform/hepaid"
)

// Secret is the signing secret every test parser and signer shares.
const Secret = "whsec_test0123456789abcdef"

// At is the moment tests sign events, and the clock their parser reads.
var At = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

// Parser is a test-mode parser whose clock is At.
func Parser() *hepaid.Parser {
	p, err := hepaid.NewParser(hepaid.ParserConfig{Secret: Secret, Mode: hepaid.ModeTest, Now: func() time.Time { return At }})
	if err != nil {
		panic(err)
	}
	return p
}

// Sign returns the HePaid-Signature header value for body.
func Sign(body []byte) string { return hepaid.Sign(Secret, At, body) }

// Event wraps data in HePaid's envelope.
func Event(id, typ, mode, data string) []byte {
	return []byte(fmt.Sprintf(`{"id":%q,"type":%q,"createdAt":"2026-12-25T09:00:00Z","mode":%q,"data":%s}`, id, typ, mode, data))
}

// PayIn is a successful virtual-account credit of kobo with no fee.
func PayIn(eventID, txRef, account string, kobo int64) []byte {
	return PayInFee(eventID, txRef, account, kobo, 0)
}

// PayInFee is PayIn with a provider fee.
func PayInFee(eventID, txRef, account string, kobo, fee int64) []byte {
	return Event(eventID, "virtual_account.credited", "Test", fmt.Sprintf(
		`{"transaction":{"id":"t-%s","reference":%q,"status":"Succeeded","amount":%d,"amountPaid":%d,"fee":%d,"source":"VirtualAccount"},"virtualAccount":{"reference":%q,"currency":"NGN"}}`,
		txRef, txRef, kobo, kobo, fee, account))
}

// Transfer is a transfer.succeeded, transfer.failed or transfer.reversed event
// for the transfer reference ref.
func Transfer(eventID, typ, ref string) []byte {
	status := map[string]string{"transfer.succeeded": "succeeded", "transfer.failed": "failed", "transfer.reversed": "reversed"}[typ]
	return Event(eventID, typ, "Test", fmt.Sprintf(`{"reference":%q,"status":%q}`, ref, status))
}

// TransferID is the event id the tests give a transfer event, so sending the
// same event twice is a replay and a different outcome is a different event.
func TransferID(typ, ref string) string { return "evt_" + typ + "_" + ref }
