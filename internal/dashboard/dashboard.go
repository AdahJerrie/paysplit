// Package dashboard assembles the one-screen summary a client needs: salary
// account, balances from the ledger, the next expected salary date, recent
// credits and what the user still has to do. It only reads; every figure comes
// from a port. No SQL or HTTP here.
package dashboard

import (
	"context"
	"errors"
	"time"

	"paysplit/internal/history"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/profile"
	"paysplit/internal/salaryacct"
)

const RecentCredits = 5

type Profiles interface {
	Get(ctx context.Context, p identity.Principal) (profile.Profile, bool, error)
}
type Salary interface {
	Get(ctx context.Context, p identity.Principal) (salaryacct.Account, error)
}
type Balances interface {
	// SalaryBalance is what is in the user's salary account, from the ledger.
	SalaryBalance(ctx context.Context, userID string) (int64, error)
	// WalletTotal is the sum of the user's wallet balances, from the ledger.
	WalletTotal(ctx context.Context, userID string) (int64, error)
}
type Recent interface {
	List(ctx context.Context, p identity.Principal, limit, offset int) (history.Page, error)
}
type KYC interface {
	Status(ctx context.Context, userID string) (kyc.Status, error)
}
type Unread interface {
	CountUnread(ctx context.Context, userID string) (int, error)
}
type Clock interface{ Now() time.Time }

type Service struct {
	Profiles Profiles
	Salary   Salary
	Balances Balances
	Recent   Recent
	KYC      KYC
	Unread   Unread
	NextStep func(kyc.Status) string
	Clock    Clock
}

// View is the dashboard. Expected dates are estimates, never confirmations.
type View struct {
	KYCStatus          kyc.Status
	KYCNextStep        string
	Profile            *profile.Profile
	Salary             *salaryacct.Account
	SalaryBalance      int64
	WalletTotal        int64
	ExpectedSalaryDate *time.Time
	SalaryAwaited      bool
	Recent             []history.Credit
	UnreadNotification int
	Prompts            []string
}

func (s *Service) Get(ctx context.Context, p identity.Principal) (View, error) {
	if p.UserID == "" {
		return View{}, identity.ErrUnauthenticated
	}
	var v View
	st, err := s.KYC.Status(ctx, p.UserID)
	if err != nil {
		return View{}, err
	}
	v.KYCStatus, v.KYCNextStep = st, s.NextStep(st)

	pr, found, err := s.Profiles.Get(ctx, p)
	if err != nil {
		return View{}, err
	}
	if found {
		v.Profile = &pr
	}

	acct, err := s.Salary.Get(ctx, p)
	switch {
	case err == nil:
		v.Salary = &acct
	case errors.Is(err, salaryacct.ErrNotFound):
	default:
		return View{}, err
	}

	if v.SalaryBalance, err = s.Balances.SalaryBalance(ctx, p.UserID); err != nil {
		return View{}, err
	}
	if v.WalletTotal, err = s.Balances.WalletTotal(ctx, p.UserID); err != nil {
		return View{}, err
	}
	pg, err := s.Recent.List(ctx, p, RecentCredits, 0)
	if err != nil {
		return View{}, err
	}
	v.Recent = pg.Credits
	if v.UnreadNotification, err = s.Unread.CountUnread(ctx, p.UserID); err != nil {
		return View{}, err
	}

	now := s.Clock.Now()
	if found {
		if d, ok := profile.NextExpected(pr.ExpectedSalaryDay, now); ok {
			v.ExpectedSalaryDate = &d
		}
		if this, ok := profile.ThisMonthExpected(pr.ExpectedSalaryDay, now); ok && now.After(this.AddDate(0, 0, 1)) {
			// The expected day has passed. Salary is still awaited unless a
			// credit settled this month.
			v.SalaryAwaited = !settledSince(pg.Credits, this.AddDate(0, 0, -this.Day()+1))
		}
	}
	if st == kyc.Approved && v.Salary != nil {
		// Nothing is left to do for verification or the account.
		v.KYCNextStep = ""
	}
	v.Prompts = prompts(v, found)
	return v, nil
}

func settledSince(cs []history.Credit, from time.Time) bool {
	for _, c := range cs {
		if !c.SettledAt.Before(from) {
			return true
		}
	}
	return false
}

func prompts(v View, hasProfile bool) []string {
	var out []string
	if !hasProfile {
		out = append(out, "add your country and phone number")
	}
	if v.KYCStatus != kyc.Approved {
		out = append(out, v.KYCNextStep)
	} else if v.Salary == nil {
		out = append(out, "create your salary account")
	}
	if hasProfile && v.ExpectedSalaryDate == nil {
		out = append(out, "set your expected salary day")
	}
	for _, c := range v.Recent {
		if c.Status == history.NotSplit {
			out = append(out, "a salary credit is waiting to be split, use Run Now")
			break
		}
	}
	return out
}
