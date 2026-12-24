package transactions

import (
	"bytes"
	"fmt"
	"io"
	"strings"
)

// The PDF is written by hand: plain text and lines in the standard Helvetica
// fonts, which every reader has, so there is nothing to embed and no library to
// trust. Only printable ASCII is drawn; anything else becomes "?", because the
// text must never be able to leave its string and add drawing commands.
const (
	pageW, pageH = 842.0, 595.0 // A4 landscape, in points
	marginX      = 30.0
	topY         = 540.0
	bottomY      = 50.0
	rowH         = 13.0
	fontSize     = 8.0
)

// column is one table column: where it starts, how wide it is, and which way it reads.
type column struct {
	title string
	x, w  float64
	right bool
}

var pdfColumns = []column{
	{"Date", 30, 80, false},
	{"Reference", 114, 170, false},
	{"Type", 288, 96, false},
	{"Description", 388, 230, false},
	{"Status", 622, 66, false},
	{"Amount (NGN)", 692, 120, true},
}

// pdfText keeps printable ASCII and turns the rest into "?".
func pdfText(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r < 0x7f {
			b.WriteRune(r)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

// pdfEscape makes text safe inside a PDF string literal.
func pdfEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(pdfText(s))
}

// glyphWidth is an upper-ish estimate of a Helvetica glyph in 1/1000 em, used to
// cut text to its column. Digits and money punctuation are exact.
func glyphWidth(r rune) float64 {
	switch {
	case r >= '0' && r <= '9':
		return 556
	case r == ',' || r == '.':
		return 278
	case r == '-':
		return 333
	case strings.ContainsRune("ijlt.,:;'|!()[]/ f", r):
		return 300
	case strings.ContainsRune("mwMW@", r):
		return 850
	case r >= 'A' && r <= 'Z':
		return 700
	}
	return 570
}

func textWidth(s string, size float64) float64 {
	w := 0.0
	for _, r := range s {
		w += glyphWidth(r)
	}
	return w * size / 1000
}

// fit cuts s with "..." so it is no wider than w points.
func fit(s string, w, size float64) string {
	s = pdfText(strings.Join(strings.Fields(s), " "))
	if textWidth(s, size) <= w {
		return s
	}
	for len(s) > 0 && textWidth(s+"...", size) > w {
		s = s[:len(s)-1]
	}
	return s + "..."
}

// money is 1,234,567.89 from kobo, with integers only.
func money(kobo int64) string {
	sign := ""
	if kobo < 0 {
		sign, kobo = "-", -kobo
	}
	whole := fmt.Sprintf("%d", kobo/100)
	var parts []string
	for len(whole) > 3 {
		parts = append([]string{whole[len(whole)-3:]}, parts...)
		whole = whole[:len(whole)-3]
	}
	parts = append([]string{whole}, parts...)
	return fmt.Sprintf("%s%s.%02d", sign, strings.Join(parts, ","), kobo%100)
}

// page collects the drawing commands of one page.
type page struct{ b bytes.Buffer }

func (p *page) text(x, y float64, bold bool, size float64, s string) {
	font := "F1"
	if bold {
		font = "F2"
	}
	fmt.Fprintf(&p.b, "BT /%s %.1f Tf %.2f %.2f Td (%s) Tj ET\n", font, size, x, y, pdfEscape(s))
}

func (p *page) line(x1, y, x2 float64) {
	fmt.Fprintf(&p.b, "0.75 G 0.5 w %.2f %.2f m %.2f %.2f l S\n", x1, y, x2, y)
}

func (p *page) shade(x, y, w, h float64) {
	fmt.Fprintf(&p.b, "0.93 g %.2f %.2f %.2f %.2f re f 0 g\n", x, y, w, h)
}

// cell draws text inside a column, cut to fit and aligned as the column says.
func (p *page) cell(c column, y float64, bold bool, s string) {
	s = fit(s, c.w-6, fontSize)
	x := c.x + 3
	if c.right {
		x = c.x + c.w - 3 - textWidth(s, fontSize)
	}
	p.text(x, y, bold, fontSize, s)
}

func (p *page) header(y float64) float64 {
	p.shade(marginX, y-4, pageW-2*marginX, rowH)
	for _, c := range pdfColumns {
		p.cell(c, y, true, c.title)
	}
	return y - rowH
}

// WritePDF writes the statement as a PDF: a title and period, one row per
// transaction (oldest first), the same totals as the CSV, and page numbers.
// The same statement always gives the same bytes.
func (st Statement) WritePDF(w io.Writer) error {
	var pages []*page
	cur := &page{}
	pages = append(pages, cur)
	cur.text(marginX, 560, true, 14, "PaySplit statement")
	cur.text(marginX, 546, false, 9, fmt.Sprintf("Period %s to %s, all amounts in NGN (naira). Times are West Africa Time.",
		st.From.Format("2006-01-02"), st.To.Format("2006-01-02")))
	y := cur.header(topY - 20)

	next := func() {
		cur = &page{}
		pages = append(pages, cur)
		y = cur.header(topY)
	}
	for _, r := range st.Rows {
		if y < bottomY {
			next()
		}
		vals := []string{r.OccurredAt.In(wat).Format("2006-01-02 15:04"), r.Reference, strings.ReplaceAll(r.Type, "_", " "), r.Description, r.Status, money(r.AmountKobo)}
		for i, c := range pdfColumns {
			cur.cell(c, y, false, vals[i])
		}
		cur.line(marginX, y-4, pageW-marginX)
		y -= rowH
	}
	if len(st.Rows) == 0 {
		cur.text(marginX+3, y, false, fontSize, "No transactions in this period.")
		y -= rowH
	}
	totals := []struct {
		label string
		kobo  int64
	}{
		{"Total salary received (successful)", st.TotalReceived},
		{"Total allocated and transferred (successful)", st.TotalAllocated},
		{"Pending allocations and transfers", st.Pending},
		{"Total moved back to salary account (successful)", st.TotalMovedBack},
	}
	if y < bottomY+float64(len(totals))*rowH+20 {
		next()
	}
	y -= 10
	for _, t := range totals {
		cur.text(pdfColumns[3].x+3, y, true, fontSize, t.label)
		cur.cell(pdfColumns[5], y, true, money(t.kobo))
		y -= rowH
	}

	for i, p := range pages {
		p.text(pageW/2-30, 25, false, 8, fmt.Sprintf("Page %d of %d", i+1, len(pages)))
	}
	return writePDFObjects(w, pages)
}

// writePDFObjects lays the pages out as PDF objects with a correct xref table.
// Objects: 1 catalog, 2 page tree, 3 and 4 fonts, then a page and its content
// stream for each page.
func writePDFObjects(w io.Writer, pages []*page) error {
	var out bytes.Buffer
	var offsets []int
	obj := func(body string) {
		offsets = append(offsets, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", len(offsets), body)
	}
	out.WriteString("%PDF-1.4\n")
	var kids []string
	for i := range pages {
		kids = append(kids, fmt.Sprintf("%d 0 R", 5+2*i))
	}
	obj("<< /Type /Catalog /Pages 2 0 R >>")
	obj(fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)))
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	obj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")
	for i, p := range pages {
		obj(fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.0f %.0f] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>",
			pageW, pageH, 6+2*i))
		obj(fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", p.b.Len(), p.b.String()))
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(offsets)+1)
	for _, o := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets)+1, xref)
	_, err := w.Write(out.Bytes())
	return err
}
