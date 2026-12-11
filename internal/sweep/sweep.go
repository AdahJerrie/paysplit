// Package sweep splits salary credits that were left waiting.
//
// A credit arrives by webhook and is split at once when the user is approved
// and has active rules. If either is missing at that moment the credit is
// recorded and left unsplit (FR-06: saved rules do not run without
// verification). Once the user is approved and has rules, nothing else would
// pick that credit up except Run Now. The sweep does: it runs the same
// automatic split the webhook would have, for credits that are old enough not
// to be mid-delivery and recent enough that the user still expects them.
//
// It adds no new way to move money. Each split goes through split.Service, and
// the one-execution-per-credit rule is the lock shared with the webhook and
// Run Now, so racing either is safe: the loser gets ErrAlreadyExecuted.
package sweep

import (
	"context"
	"errors"
	"fmt"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/split"
)

const (
	DefaultMinAge = 2 * time.Minute
	DefaultMaxAge = 14 * 24 * time.Hour
	DefaultBatch  = 100
)

// Candidate is a credit with no execution whose owner looks ready.
type Candidate struct {
	CreditID  string
	UserID    string
	SettledAt time.Time
}

// Store lists unsplit credits settled in [notBefore, notAfter], oldest first.
type Store interface {
	Unsplit(ctx context.Context, notBefore, notAfter time.Time, limit int) ([]Candidate, error)
}

type Rules interface {
	ActiveRules(ctx context.Context, userID string) ([]allocation.Rule, error)
}

// Eligibility is kyc.Tracker. Any error means "not eligible".
type Eligibility interface {
	CanDisburse(ctx context.Context, userID string) (bool, error)
}

type Splitter interface {
	Execute(ctx context.Context, creditID string, rules []allocation.Rule, trigger split.Trigger) (split.Result, error)
}

type Clock interface{ Now() time.Time }

// Report says what one sweep did.
type Report struct {
	Examined     int
	Split        int
	NotEligible  int
	NoRules      int
	AlreadySplit int
	Failed       int
}

type Sweeper struct {
	Store       Store
	Rules       Rules
	Eligibility Eligibility
	Splitter    Splitter
	Clock       Clock
	MinAge      time.Duration // zero means DefaultMinAge
	MaxAge      time.Duration // zero means DefaultMaxAge
	Batch       int           // zero means DefaultBatch
	OnSweep     func(Report, error)
}

type decision struct {
	rules    []allocation.Rule
	eligible bool
	err      error
}

// Sweep splits what it can. A failure on one credit never stops the others;
// the failures are returned joined, with the report.
func (s *Sweeper) Sweep(ctx context.Context) (Report, error) {
	minAge, maxAge, batch := s.MinAge, s.MaxAge, s.Batch
	if minAge == 0 {
		minAge = DefaultMinAge
	}
	if maxAge == 0 {
		maxAge = DefaultMaxAge
	}
	if batch == 0 {
		batch = DefaultBatch
	}
	now := s.Clock.Now()
	cands, err := s.Store.Unsplit(ctx, now.Add(-maxAge), now.Add(-minAge), batch)
	if err != nil {
		return Report{}, fmt.Errorf("list unsplit credits: %w", err)
	}

	var rep Report
	var errs []error
	users := map[string]decision{} // asked once per user per sweep
	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			return rep, errors.Join(append(errs, err)...)
		}
		rep.Examined++
		d, ok := users[c.UserID]
		if !ok {
			d = s.decide(ctx, c.UserID)
			users[c.UserID] = d
		}
		switch {
		case d.err != nil:
			rep.Failed++
			errs = append(errs, fmt.Errorf("credit %s: %w", c.CreditID, d.err))
			continue
		case !d.eligible:
			rep.NotEligible++
			continue
		case len(d.rules) == 0:
			rep.NoRules++
			continue
		}
		_, err := s.Splitter.Execute(ctx, c.CreditID, d.rules, split.TriggerAutomatic)
		switch {
		case errors.Is(err, split.ErrAlreadyExecuted):
			rep.AlreadySplit++
		case err != nil:
			rep.Failed++
			errs = append(errs, fmt.Errorf("credit %s: %w", c.CreditID, err))
		default:
			rep.Split++
		}
	}
	return rep, errors.Join(errs...)
}

// decide fails closed: an unreadable status or rule list is an error, never
// permission.
func (s *Sweeper) decide(ctx context.Context, userID string) decision {
	ok, err := s.Eligibility.CanDisburse(ctx, userID)
	if err != nil {
		return decision{err: fmt.Errorf("check eligibility: %w", err)}
	}
	if !ok {
		return decision{}
	}
	rules, err := s.Rules.ActiveRules(ctx, userID)
	if err != nil {
		return decision{err: fmt.Errorf("load rules: %w", err)}
	}
	return decision{eligible: true, rules: rules}
}

// Run sweeps now and then every interval until ctx ends.
func (s *Sweeper) Run(ctx context.Context, interval time.Duration) error {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		rep, err := s.Sweep(ctx)
		if s.OnSweep != nil {
			s.OnSweep(rep, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}
