package runnow_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/audit"
	"paysplit/internal/identity"
	"paysplit/internal/money"
	"paysplit/internal/runnow"
	"paysplit/internal/split"
)

type gate struct {
	err   error
	calls []access.Action
}

func (g *gate) RequireDisbursement(_ context.Context, _ identity.Principal, a access.Action) error {
	g.calls = append(g.calls, a)
	return g.err
}

type credits struct {
	list []runnow.Credit
	err  error
	user string
}

func (c *credits) Unsplit(_ context.Context, u string) ([]runnow.Credit, error) {
	c.user = u
	return c.list, c.err
}

type rules struct {
	list []allocation.Rule
	err  error
}

func (r rules) ActiveRules(context.Context, string) ([]allocation.Rule, error) { return r.list, r.err }

type splitter struct {
	balance   money.Kobo
	unsplit   int
	balCalls  int
	gotExpect money.Kobo
	balErr    error
	calls     int
	gotID     string
	gotTrig   split.Trigger
	res       split.Result
	err       error
}

func (s *splitter) Execute(_ context.Context, id string, _ []allocation.Rule, t split.Trigger) (split.Result, error) {
	s.calls++
	s.gotID, s.gotTrig = id, t
	return s.res, s.err
}

func (s *splitter) SalaryFunds(context.Context, string) (money.Kobo, int, error) {
	return s.balance, s.unsplit, nil
}

func (s *splitter) ExecuteBalance(_ context.Context, _ string, expected money.Kobo, _ []allocation.Rule) (split.Result, error) {
	s.balCalls++
	s.gotExpect = expected
	return s.res, s.balErr
}

type sink struct{ actions []string }

func (s *sink) Audit(_ context.Context, e identity.AuditEvent) error {
	s.actions = append(s.actions, e.Action)
	return nil
}

var (
	user = identity.Principal{UserID: "u1", EmailVerified: true}
	now  = time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
)

func rule(name string, prio int, amt money.Kobo) allocation.Rule {
	return allocation.Rule{ID: name, Name: name, DestinationType: allocation.DestinationWallet, DestinationID: "w", DestinationLabel: name,
		Method: allocation.MethodFixed, Amount: amt, Priority: prio, CreatedAt: now}
}

func rig() (*runnow.Service, *gate, *credits, *splitter) {
	g, c, sp := &gate{}, &credits{list: []runnow.Credit{{ID: "c-old", Amount: 50_000_000, SettledAt: now}, {ID: "c-new", Amount: 10_000_000, SettledAt: now.Add(time.Hour)}}}, &splitter{res: split.Result{ExecutionID: "e1", Status: "successful", Remainder: 40_000_000}}
	return &runnow.Service{Gate: g, Credits: c, Rules: rules{list: []allocation.Rule{rule("Rent", 1, 10_000_000), rule("Big", 2, 90_000_000)}}, Splitter: sp}, g, c, sp
}

func TestPreviewPlansTheOldestCreditAndRecordsNothing(t *testing.T) {
	s, g, c, sp := rig()
	pv, err := s.Preview(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	if pv.CreditID != "c-old" || pv.Amount != 50_000_000 || pv.Allocated != 10_000_000 || pv.Remainder != 40_000_000 || pv.Status != "partially_completed" {
		t.Fatalf("%+v", pv)
	}
	if len(pv.Lines) != 2 || pv.Lines[0].Status != "allocated" || pv.Lines[1].Status != "skipped_insufficient_funds" || pv.Lines[1].Available != 40_000_000 {
		t.Fatalf("%+v", pv.Lines)
	}
	if sp.calls != 0 {
		t.Fatal("a preview must not split")
	}
	if c.user != "u1" || len(g.calls) != 1 || g.calls[0] != access.RunNow {
		t.Fatalf("user %q gate %v", c.user, g.calls)
	}
}

func TestConfirmSplitsTheNamedCreditAsManualAndAudits(t *testing.T) {
	s, _, _, sp := rig()
	sk := &sink{}
	s.Audit = audit.Recorder{Sink: sk}
	o, err := s.Confirm(context.Background(), user, "c-new", "")
	if err != nil || o.ExecutionID != "e1" || o.CreditID != "c-new" || o.Remainder != 40_000_000 {
		t.Fatalf("%+v %v", o, err)
	}
	if sp.calls != 1 || sp.gotID != "c-new" || sp.gotTrig != split.TriggerManual {
		t.Fatalf("calls %d id %q trigger %q", sp.calls, sp.gotID, sp.gotTrig)
	}
	if len(sk.actions) != 1 || sk.actions[0] != string(audit.RunNowConfirmed) {
		t.Fatalf("audit %v", sk.actions)
	}
}

func TestConfirmRefusals(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name  string
		setup func(*runnow.Service, *gate, *credits, *splitter)
		id    string
		want  error
	}{
		{"gate refuses", func(_ *runnow.Service, g *gate, _ *credits, _ *splitter) { g.err = boom }, "c-old", boom},
		{"empty credit id", func(*runnow.Service, *gate, *credits, *splitter) {}, "", runnow.ErrNothingToSplit},
		{"someone else's or unknown credit", func(*runnow.Service, *gate, *credits, *splitter) {}, "c-other", runnow.ErrNothingToSplit},
		{"nothing waiting", func(_ *runnow.Service, _ *gate, c *credits, _ *splitter) { c.list = nil }, "c-old", runnow.ErrNothingToSplit},
		{"no active rules", func(s *runnow.Service, _ *gate, _ *credits, _ *splitter) { s.Rules = rules{} }, "c-old", runnow.ErrNoRules},
		{"already executed meanwhile", func(_ *runnow.Service, _ *gate, _ *credits, sp *splitter) { sp.err = split.ErrAlreadyExecuted }, "c-old", runnow.ErrNothingToSplit},
		{"store error passes through", func(_ *runnow.Service, _ *gate, c *credits, _ *splitter) { c.err = boom }, "c-old", boom},
		{"split error passes through", func(_ *runnow.Service, _ *gate, _ *credits, sp *splitter) { sp.err = boom }, "c-old", boom},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, g, c, sp := rig()
			tc.setup(s, g, c, sp)
			sk := &sink{}
			s.Audit = audit.Recorder{Sink: sk}
			if _, err := s.Confirm(context.Background(), user, tc.id, ""); !errors.Is(err, tc.want) {
				t.Fatalf("got %v want %v", err, tc.want)
			}
			if len(sk.actions) != 0 {
				t.Fatal("a refused run was audited as confirmed")
			}
			if tc.name != "already executed meanwhile" && tc.name != "split error passes through" && sp.calls != 0 {
				t.Fatal("split ran")
			}
		})
	}
}

func TestPreviewRefusals(t *testing.T) {
	boom := errors.New("boom")
	s, g, _, _ := rig()
	g.err = boom
	if _, err := s.Preview(context.Background(), user); !errors.Is(err, boom) {
		t.Fatalf("gate: %v", err)
	}
	s, _, c, _ := rig()
	c.list = nil
	if _, err := s.Preview(context.Background(), user); !errors.Is(err, runnow.ErrNothingToSplit) {
		t.Fatalf("nothing: %v", err)
	}
	s, _, _, _ = rig()
	s.Rules = rules{}
	if _, err := s.Preview(context.Background(), user); !errors.Is(err, runnow.ErrNoRules) {
		t.Fatalf("no rules: %v", err)
	}
}

// With no credit waiting, Run Now offers what is left in the salary account,
// and percentages are worked out on that amount.
func TestPreviewOffersTheSalaryBalanceWhenNoCreditWaits(t *testing.T) {
	svc, _, c, sp := rig()
	c.list, sp.balance = nil, 40_000_000
	pv, err := svc.Preview(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	if pv.Source != runnow.SourceBalance || pv.CreditID != "" || pv.Amount != 40_000_000 {
		t.Fatalf("%+v", pv)
	}
}

func TestPreviewOfAnEmptyBalanceOrWithWaitingCreditsFindsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		bal     money.Kobo
		unsplit int
	}{"empty": {0, 0}, "credit first": {40_000_000, 1}} {
		svc, _, c, sp := rig()
		c.list, sp.balance, sp.unsplit = nil, tc.bal, tc.unsplit
		if _, err := svc.Preview(context.Background(), user); !errors.Is(err, runnow.ErrNothingToSplit) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
}

func TestConfirmBalanceSplitsOnlyTheReviewedAmount(t *testing.T) {
	svc, g, _, sp := rig()
	sk := &sink{}
	svc.Audit = audit.Recorder{Sink: sk}
	out, err := svc.ConfirmBalance(context.Background(), user, 40_000_000, "")
	if err != nil || out.Source != runnow.SourceBalance || sp.gotExpect != 40_000_000 || sp.balCalls != 1 {
		t.Fatalf("%+v %v expect %d calls %d", out, err, sp.gotExpect, sp.balCalls)
	}
	if len(sk.actions) != 1 {
		t.Fatalf("audited %v", sk.actions)
	}
	if len(g.calls) != 1 || g.calls[0] != access.RunNow {
		t.Fatalf("gate %v", g.calls)
	}
}

func TestConfirmBalanceErrorsMap(t *testing.T) {
	for name, tc := range map[string]struct {
		in   error
		want error
	}{
		"changed":      {split.ErrBalanceChanged, runnow.ErrBalanceChanged},
		"nothing":      {split.ErrNoBalance, runnow.ErrNothingToSplit},
		"credit first": {split.ErrUnsplitCreditsFirst, runnow.ErrNothingToSplit},
	} {
		svc, _, _, sp := rig()
		svc.Audit = audit.Recorder{Sink: &sink{}}
		sp.balErr = tc.in
		if _, err := svc.ConfirmBalance(context.Background(), user, 40_000_000, ""); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
	svc, g, _, sp := rig()
	if _, err := svc.ConfirmBalance(context.Background(), user, 0, ""); !errors.Is(err, runnow.ErrNothingToSplit) || sp.balCalls != 0 {
		t.Fatalf("zero amount: %v calls %d", err, sp.balCalls)
	}
	g.err = errors.New("not approved")
	if _, err := svc.ConfirmBalance(context.Background(), user, 40_000_000, ""); err == nil || sp.balCalls != 0 {
		t.Fatalf("gate must stop it: %v calls %d", err, sp.balCalls)
	}
}

func TestPreviewCarriesAPlanIDAndConfirmAcceptsIt(t *testing.T) {
	s, _, _, sp := rig()
	s.Audit = audit.Recorder{Sink: &sink{}}
	pv, err := s.Preview(context.Background(), user)
	if err != nil || pv.PlanID == "" {
		t.Fatalf("%+v %v", pv, err)
	}
	if _, err := s.Confirm(context.Background(), user, pv.CreditID, pv.PlanID); err != nil || sp.calls != 1 {
		t.Fatalf("an unchanged plan must run: %v calls %d", err, sp.calls)
	}
}

func TestConfirmRefusesAChangedPlanAndRecordsNothing(t *testing.T) {
	s, _, _, sp := rig()
	s.Audit = audit.Recorder{Sink: &sink{}}
	pv, err := s.Preview(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	// Each change below is something a user (or a second tab) can do between
	// the preview and the confirm.
	edits := map[string][]allocation.Rule{
		"amount edited":     {rule("Rent", 1, 20_000_000), rule("Big", 2, 90_000_000)},
		"rule switched off": {rule("Rent", 1, 10_000_000)},
		"rule added":        {rule("Rent", 1, 10_000_000), rule("Big", 2, 90_000_000), rule("New", 3, 1)},
		"priority swapped":  {rule("Rent", 2, 10_000_000), rule("Big", 1, 90_000_000)},
		"percentage for fixed": {{ID: "Rent", Name: "Rent", DestinationType: allocation.DestinationWallet, DestinationID: "w", DestinationLabel: "Rent",
			Method: allocation.MethodPercentage, BPS: 2000, Priority: 1, CreatedAt: now}, rule("Big", 2, 90_000_000)},
	}
	for name, rs := range edits {
		s.Rules = rules{list: rs}
		if _, err := s.Confirm(context.Background(), user, pv.CreditID, pv.PlanID); !errors.Is(err, runnow.ErrPlanChanged) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if sp.calls != 0 {
		t.Fatalf("a changed plan must not split, got %d calls", sp.calls)
	}
}

func TestConfirmBalanceRefusesAChangedPlan(t *testing.T) {
	s, _, _, sp := rig()
	id := runnow.PlanID(runnow.SourceBalance, "", 40_000_000, []allocation.Rule{rule("Rent", 1, 10_000_000), rule("Big", 2, 90_000_000)})
	s.Rules = rules{list: []allocation.Rule{rule("Rent", 1, 5_000_000), rule("Big", 2, 90_000_000)}}
	if _, err := s.ConfirmBalance(context.Background(), user, 40_000_000, id); !errors.Is(err, runnow.ErrPlanChanged) || sp.balCalls != 0 {
		t.Fatalf("got %v calls %d", err, sp.balCalls)
	}
}

func TestPlanIDIgnoresReadOrderAndSeparatesPlans(t *testing.T) {
	a, b := rule("A", 1, 100), rule("B", 2, 200)
	one := runnow.PlanID("credit", "c1", 1000, []allocation.Rule{a, b})
	if one != runnow.PlanID("credit", "c1", 1000, []allocation.Rule{b, a}) {
		t.Fatal("the order rules were read in must not change the plan")
	}
	for name, other := range map[string]string{
		"amount": runnow.PlanID("credit", "c1", 1001, []allocation.Rule{a, b}),
		"credit": runnow.PlanID("credit", "c2", 1000, []allocation.Rule{a, b}),
		"source": runnow.PlanID("balance", "c1", 1000, []allocation.Rule{a, b}),
	} {
		if other == one {
			t.Errorf("%s must change the plan id", name)
		}
	}
}
