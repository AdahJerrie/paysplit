package monnify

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

var _ payment.AccountResolver = (*Client)(nil)

type accountResult struct {
	AccountNumber string `json:"accountNumber"`
	AccountName   string `json:"accountName"`
	BankCode      string `json:"bankCode"`
}

// ResolveAccount asks Monnify's Validate Bank Account service for the name a
// bank holds for an account. The v1 path answers "deprecated" (HTTP 422, code
// 99); v2 takes the same two query parameters.
//
// payment.ErrAccountNotFound is returned only for the one answer seen from the
// real sandbox for a wrong number: a 4xx whose message says the account details
// are invalid (HTTP 404, code "99", "Invalid account details supplied"). Code 99
// alone is not enough: Monnify also used it for "this endpoint is deprecated"
// (HTTP 422), and its docs call it "an unexpected error". Anything else (a
// timeout, 401, 429, 5xx, a wrong path, an unreadable or mismatched answer) is a
// plain error: the answer is unknown, and the caller must not tell a customer
// their account does not exist. Errors never carry the account number.
func (c *Client) ResolveAccount(ctx context.Context, bankCode, accountNumber string) (string, error) {
	if bankCode == "" || accountNumber == "" {
		return "", errors.New("monnify: bank code and account number are required")
	}
	path := "/api/v2/disbursements/account/validate?accountNumber=" + url.QueryEscape(accountNumber) + "&bankCode=" + url.QueryEscape(bankCode)
	status, env, err := c.call(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", fmt.Errorf("monnify: name enquiry: %w", err)
	}
	if status/100 == 2 && env.ResponseCode == "0" && env.RequestSuccessful {
		var r accountResult
		if err := json.Unmarshal(env.ResponseBody, &r); err != nil {
			return "", errors.New("monnify: unreadable name enquiry result")
		}
		name := strings.Join(strings.Fields(r.AccountName), " ")
		if name == "" {
			return "", errors.New("monnify: name enquiry returned no name")
		}
		if (r.AccountNumber != "" && r.AccountNumber != accountNumber) || (r.BankCode != "" && r.BankCode != bankCode) {
			return "", errors.New("monnify: name enquiry answered for a different account")
		}
		return name, nil
	}
	switch {
	case status/100 == 4 && !env.RequestSuccessful && strings.Contains(strings.ToLower(strings.Join(strings.Fields(env.ResponseMessage), " ")), "invalid account"):
		return "", withDetail(fmt.Errorf("%w: HTTP %d code %q", payment.ErrAccountNotFound, status, env.ResponseCode), env)
	}
	return "", withDetail(fmt.Errorf("monnify: name enquiry not available (HTTP %d, code %q)", status, env.ResponseCode), env)
}
