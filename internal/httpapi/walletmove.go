package httpapi

import (
	"context"
	"net/http"
	"time"

	"paysplit/internal/identity"
	"paysplit/internal/money"
	"paysplit/internal/walletmove"
)

// WalletMover is what the wallet-to-salary endpoint needs from walletmove.Service.
type WalletMover interface {
	Move(ctx context.Context, p identity.Principal, walletID, key string, amount money.Kobo) (walletmove.Result, error)
}

func (h *handlers) walletMoveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /wallets/{id}/move-to-salary", h.approved(h.walletMove))
}

// walletMove moves money from one of the caller's wallets back to their salary
// account. The Idempotency-Key header is required: a retry with the same key
// answers the first move (200) and moves nothing more.
func (h *handlers) walletMove(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in struct {
		AmountKobo int64 `json:"amount_kobo"`
	}
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	res, err := h.WalletMove.Move(r.Context(), p, r.PathValue("id"), r.Header.Get("Idempotency-Key"), money.Kobo(in.AmountKobo))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	code := http.StatusCreated
	if res.Replayed {
		code = http.StatusOK
	}
	writeJSON(w, code, map[string]any{
		"id": res.ID, "wallet_id": res.WalletID, "reference": res.Reference, "amount_kobo": int64(res.Amount), "fee_kobo": int64(res.Fee),
		"status": res.Status, "created_at": res.CreatedAt.UTC().Format(time.RFC3339), "replayed": res.Replayed,
		"wallet_balance_kobo": int64(res.WalletBalance), "salary_balance_kobo": int64(res.SalaryBalance),
	})
}
