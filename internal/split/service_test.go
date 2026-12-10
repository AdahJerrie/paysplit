package split_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/split"
)

const naira = money.Kobo(100)

// memDB is an in-memory split.Store with transaction behaviour: InTx works on
// a copy and keeps it only if fn returns nil. One transaction runs at a time,
// the way a second writer waits on a unique index until the first commits.
type memDB struct {
	mu         sync.Mutex
	credits    map[string]split.Credit
	accounts   map[string]split.Accounts // by user
	wallets    map[string]string         // wallet id -> owner user
	executions map[string]split.NewExecution
	execIDs    map[string]string // credit id -> execution id
	lines      []split.NewLine
	journals   map[string][]ledger.Posting
	// failPost, when set, is asked before every journal post (1-based count).
	failPost func(n int) error
}

var errInjected = errors.New("injected failure")

func newMemDB() *memDB {
	return &memDB{
		credits:    map[string]split.Credit{},
		accounts:   map[string]split.Accounts{},
		wallets:    map[string]string{},
		executions: map[string]split.NewExecution{},
		execIDs:    map[string]string{},
		journals:   map[string][]ledger.Posting{},
	}
}

func (d *memDB) clone() *memDB {
	c := &memDB{
		credits:    d.credits,  // read-only inside a transaction
		accounts:   d.accounts, // read-only inside a transaction
		wallets:    d.wallets,  // read-only inside a transaction
		executions: map[string]split.NewExecution{},
		execIDs:    map[string]string{},
		journals:   map[string][]ledger.Posting{},
		failPost:   d.failPost,
	}
	for k, v := range d.executions {
		c.executions[k] = v
	}
	for k, v := range d.execIDs {
		c.execIDs[k] = v
	}
	for k, v := range d.journals {
		c.journals[k] = v
	}
	c.lines = append([]split.NewLine(nil), d.lines...)
	return c
}

func (d *memDB) InTx(ctx context.Context, fn func(split.Tx) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	work := d.clone()
	if err := fn(&memTx{db: work}); err != nil {
		return err // work is dropped: rollback
	}
	d.executions, d.execIDs, d.lines, d.journals = work.executions, work.execIDs, work.lines, work.journals
	return nil
}

// balance is a liability balance: credits minus debits.
func (d *memDB) balance(account string) money.Kobo {
	var b money.Kobo
	for _, ps := range d.journals {
		for _, p := range ps {
			if p.AccountID != account {
				continue
			}
			if p.Direction == ledger.Credit {
				b += p.Amount
			} else {
				b -= p.Amount
			}
		}
	}
	return b
}

type memTx struct{ db *memDB }

func (t *memTx) Credit(_ context.Context, id string) (split.Credit, error) {
	c, ok := t.db.credits[id]
	if !ok {
		return split.Credit{}, split.ErrCreditNotFound
	}
	return c, nil
}

func (t *memTx) Accounts(_ context.Context, user string) (split.Accounts, error) {
	return t.db.accounts[user], nil
}

func (t *memTx) WalletAccount(_ context.Context, user, wallet string) (string, error) {
	if t.db.wallets[wallet] != user {
		return "", split.ErrUnknownWallet
	}
	return "acct-" + wallet, nil
}

func (t *memTx) InsertExecution(_ context.Context, e split.NewExecution) (string, error) {
	if _, dup := t.db.execIDs[e.CreditID]; dup {
		return "", split.ErrAlreadyExecuted
	}
	id := "exec-" + e.CreditID
	t.db.execIDs[e.CreditID] = id
	t.db.executions[id] = e
	return id, nil
}

func (t *memTx) InsertLine(_ context.Context, l split.NewLine) error {
	for _, have := range t.db.lines {
		if have.IdempotencyKey == l.IdempotencyKey {
			return errors.New("duplicate idempotency key")
		}
	}
	t.db.lines = append(t.db.lines, l)
	return nil
}

func (t *memTx) PostJournal(_ context.Context, ref string, _ split.JournalEvent, ps []ledger.Posting) error {
	if t.db.failPost != nil {
		if err := t.db.failPost(len(t.db.journals) + 1); err != nil {
			return err
		}
	}
	if err := ledger.Validate(ps); err != nil {
		return err
	}
	if _, dup := t.db.journals[ref]; dup {
		return errors.New("duplicate journal reference")
	}
	t.db.journals[ref] = ps
	return nil
}

type fixedClock time.Time

func (c fixedClock) Now() time.Time { return time.Time(c) }

var payday = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

type env struct {
	db  *memDB
	svc *split.Service
}

// newEnv has one user with a salary account, an in-flight account, two wallets
// of their own, and one wallet that belongs to somebody else. credit-1 is
// salaryNaira already paid into the salary account.
func newEnv(t *testing.T, salaryNaira int64) env {
	t.Helper()
	db := newMemDB()
	db.accounts["user-1"] = split.Accounts{Salary: "salary-1", InFlight: "inflight-1"}
	db.wallets["savings"], db.wallets["rent"], db.wallets["theirs"] = "user-1", "user-1", "user-2"
	amount := money.Kobo(salaryNaira) * naira
	db.credits["credit-1"] = split.Credit{ID: "credit-1", UserID: "user-1", Amount: amount}
	pay, err := ledger.PayIn("psp", "salary-1", amount)
	if err != nil {
		t.Fatal(err)
	}
	db.journals["payin:credit-1"] = pay
	return env{db: db, svc: split.NewService(db, fixedClock(payday))}
}

func rule(id string, prio int, dt allocation.DestinationType, dest string, m allocation.Method, amount money.Kobo, bps int) allocation.Rule {
	return allocation.Rule{
		ID: id, Name: id, DestinationType: dt, DestinationID: dest, Method: m,
		Amount: amount, BPS: bps, Priority: prio, CreatedAt: payday.Add(time.Duration(prio) * time.Minute),
	}
}

func wallet(id string, prio int, dest string, n int64) allocation.Rule {
	return rule(id, prio, allocation.DestinationWallet, dest, allocation.MethodFixed, money.Kobo(n)*naira, 0)
}

func bank(id string, prio int, n int64) allocation.Rule {
	return rule(id, prio, allocation.DestinationBeneficiary, "ben-"+id, allocation.MethodFixed, money.Kobo(n)*naira, 0)
}

func (e env) balances() (salary, inflight, savings, rent money.Kobo) {
	return e.db.balance("salary-1"), e.db.balance("inflight-1"), e.db.balance("acct-savings"), e.db.balance("acct-rent")
}

// conserved: nothing is created or lost by a split.
func (e env) conserved(t *testing.T, total money.Kobo) {
	t.Helper()
	s, f, a, b := e.balances()
	if s+f+a+b != total {
		t.Fatalf("salary %d + in-flight %d + wallets %d+%d = %d, want %d", s, f, a, b, s+f+a+b, total)
	}
}

func lineByRule(t *testing.T, res split.Result, id string) split.LineResult {
	t.Helper()
	for _, l := range res.Lines {
		if l.RuleID == id {
			return l
		}
	}
	t.Fatalf("no line for rule %s", id)
	return split.LineResult{}
}

// ₦600k: 10% tithe, ₦100k mother, ₦50k brother go to banks; ₦200k to savings.
func TestExecuteSixHundredThousand(t *testing.T) {
	e := newEnv(t, 600_000)
	tithe := rule("tithe", 1, allocation.DestinationBeneficiary, "ben-tithe", allocation.MethodPercentage, 0, 1000)
	rules := []allocation.Rule{tithe, bank("mother", 2, 100_000), bank("brother", 3, 50_000), wallet("savings", 4, "savings", 200_000)}

	res, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic)
	if err != nil {
		t.Fatal(err)
	}

	if res.Status != split.StatusPending {
		t.Fatalf("transfers are outstanding, so the execution is pending, got %s", res.Status)
	}
	for id, want := range map[string]split.LineStatus{
		"tithe": split.LinePending, "mother": split.LinePending, "brother": split.LinePending, "savings": split.LineSuccessful,
	} {
		if got := lineByRule(t, res, id).Status; got != want {
			t.Errorf("line %s = %s, want %s", id, got, want)
		}
	}
	salary, inflight, savings, _ := e.balances()
	if salary != 190_000*naira || inflight != 210_000*naira || savings != 200_000*naira {
		t.Fatalf("salary %d in-flight %d savings %d", salary, inflight, savings)
	}
	if res.Remainder != 190_000*naira {
		t.Fatalf("remainder %d", res.Remainder)
	}
	e.conserved(t, 600_000*naira)

	// Pending: no completion time on the execution or on a transfer line.
	exec := e.db.executions[res.ExecutionID]
	if exec.CompletedAt != nil || exec.Trigger != split.TriggerAutomatic {
		t.Fatalf("execution %+v", exec)
	}
	for _, l := range e.db.lines {
		wantDone := l.Status != split.LinePending
		if (l.CompletedAt != nil) != wantDone {
			t.Errorf("line %s status %s completedAt %v", l.RuleID, l.Status, l.CompletedAt)
		}
	}
}

func TestExecuteShortfallIsPartiallyCompleted(t *testing.T) {
	e := newEnv(t, 300_000)
	rules := []allocation.Rule{
		wallet("savings", 1, "savings", 200_000),
		bank("mother", 2, 150_000), // only ₦100k left: skipped, not partly paid
		wallet("rent", 3, "rent", 50_000),
	}
	res, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerManual)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != split.StatusPartiallyCompleted {
		t.Fatalf("status %s", res.Status)
	}
	skipped := lineByRule(t, res, "mother")
	if skipped.Status != split.LineSkippedInsufficientFunds || skipped.Requested != 150_000*naira || skipped.Available != 100_000*naira {
		t.Fatalf("skipped line %+v", skipped)
	}
	salary, inflight, savings, rent := e.balances()
	if salary != 50_000*naira || inflight != 0 || savings != 200_000*naira || rent != 50_000*naira {
		t.Fatalf("salary %d in-flight %d savings %d rent %d", salary, inflight, savings, rent)
	}
	e.conserved(t, 300_000*naira)

	exec := e.db.executions[res.ExecutionID]
	if exec.CompletedAt == nil || !exec.CompletedAt.Equal(payday) || exec.Trigger != split.TriggerManual {
		t.Fatalf("a final execution takes its completion time from the clock: %+v", exec)
	}
	if n := len(e.db.journals); n != 3 { // pay-in + 2 wallet allocations; the skipped line posts nothing
		t.Fatalf("%d journals", n)
	}
}

func TestExecuteDerivedStatuses(t *testing.T) {
	tests := []struct {
		name   string
		salary int64
		rules  []allocation.Rule
		want   split.Status
	}{
		{"all wallets fit", 100_000, []allocation.Rule{wallet("savings", 1, "savings", 60_000), wallet("rent", 2, "rent", 40_000)}, split.StatusSuccessful},
		{"nothing fits", 1_000, []allocation.Rule{wallet("savings", 1, "savings", 5_000), bank("mother", 2, 2_000)}, split.StatusFailed},
		{"no rules (PRD to confirm)", 100_000, nil, split.StatusSuccessful},
		{"one transfer outstanding", 100_000, []allocation.Rule{wallet("savings", 1, "savings", 10_000), bank("mother", 2, 10_000)}, split.StatusPending},
		{"transfer outstanding beats a skip", 100_000, []allocation.Rule{bank("mother", 1, 10_000), wallet("savings", 2, "savings", 500_000)}, split.StatusPending},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, tc.salary)
			res, err := e.svc.Execute(context.Background(), "credit-1", tc.rules, split.TriggerAutomatic)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tc.want {
				t.Fatalf("got %s, want %s", res.Status, tc.want)
			}
			e.conserved(t, money.Kobo(tc.salary)*naira)
		})
	}
}

func TestExecuteNeverSplitsACreditTwice(t *testing.T) {
	e := newEnv(t, 600_000)
	rules := []allocation.Rule{bank("mother", 1, 100_000), wallet("savings", 2, "savings", 200_000)}
	if _, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	s, f, a, b := e.balances()
	journals := len(e.db.journals)

	// Replay, Run Now, or a different rule set: all refused, nothing written.
	for _, trig := range []split.Trigger{split.TriggerAutomatic, split.TriggerManual} {
		_, err := e.svc.Execute(context.Background(), "credit-1", rules, trig)
		if !errors.Is(err, split.ErrAlreadyExecuted) {
			t.Fatalf("%s replay: got %v, want ErrAlreadyExecuted", trig, err)
		}
	}
	if s2, f2, a2, b2 := e.balances(); s != s2 || f != f2 || a != a2 || b != b2 || journals != len(e.db.journals) {
		t.Fatal("a refused replay changed the books")
	}
	if len(e.db.lines) != 2 || len(e.db.executions) != 1 {
		t.Fatalf("%d lines, %d executions", len(e.db.lines), len(e.db.executions))
	}
}

func TestExecuteRaceSplitsOnce(t *testing.T) {
	e := newEnv(t, 600_000)
	rules := []allocation.Rule{bank("mother", 1, 100_000), wallet("savings", 2, "savings", 200_000)}

	const racers = 16
	errs := make([]error, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic)
		}()
	}
	close(start)
	wg.Wait()

	won := 0
	for _, err := range errs {
		switch {
		case err == nil:
			won++
		case !errors.Is(err, split.ErrAlreadyExecuted):
			t.Fatalf("a loser must fail cleanly with ErrAlreadyExecuted, got %v", err)
		}
	}
	if won != 1 {
		t.Fatalf("%d attempts succeeded, want exactly 1", won)
	}
	salary, inflight, savings, _ := e.balances()
	if salary != 300_000*naira || inflight != 100_000*naira || savings != 200_000*naira {
		t.Fatalf("money moved more than once: salary %d in-flight %d savings %d", salary, inflight, savings)
	}
	e.conserved(t, 600_000*naira)
}

func TestExecuteRollsBackEverythingOnFailure(t *testing.T) {
	e := newEnv(t, 600_000)
	rules := []allocation.Rule{wallet("savings", 1, "savings", 200_000), bank("mother", 2, 100_000), wallet("rent", 3, "rent", 50_000)}

	// The second journal fails, after the execution and two lines are already written.
	e.db.failPost = func(n int) error {
		if n == 3 { // journal 1 is the pay-in, 2 is savings, 3 is the transfer to the mother
			return errInjected
		}
		return nil
	}
	_, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic)
	if !errors.Is(err, errInjected) {
		t.Fatalf("got %v", err)
	}
	if len(e.db.executions) != 0 || len(e.db.lines) != 0 || len(e.db.journals) != 1 {
		t.Fatalf("partial write survived: %d executions, %d lines, %d journals", len(e.db.executions), len(e.db.lines), len(e.db.journals))
	}
	if s, f, a, b := e.balances(); s != 600_000*naira || f != 0 || a != 0 || b != 0 {
		t.Fatalf("balances moved: %d %d %d %d", s, f, a, b)
	}

	// Nothing was left behind to collide with, so the retry works.
	e.db.failPost = nil
	if _, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
	e.conserved(t, 600_000*naira)
}

func TestExecuteRefusesBadInput(t *testing.T) {
	ctx := context.Background()

	t.Run("wallet that is not the user's", func(t *testing.T) {
		e := newEnv(t, 100_000)
		_, err := e.svc.Execute(ctx, "credit-1", []allocation.Rule{wallet("savings", 1, "savings", 1_000), wallet("x", 2, "theirs", 1_000)}, split.TriggerAutomatic)
		if !errors.Is(err, split.ErrUnknownWallet) {
			t.Fatalf("got %v", err)
		}
		if len(e.db.executions) != 0 || len(e.db.journals) != 1 {
			t.Fatal("something was written")
		}
	})
	t.Run("no such credit", func(t *testing.T) {
		e := newEnv(t, 100_000)
		if _, err := e.svc.Execute(ctx, "nope", nil, split.TriggerAutomatic); !errors.Is(err, split.ErrCreditNotFound) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("unknown trigger", func(t *testing.T) {
		e := newEnv(t, 100_000)
		if _, err := e.svc.Execute(ctx, "credit-1", nil, "cron"); err == nil {
			t.Fatal("want an error")
		}
	})
	t.Run("bad rule", func(t *testing.T) {
		e := newEnv(t, 100_000)
		bad := wallet("savings", 11, "savings", 1_000) // priority must be 1 to 10
		if _, err := e.svc.Execute(ctx, "credit-1", []allocation.Rule{bad}, split.TriggerAutomatic); !errors.Is(err, allocation.ErrBadRule) {
			t.Fatalf("got %v", err)
		}
		if len(e.db.executions) != 0 {
			t.Fatal("something was written")
		}
	})
}

// A retry, replay or second worker must compute the same keys and references,
// so the database can reject them.
func TestExecuteKeysAndReferencesAreDeterministic(t *testing.T) {
	e := newEnv(t, 100_000)
	rules := []allocation.Rule{wallet("savings", 1, "savings", 10_000), bank("mother", 2, 20_000)}
	if _, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"savings", "mother"} {
		key, _ := split.LineIdempotencyKey("credit-1", id)
		found := false
		for _, l := range e.db.lines {
			found = found || l.IdempotencyKey == key
		}
		if !found {
			t.Errorf("no line with key %q", key)
		}
	}
	k1, _ := split.LineIdempotencyKey("credit-1", "savings")
	k2, _ := split.LineIdempotencyKey("credit-1", "mother")
	for _, ref := range []string{k1 + ":wallet_allocation", k2 + ":payout_started"} {
		if _, ok := e.db.journals[ref]; !ok {
			t.Errorf("no journal with reference %q", ref)
		}
	}
}

// Whatever the salary and rules, the books always add back up to the credit.
func TestExecuteConservesMoney(t *testing.T) {
	for _, salary := range []int64{1, 99, 1_000, 123_457, 600_000, 9_999_999} {
		for name, rules := range map[string][]allocation.Rule{
			"percent + fixed": {
				rule("p", 1, allocation.DestinationBeneficiary, "ben-p", allocation.MethodPercentage, 0, 3333),
				wallet("savings", 2, "savings", 50_000),
				rule("p2", 3, allocation.DestinationWallet, "rent", allocation.MethodPercentage, 0, 7777),
			},
			"over-asks": {wallet("savings", 1, "savings", 10_000_000), bank("m", 2, 10_000_000)},
			"one cent":  {rule("c", 1, allocation.DestinationWallet, "savings", allocation.MethodFixed, 1, 0)},
		} {
			t.Run(fmt.Sprintf("%d/%s", salary, name), func(t *testing.T) {
				e := newEnv(t, salary)
				if _, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
					t.Fatal(err)
				}
				e.conserved(t, money.Kobo(salary)*naira)
				if s, f, a, b := e.balances(); s < 0 || f < 0 || a < 0 || b < 0 {
					t.Fatalf("a balance went negative: %d %d %d %d", s, f, a, b)
				}
			})
		}
	}
}
