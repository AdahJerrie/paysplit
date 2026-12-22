package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/audit"
	"paysplit/internal/catalog"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/secret"
	"paysplit/internal/split"
	"paysplit/internal/testutil/hepaidevent"
	"paysplit/internal/webhook"
	"paysplit/internal/worker"
)

type catFixture struct {
	kycFixture
	svc      *catalog.Service
	cipher   *secret.Cipher
	resolver *postgres.BeneficiaryResolver
	rules    *postgres.ActiveRulesSource
}

func newCatFixture(t *testing.T) catFixture {
	f := newKYCFixture(t)
	c, err := secret.New([]byte("0123456789abcdef0123456789abcdef"))
	must(t, err)
	auditor := access.StoreAuditor{Store: f.st}
	return catFixture{kycFixture: f, cipher: c,
		svc: &catalog.Service{Store: postgres.NewCatalogStore(f.pool), Cipher: c,
			Guard: access.Guard{KYC: f.tracker, Audit: auditor}, Audit: audit.Recorder{Sink: auditor}, Names: bankNames{}},
		resolver: postgres.NewBeneficiaryResolver(f.pool, c), rules: postgres.NewActiveRulesSource(f.pool)}
}

func (f catFixture) approved(t *testing.T) identity.Principal {
	uid := f.newUser(t)
	f.pass(t, uid, kyc.StepIdentity, "")
	f.pass(t, uid, kyc.StepLiveness, "")
	return identity.Principal{UserID: uid, SessionID: "s", EmailVerified: true}
}

func (f catFixture) unapproved(t *testing.T) identity.Principal {
	return identity.Principal{UserID: f.newUser(t), SessionID: "s", EmailVerified: true}
}

func (f catFixture) wallet(t *testing.T, p identity.Principal, name string) catalog.Wallet {
	w, err := f.svc.CreateWallet(f.ctx, p, catalog.WalletInput{Name: name, Category: catalog.WalletSavings})
	must(t, err)
	return w
}

func (f catFixture) ben(t *testing.T, p identity.Principal, name string) catalog.Beneficiary {
	b, err := f.svc.CreateBeneficiary(f.ctx, p, catalog.BeneficiaryInput{Name: name, Category: catalog.BenFamily,
		BankCode: "058", BankName: "GTBank", AccountNumber: "0123456789", AccountName: "ADA OBI"})
	must(t, err)
	return b
}

func (f catFixture) rule(t *testing.T, p identity.Principal, in catalog.RuleInput) catalog.Rule {
	r, err := f.svc.CreateRule(f.ctx, p, in)
	must(t, err)
	return r
}

const koboPerNaira = int64(100)

func TestCatalogEndToEndOnPostgres(t *testing.T) {
	f := newCatFixture(t)
	p := f.approved(t)
	uid := p.UserID

	w := f.wallet(t, p, "Savings")
	b := f.ben(t, p, "Mama")
	if b.MaskedAccount() != "******6789" {
		t.Fatal(b.MaskedAccount())
	}
	var stored string
	must(t, f.pool.QueryRow(f.ctx, `SELECT account_number_enc FROM beneficiaries WHERE id=$1`, b.ID).Scan(&stored))
	if stored == "" || stored == "0123456789" {
		t.Fatalf("the number is stored as %q", stored)
	}

	rb := f.rule(t, p, catalog.RuleInput{Name: "Mama", DestinationType: allocation.DestinationBeneficiary, DestinationID: b.ID,
		Method: allocation.MethodFixed, Amount: 100_000 * koboPerNaira, Priority: 1})
	rw := f.rule(t, p, catalog.RuleInput{Name: "Savings", DestinationType: allocation.DestinationWallet, DestinationID: w.ID,
		Method: allocation.MethodFixed, Amount: 200_000 * koboPerNaira, Priority: 2})

	// Drafts are not live.
	if got, err := f.rules.ActiveRules(f.ctx, uid); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	for _, r := range []catalog.Rule{rb, rw} {
		if _, err := f.svc.ActivateRule(f.ctx, p, r.ID); err != nil {
			t.Fatal(err)
		}
	}
	live, err := f.rules.ActiveRules(f.ctx, uid)
	must(t, err)
	if len(live) != 2 || live[0].ID != rb.ID || live[0].DestinationLabel != "Mama" || live[0].DestinationType != allocation.DestinationBeneficiary ||
		live[1].ID != rw.ID || live[1].DestinationLabel != "Savings" || live[1].Amount != money.Kobo(200_000*koboPerNaira) {
		t.Fatalf("%+v", live)
	}

	// The transfer path can read the real account number; nothing else can.
	d, err := f.resolver.Resolve(f.ctx, uid, b.ID)
	must(t, err)
	if d.AccountNumber != "0123456789" || d.BankCode != "058" || d.AccountName != "ADA OBI" {
		t.Fatalf("%+v", d)
	}
	if _, err := f.resolver.Resolve(f.ctx, f.newUser(t), b.ID); !errors.Is(err, worker.ErrNoBeneficiary) {
		t.Fatalf("another user must not resolve it: %v", err)
	}
	if _, err := f.resolver.Resolve(f.ctx, uid, f.uuid(t)); !errors.Is(err, worker.ErrNoBeneficiary) {
		t.Fatalf("%v", err)
	}
	wrong := postgres.NewBeneficiaryResolver(f.pool, mustCipher(t, "ffffffffffffffffffffffffffffffff"))
	if _, err := wrong.Resolve(f.ctx, uid, b.ID); err == nil || errors.Is(err, worker.ErrNoBeneficiary) {
		t.Fatalf("a wrong key is an error that needs a person, not 'no beneficiary': %v", err)
	}

	// A salary arrives: the webhook splits it by these rules.
	salary, err := postgres.CreateUserAccount(f.ctx, f.pool, uid, postgres.AccountSalary)
	must(t, err)
	inFlight, err := postgres.CreateUserAccount(f.ctx, f.pool, uid, postgres.AccountInFlight)
	must(t, err)
	_, err = postgres.PSPAccountID(f.ctx, f.pool)
	must(t, err)
	parser := hepaidevent.Parser()
	clock := fixedNow(time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC))
	wh := webhook.NewService(parser, postgres.NewWebhookStore(f.pool), f.rules,
		split.NewService(postgres.NewSplitStore(f.pool), clock), clock).WithEligibility(f.tracker)
	txRef := "TXN-" + f.uuid(t)
	body := hepaidevent.PayIn(txRef, txRef, uid, 60_000_000)
	res, err := wh.Handle(f.ctx, body, hepaidevent.Sign(body))
	must(t, err)
	if res.ExecutionID == "" {
		t.Fatalf("%+v", res)
	}
	for acct, want := range map[string]int64{salary: 300_000, inFlight: 100_000, w.ID: 200_000} {
		got, err := postgres.AccountBalance(f.ctx, f.pool, acct)
		must(t, err)
		if got != money.Kobo(want*koboPerNaira) {
			t.Fatalf("account %s: %d", acct, got)
		}
	}
	views, err := f.svc.ListWallets(f.ctx, p)
	must(t, err)
	if len(views) != 1 || views[0].Balance != money.Kobo(200_000*koboPerNaira) {
		t.Fatalf("%+v", views)
	}

	// The wallet holds money and a rule points at it, so it cannot be deleted.
	var ce *catalog.ConflictError
	if err := f.svc.DeleteWallet(f.ctx, p, w.ID); !errors.As(err, &ce) {
		t.Fatalf("%v", err)
	}
	// The beneficiary has a transfer in flight and a rule.
	if err := f.svc.DeleteBeneficiary(f.ctx, p, b.ID); !errors.As(err, &ce) {
		t.Fatalf("%v", err)
	}
	if err := f.svc.DeleteRule(f.ctx, p, rb.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.DeleteBeneficiary(f.ctx, p, b.ID); !errors.As(err, &ce) || ce.Reason != "a transfer to this beneficiary is still in progress" {
		t.Fatalf("a pending transfer blocks deletion: %v", err)
	}
	// The line is still sendable after the rule is gone.
	if _, err := f.resolver.Resolve(f.ctx, uid, b.ID); err != nil {
		t.Fatal(err)
	}

	for _, a := range []string{"beneficiary_added", "rule_created", "rule_activated", "rule_deleted"} {
		if n := f.count(t, `SELECT count(*) FROM audit_log WHERE actor_id=$1 AND action=$2`, uid, a); n == 0 {
			t.Fatalf("no %s event", a)
		}
	}
}

func mustCipher(t *testing.T, key string) *secret.Cipher {
	c, err := secret.New([]byte(key))
	must(t, err)
	return c
}

func TestCatalogOwnershipAndKYCOnPostgres(t *testing.T) {
	f := newCatFixture(t)
	owner, thief := f.approved(t), f.approved(t)
	w := f.wallet(t, owner, "Mine")
	b := f.ben(t, owner, "Mine")
	r := f.rule(t, owner, catalog.RuleInput{Name: "r", DestinationType: allocation.DestinationWallet, DestinationID: w.ID,
		Method: allocation.MethodFixed, Amount: 100, Priority: 1})

	// Every route to someone else's thing looks like "not found".
	if _, err := f.svc.UpdateWallet(f.ctx, thief, w.ID, catalog.WalletInput{Name: "x", Category: catalog.WalletRent}); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if err := f.svc.DeleteBeneficiary(f.ctx, thief, b.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if _, err := f.svc.ActivateRule(f.ctx, thief, r.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if _, err := f.svc.CreateRule(f.ctx, thief, catalog.RuleInput{Name: "steal", DestinationType: allocation.DestinationWallet, DestinationID: w.ID,
		Method: allocation.MethodFixed, Amount: 1, Priority: 1}); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if n := f.count(t, `SELECT count(*) FROM audit_log WHERE actor_id=$1 AND action=$2`, thief.UserID, access.AuditDeniedOwnership); n != 4 {
		t.Fatalf("%d ownership denials audited, want 4", n)
	}

	// The database refuses what the service would: a rule on another user's wallet.
	_, err := f.pool.Exec(f.ctx, `INSERT INTO split_rules (user_id, name, wallet_id, method, amount_kobo, priority) VALUES ($1,'x',$2,'fixed',1,1)`, thief.UserID, w.ID)
	wantConstraint(t, err, "23503", "split_rules_wallet_owner_fkey")

	// An unapproved user may configure, but not activate (direct service call, no UI involved).
	u := f.unapproved(t)
	uw := f.wallet(t, u, "Pot")
	ur := f.rule(t, u, catalog.RuleInput{Name: "r", DestinationType: allocation.DestinationWallet, DestinationID: uw.ID,
		Method: allocation.MethodFixed, Amount: 100, Priority: 1})
	var ke *access.KYCRequiredError
	if _, err := f.svc.ActivateRule(f.ctx, u, ur.ID); !errors.As(err, &ke) || ke.Status != kyc.NotStarted {
		t.Fatalf("%v", err)
	}
	if live, _ := f.rules.ActiveRules(f.ctx, u.UserID); len(live) != 0 {
		t.Fatal("an unapproved user's rule went live")
	}
}

// Two simultaneous activations that together exceed 100% must not both succeed.
func TestCatalogConcurrentActivationsRespectTheLimit(t *testing.T) {
	f := newCatFixture(t)
	for round := 0; round < 5; round++ {
		p := f.approved(t)
		var ids []string
		for i, name := range []string{"A", "B"} {
			w := f.wallet(t, p, name)
			r := f.rule(t, p, catalog.RuleInput{Name: name, DestinationType: allocation.DestinationWallet, DestinationID: w.ID,
				Method: allocation.MethodPercentage, BPS: 6000, Priority: i + 1})
			ids = append(ids, r.ID)
		}
		var wg sync.WaitGroup
		results := make(chan error, 2)
		for _, id := range ids {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				_, err := f.svc.ActivateRule(context.Background(), p, id)
				results <- err
			}(id)
		}
		wg.Wait()
		close(results)
		ok, refused := 0, 0
		for err := range results {
			var ce *catalog.ConflictError
			switch {
			case err == nil:
				ok++
			case errors.As(err, &ce):
				refused++
			default:
				t.Fatal(err)
			}
		}
		if ok != 1 || refused != 1 {
			t.Fatalf("round %d: %d activated, %d refused; two 60%% rules must not both go live", round, ok, refused)
		}
		if live, _ := f.rules.ActiveRules(f.ctx, p.UserID); len(live) != 1 {
			t.Fatalf("round %d: %d live rules", round, len(live))
		}
	}
}

func TestCatalogTablesRefuseWhatTheyShould(t *testing.T) {
	f := newCatFixture(t)
	p := f.approved(t)
	w := f.wallet(t, p, "Pot")
	b := f.ben(t, p, "Mama")
	r := f.rule(t, p, catalog.RuleInput{Name: "r", DestinationType: allocation.DestinationWallet, DestinationID: w.ID,
		Method: allocation.MethodFixed, Amount: 100, Priority: 1})
	tests := []struct {
		name, sql string
		args      []any
		code, con string
	}{
		{"delete a wallet", `DELETE FROM wallets WHERE id=$1`, []any{w.ID}, "23001", ""},
		{"delete a beneficiary", `DELETE FROM beneficiaries WHERE id=$1`, []any{b.ID}, "23001", ""},
		{"delete a rule", `DELETE FROM split_rules WHERE id=$1`, []any{r.ID}, "23001", ""},
		{"store a plain account number", `UPDATE beneficiaries SET account_number_enc='0123456789' WHERE id=$1`, []any{b.ID}, "23514", "beneficiaries_account_number_enc_check"},
		{"move a wallet to another user", `UPDATE wallets SET user_id=$2 WHERE id=$1`, []any{w.ID, f.uuid(t)}, "23514", "catalog_identity_immutable"},
		{"un-delete", `UPDATE split_rules SET deleted_at=NULL WHERE id=$1`, []any{r.ID}, "", ""},
	}
	for _, tc := range tests[:5] {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.pool.Exec(f.ctx, tc.sql, tc.args...)
			if err == nil {
				t.Fatal("must be refused")
			}
			if tc.con != "" {
				wantConstraint(t, err, tc.code, tc.con)
			}
		})
	}
	// Deleting through the service sets deleted_at once; it cannot be cleared.
	must(t, f.svc.DeleteRule(f.ctx, p, r.ID))
	if _, err := f.pool.Exec(f.ctx, tests[5].sql, tests[5].args...); err == nil {
		t.Fatal("a deleted row must stay deleted")
	}
}

// bankNames is a name enquiry that knows one account.
type bankNames struct{}

func (bankNames) ResolveAccount(_ context.Context, bank, number string) (string, error) {
	switch {
	case bank == "058" && number == "0123456789":
		return "ADA OBI", nil
	case bank == "058" && number == "9876543210":
		return "ADA OBI NEW", nil
	}
	return "", payment.ErrAccountNotFound
}

// An id that is not a uuid (/rules/null) matches nothing: it is "not found",
// never an internal error.
func TestCatalogIdsThatAreNotUUIDsAreNotFound(t *testing.T) {
	f := newCatFixture(t)
	p := f.approved(t)
	for _, id := range []string{"null", "", "123", "not-a-uuid", "00000000-0000-0000-0000-000000000000"} {
		if _, err := f.svc.ActivateRule(f.ctx, p, id); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("activate rule %q: %v, want ErrNotFound", id, err)
		}
		if _, err := f.svc.PauseRule(f.ctx, p, id); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("pause rule %q: %v, want ErrNotFound", id, err)
		}
		if err := f.svc.DeleteWallet(f.ctx, p, id); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("delete wallet %q: %v, want ErrNotFound", id, err)
		}
		if err := f.svc.DeleteBeneficiary(f.ctx, p, id); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("delete beneficiary %q: %v, want ErrNotFound", id, err)
		}
	}
}

// The email that warns about a changed account must land in the real outbox,
// in the same transaction as the change, so the worker will send it.
func TestABankDetailChangeQueuesItsEmailInTheSameTransaction(t *testing.T) {
	f := newCatFixture(t)
	p := f.approved(t)
	b, err := f.svc.CreateBeneficiary(f.ctx, p, catalog.BeneficiaryInput{Name: "Mama", Category: catalog.BenFamily,
		BankCode: "058", BankName: "GTBank", AccountNumber: "0123456789", AccountName: "ADA OBI"})
	must(t, err)

	queued := func() int {
		var n int
		must(t, f.pool.QueryRow(f.ctx,
			`SELECT count(*) FROM outbox_messages WHERE topic = $1 AND payload->>'user_id' = $2
			   AND payload->>'template' = $3`, catalog.TopicEmail, p.UserID, catalog.TemplateBeneficiaryChanged).Scan(&n))
		return n
	}
	if n := queued(); n != 0 {
		t.Fatalf("%d queued before the change", n)
	}

	in := catalog.BeneficiaryInput{Name: "Mama", Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank",
		AccountNumber: "9876543210", AccountName: "ignored"}
	if _, err := f.svc.UpdateBeneficiary(f.ctx, p, b.ID, in); err != nil {
		t.Fatal(err)
	}
	if n := queued(); n != 1 {
		t.Fatalf("%d queued after the change", n)
	}

	// A refused change writes neither the new details nor an email.
	in.AccountNumber = "0000000000"
	if _, err := f.svc.UpdateBeneficiary(f.ctx, p, b.ID, in); err == nil {
		t.Fatal("an unresolvable account was accepted")
	}
	if n := queued(); n != 1 {
		t.Fatalf("%d queued after a refused change", n)
	}
}

// The wallet detail reads the real ledger: what splits put in, what was moved
// back, and a balance that always equals the first minus the second.
func TestWalletDetailReadsTheLedger(t *testing.T) {
	f := newCatFixture(t)
	p := f.approved(t)
	w, err := f.svc.CreateWallet(f.ctx, p, catalog.WalletInput{Name: "Rent pot", Category: catalog.WalletRent, Target: 100_000})
	must(t, err)
	salary, err := postgres.CreateUserAccount(f.ctx, f.pool, p.UserID, postgres.AccountSalary)
	must(t, err)
	psp, err := postgres.PSPAccountID(f.ctx, f.pool)
	must(t, err)

	detail := func() catalog.WalletDetail {
		t.Helper()
		d, err := f.svc.GetWallet(f.ctx, p, w.ID)
		must(t, err)
		got, err := postgres.AccountBalance(f.ctx, f.pool, w.ID)
		must(t, err)
		if d.Balance != got || d.Balance != d.Allocated-d.MovedBack {
			t.Fatalf("balance %d, ledger %d, allocated %d, moved back %d", d.Balance, got, d.Allocated, d.MovedBack)
		}
		return d
	}
	post := func(ref string, event postgres.Event, postings []ledger.Posting) {
		t.Helper()
		must(t, postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error { return postgres.PostJournal(f.ctx, tx, ref, event, postings) }))
	}

	if d := detail(); d.Balance != 0 || d.Allocated != 0 || d.MovedBack != 0 || d.Rule != nil {
		t.Fatalf("a new wallet starts empty: %+v", d)
	}

	payIn, err := ledger.PayIn(psp, salary, 100_000)
	must(t, err)
	post("wd-payin-"+p.UserID, postgres.EventPayIn, payIn)
	alloc, err := ledger.AllocateToWallet(salary, w.ID, 60_000)
	must(t, err)
	post("wd-alloc1-"+p.UserID, postgres.EventWalletAllocation, alloc)
	if d := detail(); d.Balance != 60_000 || d.Allocated != 60_000 || d.MovedBack != 0 {
		t.Fatalf("after one split: %+v", d)
	}
	if bps, ok := detail().TargetProgressBPS(); !ok || bps != 6_000 {
		t.Fatalf("progress %d %v", bps, ok)
	}

	// Move some back: allocated stays, moved back and the balance change. A retry
	// of the same request changes nothing.
	moves := postgres.NewWalletMoveStore(f.pool)
	for i := 0; i < 2; i++ {
		_, err := moves.Move(f.ctx, p.UserID, w.ID, "detail-key-0001", 25_000)
		must(t, err)
	}
	if d := detail(); d.Balance != 35_000 || d.Allocated != 60_000 || d.MovedBack != 25_000 {
		t.Fatalf("after a move and its retry: %+v", d)
	}

	// A second split adds to allocated only.
	alloc2, err := ledger.AllocateToWallet(salary, w.ID, 10_000)
	must(t, err)
	post("wd-alloc2-"+p.UserID, postgres.EventWalletAllocation, alloc2)
	if d := detail(); d.Balance != 45_000 || d.Allocated != 70_000 || d.MovedBack != 25_000 {
		t.Fatalf("after a second split: %+v", d)
	}

	// Another wallet of the same user has its own totals.
	other, err := f.svc.CreateWallet(f.ctx, p, catalog.WalletInput{Name: "Travel", Category: catalog.WalletTravel})
	must(t, err)
	od, err := f.svc.GetWallet(f.ctx, p, other.ID)
	must(t, err)
	if od.Balance != 0 || od.Allocated != 0 || od.MovedBack != 0 {
		t.Fatalf("totals leaked between wallets: %+v", od)
	}

	// Someone else's wallet, a wallet that does not exist and a value that is not
	// an id all look the same: not found.
	stranger := f.approved(t)
	for name, tc := range map[string]struct {
		who identity.Principal
		id  string
	}{"another user": {stranger, w.ID}, "unknown id": {p, "00000000-0000-0000-0000-000000000000"}, "not an id": {p, "null"}} {
		if _, err := f.svc.GetWallet(f.ctx, tc.who, tc.id); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The beneficiary detail reads the real database: the saved details with the
// account masked, the rule that pays it, and who may see it.
func TestBeneficiaryDetailReadsTheDatabase(t *testing.T) {
	f := newCatFixture(t)
	p := f.approved(t)
	b := f.ben(t, p, "Mum")

	d, err := f.svc.GetBeneficiary(f.ctx, p, b.ID)
	must(t, err)
	if d.ID != b.ID || d.Name != "Mum" || d.BankName != "GTBank" || d.AccountName != "ADA OBI" || d.MaskedAccount() != "******6789" ||
		d.Rule != nil || d.TransferInProgress {
		t.Fatalf("%+v", d)
	}

	other := f.ben(t, p, "Dad")
	f.rule(t, p, catalog.RuleInput{Name: "Dad", DestinationType: allocation.DestinationBeneficiary, DestinationID: other.ID,
		Method: allocation.MethodFixed, Amount: 500_000, Priority: 2})
	r := f.rule(t, p, catalog.RuleInput{Name: "Mum", DestinationType: allocation.DestinationBeneficiary, DestinationID: b.ID,
		Method: allocation.MethodFixed, Amount: 1_000_000, Priority: 1})
	d, err = f.svc.GetBeneficiary(f.ctx, p, b.ID)
	must(t, err)
	if d.Rule == nil || d.Rule.ID != r.ID {
		t.Fatalf("the rule for this beneficiary, not the other one: %+v", d.Rule)
	}

	// Someone else's beneficiary, one that does not exist and a value that is not
	// an id all look the same: not found.
	stranger := f.approved(t)
	for name, tc := range map[string]struct {
		who identity.Principal
		id  string
	}{"another user": {stranger, b.ID}, "unknown id": {p, "00000000-0000-0000-0000-000000000000"}, "not an id": {p, "null"}} {
		if _, err := f.svc.GetBeneficiary(f.ctx, tc.who, tc.id); !errors.Is(err, access.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// Once removed it is gone from the detail view too.
	spare := f.ben(t, p, "Aunt")
	must(t, f.svc.DeleteBeneficiary(f.ctx, p, spare.ID))
	if _, err := f.svc.GetBeneficiary(f.ctx, p, spare.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("a deleted beneficiary: %v", err)
	}
}
