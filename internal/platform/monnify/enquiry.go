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
// bank holds for an account.
//
// payment.ErrAccountNotFound is returned only when Monnify answers a request
// it understood with a client error (HTTP 400, 404 or 422): the account or the
// bank code is not valid. Anything else (a timeout, 401, 429, 5xx, an
// unreadable or mismatched answer) is a plain error: the answer is unknown,
// and the caller must not treat it as "no such account". Errors never carry
// the account number.
func (c *Client) ResolveAccount(ctx context.Context, bankCode, accountNumber string) (string, error) {
	if bankCode == "" || accountNumber == "" {
		return "", errors.New("monnify: bank code and account number are required")
	}
	path := "/api/v1/disbursements/account/validate?accountNumber=" + url.QueryEscape(accountNumber) + "&bankCode=" + url.QueryEscape(bankCode)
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
	switch status {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return "", withDetail(fmt.Errorf("%w: HTTP %d code %q", payment.ErrAccountNotFound, status, env.ResponseCode), env)
	}
	return "", withDetail(fmt.Errorf("monnify: name enquiry not available (HTTP %d, code %q)", status, env.ResponseCode), env)
}
