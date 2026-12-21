package transactions

import (
	"encoding/csv"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Naira formats kobo as 1234.50 using integers only.
func Naira(kobo int64) string {
	sign := ""
	if kobo < 0 {
		sign, kobo = "-", -kobo
	}
	return fmt.Sprintf("%s%d.%02d", sign, kobo/100, kobo%100)
}

// safeCell stops a spreadsheet from running a user-chosen name as a formula.
func safeCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// WriteCSV writes the statement: a header, one row per transaction (oldest
// first), then totals that equal the sums of the rows above them.
func (st Statement) WriteCSV(w io.Writer) error {
	cw := csv.NewWriter(w)
	rec := func(f ...string) error { return cw.Write(f) }
	if err := rec("PaySplit statement", st.From.Format("2006-01-02"), st.To.Format("2006-01-02"), "currency NGN"); err != nil {
		return err
	}
	if err := rec("date", "reference", "type", "description", "status", "amount_ngn", "amount_kobo"); err != nil {
		return err
	}
	for _, r := range st.Rows {
		if err := rec(r.OccurredAt.In(wat).Format("2006-01-02 15:04:05"), safeCell(r.Reference), r.Type, safeCell(r.Description), r.Status,
			Naira(r.AmountKobo), strconv.FormatInt(r.AmountKobo, 10)); err != nil {
			return err
		}
	}
	for _, t := range []struct {
		label string
		kobo  int64
	}{
		{"Total salary received (successful)", st.TotalReceived},
		{"Total allocated and transferred (successful)", st.TotalAllocated},
		{"Pending allocations and transfers", st.Pending},
		{"Total moved back to salary account (successful)", st.TotalMovedBack},
	} {
		if err := rec("", "", "", t.label, "", Naira(t.kobo), strconv.FormatInt(t.kobo, 10)); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}
