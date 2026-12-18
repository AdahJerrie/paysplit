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
// payment.ErrAccountNotFound is returned only when Monnify answers with HTTP
// 400 or 422, a Monnify response code, and a code other than 99. Monnify
// documents 99 as "an unexpected error", which says nothing about the account,
// and a 404 usually means the path is wrong, so neither may tell a customer
// that their account does not exist. Anything else (a timeout, 401, 404, 429,
// 5xx, an unreadable or mismatched answer) is a plain error: the answer is
// unknown. Errors never carry the account number.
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
	case (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) && env.ResponseCode != "" && env.ResponseCode != "99":
		return "", withDetail(fmt.Errorf("%w: HTTP %d code %q", payment.ErrAccountNotFound, status, env.ResponseCode), env)
	}
	return "", withDetail(fmt.Errorf("monnify: name enquiry not available (HTTP %d, code %q)", status, env.ResponseCode), env)
}
