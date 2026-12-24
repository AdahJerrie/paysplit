package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"paysplit/internal/history"
	"paysplit/internal/identity"
)

// History is what the history endpoint needs from history.Service.
type History interface {
	List(ctx context.Context, p identity.Principal, limit, offset int) (history.Page, error)
}

func (h *handlers) historyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /history", h.approved(h.listHistory))
}

type historyLineJSON struct {
	Rule            string     `json:"rule"`
	DestinationType string     `json:"destination_type"`
	Destination     string     `json:"destination"`
	Priority        int        `json:"priority"`
	RequestedKobo   int64      `json:"requested_kobo"`
	AvailableKobo   int64      `json:"available_kobo"`
	Status          string     `json:"status"`
	SkipReason      string     `json:"skip_reason,omitempty"`
	CompletedAt     *time.Time `json:"completed_at,omitempty"`
}

type historyCreditJSON struct {
	CreditID      string            `json:"credit_id"`
	AmountKobo    int64             `json:"amount_kobo"`
	SettledAt     time.Time         `json:"settled_at"`
	Status        string            `json:"status"`
	Source        string            `json:"source,omitempty"`
	AllocatedKobo int64             `json:"allocated_kobo"`
	RemainderKobo int64             `json:"remainder_kobo"`
	Lines         []historyLineJSON `json:"lines"`
}

// intParam reads an optional non-negative integer query parameter.
func intParam(r *http.Request, name string, def, min, max int) (int, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		return 0, errBadRequest(name + " must be a whole number from " + strconv.Itoa(min) + " to " + strconv.Itoa(max))
	}
	return n, nil
}

func (h *handlers) listHistory(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	limit, err := intParam(r, "limit", history.DefaultLimit, 1, history.MaxLimit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	offset, err := intParam(r, "offset", 0, 0, 1_000_000)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	pg, err := h.History.List(r.Context(), p, limit, offset)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]historyCreditJSON, 0, len(pg.Credits))
	for _, c := range pg.Credits {
		out = append(out, toHistoryCreditJSON(c))
	}
	writeJSON(w, http.StatusOK, map[string]any{"history": out, "limit": pg.Limit, "offset": pg.Offset, "has_more": pg.HasMore})
}

func toHistoryCreditJSON(c history.Credit) historyCreditJSON {
	lines := make([]historyLineJSON, 0, len(c.Lines))
	for _, l := range c.Lines {
		lines = append(lines, historyLineJSON{Rule: l.Rule, DestinationType: l.DestinationType, Destination: l.Destination,
			Priority: l.Priority, RequestedKobo: l.RequestedKobo, AvailableKobo: l.AvailableKobo, Status: l.Status, SkipReason: l.SkipReason, CompletedAt: l.CompletedAt})
	}
	return historyCreditJSON{CreditID: c.ID, AmountKobo: c.AmountKobo, SettledAt: c.SettledAt, Status: c.Status,
		Source: c.Source, AllocatedKobo: c.AllocatedKobo, RemainderKobo: c.RemainderKobo, Lines: lines}
}
