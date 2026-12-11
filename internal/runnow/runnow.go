// Package runnow lets a user split a salary credit that has not been split
// yet (for example because they were not approved when it arrived, or had no
// active rules). The user first previews the plan, then confirms it for one
// named credit. The split itself is the normal split service, recorded as
// manual; its unique execution per credit is what stops a double run.
//
// No database or HTTP code lives here.
package runnow

import (
	"context"
	"errors"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/audit"
	"paysplit/internal/identity"
	"paysplit/internal/money"
	"paysplit/internal/split"
)

var (
	// ErrNothingToSplit means the user has no credit waiting to be split (or
	// the named one is not theirs, or was split meanwhile).
	ErrNothingToSplit = errors.New("no salary credit is waiting to be split")
	// ErrNoRules means the user has no active rules. Nothing is recorded, so
	// the credit's one execution is not used up.
	ErrNoRules = errors.New("no active split rules")
)

// Credit is a settled credit with no execution yet.
type Credit struct {
	ID        string
	Amount    money.Kobo
	SettledAt time.Time
}

type Gate interface {
	RequireDisbursement(ctx context.Context, p identity.Principal, a access.Action) error
}

// Credits lists a user's credits that have no execution, oldest first.
type Credits interface {
	Unsplit(ctx context.Context, userID string) ([]Credit, error)
}

type Rules interface {
	ActiveRules(ctx context.Context, userID string) ([]allocation.Rule, error)
}

type Splitter interface {
	Execute(ctx context.Context, creditID string, rules []allocation.Rule, t split.Trigger) (split.Result, error)
}

// Line is one rule's planned outcome.
type Line struct {
	Rule            string
	DestinationType string
	Destination     string
	Priority        int
	Requested       money.Kobo
	Available       money.Kobo
	Status          string
}

// Preview is what confirming would do. Nothing is recorded.
type Preview struct {
	CreditID  string
	Amount    money.Kobo
	SettledAt time.Time
	Lines     []Line
	Allocated money.Kobo
	Remainder money.Kobo
	Status    string
}

// Outcome is what confirming recorded.
type Outcome struct {
	CreditID    string
	ExecutionID string
	Status      string
	Remainder   money.Kobo
	Lines       []Line
}

type Service struct {
	Gate        Gate
	Credits     Credits
	Rules       Rules
	Splitter    Splitter
	Audit       audit.Recorder
	AuditFailed func(audit.Action, error)
}

func (s *Service) oldest(ctx context.Context, p identity.Principal, id string) (Credit, error) {
	cs, err := s.Credits.Unsplit(ctx, p.UserID)
	if err != nil {
		return Credit{}, err
	}
	for _, c := range cs {
		if id == "" || c.ID == id {
			return c, nil
		}
	}
	return Credit{}, ErrNothingToSplit
}

func planLines(res allocation.Result) []Line {
	out := make([]Line, 0, len(res.Lines))
	for _, l := range res.Lines {
		st := "allocated"
		if l.Status != allocation.LineAllocated {
			st = string(l.Status)
		}
		out = append(out, Line{Rule: l.Rule.Name, DestinationType: string(l.Rule.DestinationType), Destination: l.Rule.DestinationLabel,
			Priority: l.Rule.Priority, Requested: l.Requested, Available: l.Available, Status: st})
	}
	return out
}

// Preview shows what the oldest waiting credit would be split into.
func (s *Service) Preview(ctx context.Context, p identity.Principal) (Preview, error) {
	if err := s.Gate.RequireDisbursement(ctx, p, access.RunNow); err != nil {
		return Preview{}, err
	}
	c, err := s.oldest(ctx, p, "")
	if err != nil {
		return Preview{}, err
	}
	rules, err := s.Rules.ActiveRules(ctx, p.UserID)
	if err != nil {
		return Preview{}, err
	}
	if len(rules) == 0 {
		return Preview{}, ErrNoRules
	}
	res, err := allocation.Execute(c.Amount, rules)
	if err != nil {
		return Preview{}, err
	}
	return Preview{CreditID: c.ID, Amount: c.Amount, SettledAt: c.SettledAt, Lines: planLines(res),
		Allocated: res.Allocated, Remainder: res.Remainder, Status: string(res.Status)}, nil
}

// Confirm splits the named credit now. The credit must be the user's and
// still unsplit; a second confirm finds nothing (or hits the unique execution).
func (s *Service) Confirm(ctx context.Context, p identity.Principal, creditID string) (Outcome, error) {
	if err := s.Gate.RequireDisbursement(ctx, p, access.RunNow); err != nil {
		return Outcome{}, err
	}
	if creditID == "" {
		return Outcome{}, ErrNothingToSplit
	}
	c, err := s.oldest(ctx, p, creditID)
	if err != nil {
		return Outcome{}, err
	}
	rules, err := s.Rules.ActiveRules(ctx, p.UserID)
	if err != nil {
		return Outcome{}, err
	}
	if len(rules) == 0 {
		return Outcome{}, ErrNoRules
	}
	res, err := s.Splitter.Execute(ctx, c.ID, rules, split.TriggerManual)
	if errors.Is(err, split.ErrAlreadyExecuted) {
		return Outcome{}, ErrNothingToSplit
	}
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{CreditID: c.ID, ExecutionID: res.ExecutionID, Status: string(res.Status), Remainder: res.Remainder}
	for _, l := range res.Lines {
		out.Lines = append(out.Lines, Line{Requested: l.Requested, Available: l.Available, Status: string(l.Status)})
	}
	if err := s.Audit.Record(ctx, p.UserID, audit.RunNowConfirmed, audit.Meta{"execution": res.ExecutionID}); err != nil && s.AuditFailed != nil {
		s.AuditFailed(audit.RunNowConfirmed, err)
	}
	return out, nil
}
