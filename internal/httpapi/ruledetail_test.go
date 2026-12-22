package httpapi_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/catalog"
	"paysplit/internal/identity"
)

func ruleDetailRig() *rig {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	r.cat.ruleDet = catalog.RuleDetail{
		Rule: catalog.Rule{ID: "r1", UserID: "u-session", Name: "Mum", DestinationType: allocation.DestinationBeneficiary, DestinationID: "b1",
			Method: allocation.MethodFixed, Amount: 10_000_000, Priority: 1, Status: catalog.RuleActive, CreatedAt: time.Unix(0, 0).UTC()},
		DestinationName: "Mum",
		Operational:     false,
		Blockers:        []catalog.Blocker{{Code: "last_run_failed", Message: "the last transfer failed"}},
		Runs: []catalog.RuleRun{
			{ExecutionID: "e2", CreditID: "c2", Status: "skipped_insufficient_funds", SkipReason: "transfer_limit", RequestedKobo: 10_000_000, AvailableKobo: 2_000_000, At: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)},
			{ExecutionID: "e1", CreditID: "c1", TransactionID: "ln_9", Status: "successful", RequestedKobo: 10_000_000, AvailableKobo: 90_000_000, At: time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)},
		},
	}
	return r
}

func TestRuleDetailShowsConfigurationBlockersAndRuns(t *testing.T) {
	r := ruleDetailRig()
	rec := r.call("GET", "/rules/r1", "", true)
	if rec.Code != 200 || r.cat.gotUser != "u-session" || r.cat.gotID != "r1" {
		t.Fatalf("%d %s user %q id %q", rec.Code, rec.Body, r.cat.gotUser, r.cat.gotID)
	}
	var body struct {
		Rule map[string]any   `json:"rule"`
		Runs []map[string]any `json:"recent_runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]any{"id": "r1", "name": "Mum", "destination_type": "beneficiary", "destination_id": "b1", "destination_name": "Mum",
		"method": "fixed", "status": "active", "operational": false} {
		if body.Rule[k] != want {
			t.Errorf("%s = %v, want %v", k, body.Rule[k], want)
		}
	}
	bl, _ := body.Rule["blockers"].([]any)
	if len(bl) != 1 || bl[0].(map[string]any)["code"] != "last_run_failed" {
		t.Fatalf("blockers: %v", body.Rule["blockers"])
	}
	if len(body.Runs) != 2 || body.Runs[0]["skip_reason"] != "transfer_limit" || body.Runs[0]["transaction_id"] != nil ||
		body.Runs[1]["transaction_id"] != "ln_9" || body.Runs[1]["skip_reason"] != nil {
		t.Fatalf("runs: %+v", body.Runs)
	}
}

func TestRuleDetailFillsInTheReasonOfAnOldSkippedRunAndKeepsEmptyListsEmpty(t *testing.T) {
	r := ruleDetailRig()
	r.cat.ruleDet.Blockers = nil
	r.cat.ruleDet.Operational = true
	r.cat.ruleDet.Runs = []catalog.RuleRun{{ExecutionID: "e", CreditID: "c", Status: "skipped_insufficient_funds"}}
	rec := r.call("GET", "/rules/r1", "", true)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"skip_reason":"insufficient_funds"`) ||
		!strings.Contains(rec.Body.String(), `"blockers":[]`) || !strings.Contains(rec.Body.String(), `"operational":true`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	r.cat.ruleDet.Runs = nil
	if rec := r.call("GET", "/rules/r1", "", true); !strings.Contains(rec.Body.String(), `"recent_runs":[]`) {
		t.Fatalf("%s", rec.Body)
	}
}

func TestRuleDetailErrorsMap(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		body string
	}{
		{access.ErrNotFound, 404, "not_found"},
		{identity.ErrUnauthenticated, 401, "unauthenticated"},
		{errors.New("pq: connection refused"), 500, "internal"},
	} {
		r := ruleDetailRig()
		r.cat.err = tc.err
		rec := r.call("GET", "/rules/r1", "", true)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.body) || strings.Contains(rec.Body.String(), "connection") {
			t.Errorf("%v: %d %s", tc.err, rec.Code, rec.Body)
		}
	}
}
