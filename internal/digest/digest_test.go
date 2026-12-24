package digest_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"testing"
	"time"

	"paysplit/internal/digest"
	"paysplit/internal/email"
)

var wat = time.FixedZone("WAT", 3600)

type store struct {
	sums     []digest.Summary
	users    map[int][]string // day -> users
	sumErr   error
	queued   map[string]email.Job
	enqueues int
	// what the last queries were asked
	from, to time.Time
	gotDay   int
	gotLast  bool
}

func newStore() *store { return &store{queued: map[string]email.Job{}, users: map[int][]string{}} }

func (s *store) MonthlySummaries(_ context.Context, from, to time.Time, after string, limit int) ([]digest.Summary, error) {
	s.from, s.to = from, to
	if s.sumErr != nil {
		return nil, s.sumErr
	}
	var out []digest.Summary
	for _, r := range s.sums {
		if r.UserID > after {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UserID < out[j].UserID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *store) ReminderUsers(_ context.Context, day int, last bool, after string, limit int) ([]string, error) {
	s.gotDay, s.gotLast = day, last
	var out []string
	for _, u := range s.users[day] {
		if u > after {
			out = append(out, u)
		}
	}
	sort.Strings(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *store) Enqueue(_ context.Context, key string, j email.Job) error {
	s.enqueues++
	if _, ok := s.queued[key]; !ok {
		s.queued[key] = j
	}
	return nil
}

func svc(s *store, at time.Time) *digest.Service {
	return &digest.Service{Store: s, Now: func() time.Time { return at }}
}

func TestSummariesAreQueuedForLastMonthOnTheFirstAfterEight(t *testing.T) {
	s := newStore()
	s.sums = []digest.Summary{{UserID: "u1", ReceivedKobo: 100, Credits: 1, MovedKobo: 40}, {UserID: "u2", ReceivedKobo: 5, Credits: 2}}
	n, err := svc(s, time.Date(2026, 12, 1, 8, 0, 0, 0, wat)).QueueMonthlySummaries(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	if !s.from.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, wat)) || !s.to.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, wat)) {
		t.Fatalf("window %v to %v", s.from, s.to)
	}
	j, ok := s.queued["email:monthly_summary:u1:2026-11"]
	if !ok || j.Template != "monthly_summary" || j.UserID != "u1" || j.Data["received_kobo"] != int64(100) || j.Data["moved_kobo"] != int64(40) || j.Data["month"] != "2026-11" {
		t.Fatalf("%+v", s.queued)
	}
}

func TestSummariesWaitForTheFirstAtEightAndStopAfterTheThird(t *testing.T) {
	for _, at := range []time.Time{
		time.Date(2026, 12, 1, 7, 59, 0, 0, wat), time.Date(2026, 12, 4, 9, 0, 0, 0, wat), time.Date(2026, 12, 20, 9, 0, 0, 0, wat), time.Date(2026, 11, 30, 23, 0, 0, 0, wat),
	} {
		s := newStore()
		s.sums = []digest.Summary{{UserID: "u1", ReceivedKobo: 1, Credits: 1}}
		if n, err := svc(s, at).QueueMonthlySummaries(context.Background()); err != nil || n != 0 || s.enqueues != 0 {
			t.Errorf("%v: queued %d (%v)", at, n, err)
		}
	}
	// The catch-up days still work, and January looks back at December.
	s := newStore()
	s.sums = []digest.Summary{{UserID: "u1", ReceivedKobo: 1, Credits: 1}}
	if n, _ := svc(s, time.Date(2027, 1, 3, 23, 0, 0, 0, wat)).QueueMonthlySummaries(context.Background()); n != 1 {
		t.Fatalf("catch-up day queued %d", n)
	}
	if _, ok := s.queued["email:monthly_summary:u1:2026-12"]; !ok {
		t.Fatalf("%+v", s.queued)
	}
}

func TestRunningTwiceQueuesEachSummaryOnce(t *testing.T) {
	s := newStore()
	s.sums = []digest.Summary{{UserID: "u1", ReceivedKobo: 1, Credits: 1}}
	d := svc(s, time.Date(2026, 12, 1, 9, 0, 0, 0, wat))
	for i := 0; i < 3; i++ {
		if _, err := d.QueueMonthlySummaries(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.queued) != 1 {
		t.Fatalf("%d distinct emails", len(s.queued))
	}
}

func TestEveryPageOfUsersIsReached(t *testing.T) {
	s := newStore()
	for i := 0; i < 1203; i++ {
		s.sums = append(s.sums, digest.Summary{UserID: fmt.Sprintf("u%05d", i), ReceivedKobo: 1, Credits: 1})
	}
	n, err := svc(s, time.Date(2026, 12, 1, 9, 0, 0, 0, wat)).QueueMonthlySummaries(context.Background())
	if err != nil || n != 1203 || len(s.queued) != 1203 {
		t.Fatalf("queued %d, distinct %d, %v", n, len(s.queued), err)
	}
}

func TestAStoreErrorStopsTheRunAndIsReturned(t *testing.T) {
	s := newStore()
	s.sumErr = errors.New("db down")
	if _, err := svc(s, time.Date(2026, 12, 1, 9, 0, 0, 0, wat)).QueueMonthlySummaries(context.Background()); !errors.Is(err, s.sumErr) {
		t.Fatal(err)
	}
}

func TestRemindersGoOutTheDayBefore(t *testing.T) {
	tests := []struct {
		name     string
		now      time.Time
		wantDay  int
		wantLast bool
		wantDate string
	}{
		{"ordinary day", time.Date(2026, 12, 24, 9, 0, 0, 0, wat), 25, false, "2026-12-25"},
		{"month end", time.Date(2026, 12, 30, 9, 0, 0, 0, wat), 31, true, "2026-12-31"},
		{"the day before the last of a short month", time.Date(2026, 4, 28, 9, 0, 0, 0, wat), 29, false, "2026-04-29"},
		{"last day of a 30-day month also covers 31", time.Date(2026, 4, 29, 9, 0, 0, 0, wat), 30, true, "2026-04-30"},
		{"february in a common year", time.Date(2027, 2, 27, 9, 0, 0, 0, wat), 28, true, "2027-02-28"},
		{"leap february", time.Date(2028, 2, 27, 9, 0, 0, 0, wat), 28, false, "2028-02-28"},
		{"new year", time.Date(2026, 12, 31, 9, 0, 0, 0, wat), 1, false, "2027-01-01"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore()
			s.users[tc.wantDay] = []string{"u1"}
			n, err := svc(s, tc.now).QueueReminders(context.Background())
			if err != nil || n != 1 || s.gotDay != tc.wantDay || s.gotLast != tc.wantLast {
				t.Fatalf("n=%d err=%v asked day %d last %v", n, err, s.gotDay, s.gotLast)
			}
			j := s.queued["email:split_reminder:u1:"+tc.wantDate]
			if j.Template != "split_reminder" || j.Data["date"] != tc.wantDate {
				t.Fatalf("%+v", s.queued)
			}
		})
	}
}

func TestRemindersWaitUntilEightAndAreQueuedOnce(t *testing.T) {
	s := newStore()
	s.users[25] = []string{"u1", "u2"}
	if n, _ := svc(s, time.Date(2026, 12, 24, 7, 59, 0, 0, wat)).QueueReminders(context.Background()); n != 0 {
		t.Fatalf("queued %d before 08:00", n)
	}
	d := svc(s, time.Date(2026, 12, 24, 20, 0, 0, 0, wat))
	for i := 0; i < 3; i++ {
		if _, err := d.QueueReminders(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.queued) != 2 {
		t.Fatalf("%d distinct reminders", len(s.queued))
	}
}

func TestRunStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var errs []error
	s := newStore()
	s.sumErr = errors.New("db down")
	d := svc(s, time.Date(2026, 12, 1, 9, 0, 0, 0, wat))
	go func() { d.Run(ctx, time.Hour, func(err error) { errs = append(errs, err) }); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
	if len(errs) == 0 {
		t.Fatal("the failure was not reported")
	}
}
