package split_test

import (
	"errors"
	"testing"
	"time"

	"paysplit/internal/split"
)

func TestNextExpectedDate(t *testing.T) {
	wat := time.FixedZone("WAT", 60*60) // Africa/Lagos, UTC+1, no daylight saving
	at := func(y int, m time.Month, d, hh, mm int) time.Time {
		return time.Date(y, m, d, hh, mm, 0, 0, wat)
	}
	day := func(y int, m time.Month, d int) time.Time {
		return time.Date(y, m, d, 0, 0, 0, 0, wat)
	}

	tests := []struct {
		name string
		day  int
		now  time.Time
		want time.Time
	}{
		// Ordinary days.
		{"later this month", 25, at(2026, time.December, 9, 22, 1), day(2026, time.December, 25)},
		{"already passed, next month", 5, at(2026, time.December, 9, 22, 1), day(2027, time.January, 5)},
		{"today counts as not yet passed", 9, at(2026, time.December, 9, 22, 1), day(2026, time.December, 9)},
		{"time of day is ignored: last minute of the day", 9, at(2026, time.December, 9, 23, 59), day(2026, time.December, 9)},
		{"time of day is ignored: first minute of the day", 9, at(2026, time.December, 9, 0, 0), day(2026, time.December, 9)},
		{"day 1 on the 1st", 1, at(2026, time.March, 1, 8, 0), day(2026, time.March, 1)},
		{"day 1 after the 1st", 1, at(2026, time.March, 2, 8, 0), day(2026, time.April, 1)},

		// Month-end clamping, this month.
		{"31 in February, common year", 31, at(2026, time.February, 10, 9, 0), day(2026, time.February, 28)},
		{"31 in February, leap year", 31, at(2028, time.February, 10, 9, 0), day(2028, time.February, 29)},
		{"30 in February, common year", 30, at(2026, time.February, 10, 9, 0), day(2026, time.February, 28)},
		{"29 in February, common year", 29, at(2026, time.February, 10, 9, 0), day(2026, time.February, 28)},
		{"29 in February, leap year", 29, at(2028, time.February, 10, 9, 0), day(2028, time.February, 29)},
		{"31 in April", 31, at(2026, time.April, 10, 9, 0), day(2026, time.April, 30)},
		{"31 in June", 31, at(2026, time.June, 1, 9, 0), day(2026, time.June, 30)},
		{"31 in a 31-day month", 31, at(2026, time.July, 10, 9, 0), day(2026, time.July, 31)},

		// Month-end clamping, rolling into the next month.
		{"31 from Jan 31 is today", 31, at(2026, time.January, 31, 12, 0), day(2026, time.January, 31)},
		{"31 from Feb 1 clamps to Feb 28", 31, at(2026, time.February, 1, 12, 0), day(2026, time.February, 28)},
		{"31 on Feb 28 is today (clamped)", 31, at(2026, time.February, 28, 12, 0), day(2026, time.February, 28)},
		{"31 on Mar 1 after Feb is a full 31 in March", 31, at(2026, time.March, 1, 12, 0), day(2026, time.March, 31)},
		{"30 from Jan 31 clamps into February", 30, at(2026, time.January, 31, 12, 0), day(2026, time.February, 28)},
		{"30 from Jan 31, leap year", 30, at(2028, time.January, 31, 12, 0), day(2028, time.February, 29)},
		{"31 from April 30 is today (clamped)", 31, at(2026, time.April, 30, 12, 0), day(2026, time.April, 30)},
		{"31 from May 31 is today", 31, at(2026, time.May, 31, 12, 0), day(2026, time.May, 31)},
		{"29 from Feb 28 is today (clamped)", 29, at(2026, time.February, 28, 12, 0), day(2026, time.February, 28)},
		{"29 from Mar 1, common year", 29, at(2026, time.March, 1, 12, 0), day(2026, time.March, 29)},
		{"15 from Jan 31 goes to Feb 15", 15, at(2026, time.January, 31, 12, 0), day(2026, time.February, 15)},

		// Year boundary.
		{"December rolls into January", 15, at(2026, time.December, 20, 12, 0), day(2027, time.January, 15)},
		{"31 on Dec 31 is today", 31, at(2026, time.December, 31, 12, 0), day(2026, time.December, 31)},
		{"31 from Jan 1 stays in January", 31, at(2027, time.January, 1, 12, 0), day(2027, time.January, 31)},
		{"30 from Dec 31 clamps into next January", 30, at(2026, time.December, 31, 12, 0), day(2027, time.January, 30)},
		{"leap day passed, 31 rolls to leap March", 31, at(2028, time.March, 1, 12, 0), day(2028, time.March, 31)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := split.NextExpectedDate(tc.day, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("NextExpectedDate(%d, %s) = %s, want %s", tc.day, tc.now.Format(time.RFC3339), got.Format("2006-01-02"), tc.want.Format("2006-01-02"))
			}
			if got.Location() != tc.now.Location() {
				t.Errorf("location changed: %v -> %v", tc.now.Location(), got.Location())
			}
			if h, m, s := got.Clock(); h != 0 || m != 0 || s != 0 || got.Nanosecond() != 0 {
				t.Errorf("result should be midnight, got %02d:%02d:%02d", h, m, s)
			}
		})
	}
}

// The date is read in the caller's zone: 23:30 UTC on 8 Dec is already 9 Dec in Lagos.
func TestNextExpectedDateUsesTheCallersZone(t *testing.T) {
	wat := time.FixedZone("WAT", 60*60)
	instant := time.Date(2026, time.December, 8, 23, 30, 0, 0, time.UTC)

	inUTC, err := split.NextExpectedDate(8, instant)
	if err != nil {
		t.Fatal(err)
	}
	inLagos, err := split.NextExpectedDate(8, instant.In(wat))
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, time.December, 8, 0, 0, 0, 0, time.UTC); !inUTC.Equal(want) {
		t.Errorf("UTC: got %s, want %s", inUTC, want)
	}
	// Same instant, but it is 9 Dec in Lagos, so day 8 has passed.
	if want := time.Date(2027, time.January, 8, 0, 0, 0, 0, wat); !inLagos.Equal(want) {
		t.Errorf("Lagos: got %s, want %s", inLagos, want)
	}
}

func TestNextExpectedDateRejectsBadDays(t *testing.T) {
	now := time.Date(2026, time.December, 9, 12, 0, 0, 0, time.UTC)
	for _, day := range []int{-1, 0, 32, 100} {
		got, err := split.NextExpectedDate(day, now)
		if !errors.Is(err, split.ErrInvalidDay) {
			t.Errorf("day %d: got %v, want ErrInvalidDay", day, err)
		}
		if !got.IsZero() {
			t.Errorf("day %d: got %s, want the zero time", day, got)
		}
	}
}

// Every day of every month, over several years including a leap year: the
// answer is never in the past, never more than one month away, and is always a
// real date in its month.
func TestNextExpectedDateProperties(t *testing.T) {
	loc := time.UTC
	for d := 1; d <= 31; d++ {
		for now := time.Date(2027, 12, 1, 12, 0, 0, 0, loc); now.Year() < 2030; now = now.AddDate(0, 0, 1) {
			got, err := split.NextExpectedDate(d, now)
			if err != nil {
				t.Fatalf("day %d, now %s: %v", d, now.Format("2006-01-02"), err)
			}
			today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
			if got.Before(today) {
				t.Fatalf("day %d, now %s: %s is in the past", d, today.Format("2006-01-02"), got.Format("2006-01-02"))
			}
			if got.After(today.AddDate(0, 1, 0).AddDate(0, 0, 3)) {
				t.Fatalf("day %d, now %s: %s is more than a month away", d, today.Format("2006-01-02"), got.Format("2006-01-02"))
			}
			if got.Day() > d {
				t.Fatalf("day %d, now %s: %s is after the requested day", d, today.Format("2006-01-02"), got.Format("2006-01-02"))
			}
			// Clamped only when the month is too short: day < d means month-end.
			if got.Day() < d && got.AddDate(0, 0, 1).Month() == got.Month() {
				t.Fatalf("day %d, now %s: %s was clamped but is not the last day of its month", d, today.Format("2006-01-02"), got.Format("2006-01-02"))
			}
		}
	}
}
