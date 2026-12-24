// Package digest queues the emails that are sent on a calendar rather than
// because something happened: the monthly summary and the reminder before the
// expected salary date. It decides who and when; it knows no SQL and sends
// nothing itself. Every email has a key made of the user and the period, so
// running it twice, or from two servers, queues each email once. Whether a
// user gets an email is decided when it is sent, from their preferences.
package digest

import (
	"context"
	"fmt"
	"time"

	"paysplit/internal/email"
)

// wat is West Africa Time. Nigeria has no daylight saving, so a fixed zone is exact.
var wat = time.FixedZone("WAT", 3600)

// pageSize is how many users one query returns.
const pageSize = 500

// Summary is one user's month.
type Summary struct {
	UserID       string
	ReceivedKobo int64
	Credits      int
	MovedKobo    int64
}

// Store finds who to write to and queues the email.
type Store interface {
	// MonthlySummaries returns users paid in [from, to), ordered by user id,
	// after the given id.
	MonthlySummaries(ctx context.Context, from, to time.Time, afterID string, limit int) ([]Summary, error)
	// ReminderUsers returns approved users expecting salary on that day of the
	// month, ordered by user id, after the given id. lastDay is true when the
	// day is the last of its month, so shorter months catch day 29 to 31.
	ReminderUsers(ctx context.Context, day int, lastDay bool, afterID string, limit int) ([]string, error)
	// Enqueue queues the email once per key.
	Enqueue(ctx context.Context, key string, j email.Job) error
}

// Service queues the periodic emails.
type Service struct {
	Store Store
	Now   func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// QueueMonthlySummaries queues last month's summary for every user who was
// paid in it, and returns how many it queued. It does nothing before 08:00 WAT
// on the 1st or after the 3rd, so a summary always covers a finished month.
// Called again, it queues nothing new.
func (s *Service) QueueMonthlySummaries(ctx context.Context) (int, error) {
	n := s.now().In(wat)
	thisMonth := time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, wat)
	prev := thisMonth.AddDate(0, -1, 0)
	// From 08:00 on the 1st, with two more days to catch up if the server was
	// down; the keys make every pass after the first a no-op.
	if n.Day() > 3 || (n.Day() == 1 && n.Hour() < 8) {
		return 0, nil
	}
	label := prev.Format("2006-01")
	queued, after := 0, ""
	for {
		rows, err := s.Store.MonthlySummaries(ctx, prev, thisMonth, after, pageSize)
		if err != nil {
			return queued, err
		}
		for _, r := range rows {
			err := s.Store.Enqueue(ctx, "email:monthly_summary:"+r.UserID+":"+label, email.Job{
				Template: "monthly_summary", UserID: r.UserID, Data: map[string]any{
					"month": label, "received_kobo": r.ReceivedKobo, "moved_kobo": r.MovedKobo, "credits": r.Credits,
				}})
			if err != nil {
				return queued, fmt.Errorf("queue summary: %w", err)
			}
			queued++
		}
		if len(rows) < pageSize {
			return queued, nil
		}
		after = rows[len(rows)-1].UserID
	}
}

// QueueReminders queues the reminder, from 08:00 WAT, for every approved user
// whose expected salary date is tomorrow, and returns how many it queued. A day
// a month does not have counts as that month's last day, as the profile does.
func (s *Service) QueueReminders(ctx context.Context) (int, error) {
	n := s.now().In(wat)
	if n.Hour() < 8 {
		return 0, nil
	}
	tomorrow := time.Date(n.Year(), n.Month(), n.Day()+1, 0, 0, 0, 0, wat)
	lastDay := tomorrow.AddDate(0, 0, 1).Day() == 1
	date := tomorrow.Format("2006-01-02")
	queued, after := 0, ""
	for {
		ids, err := s.Store.ReminderUsers(ctx, tomorrow.Day(), lastDay, after, pageSize)
		if err != nil {
			return queued, err
		}
		for _, id := range ids {
			if err := s.Store.Enqueue(ctx, "email:split_reminder:"+id+":"+date, email.Job{
				Template: "split_reminder", UserID: id, Data: map[string]any{"date": date},
			}); err != nil {
				return queued, fmt.Errorf("queue reminder: %w", err)
			}
			queued++
		}
		if len(ids) < pageSize {
			return queued, nil
		}
		after = ids[len(ids)-1]
	}
}

// Run queues both kinds once an hour until ctx ends. Each pass is cheap when
// there is nothing to do: the summary only looks in the first days of a month, and both are
// no-ops before 08:00. onError hears every failure and the loop carries on.
func (s *Service) Run(ctx context.Context, every time.Duration, onError func(error)) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if _, err := s.QueueMonthlySummaries(ctx); err != nil && onError != nil {
			onError(err)
		}
		if _, err := s.QueueReminders(ctx); err != nil && onError != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
