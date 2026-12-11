package export_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/audit"
	"paysplit/internal/catalog"
	"paysplit/internal/email"
	"paysplit/internal/export"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/notifications"
	"paysplit/internal/profile"
	"paysplit/internal/salaryacct"
	"paysplit/internal/transactions"
)

var at = time.Date(2026, 12, 11, 4, 30, 0, 0, time.UTC)

type clock struct{}

func (clock) Now() time.Time { return at }

// rig has one fake per source; each records which user it was asked about.
type rig struct {
	asked map[string]string // source -> user id
	fail  map[string]error  // source -> error

	profile     *profile.Profile
	salary      *salaryacct.Account
	wallets     []catalog.WalletView
	bens        []catalog.Beneficiary
	rules       []catalog.Rule
	txs         int  // how many transactions exist
	txForever   bool // pretend there are always more
	notes       int
	txCalls     [][2]int // limit, offset
	audited     []identity.AuditEvent
	auditErr    error
	auditFailed []audit.Action
}

func newRig() *rig { return &rig{asked: map[string]string{}, fail: map[string]error{}} }

func (r *rig) hit(src, user string) error {
	r.asked[src] = user
	return r.fail[src]
}

func (r *rig) Recipient(_ context.Context, u string) (email.Recipient, error) {
	return email.Recipient{Email: "ada@example.com", FirstName: "Ada"}, r.hit("account", u)
}
func (r *rig) Names(_ context.Context, u string) (string, string, error) {
	return "Ada", "Obi", r.hit("names", u)
}
func (r *rig) Get(_ context.Context, p identity.Principal) (profile.Profile, bool, error) {
	if err := r.hit("profile", p.UserID); err != nil {
		return profile.Profile{}, false, err
	}
	if r.profile == nil {
		return profile.Profile{}, false, nil
	}
	return *r.profile, true, nil
}
func (r *rig) Status(_ context.Context, u string) (kyc.Status, error) {
	return kyc.Status("approved"), r.hit("verification", u)
}

type salaryFake struct{ *rig }

func (s salaryFake) Get(_ context.Context, p identity.Principal) (salaryacct.Account, error) {
	if err := s.hit("salary", p.UserID); err != nil {
		return salaryacct.Account{}, err
	}
	if s.salary == nil {
		return salaryacct.Account{}, salaryacct.ErrNotFound
	}
	return *s.salary, nil
}

func (r *rig) ListWallets(_ context.Context, p identity.Principal) ([]catalog.WalletView, error) {
	return r.wallets, r.hit("wallets", p.UserID)
}
func (r *rig) ListBeneficiaries(_ context.Context, p identity.Principal) ([]catalog.Beneficiary, error) {
	return r.bens, r.hit("beneficiaries", p.UserID)
}
func (r *rig) ListRules(_ context.Context, p identity.Principal) ([]catalog.Rule, error) {
	return r.rules, r.hit("rules", p.UserID)
}

type txFake struct{ *rig }

func (t txFake) List(_ context.Context, p identity.Principal, _ transactions.Filter, limit, offset int) (transactions.Page, error) {
	t.txCalls = append(t.txCalls, [2]int{limit, offset})
	t.rig.txCalls = t.txCalls
	if err := t.hit("transactions", p.UserID); err != nil {
		return transactions.Page{}, err
	}
	var items []transactions.Tx
	for i := offset; i < offset+limit && (t.txForever || i < t.txs); i++ {
		items = append(items, transactions.Tx{ID: fmt.Sprintf("ln_%d", i), Type: "wallet_allocation", Status: "successful", Reference: fmt.Sprintf("ps_%d", i), AmountKobo: 100, OccurredAt: at})
	}
	return transactions.Page{Items: items, Limit: limit, Offset: offset, HasMore: t.txForever || offset+limit < t.txs}, nil
}

type noteFake struct{ *rig }

func (n noteFake) List(_ context.Context, p identity.Principal, _ bool, limit, offset int) (notifications.Page, error) {
	if err := n.hit("notifications", p.UserID); err != nil {
		return notifications.Page{}, err
	}
	var items []notifications.Item
	for i := offset; i < offset+limit && i < n.notes; i++ {
		items = append(items, notifications.Item{ID: fmt.Sprintf("n%d", i), Kind: "salary_received", Title: "Salary received", Body: "arrived", CreatedAt: at})
	}
	return notifications.Page{Items: items, HasMore: offset+limit < n.notes}, nil
}

func (r *rig) Audit(_ context.Context, e identity.AuditEvent) error {
	r.audited = append(r.audited, e)
	return r.auditErr
}

func (r *rig) svc() *export.Service {
	return &export.Service{
		Users: r, Profiles: r, Verification: r, Salary: salaryFake{r}, Catalog: r,
		Transactions: txFake{r}, Notifications: noteFake{r}, Clock: clock{},
		Audit:       audit.Recorder{Sink: r},
		AuditFailed: func(a audit.Action, _ error) { r.auditFailed = append(r.auditFailed, a) },
	}
}

var me = identity.Principal{UserID: "u1", EmailVerified: true}

func TestExportGathersEverythingForTheUser(t *testing.T) {
	r := newRig()
	r.profile = &profile.Profile{Country: "NG", Phone: "+2348012345678", ExpectedSalaryDay: 25}
	r.salary = &salaryacct.Account{Number: "9012345678", BankName: "Moniepoint", AccountName: "PaySplit Ada"}
	r.wallets = []catalog.WalletView{{Wallet: catalog.Wallet{ID: "w1", Name: "Rent", Category: catalog.WalletRent, Target: 5_000_000, CreatedAt: at}, Balance: 1_200_000}}
	r.bens = []catalog.Beneficiary{{ID: "b1", Name: "Mum", Category: "family", BankCode: "058", BankName: "GTBank", AccountLast4: "6789", AccountName: "OBI MARY", Narration: "upkeep", CreatedAt: at}}
	r.rules = []catalog.Rule{{ID: "r1", Name: "Rent", DestinationType: allocation.DestinationType("wallet"), DestinationID: "w1", Method: allocation.Method("percentage"), BPS: 2000, Priority: 1, Status: "active", CreatedAt: at}}
	r.txs, r.notes = 3, 2

	b, err := r.svc().Export(context.Background(), me)
	if err != nil {
		t.Fatal(err)
	}
	if b.Account.Email != "ada@example.com" || b.Account.FirstName != "Ada" || b.Account.LastName != "Obi" || b.Currency != "NGN" || !b.ExportedAt.Equal(at) {
		t.Fatalf("account %+v", b)
	}
	if b.Profile == nil || b.Profile.Phone != "+2348012345678" || *b.Profile.ExpectedSalaryDay != 25 || b.VerificationStatus != "approved" {
		t.Fatalf("profile %+v %q", b.Profile, b.VerificationStatus)
	}
	if b.SalaryAccount == nil || b.SalaryAccount.AccountNumber != "9012345678" {
		t.Fatalf("salary %+v", b.SalaryAccount)
	}
	if len(b.Wallets) != 1 || b.Wallets[0].BalanceKobo != 1_200_000 || b.Wallets[0].TargetKobo != 5_000_000 || b.Wallets[0].Category != "rent" {
		t.Fatalf("wallets %+v", b.Wallets)
	}
	if len(b.Rules) != 1 || b.Rules[0].BPS != 2000 || b.Rules[0].DestinationID != "w1" || b.Rules[0].Status != "active" {
		t.Fatalf("rules %+v", b.Rules)
	}
	if len(b.Transactions) != 3 || b.Transactions[2].ID != "ln_2" || len(b.Notifications) != 2 || b.TransactionsTruncated || b.NotificationsTruncated {
		t.Fatalf("history %d %d", len(b.Transactions), len(b.Notifications))
	}
	for src, u := range r.asked {
		if u != "u1" {
			t.Errorf("%s asked about %q, want the signed-in user", src, u)
		}
	}
	if len(r.asked) != 10 {
		t.Errorf("asked %d sources: %v", len(r.asked), r.asked)
	}
}

func TestBeneficiaryAccountIsMaskedAndNothingSecretIsInTheDocument(t *testing.T) {
	r := newRig()
	r.bens = []catalog.Beneficiary{{ID: "b1", Name: "Mum", AccountLast4: "6789", BankName: "GTBank", CreatedAt: at}}
	b, err := r.svc().Export(context.Background(), me)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Beneficiaries[0].AccountMasked; got != "******6789" {
		t.Fatalf("masked = %q", got)
	}
	raw, _ := json.Marshal(b)
	var doc any
	_ = json.Unmarshal(raw, &doc)
	var keys []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, c := range x {
				keys = append(keys, strings.ToLower(k))
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(doc)
	for _, k := range keys {
		for _, bad := range []string{"password", "hash", "token", "session", "secret", "bvn", "nin", "ciphertext"} {
			if k == bad || strings.Contains(k, bad+"_") || strings.HasSuffix(k, "_"+bad) {
				t.Errorf("document has a %q field", k)
			}
		}
	}
	if len(b.Excluded) != len(export.Excluded) || !strings.Contains(strings.Join(b.Excluded, " "), "full beneficiary account numbers") {
		t.Fatalf("not_included = %v", b.Excluded)
	}
}

func TestEmptyAccountGivesEmptyListsNotNulls(t *testing.T) {
	r := newRig()
	b, err := r.svc().Export(context.Background(), me)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(b)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	for _, k := range []string{"wallets", "beneficiaries", "rules", "transactions", "notifications"} {
		if string(m[k]) != "[]" {
			t.Errorf("%s = %s, want []", k, m[k])
		}
	}
	if string(m["profile"]) != "null" || string(m["salary_account"]) != "null" {
		t.Errorf("profile=%s salary=%s, want null when absent", m["profile"], m["salary_account"])
	}
}

func TestAnyUnreadableSourceFailsTheWholeExportAndIsNotAudited(t *testing.T) {
	for _, src := range []string{"account", "names", "profile", "verification", "salary", "wallets", "beneficiaries", "rules", "transactions", "notifications"} {
		t.Run(src, func(t *testing.T) {
			r := newRig()
			boom := errors.New("db down")
			r.fail[src] = boom
			_, err := r.svc().Export(context.Background(), me)
			if !errors.Is(err, boom) {
				t.Fatalf("err = %v, want the source error", err)
			}
			if len(r.audited) != 0 {
				t.Fatal("a failed export was audited as done")
			}
		})
	}
}

func TestNoSalaryAccountYetIsNotAnError(t *testing.T) {
	r := newRig() // salary nil -> ErrNotFound
	b, err := r.svc().Export(context.Background(), me)
	if err != nil || b.SalaryAccount != nil {
		t.Fatalf("%v %+v", err, b.SalaryAccount)
	}
}

func TestHistoryIsReadInPagesAndNothingIsLost(t *testing.T) {
	r := newRig()
	r.txs, r.notes = 250, 130
	b, err := r.svc().Export(context.Background(), me)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Transactions) != 250 || len(b.Notifications) != 130 {
		t.Fatalf("got %d transactions, %d notifications", len(b.Transactions), len(b.Notifications))
	}
	seen := map[string]bool{}
	for _, tx := range b.Transactions {
		if seen[tx.ID] {
			t.Fatalf("duplicate %s", tx.ID)
		}
		seen[tx.ID] = true
	}
	if want := [][2]int{{100, 0}, {100, 100}, {100, 200}}; fmt.Sprint(r.txCalls) != fmt.Sprint(want) {
		t.Fatalf("page requests %v, want %v", r.txCalls, want)
	}
}

func TestTheCapsAreEnforcedAndSaidSo(t *testing.T) {
	r := newRig()
	r.txForever = true
	r.notes = export.MaxNotifications + 50
	b, err := r.svc().Export(context.Background(), me)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Transactions) != export.MaxTransactions || !b.TransactionsTruncated {
		t.Fatalf("transactions %d truncated=%v", len(b.Transactions), b.TransactionsTruncated)
	}
	if len(b.Notifications) != export.MaxNotifications || !b.NotificationsTruncated {
		t.Fatalf("notifications %d truncated=%v", len(b.Notifications), b.NotificationsTruncated)
	}
}

func TestAtTheCapExactlyNothingIsMarkedTruncated(t *testing.T) {
	r := newRig()
	r.txs = export.MaxTransactions
	b, err := r.svc().Export(context.Background(), me)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Transactions) != export.MaxTransactions || b.TransactionsTruncated {
		t.Fatalf("%d truncated=%v", len(b.Transactions), b.TransactionsTruncated)
	}
}

func TestWithoutASessionNothingIsRead(t *testing.T) {
	r := newRig()
	if _, err := r.svc().Export(context.Background(), identity.Principal{}); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("err = %v", err)
	}
	if len(r.asked) != 0 {
		t.Fatalf("read %v without a user", r.asked)
	}
}

func TestExportIsAuditedWithCountsOnly(t *testing.T) {
	r := newRig()
	r.txs, r.notes = 4, 1
	if _, err := r.svc().Export(context.Background(), me); err != nil {
		t.Fatal(err)
	}
	if len(r.audited) != 1 || r.audited[0].Action != "data_exported" || r.audited[0].ActorID != "u1" {
		t.Fatalf("audit = %+v", r.audited)
	}
	if m := r.audited[0].Metadata; m["transactions"] != 4 || m["notifications"] != 1 || len(m) != 2 {
		t.Fatalf("metadata %v", m)
	}
}

func TestAuditFailureDoesNotBlockTheExportButIsReported(t *testing.T) {
	r := newRig()
	r.auditErr = errors.New("audit db down")
	if _, err := r.svc().Export(context.Background(), me); err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(r.auditFailed) != 1 || r.auditFailed[0] != audit.DataExported {
		t.Fatalf("auditFailed = %v", r.auditFailed)
	}
}
