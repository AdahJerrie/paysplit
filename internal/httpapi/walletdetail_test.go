package httpapi_test

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/catalog"
	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/transactions"
)

func detailRig() (*rig, *txFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	r.cat.detail = catalog.WalletDetail{
		Wallet:       catalog.Wallet{ID: "w1", UserID: "u-session", Name: "Rent", Category: catalog.WalletRent, Target: 100_000, CreatedAt: time.Unix(0, 0)},
		WalletTotals: catalog.WalletTotals{Allocated: 60_000, MovedBack: 25_000, Balance: 35_000},
	}
	at := time.Date(2026, 12, 22, 1, 6, 0, 0, time.UTC)
	t := transactions.Tx{ID: "wm_1", Type: "wallet_to_salary", Status: "successful", Reference: "wm_abc", AmountKobo: 25_000, OccurredAt: at,
		Description: "Moved from Rent to salary account", DestinationID: "w1", DestinationName: "Rent"}
	f := &txFake{page: transactions.Page{Items: []transactions.Tx{t}, Limit: 10}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, Transactions: f, CookieSecure: true})
	return r, f
}

type detailBody struct {
	Wallet map[string]any   `json:"wallet"`
	Rule   map[string]any   `json:"rule"`
	Recent []map[string]any `json:"recent_activity"`
}

func decodeDetail(t *testing.T, rec *httptest.ResponseRecorder) detailBody {
	t.Helper()
	var b detailBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return b
}

func TestWalletDetailShowsTheLedgerTotalsProgressAndRecentActivity(t *testing.T) {
	r, f := detailRig()
	rec := r.call("GET", "/wallets/w1", "", true)
	if rec.Code != 200 || r.cat.gotUser != "u-session" || r.cat.gotID != "w1" {
		t.Fatalf("%d %s user %q id %q", rec.Code, rec.Body, r.cat.gotUser, r.cat.gotID)
	}
	b := decodeDetail(t, rec)
	for k, want := range map[string]float64{
		"balance_kobo": 35_000, "total_allocated_kobo": 60_000, "total_moved_back_kobo": 25_000,
		"pending_kobo": 0, "target_kobo": 100_000, "target_progress_bps": 3_500,
	} {
		if got, ok := b.Wallet[k].(float64); !ok || got != want {
			t.Errorf("%s = %v, want %v", k, b.Wallet[k], want)
		}
	}
	if b.Wallet["name"] != "Rent" || b.Wallet["category"] != "rent" || b.Rule != nil {
		t.Errorf("%+v rule %v", b.Wallet, b.Rule)
	}
	if len(b.Recent) != 1 || b.Recent[0]["type"] != "wallet_to_salary" || b.Recent[0]["destination_id"] != "w1" {
		t.Fatalf("recent activity: %+v", b.Recent)
	}
	// Only this wallet's latest ten, for the signed-in user.
	if f.filter.DestinationID != "w1" || f.limit != 10 || f.offset != 0 || f.user != "u-session" {
		t.Fatalf("activity query: %+v limit %d offset %d user %q", f.filter, f.limit, f.offset, f.user)
	}
}

func TestWalletDetailLeavesOutProgressWithoutATargetAndShowsTheLinkedRule(t *testing.T) {
	r, _ := detailRig()
	r.cat.detail.Target = 0
	r.cat.detail.Rule = &catalog.Rule{ID: "r1", Name: "Rent rule", DestinationType: allocation.DestinationWallet, DestinationID: "w1",
		Method: allocation.MethodFixed, Amount: 5_000, Priority: 1, Status: catalog.RuleActive}
	rec := r.call("GET", "/wallets/w1", "", true)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "target_progress_bps") {
		t.Fatalf("no target means no progress: %d %s", rec.Code, rec.Body)
	}
	b := decodeDetail(t, rec)
	if b.Rule["id"] != "r1" || b.Rule["status"] != "active" || b.Rule["destination_id"] != "w1" {
		t.Fatalf("rule: %+v", b.Rule)
	}
}

func TestWalletDetailEmptyActivityIsAnEmptyListAndWorksWithoutTheTransactionService(t *testing.T) {
	r, f := detailRig()
	f.page = transactions.Page{}
	if rec := r.call("GET", "/wallets/w1", "", true); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"recent_activity":[]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	bare := newRig(true) // no Transactions wired
	bare.cat.detail = r.cat.detail
	if rec := bare.call("GET", "/wallets/w1", "", true); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"recent_activity":[]`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestWalletDetailErrorsMap(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		body string
	}{
		{access.ErrNotFound, 404, "not_found"},
		{identity.ErrUnauthenticated, 401, "unauthenticated"},
		{errors.New("pq: connection refused"), 500, "internal"},
	} {
		r, _ := detailRig()
		r.cat.err = tc.err
		rec := r.call("GET", "/wallets/w1", "", true)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.body) || strings.Contains(rec.Body.String(), "connection") {
			t.Errorf("%v: %d %s", tc.err, rec.Code, rec.Body)
		}
	}
}

// Someone else's wallet is the service's 404; the activity list is never asked
// for when the wallet is refused.
func TestWalletDetailDoesNotListActivityForARefusedWallet(t *testing.T) {
	r, f := detailRig()
	r.cat.err = access.ErrNotFound
	f.user = "untouched"
	if rec := r.call("GET", "/wallets/w1", "", true); rec.Code != 404 || f.user != "untouched" {
		t.Fatalf("%d, activity queried for %q", rec.Code, f.user)
	}
}
