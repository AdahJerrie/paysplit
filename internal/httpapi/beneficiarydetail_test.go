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

func beneficiaryDetailRig() (*rig, *txFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	r.cat.benDetail = catalog.BeneficiaryDetail{Beneficiary: catalog.Beneficiary{ID: "b1", UserID: "u-session", Name: "Mum",
		Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank", AccountLast4: "6789", AccountName: "A MUM",
		Narration: "Monthly support", CreatedAt: time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC)}}
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	t := transactions.Tx{ID: "ln_1", Type: "beneficiary_transfer", Status: "successful", Reference: "ps_abc", AmountKobo: 10_000_000,
		OccurredAt: at, Description: "Transfer to Mum", DestinationID: "b1", DestinationName: "Mum", RuleName: "Mum"}
	f := &txFake{page: transactions.Page{Items: []transactions.Tx{t}, Limit: 10}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, Transactions: f, CookieSecure: true})
	return r, f
}

type beneficiaryDetailBody struct {
	Beneficiary map[string]any   `json:"beneficiary"`
	Rule        map[string]any   `json:"rule"`
	Transfers   []map[string]any `json:"recent_transfers"`
}

func decodeBeneficiaryDetail(t *testing.T, rec *httptest.ResponseRecorder) beneficiaryDetailBody {
	t.Helper()
	var b beneficiaryDetailBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return b
}

func TestBeneficiaryDetailShowsTheMaskedAccountTheRuleAndRecentTransfers(t *testing.T) {
	r, f := beneficiaryDetailRig()
	r.cat.benDetail.TransferInProgress = true
	r.cat.benDetail.Rule = &catalog.Rule{ID: "r1", Name: "Mum", DestinationType: allocation.DestinationBeneficiary, DestinationID: "b1",
		Method: allocation.MethodFixed, Amount: 10_000_000, Priority: 1, Status: catalog.RuleActive}
	rec := r.call("GET", "/beneficiaries/b1", "", true)
	if rec.Code != 200 || r.cat.gotUser != "u-session" || r.cat.gotID != "b1" {
		t.Fatalf("%d %s user %q id %q", rec.Code, rec.Body, r.cat.gotUser, r.cat.gotID)
	}
	b := decodeBeneficiaryDetail(t, rec)
	for k, want := range map[string]any{"id": "b1", "name": "Mum", "category": "family", "bank_name": "GTBank", "bank_code": "058",
		"account_number": "******6789", "account_name": "A MUM", "narration": "Monthly support", "transfer_in_progress": true} {
		if b.Beneficiary[k] != want {
			t.Errorf("%s = %v, want %v", k, b.Beneficiary[k], want)
		}
	}
	if b.Beneficiary["created_at"] == nil {
		t.Error("the date added is missing")
	}
	// FR-13: no wallet balance and no verification section on a beneficiary.
	for _, banned := range []string{"balance", "verif"} {
		if strings.Contains(rec.Body.String(), banned) {
			t.Errorf("%q must not appear in a beneficiary detail: %s", banned, rec.Body)
		}
	}
	if b.Rule["id"] != "r1" || b.Rule["destination_id"] != "b1" {
		t.Fatalf("rule: %+v", b.Rule)
	}
	if len(b.Transfers) != 1 || b.Transfers[0]["type"] != "beneficiary_transfer" || b.Transfers[0]["destination_id"] != "b1" {
		t.Fatalf("recent transfers: %+v", b.Transfers)
	}
	if f.filter.DestinationID != "b1" || f.limit != 10 || f.offset != 0 || f.user != "u-session" {
		t.Fatalf("transfer query: %+v limit %d offset %d user %q", f.filter, f.limit, f.offset, f.user)
	}
}

func TestBeneficiaryDetailWithNoRuleOrTransfersHasNullAndAnEmptyList(t *testing.T) {
	r, f := beneficiaryDetailRig()
	f.page = transactions.Page{}
	rec := r.call("GET", "/beneficiaries/b1", "", true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"rule":null`) || !strings.Contains(rec.Body.String(), `"recent_transfers":[]`) ||
		!strings.Contains(rec.Body.String(), `"transfer_in_progress":false`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestBeneficiaryDetailErrorsMapAndAnUnseenBeneficiaryListsNothing(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		body string
	}{
		{access.ErrNotFound, 404, "not_found"},
		{identity.ErrUnauthenticated, 401, "unauthenticated"},
		{errors.New("pq: connection refused"), 500, "internal"},
	} {
		r, f := beneficiaryDetailRig()
		r.cat.err = tc.err
		f.user = "untouched"
		rec := r.call("GET", "/beneficiaries/b1", "", true)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.body) || strings.Contains(rec.Body.String(), "connection") || f.user != "untouched" {
			t.Errorf("%v: %d %s (transfers queried for %q)", tc.err, rec.Code, rec.Body, f.user)
		}
	}
}
