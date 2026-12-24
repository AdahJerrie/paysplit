package httpapi

import (
	"context"
	"net/http"
	"time"

	"paysplit/internal/identity"
	"paysplit/internal/money"
	"paysplit/internal/runnow"
)

// RunNow is what the Run Now endpoints need from runnow.Service.
type RunNow interface {
	Preview(ctx context.Context, p identity.Principal) (runnow.Preview, error)
	Confirm(ctx context.Context, p identity.Principal, creditID, plan string) (runnow.Outcome, error)
	ConfirmBalance(ctx context.Context, p identity.Principal, expected money.Kobo, plan string) (runnow.Outcome, error)
}

func (h *handlers) runNowRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /run-now/preview", h.approved(h.runNowPreview))
	mux.HandleFunc("POST /run-now", h.approved(h.runNowConfirm))
}

type runNowLineJSON struct {
	Rule            string `json:"rule,omitempty"`
	DestinationType string `json:"destination_type,omitempty"`
	Destination     string `json:"destination,omitempty"`
	Priority        int    `json:"priority,omitempty"`
	RequestedKobo   int64  `json:"requested_kobo"`
	AvailableKobo   int64  `json:"available_kobo"`
	Status          string `json:"status"`
}

func runNowLines(ls []runnow.Line) []runNowLineJSON {
	out := make([]runNowLineJSON, 0, len(ls))
	for _, l := range ls {
		out = append(out, runNowLineJSON{l.Rule, l.DestinationType, l.Destination, l.Priority, int64(l.Requested), int64(l.Available), l.Status})
	}
	return out
}

func (h *handlers) runNowPreview(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	pv, err := h.RunNow.Preview(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"source": pv.Source, "credit_id": pv.CreditID, "amount_kobo": int64(pv.Amount), "settled_at": pv.SettledAt.UTC().Format(time.RFC3339),
		"lines": runNowLines(pv.Lines), "allocated_kobo": int64(pv.Allocated), "remainder_kobo": int64(pv.Remainder), "status": pv.Status,
		"plan_hash": pv.PlanHash,
	})
}

func (h *handlers) runNowConfirm(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in struct {
		CreditID string `json:"credit_id"`
		// Source "balance" splits the salary balance; AmountKobo must be the
		// amount shown in the preview.
		Source     string `json:"source"`
		AmountKobo int64  `json:"amount_kobo"`
		// PlanHash is the plan_hash from the preview being confirmed.
		PlanHash string `json:"plan_hash"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	if in.PlanHash == "" {
		writeJSON(w, http.StatusUnprocessableEntity, errorBody{Error: "validation", Fields: map[string]string{"plan_hash": "send the plan_hash from the preview you are confirming"}})
		return
	}
	var (
		o   runnow.Outcome
		err error
	)
	if in.Source == runnow.SourceBalance {
		o, err = h.RunNow.ConfirmBalance(r.Context(), p, money.Kobo(in.AmountKobo), in.PlanHash)
	} else {
		o, err = h.RunNow.Confirm(r.Context(), p, in.CreditID, in.PlanHash)
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"credit_id": o.CreditID, "execution_id": o.ExecutionID, "status": o.Status, "source": "manual", "funds": o.Source,
		"remainder_kobo": int64(o.Remainder), "lines": runNowLines(o.Lines),
	})
}
