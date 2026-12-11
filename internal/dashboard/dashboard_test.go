package dashboard_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"paysplit/internal/dashboard"
	"paysplit/internal/history"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/profile"
	"paysplit/internal/salaryacct"
)

type profiles struct {
	p     profile.Profile
	found bool
	err   error
}

func (f profiles) Get(context.Context, identity.Principal) (profile.Profile, bool, error) {
	return f.p, f.found, f.err
}

type salary struct {
	a   salaryacct.Account
	err error
}

func (f salary) Get(context.Context, identity.Principal) (salaryacct.Account, error) {
	return f.a, f.err
}

type balances struct {
	salary, wallets int64
	err             error
	user            string
}

func (b *balances) SalaryBalance(_ context.Context, u string) (int64, error) {
	b.user = u
	return b.salary, b.err
}
func (b *balances) WalletTotal(context.Context, string) (int64, error) { return b.wallets, b.err }

type recent struct {
	credits []history.Credit
	err     error
	limit   int
}

func (r *recent) List(_ context.Context, _ identity.Principal, limit, _ int) (history.Page, error) {
	r.limit = limit
	return history.Page{Credits: r.credits}, r.err
}

type kycFake struct {
	s   kyc.Status
	err error
}

func (k kycFake) Status(context.Context, string) (kyc.Status, error) { return k.s, k.err }

type unread struct {
	n   int
	err error
}

func (u unread) CountUnread(context.Context, string) (int, error) { return u.n, u.err }

type clock struct{ t time.Time }

func (c clock) Now() time.Time { return c.t }

var (
	user = identity.Principal{UserID: "u1", EmailVerified: true}
	wat  = time.FixedZone("WAT", 3600)
	now  = time.Date(2026, 12, 11, 10, 0, 0, 0, wat)
)

func next(s kyc.Status) string { return "next:" + string(s) }

func rig() (*dashboard.Service, *balances, *recent) {
	b, r := &balances{salary: 40_000_000, wallets: 10_000_000}, &recent{}
	return &dashboard.Service{
		Profiles: profiles{p: profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: 25}, found: true},
		Salary:   salary{a: salaryacct.Account{Number: "6254727989"}}, Balances: b, Recent: r, KYC: kycFake{s: kyc.Approved},
		Unread: unread{n: 3}, NextStep: next, Clock: clock{now},
	}, b, r
}

func TestFullyOnboardedUserSeesEverythingAndNoPrompts(t *testing.T) {
	s, b, r := rig()
	v, err := s.Get(context.Background(), user)
	if err != nil {
		t.Fatal(err)
	}
	if v.SalaryBalance != 40_000_000 || v.WalletTotal != 10_000_000 || v.UnreadNotification != 3 || v.Salary == nil || v.Profile == nil {
		t.Fatalf("%+v", v)
	}
	if v.ExpectedSalaryDate == nil || v.ExpectedSalaryDate.Format("2006-01-02") != "2026-12-25" || v.SalaryAwaited {
		t.Fatalf("expected date %v awaited %v", v.ExpectedSalaryDate, v.SalaryAwaited)
	}
	if len(v.Prompts) != 0 || b.user != "u1" || r.limit != dashboard.RecentCredits {
		t.Fatalf("prompts %v user %q limit %d", v.Prompts, b.user, r.limit)
	}
}

func TestNewUserGetsPromptsInOrder(t *testing.T) {
	s, _, _ := rig()
	s.Profiles = profiles{}
	s.Salary = salary{err: salaryacct.ErrNotFound}
	s.KYC = kycFake{s: kyc.NotStarted}
	v, err := s.Get(context.Background(), user)
	if err != nil || v.Profile != nil || v.Salary != nil || v.ExpectedSalaryDate != nil {
		t.Fatalf("%+v %v", v, err)
	}
	if len(v.Prompts) != 2 || v.Prompts[0] != "add your country and phone number" || v.Prompts[1] != "next:not_started" {
		t.Fatalf("%v", v.Prompts)
	}
}

func TestApprovedWithoutSalaryAccountOrDayIsPrompted(t *testing.T) {
	s, _, _ := rig()
	s.Profiles = profiles{p: profile.Profile{Country: "NG", Phone: "+2348012345678"}, found: true}
	s.Salary = salary{err: salaryacct.ErrNotFound}
	v, _ := s.Get(context.Background(), user)
	if len(v.Prompts) != 2 || v.Prompts[0] != "create your salary account" || v.Prompts[1] != "set your expected salary day" {
		t.Fatalf("%v", v.Prompts)
	}
}

func TestSalaryAwaitedOnlyWhenTheDayPassedWithNoCreditThisMonth(t *testing.T) {
	s, _, r := rig()
	s.Profiles = profiles{p: profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: 5}, found: true}
	v, _ := s.Get(context.Background(), user)
	if !v.SalaryAwaited {
		t.Fatal("day 5 passed with no credit: salary is awaited")
	}
	r.credits = []history.Credit{{ID: "c", SettledAt: time.Date(2026, 12, 6, 9, 0, 0, 0, wat), Status: "successful"}}
	if v, _ = s.Get(context.Background(), user); v.SalaryAwaited {
		t.Fatal("a credit this month means not awaited")
	}
	r.credits = []history.Credit{{ID: "c", SettledAt: time.Date(2026, 11, 28, 9, 0, 0, 0, wat), Status: "successful"}}
	if v, _ = s.Get(context.Background(), user); !v.SalaryAwaited {
		t.Fatal("last month's credit does not count")
	}
	s.Profiles = profiles{p: profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: 11}, found: true}
	if v, _ = s.Get(context.Background(), user); v.SalaryAwaited {
		t.Fatal("on the expected day itself nothing is late yet")
	}
}

func TestWaitingCreditPromptsRunNow(t *testing.T) {
	s, _, r := rig()
	r.credits = []history.Credit{{ID: "c", Status: history.NotSplit, SettledAt: now}}
	v, _ := s.Get(context.Background(), user)
	if len(v.Prompts) != 1 || v.Prompts[0] != "a salary credit is waiting to be split, use Run Now" {
		t.Fatalf("%v", v.Prompts)
	}
}

func TestErrorsAndSessionAreHandled(t *testing.T) {
	boom := errors.New("db")
	if _, err := mk(func(s *dashboard.Service) {}).Get(context.Background(), identity.Principal{}); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("anon %v", err)
	}
	cases := map[string]func(*dashboard.Service){
		"kyc":      func(s *dashboard.Service) { s.KYC = kycFake{err: boom} },
		"profile":  func(s *dashboard.Service) { s.Profiles = profiles{err: boom} },
		"salary":   func(s *dashboard.Service) { s.Salary = salary{err: boom} },
		"balances": func(s *dashboard.Service) { s.Balances = &balances{err: boom} },
		"recent":   func(s *dashboard.Service) { s.Recent = &recent{err: boom} },
		"unread":   func(s *dashboard.Service) { s.Unread = unread{err: boom} },
	}
	for name, f := range cases {
		if _, err := mk(f).Get(context.Background(), user); !errors.Is(err, boom) {
			t.Errorf("%s error swallowed: %v", name, err)
		}
	}
}

func mk(f func(*dashboard.Service)) *dashboard.Service {
	s, _, _ := rig()
	f(s)
	return s
}

func TestNextStepIsClearedOnceVerifiedAndHavingASalaryAccount(t *testing.T) {
	s, _, _ := rig() // approved, with a salary account
	v, err := s.Get(context.Background(), user)
	if err != nil || v.KYCNextStep != "" {
		t.Fatalf("next step %q err %v, want none", v.KYCNextStep, err)
	}
	s.Salary = salary{err: salaryacct.ErrNotFound}
	v, _ = s.Get(context.Background(), user)
	if v.KYCNextStep != "next:approved" {
		t.Fatalf("approved without an account must still point the way, got %q", v.KYCNextStep)
	}
	s2, _, _ := rig()
	s2.KYC = kycFake{s: kyc.InProgress}
	if v, _ := s2.Get(context.Background(), user); v.KYCNextStep != "next:in_progress" {
		t.Fatalf("unapproved user lost their next step: %q", v.KYCNextStep)
	}
}
