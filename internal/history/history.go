// Package history answers "what happened to my salary?": each credit the user
// received, how it was split, and where every line stands. It only reads. It
// has no database or HTTP code; the store is an interface.
package history

import (
	"context"
	"time"

	"paysplit/internal/identity"
)

const (
	DefaultLimit = 20
	MaxLimit     = 100
)

// Line statuses, as stored. Pending and successful lines hold money that left
// the salary account; the others gave it back (or never took it).
const (
	LinePending    = "pending"
	LineSuccessful = "successful"
	LineFailed     = "failed"
	LineSkipped    = "skipped_insufficient_funds"
	LineReversed   = "reversed"
)

// NotSplit is the status of a credit that has no execution yet.
const NotSplit = "awaiting_split"

type CreditRow struct {
	ID          string
	AmountKobo  int64
	SettledAt   time.Time
	ExecutionID string // empty when the credit has not been split
	Status      string // the execution's status
	Source      string // automatic or manual
}

type LineRow struct {
	ExecutionID     string
	RuleName        string
	DestinationType string
	DestinationName string
	Priority        int
	RequestedKobo   int64
	AvailableKobo   int64
	Status          string
	CompletedAt     *time.Time
	SkipReason      string // set on skipped lines; empty on a line saved before the reason existed
}

// Store reads history for one user. Implementations must only return that
// user's credits, and lines that belong to those credits.
type Store interface {
	// ListCredits returns the user's credits, newest first.
	ListCredits(ctx context.Context, userID string, limit, offset int) ([]CreditRow, error)
	// ListLines returns the lines of the given executions, in priority order.
	ListLines(ctx context.Context, userID string, executionIDs []string) ([]LineRow, error)
}

type Line struct {
	Rule            string
	DestinationType string
	Destination     string
	Priority        int
	RequestedKobo   int64
	AvailableKobo   int64
	Status          string
	CompletedAt     *time.Time
	// SkipReason is "insufficient_funds" or "transfer_limit" on a skipped line, and empty otherwise.
	SkipReason string
}

type Credit struct {
	ID         string
	AmountKobo int64
	SettledAt  time.Time
	Status     string // execution status, or NotSplit
	Source     string
	// AllocatedKobo is what pending and successful lines took from the salary
	// account; RemainderKobo is what is still there (the rest of the credit).
	AllocatedKobo int64
	RemainderKobo int64
	Lines         []Line
}

type Page struct {
	Credits []Credit
	Limit   int
	Offset  int
	HasMore bool
}

type Service struct{ Store Store }

// Summarize returns how much of a credit is held by lines and how much remains.
// Failed, reversed and skipped lines gave their money back, so they count for
// nothing. The two always add up to the credit.
func Summarize(amount int64, lines []Line) (allocated, remainder int64) {
	for _, l := range lines {
		if l.Status == LinePending || l.Status == LineSuccessful {
			allocated += l.RequestedKobo
		}
	}
	return allocated, amount - allocated
}

// List returns one page of the signed-in user's credits with their lines.
// limit must be 1 to MaxLimit and offset 0 or more; the HTTP layer checks that.
func (s *Service) List(ctx context.Context, p identity.Principal, limit, offset int) (Page, error) {
	if p.UserID == "" {
		return Page{}, identity.ErrUnauthenticated
	}
	rows, err := s.Store.ListCredits(ctx, p.UserID, limit+1, offset) // one extra row tells us if there is more
	if err != nil {
		return Page{}, err
	}
	page := Page{Limit: limit, Offset: offset, Credits: []Credit{}}
	if len(rows) > limit {
		page.HasMore = true
		rows = rows[:limit]
	}
	var ids []string
	for _, r := range rows {
		if r.ExecutionID != "" {
			ids = append(ids, r.ExecutionID)
		}
	}
	byExec := map[string][]Line{}
	if len(ids) > 0 {
		lines, err := s.Store.ListLines(ctx, p.UserID, ids)
		if err != nil {
			return Page{}, err
		}
		for _, l := range lines {
			byExec[l.ExecutionID] = append(byExec[l.ExecutionID], Line{
				Rule: l.RuleName, DestinationType: l.DestinationType, Destination: l.DestinationName, Priority: l.Priority,
				RequestedKobo: l.RequestedKobo, AvailableKobo: l.AvailableKobo, Status: l.Status, CompletedAt: l.CompletedAt,
				SkipReason: skipReason(l.Status, l.SkipReason),
			})
		}
	}
	for _, r := range rows {
		c := Credit{ID: r.ID, AmountKobo: r.AmountKobo, SettledAt: r.SettledAt, Status: r.Status, Source: r.Source, Lines: []Line{}}
		if r.ExecutionID == "" {
			c.Status = NotSplit
		} else if ls := byExec[r.ExecutionID]; ls != nil {
			c.Lines = ls
		}
		c.AllocatedKobo, c.RemainderKobo = Summarize(c.AmountKobo, c.Lines)
		page.Credits = append(page.Credits, c)
	}
	return page, nil
}

// skipReason names why a line was skipped. A skipped line saved before the
// reason was recorded was always a funds shortfall.
func skipReason(status, stored string) string {
	if status != LineSkipped {
		return ""
	}
	if stored == "" {
		return "insufficient_funds"
	}
	return stored
}
