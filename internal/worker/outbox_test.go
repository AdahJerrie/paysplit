package worker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/split"
	"paysplit/internal/testutil/memstore"
	"paysplit/internal/worker"
)

const naira = money.Kobo(100)

type fixedClock struct{ t time.Time }

func (c *fixedClock) Now() time.Time { return c.t }

var payday = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

// fakeQueue holds claimed state like the Postgres queue: a claimed message is
// invisible until completed, retried, or its lease expires.
type fakeQueue struct {
	mu    sync.Mutex
	msgs  []*qmsg
	clock *fixedClock // the queue's own clock, like the database's now()
}

func (q *fakeQueue) now() time.Time {
	if q.clock == nil {
		return payday
	}
	return q.clock.Now()
}

type qmsg struct {
	worker.Message
	status string
	next   time.Time
	lease  time.Time
	err    string
}

func (q *fakeQueue) add(m split.OutboxMessage) {
	q.msgs = append(q.msgs, &qmsg{Message: worker.Message{ID: m.Key, Topic: m.Topic, Key: m.Key, Payload: m.Payload}, status: "pending"})
}

func (q *fakeQueue) Claim(_ context.Context, topics []string, lease time.Duration) (worker.Message, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := q.now()
	for _, m := range q.msgs {
		topicOK := false
		for _, t := range topics {
			topicOK = topicOK || t == m.Topic
		}
		ready := (m.status == "pending" && !now.Before(m.next)) || (m.status == "in_flight" && !now.Before(m.lease))
		if topicOK && ready {
			m.status, m.lease = "in_flight", now.Add(lease)
			m.Attempts++
			return m.Message, true, nil
		}
	}
	return worker.Message{}, false, nil
}
func (q *fakeQueue) get(id string) *qmsg {
	for _, m := range q.msgs {
		if m.ID == id {
			return m
		}
	}
	return nil
}
func (q *fakeQueue) Complete(_ context.Context, id string) error {
	q.get(id).status = "completed"
	return nil
}
func (q *fakeQueue) Retry(_ context.Context, id string, delay time.Duration, e string) error {
	m := q.get(id)
	m.status, m.next, m.err = "pending", q.now().Add(delay), e
	return nil
}
func (q *fakeQueue) Fail(_ context.Context, id string, e string) error {
	m := q.get(id)
	m.status, m.err = "failed", e
	return nil
}

// fakeProvider refuses a repeated reference, as the real one does (code D07).
type fakeProvider struct {
	sent       map[string]payment.TransferRequest
	state      payment.State
	transfer   func(n int) (payment.TransferStatus, error) // n = Transfer call count
	statusErr  error
	transferN  int
	statusCall int
}

var errTimeout = errors.New("timeout")

func (p *fakeProvider) Transfer(_ context.Context, r payment.TransferRequest) (payment.TransferStatus, error) {
	p.transferN++
	if _, dup := p.sent[r.Reference]; dup {
		return payment.TransferStatus{}, errors.New("D07 duplicate reference")
	}
	st, err := payment.TransferStatus{State: payment.StatePending}, error(nil)
	if p.transfer != nil {
		st, err = p.transfer(p.transferN)
	}
	// A timeout can still mean the provider recorded it.
	if err == nil || errors.Is(err, errTimeout) {
		p.sent[r.Reference] = r
	}
	return st, err
}

func (p *fakeProvider) TransferStatus(_ context.Context, ref string) (payment.TransferStatus, error) {
	p.statusCall++
	if p.statusErr != nil {
		return payment.TransferStatus{}, p.statusErr
	}
	if _, ok := p.sent[ref]; !ok {
		return payment.TransferStatus{}, payment.ErrNotFound
	}
	return payment.TransferStatus{State: p.state}, nil
}

type resolver struct{ err error }

func (r resolver) Resolve(context.Context, string, string) (payment.Destination, error) {
	return payment.Destination{BankCode: "058", AccountNumber: "0123456789", AccountName: "Mother"}, r.err
}

type notes struct{ got []split.Notification }

func (n *notes) Notify(_ context.Context, x split.Notification) error {
	n.got = append(n.got, x)
	return nil
}

type rig struct {
	db    *memstore.DB
	svc   *split.Service
	q     *fakeQueue
	prov  *fakeProvider
	clock *fixedClock
	w     *worker.Worker
	notes *notes
}

func newRig(t *testing.T, res worker.BeneficiaryResolver) rig {
	t.Helper()
	db := memstore.New()
	db.Accounts["user-1"] = split.Accounts{Salary: "salary-1", InFlight: "inflight-1"}
	amount := 600_000 * naira
	db.Credits["credit-1"] = split.Credit{ID: "credit-1", UserID: "user-1", Amount: amount}
	pay, _ := ledger.PayIn("psp", "salary-1", amount)
	db.Journals["payin:credit-1"] = pay

	clock := &fixedClock{payday}
	svc := split.NewService(db, clock)
	rules := []allocation.Rule{{ID: "mother", Name: "mother", DestinationType: allocation.DestinationBeneficiary,
		DestinationID: "ben-mother", Method: allocation.MethodFixed, Amount: 100_000 * naira, Priority: 1, CreatedAt: payday}}
	if _, err := svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	q := &fakeQueue{clock: clock}
	for _, m := range db.Outbox {
		if m.Topic == split.TopicTransfer {
			q.add(m)
		}
	}
	prov := &fakeProvider{sent: map[string]payment.TransferRequest{}, state: payment.StatePending}
	n := &notes{}
	h := &worker.TransferHandler{Payments: prov, Beneficiaries: res, Settler: svc, Notifier: n}
	return rig{db: db, svc: svc, q: q, prov: prov, clock: clock, notes: n,
		w: &worker.Worker{Queue: q, Handlers: map[string]worker.Handler{split.TopicTransfer: h.Handle}, MaxAttempts: 3}}
}

func (r rig) tick(t *testing.T, advance time.Duration) bool {
	t.Helper()
	r.clock.t = r.clock.t.Add(advance)
	found, err := r.w.ProcessOne(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func (r rig) line() split.LineStatus { return r.db.Lines[0].Status }

func TestTransferIsSentOnceWithDeterministicReference(t *testing.T) {
	r := newRig(t, resolver{})
	if !r.tick(t, 0) {
		t.Fatal("nothing claimed")
	}
	key, _ := split.LineIdempotencyKey("credit-1", "mother")
	req, ok := r.prov.sent[split.TransferReference(key)]
	if !ok || len(r.prov.sent) != 1 || req.Amount != 100_000*naira || len(req.Reference) > 64 {
		t.Fatalf("sent %+v", r.prov.sent)
	}
	if r.prov.statusCall != 0 {
		t.Fatal("the first attempt has nothing to reconcile")
	}
	// Handed over: message done, line waits for the provider's final answer.
	if r.q.msgs[0].status != "completed" || r.line() != split.LinePending {
		t.Fatalf("msg %s line %s", r.q.msgs[0].status, r.line())
	}
	if r.tick(t, time.Hour) {
		t.Fatal("a completed message must not be claimed again")
	}
}

func TestTimeoutThenRetryAsksProviderBeforeSending(t *testing.T) {
	r := newRig(t, resolver{})
	// The provider records the transfer but the answer is lost.
	r.prov.transfer = func(int) (payment.TransferStatus, error) { return payment.TransferStatus{}, errTimeout }
	r.prov.state = payment.StateSuccessful

	r.tick(t, 0)
	if r.q.msgs[0].status != "pending" || len(r.notes.got) != 1 || r.notes.got[0].Kind != split.NotifyTransferRetrying {
		t.Fatalf("msg %s notes %+v", r.q.msgs[0].status, r.notes.got)
	}
	if !r.tick(t, time.Hour) {
		t.Fatal("retry not claimed")
	}
	if r.prov.transferN != 1 {
		t.Fatalf("%d Transfer calls: the retry sent blind", r.prov.transferN)
	}
	if r.line() != split.LineSuccessful {
		t.Fatalf("line %s", r.line())
	}
	if got := r.db.Balance("inflight-1"); got != 0 {
		t.Fatalf("in-flight %d", got)
	}
}

func TestTimeoutNotRecordedByProviderIsSentOnRetry(t *testing.T) {
	r := newRig(t, resolver{})
	calls := 0
	r.prov.transfer = func(n int) (payment.TransferStatus, error) {
		calls++
		if n == 1 {
			return payment.TransferStatus{}, errors.New("connection refused") // not recorded
		}
		return payment.TransferStatus{State: payment.StatePending}, nil
	}
	r.tick(t, 0)
	r.tick(t, time.Hour)
	if len(r.prov.sent) != 1 || calls != 2 || r.q.msgs[0].status != "completed" {
		t.Fatalf("sent %d calls %d msg %s", len(r.prov.sent), calls, r.q.msgs[0].status)
	}
}

func TestUnknownProviderStatusNeverSendsBlind(t *testing.T) {
	r := newRig(t, resolver{})
	r.prov.transfer = func(int) (payment.TransferStatus, error) { return payment.TransferStatus{}, errTimeout }
	r.tick(t, 0)
	r.prov.statusErr = errors.New("status endpoint down")
	r.tick(t, time.Hour)
	if r.prov.transferN != 1 {
		t.Fatalf("%d Transfer calls", r.prov.transferN)
	}
	if r.q.msgs[0].status != "pending" {
		t.Fatalf("msg %s", r.q.msgs[0].status)
	}
}

func TestPendingAtProviderCompletesWithoutResending(t *testing.T) {
	r := newRig(t, resolver{})
	r.prov.transfer = func(int) (payment.TransferStatus, error) { return payment.TransferStatus{}, errTimeout }
	r.prov.state = payment.StatePending
	r.tick(t, 0)
	r.tick(t, time.Hour)
	if r.prov.transferN != 1 || r.q.msgs[0].status != "completed" || r.line() != split.LinePending {
		t.Fatalf("calls %d msg %s line %s", r.prov.transferN, r.q.msgs[0].status, r.line())
	}
}

func TestRejectedTransferIsReversedToSalary(t *testing.T) {
	r := newRig(t, resolver{})
	r.prov.transfer = func(int) (payment.TransferStatus, error) { return payment.TransferStatus{}, payment.ErrRejected }
	r.tick(t, 0)
	if r.line() != split.LineFailed || r.db.Balance("inflight-1") != 0 || r.db.Balance("salary-1") != 600_000*naira {
		t.Fatalf("line %s in-flight %d salary %d", r.line(), r.db.Balance("inflight-1"), r.db.Balance("salary-1"))
	}
	if got := r.db.Executions["exec-credit-1"].Status; got != split.StatusFailed {
		t.Fatalf("execution %s", got)
	}
	if r.q.msgs[0].status != "completed" {
		t.Fatalf("msg %s", r.q.msgs[0].status)
	}
}

func TestMissingBeneficiaryIsReversed(t *testing.T) {
	r := newRig(t, resolver{err: worker.ErrNoBeneficiary})
	r.tick(t, 0)
	if r.line() != split.LineFailed || len(r.prov.sent) != 0 {
		t.Fatalf("line %s sent %d", r.line(), len(r.prov.sent))
	}
}

func TestProviderSaysFailedOnReconcileIsReversed(t *testing.T) {
	r := newRig(t, resolver{})
	r.prov.transfer = func(int) (payment.TransferStatus, error) { return payment.TransferStatus{}, errTimeout }
	r.prov.state = payment.StateFailed
	r.tick(t, 0)
	r.tick(t, time.Hour)
	if r.line() != split.LineFailed || r.db.Balance("salary-1") != 600_000*naira {
		t.Fatalf("line %s salary %d", r.line(), r.db.Balance("salary-1"))
	}
}

// A worker that crashed after sending: its lease expires, another worker
// claims the same message. Nothing may be paid twice.
func TestDuplicateOutboxProcessingNeverDoublePays(t *testing.T) {
	r := newRig(t, resolver{})
	ctx := context.Background()
	m := worker.Message{}
	r.clock.t = payday
	claimed, ok, _ := r.q.Claim(ctx, []string{split.TopicTransfer}, 2*time.Minute)
	if !ok {
		t.Fatal("no claim")
	}
	m = claimed
	h := &worker.TransferHandler{Payments: r.prov, Beneficiaries: resolver{}, Settler: r.svc}
	r.prov.state = payment.StateSuccessful
	// Worker A sends, then "crashes" before completing the message.
	if err := h.Handle(ctx, m); err != nil {
		t.Fatal(err)
	}
	// Worker B takes the expired lease and runs the same message (attempt 2).
	if !r.tick(t, 3*time.Minute) {
		t.Fatal("expired lease was not reclaimed")
	}
	// A third and fourth time, directly.
	for i := 0; i < 2; i++ {
		m.Attempts++
		if err := h.Handle(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.prov.sent) != 1 || r.prov.transferN != 1 {
		t.Fatalf("%d sent, %d Transfer calls", len(r.prov.sent), r.prov.transferN)
	}
	// Settled exactly once.
	if r.line() != split.LineSuccessful {
		t.Fatalf("line %s", r.line())
	}
	payouts := 0
	for ref := range r.db.Journals {
		if len(ref) > 17 && ref[len(ref)-17:] == ":payout_confirmed" {
			payouts++
		}
	}
	if payouts != 1 {
		t.Fatalf("%d payout_confirmed journals", payouts)
	}
	if r.db.Balance("inflight-1") != 0 || r.db.Balance("psp") != -(500_000)*naira {
		t.Fatalf("in-flight %d psp %d", r.db.Balance("inflight-1"), r.db.Balance("psp"))
	}
}

func TestMessageFailsAfterMaxAttemptsLeavingLinePending(t *testing.T) {
	r := newRig(t, resolver{})
	r.prov.transfer = func(int) (payment.TransferStatus, error) { return payment.TransferStatus{}, errors.New("boom") }
	for i := 0; i < 5; i++ {
		r.tick(t, time.Hour)
	}
	if r.q.msgs[0].status != "failed" || r.q.msgs[0].Attempts != 3 {
		t.Fatalf("msg %s attempts %d", r.q.msgs[0].status, r.q.msgs[0].Attempts)
	}
	// Money stays in flight, never silently returned: a reconciliation job
	// (Phase 6) decides.
	if r.line() != split.LinePending || r.db.Balance("inflight-1") != 100_000*naira {
		t.Fatalf("line %s in-flight %d", r.line(), r.db.Balance("inflight-1"))
	}
}

func TestBadPayloadIsPermanent(t *testing.T) {
	q := &fakeQueue{}
	q.add(split.OutboxMessage{Topic: split.TopicTransfer, Key: "k", Payload: []byte("{")})
	h := &worker.TransferHandler{}
	w := &worker.Worker{Queue: q, Handlers: map[string]worker.Handler{split.TopicTransfer: h.Handle}}
	if _, err := w.ProcessOne(context.Background()); err != nil {
		t.Fatal(err)
	}
	if q.msgs[0].status != "failed" || q.msgs[0].Attempts != 1 {
		t.Fatalf("%s attempts %d", q.msgs[0].status, q.msgs[0].Attempts)
	}
}

func TestBackoff(t *testing.T) {
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	for i, w := range want {
		if got := worker.Backoff(i + 1); got != w {
			t.Errorf("attempt %d: %v, want %v", i+1, got, w)
		}
	}
}

func TestOnlyHandledTopicsAreClaimed(t *testing.T) {
	q := &fakeQueue{}
	q.add(split.OutboxMessage{Topic: split.TopicEmail, Key: "e", Payload: []byte("{}")})
	w := &worker.Worker{Queue: q, Handlers: map[string]worker.Handler{}}
	found, err := w.ProcessOne(context.Background())
	if found || err != nil || q.msgs[0].status != "pending" {
		t.Fatalf("found %v err %v status %s", found, err, q.msgs[0].status)
	}
}
