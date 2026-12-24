package httpapi

import (
	"context"
	"net/http"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/catalog"
	"paysplit/internal/identity"
	"paysplit/internal/transactions"
)

// Catalog is what the customer endpoints need from the catalog service.
type Catalog interface {
	CreateWallet(ctx context.Context, p identity.Principal, in catalog.WalletInput) (catalog.Wallet, error)
	ListWallets(ctx context.Context, p identity.Principal) ([]catalog.WalletView, error)
	GetWallet(ctx context.Context, p identity.Principal, id string) (catalog.WalletDetail, error)
	UpdateWallet(ctx context.Context, p identity.Principal, id string, in catalog.WalletInput) (catalog.Wallet, error)
	DeleteWallet(ctx context.Context, p identity.Principal, id string) error

	CreateBeneficiary(ctx context.Context, p identity.Principal, in catalog.BeneficiaryInput) (catalog.Beneficiary, error)
	ListBeneficiaries(ctx context.Context, p identity.Principal) ([]catalog.Beneficiary, error)
	GetBeneficiary(ctx context.Context, p identity.Principal, id string) (catalog.BeneficiaryDetail, error)
	GetRule(ctx context.Context, p identity.Principal, id string) (catalog.RuleDetail, error)
	UpdateBeneficiary(ctx context.Context, p identity.Principal, id string, in catalog.BeneficiaryInput) (catalog.Beneficiary, error)
	DeleteBeneficiary(ctx context.Context, p identity.Principal, id string) error

	CreateRule(ctx context.Context, p identity.Principal, in catalog.RuleInput) (catalog.Rule, error)
	ListRules(ctx context.Context, p identity.Principal) ([]catalog.Rule, error)
	UpdateRule(ctx context.Context, p identity.Principal, id string, in catalog.RuleInput) (catalog.Rule, error)
	ActivateRule(ctx context.Context, p identity.Principal, id string) (catalog.Rule, error)
	PauseRule(ctx context.Context, p identity.Principal, id string) (catalog.Rule, error)
	DeleteRule(ctx context.Context, p identity.Principal, id string) error
}

func (h *handlers) customerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /wallets", h.approved(h.listWallets))
	mux.HandleFunc("POST /wallets", h.approved(h.createWallet))
	mux.HandleFunc("GET /wallets/{id}", h.approved(h.getWallet))
	mux.HandleFunc("PATCH /wallets/{id}", h.approved(h.updateWallet))
	mux.HandleFunc("DELETE /wallets/{id}", h.approved(h.deleteWallet))

	mux.HandleFunc("GET /beneficiaries", h.approved(h.listBeneficiaries))
	mux.HandleFunc("POST /beneficiaries", h.approved(h.createBeneficiary))
	mux.HandleFunc("GET /beneficiaries/{id}", h.approved(h.getBeneficiary))
	mux.HandleFunc("PATCH /beneficiaries/{id}", h.approved(h.updateBeneficiary))
	mux.HandleFunc("DELETE /beneficiaries/{id}", h.approved(h.deleteBeneficiary))

	mux.HandleFunc("GET /rules", h.approved(h.listRules))
	mux.HandleFunc("POST /rules", h.approved(h.createRule))
	mux.HandleFunc("GET /rules/{id}", h.approved(h.getRule))
	mux.HandleFunc("PATCH /rules/{id}", h.approved(h.updateRule))
	mux.HandleFunc("POST /rules/{id}/activate", h.approved(h.activateRule))
	mux.HandleFunc("POST /rules/{id}/pause", h.approved(h.pauseRule))
	mux.HandleFunc("DELETE /rules/{id}", h.approved(h.deleteRule))
}

// ---- views: what leaves the API. Money is integer kobo; an account number is
// never present, only its masked form. ----

type walletJSON struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Category    string    `json:"category"`
	TargetKobo  int64     `json:"target_kobo"`
	Description string    `json:"description"`
	BalanceKobo *int64    `json:"balance_kobo,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

func walletView(w catalog.Wallet) walletJSON {
	return walletJSON{ID: w.ID, Name: w.Name, Category: string(w.Category), TargetKobo: int64(w.Target),
		Description: w.Description, CreatedAt: w.CreatedAt}
}

type beneficiaryJSON struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Category      string    `json:"category"`
	BankCode      string    `json:"bank_code"`
	BankName      string    `json:"bank_name"`
	AccountNumber string    `json:"account_number"` // masked
	AccountName   string    `json:"account_name"`
	Narration     string    `json:"narration"`
	CreatedAt     time.Time `json:"created_at"`
}

func beneficiaryView(b catalog.Beneficiary) beneficiaryJSON {
	return beneficiaryJSON{ID: b.ID, Name: b.Name, Category: string(b.Category), BankCode: b.BankCode, BankName: b.BankName,
		AccountNumber: b.MaskedAccount(), AccountName: b.AccountName, Narration: b.Narration, CreatedAt: b.CreatedAt}
}

type ruleJSON struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	DestinationType string    `json:"destination_type"`
	DestinationID   string    `json:"destination_id"`
	Method          string    `json:"method"`
	AmountKobo      int64     `json:"amount_kobo"`
	BPS             int       `json:"bps"`
	Priority        int       `json:"priority"`
	Status          string    `json:"status"`
	CreatedAt       time.Time `json:"created_at"`
}

func ruleView(r catalog.Rule) ruleJSON {
	return ruleJSON{ID: r.ID, Name: r.Name, DestinationType: string(r.DestinationType), DestinationID: r.DestinationID,
		Method: string(r.Method), AmountKobo: int64(r.Amount), BPS: r.BPS, Priority: r.Priority, Status: string(r.Status),
		CreatedAt: r.CreatedAt}
}

// ---- request bodies ----

type walletBody struct {
	Name        string `json:"name"`
	Category    string `json:"category"`
	TargetKobo  int64  `json:"target_kobo"`
	Description string `json:"description"`
}

func (b walletBody) input() catalog.WalletInput {
	return catalog.WalletInput{Name: b.Name, Category: catalog.WalletCategory(b.Category), Target: b.TargetKobo, Description: b.Description}
}

type beneficiaryBody struct {
	Name          string `json:"name"`
	Category      string `json:"category"`
	BankCode      string `json:"bank_code"`
	BankName      string `json:"bank_name"`
	AccountNumber string `json:"account_number"`
	AccountName   string `json:"account_name"`
	Narration     string `json:"narration"`
}

func (b beneficiaryBody) input() catalog.BeneficiaryInput {
	return catalog.BeneficiaryInput{Name: b.Name, Category: catalog.BeneficiaryCategory(b.Category), BankCode: b.BankCode,
		BankName: b.BankName, AccountNumber: b.AccountNumber, AccountName: b.AccountName, Narration: b.Narration}
}

type ruleBody struct {
	Name            string `json:"name"`
	DestinationType string `json:"destination_type"`
	DestinationID   string `json:"destination_id"`
	Method          string `json:"method"`
	AmountKobo      int64  `json:"amount_kobo"`
	BPS             int    `json:"bps"`
	Priority        int    `json:"priority"`
}

func (b ruleBody) input() catalog.RuleInput {
	return catalog.RuleInput{Name: b.Name, DestinationType: allocation.DestinationType(b.DestinationType),
		DestinationID: b.DestinationID, Method: allocation.Method(b.Method), Amount: b.AmountKobo, BPS: b.BPS, Priority: b.Priority}
}

// ---- wallets ----

func (h *handlers) listWallets(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	ws, err := h.Catalog.ListWallets(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]walletJSON, 0, len(ws))
	for _, v := range ws {
		j := walletView(v.Wallet)
		bal := int64(v.Balance)
		j.BalanceKobo = &bal
		out = append(out, j)
	}
	writeJSON(w, http.StatusOK, map[string]any{"wallets": out})
}

// recentDetailActivity is how many of the latest transactions a wallet or
// beneficiary detail view carries; GET /transactions?destination_id= has the rest.
const recentDetailActivity = 10

// walletDetailJSON is the wallet detail (PRD FR-10). pending_kobo is always 0:
// a wallet only receives instant ledger allocations, so nothing is held, and
// the balance is the available balance. The target progress is left out when no
// target is set.
type walletDetailJSON struct {
	walletJSON
	PendingKobo        int64  `json:"pending_kobo"`
	TotalAllocatedKobo int64  `json:"total_allocated_kobo"`
	TotalMovedBackKobo int64  `json:"total_moved_back_kobo"`
	TargetProgressBPS  *int64 `json:"target_progress_bps,omitempty"`
}

func (h *handlers) getWallet(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	d, err := h.Catalog.GetWallet(r.Context(), p, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	j := walletDetailJSON{walletJSON: walletView(d.Wallet), TotalAllocatedKobo: int64(d.Allocated), TotalMovedBackKobo: int64(d.MovedBack)}
	bal := int64(d.Balance)
	j.BalanceKobo = &bal
	if bps, ok := d.TargetProgressBPS(); ok {
		j.TargetProgressBPS = &bps
	}
	activity, err := h.recentTransactions(r.Context(), p, d.ID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"wallet": j, "rule": linkedRule(d.Rule), "recent_activity": activity})
}

// linkedRule is the rule a detail view shows, or nil (JSON null) when there is none.
func linkedRule(r *catalog.Rule) *ruleJSON {
	if r == nil {
		return nil
	}
	v := ruleView(*r)
	return &v
}

// recentTransactions is the latest transactions of one wallet or beneficiary for
// a detail view: an empty list, never null, and empty when no transaction
// service is wired. GET /transactions?destination_id= pages through the rest.
func (h *handlers) recentTransactions(ctx context.Context, p identity.Principal, destinationID string) ([]transactionJSON, error) {
	out := []transactionJSON{}
	if h.Transactions == nil {
		return out, nil
	}
	pg, err := h.Transactions.List(ctx, p, transactions.Filter{DestinationID: destinationID}, recentDetailActivity, 0)
	if err != nil {
		return nil, err
	}
	for _, t := range pg.Items {
		out = append(out, toTransactionJSON(t))
	}
	return out, nil
}

// beneficiaryDetailJSON is the beneficiary detail (PRD FR-13). The account
// number is masked as everywhere else. There is no wallet balance and no
// verification section, as FR-13 says.
type beneficiaryDetailJSON struct {
	beneficiaryJSON
	TransferInProgress bool `json:"transfer_in_progress"`
}

func (h *handlers) getBeneficiary(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	d, err := h.Catalog.GetBeneficiary(r.Context(), p, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	transfers, err := h.recentTransactions(r.Context(), p, d.ID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"beneficiary":      beneficiaryDetailJSON{beneficiaryJSON: beneficiaryView(d.Beneficiary), TransferInProgress: d.TransferInProgress},
		"rule":             linkedRule(d.Rule),
		"recent_transfers": transfers,
	})
}

func (h *handlers) createWallet(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in walletBody
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	v, err := h.Catalog.CreateWallet(r.Context(), p, in.input())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, walletView(v))
}

func (h *handlers) updateWallet(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in walletBody
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	v, err := h.Catalog.UpdateWallet(r.Context(), p, r.PathValue("id"), in.input())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, walletView(v))
}

func (h *handlers) deleteWallet(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if err := h.Catalog.DeleteWallet(r.Context(), p, r.PathValue("id")); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- beneficiaries ----

func (h *handlers) listBeneficiaries(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	bs, err := h.Catalog.ListBeneficiaries(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]beneficiaryJSON, 0, len(bs))
	for _, b := range bs {
		out = append(out, beneficiaryView(b))
	}
	writeJSON(w, http.StatusOK, map[string]any{"beneficiaries": out})
}

func (h *handlers) createBeneficiary(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in beneficiaryBody
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	v, err := h.Catalog.CreateBeneficiary(r.Context(), p, in.input())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, beneficiaryView(v))
}

func (h *handlers) updateBeneficiary(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in beneficiaryBody
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	v, err := h.Catalog.UpdateBeneficiary(r.Context(), p, r.PathValue("id"), in.input())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, beneficiaryView(v))
}

func (h *handlers) deleteBeneficiary(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if err := h.Catalog.DeleteBeneficiary(r.Context(), p, r.PathValue("id")); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- rules ----

func (h *handlers) listRules(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	rs, err := h.Catalog.ListRules(r.Context(), p)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	out := make([]ruleJSON, 0, len(rs))
	for _, v := range rs {
		out = append(out, ruleView(v))
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": out})
}

type blockerJSON struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ruleDetailJSON is the rule with where it pays and whether it can run (FR-17).
// Operational is false for a draft or paused rule and for an active rule that
// something is stopping; blockers say what.
type ruleDetailJSON struct {
	ruleJSON
	DestinationName string        `json:"destination_name"`
	Operational     bool          `json:"operational"`
	Blockers        []blockerJSON `json:"blockers"`
}

type ruleRunJSON struct {
	ExecutionID   string    `json:"execution_id"`
	CreditID      string    `json:"credit_id"`
	TransactionID string    `json:"transaction_id,omitempty"` // none for a skipped run: no money moved
	Status        string    `json:"status"`
	SkipReason    string    `json:"skip_reason,omitempty"`
	RequestedKobo int64     `json:"requested_kobo"`
	AvailableKobo int64     `json:"available_kobo"`
	At            time.Time `json:"at"`
}

func (h *handlers) getRule(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	d, err := h.Catalog.GetRule(r.Context(), p, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	blockers := make([]blockerJSON, 0, len(d.Blockers))
	for _, b := range d.Blockers {
		blockers = append(blockers, blockerJSON{Code: b.Code, Message: b.Message})
	}
	runs := make([]ruleRunJSON, 0, len(d.Runs))
	for _, u := range d.Runs {
		reason := u.SkipReason
		if u.Status == "skipped_insufficient_funds" && reason == "" {
			reason = "insufficient_funds" // saved before the reason existed
		}
		runs = append(runs, ruleRunJSON{ExecutionID: u.ExecutionID, CreditID: u.CreditID, TransactionID: u.TransactionID, Status: u.Status,
			SkipReason: reason, RequestedKobo: u.RequestedKobo, AvailableKobo: u.AvailableKobo, At: u.At})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rule":        ruleDetailJSON{ruleJSON: ruleView(d.Rule), DestinationName: d.DestinationName, Operational: d.Operational, Blockers: blockers},
		"recent_runs": runs,
	})
}

func (h *handlers) createRule(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in ruleBody
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	v, err := h.Catalog.CreateRule(r.Context(), p, in.input())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, ruleView(v))
}

func (h *handlers) updateRule(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	var in ruleBody
	if err := decode(w, r, &in); err != nil {
		h.fail(w, r, err)
		return
	}
	v, err := h.Catalog.UpdateRule(r.Context(), p, r.PathValue("id"), in.input())
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ruleView(v))
}

func (h *handlers) activateRule(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	v, err := h.Catalog.ActivateRule(r.Context(), p, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ruleView(v))
}

func (h *handlers) pauseRule(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	v, err := h.Catalog.PauseRule(r.Context(), p, r.PathValue("id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, ruleView(v))
}

func (h *handlers) deleteRule(w http.ResponseWriter, r *http.Request, p identity.Principal) {
	if err := h.Catalog.DeleteRule(r.Context(), p, r.PathValue("id")); err != nil {
		h.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
