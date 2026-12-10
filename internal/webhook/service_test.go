package webhook_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/money"
	"paysplit/internal/platform/monnify"
	"paysplit/internal/split"
	"paysplit/internal/testutil/memstore"
	"paysplit/internal/webhook"
)

const (
	secret = "sandbox-secret"
	naira  = money.Kobo(100)
)

type fixedClock time.Time

func (c fixedClock) Now() time.Time { return time.Time(c) }

var payday = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

type rulesFake struct{ rules []allocation.Rule }

func (r rulesFake) ActiveRules(context.Context, string) ([]allocation.Rule, error) {
	return r.rules, nil
}

type env struct {
	db  *memstore.DB
	svc *webhook.Service
}

func newEnv(t *testing.T, rules []allocation.Rule) env {
	t.Helper()
	db := memstore.New()
	db.Accounts["user-1"] = split.Accounts{Salary: "salary-1", InFlight: "inflight-1"}
	db.Wallets["savings"] = "user-1"
	p, err := monnify.NewParser(secret)
	if err != nil {
		t.Fatal(err)
	}
	clock := fixedClock(payday)
	return env{db: db, svc: webhook.NewService(p, memstore.WebhookStore{DB: db}, rulesFake{rules}, split.NewService(memstore.SplitStore{DB: db}, clock), clock)}
}

func rules() []allocation.Rule {
	mk := func(id string, prio int, dt allocation.DestinationType, dest string, n int64) allocation.Rule {
		return allocation.Rule{ID: id, Name: id, DestinationType: dt, DestinationID: dest, Method: allocation.MethodFixed,
			Amount: money.Kobo(n) * naira, Priority: prio, CreatedAt: payday.Add(time.Duration(prio) * time.Minute)}
	}
	return []allocation.Rule{
		mk("mother", 1, allocation.DestinationBeneficiary, "ben-mother", 100_000),
		mk("savings", 2, allocation.DestinationWallet, "savings", 200_000),
	}
}

func payIn(txRef, amount string) []byte {
	return []byte(fmt.Sprintf(`{"eventType":"SUCCESSFUL_TRANSACTION","eventData":{"product":{"reference":"user-1"},"transactionReference":%q,"paymentStatus":"PAID","amountPaid":%q}}`, txRef, amount))
}

func (e env) send(body []byte) (webhook.Result, error) {
	return e.svc.Handle(context.Background(), body, monnify.Sign(secret, body))
}

func TestPayInCreditsAndSplitsOnce(t *testing.T) {
	e := newEnv(t, rules())
	res, err := e.send(payIn("MNFY|1", "600000.00"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Duplicate || res.CreditID == "" || res.ExecutionID == "" {
		t.Fatalf("%+v", res)
	}

	// Pay-in, wallet allocation, transfer start: three journals, balanced.
	if n := len(e.db.Journals); n != 3 {
		t.Fatalf("%d journals", n)
	}
	if got := e.db.Balance("salary-1"); got != 300_000*naira {
		t.Fatalf("salary %d", got)
	}
	if got := e.db.Balance("inflight-1"); got != 100_000*naira {
		t.Fatalf("in-flight %d", got)
	}
	if got := e.db.Balance("acct-savings"); got != 200_000*naira {
		t.Fatalf("savings %d", got)
	}
	if len(e.db.Credits) != 1 || len(e.db.Executions) != 1 || len(e.db.Lines) != 2 {
		t.Fatalf("%d credits %d executions %d lines", len(e.db.Credits), len(e.db.Executions), len(e.db.Lines))
	}

	var transfers, emails int
	for _, m := range e.db.Outbox {
		switch m.Topic {
		case split.TopicTransfer:
			transfers++
		case split.TopicEmail:
			emails++
		}
	}
	if transfers != 1 || emails != 1 {
		t.Fatalf("outbox: %d transfers, %d emails", transfers, emails)
	}
	kinds := map[string]int{}
	for _, n := range e.db.Notes {
		kinds[n.Kind]++
	}
	if kinds[split.NotifySalaryReceived] != 1 || kinds[split.NotifySplitExecuted] != 1 {
		t.Fatalf("notes %v", kinds)
	}
	if row := e.db.Inbox["monnify|MNFY|1"]; row.Status != webhook.InboxProcessed {
		t.Fatalf("inbox %+v", row)
	}
}

// The same webhook delivered again, and again: acknowledged, nothing changes.
func TestReplayedPayInChangesNothing(t *testing.T) {
	e := newEnv(t, rules())
	body := payIn("MNFY|1", "600000.00")
	if _, err := e.send(body); err != nil {
		t.Fatal(err)
	}
	journals, credits, execs, lines, outbox, notes := len(e.db.Journals), len(e.db.Credits), len(e.db.Executions), len(e.db.Lines), len(e.db.Outbox), len(e.db.Notes)
	salary := e.db.Balance("salary-1")

	for i := 0; i < 3; i++ {
		res, err := e.send(body)
		if err != nil {
			t.Fatalf("replay %d: %v", i, err)
		}
		if !res.Duplicate {
			t.Fatalf("replay %d not marked duplicate", i)
		}
	}
	if len(e.db.Journals) != journals || len(e.db.Credits) != credits || len(e.db.Executions) != execs ||
		len(e.db.Lines) != lines || len(e.db.Outbox) != outbox || len(e.db.Notes) != notes || e.db.Balance("salary-1") != salary {
		t.Fatal("a replay wrote something")
	}
}

// Another delivery of the same payment under a different event id (so the
// inbox does not catch it) is still caught by the credit's unique reference.
func TestSamePaymentUnderAnotherEventIDIsNotCreditedTwice(t *testing.T) {
	e := newEnv(t, rules())
	if _, err := e.send(payIn("MNFY|1", "600000.00")); err != nil {
		t.Fatal(err)
	}
	salary, journals := e.db.Balance("salary-1"), len(e.db.Journals)

	// Force a fresh inbox row for the same transaction reference.
	delete(e.db.Inbox, "monnify|MNFY|1")
	res, err := e.send(payIn("MNFY|1", "600000.00"))
	if err != nil || !res.Duplicate {
		t.Fatalf("%+v %v", res, err)
	}
	if len(e.db.Credits) != 1 || len(e.db.Executions) != 1 || len(e.db.Journals) != journals || e.db.Balance("salary-1") != salary {
		t.Fatal("credited twice")
	}
}

func TestConcurrentDuplicateDeliveriesCreditOnce(t *testing.T) {
	e := newEnv(t, rules())
	body := payIn("MNFY|1", "600000.00")
	var wg sync.WaitGroup
	errs := make([]error, 12)
	start := make(chan struct{})
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = e.send(body)
		}()
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(e.db.Credits) != 1 || len(e.db.Executions) != 1 || len(e.db.Journals) != 3 {
		t.Fatalf("%d credits %d executions %d journals", len(e.db.Credits), len(e.db.Executions), len(e.db.Journals))
	}
}

func TestBadSignatureTouchesNothing(t *testing.T) {
	e := newEnv(t, rules())
	body := payIn("MNFY|1", "600000.00")
	for name, sig := range map[string]string{
		"wrong":   monnify.Sign("other", body),
		"missing": "",
		"junk":    "zz",
	} {
		_, err := e.svc.Handle(context.Background(), body, sig)
		if !errors.Is(err, webhook.ErrInvalidSignature) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
	if len(e.db.Inbox) != 0 || len(e.db.Credits) != 0 || len(e.db.Journals) != 0 {
		t.Fatal("an unsigned body reached the database")
	}
}

func TestMalformedBodyIsRejectedAfterSignatureCheck(t *testing.T) {
	e := newEnv(t, rules())
	if _, err := e.send([]byte(`{"eventType":"SUCCESSFUL_TRANSACTION","eventData":{}}`)); !errors.Is(err, webhook.ErrMalformed) {
		t.Fatalf("got %v", err)
	}
	if len(e.db.Inbox) != 0 {
		t.Fatal("a malformed event was recorded")
	}
}

func TestPayInWithoutActiveRulesLeavesCreditUnallocated(t *testing.T) {
	e := newEnv(t, nil)
	res, err := e.send(payIn("MNFY|1", "50000.00"))
	if err != nil {
		t.Fatal(err)
	}
	if res.ExecutionID != "" || len(e.db.Executions) != 0 {
		t.Fatal("no rules, so no execution should burn the credit's one allowed run")
	}
	if got := e.db.Balance("salary-1"); got != 50_000*naira {
		t.Fatalf("salary %d", got)
	}
}

func TestPayInForUnknownAccountFailsAndIsRecorded(t *testing.T) {
	e := newEnv(t, rules())
	body := []byte(`{"eventType":"SUCCESSFUL_TRANSACTION","eventData":{"product":{"reference":"nobody"},"transactionReference":"MNFY|9","paymentStatus":"PAID","amountPaid":"10.00"}}`)
	if _, err := e.send(body); !errors.Is(err, webhook.ErrUnknownAccount) {
		t.Fatalf("got %v", err)
	}
	row := e.db.Inbox["monnify|MNFY|9"]
	if row.Status != webhook.InboxFailed || row.Note == "" {
		t.Fatalf("inbox %+v", row)
	}
	if len(e.db.Credits) != 0 || len(e.db.Journals) != 0 {
		t.Fatal("a failed event left money behind")
	}

	// Once the account exists, the provider's retry goes through.
	e.db.Accounts["nobody"] = split.Accounts{Salary: "salary-n", InFlight: "inflight-n"}
	if _, err := e.send(body); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if e.db.Inbox["monnify|MNFY|9"].Status != webhook.InboxProcessed {
		t.Fatal("retry did not reprocess the failed event")
	}
}

func TestFailedProcessingRollsBackEverything(t *testing.T) {
	e := newEnv(t, rules())
	e.db.FailPost = func(n int) error {
		if n == 2 { // the pay-in is journal 1; fail the wallet allocation
			return memstore.ErrInjected
		}
		return nil
	}
	if _, err := e.send(payIn("MNFY|1", "600000.00")); !errors.Is(err, memstore.ErrInjected) {
		t.Fatalf("got %v", err)
	}
	if len(e.db.Credits) != 0 || len(e.db.Journals) != 0 || len(e.db.Executions) != 0 || len(e.db.Outbox) != 0 || len(e.db.Notes) != 0 {
		t.Fatal("partial write survived")
	}
	if e.db.Inbox["monnify|MNFY|1"].Status != webhook.InboxFailed {
		t.Fatal("failure not recorded")
	}

	e.db.FailPost = nil
	if _, err := e.send(payIn("MNFY|1", "600000.00")); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(e.db.Credits) != 1 || len(e.db.Executions) != 1 {
		t.Fatal("retry did not complete")
	}
}

func transferRef(rule string) string {
	k, _ := split.LineIdempotencyKey("credit-MNFY|1", rule)
	return split.TransferReference(k)
}

func disbursement(event, ref string) []byte {
	return []byte(fmt.Sprintf(`{"eventType":%q,"eventData":{"reference":%q}}`, event, ref))
}

func TestDisbursementWebhooksSettleTheLine(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		e := newEnv(t, rules())
		if _, err := e.send(payIn("MNFY|1", "600000.00")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.send(disbursement("SUCCESSFUL_DISBURSEMENT", transferRef("mother"))); err != nil {
			t.Fatal(err)
		}
		if got := e.db.Balance("inflight-1"); got != 0 {
			t.Fatalf("in-flight %d", got)
		}
		if got := e.db.Executions["exec-credit-MNFY|1"].Status; got != split.StatusSuccessful {
			t.Fatalf("execution %s", got)
		}
	})
	t.Run("failure reverses to salary", func(t *testing.T) {
		e := newEnv(t, rules())
		if _, err := e.send(payIn("MNFY|1", "600000.00")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.send(disbursement("FAILED_DISBURSEMENT", transferRef("mother"))); err != nil {
			t.Fatal(err)
		}
		if got := e.db.Balance("inflight-1"); got != 0 {
			t.Fatalf("in-flight %d", got)
		}
		if got := e.db.Balance("salary-1"); got != 400_000*naira {
			t.Fatalf("salary %d", got)
		}
		if got := e.db.Executions["exec-credit-MNFY|1"].Status; got != split.StatusPartiallyCompleted {
			t.Fatalf("execution %s", got)
		}
	})
	t.Run("replayed", func(t *testing.T) {
		e := newEnv(t, rules())
		if _, err := e.send(payIn("MNFY|1", "600000.00")); err != nil {
			t.Fatal(err)
		}
		body := disbursement("SUCCESSFUL_DISBURSEMENT", transferRef("mother"))
		if _, err := e.send(body); err != nil {
			t.Fatal(err)
		}
		journals := len(e.db.Journals)
		res, err := e.send(body)
		if err != nil || !res.Duplicate || len(e.db.Journals) != journals {
			t.Fatalf("%+v %v journals %d->%d", res, err, journals, len(e.db.Journals))
		}
	})
	t.Run("conflicting answer is an error, not an overwrite", func(t *testing.T) {
		e := newEnv(t, rules())
		if _, err := e.send(payIn("MNFY|1", "600000.00")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.send(disbursement("SUCCESSFUL_DISBURSEMENT", transferRef("mother"))); err != nil {
			t.Fatal(err)
		}
		_, err := e.send(disbursement("FAILED_DISBURSEMENT", transferRef("mother")))
		if !errors.Is(err, split.ErrConflictingOutcome) {
			t.Fatalf("got %v", err)
		}
		if e.db.Inbox["monnify|FAILED_DISBURSEMENT:"+transferRef("mother")].Status != webhook.InboxFailed {
			t.Fatal("the mismatch must be visible in the inbox")
		}
	})
	t.Run("unknown reference is ignored", func(t *testing.T) {
		e := newEnv(t, rules())
		res, err := e.send(disbursement("SUCCESSFUL_DISBURSEMENT", "ps_00000000000000000000000000000000"))
		if err != nil || res.Note == "" {
			t.Fatalf("%+v %v", res, err)
		}
		if got := e.db.Inbox["monnify|SUCCESSFUL_DISBURSEMENT:ps_00000000000000000000000000000000"].Status; got != webhook.InboxIgnored {
			t.Fatalf("status %s", got)
		}
	})
}

func TestUnsupportedEventsAreRecordedAndIgnored(t *testing.T) {
	e := newEnv(t, rules())
	if _, err := e.send(payIn("MNFY|1", "600000.00")); err != nil {
		t.Fatal(err)
	}
	journals := len(e.db.Journals)
	body := disbursement("REVERSED_DISBURSEMENT", transferRef("mother"))
	if _, err := e.send(body); err != nil {
		t.Fatal(err)
	}
	row := e.db.Inbox["monnify|REVERSED_DISBURSEMENT:"+transferRef("mother")]
	if row.Status != webhook.InboxIgnored || row.Note == "" || len(e.db.Journals) != journals {
		t.Fatalf("%+v", row)
	}
}
