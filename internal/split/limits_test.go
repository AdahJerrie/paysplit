package split_test

import (
	"context"
	"strings"
	"testing"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/split"
)

func TestALineOverTheTransferLimitIsSkippedAndTheUserToldWhy(t *testing.T) {
	e := newEnv(t, 600_000)
	e.svc.WithLimits(100_000*naira, 0)
	rules := []allocation.Rule{wallet("savings", 1, "savings", 200_000), bank("big", 2, 150_000), bank("small", 3, 80_000)}
	res, err := e.svc.Execute(context.Background(), "credit-1", rules, split.TriggerAutomatic)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]split.LineStatus{"savings": split.LineSuccessful, "big": split.LineSkippedInsufficientFunds, "small": split.LinePending} {
		if got := lineByRule(t, res, id).Status; got != want {
			t.Errorf("%s = %s, want %s", id, got, want)
		}
	}
	if l := lineByRule(t, res, "big"); l.Requested != 150_000*naira || l.Available != 100_000*naira {
		t.Fatalf("a limit skip records what was asked and the room left: %+v", l)
	}
	e.conserved(t, 600_000*naira)

	var note *split.Notification
	for i, n := range e.db.Notes {
		if n.Kind == split.NotifyInsufficientFunds {
			note = &e.db.Notes[i]
		}
	}
	if note == nil || note.Title != "Rule skipped: transfer limit" || !strings.Contains(note.Body, "transfer limit") || strings.Contains(note.Body, "insufficient") {
		t.Fatalf("the user must be told it was the limit, not the balance: %+v", note)
	}
	var mail string
	for _, m := range e.db.Outbox {
		if m.Topic == split.TopicEmail && strings.Contains(string(m.Payload), "insufficient_funds") {
			mail = string(m.Payload)
		}
	}
	if !strings.Contains(mail, `"reason":"transfer_limit"`) {
		t.Fatalf("the email job must carry the reason: %s", mail)
	}
}

func TestTheDailyLimitCountsTransfersOfEarlierCredits(t *testing.T) {
	e := newEnv(t, 600_000)
	e.svc.WithLimits(0, 250_000*naira)
	ctx := context.Background()
	if _, err := e.svc.Execute(ctx, "credit-1", []allocation.Rule{bank("a", 1, 200_000)}, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	// A second salary lands the same day.
	e.db.Credits["credit-2"] = split.Credit{ID: "credit-2", UserID: "user-1", Amount: 600_000 * naira}
	pay, err := ledger.PayIn("psp", "salary-1", 600_000*naira)
	if err != nil {
		t.Fatal(err)
	}
	e.db.Journals["payin:credit-2"] = pay
	res, err := e.svc.Execute(ctx, "credit-2", []allocation.Rule{bank("b", 1, 100_000), bank("c", 2, 50_000)}, split.TriggerAutomatic)
	if err != nil {
		t.Fatal(err)
	}
	if got := lineByRule(t, res, "b"); got.Status != split.LineSkippedInsufficientFunds || got.Available != 50_000*naira {
		t.Fatalf("₦200k already went out, so only ₦50k of room is left: %+v", got)
	}
	if got := lineByRule(t, res, "c").Status; got != split.LinePending {
		t.Fatalf("a smaller rule that fits still runs: %s", got)
	}
}

func TestAFailedTransferGivesItsRoomBack(t *testing.T) {
	e := newEnv(t, 600_000)
	e.svc.WithLimits(0, 250_000*naira)
	ctx := context.Background()
	if _, err := e.svc.Execute(ctx, "credit-1", []allocation.Rule{bank("a", 1, 200_000)}, split.TriggerAutomatic); err != nil {
		t.Fatal(err)
	}
	for i := range e.db.Lines { // the provider failed it
		e.db.Lines[i].Status = split.LineFailed
	}
	e.db.Credits["credit-2"] = split.Credit{ID: "credit-2", UserID: "user-1", Amount: 600_000 * naira}
	pay, _ := ledger.PayIn("psp", "salary-1", 600_000*naira)
	e.db.Journals["payin:credit-2"] = pay
	res, err := e.svc.Execute(ctx, "credit-2", []allocation.Rule{bank("b", 1, 200_000)}, split.TriggerAutomatic)
	if err != nil {
		t.Fatal(err)
	}
	if got := lineByRule(t, res, "b").Status; got != split.LinePending {
		t.Fatalf("money that came back no longer counts against the limit: %s", got)
	}
}

func TestWithoutLimitsNothingIsSkippedForSize(t *testing.T) {
	e := newEnv(t, 600_000)
	res, err := e.svc.Execute(context.Background(), "credit-1", []allocation.Rule{bank("a", 1, 599_000)}, split.TriggerAutomatic)
	if err != nil || lineByRule(t, res, "a").Status != split.LinePending {
		t.Fatalf("%+v %v", res, err)
	}
	_ = money.Kobo(0)
}
