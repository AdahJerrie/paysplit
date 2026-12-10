package reconcile_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/reconcile"
	"paysplit/internal/split"
	"paysplit/internal/testutil/memstore"
)

const naira = money.Kobo(100)

// ---- fakes ----

type fakeStore struct {
	lines    []reconcile.PendingLine
	reversal []reconcile.Reversal
	issues   map[string]reconcile.Issue // by kind|reference, like the unique key
	listErr  error
	calls    int
}

func newStore(lines ...reconcile.PendingLine) *fakeStore {
	return &fakeStore{lines: lines, issues: map[string]reconcile.Issue{}}
}

func (s *fakeStore) StalePending(_ context.Context, minAge time.Duration, after string, limit int) ([]reconcile.PendingLine, error) {
	s.calls++
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []reconcile.PendingLine
	for _, l := range s.lines {
		if l.LineID > after && l.Age >= minAge {
			out = append(out, l)
		}
		if len(out) == limit {
			break
		}
	}
	return out, nil
}
func (s *fakeStore) UnreportedReversals(context.Context, int) ([]reconcile.Reversal, error) {
	var out []reconcile.Reversal
	for _, r := range s.reversal {
		if _, done := s.issues[string(reconcile.IssueReversedDisbursement)+"|"+r.Reference]; !done {
			out = append(out, r)
		}
	}
	return out, nil
}
func (s *fakeStore) RecordIssue(_ context.Context, i reconcile.Issue) error {
	k := string(i.Kind) + "|" + i.Reference
	if _, ok := s.issues[k]; !ok {
		s.issues[k] = i
	}
	return nil
}
func (s *fakeStore) has(kind reconcile.IssueKind, ref string) bool {
	_, ok := s.issues[string(kind)+"|"+ref]
	return ok
}

type fakeProvider struct {
	byRef map[string]func() (payment.TransferStatus, error)
	asked []string
}

func (p *fakeProvider) Transfer(context.Context, payment.TransferRequest) (payment.TransferStatus, error) {
	panic("the reconciler must never send a transfer")
}
func (p *fakeProvider) TransferStatus(_ context.Context, ref string) (payment.TransferStatus, error) {
	p.asked = append(p.asked, ref)
	return p.byRef[ref]()
}

func says(state payment.State) func() (payment.TransferStatus, error) {
	return func() (payment.TransferStatus, error) {
		return payment.TransferStatus{State: state, Detail: strings.ToUpper(string(state))}, nil
	}
}
func errs(err error) func() (payment.TransferStatus, error) {
	return func() (payment.TransferStatus, error) { return payment.TransferStatus{}, err }
}

type fakeSettler struct {
	got  []string // "ref:outcome"
	err  error
	noop bool // the line was already settled the same way (a webhook won the race)
}

func (s *fakeSettler) SettleTransfer(_ context.Context, ref string, o split.Outcome) (split.Settlement, error) {
	s.got = append(s.got, ref+":"+string(o))
	return split.Settlement{Applied: s.err == nil && !s.noop}, s.err
}

func line(id string, age time.Duration, msg reconcile.MessageStatus) reconcile.PendingLine {
	return reconcile.PendingLine{LineID: id, ExecutionID: "e-" + id, UserID: "u", Reference: "ps_" + id,
		Amount: 100 * naira, Age: age, Message: msg}
}

func rig(l reconcile.PendingLine, ans func() (payment.TransferStatus, error)) (*reconcile.Reconciler, *fakeStore, *fakeProvider, *fakeSettler) {
	st := newStore(l)
	pv := &fakeProvider{byRef: map[string]func() (payment.TransferStatus, error){l.Reference: ans}}
	se := &fakeSettler{}
	return &reconcile.Reconciler{Store: st, Payments: pv, Settler: se}, st, pv, se
}

// ---- the decision table ----

func TestSweepDecisions(t *testing.T) {
	const old = 3 * time.Hour // past MinAge (5m) and UnsentAfter (1h), before StuckAfter (24h)
	tests := []struct {
		name       string
		line       reconcile.PendingLine
		answer     func() (payment.TransferStatus, error)
		wantSettle string // "" = none
		wantIssue  reconcile.IssueKind
		wantErr    bool
		check      func(t *testing.T, r reconcile.Report)
	}{
		{"provider says successful", line("a", old, reconcile.MessageCompleted), says(payment.StateSuccessful),
			"ps_a:confirmed", "", false, func(t *testing.T, r reconcile.Report) {
				if r.Confirmed != 1 {
					t.Fatalf("%+v", r)
				}
			}},
		{"provider says failed", line("a", old, reconcile.MessageCompleted), says(payment.StateFailed),
			"ps_a:failed", "", false, func(t *testing.T, r reconcile.Report) {
				if r.Failed != 1 {
					t.Fatalf("%+v", r)
				}
			}},
		{"provider says pending, young", line("a", old, reconcile.MessageCompleted), says(payment.StatePending),
			"", "", false, func(t *testing.T, r reconcile.Report) {
				if r.StillPending != 1 || r.IssuesRaised != 0 {
					t.Fatalf("%+v", r)
				}
			}},
		{"provider says pending for over a day", line("a", 25*time.Hour, reconcile.MessageCompleted), says(payment.StatePending),
			"", reconcile.IssueStuckPending, false, nil},
		{"pending for over a day even though our message failed", line("a", 25*time.Hour, reconcile.MessageFailed), says(payment.StatePending),
			"", reconcile.IssueStuckPending, false, nil},

		{"not found, message failed, old enough: never sent, so fail it", line("a", old, reconcile.MessageFailed), errs(payment.ErrNotFound),
			"ps_a:failed", "", false, func(t *testing.T, r reconcile.Report) {
				if r.FailedUnsent != 1 {
					t.Fatalf("%+v", r)
				}
			}},
		{"not found, message failed, but too recent", line("a", 20*time.Minute, reconcile.MessageFailed), errs(payment.ErrNotFound),
			"", "", false, func(t *testing.T, r reconcile.Report) {
				if r.Skipped != 1 {
					t.Fatalf("%+v", r)
				}
			}},
		{"not found, worker still pending", line("a", old, reconcile.MessagePending), errs(payment.ErrNotFound), "", "", false, nil},
		{"not found, worker in flight", line("a", old, reconcile.MessageInFlight), errs(payment.ErrNotFound), "", "", false, nil},
		{"not found though we handed it over", line("a", old, reconcile.MessageCompleted), errs(payment.ErrNotFound),
			"", reconcile.IssueUnknownToProvider, false, nil},
		{"not found and no message at all", line("a", old, ""), errs(payment.ErrNotFound),
			"", reconcile.IssueUnknownToProvider, false, nil},

		{"provider says reversed: book the reversal", line("a", old, reconcile.MessageCompleted), errs(fmt.Errorf("monnify: %w", payment.ErrReversed)),
			"ps_a:reversed", "", false, func(t *testing.T, r reconcile.Report) {
				if r.Reversed != 1 {
					t.Fatalf("%+v", r)
				}
			}},

		{"no clear answer: do nothing", line("a", old, reconcile.MessageFailed), errs(errors.New("timeout")),
			"", "", true, func(t *testing.T, r reconcile.Report) {
				if r.Errors != 1 || r.Skipped != 1 {
					t.Fatalf("%+v", r)
				}
			}},
		{"rejected is not a status answer either", line("a", old, reconcile.MessageFailed), errs(payment.ErrRejected),
			"", "", true, nil},
		{"unsupported state", line("a", old, reconcile.MessageCompleted), says("weird"), "", "", true, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, st, _, se := rig(tc.line, tc.answer)
			rep, err := r.Sweep(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			if tc.wantSettle == "" && len(se.got) != 0 || tc.wantSettle != "" && (len(se.got) != 1 || se.got[0] != tc.wantSettle) {
				t.Fatalf("settled %v, want %q", se.got, tc.wantSettle)
			}
			if tc.wantIssue == "" && len(st.issues) != 0 {
				t.Fatalf("unexpected issues %v", st.issues)
			}
			if tc.wantIssue != "" && !st.has(tc.wantIssue, tc.line.Reference) {
				t.Fatalf("want issue %s, have %v", tc.wantIssue, st.issues)
			}
			if tc.check != nil {
				tc.check(t, rep)
			}
		})
	}
}

// A settlement that contradicts a final line is a finding, not an error to retry.
func TestConflictingOutcomeBecomesAnIssue(t *testing.T) {
	r, st, _, se := rig(line("a", time.Hour, reconcile.MessageCompleted), says(payment.StateFailed))
	se.err = fmt.Errorf("%w: line is successful", split.ErrConflictingOutcome)
	rep, err := r.Sweep(context.Background())
	if err != nil || !st.has(reconcile.IssueConflictingOutcome, "ps_a") || rep.Failed != 0 {
		t.Fatalf("err %v issues %v rep %+v", err, st.issues, rep)
	}
}

// The webhook got there first: settling again is a no-op and is not counted.
func TestAlreadySettledByWebhookIsNotCounted(t *testing.T) {
	r, _, _, se := rig(line("a", time.Hour, reconcile.MessageCompleted), says(payment.StateSuccessful))
	se.noop = true
	rep, err := r.Sweep(context.Background())
	if err != nil || rep.Confirmed != 0 || rep.Checked != 1 {
		t.Fatalf("%v %+v", err, rep)
	}
}

func TestSettleErrorIsReportedAndNotCounted(t *testing.T) {
	r, _, _, se := rig(line("a", time.Hour, reconcile.MessageCompleted), says(payment.StateSuccessful))
	se.err = errors.New("db down")
	rep, err := r.Sweep(context.Background())
	if err == nil || rep.Confirmed != 0 || rep.Errors != 1 {
		t.Fatalf("err %v rep %+v", err, rep)
	}
}

// Lines younger than MinAge belong to the worker and the webhook.
func TestYoungLinesAreNotAskedAbout(t *testing.T) {
	r, _, pv, _ := rig(line("a", time.Minute, reconcile.MessageCompleted), says(payment.StateSuccessful))
	rep, err := r.Sweep(context.Background())
	if err != nil || rep.Checked != 0 || len(pv.asked) != 0 {
		t.Fatalf("%v %+v %v", err, rep, pv.asked)
	}
}

// One bad line must not stop the others, and no line is visited twice across pages.
func TestSweepPagesThroughEveryLineOnce(t *testing.T) {
	var lines []reconcile.PendingLine
	byRef := map[string]func() (payment.TransferStatus, error){}
	for i := 0; i < 7; i++ {
		l := line(fmt.Sprintf("l%02d", i), time.Hour, reconcile.MessageCompleted)
		lines = append(lines, l)
		byRef[l.Reference] = says(payment.StateSuccessful)
	}
	byRef["ps_l02"] = errs(errors.New("timeout")) // one bad line in the middle
	se := &fakeSettler{}
	r := &reconcile.Reconciler{Store: newStore(lines...), Payments: &fakeProvider{byRef: byRef}, Settler: se, Batch: 3}
	rep, err := r.Sweep(context.Background())
	if err == nil || rep.Checked != 7 || rep.Confirmed != 6 || rep.Errors != 1 {
		t.Fatalf("err %v rep %+v", err, rep)
	}
	seen := map[string]int{}
	for _, s := range se.got {
		seen[s]++
	}
	if len(seen) != 6 {
		t.Fatalf("settled %v", se.got)
	}
	for k, n := range seen {
		if n != 1 {
			t.Fatalf("%s settled %d times", k, n)
		}
	}
}

// Lines stuck for ever at the front must not hide the ones behind them.
func TestLongStuckLinesDoNotStarveOthers(t *testing.T) {
	var lines []reconcile.PendingLine
	byRef := map[string]func() (payment.TransferStatus, error){}
	for i := 0; i < 4; i++ {
		l := line(fmt.Sprintf("a%d", i), 48*time.Hour, reconcile.MessageCompleted)
		lines = append(lines, l)
		byRef[l.Reference] = says(payment.StatePending)
	}
	last := line("z", time.Hour, reconcile.MessageCompleted)
	lines = append(lines, last)
	byRef[last.Reference] = says(payment.StateSuccessful)
	se := &fakeSettler{}
	r := &reconcile.Reconciler{Store: newStore(lines...), Payments: &fakeProvider{byRef: byRef}, Settler: se, Batch: 2}
	if _, err := r.Sweep(context.Background()); err != nil || len(se.got) != 1 || se.got[0] != "ps_z:confirmed" {
		t.Fatalf("%v %v", err, se.got)
	}
}

func TestReversalWebhooksBecomeIssues(t *testing.T) {
	st := newStore()
	st.reversal = []reconcile.Reversal{{EventID: "REVERSED_DISBURSEMENT:ps_x", Reference: "ps_x"}}
	r := &reconcile.Reconciler{Store: st, Payments: &fakeProvider{}, Settler: &fakeSettler{}}
	for i := 0; i < 2; i++ { // a second sweep finds it already reported
		rep, err := r.Sweep(context.Background())
		if err != nil || (i == 0 && rep.ReversalsSeen != 1) || (i == 1 && rep.ReversalsSeen != 0) {
			t.Fatalf("sweep %d: %v %+v", i, err, rep)
		}
	}
	if !st.has(reconcile.IssueReversedDisbursement, "ps_x") || len(st.issues) != 1 {
		t.Fatalf("%v", st.issues)
	}
}

func TestListFailureIsReportedNotSwallowed(t *testing.T) {
	st := newStore()
	st.listErr = errors.New("db down")
	r := &reconcile.Reconciler{Store: st, Payments: &fakeProvider{}, Settler: &fakeSettler{}}
	if _, err := r.Sweep(context.Background()); err == nil {
		t.Fatal("want an error")
	}
}

func TestRunKeepsSweepingAfterAFailureAndStopsWithContext(t *testing.T) {
	st := newStore()
	st.listErr = errors.New("db down")
	ctx, cancel := context.WithCancel(context.Background())
	var sweeps int
	r := &reconcile.Reconciler{Store: st, Payments: &fakeProvider{}, Settler: &fakeSettler{},
		OnSweep: func(_ reconcile.Report, err error) {
			sweeps++
			if err == nil {
				t.Error("sweep error lost")
			}
			if sweeps == 3 {
				cancel()
			}
		}}
	if err := r.Run(ctx, time.Millisecond); !errors.Is(err, context.Canceled) || sweeps != 3 {
		t.Fatalf("%v after %d sweeps", err, sweeps)
	}
}

// ---- through the real settlement code ----

type clock struct{ t time.Time }

func (c clock) Now() time.Time { return c.t }

// memLines lists pending beneficiary lines out of the in-memory database.
type memLines struct {
	db  *memstore.DB
	age time.Duration
	msg reconcile.MessageStatus
	*fakeStore
}

func (m memLines) StalePending(_ context.Context, _ time.Duration, after string, limit int) ([]reconcile.PendingLine, error) {
	var out []reconcile.PendingLine
	for _, l := range m.db.Lines {
		if l.Status == split.LinePending && l.DestinationType == allocation.DestinationBeneficiary && l.ID > after {
			out = append(out, reconcile.PendingLine{LineID: l.ID, ExecutionID: l.ExecutionID, UserID: "user-1",
				Reference: split.TransferReference(l.IdempotencyKey), Amount: l.Requested, Age: m.age, Message: m.msg})
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func realRig(t *testing.T, age time.Duration, msg reconcile.MessageStatus, ans func() (payment.TransferStatus, error)) (*reconcile.Reconciler, *memstore.DB, *memLines) {
	t.Helper()
	db := memstore.New()
	db.Accounts["user-1"] = split.Accounts{Salary: "salary-1", InFlight: "inflight-1"}
	amount := 600_000 * naira
	db.Credits["credit-1"] = split.Credit{ID: "credit-1", UserID: "user-1", Amount: amount}
	pay, _ := ledger.PayIn("psp", "salary-1", amount)
	db.Journals["payin:credit-1"] = pay
	payday := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
	svc := split.NewService(db, clock{payday})
	rules := []allocation.Rule{{ID: "mother", Name: "mother", DestinationType: allocation.DestinationBeneficiary,
		DestinationID: "ben-mother", Method: allocation.MethodFixed, Amount: 100_000 * naira, Priority: 1, CreatedAt: payday}}
	if _, err := svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	ref := split.TransferReference(db.Lines[0].IdempotencyKey)
	ml := &memLines{db: db, age: age, msg: msg, fakeStore: newStore()}
	r := &reconcile.Reconciler{Store: ml, Payments: &fakeProvider{byRef: map[string]func() (payment.TransferStatus, error){ref: ans}}, Settler: svc}
	return r, db, ml
}

func (m memLines) UnreportedReversals(ctx context.Context, n int) ([]reconcile.Reversal, error) {
	return m.fakeStore.UnreportedReversals(ctx, n)
}
func (m memLines) RecordIssue(ctx context.Context, i reconcile.Issue) error {
	return m.fakeStore.RecordIssue(ctx, i)
}

func TestSweepSettlesConfirmedTransferInTheLedger(t *testing.T) {
	r, db, _ := realRig(t, time.Hour, reconcile.MessageCompleted, says(payment.StateSuccessful))
	for i := 0; i < 2; i++ { // the second sweep finds nothing left to do
		if _, err := r.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if db.Lines[0].Status != split.LineSuccessful || db.Balance("inflight-1") != 0 || db.Balance("salary-1") != 500_000*naira {
		t.Fatalf("line %s in-flight %d salary %d", db.Lines[0].Status, db.Balance("inflight-1"), db.Balance("salary-1"))
	}
}

func TestSweepReturnsUnsentMoneyToSalary(t *testing.T) {
	r, db, _ := realRig(t, 2*time.Hour, reconcile.MessageFailed, errs(payment.ErrNotFound))
	rep, err := r.Sweep(context.Background())
	if err != nil || rep.FailedUnsent != 1 {
		t.Fatalf("%v %+v", err, rep)
	}
	if db.Lines[0].Status != split.LineFailed || db.Balance("inflight-1") != 0 || db.Balance("salary-1") != 600_000*naira {
		t.Fatalf("line %s in-flight %d salary %d", db.Lines[0].Status, db.Balance("inflight-1"), db.Balance("salary-1"))
	}
	if len(db.Notes) == 0 {
		t.Fatal("the user was not told")
	}
}

// Nothing moves when the provider has no clear answer or the worker is still on it.
func TestSweepLeavesMoneyInFlightWhenUnsure(t *testing.T) {
	for name, tc := range map[string]struct {
		msg reconcile.MessageStatus
		ans func() (payment.TransferStatus, error)
	}{
		"pending at provider":  {reconcile.MessageCompleted, says(payment.StatePending)},
		"timeout":              {reconcile.MessageFailed, errs(errors.New("timeout"))},
		"worker still sending": {reconcile.MessagePending, errs(payment.ErrNotFound)},
		"handed over, unknown": {reconcile.MessageCompleted, errs(payment.ErrNotFound)},
	} {
		t.Run(name, func(t *testing.T) {
			r, db, _ := realRig(t, 2*time.Hour, tc.msg, tc.ans)
			r.Sweep(context.Background())
			if db.Lines[0].Status != split.LinePending || db.Balance("inflight-1") != 100_000*naira {
				t.Fatalf("line %s in-flight %d", db.Lines[0].Status, db.Balance("inflight-1"))
			}
		})
	}
}

// The provider paid and took it back while the books still show the transfer
// in flight: the sweep books both steps and the money returns to salary.
func TestSweepBooksAReversalReportedByTheProvider(t *testing.T) {
	r, db, _ := realRig(t, 2*time.Hour, reconcile.MessageCompleted, errs(fmt.Errorf("monnify: %w", payment.ErrReversed)))
	for i := 0; i < 2; i++ {
		rep, err := r.Sweep(context.Background())
		if err != nil || (i == 0 && rep.Reversed != 1) || (i == 1 && rep.Checked != 0) {
			t.Fatalf("sweep %d: %v %+v", i, err, rep)
		}
	}
	if db.Lines[0].Status != split.LineReversed || db.Balance("inflight-1") != 0 || db.Balance("salary-1") != 600_000*naira {
		t.Fatalf("line %s in-flight %d salary %d", db.Lines[0].Status, db.Balance("inflight-1"), db.Balance("salary-1"))
	}
	if db.Balance("psp") != -600_000*naira {
		t.Fatalf("psp %d", db.Balance("psp"))
	}
}
