package hepaid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"paysplit/internal/payment"
)

// referenceRe is HePaid's rule for a reference: letters, digits and . _ : -,
// at most 100 characters. Our transfer references (ps_ + 32 hex) fit.
var referenceRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,100}$`)

var accountNumberRe = regexp.MustCompile(`^[0-9]{10}$`)

type transferBody struct {
	Reference string    `json:"reference"`
	Narration string    `json:"narration,omitempty"`
	Amount    int64     `json:"amount"`
	Currency  string    `json:"currency"`
	Recipient recipient `json:"recipient"`
}

type recipient struct {
	BankCode      string `json:"bankCode"`
	AccountNumber string `json:"accountNumber"`
	AccountName   string `json:"accountName"`
}

type transferData struct {
	Reference     string `json:"reference"`
	Status        string `json:"status"`
	FailureReason string `json:"failureReason"`
}

// Transfer sends money (POST /transfers) with the line's deterministic
// reference. HePaid refuses a second transfer with the same reference
// (409 duplicate_reference), which is what makes a lost answer harmless.
//
// payment.ErrRejected is returned only when HePaid says, with its own error
// code, that the request itself is wrong (400 validation_failed), or when our
// own checks stop it before anything is sent. Every other failure (a timeout,
// 401, 403, 429, 5xx, an empty balance, a disabled product, an idempotency
// conflict, an unreadable answer) leaves the outcome unknown or the send
// retryable, so it is a plain error and the caller asks TransferStatus first.
func (c *Client) Transfer(ctx context.Context, req payment.TransferRequest) (payment.TransferStatus, error) {
	d := req.Destination
	switch {
	case !referenceRe.MatchString(req.Reference):
		return payment.TransferStatus{}, fmt.Errorf("%w: reference is not valid for HePaid", payment.ErrRejected)
	case req.Amount <= 0:
		return payment.TransferStatus{}, fmt.Errorf("%w: amount must be positive", payment.ErrRejected)
	case d.BankCode == "" || !accountNumberRe.MatchString(d.AccountNumber) || strings.TrimSpace(d.AccountName) == "":
		return payment.TransferStatus{}, fmt.Errorf("%w: destination is incomplete", payment.ErrRejected)
	}
	body := transferBody{
		Reference: req.Reference,
		Narration: truncateRunes(strings.TrimSpace(req.Narration), 100),
		Amount:    int64(req.Amount),
		Currency:  "NGN",
		Recipient: recipient{BankCode: d.BankCode, AccountNumber: d.AccountNumber, AccountName: d.AccountName},
	}
	status, env, err := c.call(ctx, http.MethodPost, "/transfers", body)
	if err != nil {
		return payment.TransferStatus{}, fmt.Errorf("hepaid: transfer: %w", err)
	}
	switch {
	case status/100 == 2 && env.Success:
		return c.readTransfer(env, req.Reference)
	case status == http.StatusConflict && env.code() == "duplicate_reference":
		// We have sent this reference before. Report what HePaid knows.
		return c.TransferStatus(ctx, req.Reference)
	case status == http.StatusBadRequest && env.code() == "validation_failed":
		return payment.TransferStatus{}, withDetail(fmt.Errorf("%w: HTTP %d code %q", payment.ErrRejected, status, env.code()), env)
	}
	return payment.TransferStatus{}, withDetail(fmt.Errorf("hepaid: transfer not accepted (HTTP %d, code %q)", status, env.code()), env)
}

// TransferStatus asks HePaid what it knows about a reference
// (GET /transfers/{reference}). payment.ErrNotFound only for 404 not_found.
func (c *Client) TransferStatus(ctx context.Context, reference string) (payment.TransferStatus, error) {
	if !referenceRe.MatchString(reference) {
		return payment.TransferStatus{}, errors.New("hepaid: reference is not valid for HePaid")
	}
	status, env, err := c.call(ctx, http.MethodGet, "/transfers/"+url.PathEscape(reference), nil)
	if err != nil {
		return payment.TransferStatus{}, fmt.Errorf("hepaid: transfer status: %w", err)
	}
	switch {
	case status/100 == 2 && env.Success:
		return c.readTransfer(env, reference)
	case status == http.StatusNotFound && env.code() == "not_found":
		return payment.TransferStatus{}, payment.ErrNotFound
	}
	return payment.TransferStatus{}, withDetail(fmt.Errorf("hepaid: transfer status not available (HTTP %d, code %q)", status, env.code()), env)
}

func (c *Client) readTransfer(env envelope, reference string) (payment.TransferStatus, error) {
	var t transferData
	if err := json.Unmarshal(env.Data, &t); err != nil {
		return payment.TransferStatus{}, errors.New("hepaid: unreadable transfer")
	}
	if t.Reference != "" && t.Reference != reference {
		return payment.TransferStatus{}, errors.New("hepaid: answer is for a different transfer")
	}
	return MapStatus(t.Status, t.FailureReason)
}

// MapStatus turns HePaid's status into ours. Pending and Processing are
// "pending": never success, never failure. Reversed is an error wrapping
// payment.ErrReversed, because what a reversal does to the books is a decision
// for reconciliation. An unknown status is an error, so it is never guessed.
func MapStatus(status, failureReason string) (payment.TransferStatus, error) {
	reason := truncateRunes(strings.Join(strings.Fields(failureReason), " "), 200)
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "processing":
		return payment.TransferStatus{State: payment.StatePending}, nil
	case "succeeded":
		return payment.TransferStatus{State: payment.StateSuccessful}, nil
	case "failed":
		return payment.TransferStatus{State: payment.StateFailed, Detail: reason}, nil
	case "reversed":
		return payment.TransferStatus{}, fmt.Errorf("%w: status reversed", payment.ErrReversed)
	}
	return payment.TransferStatus{}, errors.New("hepaid: unknown transfer status")
}
