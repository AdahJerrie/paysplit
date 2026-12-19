package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/allocation"
	"paysplit/internal/payment"
	"paysplit/internal/platform/hepaid"
	"paysplit/internal/platform/monnify"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/reconcile"
	"paysplit/internal/split"
	"paysplit/internal/webhook"
	"paysplit/internal/worker"
)

const whSecret = "sandbox-secret"

type rulesFn func(ctx context.Context, userID string) ([]allocation.Rule, error)

func (r rulesFn) ActiveRules(ctx context.Context, u string) ([]allocation.Rule, error) {
	return r(ctx, u)
}

// whFixture is a user with a ₦200k savings rule and a ₦100k bank rule, plus a
// webhook service wired to Postgres.
type whFixture struct {
	svcFixture
	wh    *webhook.Service
	rules []allocation.Rule
	bank  allocation.Rule
}

func newWhFixture(t *testing.T) *whFixture {
	t.Helper()
	f := newSvcFixture(t)
	w := &whFixture{svcFixture: f}
	w.bank = f.toBank(t, 1, 100_000)
	w.rules = []allocation.Rule{w.bank, f.toWallet(t, 2, f.savings, 200_000)}
	p, err := monnify.NewParser(whSecret)
	must(t, err)
	clock := fixedNow(time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC))
	w.wh = webhook.NewService(p, postgres.NewWebhookStore(f.pool),
		rulesFn(func(context.Context, string) ([]allocation.Rule, error) { return w.rules, nil }),
		split.NewService(f.store, clock), clock)
	return w
}

func (w whFixture) payInBody(txRef, amount string) []byte {
	return []byte(fmt.Sprintf(`{"eventType":"SUCCESSFUL_TRANSACTION","eventData":{"product":{"reference":%q},"transactionReference":%q,"paymentStatus":"PAID","amountPaid":%q}}`, w.user, txRef, amount))
}

func (w whFixture) send(body []byte) (webhook.Result, error) {
	return w.wh.Handle(w.ctx, body, monnify.Sign(whSecret, body))
}

func (w whFixture) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	must(t, w.pool.QueryRow(w.ctx, query, args...).Scan(&n))
	return n
}

// transferRef is the provider reference of the bank line of a credit.
func (w whFixture) transferRef(t *testing.T, creditID string) string {
	t.Helper()
	key, err := split.LineIdempotencyKey(creditID, w.bank.ID)
	must(t, err)
	return split.TransferReference(key)
}

func (w whFixture) creditID(t *testing.T, txRef string) string {
	t.Helper()
	c, err := w.q.GetSalaryCreditByProviderReference(w.ctx, sqlcgen.GetSalaryCreditByProviderReferenceParams{Provider: "monnify", ProviderReference: txRef})
	must(t, err)
	return c.ID
}

func disb(event, ref string) []byte {
	return []byte(fmt.Sprintf(`{"eventType":%q,"eventData":{"reference":%q}}`, event, ref))
}

// (a) A replayed pay-in webhook creates no second credit, journal or split,
// whether it arrives later or at the same moment.
func TestWebhookReplayCreatesNoSecondCreditJournalOrSplit(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	body := w.payInBody(txRef, "600000.00")

	res, err := w.send(body)
	must(t, err)
	if res.Duplicate || res.ExecutionID == "" {
		t.Fatalf("%+v", res)
	}
	credit := w.creditID(t, txRef)
	wantBooks(t, w.books(t), 300_000, 100_000, 200_000, 0)

	// Later replays, then a burst of simultaneous deliveries.
	for i := 0; i < 3; i++ {
		r, err := w.send(body)
		must(t, err)
		if !r.Duplicate {
			t.Fatalf("replay %d not duplicate", i)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 10)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); _, errs[i] = w.send(body) }()
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}

	wantBooks(t, w.books(t), 300_000, 100_000, 200_000, 0)
	for what, q := range map[string]string{
		"credits":    `SELECT count(*) FROM salary_credits WHERE provider='monnify' AND provider_reference=$1`,
		"journals":   `SELECT count(*) FROM journals WHERE reference LIKE 'payin:monnify:' || $1`,
		"executions": `SELECT count(*) FROM split_executions e JOIN salary_credits c ON c.id = e.salary_credit_id WHERE c.provider_reference=$1`,
		"lines":      `SELECT count(*) FROM execution_lines l JOIN split_executions e ON e.id=l.execution_id JOIN salary_credits c ON c.id=e.salary_credit_id WHERE c.provider_reference=$1`,
	} {
		want := 1
		if what == "lines" {
			want = 2
		}
		if got := w.count(t, q, txRef); got != want {
			t.Errorf("%s: %d, want %d", what, got, want)
		}
	}
	if got := w.count(t, `SELECT count(*) FROM outbox_messages WHERE topic='disbursement.transfer' AND idempotency_key LIKE $1`, "split:"+credit+":%"); got != 1 {
		t.Errorf("%d transfer jobs", got)
	}
	if got := w.count(t, `SELECT count(*) FROM in_app_notifications WHERE user_id=$1 AND kind='salary_received'`, w.user); got != 1 {
		t.Errorf("%d salary notifications", got)
	}
	if got := w.count(t, `SELECT count(*) FROM webhook_inbox WHERE provider='monnify' AND event_id=$1 AND status='processed'`, txRef); got != 1 {
		t.Errorf("%d inbox rows", got)
	}
}

// (b) A confirmed payout posts in-flight -> PSP clearing and marks the line
// successful.
func TestWebhookConfirmedPayout(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	credit := w.creditID(t, txRef)
	ref := w.transferRef(t, credit)
	pspBefore := w.bal(t, w.psp)

	_, err = w.send(disb("SUCCESSFUL_DISBURSEMENT", ref))
	must(t, err)

	wantBooks(t, w.books(t), 300_000, 0, 200_000, 0)
	// PSP clearing is a debit-normal asset: the pay-in raised it, and confirming
	// the payout credits it, so it falls by exactly the transfer amount.
	if got := w.bal(t, w.psp) - pspBefore; got != -100_000*100 {
		t.Fatalf("PSP clearing moved by %d kobo, want -%d (the transfer amount)", got, 100_000*100)
	}
	line, err := w.q.GetExecutionLineByTransferReference(w.ctx, ref)
	must(t, err)
	if line.Status != "successful" || !line.CompletedAt.Valid {
		t.Fatalf("line %+v", line)
	}
	exec, err := w.q.GetExecution(w.ctx, line.ExecutionID)
	must(t, err)
	if exec.Status != "successful" || !exec.CompletedAt.Valid {
		t.Fatalf("execution %+v", exec)
	}
	if got := w.count(t, `SELECT count(*) FROM journals WHERE reference=$1`, line.IdempotencyKey+":payout_confirmed"); got != 1 {
		t.Fatalf("%d payout_confirmed journals", got)
	}

	// Replay and a conflicting answer.
	r, err := w.send(disb("SUCCESSFUL_DISBURSEMENT", ref))
	must(t, err)
	if !r.Duplicate {
		t.Fatal("replay not duplicate")
	}
	if _, err := w.send(disb("FAILED_DISBURSEMENT", ref)); err != nil {
		t.Fatalf("a contradiction must be acknowledged, got %v", err)
	}
	wantBooks(t, w.books(t), 300_000, 0, 200_000, 0)
	if got := w.count(t, `SELECT count(*) FROM webhook_inbox WHERE event_id=$1 AND status='processed'`, "FAILED_DISBURSEMENT:"+ref); got != 1 {
		t.Fatal("the contradicting event must be final in the inbox")
	}
	// A person is told: one open issue, tied to the line, however often it repeats.
	if _, err := w.send(disb("FAILED_DISBURSEMENT", ref)); err != nil {
		t.Fatal(err)
	}
	if got := w.count(t, `SELECT count(*) FROM reconciliation_issues WHERE kind=$1 AND reference=$2 AND status='open' AND line_id IS NOT NULL`,
		string(reconcile.IssueConflictingOutcome), ref); got != 1 {
		t.Fatalf("open conflicting_outcome issues = %d, want 1", got)
	}
}

// The late-success case from the evaluation: the line failed and the salary
// was handed back, then the provider says it paid after all. The books stay
// as they are (the refund stands), the event is acknowledged, and the issue is
// raised so a person can decide.
func TestWebhookLateSuccessAfterFailureRaisesIssueAndKeepsBooks(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	ref := w.transferRef(t, w.creditID(t, txRef))
	_, err = w.send(disb("FAILED_DISBURSEMENT", ref))
	must(t, err)
	before := w.books(t)
	if _, err := w.send(disb("SUCCESSFUL_DISBURSEMENT", ref)); err != nil {
		t.Fatalf("late success must be acknowledged, got %v", err)
	}
	if after := w.books(t); after != before {
		t.Fatalf("books changed: %+v -> %+v", before, after)
	}
	if got := w.count(t, `SELECT count(*) FROM reconciliation_issues WHERE kind='conflicting_outcome' AND reference=$1 AND status='open'`, ref); got != 1 {
		t.Fatalf("open issues = %d, want 1", got)
	}
}

// (c) A failed payout posts the in-flight -> salary reversal, updates the
// execution and tells the user.
func TestWebhookFailedPayoutReverses(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	ref := w.transferRef(t, w.creditID(t, txRef))

	_, err = w.send(disb("FAILED_DISBURSEMENT", ref))
	must(t, err)

	wantBooks(t, w.books(t), 400_000, 0, 200_000, 0)
	line, err := w.q.GetExecutionLineByTransferReference(w.ctx, ref)
	must(t, err)
	if line.Status != "failed" {
		t.Fatalf("line %s", line.Status)
	}
	exec, err := w.q.GetExecution(w.ctx, line.ExecutionID)
	must(t, err)
	if exec.Status != "partially_completed" {
		t.Fatalf("execution %s: the savings line succeeded and the transfer failed", exec.Status)
	}
	if got := w.count(t, `SELECT count(*) FROM journals WHERE reference=$1`, line.IdempotencyKey+":payout_failed"); got != 1 {
		t.Fatalf("%d payout_failed journals", got)
	}
	if got := w.count(t, `SELECT count(*) FROM in_app_notifications WHERE user_id=$1 AND kind='transfer_failed'`, w.user); got != 1 {
		t.Fatalf("%d transfer_failed notifications", got)
	}
	if got := w.count(t, `SELECT count(*) FROM outbox_messages WHERE idempotency_key=$1 AND topic='email.send'`, "email:transfer_failed:"+line.ID); got != 1 {
		t.Fatalf("%d transfer_failed emails", got)
	}
}

// (d) FR-27: the provider paid and later took the money back. The books get a
// new payout_reversed journal (PSP clearing -> salary); the confirmed journal
// and the line's history stay. Replays change nothing.
func TestWebhookReversalAfterSuccessReturnsMoney(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	ref := w.transferRef(t, w.creditID(t, txRef))
	_, err = w.send(disb("SUCCESSFUL_DISBURSEMENT", ref))
	must(t, err)
	wantBooks(t, w.books(t), 300_000, 0, 200_000, 0)
	pspBefore := w.bal(t, w.psp)

	_, err = w.send(disb("REVERSED_DISBURSEMENT", ref))
	must(t, err)

	wantBooks(t, w.books(t), 400_000, 0, 200_000, 0)
	// A debit to the PSP asset: it falls by the transfer amount again.
	if got := w.bal(t, w.psp) - pspBefore; got != 100_000*100 {
		t.Fatalf("PSP clearing moved by %d kobo, want +%d", got, 100_000*100)
	}
	line, err := w.q.GetExecutionLineByTransferReference(w.ctx, ref)
	must(t, err)
	if line.Status != "reversed" || !line.CompletedAt.Valid {
		t.Fatalf("line %+v", line)
	}
	exec, err := w.q.GetExecution(w.ctx, line.ExecutionID)
	must(t, err)
	if exec.Status != "successful" {
		t.Fatalf("a final execution status must not change, got %s", exec.Status)
	}
	for ev, want := range map[string]int{"payout_started": 1, "payout_confirmed": 1, "payout_reversed": 1, "payout_failed": 0} {
		if got := w.count(t, `SELECT count(*) FROM journals WHERE reference=$1`, line.IdempotencyKey+":"+ev); got != want {
			t.Fatalf("%d %s journals, want %d", got, ev, want)
		}
	}
	if got := w.count(t, `SELECT count(*) FROM in_app_notifications WHERE user_id=$1 AND kind='transfer_reversed'`, w.user); got != 1 {
		t.Fatalf("%d transfer_reversed notifications", got)
	}
	if got := w.count(t, `SELECT count(*) FROM outbox_messages WHERE idempotency_key=$1 AND topic='email.send'`, "email:transfer_reversed:"+line.ID); got != 1 {
		t.Fatalf("%d transfer_reversed emails", got)
	}

	// Replay, and a late success after the reversal: both change nothing.
	r, err := w.send(disb("REVERSED_DISBURSEMENT", ref))
	must(t, err)
	if !r.Duplicate {
		t.Fatal("replay not duplicate")
	}
	wantBooks(t, w.books(t), 400_000, 0, 200_000, 0)
	// A failed answer after a reversal contradicts the history: acknowledged,
	// books untouched, and a person is told.
	if _, err := w.send(disb("FAILED_DISBURSEMENT", ref)); err != nil {
		t.Fatalf("got %v", err)
	}
	wantBooks(t, w.books(t), 400_000, 0, 200_000, 0)
	if got := w.count(t, `SELECT count(*) FROM reconciliation_issues WHERE kind='conflicting_outcome' AND reference=$1`, ref); got != 1 {
		t.Fatalf("issues = %d, want 1", got)
	}
}

// A reversal that arrives before the success event books both steps in one
// transaction, so the money is never stuck in flight.
func TestWebhookReversalBeforeSuccessBooksBothSteps(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	ref := w.transferRef(t, w.creditID(t, txRef))

	_, err = w.send(disb("REVERSED_DISBURSEMENT", ref))
	must(t, err)

	wantBooks(t, w.books(t), 400_000, 0, 200_000, 0)
	line, err := w.q.GetExecutionLineByTransferReference(w.ctx, ref)
	must(t, err)
	if line.Status != "reversed" {
		t.Fatalf("line %s", line.Status)
	}
	for _, ev := range []string{"payout_confirmed", "payout_reversed"} {
		if got := w.count(t, `SELECT count(*) FROM journals WHERE reference=$1`, line.IdempotencyKey+":"+ev); got != 1 {
			t.Fatalf("%d %s journals", got, ev)
		}
	}
	// The late success event is now a harmless duplicate-in-effect.
	if _, err := w.send(disb("SUCCESSFUL_DISBURSEMENT", ref)); err != nil {
		t.Fatal(err)
	}
	wantBooks(t, w.books(t), 400_000, 0, 200_000, 0)
}

// The line guard allows exactly one move out of a final status.
func TestLineGuardAllowsOnlySuccessfulToReversed(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	ref := w.transferRef(t, w.creditID(t, txRef))
	line, err := w.q.GetExecutionLineByTransferReference(w.ctx, ref)
	must(t, err)

	// pending -> reversed is refused: the money was never confirmed paid.
	if _, err := w.pool.Exec(w.ctx, `UPDATE execution_lines SET status='reversed' WHERE id=$1`, line.ID); err == nil {
		t.Fatal("pending -> reversed accepted")
	}
	_, err = w.send(disb("SUCCESSFUL_DISBURSEMENT", ref))
	must(t, err)
	// completed_at may not be touched by the reversal.
	if _, err := w.pool.Exec(w.ctx, `UPDATE execution_lines SET status='reversed', completed_at=now() + interval '1 day' WHERE id=$1`, line.ID); err == nil {
		t.Fatal("reversal changed completed_at")
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE execution_lines SET status='failed' WHERE id=$1`, line.ID); err == nil {
		t.Fatal("successful -> failed accepted")
	}
	if _, err := w.pool.Exec(w.ctx, `UPDATE execution_lines SET status='reversed' WHERE id=$1`, line.ID); err != nil {
		t.Fatalf("successful -> reversed refused: %v", err)
	}
	for _, to := range []string{"successful", "failed", "pending"} {
		if _, err := w.pool.Exec(w.ctx, `UPDATE execution_lines SET status=$2 WHERE id=$1`, line.ID, to); err == nil {
			t.Fatalf("reversed -> %s accepted", to)
		}
	}
}

// Failed processing leaves nothing behind except a visible failed inbox row,
// and the provider's retry then goes through.
func TestWebhookUnknownAccountFailsThenRetrySucceeds(t *testing.T) {
	w := newWhFixture(t)
	ghost := w.uuid(t)
	txRef := "MNFY|" + w.uuid(t)
	body := []byte(fmt.Sprintf(`{"eventType":"SUCCESSFUL_TRANSACTION","eventData":{"product":{"reference":%q},"transactionReference":%q,"paymentStatus":"PAID","amountPaid":"10.00"}}`, ghost, txRef))

	if _, err := w.send(body); !errors.Is(err, webhook.ErrUnknownAccount) {
		t.Fatalf("got %v", err)
	}
	var status, msg string
	must(t, w.pool.QueryRow(w.ctx, `SELECT status, error_message FROM webhook_inbox WHERE provider='monnify' AND event_id=$1`, txRef).Scan(&status, &msg))
	if status != "failed" || msg == "" {
		t.Fatalf("inbox %s %q", status, msg)
	}
	if got := w.count(t, `SELECT count(*) FROM salary_credits WHERE provider_reference=$1`, txRef); got != 0 {
		t.Fatal("a failed event left a credit")
	}

	for _, kind := range []postgres.AccountKind{postgres.AccountSalary, postgres.AccountInFlight} {
		_, err := postgres.CreateUserAccount(w.ctx, w.pool, ghost, kind)
		must(t, err)
	}
	w.rules = nil
	_, err := w.send(body)
	must(t, err)
	must(t, w.pool.QueryRow(w.ctx, `SELECT status FROM webhook_inbox WHERE provider='monnify' AND event_id=$1`, txRef).Scan(&status))
	if status != "processed" {
		t.Fatalf("retry left status %s", status)
	}
}

func TestWebhookBadSignatureNeverReachesTheDatabase(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	body := w.payInBody(txRef, "600000.00")
	_, err := w.wh.Handle(w.ctx, body, monnify.Sign("wrong-secret", body))
	if !errors.Is(err, webhook.ErrInvalidSignature) {
		t.Fatalf("got %v", err)
	}
	if got := w.count(t, `SELECT count(*) FROM webhook_inbox WHERE event_id=$1`, txRef); got != 0 {
		t.Fatal("an unverified body was stored")
	}
}

// --- outbox ---

type countingProvider struct {
	mu    sync.Mutex
	sent  map[string]bool
	calls atomic.Int32
	state payment.State
}

func (p *countingProvider) Transfer(_ context.Context, r payment.TransferRequest) (payment.TransferStatus, error) {
	p.calls.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sent[r.Reference] {
		return payment.TransferStatus{}, errors.New("D07 duplicate reference")
	}
	p.sent[r.Reference] = true
	return payment.TransferStatus{State: payment.StatePending}, nil
}

func (p *countingProvider) TransferStatus(_ context.Context, ref string) (payment.TransferStatus, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.sent[ref] {
		return payment.TransferStatus{}, payment.ErrNotFound
	}
	return payment.TransferStatus{State: p.state}, nil
}

type okResolver struct{}

func (okResolver) Resolve(context.Context, string, string) (payment.Destination, error) {
	return payment.Destination{BankCode: "058", AccountNumber: "0123456789", AccountName: "Mother"}, nil
}

// (d) Handling the same transfer message again and again (a reclaimed lease, a
// second worker) never pays twice.
func TestOutboxDuplicateProcessingNeverDoublePays(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	credit := w.creditID(t, txRef)
	ref := w.transferRef(t, credit)
	key, _ := split.LineIdempotencyKey(credit, w.bank.ID)

	prov := &countingProvider{sent: map[string]bool{}, state: payment.StatePending}
	h := &worker.TransferHandler{
		Payments: prov, Beneficiaries: okResolver{}, Notifier: postgres.NewInAppNotifier(w.pool),
		Settler: split.NewService(w.store, fixedNow(time.Now())),
	}
	m, err := w.q.GetOutboxMessageByKey(w.ctx, key)
	must(t, err)
	msg := func(attempts int) worker.Message {
		return worker.Message{ID: m.ID, Topic: m.Topic, Key: m.IdempotencyKey, Payload: m.Payload, Attempts: attempts}
	}

	// First attempt sends. A reclaimed copy runs concurrently with others, and
	// the provider still only ever sees one transfer.
	must(t, h.Handle(w.ctx, msg(1)))
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = h.Handle(w.ctx, msg(2+i)) }()
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
	if prov.calls.Load() != 1 || countSent(prov) != 1 || !prov.sent[ref] {
		t.Fatalf("%d Transfer calls, %d sent", prov.calls.Load(), countSent(prov))
	}
	wantBooks(t, w.books(t), 300_000, 100_000, 200_000, 0) // still in flight

	// The provider confirms; every copy that runs now settles the same single time.
	prov.mu.Lock()
	prov.state = payment.StateSuccessful
	prov.mu.Unlock()
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = h.Handle(w.ctx, msg(10+i)) }()
	}
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
	wantBooks(t, w.books(t), 300_000, 0, 200_000, 0)
	for _, suffix := range []string{":payout_started", ":payout_confirmed"} {
		if got := w.count(t, `SELECT count(*) FROM journals WHERE reference=$1`, key+suffix); got != 1 {
			t.Fatalf("%d journals for %s", got, suffix)
		}
	}
	if prov.calls.Load() != 1 {
		t.Fatalf("%d Transfer calls", prov.calls.Load())
	}
}

func countSent(p *countingProvider) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sent)
}

// The queue itself: one claimer wins, a lapsed lease is handed out again, and
// a finished message cannot be finished twice. Every time is the database's,
// so nothing here reads the test machine's clock.
func TestOutboxQueueClaimsOnceAndReclaimsExpiredLease(t *testing.T) {
	w := newWhFixture(t)
	key := "test:" + w.uuid(t)
	queue := postgres.NewOutboxQueue(w.pool)
	topics := []string{"notification.in_app"}

	// notification.in_app is a topic nothing else enqueues, so this test owns it.
	// The database may be shared and the outbox is never cleaned up, so earlier
	// runs (failed ones too) leave messages behind on the topic, possibly still
	// leased. Close them out directly (open -> completed is a legal move), so
	// only this test's message is in play.
	_, err := w.pool.Exec(w.ctx, `UPDATE outbox_messages SET status='completed', completed_at=now()
	                               WHERE topic='notification.in_app' AND status IN ('pending','in_flight')`)
	must(t, err)
	must(t, postgres.RunInTx(w.ctx, w.pool, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		for i := 0; i < 3; i++ { // enqueueing the same key three times is one message
			if err := q.EnqueueOutbox(w.ctx, sqlcgen.EnqueueOutboxParams{Topic: "notification.in_app", IdempotencyKey: key, Payload: []byte("{}")}); err != nil {
				return err
			}
		}
		return nil
	}))
	if got := w.count(t, `SELECT count(*) FROM outbox_messages WHERE idempotency_key=$1`, key); got != 1 {
		t.Fatalf("%d messages for one key", got)
	}

	const lease = 3 * time.Second
	var won atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, ok, err := queue.Claim(w.ctx, topics, lease)
			if err != nil {
				t.Error(err)
			}
			if ok {
				won.Add(1)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("%d claimers won the same message", won.Load())
	}

	// Inside the lease nobody else gets it. Once it has lapsed it is handed out again.
	if _, ok, _ := queue.Claim(w.ctx, topics, lease); ok {
		t.Fatal("claimed inside the lease")
	}
	time.Sleep(lease + 500*time.Millisecond)
	m, ok, err := queue.Claim(w.ctx, topics, time.Minute)
	must(t, err)
	if !ok || m.Attempts != 2 || m.Key != key {
		t.Fatalf("reclaim %+v ok=%v", m, ok)
	}

	// A retry makes it due after the delay, and not before.
	must(t, queue.Retry(w.ctx, m.ID, time.Hour, "later"))
	if _, ok, _ := queue.Claim(w.ctx, topics, time.Minute); ok {
		t.Fatal("claimed before its retry delay")
	}
	must(t, queue.Retry(w.ctx, m.ID, 0, "no-op: it is pending now, not in flight"))
	must(t, w.pool.QueryRow(w.ctx, `UPDATE outbox_messages SET next_attempt_at = now() WHERE id=$1 RETURNING 1`, m.ID).Scan(new(int)))
	m, ok, err = queue.Claim(w.ctx, topics, time.Minute)
	must(t, err)
	if !ok || m.Attempts != 3 {
		t.Fatalf("after retry: %+v ok=%v", m, ok)
	}

	must(t, queue.Complete(w.ctx, m.ID))
	must(t, queue.Complete(w.ctx, m.ID))                       // second finisher: no-op
	must(t, queue.Retry(w.ctx, m.ID, 0, "late retry ignored")) // does not reopen it
	var status string
	must(t, w.pool.QueryRow(w.ctx, `SELECT status FROM outbox_messages WHERE id=$1`, m.ID).Scan(&status))
	if status != "completed" {
		t.Fatalf("status %s", status)
	}
}

// Two settlements of one execution at the same moment: the execution lock
// serialises them, so the second sees the first and the execution ends final.
func TestConcurrentSettlementOfTwoLinesClosesExecution(t *testing.T) {
	w := newWhFixture(t)
	other := w.toBank(t, 3, 50_000)
	w.rules = append(w.rules, other)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)
	credit := w.creditID(t, txRef)
	refs := []string{w.transferRef(t, credit)}
	key2, _ := split.LineIdempotencyKey(credit, other.ID)
	refs = append(refs, split.TransferReference(key2))

	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i, ref := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = w.svc.SettleTransfer(w.ctx, ref, split.OutcomeConfirmed)
		}()
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		must(t, err)
	}
	exec, err := w.q.GetExecutionByCredit(w.ctx, credit)
	must(t, err)
	if exec.Status != "successful" || !exec.CompletedAt.Valid {
		t.Fatalf("execution stuck at %s", exec.Status)
	}
	wantBooks(t, w.books(t), 250_000, 0, 200_000, 0)
}

// The guards freeze finished inbox and outbox rows.
func TestInboxAndOutboxFinalRowsAreFrozen(t *testing.T) {
	w := newWhFixture(t)
	txRef := "MNFY|" + w.uuid(t)
	_, err := w.send(w.payInBody(txRef, "600000.00"))
	must(t, err)

	_, err = w.pool.Exec(w.ctx, `UPDATE webhook_inbox SET status='failed' WHERE provider='monnify' AND event_id=$1`, txRef)
	wantConstraint(t, err, "23514", "webhook_inbox_final_state")
	_, err = w.pool.Exec(w.ctx, `UPDATE webhook_inbox SET payload='{}' WHERE provider='monnify' AND event_id=$1`, txRef)
	wantConstraint(t, err, "23514", "webhook_inbox_immutable")
	_, err = w.pool.Exec(w.ctx, `DELETE FROM webhook_inbox WHERE event_id=$1`, txRef)
	if err == nil {
		t.Fatal("inbox rows must not be deletable")
	}

	key := "test:" + w.uuid(t)
	_, err = w.pool.Exec(w.ctx, `INSERT INTO outbox_messages (topic, idempotency_key, payload) VALUES ('email.send', $1, '{}')`, key)
	must(t, err)
	_, err = w.pool.Exec(w.ctx, `UPDATE outbox_messages SET status='failed', completed_at=now() WHERE idempotency_key=$1`, key)
	must(t, err)
	_, err = w.pool.Exec(w.ctx, `UPDATE outbox_messages SET status='pending', completed_at=NULL WHERE idempotency_key=$1`, key)
	wantConstraint(t, err, "23514", "outbox_final_state")
}

// SQL and Go compute the same provider reference.
func TestTransferReferenceMatchesGo(t *testing.T) {
	w := newWhFixture(t)
	for _, key := range []string{"split:a:b", "split:" + w.uuid(t) + ":" + w.uuid(t)} {
		var got string
		must(t, w.pool.QueryRow(w.ctx, `SELECT transfer_reference($1)`, key).Scan(&got))
		if want := split.TransferReference(key); got != want {
			t.Fatalf("SQL %q, Go %q", got, want)
		}
	}
}

// A webhook must not need a second pooled connection while its transaction
// holds the first. With a pool of two and many simultaneous pay-ins, a handler
// that reads eligibility or rules through the pool from inside the transaction
// leaves every connection held and waiting, and nothing ever finishes.
func TestConcurrentPayInsDoNotDeadlockASmallPool(t *testing.T) {
	w := newWhFixture(t)
	cfg, err := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	must(t, err)
	cfg.MaxConns = 2
	small, err := pgxpool.NewWithConfig(w.ctx, cfg)
	must(t, err)
	t.Cleanup(small.Close)

	// Reads that go through the small pool, as the real eligibility check and
	// rules source do.
	viaPool := func(ctx context.Context) error {
		var one int
		return small.QueryRow(ctx, `SELECT 1`).Scan(&one)
	}
	p, err := monnify.NewParser(whSecret)
	must(t, err)
	clock := fixedNow(time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC))
	svc := webhook.NewService(p, postgres.NewWebhookStore(small),
		rulesFn(func(ctx context.Context, _ string) ([]allocation.Rule, error) {
			return w.rules, viaPool(ctx)
		}),
		split.NewService(w.store, clock), clock).
		WithEligibility(eligFn(func(ctx context.Context, _ string) (bool, error) {
			return true, viaPool(ctx)
		}))

	const n = 12
	// A real deadlock never finishes, so any limit finds it; the limit is wide
	// because each pay-in makes dozens of round trips and a remote test
	// database (Neon) answers in hundreds of milliseconds.
	ctx, cancel := context.WithTimeout(w.ctx, 5*time.Minute)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := w.payInBody(fmt.Sprintf("MNFY|pool-%s-%d", w.user, i), "600000.00")
			_, err := svc.Handle(ctx, body, monnify.Sign(whSecret, body))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a concurrent pay-in failed (pool deadlock?): %v", err)
		}
	}
	if got := w.count(t, `SELECT count(*) FROM salary_credits WHERE user_id = $1`, w.user); got != n {
		t.Fatalf("credits = %d, want %d", got, n)
	}
}

type eligFn func(ctx context.Context, userID string) (bool, error)

func (e eligFn) CanDisburse(ctx context.Context, u string) (bool, error) { return e(ctx, u) }

// A pay-in with a provider fee: the user gets the whole amount, the fee is an
// expense, clearing falls by it, and nothing is booked twice on a replay. The
// database's balance triggers check both journals.
func TestHepaidPayInBooksTheFeeAsAnExpenseOnce(t *testing.T) {
	w := newWhFixture(t)
	const secret = "whsec_0123456789abcdef"
	now := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	p, err := hepaid.NewParser(hepaid.ParserConfig{Secret: secret, Mode: hepaid.ModeTest, Now: func() time.Time { return now }})
	must(t, err)
	svc := webhook.NewService(p, postgres.NewWebhookStore(w.pool),
		rulesFn(func(context.Context, string) ([]allocation.Rule, error) { return nil, nil }),
		split.NewService(w.store, fixedNow(now)), fixedNow(now))

	txRef := "TXN-" + w.uuid(t)
	body := []byte(fmt.Sprintf(`{"id":"sim_%s","type":"virtual_account.credited","mode":"Test","data":{"transaction":{"reference":%q,"status":"Succeeded","amountPaid":2300000,"fee":46000,"source":"VirtualAccount"},"virtualAccount":{"reference":%q,"currency":"NGN"}}}`, w.uuid(t), txRef, w.user))
	var feesBefore, pspBefore int64
	feeBal := func() (fees, psp int64) {
		must(t, w.pool.QueryRow(w.ctx, `
			SELECT COALESCE(sum(CASE a.kind WHEN 'provider_fees' THEN CASE p.direction WHEN 'debit' THEN p.amount_kobo ELSE -p.amount_kobo END END), 0)::bigint,
			       COALESCE(sum(CASE a.kind WHEN 'psp_clearing' THEN CASE p.direction WHEN 'debit' THEN p.amount_kobo ELSE -p.amount_kobo END END), 0)::bigint
			  FROM postings p JOIN ledger_accounts a ON a.id = p.account_id`).Scan(&fees, &psp))
		return
	}
	feesBefore, pspBefore = feeBal()
	salaryBefore := w.bal(t, w.salary)

	for i := 0; i < 3; i++ { // the first delivery and two replays
		_, err := svc.Handle(w.ctx, body, hepaid.Sign(secret, now, body))
		must(t, err)
	}
	fees, psp := feeBal()
	if fees-feesBefore != 46_000 {
		t.Fatalf("fees expense moved by %d, want 46000", fees-feesBefore)
	}
	if psp-pspBefore != 2_300_000-46_000 {
		t.Fatalf("clearing moved by %d, want 2254000", psp-pspBefore)
	}
	if got := w.bal(t, w.salary) - salaryBefore; got != 2_300_000 {
		t.Fatalf("the user was credited %d, want the full 2300000", got)
	}
	if n := w.count(t, `SELECT count(*) FROM journals WHERE reference IN ($1, $2)`, "payin:hepaid:"+txRef, "fee:hepaid:"+txRef); n != 2 {
		t.Fatalf("journals = %d, want 2", n)
	}
}

func TestProviderFeesAccountIsOneExpenseAccountWithNoUser(t *testing.T) {
	w := newWhFixture(t)
	a, err := postgres.ProviderFeesAccountID(w.ctx, w.pool)
	must(t, err)
	b, err := postgres.ProviderFeesAccountID(w.ctx, w.pool)
	must(t, err)
	if a != b {
		t.Fatal("two provider fee accounts")
	}
	var userID *string
	var normal string
	must(t, w.pool.QueryRow(w.ctx, `SELECT user_id::text, normal FROM ledger_accounts WHERE id = $1`, a).Scan(&userID, &normal))
	if userID != nil || normal != "expense" {
		t.Fatalf("user %v normal %s", userID, normal)
	}
	if _, err := w.pool.Exec(w.ctx, `INSERT INTO ledger_accounts (user_id, kind, normal) VALUES ($1, 'provider_fees', 'expense')`, w.user); err == nil {
		t.Fatal("a per-user fees account was accepted")
	}
	if _, err := w.pool.Exec(w.ctx, `INSERT INTO ledger_accounts (kind, normal) VALUES ('provider_fees', 'liability')`); err == nil {
		t.Fatal("a fees account with the wrong normal side was accepted")
	}
}
