// Package profile holds a user's country, phone number and expected salary
// day, and works out the next expected salary date. The expected date is an
// estimate only: it never triggers a split (PRD FR-08). No SQL or HTTP here.
package profile

import (
	"context"
	"regexp"
	"strings"
	"time"

	"paysplit/internal/identity"
)

// Profile is what a user tells us about themselves. Day 0 means not set.
type Profile struct {
	Country           string // ISO 3166 alpha-2, upper case
	Phone             string // E.164, for example +2348012345678
	ExpectedSalaryDay int
}

// Store keeps one profile per user. Get returns found=false before the first save.
type Store interface {
	Get(ctx context.Context, userID string) (p Profile, found bool, err error)
	Save(ctx context.Context, userID string, p Profile) error
}

type Service struct{ Store Store }

var (
	e164      = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	ngLocal   = regexp.MustCompile(`^0([789][01][0-9]{8})$`)
	ngIntl    = regexp.MustCompile(`^\+234([789][01][0-9]{8})$`)
	countryRe = regexp.MustCompile(`^[A-Z]{2}$`)
)

// Normalize validates the input and returns the profile to store.
func Normalize(country, phone string, day int) (Profile, error) {
	bad := map[string]string{}
	c := strings.ToUpper(strings.TrimSpace(country))
	if !countryRe.MatchString(c) {
		bad["country"] = "use a two-letter country code such as NG"
	}
	ph := strings.NewReplacer(" ", "", "-", "", "(", "", ")", "").Replace(strings.TrimSpace(phone))
	if c == "NG" {
		switch {
		case ngLocal.MatchString(ph):
			ph = "+234" + ngLocal.FindStringSubmatch(ph)[1]
		case ngIntl.MatchString(ph):
		default:
			bad["phone"] = "enter a Nigerian mobile number such as 08012345678 or +2348012345678"
		}
	} else if !e164.MatchString(ph) {
		bad["phone"] = "enter the number in international format, for example +14155550123"
	}
	if day < 0 || day > 31 {
		bad["expected_salary_day"] = "use a day of the month from 1 to 31"
	}
	if len(bad) > 0 {
		return Profile{}, &identity.ValidationError{Fields: bad}
	}
	return Profile{Country: c, Phone: ph, ExpectedSalaryDay: day}, nil
}

func (s *Service) Get(ctx context.Context, p identity.Principal) (Profile, bool, error) {
	if p.UserID == "" {
		return Profile{}, false, identity.ErrUnauthenticated
	}
	return s.Store.Get(ctx, p.UserID)
}

// Save replaces the user's profile. Day 0 clears the expected salary day.
func (s *Service) Save(ctx context.Context, p identity.Principal, country, phone string, day int) (Profile, error) {
	if p.UserID == "" {
		return Profile{}, identity.ErrUnauthenticated
	}
	if !p.EmailVerified {
		return Profile{}, identity.ErrEmailNotVerified
	}
	pr, err := Normalize(country, phone, day)
	if err != nil {
		return Profile{}, err
	}
	if err := s.Store.Save(ctx, p.UserID, pr); err != nil {
		return Profile{}, err
	}
	return pr, nil
}

// wat is West Africa Time. Nigeria has no daylight saving, so a fixed zone is exact.
var wat = time.FixedZone("WAT", 3600)

// NextExpected returns the next expected salary date (a calendar date in WAT):
// this month's date if it is today or later, otherwise next month's. A day
// that does not exist in a month becomes that month's last day.
func NextExpected(day int, now time.Time) (time.Time, bool) {
	if day < 1 || day > 31 {
		return time.Time{}, false
	}
	n := now.In(wat)
	today := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, wat)
	d := dayIn(n.Year(), n.Month(), day)
	if d.Before(today) {
		d = dayIn(n.Year(), n.Month()+1, day)
	}
	return d, true
}

// ThisMonthExpected is this month's expected date, past or not.
func ThisMonthExpected(day int, now time.Time) (time.Time, bool) {
	if day < 1 || day > 31 {
		return time.Time{}, false
	}
	n := now.In(wat)
	return dayIn(n.Year(), n.Month(), day), true
}

func dayIn(year int, month time.Month, day int) time.Time {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, wat).Day()
	if day > last {
		day = last
	}
	return time.Date(year, month, day, 0, 0, 0, 0, wat)
}
