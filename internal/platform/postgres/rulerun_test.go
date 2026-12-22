package postgres_test

import (
	"testing"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/catalog"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/split"

	"errors"
	"github.com/jackc/pgx/v5/pgtype"
)

// A run is one execution line of the rule. The detail reads them from the real
// tables, newest first, never mixes in another rule or another user's lines,
// and keeps them after the rule is deleted.
func TestRuleDetailReadsRunsFromTheDatabase(t *testing.T) {
	f := newCatFixture(t)
	p := f.approved(t)
	ben := f.ben(t, p, "Mum")
	mine := f.rule(t, p, catalog.RuleInput{Name: "Mum", DestinationType: allocation.DestinationBeneficiary, DestinationID: ben.ID,
		Method: allocation.MethodFixed, Amount: 1_000_000, Priority: 1})
	_, err := f.svc.ActivateRule(f.ctx, p, mine.ID)
	must(t, err)
	other := f.ben(t, p, "Dad")
	otherRule := f.rule(t, p, catalog.RuleInput{Name: "Dad", DestinationType: allocation.DestinationBeneficiary, DestinationID: other.ID,
		Method: allocation.MethodFixed, Amount: 500_000, Priority: 2})
	q := sqlcgen.New(f.pool)

	n := 0
	run := func(userID, ruleID, destID, status, reason string, at time.Time) (lineID string) {
		n++
		cr, err := q.InsertSalaryCredit(f.ctx, sqlcgen.InsertSalaryCreditParams{UserID: userID, Provider: "hepaid",
			ProviderReference: "rr-" + f.uuid(t), AmountKobo: 10_000_000, SettledAt: pgtype.Timestamptz{Time: at, Valid: true}})
		must(t, err)
		ex, err := q.InsertExecution(f.ctx, sqlcgen.InsertExecutionParams{SalaryCreditID: cr.ID, Source: "automatic", Status: "pending"})
		must(t, err)
		key, err := split.LineIdempotencyKey(cr.ID, ruleID)
		must(t, err)
		params := sqlcgen.InsertExecutionLineParams{ExecutionID: ex.ID, RuleID: ruleID, DestinationType: "beneficiary", DestinationID: destID,
			Priority: 1, RequestedKobo: 1_000_000, AvailableKobo: 10_000_000, Status: status, IdempotencyKey: key}
		if status != "pending" {
			params.CompletedAt = pgtype.Timestamptz{Time: at, Valid: true}
		}
		if status == "skipped_insufficient_funds" {
			params.AvailableKobo = 400_000
			if reason != "" {
				params.SkipReason = pgtype.Text{String: reason, Valid: true}
			}
		}
		l, err := q.InsertExecutionLine(f.ctx, params)
		must(t, err)
		return l.ID
	}
	base := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	paid := run(p.UserID, mine.ID, ben.ID, "successful", "", base)
	run(p.UserID, mine.ID, ben.ID, "skipped_insufficient_funds", "transfer_limit", base.Add(time.Hour))
	pending := run(p.UserID, mine.ID, ben.ID, "pending", "", base.Add(2*time.Hour))
	run(p.UserID, otherRule.ID, other.ID, "failed", "", base.Add(3*time.Hour))

	// A line carrying this rule's id under another user's credit must not appear.
	stranger := f.approved(t)
	run(stranger.UserID, mine.ID, ben.ID, "failed", "", base.Add(4*time.Hour))

	d, err := f.svc.GetRule(f.ctx, p, mine.ID)
	must(t, err)
	if len(d.Runs) != 3 || d.DestinationName != "Mum" {
		t.Fatalf("runs %+v", d.Runs)
	}
	if d.Runs[0].Status != "pending" || d.Runs[0].TransactionID != "ln_"+pending ||
		d.Runs[1].Status != "skipped_insufficient_funds" || d.Runs[1].SkipReason != "transfer_limit" || d.Runs[1].TransactionID != "" || d.Runs[1].AvailableKobo != 400_000 ||
		d.Runs[2].Status != "successful" || d.Runs[2].TransactionID != "ln_"+paid || !d.Runs[2].At.Equal(base) {
		t.Fatalf("newest first, ids and reasons: %+v", d.Runs)
	}
	// Pending is in flight, not a problem; the skipped run is older than it.
	if !d.Operational || len(d.Blockers) != 0 {
		t.Fatalf("a pending last run is not a blocker: %+v", d.Blockers)
	}

	// The other rule is judged by its own last run.
	od, err := f.svc.GetRule(f.ctx, p, otherRule.ID)
	must(t, err)
	if len(od.Runs) != 1 || od.Runs[0].Status != "failed" {
		t.Fatalf("other rule runs: %+v", od.Runs)
	}

	// Someone else's rule, and a rule id that is not one, look missing.
	for name, id := range map[string]string{"unknown": "00000000-0000-0000-0000-000000000000", "not an id": "null"} {
		if _, err := f.svc.GetRule(f.ctx, p, id); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := f.svc.GetRule(f.ctx, stranger, mine.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("another user's rule: %v", err)
	}

	// Deleting the rule removes it from view but never its runs.
	must(t, f.svc.DeleteRule(f.ctx, p, mine.ID))
	if _, err := f.svc.GetRule(f.ctx, p, mine.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("deleted rule: %v", err)
	}
	var kept int
	must(t, f.pool.QueryRow(f.ctx, `SELECT count(*) FROM execution_lines WHERE rule_id = $1::uuid`, mine.ID).Scan(&kept))
	if kept != 4 {
		t.Fatalf("a deleted rule must keep its runs, found %d lines", kept)
	}
}
