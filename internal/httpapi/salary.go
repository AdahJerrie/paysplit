package httpapi

import (
	"context"
	"net/http"

	"paysplit/internal/identity"
	"paysplit/internal/salaryacct"
)

// SalaryAccounts is what the salary account endpoints need from salaryacct.Service.
type SalaryAccounts interface {
	Create(ctx context.Context, p identity.Principal) (salaryacct.Account, bool, error)
	Get(ctx context.Context, p identity.Principal) (salaryacct.Account, error)
}

func (h *handlers) salaryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /salary-account", h.approved(h.salaryGet))
	mux.HandleFunc("POST /salary-account", h.approved(h.salaryCreate))
}

type salaryJSON struct {
	AccountNumber string `json:"account_number"`
	BankName      string `json:"bank_name"`
	AccountName   string `json:"account_name"`
}

func toSalaryJSON(a salaryacct.Account) salaryJSON {
	return salaryJSON{AccountNumber: a.Number, BankName: a.BankName, AccountName: a.AccountName}
}

func (h *handlers) salaryGet(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	a, err := h.Salary.Get(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toSalaryJSON(a))
}

// salaryCreate makes the caller's salary account, or returns the one they
// already have (200). The user comes from the session; the body is not read.
func (h *handlers) salaryCreate(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	a, created, err := h.Salary.Create(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, toSalaryJSON(a))
}
