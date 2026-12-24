package httpapi

import (
	"context"
	"net/http"

	"paysplit/internal/access"
	"paysplit/internal/dashboard"
	"paysplit/internal/identity"
	"paysplit/internal/profile"
)

// Dashboard is what GET /dashboard needs from dashboard.Service.
type Dashboard interface {
	Get(ctx context.Context, p identity.Principal) (dashboard.View, error)
}

// Profiles is what the profile endpoints need from profile.Service.
type Profiles interface {
	Get(ctx context.Context, p identity.Principal) (profile.Profile, bool, error)
	Save(ctx context.Context, p identity.Principal, country, phone string, day int) (profile.Profile, error)
}

func (h *handlers) dashboardRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /dashboard", h.approved(h.dashboardGet))
}

func (h *handlers) profileRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /profile", h.require(h.profileGet))
	mux.HandleFunc("PUT /profile", h.require(h.profilePut))
}

type profileJSON struct {
	Country           string `json:"country"`
	Phone             string `json:"phone"`
	ExpectedSalaryDay *int   `json:"expected_salary_day"`
}

func toProfileJSON(p profile.Profile) profileJSON {
	j := profileJSON{Country: p.Country, Phone: p.Phone}
	if p.ExpectedSalaryDay > 0 {
		d := p.ExpectedSalaryDay
		j.ExpectedSalaryDay = &d
	}
	return j
}

func (h *handlers) profileGet(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	pr, found, err := h.Profiles.Get(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if !found {
		h.fail(w, r, access.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, toProfileJSON(pr))
}

func (h *handlers) profilePut(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in struct {
		Country           string `json:"country"`
		Phone             string `json:"phone"`
		ExpectedSalaryDay int    `json:"expected_salary_day"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	pr, err := h.Profiles.Save(r.Context(), p, in.Country, in.Phone, in.ExpectedSalaryDay)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, toProfileJSON(pr))
}

func (h *handlers) dashboardGet(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	v, err := h.Dashboard.Get(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := map[string]any{
		"kyc":                         dashboardKYC(v),
		"salary_balance_kobo":         v.SalaryBalance,
		"wallet_total_kobo":           v.WalletTotal,
		"unread_notifications":        v.UnreadNotification,
		"prompts":                     nonNil(v.Prompts),
		"salary_awaited":              v.SalaryAwaited,
		"profile":                     nil,
		"salary_account":              nil,
		"expected_salary_date":        nil,
		"expected_salary_is_estimate": true,
	}
	if v.Profile != nil {
		out["profile"] = toProfileJSON(*v.Profile)
	}
	if v.Salary != nil {
		out["salary_account"] = toSalaryJSON(*v.Salary)
	}
	if v.ExpectedSalaryDate != nil {
		out["expected_salary_date"] = v.ExpectedSalaryDate.Format("2006-01-02")
	}
	recent := make([]historyCreditJSON, 0, len(v.Recent))
	for _, c := range v.Recent {
		recent = append(recent, toHistoryCreditJSON(c))
	}
	out["recent_credits"] = recent
	writeJSON(w, http.StatusOK, out)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// dashboardKYC leaves next_step out once there is nothing left to do.
func dashboardKYC(v dashboard.View) map[string]any {
	m := map[string]any{"status": string(v.KYCStatus)}
	if v.KYCNextStep != "" {
		m["next_step"] = v.KYCNextStep
	}
	return m
}
