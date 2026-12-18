package monnify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"

	"paysplit/internal/salaryacct"
)

var _ salaryacct.Provider = (*Client)(nil)

const reservedPath = "/api/v2/bank-transfer/reserved-accounts"

// nuban is a Nigerian bank account number: exactly ten digits.
var nuban = regexp.MustCompile(`^[0-9]{10}$`)

type reserveBody struct {
	AccountReference     string `json:"accountReference"`
	AccountName          string `json:"accountName"`
	CurrencyCode         string `json:"currencyCode"`
	ContractCode         string `json:"contractCode"`
	CustomerEmail        string `json:"customerEmail"`
	CustomerName         string `json:"customerName"`
	BVN                  string `json:"bvn,omitempty"`
	NIN                  string `json:"nin,omitempty"`
	GetAllAvailableBanks bool   `json:"getAllAvailableBanks"`
}

type reservedBody struct {
	Accounts []struct {
		BankCode      string `json:"bankCode"`
		BankName      string `json:"bankName"`
		AccountNumber string `json:"accountNumber"`
		AccountName   string `json:"accountName"`
	} `json:"accounts"`
}

// moniepointCode is the bank we prefer when Monnify offers several.
const moniepointCode = "50515"

// Reserve creates the user's reserved account, or returns the one that
// already exists for this reference.
//
// Monnify's documentation does not say what a repeated accountReference
// returns, so a failed create is followed by a lookup of that reference. If
// the lookup finds an account, that is the answer: it covers a retry after a
// timeout and an account created whose reply was lost. Only when neither works
// does the error say why. Error text never includes Monnify's free-text
// message, the BVN or the user's details.
func (c *Client) Reserve(ctx context.Context, req salaryacct.ReserveRequest) (salaryacct.Account, error) {
	if c.contract == "" {
		return salaryacct.Account{}, fmt.Errorf("%w: contract code is not configured", salaryacct.ErrUnavailable)
	}
	if req.Reference == "" || req.CustomerEmail == "" || req.AccountName == "" {
		return salaryacct.Account{}, fmt.Errorf("%w: reference, name and email are required", salaryacct.ErrRejected)
	}
	status, env, err := c.call(ctx, http.MethodPost, reservedPath, reserveBody{
		AccountReference: req.Reference, AccountName: req.AccountName, CurrencyCode: "NGN",
		ContractCode: c.contract, CustomerEmail: req.CustomerEmail, CustomerName: req.CustomerName,
		BVN: req.BVN, NIN: req.NIN, GetAllAvailableBanks: true,
	})
	if err == nil && status/100 == 2 && env.RequestSuccessful {
		if a, perr := parseReserved(env); perr == nil {
			return a, nil
		}
	}
	// The create did not give a usable account. Does one already exist?
	if a, lerr := c.lookupReserved(ctx, req.Reference); lerr == nil {
		return a, nil
	}
	switch {
	case err != nil:
		return salaryacct.Account{}, fmt.Errorf("%w: %v", salaryacct.ErrUnavailable, err)
	case status == http.StatusUnauthorized, status == http.StatusRequestTimeout, status == http.StatusTooManyRequests, status >= 500:
		return salaryacct.Account{}, fmt.Errorf("%w: HTTP %d", salaryacct.ErrUnavailable, status)
	case status/100 == 2:
		return salaryacct.Account{}, fmt.Errorf("%w: unusable reply (code %s)", salaryacct.ErrUnavailable, env.ResponseCode)
	default:
		return salaryacct.Account{}, withDetail(fmt.Errorf("%w: HTTP %d code %s", salaryacct.ErrRejected, status, env.ResponseCode), env)
	}
}

func (c *Client) lookupReserved(ctx context.Context, reference string) (salaryacct.Account, error) {
	status, env, err := c.call(ctx, http.MethodGet, reservedPath+"/"+url.PathEscape(reference), nil)
	if err != nil {
		return salaryacct.Account{}, err
	}
	if status/100 != 2 || !env.RequestSuccessful {
		return salaryacct.Account{}, errors.New("no reserved account for reference")
	}
	return parseReserved(env)
}

// parseReserved picks one account from a reply: Moniepoint when offered,
// otherwise the first. An account number that is not ten digits is refused.
func parseReserved(env envelope) (salaryacct.Account, error) {
	var b reservedBody
	if err := json.Unmarshal(env.ResponseBody, &b); err != nil {
		return salaryacct.Account{}, errors.New("unreadable reserved account")
	}
	pick := -1
	for i, a := range b.Accounts {
		if !nuban.MatchString(a.AccountNumber) {
			continue
		}
		if a.BankCode == moniepointCode {
			pick = i
			break
		}
		if pick < 0 {
			pick = i
		}
	}
	if pick < 0 {
		return salaryacct.Account{}, errors.New("no usable account in reply")
	}
	a := b.Accounts[pick]
	return salaryacct.Account{Number: a.AccountNumber, BankCode: a.BankCode, BankName: a.BankName, AccountName: a.AccountName}, nil
}
