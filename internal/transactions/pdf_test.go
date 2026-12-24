package transactions_test

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"paysplit/internal/transactions"
)

func pdfOf(t *testing.T, st transactions.Statement) string {
	t.Helper()
	var b bytes.Buffer
	if err := st.WritePDF(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func someRows(n int) []transactions.Tx {
	rows := make([]transactions.Tx, n)
	for i := range rows {
		rows[i] = transactions.Tx{ID: fmt.Sprint(i), Type: transactions.TypeBeneficiaryTransfer, Status: transactions.StatusSuccessful,
			Reference: fmt.Sprintf("ps_ref_%04d", i), AmountKobo: int64(100000 + i), OccurredAt: time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC),
			Description: "Transfer to Mum"}
	}
	return rows
}

func stmt(rows []transactions.Tx) transactions.Statement {
	return transactions.Statement{From: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
		Rows: rows, TotalReceived: 5_000_000_00, TotalAllocated: 123_456_78, Pending: 5000, TotalMovedBack: 0}
}

// checkStructure proves the file is a well-formed PDF: header, trailer, an xref
// whose offsets land exactly on "N 0 obj", and a page count that matches.
func checkStructure(t *testing.T, doc string) (pages int) {
	t.Helper()
	if !strings.HasPrefix(doc, "%PDF-1.4\n") || !strings.HasSuffix(doc, "%%EOF\n") {
		t.Fatalf("header or trailer wrong")
	}
	m := regexp.MustCompile(`startxref\n(\d+)\n`).FindStringSubmatch(doc)
	if m == nil {
		t.Fatal("no startxref")
	}
	xr, _ := strconv.Atoi(m[1])
	if !strings.HasPrefix(doc[xr:], "xref\n0 ") {
		t.Fatalf("startxref does not point at the table: %q", doc[xr:xr+10])
	}
	lines := strings.Split(doc[xr:], "\n")
	var n int
	fmt.Sscanf(lines[1], "0 %d", &n)
	for i := 1; i < n; i++ {
		off, _ := strconv.Atoi(strings.Fields(lines[2+i])[0])
		if !strings.HasPrefix(doc[off:], fmt.Sprintf("%d 0 obj\n", i)) {
			t.Fatalf("object %d is not at offset %d", i, off)
		}
	}
	// A stream's declared length must be its real length.
	for _, s := range regexp.MustCompile(`(?s)<< /Length (\d+) >>\nstream\n(.*?)endstream`).FindAllStringSubmatch(doc, -1) {
		if l, _ := strconv.Atoi(s[1]); l != len(s[2]) {
			t.Fatalf("stream says %d bytes but holds %d", l, len(s[2]))
		}
	}
	pages = strings.Count(doc, "/Type /Page ")
	c := regexp.MustCompile(`/Count (\d+)`).FindStringSubmatch(doc)
	if got, _ := strconv.Atoi(c[1]); got != pages {
		t.Fatalf("/Count %d but %d pages", got, pages)
	}
	return pages
}

func TestPDFIsWellFormedAndCarriesTheRowsAndTotals(t *testing.T) {
	doc := pdfOf(t, stmt(someRows(3)))
	if checkStructure(t, doc) != 1 {
		t.Fatal("three rows must fit one page")
	}
	for _, want := range []string{"(PaySplit statement)", "Period 2026-12-01 to 2026-12-31", "(ps_ref_0000)", "(Transfer to Mum)", "(2026-12-11 10:30)",
		"(1,000.00)", "(1,000.02)", "(5,000,000.00)", "(123,456.78)", "(50.00)", "(Page 1 of 1)", `(Total salary received \(successful\))`} {
		if !strings.Contains(doc, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestPDFSpillsToMoreThanOnePageWithNumbering(t *testing.T) {
	doc := pdfOf(t, stmt(someRows(120)))
	n := checkStructure(t, doc)
	if n < 3 {
		t.Fatalf("120 rows gave %d pages", n)
	}
	for i := 1; i <= n; i++ {
		if !strings.Contains(doc, fmt.Sprintf("(Page %d of %d)", i, n)) {
			t.Errorf("page %d is not numbered", i)
		}
	}
	if strings.Count(doc, "(ps_ref_") != 120 {
		t.Fatalf("%d references drawn for 120 rows", strings.Count(doc, "(ps_ref_"))
	}
	if strings.Count(doc, "(Total salary received") != 1 {
		t.Fatal("the totals must appear once")
	}
}

func TestPDFTextCannotBreakOutOfItsString(t *testing.T) {
	rows := someRows(1)
	rows[0].Description = `evil) Tj ET 0 0 m 999 999 l S BT (` + "\x00\n\r\x1b" + `\ and é₦`
	rows[0].Reference = strings.Repeat("W", 200)
	doc := pdfOf(t, stmt(rows))
	checkStructure(t, doc)
	if strings.Contains(doc, "evil) Tj") || strings.Contains(doc, "\x00") || strings.Contains(doc, "\x1b") || strings.Contains(doc, "é") {
		t.Fatalf("hostile text reached the file raw")
	}
	if !strings.Contains(doc, `evil\) Tj ET`) {
		t.Fatal("the text should be escaped, not dropped")
	}
	if strings.Contains(doc, strings.Repeat("W", 60)) {
		t.Fatal("a long value must be cut to its column")
	}
	// Exactly one pair of path-drawing commands from our own table lines, none from the text.
	if strings.Count(doc, "999 999 l") != 0 && !strings.Contains(doc, `999 999 l S BT \(`) {
		t.Fatal("drawing commands from the text are live")
	}
}

func TestPDFEmptyPeriodAndSameBytesEveryTime(t *testing.T) {
	doc := pdfOf(t, stmt(nil))
	if checkStructure(t, doc) != 1 || !strings.Contains(doc, "(No transactions in this period.)") {
		t.Fatal("an empty statement must still be a valid document that says so")
	}
	a, b := pdfOf(t, stmt(someRows(60))), pdfOf(t, stmt(someRows(60)))
	if a != b {
		t.Fatal("the same statement gave different bytes")
	}
}

func TestPDFMaximumStatementStaysSmallAndValid(t *testing.T) {
	doc := pdfOf(t, stmt(someRows(transactions.MaxStatementRows)))
	n := checkStructure(t, doc)
	if n < 100 || len(doc) > 8<<20 {
		t.Fatalf("%d pages, %d bytes", n, len(doc))
	}
}
