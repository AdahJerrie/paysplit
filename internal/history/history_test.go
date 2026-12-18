package history_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"paysplit/internal/history"
	"paysplit/internal/identity"
)

type store struct {
	credits  []history.CreditRow
	lines    []history.LineRow
	err      error
	gotUser  string
	gotLimit int
	gotOff   int
	gotIDs   []string
	lineCall int
	lineUser string
}

func (s *store) ListCredits(_ context.Context, userID string, limit, offset int) ([]history.CreditRow, error) {
	s.gotUser, s.gotLimit, s.gotOff = userID, limit, offset
	if s.err != nil {
		return nil, s.err
	}
	// Behave like the database: honour limit and offset.
	rows := s.credits
	if offset >= len(rows) {
		return nil, nil
	}
	rows = rows[offset:]
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

func (s *store) ListLines(_ context.Context, userID string, ids []string) ([]history.LineRow, error) {
	s.lineCall++
	s.lineUser = userID
	s.gotIDs = ids
	return s.lines, s.err
}

var (
	user = identity.Principal{UserID: "u1", EmailVerified: true}
	t0   = time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
)

func line(exec, rule, dtype, dest string, prio int, req int64, status string) history.LineRow {
	return history.LineRow{ExecutionID: exec, RuleName: rule, DestinationType: dtype, DestinationName: dest, Priority: prio,
		RequestedKobo: req, AvailableKobo: 99_999_999, Status: status}
}

func TestSummarizeCountsOnlyLinesThatHoldMoney(t *testing.T) {
	const credit = 50_000_000 // ₦500,000
	tests := []struct {
		name          string
		lines         []history.Line
		alloc, remain int64
	}{
		{"no lines", nil, 0, credit},
		{"successful and pending hold money", []history.Line{
			{RequestedKobo: 10_000_000, Status: history.LineSuccessful}, {RequestedKobo: 10_000_000, Status: history.LinePending}}, 20_000_000, 30_000_000},
		{"failed gave it back", []history.Line{{RequestedKobo: 10_000_000, Status: history.LineFailed}}, 0, credit},
		{"reversed gave it back", []history.Line{{RequestedKobo: 10_000_000, Status: history.LineReversed}}, 0, credit},
		{"skipped never took it", []history.Line{{RequestedKobo: 90_000_000, Status: history.LineSkipped}}, 0, credit},
		{"everything allocated", []history.Line{{RequestedKobo: credit, Status: history.LineSuccessful}}, credit, 0},
		{"mixed", []history.Line{
			{RequestedKobo: 10_000_000, Status: history.LineSuccessful}, {RequestedKobo: 5_000_000, Status: history.LineFailed},
			{RequestedKobo: 90_000_000, Status: history.LineSkipped}}, 10_000_000, 40_000_000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, r := history.Summarize(credit, tc.lines)
			if a != tc.alloc || r != tc.remain || a+r != credit {
				t.Fatalf("allocated %d remainder %d", a, r)
			}
		})
	}
}

func TestListGroupsLinesUnderTheirOwnCreditAndSummarises(t *testing.T) {
	s := &store{
		credits: []history.CreditRow{
			{ID: "c2", AmountKobo: 50_000_000, SettledAt: t0, ExecutionID: "e2", Status: "partially_completed", Source: "automatic"},
			{ID: "c1", AmountKobo: 20_000_000, SettledAt: t0.Add(-time.Hour), ExecutionID: "e1", Status: "successful", Source: "automatic"},
		},
		lines: []history.LineRow{
			line("e2", "Mum", "beneficiary", "Mum", 1, 10_000_000, history.LinePending),
			line("e2", "Rent pot", "wallet", "Rent", 2, 10_000_000, history.LineSuccessful),
			line("e2", "Big", "wallet", "Rent", 3, 99_000_000, history.LineSkipped),
			line("e1", "Rent pot", "wallet", "Rent", 1, 4_000_000, history.LineSuccessful),
		},
	}
	pg, err := (&history.Service{Store: s}).List(context.Background(), user, 20, 0)
	if err != nil || len(pg.Credits) != 2 || pg.HasMore {
		t.Fatalf("%+v %v", pg, err)
	}
	c2, c1 := pg.Credits[0], pg.Credits[1]
	if c2.ID != "c2" || len(c2.Lines) != 3 || c2.AllocatedKobo != 20_000_000 || c2.RemainderKobo != 30_000_000 || c2.Status != "partially_completed" {
		t.Fatalf("c2 %+v", c2)
	}
	if c2.Lines[0].Rule != "Mum" || c2.Lines[0].Destination != "Mum" || c2.Lines[0].Status != history.LinePending {
		t.Fatalf("lines keep their order and names: %+v", c2.Lines)
	}
	if c1.ID != "c1" || len(c1.Lines) != 1 || c1.AllocatedKobo != 4_000_000 || c1.RemainderKobo != 16_000_000 {
		t.Fatalf("c1 %+v", c1)
	}
	if s.gotUser != "u1" || s.lineUser != "u1" || len(s.gotIDs) != 2 || s.lineCall != 1 {
		t.Fatalf("user %q ids %v line calls %d", s.gotUser, s.gotIDs, s.lineCall)
	}
}

func TestACreditWithoutAnExecutionIsAwaitingSplitAndTouchesNoLines(t *testing.T) {
	s := &store{credits: []history.CreditRow{{ID: "c1", AmountKobo: 7_000_000, SettledAt: t0}}}
	pg, err := (&history.Service{Store: s}).List(context.Background(), user, 20, 0)
	if err != nil || len(pg.Credits) != 1 {
		t.Fatalf("%+v %v", pg, err)
	}
	c := pg.Credits[0]
	if c.Status != history.NotSplit || c.AllocatedKobo != 0 || c.RemainderKobo != 7_000_000 || c.Lines == nil || len(c.Lines) != 0 {
		t.Fatalf("%+v", c)
	}
	if s.lineCall != 0 {
		t.Fatal("lines were queried with no execution")
	}
}

func TestPaginationAsksForOneExtraRowToKnowIfThereIsMore(t *testing.T) {
	var rows []history.CreditRow
	for i := 0; i < 5; i++ {
		rows = append(rows, history.CreditRow{ID: string(rune('a' + i)), AmountKobo: 1, SettledAt: t0})
	}
	s := &store{credits: rows}
	svc := &history.Service{Store: s}

	pg, _ := svc.List(context.Background(), user, 2, 0)
	if len(pg.Credits) != 2 || !pg.HasMore || s.gotLimit != 3 || pg.Limit != 2 || pg.Offset != 0 {
		t.Fatalf("first page %+v asked limit %d", pg, s.gotLimit)
	}
	pg, _ = svc.List(context.Background(), user, 2, 4)
	if len(pg.Credits) != 1 || pg.HasMore || pg.Credits[0].ID != "e" {
		t.Fatalf("last page %+v", pg)
	}
	pg, _ = svc.List(context.Background(), user, 2, 10)
	if pg.Credits == nil || len(pg.Credits) != 0 || pg.HasMore {
		t.Fatalf("past the end %+v", pg)
	}
}

func TestListNeedsASessionAndPassesStoreErrorsOn(t *testing.T) {
	svc := &history.Service{Store: &store{}}
	if _, err := svc.List(context.Background(), identity.Principal{}, 20, 0); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("anonymous got %v", err)
	}
	boom := errors.New("db down")
	if _, err := (&history.Service{Store: &store{err: boom}}).List(context.Background(), user, 20, 0); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	s := &store{credits: []history.CreditRow{{ID: "c", AmountKobo: 1, SettledAt: t0, ExecutionID: "e", Status: "successful"}}}
	s.err = nil
	bad := &linesFail{store: s}
	if _, err := (&history.Service{Store: bad}).List(context.Background(), user, 20, 0); err == nil {
		t.Fatalf("a line error was swallowed: %v", err)
	}
}

type linesFail struct{ *store }

func (l *linesFail) ListLines(context.Context, string, []string) ([]history.LineRow, error) {
	return nil, errors.New("db down")
}

func TestSkippedLinesCarryTheirReasonAndOldOnesAreFundsShortfalls(t *testing.T) {
	limit := line("e1", "Big", "beneficiary", "Mum", 1, 99_000_000, history.LineSkipped)
	limit.SkipReason = "transfer_limit"
	old := line("e1", "Old", "wallet", "Rent", 2, 1_000_000, history.LineSkipped) // saved before the reason existed
	ok := line("e1", "Ok", "wallet", "Rent", 3, 1_000_000, history.LineSuccessful)
	ok.SkipReason = "transfer_limit" // never on a line that was not skipped
	s := &store{
		credits: []history.CreditRow{{ID: "c1", AmountKobo: 200_000_000, SettledAt: t0, ExecutionID: "e1", Status: "partially_completed", Source: "automatic"}},
		lines:   []history.LineRow{limit, old, ok},
	}
	pg, err := (&history.Service{Store: s}).List(context.Background(), user, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{pg.Credits[0].Lines[0].SkipReason, pg.Credits[0].Lines[1].SkipReason, pg.Credits[0].Lines[2].SkipReason}
	if got[0] != "transfer_limit" || got[1] != "insufficient_funds" || got[2] != "" {
		t.Fatalf("reasons = %q", got)
	}
}
