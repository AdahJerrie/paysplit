package transactions_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"paysplit/internal/identity"
	"paysplit/internal/transactions"
)

type store struct {
	rows    []transactions.Tx
	err     error
	gotUser string
	gotQ    transactions.Query
	gotLim  int
	byID    map[string]transactions.Tx
}

func (s *store) List(_ context.Context, u string, q transactions.Query, limit, offset int) ([]transactions.Tx, error) {
	s.gotUser, s.gotQ, s.gotLim = u, q, limit
	if s.err != nil {
		return nil, s.err
	}
	r := s.rows
	if offset >= len(r) {
		return nil, nil
	}
	r = r[offset:]
	if len(r) > limit {
		r = r[:limit]
	}
	return r, nil
}

func (s *store) Get(_ context.Context, u string, id string) (transactions.Tx, error) {
	s.gotUser = u
	if t, ok := s.byID[id]; ok {
		return t, nil
	}
	return transactions.Tx{}, transactions.ErrNotFound
}

var (
	user = identity.Principal{UserID: "u1"}
	wat  = time.FixedZone("WAT", 3600)
)

func day(s string) time.Time { t, _ := transactions.Date(s); return t }

func tx(id, typ, status string, kobo int64, at time.Time) transactions.Tx {
	return transactions.Tx{ID: id, Type: typ, Status: status, Reference: "ref-" + id, AmountKobo: kobo, OccurredAt: at, Description: "d-" + id}
}

func TestFilterIsValidatedAndConvertedToAHalfOpenLagosRange(t *testing.T) {
	s := &store{}
	svc := &transactions.Service{Store: s}
	from, to := day("2026-12-01"), day("2026-12-31")
	if _, err := svc.List(context.Background(), user, transactions.Filter{Type: "wallet_to_salary"}, 20, 0); err != nil {
		t.Fatalf("wallet_to_salary is a filterable type: %v", err)
	}
	if _, err := svc.List(context.Background(), user, transactions.Filter{Type: "wallet_allocation", Status: "pending", DestinationID: "d1", From: &from, To: &to, Query: " rent "}, 20, 0); err != nil {
		t.Fatal(err)
	}
	q := s.gotQ
	if q.Type != "wallet_allocation" || q.Status != "pending" || q.DestinationID != "d1" || q.Search != "rent" || s.gotUser != "u1" || s.gotLim != 21 {
		t.Fatalf("%+v user %q limit %d", q, s.gotUser, s.gotLim)
	}
	if !q.From.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, wat)) || !q.Until.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, wat)) {
		t.Fatalf("range %v to %v: the last day must be included", q.From, q.Until)
	}
	for name, f := range map[string]transactions.Filter{
		"type":   {Type: "refund"},
		"status": {Status: "done"},
		"q":      {Query: strings.Repeat("x", 101)},
		"to":     {From: &to, To: &from},
	} {
		_, err := svc.List(context.Background(), user, f, 20, 0)
		var v *identity.ValidationError
		if !errors.As(err, &v) || v.Fields[name] == "" {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestListPagesAndNeedsASession(t *testing.T) {
	now := time.Now()
	s := &store{rows: []transactions.Tx{tx("a", "salary_received", "successful", 1, now), tx("b", "salary_received", "successful", 1, now), tx("c", "salary_received", "successful", 1, now)}}
	svc := &transactions.Service{Store: s}
	pg, err := svc.List(context.Background(), user, transactions.Filter{}, 2, 0)
	if err != nil || len(pg.Items) != 2 || !pg.HasMore {
		t.Fatalf("%+v %v", pg, err)
	}
	pg, _ = svc.List(context.Background(), user, transactions.Filter{}, 2, 2)
	if len(pg.Items) != 1 || pg.HasMore {
		t.Fatalf("%+v", pg)
	}
	pg, _ = svc.List(context.Background(), user, transactions.Filter{}, 2, 9)
	if pg.Items == nil || len(pg.Items) != 0 {
		t.Fatal("empty page must be an empty slice")
	}
	if _, err := svc.List(context.Background(), identity.Principal{}, transactions.Filter{}, 2, 0); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatal(err)
	}
	if _, err := svc.Get(context.Background(), identity.Principal{}, "a"); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatal(err)
	}
	s.err = errors.New("db")
	if _, err := svc.List(context.Background(), user, transactions.Filter{}, 2, 0); err == nil {
		t.Fatal("store error swallowed")
	}
}

func TestReceiptsExistOnlyForSuccessfulTransactions(t *testing.T) {
	now := time.Now()
	s := &store{byID: map[string]transactions.Tx{
		"ok":   tx("ok", "beneficiary_transfer", "successful", 1_000_000, now),
		"pend": tx("pend", "beneficiary_transfer", "pending", 1, now),
		"fail": tx("fail", "wallet_allocation", "failed", 1, now),
		"rev":  tx("rev", "beneficiary_transfer", "reversed", 1, now),
		"sal":  tx("sal", "salary_received", "successful", 5, now),
	}}
	svc := &transactions.Service{Store: s}
	r, err := svc.Receipt(context.Background(), user, "ok")
	if err != nil || r.Number != "ref-ok" || r.IssuedFor != "transfer" || r.Tx.AmountKobo != 1_000_000 {
		t.Fatalf("%+v %v", r, err)
	}
	if r, _ := svc.Receipt(context.Background(), user, "sal"); r.IssuedFor != "salary received" {
		t.Fatalf("%+v", r)
	}
	s.byID["back"] = tx("back", "wallet_to_salary", "successful", 7, now)
	if r, err := svc.Receipt(context.Background(), user, "back"); err != nil || r.IssuedFor != "wallet to salary movement" {
		t.Fatalf("%+v %v", r, err)
	}
	for _, id := range []string{"pend", "fail", "rev"} {
		if _, err := svc.Receipt(context.Background(), user, id); !errors.Is(err, transactions.ErrNoReceipt) {
			t.Errorf("%s: %v", id, err)
		}
	}
	if _, err := svc.Receipt(context.Background(), user, "nope"); !errors.Is(err, transactions.ErrNotFound) {
		t.Fatal(err)
	}
	if s.gotUser != "u1" {
		t.Fatal("receipt not scoped to the session user")
	}
}

func TestStatementTotalsReconcileWithItsRows(t *testing.T) {
	at := func(d int) time.Time { return time.Date(2026, 12, d, 9, 0, 0, 0, wat) }
	// The store returns newest first, as the real query does.
	s := &store{rows: []transactions.Tx{
		tx("8", "wallet_to_salary", "pending", 333, at(8)),
		tx("7", "wallet_to_salary", "successful", 2_500_000, at(7)),
		tx("6", "salary_received", "pending", 999, at(6)),
		tx("5", "beneficiary_transfer", "failed", 700, at(5)),
		tx("4", "beneficiary_transfer", "pending", 1_000_000, at(4)),
		tx("3", "wallet_allocation", "successful", 10_000_000, at(3)),
		tx("2", "beneficiary_transfer", "successful", 2_000_050, at(2)),
		tx("1", "salary_received", "successful", 50_000_000, at(1)),
	}}
	svc := &transactions.Service{Store: s}
	st, err := svc.Statement(context.Background(), user, day("2026-12-01"), day("2026-12-31"))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Rows) != 8 || st.Rows[0].ID != "1" || st.Rows[7].ID != "8" {
		t.Fatalf("rows must be oldest first: %+v", st.Rows)
	}
	if st.TotalReceived != 50_000_000 || st.TotalAllocated != 12_000_050 || st.Pending != 1_000_000 || st.TotalMovedBack != 2_500_000 {
		t.Fatalf("%+v", st)
	}
	var recv, alloc, pend, back int64
	for _, r := range st.Rows {
		switch {
		case r.Type == "salary_received" && r.Status == "successful":
			recv += r.AmountKobo
		case r.Type == "wallet_to_salary" && r.Status == "successful":
			back += r.AmountKobo
		case r.Type == "wallet_to_salary":
		case r.Type != "salary_received" && r.Status == "successful":
			alloc += r.AmountKobo
		case r.Type != "salary_received" && r.Status == "pending":
			pend += r.AmountKobo
		}
	}
	if recv != st.TotalReceived || alloc != st.TotalAllocated || pend != st.Pending || back != st.TotalMovedBack {
		t.Fatal("totals do not equal the sums of the rows")
	}
}

func TestStatementLimits(t *testing.T) {
	svc := &transactions.Service{Store: &store{}}
	ctx := context.Background()
	var v *identity.ValidationError
	if _, err := svc.Statement(ctx, user, day("2026-12-31"), day("2026-12-01")); !errors.As(err, &v) {
		t.Fatalf("reversed period: %v", err)
	}
	if _, err := svc.Statement(ctx, user, day("2025-01-01"), day("2026-12-31")); !errors.As(err, &v) {
		t.Fatalf("too long: %v", err)
	}
	if _, err := svc.Statement(ctx, user, day("2026-01-01"), day("2026-12-31")); err != nil {
		t.Fatalf("a full calendar year must be allowed: %v", err)
	}
	if _, err := svc.Statement(ctx, identity.Principal{}, day("2026-12-01"), day("2026-12-31")); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatal(err)
	}
	big := &store{}
	for i := 0; i <= transactions.MaxStatementRows; i++ {
		big.rows = append(big.rows, tx("x", "salary_received", "successful", 1, time.Now()))
	}
	if _, err := (&transactions.Service{Store: big}).Statement(ctx, user, day("2026-12-01"), day("2026-12-31")); !errors.Is(err, transactions.ErrTooLarge) {
		t.Fatalf("too many rows: %v", err)
	}
}

func TestNairaIsIntegerOnly(t *testing.T) {
	for kobo, want := range map[int64]string{0: "0.00", 5: "0.05", 100: "1.00", 123456: "1234.56", 50_000_000: "500000.00", -250: "-2.50", 9_007_199_254_740_993: "90071992547409.93"} {
		if got := transactions.Naira(kobo); got != want {
			t.Errorf("%d = %s want %s", kobo, got, want)
		}
	}
}

func TestCSVHasHeaderRowsTotalsAndNeutralisesFormulas(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 30, 0, 0, wat)
	st := transactions.Statement{From: day("2026-12-01"), To: day("2026-12-31"), TotalReceived: 50_000_000, TotalAllocated: 10_000_000, Pending: 5, TotalMovedBack: 2_500_000,
		Rows: []transactions.Tx{
			{ID: "1", Type: "salary_received", Status: "successful", Reference: "MNFY|1", AmountKobo: 50_000_000, OccurredAt: at, Description: "Salary received"},
			{ID: "2", Type: "wallet_allocation", Status: "successful", Reference: "ps_abc", AmountKobo: 10_000_000, OccurredAt: at.Add(time.Minute), Description: `Allocation to =HYPERLINK("http://x","click"),"mum"`},
			{ID: "3", Type: "beneficiary_transfer", Status: "pending", Reference: "+cmd", AmountKobo: 5, OccurredAt: at, Description: "Transfer to @sum"},
		}}
	var b bytes.Buffer
	if err := st.WriteCSV(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if lines[0] != "PaySplit statement,2026-12-01,2026-12-31,currency NGN" || lines[1] != "date,reference,type,description,status,amount_ngn,amount_kobo" {
		t.Fatalf("header: %q", lines[:2])
	}
	if lines[2] != "2026-12-01 09:30:00,MNFY|1,salary_received,Salary received,successful,500000.00,50000000" {
		t.Fatalf("row: %q", lines[2])
	}
	if !strings.Contains(out, "'+cmd") || !strings.Contains(out, "Transfer to @sum") {
		t.Fatalf("a reference starting with + must be neutralised: %s", out)
	}
	for _, want := range []string{",,,Total salary received (successful),,500000.00,50000000", ",,,Total allocated and transferred (successful),,100000.00,10000000", ",,,Pending allocations and transfers,,0.05,5", ",,,Total moved back to salary account (successful),,25000.00,2500000"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	// A leading formula character in the description itself.
	st2 := transactions.Statement{From: day("2026-12-01"), To: day("2026-12-01"), Rows: []transactions.Tx{{ID: "z", Type: "wallet_allocation", Status: "successful", Reference: "r", AmountKobo: 1, OccurredAt: at, Description: "=1+1"}}}
	b.Reset()
	_ = st2.WriteCSV(&b)
	if !strings.Contains(b.String(), "'=1+1") {
		t.Fatalf("formula not neutralised: %s", b.String())
	}
}
