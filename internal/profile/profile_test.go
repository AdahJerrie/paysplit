package profile_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"paysplit/internal/identity"
	"paysplit/internal/profile"
)

func TestNormalizeTable(t *testing.T) {
	tests := []struct {
		name, country, phone string
		day                  int
		want                 profile.Profile
		badField             string
	}{
		{"nigerian local number", "ng", "0801 234 5678", 25, profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: 25}, ""},
		{"nigerian international", "NG", "+2349012345678", 0, profile.Profile{Country: "NG", Phone: "+2349012345678"}, ""},
		{"nigerian with dashes", "NG", "0703-123-4567", 1, profile.Profile{Country: "NG", Phone: "+2347031234567", ExpectedSalaryDay: 1}, ""},
		{"other country e164", "GB", "+447911123456", 31, profile.Profile{Country: "GB", Phone: "+447911123456", ExpectedSalaryDay: 31}, ""},
		{"nigerian too short", "NG", "0801234567", 5, profile.Profile{}, "phone"},
		{"nigerian landline prefix", "NG", "0201234567890", 5, profile.Profile{}, "phone"},
		{"other country needs plus", "GB", "07911123456", 5, profile.Profile{}, "phone"},
		{"bad country", "NGA", "08012345678", 5, profile.Profile{}, "country"},
		{"empty country", "", "08012345678", 5, profile.Profile{}, "country"},
		{"day too high", "NG", "08012345678", 32, profile.Profile{}, "expected_salary_day"},
		{"day negative", "NG", "08012345678", -1, profile.Profile{}, "expected_salary_day"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := profile.Normalize(tc.country, tc.phone, tc.day)
			if tc.badField == "" {
				if err != nil || got != tc.want {
					t.Fatalf("%+v %v", got, err)
				}
				return
			}
			var inv *identity.ValidationError
			if !errors.As(err, &inv) || inv.Fields[tc.badField] == "" {
				t.Fatalf("want a %s error, got %v", tc.badField, err)
			}
		})
	}
}

func d(y int, m time.Month, day, hour int) time.Time {
	return time.Date(y, m, day, hour, 0, 0, 0, time.FixedZone("WAT", 3600))
}

func TestNextExpected(t *testing.T) {
	tests := []struct {
		name string
		day  int
		now  time.Time
		want time.Time
	}{
		{"later this month", 25, d(2026, 12, 11, 10), d(2026, 12, 25, 0)},
		{"today counts", 11, d(2026, 12, 11, 23), d(2026, 12, 11, 0)},
		{"already passed goes to next month", 5, d(2026, 12, 11, 10), d(2027, 1, 5, 0)},
		{"day 31 in a 30 day month", 31, d(2026, 11, 2, 10), d(2026, 11, 30, 0)},
		{"day 31 in February", 31, d(2026, 2, 1, 10), d(2026, 2, 28, 0)},
		{"day 30 in leap February", 30, d(2028, 2, 1, 10), d(2028, 2, 29, 0)},
		{"year rollover", 15, d(2026, 12, 20, 10), d(2027, 1, 15, 0)},
		{"after the clamped date goes next month", 31, d(2026, 2, 28, 12).Add(24 * time.Hour), d(2026, 3, 31, 0)},
		{"uses Lagos date not UTC", 11, time.Date(2026, 12, 10, 23, 30, 0, 0, time.UTC), d(2026, 12, 11, 0)},
		{"just after midnight in Lagos is already tomorrow", 10, time.Date(2026, 12, 10, 23, 30, 0, 0, time.UTC), d(2027, 1, 10, 0)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := profile.NextExpected(tc.day, tc.now)
			if !ok || !got.Equal(tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
	for _, day := range []int{0, 32, -3} {
		if _, ok := profile.NextExpected(day, d(2026, 12, 11, 1)); ok {
			t.Errorf("day %d should give no date", day)
		}
	}
}

type store struct {
	saved profile.Profile
	user  string
	calls int
	found bool
	err   error
}

func (s *store) Get(context.Context, string) (profile.Profile, bool, error) {
	return s.saved, s.found, s.err
}
func (s *store) Save(_ context.Context, u string, p profile.Profile) error {
	s.calls++
	s.user, s.saved, s.found = u, p, true
	return s.err
}

func TestSaveRules(t *testing.T) {
	s := &store{}
	svc := &profile.Service{Store: s}
	ctx := context.Background()
	if _, err := svc.Save(ctx, identity.Principal{}, "NG", "08012345678", 5); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("anon: %v", err)
	}
	if _, err := svc.Save(ctx, identity.Principal{UserID: "u1"}, "NG", "08012345678", 5); !errors.Is(err, identity.ErrEmailNotVerified) {
		t.Fatalf("unverified: %v", err)
	}
	if _, err := svc.Save(ctx, identity.Principal{UserID: "u1", EmailVerified: true}, "NG", "123", 5); err == nil || s.calls != 0 {
		t.Fatalf("invalid input reached the store: %v", err)
	}
	p, err := svc.Save(ctx, identity.Principal{UserID: "u1", EmailVerified: true}, "ng", "08012345678", 5)
	if err != nil || s.user != "u1" || p.Phone != "+2348012345678" {
		t.Fatalf("%+v %v %q", p, err, s.user)
	}
	if _, _, err := svc.Get(ctx, identity.Principal{}); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("get anon: %v", err)
	}
}
