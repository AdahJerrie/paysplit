package split

import (
	"errors"
	"fmt"
	"time"
)

// ErrInvalidDay means the salary day is outside 1 to 31.
var ErrInvalidDay = errors.New("salary day must be between 1 and 31")

// NextExpectedDate is the next date the salary is expected, for display only.
// Nothing is ever triggered by it: execution starts from a confirmed credit.
//
// The result is the salary day in the month of now, or in the following month
// if that day has already passed. Today counts as "not yet passed". A day the
// month does not have is clamped to its last day (31 in February is 28 or 29,
// 31 in April is 30).
//
// The calendar date is read in now's own location, so pass now in the user's
// time zone (Africa/Lagos). The time of day is ignored. The result is midnight
// in that same location.
func NextExpectedDate(day int, now time.Time) (time.Time, error) {
	if day < 1 || day > 31 {
		return time.Time{}, fmt.Errorf("%w: got %d", ErrInvalidDay, day)
	}
	loc := now.Location()
	year, month, today := now.Date()

	if d := clampDay(day, year, month); today <= d {
		return time.Date(year, month, d, 0, 0, 0, 0, loc), nil
	}
	// time.Date rolls month 13 into January of the next year.
	next := time.Date(year, month+1, 1, 0, 0, 0, 0, loc)
	ny, nm, _ := next.Date()
	return time.Date(ny, nm, clampDay(day, ny, nm), 0, 0, 0, 0, loc), nil
}

// clampDay returns day, or the last day of the month if the month is shorter.
func clampDay(day, year int, month time.Month) int {
	// Day 0 of the next month is the last day of this one.
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > last {
		return last
	}
	return day
}
