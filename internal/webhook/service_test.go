package webhook_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/platform/hepaid"
	"paysplit/internal/split"
	"paysplit/internal/testutil/hepaidevent"
	"paysplit/internal/testutil/memstore"
	"paysplit/internal/webhook"
)

const (
	naira = money.Kobo(100)
)

type fixedClock time.Time

func (c fixedClock) Now() time.Time { return time.Time(c) }

var payday = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

type rulesFake struct{ rules []allocation.Rule }

func (r rulesFake) ActiveRules(context.Context, string) ([]allocation.Rule, error) {
	return r.rules, nil
}

type eligFake struct {
	ok    bool
	err   error
	calls int
}

func (e *eligFake) CanDisburse(context.Context, string) (bool, error) {
	e.calls++
	return e.ok, e.err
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
	p := hepaidevent.Parser()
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

// payIn is a pay-in of amount naira (such as "600000.00") for user-1's
// salary account. Its event id is derived from txRef.
func payIn(txRef, amount string) []byte { return payInFor("user-1", txRef, amount) }

func payInFor(account, txRef, amount string) []byte {
	k, err := money.ParseNaira(amount)
	if err != nil {
		panic(err)
	}
	return hepaidevent.PayIn("evt_"+txRef, txRef, account, int64(k))
}

func (e env) send(body []byte) (webhook.Result, error) {
	return e.svc.Handle(context.Background(), body, hepaidevent.Sign(body))
}

func TestPayInCreditsAndSplitsOnce(t *testing.T) {
	e := newEnv(t, rules())
	res, err := e.send(payIn("TXN-1", "600000.00"))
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
	// The salary email, and the receipt for the wallet allocation, which was
	// paid at once. The split is not complete while the bank transfer is in flight.
	if transfers != 1 || emails != 2 {
		t.Fatalf("outbox: %d transfers, %d emails", transfers, emails)
	}
	kinds := map[string]int{}
	for _, n := range e.db.Notes {
		kinds[n.Kind]++
	}
	if kinds[split.NotifySalaryReceived] != 1 || kinds[split.NotifySplitExecuted] != 1 {
		t.Fatalf("notes %v", kinds)
	}
	if row := e.db.Inbox["hepaid|evt_TXN-1"]; row.Status != webhook.InboxProcessed {
		t.Fatalf("inbox %+v", row)
	}
}

// The same webhook delivered again, and again: acknowledged, nothing changes.
func TestReplayedPayInChangesNothing(t *testing.T) {
	e := newEnv(t, rules())
	body := payIn("TXN-1", "600000.00")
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
	if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
		t.Fatal(err)
	}
	salary, journals := e.db.Balance("salary-1"), len(e.db.Journals)

	// Force a fresh inbox row for the same transaction reference.
	delete(e.db.Inbox, "hepaid|evt_TXN-1")
	res, err := e.send(payIn("TXN-1", "600000.00"))
	if err != nil || !res.Duplicate {
		t.Fatalf("%+v %v", res, err)
	}
	if len(e.db.Credits) != 1 || len(e.db.Executions) != 1 || len(e.db.Journals) != journals || e.db.Balance("salary-1") != salary {
		t.Fatal("credited twice")
	}
}

func TestConcurrentDuplicateDeliveriesCreditOnce(t *testing.T) {
	e := newEnv(t, rules())
	body := payIn("TXN-1", "600000.00")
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
	body := payIn("TXN-1", "600000.00")
	for name, sig := range map[string]string{
		"wrong":   hepaid.Sign("whsec_other0123456789", hepaidevent.At, body),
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
	if _, err := e.send([]byte(`{"type":"virtual_account.credited","mode":"Test","data":{}}`)); !errors.Is(err, webhook.ErrMalformed) {
		t.Fatalf("got %v", err)
	}
	if len(e.db.Inbox) != 0 {
		t.Fatal("a malformed event was recorded")
	}
}

func TestPayInWithoutActiveRulesLeavesCreditUnallocated(t *testing.T) {
	e := newEnv(t, nil)
	res, err := e.send(payIn("TXN-1", "50000.00"))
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
	body := payInFor("nobody", "TXN-9", "10.00")
	if _, err := e.send(body); !errors.Is(err, webhook.ErrUnknownAccount) {
		t.Fatalf("got %v", err)
	}
	row := e.db.Inbox["hepaid|evt_TXN-9"]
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
	if e.db.Inbox["hepaid|evt_TXN-9"].Status != webhook.InboxProcessed {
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
	if _, err := e.send(payIn("TXN-1", "600000.00")); !errors.Is(err, memstore.ErrInjected) {
		t.Fatalf("got %v", err)
	}
	if len(e.db.Credits) != 0 || len(e.db.Journals) != 0 || len(e.db.Executions) != 0 || len(e.db.Outbox) != 0 || len(e.db.Notes) != 0 {
		t.Fatal("partial write survived")
	}
	if e.db.Inbox["hepaid|evt_TXN-1"].Status != webhook.InboxFailed {
		t.Fatal("failure not recorded")
	}

	e.db.FailPost = nil
	if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(e.db.Credits) != 1 || len(e.db.Executions) != 1 {
		t.Fatal("retry did not complete")
	}
}

func transferRef(rule string) string {
	k, _ := split.LineIdempotencyKey("credit-TXN-1", rule)
	return split.TransferReference(k)
}

func disbursement(event, ref string) []byte {
	return hepaidevent.Transfer(hepaidevent.TransferID(event, ref), event, ref)
}

func TestDisbursementWebhooksSettleTheLine(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		e := newEnv(t, rules())
		if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.send(disbursement("transfer.succeeded", transferRef("mother"))); err != nil {
			t.Fatal(err)
		}
		if got := e.db.Balance("inflight-1"); got != 0 {
			t.Fatalf("in-flight %d", got)
		}
		if got := e.db.Executions["exec-credit-TXN-1"].Status; got != split.StatusSuccessful {
			t.Fatalf("execution %s", got)
		}
	})
	t.Run("failure reverses to salary", func(t *testing.T) {
		e := newEnv(t, rules())
		if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.send(disbursement("transfer.failed", transferRef("mother"))); err != nil {
			t.Fatal(err)
		}
		if got := e.db.Balance("inflight-1"); got != 0 {
			t.Fatalf("in-flight %d", got)
		}
		if got := e.db.Balance("salary-1"); got != 400_000*naira {
			t.Fatalf("salary %d", got)
		}
		if got := e.db.Executions["exec-credit-TXN-1"].Status; got != split.StatusPartiallyCompleted {
			t.Fatalf("execution %s", got)
		}
	})
	t.Run("replayed", func(t *testing.T) {
		e := newEnv(t, rules())
		if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
			t.Fatal(err)
		}
		body := disbursement("transfer.succeeded", transferRef("mother"))
		if _, err := e.send(body); err != nil {
			t.Fatal(err)
		}
		journals := len(e.db.Journals)
		res, err := e.send(body)
		if err != nil || !res.Duplicate || len(e.db.Journals) != journals {
			t.Fatalf("%+v %v journals %d->%d", res, err, journals, len(e.db.Journals))
		}
	})
	t.Run("conflicting answer changes no books, raises an issue and is acknowledged", func(t *testing.T) {
		e := newEnv(t, rules())
		if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
			t.Fatal(err)
		}
		if _, err := e.send(disbursement("transfer.succeeded", transferRef("mother"))); err != nil {
			t.Fatal(err)
		}
		journals := len(e.db.Journals)
		res, err := e.send(disbursement("transfer.failed", transferRef("mother")))
		if err != nil {
			t.Fatalf("a contradiction must be acknowledged, got %v", err)
		}
		if res.Note == "" || len(e.db.Journals) != journals {
			t.Fatalf("%+v journals %d->%d", res, journals, len(e.db.Journals))
		}
		if e.db.Inbox["hepaid|"+hepaidevent.TransferID("transfer.failed", transferRef("mother"))].Status != webhook.InboxProcessed {
			t.Fatal("the event is final: retrying it can never change the answer")
		}
		if _, ok := e.db.Issues["conflicting_outcome|"+transferRef("mother")]; !ok {
			t.Fatalf("no reconciliation issue raised: %v", e.db.Issues)
		}
		// The same contradiction again (a retry, or a second event id) adds nothing.
		if _, err := e.send(disbursement("transfer.failed", transferRef("mother"))); err != nil || len(e.db.Issues) != 1 {
			t.Fatalf("err %v issues %d", err, len(e.db.Issues))
		}
	})
	t.Run("unknown reference is ignored", func(t *testing.T) {
		e := newEnv(t, rules())
		res, err := e.send(disbursement("transfer.succeeded", "ps_00000000000000000000000000000000"))
		if err != nil || res.Note == "" {
			t.Fatalf("%+v %v", res, err)
		}
		if got := e.db.Inbox["hepaid|"+hepaidevent.TransferID("transfer.succeeded", "ps_00000000000000000000000000000000")].Status; got != webhook.InboxIgnored {
			t.Fatalf("status %s", got)
		}
	})
}

func TestUnsupportedEventsAreRecordedAndIgnored(t *testing.T) {
	e := newEnv(t, rules())
	if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
		t.Fatal(err)
	}
	journals := len(e.db.Journals)
	if _, err := e.send(hepaidevent.Event("evt_new", "something.new", "Test", `{}`)); err != nil {
		t.Fatal(err)
	}
	for k, row := range e.db.Inbox {
		if k == "hepaid|evt_new" && (row.Status != webhook.InboxIgnored || row.Note == "" || len(e.db.Journals) != journals) {
			t.Fatalf("%s %+v", k, row)
		}
	}
}

func motherLine(t *testing.T, e env) memstore.Line {
	t.Helper()
	for _, l := range e.db.Lines {
		if l.RuleID == "mother" {
			return l
		}
	}
	t.Fatal("no mother line")
	return memstore.Line{}
}

func hasNote(e env, kind string) bool {
	for _, n := range e.db.Notes {
		if n.Kind == kind {
			return true
		}
	}
	return false
}

// FR-27: a reversal after success is a new journal and a new line status; the
// earlier journals and the execution's final status are not touched.
func TestReversalAfterSuccessReturnsMoneyWithNewEntries(t *testing.T) {
	e := newEnv(t, rules())
	if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.send(disbursement("transfer.succeeded", transferRef("mother"))); err != nil {
		t.Fatal(err)
	}
	if got := e.db.Balance("psp"); got != -500_000*naira {
		t.Fatalf("psp after payout %d", got)
	}
	journals := len(e.db.Journals)

	res, err := e.send(disbursement("transfer.reversed", transferRef("mother")))
	if err != nil || res.Duplicate {
		t.Fatalf("%+v %v", res, err)
	}
	if len(e.db.Journals) != journals+1 {
		t.Fatalf("%d journals, want one more than %d", len(e.db.Journals), journals)
	}
	if got := e.db.Balance("salary-1"); got != 400_000*naira {
		t.Fatalf("salary %d", got)
	}
	if got := e.db.Balance("psp"); got != -600_000*naira || e.db.Balance("inflight-1") != 0 {
		t.Fatalf("psp %d in-flight %d", got, e.db.Balance("inflight-1"))
	}
	if l := motherLine(t, e); l.Status != split.LineReversed || l.CompletedAt == nil {
		t.Fatalf("line %+v", l)
	}
	if got := e.db.Executions["exec-credit-TXN-1"].Status; got != split.StatusSuccessful {
		t.Fatalf("a final execution status must not change, got %s", got)
	}
	if !hasNote(e, split.NotifyTransferReversed) {
		t.Fatal("the user was not told")
	}
	if got := e.db.Inbox["hepaid|"+hepaidevent.TransferID("transfer.reversed", transferRef("mother"))].Status; got != webhook.InboxProcessed {
		t.Fatalf("inbox %s", got)
	}

	// A replay, and the late success event, change nothing.
	for _, ev := range []string{"transfer.reversed", "transfer.succeeded"} {
		res, err := e.send(disbursement(ev, transferRef("mother")))
		if err != nil || (ev == "transfer.reversed" && !res.Duplicate) {
			t.Fatalf("%s: %+v %v", ev, res, err)
		}
		if len(e.db.Journals) != journals+1 {
			t.Fatalf("%s wrote a journal", ev)
		}
	}
	// A failure after a reversal contradicts it: acknowledged, nothing booked,
	// an issue raised.
	if _, err := e.send(disbursement("transfer.failed", transferRef("mother"))); err != nil {
		t.Fatalf("got %v", err)
	}
	if len(e.db.Journals) != journals+1 || len(e.db.Issues) != 1 {
		t.Fatalf("journals %d (want %d), issues %d", len(e.db.Journals), journals+1, len(e.db.Issues))
	}
}

// A reversal can overtake the success event. The books and history end up the
// same as in the right order: confirmed, then reversed.
func TestReversalBeforeSuccessEventIsConfirmThenReverse(t *testing.T) {
	e := newEnv(t, rules())
	if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.send(disbursement("transfer.reversed", transferRef("mother"))); err != nil {
		t.Fatal(err)
	}
	key, _ := split.LineIdempotencyKey("credit-TXN-1", "mother")
	for _, suffix := range []string{":payout_confirmed", ":payout_reversed"} {
		if _, ok := e.db.Journals[key+suffix]; !ok {
			t.Fatalf("missing journal %s", suffix)
		}
	}
	if e.db.Balance("salary-1") != 400_000*naira || e.db.Balance("psp") != -600_000*naira || e.db.Balance("inflight-1") != 0 {
		t.Fatalf("salary %d psp %d in-flight %d", e.db.Balance("salary-1"), e.db.Balance("psp"), e.db.Balance("inflight-1"))
	}
	if motherLine(t, e).Status != split.LineReversed {
		t.Fatalf("line %s", motherLine(t, e).Status)
	}
	// The wallet line succeeded and the transfer did not stay paid.
	if got := e.db.Executions["exec-credit-TXN-1"].Status; got != split.StatusPartiallyCompleted {
		t.Fatalf("execution %s", got)
	}
	journals := len(e.db.Journals)
	if _, err := e.send(disbursement("transfer.succeeded", transferRef("mother"))); err != nil {
		t.Fatalf("a late success event must be a no-op, got %v", err)
	}
	if len(e.db.Journals) != journals {
		t.Fatal("the late success event wrote a journal")
	}
}

func TestReversalOfAFailedTransferBooksNothingAndRaisesAnIssue(t *testing.T) {
	e := newEnv(t, rules())
	if _, err := e.send(payIn("TXN-1", "600000.00")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.send(disbursement("transfer.failed", transferRef("mother"))); err != nil {
		t.Fatal(err)
	}
	if _, err := e.send(disbursement("transfer.reversed", transferRef("mother"))); err != nil {
		t.Fatalf("got %v", err)
	}
	if e.db.Balance("salary-1") != 400_000*naira {
		t.Fatalf("salary %d", e.db.Balance("salary-1"))
	}
	if len(e.db.Issues) != 1 {
		t.Fatalf("issues %d, want 1", len(e.db.Issues))
	}
}

func TestPayInForAnUnapprovedUserIsRecordedButNotSplit(t *testing.T) {
	e := newEnv(t, rules())
	elig := &eligFake{ok: false}
	e.svc.WithEligibility(elig)
	res, err := e.send(payIn("TXN-1", "600000.00"))
	if err != nil {
		t.Fatal(err)
	}
	if res.CreditID == "" || res.ExecutionID != "" {
		t.Fatalf("a credit and no execution expected: %+v", res)
	}
	// The money is on the books and untouched: pay-in journal only.
	if n := len(e.db.Journals); n != 1 {
		t.Fatalf("%d journals, want only the pay-in", n)
	}
	if got := e.db.Balance("salary-1"); got != 600_000*naira {
		t.Fatalf("salary %d", got)
	}
	if len(e.db.Executions) != 0 || len(e.db.Lines) != 0 {
		t.Fatal("nothing may be split or sent for an unapproved user")
	}
	for _, m := range e.db.Outbox {
		if m.Topic == split.TopicTransfer {
			t.Fatal("a transfer was queued for an unapproved user")
		}
	}
	found := false
	for _, row := range e.db.Inbox {
		found = found || (row.Status == webhook.InboxProcessed && strings.Contains(row.Note, "not approved"))
	}
	if !found {
		t.Fatal("the inbox note must say why")
	}
	// A replay still changes nothing, and the credit stays available for a
	// later manual run: no execution was burned.
	if r, err := e.send(payIn("TXN-1", "600000.00")); err != nil || !r.Duplicate {
		t.Fatalf("%+v %v", r, err)
	}
	if len(e.db.Executions) != 0 {
		t.Fatal("replay created an execution")
	}
}

func TestPayInForAnApprovedUserIsSplit(t *testing.T) {
	e := newEnv(t, rules())
	e.svc.WithEligibility(&eligFake{ok: true})
	res, err := e.send(payIn("TXN-1", "600000.00"))
	if err != nil || res.ExecutionID == "" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestUnreadableEligibilityRollsBackSoTheRetryDecidesAgain(t *testing.T) {
	e := newEnv(t, rules())
	elig := &eligFake{err: errors.New("db down")}
	e.svc.WithEligibility(elig)
	if _, err := e.send(payIn("TXN-1", "600000.00")); err == nil {
		t.Fatal("an unreadable status must fail the event, not split it")
	}
	if len(e.db.Credits) != 0 || len(e.db.Journals) != 0 || len(e.db.Executions) != 0 {
		t.Fatal("a failed event must leave nothing behind")
	}
	// The provider retries; the status is readable now and approved.
	elig.err, elig.ok = nil, true
	res, err := e.send(payIn("TXN-1", "600000.00"))
	if err != nil || res.ExecutionID == "" {
		t.Fatalf("%+v %v", res, err)
	}
}

// ---- provider fees (ADR-036) ----

const hepaidSecret = "whsec_0123456789abcdef"

func newHepaidEnv(t *testing.T) env {
	t.Helper()
	db := memstore.New()
	db.Accounts["user-1"] = split.Accounts{Salary: "salary-1", InFlight: "inflight-1"}
	p, err := hepaid.NewParser(hepaid.ParserConfig{Secret: hepaidSecret, Mode: hepaid.ModeTest, Now: func() time.Time { return payday }})
	if err != nil {
		t.Fatal(err)
	}
	clock := fixedClock(payday)
	return env{db: db, svc: webhook.NewService(p, memstore.WebhookStore{DB: db}, rulesFake{}, split.NewService(memstore.SplitStore{DB: db}, clock), clock)}
}

func hepaidPayIn(id, txRef string, amount, fee int64) []byte {
	return []byte(fmt.Sprintf(`{"id":%q,"type":"virtual_account.credited","createdAt":"2026-12-25T09:00:00Z","mode":"Test","data":{"transaction":{"reference":%q,"status":"Succeeded","amount":%d,"amountPaid":%d,"fee":%d,"source":"VirtualAccount"},"virtualAccount":{"reference":"user-1","currency":"NGN"}}}`, id, txRef, amount, amount, fee))
}

func (e env) sendHepaid(body []byte) (webhook.Result, error) {
	return e.svc.Handle(context.Background(), body, hepaid.Sign(hepaidSecret, payday, body))
}

func sum(ps []ledger.Posting, account string) (debit, credit money.Kobo) {
	for _, p := range ps {
		if p.AccountID != account {
			continue
		}
		if p.Direction == ledger.Debit {
			debit += p.Amount
		} else {
			credit += p.Amount
		}
	}
	return
}

func TestProviderFeeIsBookedAsAnExpenseAndTheUserGetsTheFullAmount(t *testing.T) {
	e := newHepaidEnv(t)
	if _, err := e.sendHepaid(hepaidPayIn("evt_1", "TXN-1", 2_300_000, 46_000)); err != nil {
		t.Fatal(err)
	}
	payin, fee := e.db.Journals["payin:hepaid:TXN-1"], e.db.Journals["fee:hepaid:TXN-1"]
	if _, c := sum(payin, "salary-1"); c != 2_300_000 {
		t.Fatalf("the user must be credited the full amount, got %d", c)
	}
	if d, _ := sum(payin, "psp"); d != 2_300_000 {
		t.Fatalf("pay-in debits clearing %d", d)
	}
	if d, _ := sum(fee, "provider-fees"); d != 46_000 {
		t.Fatalf("fee expense debit = %d", d)
	}
	if _, c := sum(fee, "psp"); c != 46_000 {
		t.Fatalf("fee credits clearing %d", c)
	}
	// Clearing now equals what the provider really holds: amount less fee.
	var net money.Kobo
	for _, ref := range []string{"payin:hepaid:TXN-1", "fee:hepaid:TXN-1"} {
		d, c := sum(e.db.Journals[ref], "psp")
		net += d - c
	}
	if net != 2_254_000 {
		t.Fatalf("clearing net = %d, want 2254000", net)
	}
}

func TestProviderFeeIsBookedOnceWhateverTheDelivery(t *testing.T) {
	e := newHepaidEnv(t)
	body := hepaidPayIn("evt_1", "TXN-1", 2_300_000, 46_000)
	if _, err := e.sendHepaid(body); err != nil {
		t.Fatal(err)
	}
	// A replay of the same event, and the same payment under a new event id.
	if res, err := e.sendHepaid(body); err != nil || !res.Duplicate {
		t.Fatalf("replay: %+v %v", res, err)
	}
	if res, err := e.sendHepaid(hepaidPayIn("evt_2", "TXN-1", 2_300_000, 46_000)); err != nil || !res.Duplicate {
		t.Fatalf("same payment, new event: %+v %v", res, err)
	}
	if n := len(e.db.Journals); n != 2 {
		t.Fatalf("journals = %d, want pay-in and fee only", n)
	}
}

func TestNoFeeMeansNoFeeJournal(t *testing.T) {
	e := newHepaidEnv(t)
	if _, err := e.sendHepaid(hepaidPayIn("evt_1", "TXN-1", 500_000, 0)); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.db.Journals["fee:hepaid:TXN-1"]; ok || len(e.db.Journals) != 1 {
		t.Fatalf("journals = %v", e.db.Journals)
	}
}
