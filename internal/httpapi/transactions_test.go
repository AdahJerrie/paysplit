package httpapi_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/httpapi"
	"paysplit/internal/identity"
	"paysplit/internal/transactions"
)

type txFake struct {
	page    transactions.Page
	tx      transactions.Tx
	rc      transactions.Receipt
	st      transactions.Statement
	err     error
	user    string
	filter  transactions.Filter
	limit   int
	offset  int
	gotID   string
	from    time.Time
	to      time.Time
	stCalls int
}

func (f *txFake) List(_ context.Context, p identity.Principal, fl transactions.Filter, limit, offset int) (transactions.Page, error) {
	f.user, f.filter, f.limit, f.offset = p.UserID, fl, limit, offset
	return f.page, f.err
}
func (f *txFake) Get(_ context.Context, p identity.Principal, id string) (transactions.Tx, error) {
	f.user, f.gotID = p.UserID, id
	return f.tx, f.err
}
func (f *txFake) Receipt(_ context.Context, p identity.Principal, id string) (transactions.Receipt, error) {
	f.user, f.gotID = p.UserID, id
	return f.rc, f.err
}
func (f *txFake) Statement(_ context.Context, p identity.Principal, from, to time.Time) (transactions.Statement, error) {
	f.stCalls++
	f.user, f.from, f.to = p.UserID, from, to
	return f.st, f.err
}

func txRig() (*rig, *txFake) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u-session", EmailVerified: true}
	at := time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC)
	t := transactions.Tx{ID: "ln_1", Type: "wallet_allocation", Status: "successful", Reference: "ps_abc", AmountKobo: 10_000_000, OccurredAt: at,
		Description: "Allocation to Rent", DestinationID: "d1", DestinationName: "Rent", RuleName: "Rent rule", CreditID: "c1", ExecutionID: "e1"}
	f := &txFake{tx: t, page: transactions.Page{Items: []transactions.Tx{t}, Limit: 20, HasMore: true},
		rc: transactions.Receipt{Number: "ps_abc", Tx: t, IssuedFor: "wallet allocation"},
		st: transactions.Statement{From: at, To: at, Rows: []transactions.Tx{t}, TotalAllocated: 10_000_000}}
	r.h = httpapi.New(httpapi.Deps{DB: pinger{}, Webhook: &whFake{}, Identity: r.id, Catalog: r.cat, Transactions: f, CookieSecure: true})
	return r, f
}

func TestTransactionEndpointsNeedASession(t *testing.T) {
	r, f := txRig()
	for _, p := range []string{"/transactions", "/transactions/ln_1", "/transactions/ln_1/receipt", "/statements?from=2026-12-01&to=2026-12-31"} {
		if rec := r.call("GET", p, "", false); rec.Code != 401 {
			t.Errorf("%s gave %d", p, rec.Code)
		}
	}
	if f.stCalls != 0 || f.user != "" {
		t.Fatal("a service ran without a session")
	}
}

func TestListTransactionsPassesFiltersAndShowsKobo(t *testing.T) {
	r, f := txRig()
	rec := r.call("GET", "/transactions?type=wallet_allocation&status=successful&destination_id=d1&from=2026-12-01&to=2026-12-31&q=rent&limit=5&offset=10", "", true)
	b := rec.Body.String()
	if rec.Code != 200 || f.user != "u-session" || f.limit != 5 || f.offset != 10 {
		t.Fatalf("%d %s", rec.Code, b)
	}
	fl := f.filter
	if fl.Type != "wallet_allocation" || fl.Status != "successful" || fl.DestinationID != "d1" || fl.Query != "rent" || fl.From == nil || fl.To == nil || fl.From.Format("2006-01-02") != "2026-12-01" {
		t.Fatalf("%+v", fl)
	}
	for _, w := range []string{`"id":"ln_1"`, `"type":"wallet_allocation"`, `"amount_kobo":10000000`, `"reference":"ps_abc"`, `"destination":"Rent"`, `"has_more":true`} {
		if !strings.Contains(b, w) {
			t.Errorf("missing %s in %s", w, b)
		}
	}
}

func TestListTransactionsRefusesBadParameters(t *testing.T) {
	r, f := txRig()
	for _, q := range []string{"limit=0", "limit=101", "offset=-1", "from=01-12-2026", "to=2026-13-01", "from=yesterday"} {
		f.limit = -1
		if rec := r.call("GET", "/transactions?"+q, "", true); rec.Code != 400 || f.limit != -1 {
			t.Errorf("%s gave %d", q, rec.Code)
		}
	}
	f.err = &identity.ValidationError{Fields: map[string]string{"type": "bad"}}
	if rec := r.call("GET", "/transactions?type=refund", "", true); rec.Code != 422 || !strings.Contains(rec.Body.String(), `"type":"bad"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestEmptyListIsAnArray(t *testing.T) {
	r, f := txRig()
	f.page = transactions.Page{Items: []transactions.Tx{}, Limit: 20}
	if rec := r.call("GET", "/transactions", "", true); !strings.Contains(rec.Body.String(), `"transactions":[]`) {
		t.Fatalf("%s", rec.Body)
	}
}

func TestDetailAndReceipt(t *testing.T) {
	r, f := txRig()
	rec := r.call("GET", "/transactions/ln_1", "", true)
	if rec.Code != 200 || f.gotID != "ln_1" || f.user != "u-session" || !strings.Contains(rec.Body.String(), `"receipt_available":true`) || !strings.Contains(rec.Body.String(), `"execution_id":"e1"`) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f.tx.Status = "pending"
	if rec := r.call("GET", "/transactions/ln_1", "", true); !strings.Contains(rec.Body.String(), `"receipt_available":false`) {
		t.Fatalf("%s", rec.Body)
	}
	rec = r.call("GET", "/transactions/ln_1/receipt", "", true)
	b := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(b, `"receipt_number":"ps_abc"`) || !strings.Contains(b, `"currency":"NGN"`) || !strings.Contains(b, `"amount_kobo":10000000`) {
		t.Fatalf("%d %s", rec.Code, b)
	}
	f.err = transactions.ErrNoReceipt
	if rec := r.call("GET", "/transactions/ln_1/receipt", "", true); rec.Code != 409 {
		t.Fatalf("pending receipt gave %d", rec.Code)
	}
	f.err = transactions.ErrNotFound
	if rec := r.call("GET", "/transactions/zzz", "", true); rec.Code != 404 {
		t.Fatalf("%d", rec.Code)
	}
	f.err = errors.New("pq: password")
	if rec := r.call("GET", "/transactions/ln_1", "", true); rec.Code != 500 || strings.Contains(rec.Body.String(), "password") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestStatementIsADownloadableCSV(t *testing.T) {
	r, f := txRig()
	rec := r.call("GET", "/statements?from=2026-12-01&to=2026-12-31", "", true)
	h := rec.Header()
	if rec.Code != 200 || !strings.HasPrefix(h.Get("Content-Type"), "text/csv") || !strings.Contains(h.Get("Content-Disposition"), `attachment; filename="paysplit-statement-2026-12-01-to-2026-12-31.csv"`) || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", rec.Code, h)
	}
	b := rec.Body.String()
	if !strings.HasPrefix(b, "PaySplit statement,2026-12-11,2026-12-11,currency NGN") || !strings.Contains(b, "ps_abc") || !strings.Contains(b, "Total allocated and transferred (successful),,100000.00,10000000") {
		t.Fatalf("%s", b)
	}
	if f.user != "u-session" || f.from.Format("2006-01-02") != "2026-12-01" || f.to.Format("2006-01-02") != "2026-12-31" {
		t.Fatalf("%+v", f)
	}
}

func TestStatementCanBeDownloadedAsAPDF(t *testing.T) {
	r, f := txRig()
	rec := r.call("GET", "/statements?from=2026-12-01&to=2026-12-31&format=pdf", "", true)
	h := rec.Header()
	if rec.Code != 200 || h.Get("Content-Type") != "application/pdf" || h.Get("Cache-Control") != "no-store" ||
		!strings.Contains(h.Get("Content-Disposition"), `attachment; filename="paysplit-statement-2026-12-01-to-2026-12-31.pdf"`) {
		t.Fatalf("%d %v", rec.Code, h)
	}
	b := rec.Body.String()
	if !strings.HasPrefix(b, "%PDF-1.4") || !strings.HasSuffix(b, "%%EOF\n") || !strings.Contains(b, "(ps_abc") {
		t.Fatalf("not the statement: %.80q", b)
	}
	if f.user != "u-session" || f.stCalls != 1 {
		t.Fatalf("%+v", f)
	}
	// An explicit csv still gives the CSV.
	if rec := r.call("GET", "/statements?from=2026-12-01&to=2026-12-31&format=csv", "", true); !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("csv: %v", rec.Header())
	}
}

func TestStatementParametersAndErrors(t *testing.T) {
	r, f := txRig()
	for _, q := range []string{"", "from=2026-12-01", "to=2026-12-31", "from=2026-12-01&to=bad", "from=2026-12-01&to=2026-12-31&format=xml"} {
		f.stCalls = 0
		if rec := r.call("GET", "/statements?"+q, "", true); rec.Code != 400 || f.stCalls != 0 {
			t.Errorf("%q gave %d", q, rec.Code)
		}
	}
	f.err = transactions.ErrTooLarge
	if rec := r.call("GET", "/statements?from=2026-01-01&to=2026-12-31", "", true); rec.Code != 422 || strings.HasPrefix(rec.Header().Get("Content-Type"), "text/csv") {
		t.Fatalf("%d", rec.Code)
	}
	f.err = &identity.ValidationError{Fields: map[string]string{"to": "must not be before from"}}
	if rec := r.call("GET", "/statements?from=2026-12-31&to=2026-12-01", "", true); rec.Code != 422 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestTransactionRoutesAbsentWhenNotConfigured(t *testing.T) {
	r := newRig(true)
	r.id.principal = identity.Principal{UserID: "u", EmailVerified: true}
	if rec := r.call("GET", "/transactions", "", true); rec.Code != 404 {
		t.Fatalf("%d", rec.Code)
	}
}
