package hepaid

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"paysplit/internal/salaryacct"
)

var _ salaryacct.Provider = (*Client)(nil)

type identity struct {
	Type   string `json:"type"`
	Number string `json:"number"`
}

type customer struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

type reserveBody struct {
	Reference   string    `json:"reference"`
	Customer    customer  `json:"customer"`
	AccountName string    `json:"accountName,omitempty"`
	Currency    string    `json:"currency"`
	Identity    *identity `json:"identity,omitempty"`
}

type virtualAccountData struct {
	Reference string `json:"reference"`
	Status    string `json:"status"`
	Accounts  []struct {
		BankCode      string `json:"bankCode"`
		BankName      string `json:"bankName"`
		AccountNumber string `json:"accountNumber"`
		AccountName   string `json:"accountName"`
	} `json:"accounts"`
}

// Reserve creates the user's salary (virtual) account, or returns the one that
// already exists for this reference (the user id).
//
// A virtual account can come back "Pending" while the bank reserves it. A
// repeated create would only replay that stored answer, so a Pending (or empty)
// answer, and a duplicate_reference, are followed by a GET of the reference.
// HePaid may give several accounts at different banks; they all credit this
// user, and the first valid ten-digit one is used.
//
// salaryacct.ErrRejected means HePaid refused this customer for good
// (gateway_refused, validation_failed). Everything else is ErrUnavailable and
// can be tried again. Errors never carry the BVN, NIN or HePaid's message.
func (c *Client) Reserve(ctx context.Context, req salaryacct.ReserveRequest) (salaryacct.Account, error) {
	if !referenceRe.MatchString(req.Reference) || strings.TrimSpace(req.CustomerEmail) == "" || strings.TrimSpace(req.AccountName) == "" {
		return salaryacct.Account{}, fmt.Errorf("%w: reference, name and email are required", salaryacct.ErrRejected)
	}
	body := reserveBody{
		Reference:   req.Reference,
		Customer:    customer{Email: strings.TrimSpace(req.CustomerEmail), Name: truncateRunes(strings.TrimSpace(req.CustomerName), 100)},
		AccountName: truncateRunes(strings.TrimSpace(req.AccountName), 100),
		Currency:    "NGN",
	}
	switch {
	case req.BVN != "":
		body.Identity = &identity{Type: "Bvn", Number: req.BVN}
	case req.NIN != "":
		body.Identity = &identity{Type: "Nin", Number: req.NIN}
	}

	status, env, err := c.call(ctx, http.MethodPost, "/virtual-accounts", body)
	if err != nil {
		return c.lookupOr(ctx, req.Reference, fmt.Errorf("%w: %v", salaryacct.ErrUnavailable, err))
	}
	switch {
	case status/100 == 2 && env.Success:
		if a, ok := pickAccount(env, req.Reference); ok {
			return a, nil
		}
		return c.lookupOr(ctx, req.Reference, fmt.Errorf("%w: account is not ready yet", salaryacct.ErrUnavailable))
	case status == http.StatusConflict && env.code() == "duplicate_reference":
		return c.lookupOr(ctx, req.Reference, fmt.Errorf("%w: reference exists but no account is ready", salaryacct.ErrUnavailable))
	case (status == http.StatusUnprocessableEntity && env.code() == "gateway_refused") ||
		(status == http.StatusBadRequest && env.code() == "validation_failed"):
		return salaryacct.Account{}, withDetail(fmt.Errorf("%w: HTTP %d code %q", salaryacct.ErrRejected, status, env.code()), env)
	}
	return salaryacct.Account{}, withDetail(fmt.Errorf("%w: HTTP %d code %q", salaryacct.ErrUnavailable, status, env.code()), env)
}

// lookupOr returns the account HePaid already holds for the reference, or
// fallback when there is none.
func (c *Client) lookupOr(ctx context.Context, reference string, fallback error) (salaryacct.Account, error) {
	status, env, err := c.call(ctx, http.MethodGet, "/virtual-accounts/"+url.PathEscape(reference), nil)
	if err == nil && status/100 == 2 && env.Success {
		if a, ok := pickAccount(env, reference); ok {
			return a, nil
		}
	}
	return salaryacct.Account{}, fallback
}

func pickAccount(env envelope, reference string) (salaryacct.Account, bool) {
	var d virtualAccountData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return salaryacct.Account{}, false
	}
	if d.Reference != "" && d.Reference != reference {
		return salaryacct.Account{}, false
	}
	switch strings.ToLower(d.Status) {
	case "active", "":
	default:
		return salaryacct.Account{}, false // Pending, Failed, Deallocated
	}
	for _, a := range d.Accounts {
		if accountNumberRe.MatchString(a.AccountNumber) && strings.TrimSpace(a.BankCode) != "" {
			return salaryacct.Account{
				Number:      a.AccountNumber,
				BankCode:    strings.TrimSpace(a.BankCode),
				BankName:    strings.Join(strings.Fields(a.BankName), " "),
				AccountName: strings.Join(strings.Fields(a.AccountName), " "),
			}, true
		}
	}
	return salaryacct.Account{}, false
}
