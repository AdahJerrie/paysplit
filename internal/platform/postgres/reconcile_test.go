package postgres_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/payment"
	"paysplit/internal/platform/monnify"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/reconcile"
	"paysplit/internal/split"
)

const zeroUUID = "00000000-0000-0000-0000-000000000000"

func signed(body []byte) string { return monnify.Sign(whSecret, body) }

// findLine pages through every stale pending line (the database is shared and
// holds other tests' lines) until it finds the one with this reference.
func findLine(t *testing.T, ctx context.Context, s *postgres.ReconcileStore, minAge time.Duration, ref string) (reconcile.PendingLine, bool) {
	t.Helper()
	after := zeroUUID
	for {
		page, err := s.StalePending(ctx, minAge, after, 25)
		must(t, err)
		for _, l := range page {
			if l.Reference == ref {
				return l, true
			}
			after = l.LineID
		}
		if len(page) < 25 {
			return reconcile.PendingLine{}, false
		}
	}
}

func TestReconcileStoreListsStalePendingLinesWithMessageState(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	credit := w.creditID(t, txRef)
	ref := w.transferRef(t, credit)
	key, _ := split.LineIdempotencyKey(credit, w.bank.ID)
	s := postgres.NewReconcileStore(w.pool)

	l, ok := findLine(t, w.ctx, s, 0, ref)
	if !ok {
		t.Fatal("pending bank line not listed")
	}
	if l.Message != reconcile.MessagePending || l.Amount != 100_000*100 || l.UserID != w.user || l.Age < 0 || l.Age > time.Hour {
		t.Fatalf("%+v", l)
	}
	if _, ok := findLine(t, w.ctx, s, time.Hour, ref); ok {
		t.Fatal("a line created just now was listed with a one hour minimum age")
	}

	// The wallet line is never listed (only beneficiary lines wait on a provider).
	// The worker gives up on the message: the line now reports that.
	_, err = w.pool.Exec(w.ctx, `UPDATE outbox_messages SET status='failed', completed_at=now() WHERE idempotency_key=$1`, key)
	must(t, err)
	if l, _ := findLine(t, w.ctx, s, 0, ref); l.Message != reconcile.MessageFailed {
		t.Fatalf("message %q", l.Message)
	}

	// Once settled the line is no longer pending, so it drops out.
	_, err = w.wh.Handle(w.ctx, disb("SUCCESSFUL_DISBURSEMENT", ref), signed(disb("SUCCESSFUL_DISBURSEMENT", ref)))
	must(t, err)
	if _, ok := findLine(t, w.ctx, s, 0, ref); ok {
		t.Fatal("a settled line is still listed")
	}
}

func TestReconcileStoreIssuesAreRecordedOncePerKindAndReference(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	ref := w.transferRef(t, w.creditID(t, txRef))
	line, err := w.q.GetExecutionLineByTransferReference(w.ctx, ref)
	must(t, err)
	s := postgres.NewReconcileStore(w.pool)

	issue := reconcile.Issue{Kind: reconcile.IssueStuckPending, Reference: ref, LineID: line.ID, Detail: "first"}
	must(t, s.RecordIssue(w.ctx, issue))
	issue.Detail = "second sweep, different words"
	must(t, s.RecordIssue(w.ctx, issue))
	if n := w.count(t, `SELECT count(*) FROM reconciliation_issues WHERE reference=$1`, ref); n != 1 {
		t.Fatalf("%d issues for one (kind, reference)", n)
	}
	var detail string
	must(t, w.pool.QueryRow(w.ctx, `SELECT detail FROM reconciliation_issues WHERE reference=$1`, ref).Scan(&detail))
	if detail != "first" {
		t.Fatalf("the first finding was overwritten: %q", detail)
	}
	// Another kind for the same transfer is its own finding; no line is allowed.
	must(t, s.RecordIssue(w.ctx, reconcile.Issue{Kind: reconcile.IssueUnknownToProvider, Reference: ref}))
	if n := w.count(t, `SELECT count(*) FROM reconciliation_issues WHERE reference=$1`, ref); n != 2 {
		t.Fatalf("%d issues", n)
	}
	// A line that does not exist cannot be named.
	if err := s.RecordIssue(w.ctx, reconcile.Issue{Kind: reconcile.IssueStuckPending, Reference: "ps_nope", LineID: zeroUUID}); err == nil {
		t.Fatal("an issue for a line that does not exist was accepted")
	}
	// Unknown kinds are refused by the table.
	if err := s.RecordIssue(w.ctx, reconcile.Issue{Kind: "made_up", Reference: ref}); err == nil {
		t.Fatal("unknown kind accepted")
	}

	// Frozen: identity never changes, resolving is one way, nothing is deleted.
	if _, err := w.pool.Exec(w.ctx, `UPDATE reconciliation_issues SET detail='edited' WHERE reference=$1`, ref); err == nil {
		t.Fatal("issue detail was edited")
	}
	_, err = w.pool.Exec(w.ctx, `UPDATE reconciliation_issues SET status='resolved', resolved_at=now(), resolved_note='checked with Monnify' WHERE reference=$1 AND kind='transfer_stuck_pending'`, ref)
	must(t, err)
	if _, err := w.pool.Exec(w.ctx, `UPDATE reconciliation_issues SET status='open', resolved_at=NULL WHERE reference=$1 AND kind='transfer_stuck_pending'`, ref); err == nil {
		t.Fatal("a resolved issue was reopened")
	}
	if _, err := w.pool.Exec(w.ctx, `DELETE FROM reconciliation_issues WHERE reference=$1`, ref); err == nil {
		t.Fatal("an issue was deleted")
	}
}

// A REVERSED_DISBURSEMENT webhook stored as ignored (from before reversals
// were handled) is found once, and not again after it has been reported. One
// that was handled (processed) is never listed.
func TestIgnoredReversalWebhooksAreReportedOnce(t *testing.T) {
	w := newWhFixture(t)
	ref := "ps_" + strings.ReplaceAll(w.uuid(t), "-", "")[:32]
	_, err := w.pool.Exec(w.ctx, `INSERT INTO webhook_inbox (provider, event_id, event_type, payload, status, processed_at)
		VALUES ('monnify', $1, 'REVERSED_DISBURSEMENT', '{}', 'ignored', now())`, "REVERSED_DISBURSEMENT:"+ref)
	must(t, err)
	handledRef := "ps_" + strings.ReplaceAll(w.uuid(t), "-", "")[:32]
	_, err = w.pool.Exec(w.ctx, `INSERT INTO webhook_inbox (provider, event_id, event_type, payload, status, processed_at)
		VALUES ('monnify', $1, 'REVERSED_DISBURSEMENT', '{}', 'processed', now())`, "REVERSED_DISBURSEMENT:"+handledRef)
	must(t, err)
	s := postgres.NewReconcileStore(w.pool)
	if revs, err := s.UnreportedReversals(w.ctx, 1000); err != nil {
		t.Fatal(err)
	} else {
		for _, r := range revs {
			if r.Reference == handledRef {
				t.Fatal("a handled reversal was listed")
			}
		}
	}

	has := func() bool {
		revs, err := s.UnreportedReversals(w.ctx, 1000)
		must(t, err)
		for _, r := range revs {
			if r.Reference == ref && r.EventID == "REVERSED_DISBURSEMENT:"+ref {
				return true
			}
		}
		return false
	}
	if !has() {
		t.Fatal("reversal webhook not listed")
	}
	must(t, s.RecordIssue(w.ctx, reconcile.Issue{Kind: reconcile.IssueReversedDisbursement, Reference: ref}))
	if has() {
		t.Fatal("reversal still listed after it was reported")
	}
}

// The sweep end to end on Postgres: the provider says the transfer went
// through (the webhook was lost), the sweep settles it, a second sweep and a
// late webhook change nothing.
func TestSweepSettlesALostWebhookOnPostgres(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	credit := w.creditID(t, txRef)
	ref := w.transferRef(t, credit)
	wantBooks(t, w.books(t), 300_000, 100_000, 200_000, 0) // bank line in flight

	prov := &countingProvider{sent: map[string]bool{ref: true}, state: payment.StateSuccessful}
	r := &reconcile.Reconciler{
		Store: postgres.NewReconcileStore(w.pool), Payments: prov,
		Settler: split.NewService(w.store, fixedNow(time.Now())),
		MinAge:  time.Nanosecond, // the line was created a moment ago
	}
	// The database is shared: other tests' lines are swept too, and the
	// provider knows nothing of them (ErrNotFound-like errors are reported, not fatal).
	r.Payments = onlyKnows{prov, ref}
	for i := 0; i < 2; i++ {
		_, _ = r.Sweep(w.ctx)
	}
	wantBooks(t, w.books(t), 300_000, 0, 200_000, 0)
	line, err := w.q.GetExecutionLineByTransferReference(w.ctx, ref)
	must(t, err)
	if line.Status != "successful" {
		t.Fatalf("line %s", line.Status)
	}
	if n := w.count(t, `SELECT count(*) FROM journals WHERE reference=$1`, line.IdempotencyKey+":payout_confirmed"); n != 1 {
		t.Fatalf("%d payout_confirmed journals", n)
	}
	// The late webhook is a no-op.
	r2, err := w.wh.Handle(w.ctx, disb("SUCCESSFUL_DISBURSEMENT", ref), signed(disb("SUCCESSFUL_DISBURSEMENT", ref)))
	must(t, err)
	_ = r2
	wantBooks(t, w.books(t), 300_000, 0, 200_000, 0)
}

// onlyKnows answers for one reference and says "unknown error" for all others,
// so a sweep over a shared database never touches other tests' lines.
type onlyKnows struct {
	p   *countingProvider
	ref string
}

var errNotMine = errors.New("not this test's transfer")

func (o onlyKnows) Transfer(ctx context.Context, r payment.TransferRequest) (payment.TransferStatus, error) {
	panic("the reconciler must never send")
}
func (o onlyKnows) TransferStatus(ctx context.Context, ref string) (payment.TransferStatus, error) {
	if ref != o.ref {
		return payment.TransferStatus{}, errNotMine
	}
	return o.p.TransferStatus(ctx, ref)
}
