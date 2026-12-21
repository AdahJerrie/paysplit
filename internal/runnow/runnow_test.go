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

// reviewed is what a client does first: preview, and keep the plan hash.
func reviewed(t *testing.T, s *runnow.Service) runnow.Preview {
	t.Helper()
	pv, err := s.Preview(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	if len(pv.PlanHash) != 64 {
		t.Fatalf("plan hash %q", pv.PlanHash)
	}
	return pv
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
	pv := reviewed(t, s)
	o, err := s.Confirm(context.Background(), user, pv.CreditID, pv.PlanHash)
	if err != nil || o.ExecutionID != "e1" || o.CreditID != "c-old" || o.Remainder != 40_000_000 {
		t.Fatalf("%+v %v", o, err)
	}
	if sp.calls != 1 || sp.gotID != "c-old" || sp.gotTrig != split.TriggerManual {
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
		plan  string // empty: the hash from a fresh preview
		want  error
	}{
		{"gate refuses", func(_ *runnow.Service, g *gate, _ *credits, _ *splitter) { g.err = boom }, "c-old", "", boom},
		{"empty credit id", func(*runnow.Service, *gate, *credits, *splitter) {}, "", "", runnow.ErrNothingToSplit},
		{"someone else's or unknown credit", func(*runnow.Service, *gate, *credits, *splitter) {}, "c-other", "", runnow.ErrNothingToSplit},
		{"nothing waiting", func(_ *runnow.Service, _ *gate, c *credits, _ *splitter) { c.list = nil }, "c-old", "", runnow.ErrNothingToSplit},
		{"no active rules", func(s *runnow.Service, _ *gate, _ *credits, _ *splitter) { s.Rules = rules{} }, "c-old", "", runnow.ErrNoRules},
		{"already executed meanwhile", func(_ *runnow.Service, _ *gate, _ *credits, sp *splitter) { sp.err = split.ErrAlreadyExecuted }, "c-old", "", runnow.ErrNothingToSplit},
		{"store error passes through", func(_ *runnow.Service, _ *gate, c *credits, _ *splitter) { c.err = boom }, "c-old", "", boom},
		{"split error passes through", func(_ *runnow.Service, _ *gate, _ *credits, sp *splitter) { sp.err = boom }, "c-old", "", boom},
		{"a rule was edited after the preview", func(s *runnow.Service, _ *gate, _ *credits, _ *splitter) {
			s.Rules = rules{list: []allocation.Rule{rule("Rent", 1, 20_000_000), rule("Big", 2, 90_000_000)}}
		}, "c-old", "", runnow.ErrPlanChanged},
		{"a rule was paused after the preview", func(s *runnow.Service, _ *gate, _ *credits, _ *splitter) {
			s.Rules = rules{list: []allocation.Rule{rule("Rent", 1, 10_000_000)}}
		}, "c-old", "", runnow.ErrPlanChanged},
		{"a rule was added after the preview", func(s *runnow.Service, _ *gate, _ *credits, _ *splitter) {
			s.Rules = rules{list: []allocation.Rule{rule("Rent", 1, 10_000_000), rule("Big", 2, 90_000_000), rule("Extra", 3, 1_000)}}
		}, "c-old", "", runnow.ErrPlanChanged},
		{"the hash is missing", func(*runnow.Service, *gate, *credits, *splitter) {}, "c-old", "-", runnow.ErrPlanChanged},
		{"the hash is not the plan's", func(*runnow.Service, *gate, *credits, *splitter) {}, "c-old", "deadbeef", runnow.ErrPlanChanged},
		{"the hash belongs to another credit", func(*runnow.Service, *gate, *credits, *splitter) {}, "c-new", "", runnow.ErrPlanChanged},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, g, c, sp := rig()
			plan := reviewed(t, s).PlanHash // taken before the setup changes anything
			switch tc.plan {
			case "":
			case "-":
				plan = ""
			default:
				plan = tc.plan
			}
			tc.setup(s, g, c, sp)
			sk := &sink{}
			s.Audit = audit.Recorder{Sink: sk}
			if _, err := s.Confirm(context.Background(), user, tc.id, plan); !errors.Is(err, tc.want) {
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

// balanceRig is a user with no waiting credit and 40,000,000 kobo left in the
// salary account, who has already previewed it.
func balanceRig(t *testing.T) (*runnow.Service, *gate, *splitter, string) {
	t.Helper()
	svc, g, c, sp := rig()
	c.list, sp.balance = nil, 40_000_000
	pv := reviewed(t, svc)
	if pv.Source != runnow.SourceBalance || pv.CreditID != "" || pv.Amount != 40_000_000 {
		t.Fatalf("%+v", pv)
	}
	g.calls = nil // only the confirm is counted by the tests
	return svc, g, sp, pv.PlanHash
}

func TestConfirmBalanceSplitsOnlyTheReviewedAmount(t *testing.T) {
	svc, g, sp, plan := balanceRig(t)
	sk := &sink{}
	svc.Audit = audit.Recorder{Sink: sk}
	out, err := svc.ConfirmBalance(context.Background(), user, 40_000_000, plan)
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
		svc, _, sp, plan := balanceRig(t)
		svc.Audit = audit.Recorder{Sink: &sink{}}
		sp.balErr = tc.in
		if _, err := svc.ConfirmBalance(context.Background(), user, 40_000_000, plan); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
	svc, g, sp, plan := balanceRig(t)
	if _, err := svc.ConfirmBalance(context.Background(), user, 0, plan); !errors.Is(err, runnow.ErrNothingToSplit) || sp.balCalls != 0 {
		t.Fatalf("zero amount: %v calls %d", err, sp.balCalls)
	}
	g.err = errors.New("not approved")
	if _, err := svc.ConfirmBalance(context.Background(), user, 40_000_000, plan); err == nil || sp.balCalls != 0 {
		t.Fatalf("gate must stop it: %v calls %d", err, sp.balCalls)
	}
}

// The balance guard checks the amount; the plan hash checks the rules. Either
// one changing must stop the run before anything is recorded.
func TestConfirmBalanceRefusesAPlanThatChanged(t *testing.T) {
	for name, tc := range map[string]struct {
		amount money.Kobo
		plan   string // empty: the previewed hash
		rules  []allocation.Rule
	}{
		"rule edited":                {40_000_000, "", []allocation.Rule{rule("Rent", 1, 20_000_000), rule("Big", 2, 90_000_000)}},
		"rule paused":                {40_000_000, "", []allocation.Rule{rule("Rent", 1, 10_000_000)}},
		"other amount":               {30_000_000, "", nil},
		"hash missing":               {40_000_000, "-", nil},
		"hash from a credit preview": {40_000_000, "x", nil},
	} {
		svc, _, sp, plan := balanceRig(t)
		if tc.rules != nil {
			svc.Rules = rules{list: tc.rules}
		}
		switch tc.plan {
		case "":
		case "-":
			plan = ""
		default:
			plan = tc.plan
		}
		if _, err := svc.ConfirmBalance(context.Background(), user, tc.amount, plan); !errors.Is(err, runnow.ErrPlanChanged) || sp.balCalls != 0 {
			t.Fatalf("%s: got %v, split calls %d", name, err, sp.balCalls)
		}
	}
}

// A rename changes nothing that is paid, so it must not invalidate a review;
// anything that changes what is paid, or to whom, must.
func TestPlanHashFollowsWhatIsPaid(t *testing.T) {
	base := func() *runnow.Service { s, _, _, _ := rig(); return s }
	hash := func(s *runnow.Service) string { return reviewed(t, s).PlanHash }
	if a, b := hash(base()), hash(base()); a != b {
		t.Fatalf("the same plan hashed differently: %s %s", a, b)
	}
	renamed := base()
	r := rule("Rent", 1, 10_000_000)
	r.Name, r.DestinationLabel = "Landlord", "Landlord"
	renamed.Rules = rules{list: []allocation.Rule{r, rule("Big", 2, 90_000_000)}}
	if hash(renamed) != hash(base()) {
		t.Fatal("a rename changed the plan hash")
	}
	for name, mutate := range map[string]func(*allocation.Rule){
		"amount":      func(r *allocation.Rule) { r.Amount = 11_000_000 },
		"priority":    func(r *allocation.Rule) { r.Priority = 3 },
		"destination": func(r *allocation.Rule) { r.DestinationID = "other-wallet" },
	} {
		s := base()
		r := rule("Rent", 1, 10_000_000)
		mutate(&r)
		s.Rules = rules{list: []allocation.Rule{r, rule("Big", 2, 90_000_000)}}
		if hash(s) == hash(base()) {
			t.Errorf("%s did not change the plan hash", name)
		}
	}
	// A rule that is skipped for lack of funds is still part of the plan the
	// user reviewed: its requested amount is on the preview.
	skipped := base()
	skipped.Rules = rules{list: []allocation.Rule{rule("Rent", 1, 10_000_000), rule("Big", 2, 95_000_000)}}
	if hash(skipped) == hash(base()) {
		t.Error("a skipped rule's amount did not change the plan hash")
	}
	other := base()
	other.Credits.(*credits).list[0].Amount = 60_000_000
	if hash(other) == hash(base()) {
		t.Error("the credit amount did not change the plan hash")
	}
}
