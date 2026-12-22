package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/audit"
	"paysplit/internal/catalog"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/secret"
	"paysplit/internal/testutil/catstore"
)

const naira = money.Kobo(100)

type kycFake struct{ status kyc.Status }

func (k *kycFake) Status(context.Context, string) (kyc.Status, error) { return k.status, nil }

type sink struct{ events []identity.AuditEvent }

func (s *sink) Audit(_ context.Context, e identity.AuditEvent) error {
	s.events = append(s.events, e)
	return nil
}

func (s *sink) actions() []string {
	var out []string
	for _, e := range s.events {
		out = append(out, e.Action)
	}
	return out
}

// namesFake is the bank's name enquiry. Unknown accounts are "not found"; down
// makes every call fail the way a provider outage does.
type namesFake struct {
	names map[string]string // bankCode+"/"+number -> name
	down  bool
	calls int
}

func (n *namesFake) ResolveAccount(_ context.Context, bank, number string) (string, error) {
	n.calls++
	if n.down {
		return "", errors.New("provider timeout")
	}
	if name, ok := n.names[bank+"/"+number]; ok {
		return name, nil
	}
	return "", payment.ErrAccountNotFound
}

type env struct {
	names *namesFake
	db    *catstore.DB
	svc   *catalog.Service
	kyc   *kycFake
	log   *sink
	me    identity.Principal
}

func newEnv(t *testing.T) *env {
	t.Helper()
	c, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	db, k, log := catstore.New(), &kycFake{status: kyc.Approved}, &sink{}
	n := 0
	names := &namesFake{names: map[string]string{"058/0123456789": "ADA  OBI", "058/9876543210": "ADA OBI NEW", "044/9876543210": "OTHER PERSON"}}
	return &env{names: names, db: db, kyc: k, log: log, me: identity.Principal{UserID: "u1", SessionID: "s", EmailVerified: true},
		svc: &catalog.Service{Store: db, Cipher: c, Guard: access.Guard{KYC: k, Audit: log}, Audit: audit.Recorder{Sink: log}, Names: names,
			NewID: func() string { n++; return "ben-" + string(rune('0'+n)) }}}
}

func (e *env) as(user string) identity.Principal {
	return identity.Principal{UserID: user, SessionID: "s", EmailVerified: true}
}

func (e *env) wallet(t *testing.T, p identity.Principal, name string) catalog.Wallet {
	t.Helper()
	w, err := e.svc.CreateWallet(context.Background(), p, catalog.WalletInput{Name: name, Category: catalog.WalletSavings})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func (e *env) ben(t *testing.T, p identity.Principal, name string) catalog.Beneficiary {
	t.Helper()
	b, err := e.svc.CreateBeneficiary(context.Background(), p, catalog.BeneficiaryInput{Name: name, Category: catalog.BenFamily,
		BankCode: "058", BankName: "GTBank", AccountNumber: "0123456789", AccountName: "ADA OBI"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func fixed(dest allocation.DestinationType, id string, naira_ int64, prio int) catalog.RuleInput {
	return catalog.RuleInput{Name: "r-" + id, DestinationType: dest, DestinationID: id, Method: allocation.MethodFixed,
		Amount: naira_ * int64(naira), Priority: prio}
}

func pct(dest allocation.DestinationType, id string, bps, prio int) catalog.RuleInput {
	return catalog.RuleInput{Name: "p-" + id, DestinationType: dest, DestinationID: id, Method: allocation.MethodPercentage, BPS: bps, Priority: prio}
}

func fields(t *testing.T, err error) map[string]string {
	t.Helper()
	var ve *identity.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want a validation error, got %v", err)
	}
	return ve.Fields
}

func TestWalletValidation(t *testing.T) {
	e := newEnv(t)
	tests := []struct {
		name  string
		in    catalog.WalletInput
		field string
	}{
		{"no name", catalog.WalletInput{Name: "  ", Category: catalog.WalletSavings}, "name"},
		{"long name", catalog.WalletInput{Name: strings.Repeat("a", 61), Category: catalog.WalletSavings}, "name"},
		{"bad category", catalog.WalletInput{Name: "x", Category: "holiday"}, "category"},
		{"negative target", catalog.WalletInput{Name: "x", Category: catalog.WalletRent, Target: -1}, "target"},
		{"long description", catalog.WalletInput{Name: "x", Category: catalog.WalletRent, Description: strings.Repeat("d", 501)}, "description"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.CreateWallet(context.Background(), e.me, tc.in)
			if _, ok := fields(t, err)[tc.field]; !ok {
				t.Fatalf("no error on %q: %v", tc.field, err)
			}
		})
	}
	if _, err := e.svc.CreateWallet(context.Background(), identity.Principal{}, catalog.WalletInput{Name: "x", Category: catalog.WalletRent}); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("%v", err)
	}
}

func TestWalletLifecycleAndOwnership(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w := e.wallet(t, e.me, "Rent pot")
	e.db.SetBalance(w.ID, 5*naira)

	views, err := e.svc.ListWallets(ctx, e.me)
	if err != nil || len(views) != 1 || views[0].Balance != 5*naira {
		t.Fatalf("%+v %v", views, err)
	}
	if v, _ := e.svc.ListWallets(ctx, e.as("u2")); len(v) != 0 {
		t.Fatal("another user must not see the wallet")
	}

	// Someone else's wallet looks missing, for update and delete, and is audited.
	if _, err := e.svc.UpdateWallet(ctx, e.as("u2"), w.ID, catalog.WalletInput{Name: "mine now", Category: catalog.WalletBills}); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.DeleteWallet(ctx, e.as("u2"), w.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if e.db.Wallet(w.ID).Name != "Rent pot" || e.db.Deleted(w.ID) {
		t.Fatal("a refused request changed the wallet")
	}
	if n := countAction(e.log, access.AuditDeniedOwnership); n != 2 {
		t.Fatalf("%d ownership denials audited", n)
	}

	got, err := e.svc.UpdateWallet(ctx, e.me, w.ID, catalog.WalletInput{Name: "Rent", Category: catalog.WalletRent, Target: 100 * int64(naira)})
	if err != nil || got.Name != "Rent" || got.Target != 100*naira {
		t.Fatalf("%+v %v", got, err)
	}

	// FR-11: not while it holds money.
	var ce *catalog.ConflictError
	if err := e.svc.DeleteWallet(ctx, e.me, w.ID); !errors.As(err, &ce) {
		t.Fatalf("%v", err)
	}
	e.db.SetBalance(w.ID, 0)

	// Not while a rule points at it.
	r, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteWallet(ctx, e.me, w.ID); !errors.As(err, &ce) || !strings.Contains(ce.Reason, "rule") {
		t.Fatalf("%v", err)
	}
	if err := e.svc.DeleteRule(ctx, e.me, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.DeleteWallet(ctx, e.me, w.ID); err != nil || !e.db.Deleted(w.ID) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.DeleteWallet(ctx, e.me, w.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("a deleted wallet is gone: %v", err)
	}
}

func countAction(s *sink, a string) int {
	n := 0
	for _, x := range s.actions() {
		if x == a {
			n++
		}
	}
	return n
}

func TestBeneficiaryAccountNumberIsEncryptedAndMasked(t *testing.T) {
	e := newEnv(t)
	b := e.ben(t, e.me, "Mama")
	if b.AccountLast4 != "6789" || b.MaskedAccount() != "******6789" {
		t.Fatalf("%+v", b)
	}
	enc := e.db.Ciphertext(b.ID)
	if strings.Contains(enc, "0123456789") || !strings.HasPrefix(enc, "v1:") {
		t.Fatalf("stored value %q", enc)
	}
	c, _ := secret.New(make([]byte, 32))
	if got, err := c.Decrypt(enc, "beneficiary.account:"+b.ID); err != nil || got != "0123456789" {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := c.Decrypt(enc, "beneficiary.account:other"); err == nil {
		t.Fatal("the number must be bound to this beneficiary")
	}
	for _, ev := range e.log.events {
		for k, v := range ev.Metadata {
			if s, ok := v.(string); ok && (strings.Contains(s, "0123456789") || strings.Contains(k, "account_number")) {
				t.Fatalf("the audit log must not hold the number: %+v", ev)
			}
		}
	}
	if got := countAction(e.log, "beneficiary_added"); got != 1 {
		t.Fatalf("%d", got)
	}
}

func TestBeneficiaryValidation(t *testing.T) {
	e := newEnv(t)
	good := catalog.BeneficiaryInput{Name: "Mama", Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank", AccountNumber: "0123456789", AccountName: "ADA OBI"}
	mod := func(f func(*catalog.BeneficiaryInput)) catalog.BeneficiaryInput { in := good; f(&in); return in }
	tests := []struct {
		name  string
		in    catalog.BeneficiaryInput
		field string
	}{
		{"short account", mod(func(i *catalog.BeneficiaryInput) { i.AccountNumber = "012345678" }), "account_number"},
		{"letters in account", mod(func(i *catalog.BeneficiaryInput) { i.AccountNumber = "01234abcde" }), "account_number"},
		{"empty account on create", mod(func(i *catalog.BeneficiaryInput) { i.AccountNumber = "" }), "account_number"},
		{"no such account", mod(func(i *catalog.BeneficiaryInput) { i.AccountNumber = "1111111111" }), "account_number"},
		{"bad bank code", mod(func(i *catalog.BeneficiaryInput) { i.BankCode = "GTB" }), "bank_code"},
		{"bad category", mod(func(i *catalog.BeneficiaryInput) { i.Category = "friend" }), "category"},
		{"no name", mod(func(i *catalog.BeneficiaryInput) { i.Name = "" }), "name"},
		{"long narration", mod(func(i *catalog.BeneficiaryInput) { i.Narration = strings.Repeat("n", 101) }), "narration"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.CreateBeneficiary(context.Background(), e.me, tc.in)
			if _, ok := fields(t, err)[tc.field]; !ok {
				t.Fatalf("no error on %q: %v", tc.field, err)
			}
		})
	}
}

func TestBeneficiaryUpdateKeepsOrReplacesTheNumber(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.ben(t, e.me, "Mama")
	before := e.db.Ciphertext(b.ID)
	calls := e.names.calls

	// Same bank, no new number: nothing to check, the stored name stays.
	in := catalog.BeneficiaryInput{Name: "Mum", Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank", AccountName: "FORGED", Narration: "rent"}
	got, err := e.svc.UpdateBeneficiary(ctx, e.me, b.ID, in)
	if err != nil || got.Name != "Mum" || got.AccountLast4 != "6789" || got.AccountName != "ADA OBI" || e.db.Ciphertext(b.ID) != before || e.names.calls != calls {
		t.Fatalf("%+v %v calls=%d", got, err, e.names.calls)
	}
	// New number: the bank is asked again and its name replaces the old one.
	in.AccountNumber = "9876543210"
	got, err = e.svc.UpdateBeneficiary(ctx, e.me, b.ID, in)
	if err != nil || got.AccountLast4 != "3210" || got.AccountName != "ADA OBI NEW" || e.db.Ciphertext(b.ID) == before {
		t.Fatalf("%+v %v", got, err)
	}
	c, _ := secret.New(make([]byte, 32))
	if n, err := c.Decrypt(e.db.Ciphertext(b.ID), "beneficiary.account:"+b.ID); err != nil || n != "9876543210" {
		t.Fatalf("%q %v", n, err)
	}
	// Another user cannot touch it, and is not told whether it exists.
	if _, err := e.svc.UpdateBeneficiary(ctx, e.as("u2"), b.ID, in); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
}

func TestBeneficiaryNameComesFromTheBankNotTheClient(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	in := catalog.BeneficiaryInput{Name: "Mama", Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank", AccountNumber: "0123456789", AccountName: "SOMEONE ELSE"}
	b, err := e.svc.CreateBeneficiary(ctx, e.me, in)
	if err != nil || b.AccountName != "ADA OBI" {
		t.Fatalf("the bank's name (spaces collapsed) must win: %+v %v", b, err)
	}
}

func TestBeneficiaryNeedsTheBankToAnswer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	good := e.ben(t, e.me, "Mama")
	in := catalog.BeneficiaryInput{Name: "Pa", Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank", AccountNumber: "0123456789"}

	e.names.down = true
	if _, err := e.svc.CreateBeneficiary(ctx, e.me, in); !errors.Is(err, catalog.ErrNameEnquiryUnavailable) {
		t.Fatalf("an outage is not 'no such account': %v", err)
	}
	if got, _ := e.svc.ListBeneficiaries(ctx, e.me); len(got) != 1 {
		t.Fatalf("nothing is saved when the bank cannot answer: %d", len(got))
	}
	in.AccountNumber = "9876543210"
	if _, err := e.svc.UpdateBeneficiary(ctx, e.me, good.ID, in); !errors.Is(err, catalog.ErrNameEnquiryUnavailable) {
		t.Fatalf("%v", err)
	}
	e.names.down = false

	// An unknown account is a validation error, not an outage.
	in.AccountNumber = "1111111111"
	_, err := e.svc.UpdateBeneficiary(ctx, e.me, good.ID, in)
	if _, ok := fields(t, err)["account_number"]; !ok {
		t.Fatalf("%v", err)
	}
	// A changed bank needs the number again: the stored one is never echoed.
	in.AccountNumber, in.BankCode = "", "044"
	_, err = e.svc.UpdateBeneficiary(ctx, e.me, good.ID, in)
	if _, ok := fields(t, err)["account_number"]; !ok {
		t.Fatalf("%v", err)
	}
	// With the number it is checked at the new bank.
	in.AccountNumber = "9876543210"
	got, err := e.svc.UpdateBeneficiary(ctx, e.me, good.ID, in)
	if err != nil || got.AccountName != "OTHER PERSON" || got.BankCode != "044" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestBeneficiaryAccountCannotChangeWhileATransferIsPending(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.ben(t, e.me, "Mama")
	e.db.SetPending(b.ID, true)
	in := catalog.BeneficiaryInput{Name: "Mum", Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank", AccountNumber: "9876543210"}
	var ce *catalog.ConflictError
	if _, err := e.svc.UpdateBeneficiary(ctx, e.me, b.ID, in); !errors.As(err, &ce) || !strings.Contains(ce.Reason, "in progress") {
		t.Fatalf("%v", err)
	}
	// Renaming does not redirect money, so it is still allowed.
	in.AccountNumber = ""
	if got, err := e.svc.UpdateBeneficiary(ctx, e.me, b.ID, in); err != nil || got.Name != "Mum" || got.AccountName != "ADA OBI" {
		t.Fatalf("%+v %v", got, err)
	}
	e.db.SetPending(b.ID, false)
	in.AccountNumber = "9876543210"
	if got, err := e.svc.UpdateBeneficiary(ctx, e.me, b.ID, in); err != nil || got.AccountName != "ADA OBI NEW" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestBeneficiaryWithoutAResolverIsRefused(t *testing.T) {
	e := newEnv(t)
	e.svc.Names = nil
	in := catalog.BeneficiaryInput{Name: "Mama", Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank", AccountNumber: "0123456789"}
	if _, err := e.svc.CreateBeneficiary(context.Background(), e.me, in); !errors.Is(err, catalog.ErrNameEnquiryUnavailable) {
		t.Fatalf("%v", err)
	}
}

func TestBeneficiaryDeleteRules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.ben(t, e.me, "Mama")
	var ce *catalog.ConflictError
	r, _ := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationBeneficiary, b.ID, 10, 1))
	if err := e.svc.DeleteBeneficiary(ctx, e.me, b.ID); !errors.As(err, &ce) {
		t.Fatalf("a rule still uses it: %v", err)
	}
	_ = e.svc.DeleteRule(ctx, e.me, r.ID)
	e.db.SetPending(b.ID, true)
	if err := e.svc.DeleteBeneficiary(ctx, e.me, b.ID); !errors.As(err, &ce) || !strings.Contains(ce.Reason, "in progress") {
		t.Fatalf("a transfer is pending: %v", err)
	}
	e.db.SetPending(b.ID, false)
	if err := e.svc.DeleteBeneficiary(ctx, e.as("u2"), b.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.DeleteBeneficiary(ctx, e.me, b.ID); err != nil || !e.db.Deleted(b.ID) {
		t.Fatalf("%v", err)
	}
}

func TestRuleValidation(t *testing.T) {
	e := newEnv(t)
	w := e.wallet(t, e.me, "Savings")
	base := fixed(allocation.DestinationWallet, w.ID, 100, 1)
	mod := func(f func(*catalog.RuleInput)) catalog.RuleInput { in := base; f(&in); return in }
	tests := []struct {
		name  string
		in    catalog.RuleInput
		field string
	}{
		{"zero amount", mod(func(i *catalog.RuleInput) { i.Amount = 0 }), "amount"},
		{"negative amount", mod(func(i *catalog.RuleInput) { i.Amount = -5 }), "amount"},
		{"fixed with percentage", mod(func(i *catalog.RuleInput) { i.BPS = 10 }), "percentage"},
		{"percentage 0", mod(func(i *catalog.RuleInput) { i.Method, i.Amount, i.BPS = allocation.MethodPercentage, 0, 0 }), "percentage"},
		{"percentage over 100", mod(func(i *catalog.RuleInput) { i.Method, i.Amount, i.BPS = allocation.MethodPercentage, 0, 10001 }), "percentage"},
		{"percentage with amount", mod(func(i *catalog.RuleInput) { i.Method, i.BPS = allocation.MethodPercentage, 1000 }), "amount"},
		{"unknown method", mod(func(i *catalog.RuleInput) { i.Method = "half" }), "method"},
		{"priority 0", mod(func(i *catalog.RuleInput) { i.Priority = 0 }), "priority"},
		{"priority 11", mod(func(i *catalog.RuleInput) { i.Priority = 11 }), "priority"},
		{"no name", mod(func(i *catalog.RuleInput) { i.Name = "" }), "name"},
		{"no destination", mod(func(i *catalog.RuleInput) { i.DestinationID = "" }), "destination_id"},
		{"bad destination type", mod(func(i *catalog.RuleInput) { i.DestinationType = "cash" }), "destination_type"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.svc.CreateRule(context.Background(), e.me, tc.in)
			if _, ok := fields(t, err)[tc.field]; !ok {
				t.Fatalf("no error on %q: %v", tc.field, err)
			}
		})
	}
	if e.db.CountRules() != 0 {
		t.Fatal("a refused rule was stored")
	}
}

func TestRuleCanOnlyPointAtYourOwnDestinations(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	theirWallet := e.wallet(t, e.as("u2"), "Theirs")
	theirBen := e.ben(t, e.as("u2"), "Theirs")
	for _, in := range []catalog.RuleInput{
		fixed(allocation.DestinationWallet, theirWallet.ID, 10, 1),
		fixed(allocation.DestinationBeneficiary, theirBen.ID, 10, 1),
		fixed(allocation.DestinationWallet, "no-such-wallet", 10, 1),
	} {
		if _, err := e.svc.CreateRule(ctx, e.me, in); !errors.Is(err, access.ErrNotFound) {
			t.Fatalf("%+v: %v", in, err)
		}
	}
	if e.db.CountRules() != 0 {
		t.Fatal("a rule was stored for a foreign destination")
	}
}

func TestOneRulePerDestination(t *testing.T) {
	e := newEnv(t)
	w := e.wallet(t, e.me, "Savings")
	if _, err := e.svc.CreateRule(context.Background(), e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1)); err != nil {
		t.Fatal(err)
	}
	var ce *catalog.ConflictError
	if _, err := e.svc.CreateRule(context.Background(), e.me, fixed(allocation.DestinationWallet, w.ID, 20, 2)); !errors.As(err, &ce) {
		t.Fatalf("%v", err)
	}
}

func TestActivationNeedsVerifiedEmailAndApprovedKYC(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w := e.wallet(t, e.me, "Savings")
	r, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1))
	if err != nil || r.Status != catalog.RuleDraft {
		t.Fatalf("drafts need no KYC: %+v %v", r, err)
	}
	for _, s := range []kyc.Status{kyc.NotStarted, kyc.InProgress, kyc.PendingReview, kyc.ActionRequired, kyc.Rejected, kyc.ReverificationRequired} {
		e.kyc.status = s
		var ke *access.KYCRequiredError
		if _, err := e.svc.ActivateRule(ctx, e.me, r.ID); !errors.As(err, &ke) || ke.Status != s {
			t.Fatalf("%s: %v", s, err)
		}
		if e.db.Rule(r.ID).Status != catalog.RuleDraft {
			t.Fatalf("%s: rule went live", s)
		}
	}
	e.kyc.status = kyc.Approved
	unverified := identity.Principal{UserID: "u1", EmailVerified: false}
	if _, err := e.svc.ActivateRule(ctx, unverified, r.ID); !errors.Is(err, identity.ErrEmailNotVerified) {
		t.Fatalf("%v", err)
	}
	got, err := e.svc.ActivateRule(ctx, e.me, r.ID)
	if err != nil || got.Status != catalog.RuleActive || e.db.Rule(r.ID).Status != catalog.RuleActive {
		t.Fatalf("%+v %v", got, err)
	}
	// Again: no change, no second audit event.
	if _, err := e.svc.ActivateRule(ctx, e.me, r.ID); err != nil {
		t.Fatal(err)
	}
	if n := countAction(e.log, "rule_activated"); n != 1 {
		t.Fatalf("%d activation events", n)
	}
}

func TestActivationChecksTheWholeLiveSet(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w1, w2, w3 := e.wallet(t, e.me, "A"), e.wallet(t, e.me, "B"), e.wallet(t, e.me, "C")
	create := func(in catalog.RuleInput) catalog.Rule {
		r, err := e.svc.CreateRule(ctx, e.me, in)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	var ce *catalog.ConflictError

	// Percentages: 60% + 50% > 100%.
	p1 := create(pct(allocation.DestinationWallet, w1.ID, 6000, 1))
	p2 := create(pct(allocation.DestinationWallet, w2.ID, 5000, 2))
	if _, err := e.svc.ActivateRule(ctx, e.me, p1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ActivateRule(ctx, e.me, p2.ID); !errors.As(err, &ce) || !strings.Contains(ce.Reason, "100%") {
		t.Fatalf("%v", err)
	}
	if e.db.Rule(p2.ID).Status == catalog.RuleActive {
		t.Fatal("the rejected rule went live")
	}

	// Amounts against the last salary: 60% of 100,000 = 60,000; 50,000 more fits, 50,001 does not.
	e.db.SetLastSalary("u1", 100_000*naira)
	f := create(fixed(allocation.DestinationWallet, w3.ID, 40_001, 3))
	if _, err := e.svc.ActivateRule(ctx, e.me, f.ID); !errors.As(err, &ce) || !strings.Contains(ce.Reason, "salary") {
		t.Fatalf("%v", err)
	}
	if _, err := e.svc.UpdateRule(ctx, e.me, f.ID, fixed(allocation.DestinationWallet, w3.ID, 40_000, 3)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ActivateRule(ctx, e.me, f.ID); err != nil {
		t.Fatalf("exactly the whole salary must fit: %v", err)
	}

	// Editing a live rule re-checks the set.
	if _, err := e.svc.UpdateRule(ctx, e.me, p1.ID, pct(allocation.DestinationWallet, w1.ID, 6001, 1)); !errors.As(err, &ce) {
		t.Fatalf("a live edit must be re-validated: %v", err)
	}
	if e.db.Rule(p1.ID).BPS != 6000 {
		t.Fatal("a refused edit changed the rule")
	}

	// Pausing frees the room, and needs no KYC.
	e.kyc.status = kyc.Rejected
	if _, err := e.svc.PauseRule(ctx, e.me, f.ID); err != nil {
		t.Fatalf("pausing must always be allowed: %v", err)
	}
	if got := e.db.Rule(f.ID).Status; got != catalog.RulePaused {
		t.Fatal(got)
	}
}

func TestRuleOwnershipAndAudit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w := e.wallet(t, e.me, "Savings")
	r, _ := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1))
	other := e.as("u2")
	if _, err := e.svc.ActivateRule(ctx, other, r.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if _, err := e.svc.PauseRule(ctx, other, r.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if _, err := e.svc.UpdateRule(ctx, other, r.ID, fixed(allocation.DestinationWallet, w.ID, 99, 1)); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if err := e.svc.DeleteRule(ctx, other, r.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	if got := e.db.Rule(r.ID); got.Status != catalog.RuleDraft || got.Amount != 10*naira || e.db.Deleted(r.ID) {
		t.Fatalf("a foreign request changed the rule: %+v", got)
	}
	if _, err := e.svc.ActivateRule(ctx, e.me, "missing"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("%v", err)
	}

	_, _ = e.svc.UpdateRule(ctx, e.me, r.ID, fixed(allocation.DestinationWallet, w.ID, 20, 1))
	_, _ = e.svc.ActivateRule(ctx, e.me, r.ID)
	_, _ = e.svc.PauseRule(ctx, e.me, r.ID)
	_ = e.svc.DeleteRule(ctx, e.me, r.ID)
	var got []string
	for _, a := range e.log.actions() {
		if !strings.HasPrefix(a, "access_denied") {
			got = append(got, a)
		}
	}
	want := []string{"rule_created", "rule_updated", "rule_activated", "rule_paused", "rule_deleted"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("audit trail %v, want %v", got, want)
	}
	for _, ev := range e.log.events {
		if ev.Action == "rule_activated" && ev.ActorID != "u1" {
			t.Fatalf("%+v", ev)
		}
	}
}

func TestUsersAreSerialisedOnWrites(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w := e.wallet(t, e.me, "Savings")
	r, _ := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1))
	before := e.db.Locks
	_, _ = e.svc.ActivateRule(ctx, e.me, r.ID)
	if e.db.Locks == before {
		t.Fatal("activation must take the per-user lock, or two activations could together break the 100% rule")
	}
}

func TestAuditFailureDoesNotUndoTheChange(t *testing.T) {
	e := newEnv(t)
	var failed []audit.Action
	e.svc.AuditFailed = func(a audit.Action, _ error) { failed = append(failed, a) }
	e.svc.Audit = audit.Recorder{Sink: failingSink{}}
	w := e.wallet(t, e.me, "Savings")
	r, err := e.svc.CreateRule(context.Background(), e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1))
	if err != nil || e.db.Rule(r.ID).ID == "" {
		t.Fatalf("%v", err)
	}
	if len(failed) != 1 || failed[0] != audit.RuleCreated {
		t.Fatalf("%v", failed)
	}
}

type failingSink struct{}

func (failingSink) Audit(context.Context, identity.AuditEvent) error { return errors.New("db down") }

// A stolen session can still point a beneficiary at another account. This is
// how the owner finds out: the email is queued in the same transaction as the
// change, so neither can happen without the other.
func TestABankDetailChangeQueuesAnEmailToTheOwner(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.ben(t, e.me, "Mama")
	if n := len(e.db.Outbox()); n != 0 {
		t.Fatalf("%d messages queued before any change", n)
	}

	// A change that leaves the money where it is: nothing to warn about.
	in := catalog.BeneficiaryInput{Name: "Mum", Category: catalog.BenFamily, BankCode: "058", BankName: "GTBank", Narration: "rent"}
	if _, err := e.svc.UpdateBeneficiary(ctx, e.me, b.ID, in); err != nil {
		t.Fatal(err)
	}
	if n := len(e.db.Outbox()); n != 0 {
		t.Fatalf("a rename queued %d messages", n)
	}

	// A new account number: warn.
	in.AccountNumber = "9876543210"
	if _, err := e.svc.UpdateBeneficiary(ctx, e.me, b.ID, in); err != nil {
		t.Fatal(err)
	}
	out := e.db.Outbox()
	if len(out) != 1 {
		t.Fatalf("%d messages queued", len(out))
	}
	if out[0].Topic != catalog.TopicEmail || !strings.HasPrefix(out[0].Key, "email:beneficiary_changed:") {
		t.Fatalf("%+v", out[0])
	}
	var job catalog.EmailJob
	if err := json.Unmarshal(out[0].Payload, &job); err != nil {
		t.Fatal(err)
	}
	if job.Template != catalog.TemplateBeneficiaryChanged || job.UserID != e.me.UserID ||
		job.Data["bank"] != "GTBank" || job.Data["account_last4"] != "3210" {
		t.Fatalf("%+v", job)
	}
	// The outbox is append-only, so it must not keep a person's name or a
	// whole account number.
	if s := string(out[0].Payload); strings.Contains(s, "Mum") || strings.Contains(s, "ADA OBI") || strings.Contains(s, "9876543210") {
		t.Fatalf("the queued payload holds personal data: %s", s)
	}

	// A change the bank refuses leaves nothing queued.
	in.BankCode, in.BankName, in.AccountNumber = "044", "Access", "0000000000"
	if _, err := e.svc.UpdateBeneficiary(ctx, e.me, b.ID, in); err == nil {
		t.Fatal("an unresolvable account was accepted")
	}
	if n := len(e.db.Outbox()); n != 1 {
		t.Fatalf("%d messages queued after a failed change", n)
	}
}

func TestWalletDetailCarriesTheLedgerTotalsAndTheLinkedRule(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w, err := e.svc.CreateWallet(ctx, e.me, catalog.WalletInput{Name: "Rent pot", Category: catalog.WalletRent, Target: int64(100 * naira)})
	if err != nil {
		t.Fatal(err)
	}
	e.db.SetBalance(w.ID, 35*naira)
	e.db.SetTotals(w.ID, 60*naira, 25*naira)

	d, err := e.svc.GetWallet(ctx, e.me, w.ID)
	if err != nil || d.ID != w.ID || d.Name != "Rent pot" || d.Balance != 35*naira || d.Allocated != 60*naira || d.MovedBack != 25*naira || d.Rule != nil {
		t.Fatalf("%+v %v", d, err)
	}
	if bps, ok := d.TargetProgressBPS(); !ok || bps != 3_500 {
		t.Fatalf("progress %d %v", bps, ok)
	}

	// The one rule that feeds this wallet is linked; a rule for another wallet is not.
	other := e.wallet(t, e.me, "Travel")
	if _, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationWallet, other.ID, 10, 2)); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1))
	if err != nil {
		t.Fatal(err)
	}
	d, err = e.svc.GetWallet(ctx, e.me, w.ID)
	if err != nil || d.Rule == nil || d.Rule.ID != r.ID {
		t.Fatalf("linked rule: %+v %v", d.Rule, err)
	}
}

func TestWalletDetailRefusals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w := e.wallet(t, e.me, "Rent pot")
	e.db.SetBalance(w.ID, 5*naira)

	if _, err := e.svc.GetWallet(ctx, identity.Principal{}, w.ID); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("no session: %v", err)
	}
	// Someone else's wallet and a missing one look the same, and a refusal is audited.
	before := len(e.log.events)
	if _, err := e.svc.GetWallet(ctx, e.as("u2"), w.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("another user's wallet: %v", err)
	}
	if len(e.log.events) != before+1 {
		t.Fatalf("the refused read was not audited: %v", e.log.actions())
	}
	if _, err := e.svc.GetWallet(ctx, e.me, "no-such-wallet"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("missing wallet: %v", err)
	}
	if err := e.svc.DeleteWallet(ctx, e.me, w.ID); err == nil {
		t.Fatal("a wallet holding money must not be deletable")
	}
	e.db.SetBalance(w.ID, 0)
	if err := e.svc.DeleteWallet(ctx, e.me, w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetWallet(ctx, e.me, w.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("a deleted wallet: %v", err)
	}
}

func TestTargetProgressBPS(t *testing.T) {
	tests := []struct {
		name            string
		target, balance money.Kobo
		want            int64
		shown           bool
	}{
		{"no target is not shown", 0, 5_000, 0, false},
		{"empty wallet", 100_000, 0, 0, true},
		{"a quarter", 100_000, 25_000, 2_500, true},
		{"rounds down, never up", 3, 1, 3_333, true},
		{"exactly the target", 100_000, 100_000, 10_000, true},
		{"over the target is not capped", 100_000, 150_000, 15_000, true},
		{"a tiny target does not overflow", 1, 1 << 62, 1<<63 - 1, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := catalog.WalletDetail{Wallet: catalog.Wallet{Target: tc.target}, WalletTotals: catalog.WalletTotals{Balance: tc.balance}}
			got, ok := d.TargetProgressBPS()
			if got != tc.want || ok != tc.shown {
				t.Fatalf("got %d %v, want %d %v", got, ok, tc.want, tc.shown)
			}
		})
	}
}

func TestBeneficiaryDetailShowsMaskedDetailsTheLinkedRuleAndTransferState(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.ben(t, e.me, "Mum")

	d, err := e.svc.GetBeneficiary(ctx, e.me, b.ID)
	if err != nil || d.ID != b.ID || d.Name != "Mum" || d.MaskedAccount() != b.MaskedAccount() || d.AccountName != "ADA OBI" || d.Rule != nil || d.TransferInProgress {
		t.Fatalf("%+v %v", d, err)
	}
	if strings.Contains(d.MaskedAccount(), "0123456789") {
		t.Fatalf("the account number must stay masked: %s", d.MaskedAccount())
	}

	// A rule that pays this beneficiary is linked; a rule for someone else is not.
	other := e.ben(t, e.me, "Dad")
	if _, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationBeneficiary, other.ID, 10, 2)); err != nil {
		t.Fatal(err)
	}
	r, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationBeneficiary, b.ID, 10, 1))
	if err != nil {
		t.Fatal(err)
	}
	e.db.SetPending(b.ID, true)
	d, err = e.svc.GetBeneficiary(ctx, e.me, b.ID)
	if err != nil || d.Rule == nil || d.Rule.ID != r.ID || !d.TransferInProgress {
		t.Fatalf("linked rule and transfer state: %+v %v", d, err)
	}
}

func TestBeneficiaryDetailRefusals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.ben(t, e.me, "Mum")

	if _, err := e.svc.GetBeneficiary(ctx, identity.Principal{}, b.ID); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("no session: %v", err)
	}
	before := len(e.log.events)
	if _, err := e.svc.GetBeneficiary(ctx, e.as("u2"), b.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("another user's beneficiary: %v", err)
	}
	if len(e.log.events) != before+1 {
		t.Fatalf("the refused read was not audited: %v", e.log.actions())
	}
	if _, err := e.svc.GetBeneficiary(ctx, e.me, "no-such-beneficiary"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("missing beneficiary: %v", err)
	}
	if err := e.svc.DeleteBeneficiary(ctx, e.me, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetBeneficiary(ctx, e.me, b.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("a deleted beneficiary: %v", err)
	}
}

func codes(bs []catalog.Blocker) []string {
	out := []string{}
	for _, b := range bs {
		out = append(out, b.Code)
	}
	return out
}

func TestRuleDetailSaysWhetherTheRuleCanRunAndWhatStopsIt(t *testing.T) {
	run := func(status, reason string) catalog.RuleRun {
		return catalog.RuleRun{ExecutionID: "e", CreditID: "c", Status: status, SkipReason: reason, RequestedKobo: 100, AvailableKobo: 50}
	}
	tests := []struct {
		name      string
		activate  bool
		pause     bool
		kyc       kyc.Status
		unverif   bool
		runs      []catalog.RuleRun
		want      []string
		operating bool
	}{
		{"active, approved, no runs yet", true, false, kyc.Approved, false, nil, []string{}, true},
		{"active and last run paid", true, false, kyc.Approved, false, []catalog.RuleRun{run("successful", "")}, []string{}, true},
		{"last run still pending is not a problem", true, false, kyc.Approved, false, []catalog.RuleRun{run("pending", "")}, []string{}, true},
		{"draft", false, false, kyc.Approved, false, nil, []string{"rule_draft"}, false},
		{"paused ignores an old failure", true, true, kyc.Approved, false, []catalog.RuleRun{run("failed", "")}, []string{"rule_paused"}, false},
		{"kyc not approved", true, false, kyc.PendingReview, false, nil, []string{"kyc_not_approved"}, false},
		{"email not verified", true, false, kyc.Approved, true, nil, []string{"email_not_verified"}, false},
		{"skipped for funds", true, false, kyc.Approved, false, []catalog.RuleRun{run("skipped_insufficient_funds", "insufficient_funds")}, []string{"last_run_skipped_insufficient_funds"}, false},
		{"skipped, saved before the reason existed", true, false, kyc.Approved, false, []catalog.RuleRun{run("skipped_insufficient_funds", "")}, []string{"last_run_skipped_insufficient_funds"}, false},
		{"skipped for the transfer limit", true, false, kyc.Approved, false, []catalog.RuleRun{run("skipped_insufficient_funds", "transfer_limit")}, []string{"last_run_skipped_transfer_limit"}, false},
		{"failed", true, false, kyc.Approved, false, []catalog.RuleRun{run("failed", "")}, []string{"last_run_failed"}, false},
		{"reversed", true, false, kyc.Approved, false, []catalog.RuleRun{run("reversed", "")}, []string{"last_run_reversed"}, false},
		{"only the latest run counts", true, false, kyc.Approved, false, []catalog.RuleRun{run("successful", ""), run("failed", "")}, []string{}, true},
		{"a draft with kyc missing says both", false, false, kyc.NotStarted, false, nil, []string{"rule_draft", "kyc_not_approved"}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			ctx := context.Background()
			w := e.wallet(t, e.me, "Rent")
			r, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1))
			if err != nil {
				t.Fatal(err)
			}
			if tc.activate {
				if _, err := e.svc.ActivateRule(ctx, e.me, r.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.pause {
				if _, err := e.svc.PauseRule(ctx, e.me, r.ID); err != nil {
					t.Fatal(err)
				}
			}
			e.kyc.status = tc.kyc
			p := e.me
			p.EmailVerified = !tc.unverif
			e.db.SetRuns(r.ID, tc.runs...)

			d, err := e.svc.GetRule(ctx, p, r.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := codes(d.Blockers); !reflect.DeepEqual(got, tc.want) || d.Operational != tc.operating {
				t.Fatalf("blockers %v operational %v, want %v %v", got, d.Operational, tc.want, tc.operating)
			}
			if d.ID != r.ID || d.DestinationName != "Rent" {
				t.Fatalf("%+v", d)
			}
			for _, b := range d.Blockers {
				if b.Message == "" {
					t.Fatalf("blocker %s has no message", b.Code)
				}
			}
		})
	}
}

func TestRuleDetailNamesABeneficiaryDestinationAndCapsTheRuns(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.ben(t, e.me, "Mum")
	r, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationBeneficiary, b.ID, 10, 1))
	if err != nil {
		t.Fatal(err)
	}
	var runs []catalog.RuleRun
	for i := 0; i < 15; i++ {
		runs = append(runs, catalog.RuleRun{ExecutionID: "e", Status: "successful"})
	}
	e.db.SetRuns(r.ID, runs...)
	d, err := e.svc.GetRule(ctx, e.me, r.ID)
	if err != nil || d.DestinationName != "Mum" || len(d.Runs) != catalog.RecentRuleRuns {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestRuleDetailRefusals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	w := e.wallet(t, e.me, "Rent")
	r, err := e.svc.CreateRule(ctx, e.me, fixed(allocation.DestinationWallet, w.ID, 10, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetRule(ctx, identity.Principal{}, r.ID); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("no session: %v", err)
	}
	before := len(e.log.events)
	if _, err := e.svc.GetRule(ctx, e.as("u2"), r.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("another user's rule: %v", err)
	}
	if len(e.log.events) != before+1 {
		t.Fatalf("the refused read was not audited: %v", e.log.actions())
	}
	if _, err := e.svc.GetRule(ctx, e.me, "no-such-rule"); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("missing rule: %v", err)
	}
	if err := e.svc.DeleteRule(ctx, e.me, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.GetRule(ctx, e.me, r.ID); !errors.Is(err, access.ErrNotFound) {
		t.Fatalf("a deleted rule: %v", err)
	}
}
