package sweep_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/split"
	"paysplit/internal/sweep"
)

var now = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

type clock struct{}

func (clock) Now() time.Time { return now }

type store struct {
	cands          []sweep.Candidate
	err            error
	gotFrom, gotTo time.Time
	gotLimit       int
}

func (s *store) Unsplit(_ context.Context, from, to time.Time, limit int) ([]sweep.Candidate, error) {
	s.gotFrom, s.gotTo, s.gotLimit = from, to, limit
	return s.cands, s.err
}

type user struct {
	eligible bool
	elErr    error
	rules    []allocation.Rule
	ruleErr  error
}

type directory struct {
	users map[string]user
	asked map[string]int
}

func (d *directory) CanDisburse(_ context.Context, id string) (bool, error) {
	d.asked[id]++
	u := d.users[id]
	return u.eligible && u.elErr == nil, u.elErr
}

func (d *directory) ActiveRules(_ context.Context, id string) ([]allocation.Rule, error) {
	return d.users[id].rules, d.users[id].ruleErr
}

type splitter struct {
	calls   []string
	trigger split.Trigger
	failOn  map[string]error
}

func (s *splitter) Execute(_ context.Context, id string, _ []allocation.Rule, t split.Trigger) (split.Result, error) {
	s.calls = append(s.calls, id)
	s.trigger = t
	return split.Result{}, s.failOn[id]
}

var oneRule = []allocation.Rule{{Name: "Rent"}}

func run(t *testing.T, st *store, users map[string]user, sp *splitter) (sweep.Report, error, *directory) {
	t.Helper()
	d := &directory{users: users, asked: map[string]int{}}
	s := &sweep.Sweeper{Store: st, Rules: d, Eligibility: d, Splitter: sp, Clock: clock{}}
	rep, err := s.Sweep(context.Background())
	return rep, err, d
}

func TestSweepSplitsOnlyEligibleUsersWithRules(t *testing.T) {
	st := &store{cands: []sweep.Candidate{
		{CreditID: "c1", UserID: "ok"},
		{CreditID: "c2", UserID: "unverified"},
		{CreditID: "c3", UserID: "norules"},
		{CreditID: "c4", UserID: "ok"},
	}}
	users := map[string]user{
		"ok":         {eligible: true, rules: oneRule},
		"unverified": {eligible: false, rules: oneRule},
		"norules":    {eligible: true},
	}
	sp := &splitter{}
	rep, err, d := run(t, st, users, sp)
	if err != nil {
		t.Fatal(err)
	}
	want := sweep.Report{Examined: 4, Split: 2, NotEligible: 1, NoRules: 1}
	if rep != want {
		t.Fatalf("report = %+v, want %+v", rep, want)
	}
	if strings.Join(sp.calls, ",") != "c1,c4" {
		t.Fatalf("split calls = %v, want oldest first c1,c4", sp.calls)
	}
	if sp.trigger != split.TriggerAutomatic {
		t.Fatalf("trigger = %q, want automatic", sp.trigger)
	}
	if d.asked["ok"] != 1 {
		t.Fatalf("eligibility asked %d times for one user, want once per sweep", d.asked["ok"])
	}
}

func TestSweepWindowAndBatch(t *testing.T) {
	st := &store{}
	d := &directory{users: map[string]user{}, asked: map[string]int{}}
	s := &sweep.Sweeper{Store: st, Rules: d, Eligibility: d, Splitter: &splitter{}, Clock: clock{}}
	if _, err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := now.Add(-14 * 24 * time.Hour); !st.gotFrom.Equal(want) {
		t.Fatalf("from = %v, want %v (default max age 14 days)", st.gotFrom, want)
	}
	if want := now.Add(-2 * time.Minute); !st.gotTo.Equal(want) {
		t.Fatalf("to = %v, want %v (default min age 2 minutes)", st.gotTo, want)
	}
	if st.gotLimit != 100 {
		t.Fatalf("limit = %d, want 100", st.gotLimit)
	}
	s.MinAge, s.MaxAge, s.Batch = time.Hour, 48*time.Hour, 5
	if _, err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !st.gotTo.Equal(now.Add(-time.Hour)) || !st.gotFrom.Equal(now.Add(-48*time.Hour)) || st.gotLimit != 5 {
		t.Fatalf("custom window not used: %v %v %d", st.gotFrom, st.gotTo, st.gotLimit)
	}
}

func TestSweepRaceWithWebhookOrRunNowIsNotAFailure(t *testing.T) {
	st := &store{cands: []sweep.Candidate{{CreditID: "c1", UserID: "u"}}}
	sp := &splitter{failOn: map[string]error{"c1": split.ErrAlreadyExecuted}}
	rep, err, _ := run(t, st, map[string]user{"u": {eligible: true, rules: oneRule}}, sp)
	if err != nil {
		t.Fatalf("err = %v, want none", err)
	}
	if rep.AlreadySplit != 1 || rep.Failed != 0 || rep.Split != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestOneFailureDoesNotStopTheRest(t *testing.T) {
	st := &store{cands: []sweep.Candidate{{CreditID: "c1", UserID: "u"}, {CreditID: "c2", UserID: "u"}}}
	sp := &splitter{failOn: map[string]error{"c1": errors.New("db down")}}
	rep, err, _ := run(t, st, map[string]user{"u": {eligible: true, rules: oneRule}}, sp)
	if err == nil || !strings.Contains(err.Error(), "c1") || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("err = %v, want it to name c1", err)
	}
	if rep.Failed != 1 || rep.Split != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if len(sp.calls) != 2 {
		t.Fatalf("calls = %v, want both attempted", sp.calls)
	}
}

func TestUnreadableStatusOrRulesFailClosed(t *testing.T) {
	for name, u := range map[string]user{
		"eligibility error": {eligible: true, elErr: errors.New("kyc read failed"), rules: oneRule},
		"rules error":       {eligible: true, ruleErr: errors.New("rules read failed")},
	} {
		t.Run(name, func(t *testing.T) {
			st := &store{cands: []sweep.Candidate{{CreditID: "c1", UserID: "u"}}}
			sp := &splitter{}
			rep, err, _ := run(t, st, map[string]user{"u": u}, sp)
			if err == nil {
				t.Fatal("want an error")
			}
			if len(sp.calls) != 0 {
				t.Fatalf("split %v despite an unreadable status", sp.calls)
			}
			if rep.Failed != 1 {
				t.Fatalf("report = %+v", rep)
			}
		})
	}
}

func TestStoreErrorIsReturned(t *testing.T) {
	st := &store{err: errors.New("boom")}
	_, err, _ := run(t, st, nil, &splitter{})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

func TestCancelledContextStops(t *testing.T) {
	st := &store{cands: []sweep.Candidate{{CreditID: "c1", UserID: "u"}}}
	d := &directory{users: map[string]user{"u": {eligible: true, rules: oneRule}}, asked: map[string]int{}}
	sp := &splitter{}
	s := &sweep.Sweeper{Store: st, Rules: d, Eligibility: d, Splitter: sp, Clock: clock{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Sweep(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(sp.calls) != 0 {
		t.Fatal("split after cancel")
	}
}

func TestRunSweepsImmediatelyThenStopsOnCancel(t *testing.T) {
	st := &store{}
	d := &directory{users: map[string]user{}, asked: map[string]int{}}
	reports := make(chan sweep.Report, 4)
	s := &sweep.Sweeper{Store: st, Rules: d, Eligibility: d, Splitter: &splitter{}, Clock: clock{},
		OnSweep: func(r sweep.Report, _ error) { reports <- r }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, time.Hour) }()
	select {
	case <-reports:
	case <-time.After(2 * time.Second):
		t.Fatal("no immediate sweep")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}
