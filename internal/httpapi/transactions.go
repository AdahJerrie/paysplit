package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"paysplit/internal/identity"
	"paysplit/internal/transactions"
)

// Transactions is what the transaction endpoints need from transactions.Service.
type Transactions interface {
	List(ctx context.Context, p identity.Principal, f transactions.Filter, limit, offset int) (transactions.Page, error)
	Get(ctx context.Context, p identity.Principal, id string) (transactions.Tx, error)
	Receipt(ctx context.Context, p identity.Principal, id string) (transactions.Receipt, error)
	Statement(ctx context.Context, p identity.Principal, from, to time.Time) (transactions.Statement, error)
}

func (h *handlers) transactionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /transactions", h.approved(h.listTransactions))
	mux.HandleFunc("GET /transactions/{id}", h.approved(h.getTransaction))
	mux.HandleFunc("GET /transactions/{id}/receipt", h.approved(h.getReceipt))
	mux.HandleFunc("GET /statements", h.approved(h.getStatement))
}

type transactionJSON struct {
	ID            string    `json:"id"`
	Type          string    `json:"type"`
	Status        string    `json:"status"`
	Reference     string    `json:"reference"`
	AmountKobo    int64     `json:"amount_kobo"`
	OccurredAt    time.Time `json:"occurred_at"`
	Description   string    `json:"description"`
	DestinationID string    `json:"destination_id,omitempty"`
	Destination   string    `json:"destination,omitempty"`
	Rule          string    `json:"rule,omitempty"`
	CreditID      string    `json:"credit_id,omitempty"`
	ExecutionID   string    `json:"execution_id,omitempty"`
}

func toTransactionJSON(t transactions.Tx) transactionJSON {
	return transactionJSON{ID: t.ID, Type: t.Type, Status: t.Status, Reference: t.Reference, AmountKobo: t.AmountKobo, OccurredAt: t.OccurredAt,
		Description: t.Description, DestinationID: t.DestinationID, Destination: t.DestinationName, Rule: t.RuleName, CreditID: t.CreditID, ExecutionID: t.ExecutionID}
}

// dateParam reads an optional YYYY-MM-DD query parameter.
func dateParam(r *http.Request, name string, required bool) (*time.Time, error) {
	v := r.URL.Query().Get(name)
	if v == "" {
		if required {
			return nil, errBadRequest(name + " is required, use YYYY-MM-DD")
		}
		return nil, nil
	}
	t, err := transactions.Date(v)
	if err != nil {
		return nil, errBadRequest(name + " must be a date in the form YYYY-MM-DD")
	}
	return &t, nil
}

func (h *handlers) listTransactions(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	limit, err := intParam(r, "limit", transactions.DefaultLimit, 1, transactions.MaxLimit)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	offset, err := intParam(r, "offset", 0, 0, 1_000_000)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	from, err := dateParam(r, "from", false)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	to, err := dateParam(r, "to", false)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	qs := r.URL.Query()
	pg, err := h.Transactions.List(r.Context(), p, transactions.Filter{Type: qs.Get("type"), Status: qs.Get("status"),
		DestinationID: qs.Get("destination_id"), From: from, To: to, Query: qs.Get("q")}, limit, offset)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	items := make([]transactionJSON, 0, len(pg.Items))
	for _, t := range pg.Items {
		items = append(items, toTransactionJSON(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"transactions": items, "limit": pg.Limit, "offset": pg.Offset, "has_more": pg.HasMore})
}

func (h *handlers) getTransaction(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	t, err := h.Transactions.Get(r.Context(), p, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	j := toTransactionJSON(t)
	writeJSON(w, http.StatusOK, map[string]any{"transaction": j, "receipt_available": t.Status == transactions.StatusSuccessful})
}

func (h *handlers) getReceipt(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	rc, err := h.Transactions.Receipt(r.Context(), p, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"receipt_number": rc.Number, "type": rc.IssuedFor, "status": rc.Tx.Status, "amount_kobo": rc.Tx.AmountKobo, "currency": "NGN",
		"date": rc.Tx.OccurredAt, "description": rc.Tx.Description, "destination": rc.Tx.DestinationName, "rule": rc.Tx.RuleName,
		"transaction_id": rc.Tx.ID, "execution_id": rc.Tx.ExecutionID,
	})
}

func (h *handlers) getStatement(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	from, err := dateParam(r, "from", true)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	to, err := dateParam(r, "to", true)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	format := r.URL.Query().Get("format")
	if format != "" && format != "csv" && format != "pdf" {
		h.fail(w, r, errBadRequest("format must be csv or pdf"))
		return
	}
	st, err := h.Transactions.Statement(r.Context(), p, *from, *to)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	name := fmt.Sprintf("paysplit-statement-%s-to-%s", from.Format("2006-01-02"), to.Format("2006-01-02"))
	write, ctype, ext := st.WriteCSV, "text/csv; charset=utf-8", "csv"
	if format == "pdf" {
		write, ctype, ext = st.WritePDF, "application/pdf", "pdf"
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.%s"`, name, ext))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if err := write(w); err != nil {
		h.Log.Warn("statement write failed", "error", err.Error())
	}
}
