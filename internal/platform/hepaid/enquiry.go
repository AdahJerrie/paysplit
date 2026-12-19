package hepaid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"paysplit/internal/payment"
)

type accountResult struct {
	AccountNumber string `json:"accountNumber"`
	AccountName   string `json:"accountName"`
	BankCode      string `json:"bankCode"`
}

// ResolveAccount asks HePaid for the name a bank holds for an account
// (GET /banks/resolve).
//
// payment.ErrAccountNotFound is returned only for HePaid's own definite answer:
// HTTP 422 with error code invalid_recipient ("No account matches that bank
// code and account number"), seen from the real test server for a made-up
// account. Everything else (a timeout, 401, 429, 5xx, no_gateway_available, an
// unreadable or mismatched answer, an unknown bank code) is a plain error: the
// answer is unknown, and the caller must not tell a customer their account does
// not exist. Errors never carry the account number.
func (c *Client) ResolveAccount(ctx context.Context, bankCode, accountNumber string) (string, error) {
	if bankCode == "" || accountNumber == "" {
		return "", errors.New("hepaid: bank code and account number are required")
	}
	q := url.Values{"currency": {"NGN"}, "bankCode": {bankCode}, "accountNumber": {accountNumber}}
	status, env, err := c.call(ctx, http.MethodGet, "/banks/resolve?"+q.Encode(), nil)
	if err != nil {
		return "", fmt.Errorf("hepaid: name enquiry: %w", err)
	}
	if status/100 == 2 && env.Success {
		var r accountResult
		if err := json.Unmarshal(env.Data, &r); err != nil {
			return "", errors.New("hepaid: unreadable name enquiry result")
		}
		name := strings.Join(strings.Fields(r.AccountName), " ")
		if name == "" {
			return "", errors.New("hepaid: name enquiry returned no name")
		}
		if (r.AccountNumber != "" && r.AccountNumber != accountNumber) || (r.BankCode != "" && r.BankCode != bankCode) {
			return "", errors.New("hepaid: name enquiry answered for a different account")
		}
		return name, nil
	}
	if status == http.StatusUnprocessableEntity && env.code() == "invalid_recipient" {
		return "", withDetail(fmt.Errorf("%w: HTTP %d code %q", payment.ErrAccountNotFound, status, env.code()), env)
	}
	return "", withDetail(fmt.Errorf("hepaid: name enquiry not available (HTTP %d, code %q)", status, env.code()), env)
}
