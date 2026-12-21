// Package runnow lets a user split a salary credit that has not been split
// yet (for example because they were not approved when it arrived, or had no
// active rules). The user first previews the plan, then confirms it for one
// named credit. The split itself is the normal split service, recorded as
// manual; its unique execution per credit is what stops a double run.
//
// A preview carries a plan hash, and a confirm must send it back. The hash
// covers the source, the amount and every planned line, so a rule that was
// edited, paused or activated between the two calls is refused instead of
// splitting differently from what the user reviewed (ErrPlanChanged).
//
// No database or HTTP code lives here.
package runnow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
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
	// ErrBalanceChanged means the salary balance is no longer the amount the
	// user reviewed. Nothing was recorded.
	ErrBalanceChanged = errors.New("salary balance changed since it was reviewed")
	// ErrPlanChanged means what confirming would do is no longer what the
	// user reviewed (a rule changed, or the hash is missing or not theirs).
	// Nothing was recorded.
	ErrPlanChanged = errors.New("split plan changed since it was reviewed")
)

// SourceCredit and SourceBalance say what a preview or an outcome splits: one
// waiting credit, or the salary balance left in the account.
const (
	SourceCredit  = "credit"
	SourceBalance = "balance"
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
	// SalaryFunds is the salary account balance and how many credits wait.
	SalaryFunds(ctx context.Context, userID string) (money.Kobo, int, error)
	// ExecuteBalance splits the salary balance if it is still expected.
	ExecuteBalance(ctx context.Context, userID string, expected money.Kobo, rules []allocation.Rule) (split.Result, error)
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
	// Source is SourceCredit or SourceBalance. For a balance run CreditID is
	// empty and Amount is the salary balance to be split.
	Source    string
	CreditID  string
	Amount    money.Kobo
	SettledAt time.Time
	Lines     []Line
	Allocated money.Kobo
	Remainder money.Kobo
	Status    string
	// PlanHash fingerprints this plan. Confirm must send it back.
	PlanHash string
}

// Outcome is what confirming recorded.
type Outcome struct {
	Source      string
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

// hashPlan fingerprints a plan: the source, the credit (empty for a balance
// run), the amount, and for every line the rule, destination, priority and
// the amounts and status the engine gave it. Names and labels are left out on
// purpose, because renaming a rule does not change what is paid. It is not a
// secret and not a signature: it only has to differ when the plan differs.
// Transfer limits are not part of it; the preview does not apply them.
func hashPlan(source, creditID string, amount money.Kobo, res allocation.Result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "runnow-plan-v1|%s|%s|%d|%d|%s", source, creditID, amount, res.Remainder, res.Status)
	for _, l := range res.Lines {
		fmt.Fprintf(&b, "\n%s|%s|%s|%d|%d|%d|%d|%s|%s", l.Rule.ID, l.Rule.DestinationType, l.Rule.DestinationID,
			l.Rule.Priority, l.Requested, l.Allocated, l.Available, l.Status, l.Reason)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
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
	source := SourceCredit
	if errors.Is(err, ErrNothingToSplit) {
		// No credit is waiting: offer what is left in the salary account.
		bal, unsplit, ferr := s.Splitter.SalaryFunds(ctx, p.UserID)
		if ferr != nil {
			return Preview{}, ferr
		}
		if unsplit > 0 || bal <= 0 {
			return Preview{}, ErrNothingToSplit
		}
		c, err, source = Credit{Amount: bal}, nil, SourceBalance
	}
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
	return Preview{Source: source, CreditID: c.ID, Amount: c.Amount, SettledAt: c.SettledAt, Lines: planLines(res),
		Allocated: res.Allocated, Remainder: res.Remainder, Status: string(res.Status),
		PlanHash: hashPlan(source, c.ID, c.Amount, res)}, nil
}

// Confirm splits the named credit now. The credit must be the user's and
// still unsplit; a second confirm finds nothing (or hits the unique execution).
// plan is the hash from the preview; if the plan the current rules give is not
// that one, nothing is recorded and ErrPlanChanged is returned. The rules that
// were hashed are the rules handed to the split, so they cannot differ.
func (s *Service) Confirm(ctx context.Context, p identity.Principal, creditID, plan string) (Outcome, error) {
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
	reviewed, err := allocation.Execute(c.Amount, rules)
	if err != nil {
		return Outcome{}, err
	}
	if plan == "" || hashPlan(SourceCredit, c.ID, c.Amount, reviewed) != plan {
		return Outcome{}, ErrPlanChanged
	}
	res, err := s.Splitter.Execute(ctx, c.ID, rules, split.TriggerManual)
	if errors.Is(err, split.ErrAlreadyExecuted) {
		return Outcome{}, ErrNothingToSplit
	}
	if err != nil {
		return Outcome{}, err
	}
	out := Outcome{Source: SourceCredit, CreditID: c.ID, ExecutionID: res.ExecutionID, Status: string(res.Status), Remainder: res.Remainder}
	for _, l := range res.Lines {
		out.Lines = append(out.Lines, Line{Requested: l.Requested, Available: l.Available, Status: string(l.Status)})
	}
	if err := s.Audit.Record(ctx, p.UserID, audit.RunNowConfirmed, audit.Meta{"execution": res.ExecutionID}); err != nil && s.AuditFailed != nil {
		s.AuditFailed(audit.RunNowConfirmed, err)
	}
	return out, nil
}

// ConfirmBalance splits the money in the salary account, but only if it is
// still the amount the user reviewed in the preview. If it is not (another run,
// a new salary, a transfer coming back) nothing is recorded and the user is
// asked to review again. plan is the preview's hash, checked as in Confirm.
func (s *Service) ConfirmBalance(ctx context.Context, p identity.Principal, expected money.Kobo, plan string) (Outcome, error) {
	if err := s.Gate.RequireDisbursement(ctx, p, access.RunNow); err != nil {
		return Outcome{}, err
	}
	if expected <= 0 {
		return Outcome{}, ErrNothingToSplit
	}
	rules, err := s.Rules.ActiveRules(ctx, p.UserID)
	if err != nil {
		return Outcome{}, err
	}
	if len(rules) == 0 {
		return Outcome{}, ErrNoRules
	}
	reviewed, err := allocation.Execute(expected, rules)
	if err != nil {
		return Outcome{}, err
	}
	if plan == "" || hashPlan(SourceBalance, "", expected, reviewed) != plan {
		return Outcome{}, ErrPlanChanged
	}
	res, err := s.Splitter.ExecuteBalance(ctx, p.UserID, expected, rules)
	switch {
	case errors.Is(err, split.ErrBalanceChanged):
		return Outcome{}, ErrBalanceChanged
	case errors.Is(err, split.ErrNoBalance), errors.Is(err, split.ErrUnsplitCreditsFirst):
		return Outcome{}, ErrNothingToSplit
	case err != nil:
		return Outcome{}, err
	}
	out := Outcome{Source: SourceBalance, ExecutionID: res.ExecutionID, Status: string(res.Status), Remainder: res.Remainder}
	for _, l := range res.Lines {
		out.Lines = append(out.Lines, Line{Requested: l.Requested, Available: l.Available, Status: string(l.Status)})
	}
	if err := s.Audit.Record(ctx, p.UserID, audit.RunNowConfirmed, audit.Meta{"execution": res.ExecutionID, "source": SourceBalance}); err != nil && s.AuditFailed != nil {
		s.AuditFailed(audit.RunNowConfirmed, err)
	}
	return out, nil
}
