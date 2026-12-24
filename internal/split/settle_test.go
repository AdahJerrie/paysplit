package split_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"paysplit/internal/allocation"
	"paysplit/internal/split"
	"paysplit/internal/testutil/memstore"
)

func motherRef(t *testing.T) string {
	t.Helper()
	key, err := split.LineIdempotencyKey("credit-1", "mother")
	if err != nil {
		t.Fatal(err)
	}
	return split.TransferReference(key)
}

// ₦600k, one bank transfer of ₦100k and one wallet line.
func executed(t *testing.T) env {
	t.Helper()
	e := newEnv(t, 600_000)
	rules := []allocation.Rule{bank("mother", 1, 100_000), wallet("savings", 2, "savings", 200_000)}
	if _, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestExecuteQueuesTransfersAndNotifies(t *testing.T) {
	e := executed(t)

	var transfers []split.OutboxMessage
	for _, m := range e.db.Outbox {
		if m.Topic == split.TopicTransfer {
			transfers = append(transfers, m)
		}
	}
	if len(transfers) != 1 {
		t.Fatalf("%d transfer jobs, want 1 (wallet lines are not transfers)", len(transfers))
	}
	key, _ := split.LineIdempotencyKey("credit-1", "mother")
	var job split.TransferJob
	if err := json.Unmarshal(transfers[0].Payload, &job); err != nil {
		t.Fatal(err)
	}
	if transfers[0].Key != key || job.LineKey != key || job.Reference != split.TransferReference(key) ||
		job.AmountKobo != int64(100_000*naira) || job.DestinationID != "ben-mother" || job.UserID != "user-1" {
		t.Fatalf("job %+v key %q", job, transfers[0].Key)
	}
	if len(e.db.Notes) != 1 || e.db.Notes[0].Kind != split.NotifySplitExecuted {
		t.Fatalf("notes %+v", e.db.Notes)
	}
}

func TestExecuteSkippedLineAlertsByAppAndEmail(t *testing.T) {
	e := newEnv(t, 100_000)
	rules := []allocation.Rule{wallet("savings", 1, "savings", 90_000), bank("mother", 2, 50_000)}
	if _, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, n := range e.db.Notes {
		kinds[n.Kind]++
	}
	if kinds[split.NotifyInsufficientFunds] != 1 || kinds[split.NotifySplitExecuted] != 1 {
		t.Fatalf("notes %v", kinds)
	}
	emails := templates(e)
	for _, m := range e.db.Outbox {
		if m.Topic == split.TopicTransfer {
			t.Fatal("a skipped line must not queue a transfer")
		}
	}
	// The skip alert, the wallet line's receipt, and the finished split (one
	// rule paid, one skipped, nothing left in flight).
	if emails["insufficient_funds"] != 1 || emails["transfer_receipt"] != 1 || emails["split_completed"] != 1 || len(emails) != 3 {
		t.Fatalf("emails %v", emails)
	}
}

func TestSettleConfirmed(t *testing.T) {
	e := executed(t)
	ctx := context.Background()
	salary, inflight, _, _ := e.balances()

	got, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeConfirmed)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Applied || got.ExecutionStatus != split.StatusSuccessful {
		t.Fatalf("%+v", got)
	}
	// In-flight money left the user's books for PSP clearing; salary is untouched.
	s2, f2, _, _ := e.balances()
	if s2 != salary || f2 != inflight-100_000*naira {
		t.Fatalf("salary %d->%d in-flight %d->%d", salary, s2, inflight, f2)
	}
	// PayIn debited PSP clearing for the whole salary; confirming the payout
	// credits it back by the transfer amount.
	if got := e.db.Balance("psp"); got != -(600_000-100_000)*naira {
		t.Fatalf("psp clearing %d", got)
	}
	for _, l := range e.db.Lines {
		if l.RuleID == "mother" && (l.Status != split.LineSuccessful || l.CompletedAt == nil) {
			t.Fatalf("line %+v", l)
		}
	}
	if e.db.Executions["exec-credit-1"].CompletedAt == nil {
		t.Fatal("final execution needs a completion time")
	}
}

func TestSettleFailedReversesToSalary(t *testing.T) {
	e := executed(t)
	ctx := context.Background()
	salary, inflight, _, _ := e.balances()

	got, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeFailed)
	if err != nil {
		t.Fatal(err)
	}
	// The wallet line succeeded and the transfer failed: partially completed.
	if !got.Applied || got.ExecutionStatus != split.StatusPartiallyCompleted {
		t.Fatalf("%+v", got)
	}
	s2, f2, _, _ := e.balances()
	if s2 != salary+100_000*naira || f2 != inflight-100_000*naira {
		t.Fatalf("salary %d->%d in-flight %d->%d", salary, s2, inflight, f2)
	}
	e.conserved(t, 600_000*naira)

	var failedNote, failedMail bool
	for _, n := range e.db.Notes {
		failedNote = failedNote || n.Kind == split.NotifyTransferFailed
	}
	for _, m := range e.db.Outbox {
		failedMail = failedMail || (m.Topic == split.TopicEmail && len(m.Key) > 20 && m.Key[:21] == "email:transfer_failed")
	}
	if !failedNote || !failedMail {
		t.Fatalf("user must be told: in-app %v email %v", failedNote, failedMail)
	}
}

func TestSettleIsIdempotent(t *testing.T) {
	for _, outcome := range []split.Outcome{split.OutcomeConfirmed, split.OutcomeFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			e := executed(t)
			ctx := context.Background()
			if _, err := e.svc.SettleTransfer(ctx, motherRef(t), outcome); err != nil {
				t.Fatal(err)
			}
			journals, notes, outbox := len(e.db.Journals), len(e.db.Notes), len(e.db.Outbox)
			s, f, a, b := e.balances()

			again, err := e.svc.SettleTransfer(ctx, motherRef(t), outcome)
			if err != nil {
				t.Fatal(err)
			}
			if again.Applied {
				t.Fatal("a repeat must not apply")
			}
			if len(e.db.Journals) != journals || len(e.db.Notes) != notes || len(e.db.Outbox) != outbox {
				t.Fatal("a repeat wrote something")
			}
			if s2, f2, a2, b2 := e.balances(); s != s2 || f != f2 || a != a2 || b != b2 {
				t.Fatal("a repeat moved money")
			}
		})
	}
}

func TestSettleRefusesConflictingOutcome(t *testing.T) {
	e := executed(t)
	ctx := context.Background()
	if _, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeConfirmed); err != nil {
		t.Fatal(err)
	}
	s, f, a, b := e.balances()
	_, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeFailed)
	if !errors.Is(err, split.ErrConflictingOutcome) {
		t.Fatalf("got %v", err)
	}
	if s2, f2, a2, b2 := e.balances(); s != s2 || f != f2 || a != a2 || b != b2 {
		t.Fatal("a conflicting answer moved money")
	}
}

func TestSettleUnknownReferenceAndOutcome(t *testing.T) {
	e := executed(t)
	ctx := context.Background()
	if _, err := e.svc.SettleTransfer(ctx, "ps_nope", split.OutcomeConfirmed); !errors.Is(err, split.ErrLineNotFound) {
		t.Fatalf("got %v", err)
	}
	if _, err := e.svc.SettleTransfer(ctx, motherRef(t), "maybe"); err == nil {
		t.Fatal("want an error")
	}
}

// Two transfers settling one after the other: the execution closes only when
// the last line is final, whatever the order.
func TestSettleClosesExecutionOnLastLine(t *testing.T) {
	e := newEnv(t, 600_000)
	rules := []allocation.Rule{bank("mother", 1, 100_000), bank("brother", 2, 50_000)}
	if _, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	ref := func(rule string) string {
		k, _ := split.LineIdempotencyKey("credit-1", rule)
		return split.TransferReference(k)
	}
	ctx := context.Background()
	first, err := e.svc.SettleTransfer(ctx, ref("brother"), split.OutcomeFailed)
	if err != nil || first.ExecutionStatus != split.StatusPending {
		t.Fatalf("%+v %v", first, err)
	}
	last, err := e.svc.SettleTransfer(ctx, ref("mother"), split.OutcomeConfirmed)
	if err != nil || last.ExecutionStatus != split.StatusPartiallyCompleted {
		t.Fatalf("%+v %v", last, err)
	}
	// The failed ₦50k came back to salary; the confirmed ₦100k left the books.
	e.conserved(t, 500_000*naira)
}

func TestSettleReversedAfterConfirmedReturnsMoneyWithNewJournal(t *testing.T) {
	e := executed(t)
	ctx := context.Background()
	if _, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeConfirmed); err != nil {
		t.Fatal(err)
	}
	salary, _, _, _ := e.balances()
	psp, journals := e.db.Balance("psp"), len(e.db.Journals)

	got, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeReversed)
	if err != nil || !got.Applied {
		t.Fatalf("%+v %v", got, err)
	}
	if got.ExecutionStatus != split.StatusSuccessful {
		t.Fatalf("a final execution status must not change: %s", got.ExecutionStatus)
	}
	s2, f2, _, _ := e.balances()
	if s2 != salary+100_000*naira || f2 != 0 {
		t.Fatalf("salary %d->%d in-flight %d", salary, s2, f2)
	}
	if e.db.Balance("psp") != psp-100_000*naira { // PSP clearing is a debit-normal asset: a debit lowers the credit-positive balance
		t.Fatalf("psp %d -> %d", psp, e.db.Balance("psp"))
	}
	if len(e.db.Journals) != journals+1 {
		t.Fatalf("%d journals, want %d (one new)", len(e.db.Journals), journals+1)
	}
	e.conserved(t, 600_000*naira)
	for _, l := range e.db.Lines {
		if l.RuleID == "mother" && (l.Status != split.LineReversed || l.CompletedAt == nil) {
			t.Fatalf("line %+v", l)
		}
	}
	var told, mailed bool
	for _, n := range e.db.Notes {
		told = told || n.Kind == split.NotifyTransferReversed
	}
	for _, m := range e.db.Outbox {
		mailed = mailed || (m.Topic == split.TopicEmail && len(m.Key) >= 23 && m.Key[:23] == "email:transfer_reversed")
	}
	if !told || !mailed {
		t.Fatalf("user must be told: in-app %v email %v", told, mailed)
	}
}

func TestSettleReversedBeforeConfirmedIsConfirmThenReverse(t *testing.T) {
	e := executed(t)
	ctx := context.Background()
	got, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeReversed)
	if err != nil || !got.Applied {
		t.Fatalf("%+v %v", got, err)
	}
	key, _ := split.LineIdempotencyKey("credit-1", "mother")
	for _, ev := range []split.JournalEvent{split.EventPayoutStarted, split.EventPayoutConfirmed, split.EventPayoutReversed} {
		if _, ok := e.db.Journals[key+":"+string(ev)]; !ok {
			t.Fatalf("missing %s journal", ev)
		}
	}
	// The wallet line succeeded, the transfer came back: partially completed.
	if got.ExecutionStatus != split.StatusPartiallyCompleted {
		t.Fatalf("execution %s", got.ExecutionStatus)
	}
	e.conserved(t, 600_000*naira)
	if e.db.Balance("psp") != -600_000*naira {
		t.Fatalf("psp %d", e.db.Balance("psp"))
	}
}

func TestSettleReversalIsIdempotentAndLateConfirmationIsANoOp(t *testing.T) {
	e := executed(t)
	ctx := context.Background()
	if _, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeReversed); err != nil {
		t.Fatal(err)
	}
	journals, notes, outbox := len(e.db.Journals), len(e.db.Notes), len(e.db.Outbox)
	s, f, a, b := e.balances()
	for _, o := range []split.Outcome{split.OutcomeReversed, split.OutcomeConfirmed, split.OutcomeReversed} {
		again, err := e.svc.SettleTransfer(ctx, motherRef(t), o)
		if err != nil || again.Applied {
			t.Fatalf("%s: %+v %v", o, again, err)
		}
	}
	if len(e.db.Journals) != journals || len(e.db.Notes) != notes || len(e.db.Outbox) != outbox {
		t.Fatal("a repeat wrote something")
	}
	if s2, f2, a2, b2 := e.balances(); s != s2 || f != f2 || a != a2 || b != b2 {
		t.Fatal("a repeat moved money")
	}
}

func TestSettleReversalContradictions(t *testing.T) {
	ctx := context.Background()
	t.Run("a failed transfer cannot be reversed", func(t *testing.T) {
		e := executed(t)
		if _, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeFailed); err != nil {
			t.Fatal(err)
		}
		s, f, a, b := e.balances()
		if _, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeReversed); !errors.Is(err, split.ErrConflictingOutcome) {
			t.Fatalf("got %v", err)
		}
		if s2, f2, a2, b2 := e.balances(); s != s2 || f != f2 || a != a2 || b != b2 {
			t.Fatal("a refused reversal moved money")
		}
	})
	t.Run("a reversed transfer cannot be failed", func(t *testing.T) {
		e := executed(t)
		if _, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeReversed); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeFailed); !errors.Is(err, split.ErrConflictingOutcome) {
			t.Fatalf("got %v", err)
		}
	})
}

// A failed journal part-way through a pending-line reversal must leave nothing
// behind: neither the confirmation nor the reversal.
func TestSettleReversalIsAllOrNothing(t *testing.T) {
	e := executed(t)
	ctx := context.Background()
	journals := len(e.db.Journals)
	n := 0
	e.db.FailPost = func(int) error {
		n++
		if n == 2 {
			return memstore.ErrInjected
		}
		return nil
	}
	if _, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeReversed); err == nil {
		t.Fatal("want the injected failure")
	}
	e.db.FailPost = nil
	if len(e.db.Journals) != journals {
		t.Fatalf("%d journals, want %d", len(e.db.Journals), journals)
	}
	for _, l := range e.db.Lines {
		if l.RuleID == "mother" && l.Status != split.LinePending {
			t.Fatalf("line left as %s", l.Status)
		}
	}
	// And it still settles cleanly afterwards.
	if got, err := e.svc.SettleTransfer(ctx, motherRef(t), split.OutcomeReversed); err != nil || !got.Applied {
		t.Fatalf("%+v %v", got, err)
	}
}

// templates counts the queued emails by template.
func templates(e env) map[string]int {
	out := map[string]int{}
	for _, m := range e.db.Outbox {
		if m.Topic != split.TopicEmail {
			continue
		}
		var j split.EmailJob
		_ = json.Unmarshal(m.Payload, &j)
		out[j.Template]++
	}
	return out
}

func emailJob(t *testing.T, e env, key string) split.EmailJob {
	t.Helper()
	for _, m := range e.db.Outbox {
		if m.Topic == split.TopicEmail && m.Key == key {
			var j split.EmailJob
			if err := json.Unmarshal(m.Payload, &j); err != nil {
				t.Fatal(err)
			}
			return j
		}
	}
	t.Fatalf("no email with key %q; have %v", key, templates(e))
	return split.EmailJob{}
}

func TestAWalletLineGetsItsReceiptAtOnceAndABankLineWhenItIsConfirmed(t *testing.T) {
	e := executed(t)
	if got := templates(e); got["transfer_receipt"] != 1 || got["split_completed"] != 0 {
		t.Fatalf("after the split: %v (the bank transfer is still in flight)", got)
	}
	walletKey, _ := split.LineIdempotencyKey("credit-1", "savings")
	j := emailJob(t, e, "email:transfer_receipt:"+walletKey)
	if j.UserID != "user-1" || j.Data["line_key"] != walletKey || j.Data["amount_kobo"].(float64) != float64(200_000*naira) {
		t.Fatalf("%+v", j)
	}

	if _, err := e.svc.SettleTransfer(context.Background(), motherRef(t), split.OutcomeConfirmed); err != nil {
		t.Fatal(err)
	}
	got := templates(e)
	if got["transfer_receipt"] != 2 || got["split_completed"] != 1 {
		t.Fatalf("after confirmation: %v", got)
	}
	bankKey, _ := split.LineIdempotencyKey("credit-1", "mother")
	emailJob(t, e, "email:transfer_receipt:"+bankKey)
	done := emailJob(t, e, "email:split_completed:exec-credit-1")
	if done.Data["status"] != "successful" || done.Data["execution_id"] != "exec-credit-1" {
		t.Fatalf("%+v", done)
	}
}

func TestTheSameConfirmationTwiceQueuesNoSecondReceipt(t *testing.T) {
	e := executed(t)
	for i := 0; i < 3; i++ {
		if _, err := e.svc.SettleTransfer(context.Background(), motherRef(t), split.OutcomeConfirmed); err != nil {
			t.Fatal(err)
		}
	}
	if got := templates(e); got["transfer_receipt"] != 2 || got["split_completed"] != 1 {
		t.Fatalf("%v", got)
	}
}

func TestAFailedOrReversedTransferGetsNoReceipt(t *testing.T) {
	for _, outcome := range []split.Outcome{split.OutcomeFailed, split.OutcomeReversed} {
		t.Run(string(outcome), func(t *testing.T) {
			e := executed(t)
			if _, err := e.svc.SettleTransfer(context.Background(), motherRef(t), outcome); err != nil {
				t.Fatal(err)
			}
			got := templates(e)
			// Only the wallet line's receipt exists, and the user is told of the failure instead.
			if got["transfer_receipt"] != 1 {
				t.Fatalf("%v", got)
			}
			if outcome == split.OutcomeFailed && got["transfer_failed"] != 1 {
				t.Fatalf("%v", got)
			}
			if outcome == split.OutcomeReversed && got["transfer_reversed"] != 1 {
				t.Fatalf("%v", got)
			}
			// One rule paid (the wallet), one did not: the split is partly done.
			done := emailJob(t, e, "email:split_completed:exec-credit-1")
			if done.Data["status"] != "partially_completed" {
				t.Fatalf("%+v", done)
			}
		})
	}
}

func TestASplitWhereNothingWasPaidSendsNoCompletionEmail(t *testing.T) {
	e := newEnv(t, 100_000)
	if _, err := e.svc.Execute(context.Background(), "credit-1", []allocation.Rule{bank("mother", 1, 100_000)}, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.SettleTransfer(context.Background(), motherRef(t), split.OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	got := templates(e)
	if got["split_completed"] != 0 || got["transfer_receipt"] != 0 || got["transfer_failed"] != 1 {
		t.Fatalf("%v", got)
	}
}

func TestASplitThatEndsAtOnceWithNothingPaidSendsOnlyTheSkipAlert(t *testing.T) {
	e := newEnv(t, 100_000)
	if _, err := e.svc.Execute(context.Background(), "credit-1", []allocation.Rule{bank("mother", 1, 500_000)}, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	got := templates(e)
	if got["insufficient_funds"] != 1 || got["split_completed"] != 0 || got["transfer_receipt"] != 0 {
		t.Fatalf("%v", got)
	}
}
