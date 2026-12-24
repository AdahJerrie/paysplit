package catalog

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/audit"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/secret"
)

// Service holds the rules for wallets, beneficiaries and split rules. Every
// method takes the signed-in Principal; nothing trusts an id from the request.
type Service struct {
	Store  Store
	Cipher *secret.Cipher
	Guard  access.Guard
	Audit  audit.Recorder
	// Names is the provider's name enquiry. Required: a beneficiary is only
	// saved with the account name the bank returns.
	Names payment.AccountResolver
	// MaxWallets and MaxBeneficiaries cap what one user may keep. 0 means no
	// cap. A user at the cap gets a conflict (409) on the next create.
	MaxWallets, MaxBeneficiaries int
	// NewID makes a beneficiary id (the id is part of the encryption context, so
	// it must exist before the row). Defaults to a random UUID.
	NewID func() string
	// AuditFailed is told when an event could not be written after the change
	// was saved. Optional.
	AuditFailed func(action audit.Action, err error)
}

func (s *Service) newID() string {
	if s.NewID != nil {
		return s.NewID()
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func (s *Service) record(ctx context.Context, p identity.Principal, a audit.Action, meta audit.Meta) {
	if err := s.Audit.Record(ctx, p.UserID, a, meta); err != nil && s.AuditFailed != nil {
		s.AuditFailed(a, err)
	}
}

// ErrNameEnquiryUnavailable means the account name could not be checked right
// now (provider down or not configured). Nothing is saved; the user can try
// again. It is never taken to mean the account does not exist.
var ErrNameEnquiryUnavailable = errors.New("the account name could not be checked right now")

// verifiedName asks the bank who owns the account. A definite "no such account"
// becomes a validation error on account_number; any other failure is
// ErrNameEnquiryUnavailable. It is called outside any database transaction.
func (s *Service) verifiedName(ctx context.Context, bankCode, accountNumber string) (string, error) {
	if s.Names == nil {
		return "", fmt.Errorf("%w: name enquiry is not configured", ErrNameEnquiryUnavailable)
	}
	name, err := s.Names.ResolveAccount(ctx, bankCode, accountNumber)
	switch {
	case errors.Is(err, payment.ErrAccountNotFound):
		return "", &identity.ValidationError{Fields: map[string]string{"account_number": "was not found at that bank"}}
	case err != nil:
		return "", fmt.Errorf("%w: %v", ErrNameEnquiryUnavailable, err)
	}
	name = strings.Join(strings.Fields(name), " ")
	if name == "" {
		return "", fmt.Errorf("%w: the bank returned no name", ErrNameEnquiryUnavailable)
	}
	return name, nil
}

func signedIn(p identity.Principal) error {
	if p.UserID == "" {
		return identity.ErrUnauthenticated
	}
	return nil
}

// alertBankDetailsChanged queues the email that tells the owner their money is
// about to go somewhere new. A stolen session can still make this change; this
// is how its owner finds out. It is enqueued in the same transaction as the
// change, so the two cannot come apart, and it carries only the bank and the
// last four digits, both already stored in the clear: the outbox is
// append-only, so a person's name would stay in it for good.
func (s *Service) alertBankDetailsChanged(ctx context.Context, tx Tx, b Beneficiary) error {
	payload, err := json.Marshal(EmailJob{Template: TemplateBeneficiaryChanged, UserID: b.UserID, Data: map[string]any{
		"bank": b.BankName, "account_last4": b.AccountLast4,
	}})
	if err != nil {
		return fmt.Errorf("beneficiary change email: %w", err)
	}
	return tx.Enqueue(ctx, OutboxMessage{Topic: TopicEmail,
		Key: "email:" + TemplateBeneficiaryChanged + ":" + s.newID(), Payload: payload})
}

func beneficiaryContext(id string) string { return "beneficiary.account:" + id }

// ---- wallets ----

func (s *Service) CreateWallet(ctx context.Context, p identity.Principal, in WalletInput) (Wallet, error) {
	if err := signedIn(p); err != nil {
		return Wallet{}, err
	}
	if err := in.validate(); err != nil {
		return Wallet{}, err
	}
	var out Wallet
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		if err := tx.LockUser(ctx, p.UserID); err != nil {
			return err
		}
		if s.MaxWallets > 0 {
			have, err := tx.ListWallets(ctx, p.UserID)
			if err != nil {
				return err
			}
			if len(have) >= s.MaxWallets {
				return &ConflictError{Reason: fmt.Sprintf("you can keep at most %d wallets; delete one first", s.MaxWallets)}
			}
		}
		w, err := tx.InsertWallet(ctx, Wallet{UserID: p.UserID, Name: in.Name, Category: in.Category,
			Target: money.Kobo(in.Target), Description: in.Description})
		out = w
		return err
	})
	return out, err
}

func (s *Service) ListWallets(ctx context.Context, p identity.Principal) ([]WalletView, error) {
	if err := signedIn(p); err != nil {
		return nil, err
	}
	var out []WalletView
	err := s.Store.RunInTx(ctx, func(tx Tx) (err error) { out, err = tx.ListWallets(ctx, p.UserID); return })
	return out, err
}

// GetWallet is the wallet detail (PRD FR-10): the wallet, what salary splits put
// in, what was moved back, the balance, and the rule that feeds it. The totals
// and the balance come from one ledger statement. Someone else's wallet looks
// missing, and the attempt is audited.
func (s *Service) GetWallet(ctx context.Context, p identity.Principal, id string) (WalletDetail, error) {
	if err := signedIn(p); err != nil {
		return WalletDetail{}, err
	}
	var out WalletDetail
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		w, err := tx.GetWallet(ctx, id)
		if err != nil {
			return err
		}
		if err := s.Guard.Owns(ctx, p, "wallet", w.UserID); err != nil {
			return err
		}
		totals, err := tx.WalletTotals(ctx, id)
		if err != nil {
			return err
		}
		rules, err := tx.ListRules(ctx, p.UserID)
		if err != nil {
			return err
		}
		out = WalletDetail{Wallet: w, WalletTotals: totals, Rule: ruleFor(rules, allocation.DestinationWallet, id)}
		return nil
	})
	return out, err
}

// ruleFor is the rule that sends money to one destination, nil when there is
// none. A destination has at most one live rule (FR-14).
func ruleFor(rules []Rule, dest allocation.DestinationType, id string) *Rule {
	for i := range rules {
		if rules[i].DestinationType == dest && rules[i].DestinationID == id {
			r := rules[i]
			return &r
		}
	}
	return nil
}

// GetBeneficiary is the beneficiary detail (PRD FR-13): the saved details with
// the account number masked, the rule that pays it, and whether a transfer is in
// progress (when an edit or delete would be refused). Someone else's beneficiary
// looks missing, and the attempt is audited.
func (s *Service) GetBeneficiary(ctx context.Context, p identity.Principal, id string) (BeneficiaryDetail, error) {
	if err := signedIn(p); err != nil {
		return BeneficiaryDetail{}, err
	}
	var out BeneficiaryDetail
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		b, err := tx.GetBeneficiary(ctx, id)
		if err != nil {
			return err
		}
		if err := s.Guard.Owns(ctx, p, "beneficiary", b.UserID); err != nil {
			return err
		}
		busy, err := tx.BeneficiaryHasPendingTransfer(ctx, id)
		if err != nil {
			return err
		}
		rules, err := tx.ListRules(ctx, p.UserID)
		if err != nil {
			return err
		}
		out = BeneficiaryDetail{Beneficiary: b, TransferInProgress: busy, Rule: ruleFor(rules, allocation.DestinationBeneficiary, id)}
		return nil
	})
	return out, err
}

func (s *Service) UpdateWallet(ctx context.Context, p identity.Principal, id string, in WalletInput) (Wallet, error) {
	if err := signedIn(p); err != nil {
		return Wallet{}, err
	}
	if err := in.validate(); err != nil {
		return Wallet{}, err
	}
	var out Wallet
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		w, err := tx.GetWallet(ctx, id)
		if err != nil {
			return err
		}
		if err := s.Guard.Owns(ctx, p, "wallet", w.UserID); err != nil {
			return err
		}
		w.Name, w.Category, w.Target, w.Description = in.Name, in.Category, money.Kobo(in.Target), in.Description
		out = w
		return tx.UpdateWallet(ctx, w)
	})
	return out, err
}

// DeleteWallet refuses while the wallet holds money or a live rule points at it.
func (s *Service) DeleteWallet(ctx context.Context, p identity.Principal, id string) error {
	if err := signedIn(p); err != nil {
		return err
	}
	return s.Store.RunInTx(ctx, func(tx Tx) error {
		w, err := tx.GetWallet(ctx, id)
		if err != nil {
			return err
		}
		if err := s.Guard.Owns(ctx, p, "wallet", w.UserID); err != nil {
			return err
		}
		if err := tx.LockUser(ctx, p.UserID); err != nil {
			return err
		}
		bal, err := tx.WalletBalance(ctx, id)
		if err != nil {
			return err
		}
		if bal != 0 {
			return &ConflictError{Reason: "this wallet still has money in it; move it back to your salary account first"}
		}
		rules, err := tx.ListRules(ctx, p.UserID)
		if err != nil {
			return err
		}
		for _, r := range rules {
			if r.DestinationType == allocation.DestinationWallet && r.DestinationID == id {
				return &ConflictError{Reason: "a rule still sends money to this wallet; delete the rule first"}
			}
		}
		return tx.DeleteWallet(ctx, id)
	})
}

// ---- beneficiaries ----

func (s *Service) CreateBeneficiary(ctx context.Context, p identity.Principal, in BeneficiaryInput) (Beneficiary, error) {
	if err := signedIn(p); err != nil {
		return Beneficiary{}, err
	}
	if err := in.validate(true); err != nil {
		return Beneficiary{}, err
	}
	// Look at the cap before paying for a name enquiry; the insert checks it
	// again under the user's lock.
	if err := s.Store.RunInTx(ctx, func(tx Tx) error { return s.beneficiaryRoom(ctx, tx, p.UserID) }); err != nil {
		return Beneficiary{}, err
	}
	name, err := s.verifiedName(ctx, in.BankCode, in.AccountNumber)
	if err != nil {
		return Beneficiary{}, err
	}
	in.AccountName = name
	id := s.newID()
	enc, err := s.Cipher.Encrypt(in.AccountNumber, beneficiaryContext(id))
	if err != nil {
		return Beneficiary{}, fmt.Errorf("encrypt account number: %w", err)
	}
	b := Beneficiary{ID: id, UserID: p.UserID, Name: in.Name, Category: in.Category, BankCode: in.BankCode,
		BankName: in.BankName, AccountLast4: secret.Last4(in.AccountNumber), AccountName: in.AccountName, Narration: in.Narration}
	if err := s.Store.RunInTx(ctx, func(tx Tx) error {
		if s.MaxBeneficiaries > 0 {
			if err := tx.LockUser(ctx, p.UserID); err != nil {
				return err
			}
			if err := s.beneficiaryRoom(ctx, tx, p.UserID); err != nil {
				return err
			}
		}
		return tx.InsertBeneficiary(ctx, b, enc)
	}); err != nil {
		return Beneficiary{}, err
	}
	s.record(ctx, p, audit.BeneficiaryAdded, audit.Meta{"beneficiary_id": id})
	return b, nil
}

// beneficiaryRoom is a conflict when the user already keeps the most they may.
func (s *Service) beneficiaryRoom(ctx context.Context, tx Tx, userID string) error {
	if s.MaxBeneficiaries <= 0 {
		return nil
	}
	have, err := tx.ListBeneficiaries(ctx, userID)
	if err != nil {
		return err
	}
	if len(have) >= s.MaxBeneficiaries {
		return &ConflictError{Reason: fmt.Sprintf("you can keep at most %d beneficiaries; delete one first", s.MaxBeneficiaries)}
	}
	return nil
}

func (s *Service) ListBeneficiaries(ctx context.Context, p identity.Principal) ([]Beneficiary, error) {
	if err := signedIn(p); err != nil {
		return nil, err
	}
	var out []Beneficiary
	err := s.Store.RunInTx(ctx, func(tx Tx) (err error) { out, err = tx.ListBeneficiaries(ctx, p.UserID); return })
	return out, err
}

// UpdateBeneficiary changes details. When the bank or the account number
// changes, the bank is asked who owns the new account and that name replaces
// the old one (FR-10); a changed bank needs the account number again, because
// the stored one is never sent back to the client. A name sent by the client
// is never used.
func (s *Service) UpdateBeneficiary(ctx context.Context, p identity.Principal, id string, in BeneficiaryInput) (Beneficiary, error) {
	if err := signedIn(p); err != nil {
		return Beneficiary{}, err
	}
	if err := in.validate(false); err != nil {
		return Beneficiary{}, err
	}
	// First look: who owns it, and does the account change? No network call
	// while a transaction is open.
	var current Beneficiary
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		b, err := tx.GetBeneficiary(ctx, id)
		if err != nil {
			return err
		}
		if err := s.Guard.Owns(ctx, p, "beneficiary", b.UserID); err != nil {
			return err
		}
		current = b
		return nil
	})
	if err != nil {
		return Beneficiary{}, err
	}
	newName := ""
	if in.BankCode != current.BankCode || in.AccountNumber != "" {
		if in.AccountNumber == "" {
			return Beneficiary{}, &identity.ValidationError{Fields: map[string]string{"account_number": "is required when the bank changes"}}
		}
		if newName, err = s.verifiedName(ctx, in.BankCode, in.AccountNumber); err != nil {
			return Beneficiary{}, err
		}
	}
	var out Beneficiary
	err = s.Store.RunInTx(ctx, func(tx Tx) error {
		b, err := tx.GetBeneficiary(ctx, id)
		if err != nil {
			return err
		}
		if err := s.Guard.Owns(ctx, p, "beneficiary", b.UserID); err != nil {
			return err
		}
		if newName != "" {
			pending, err := tx.BeneficiaryHasPendingTransfer(ctx, id)
			if err != nil {
				return err
			}
			if pending {
				return &ConflictError{Reason: "a transfer to this beneficiary is still in progress; change the account when it finishes"}
			}
		}
		// Where the money goes now, to compare with where it will go.
		wasBank, wasLast4, wasAccountName := b.BankCode, b.AccountLast4, b.AccountName
		var enc *string
		b.Name, b.Category, b.Narration = in.Name, in.Category, in.Narration
		b.BankCode, b.BankName = in.BankCode, in.BankName
		if newName != "" {
			b.AccountName = newName
		}
		if in.AccountNumber != "" {
			e, err := s.Cipher.Encrypt(in.AccountNumber, beneficiaryContext(id))
			if err != nil {
				return fmt.Errorf("encrypt account number: %w", err)
			}
			enc, b.AccountLast4 = &e, secret.Last4(in.AccountNumber)
		}
		out = b
		if err := tx.UpdateBeneficiary(ctx, b, enc); err != nil {
			return err
		}
		if b.BankCode != wasBank || b.AccountLast4 != wasLast4 || b.AccountName != wasAccountName {
			return s.alertBankDetailsChanged(ctx, tx, b)
		}
		return nil
	})
	if err != nil {
		return Beneficiary{}, err
	}
	s.record(ctx, p, audit.BeneficiaryChanged, audit.Meta{"beneficiary_id": id, "account_changed": in.AccountNumber != ""})
	return out, nil
}

// DeleteBeneficiary refuses while a rule uses it or a transfer to it is pending.
func (s *Service) DeleteBeneficiary(ctx context.Context, p identity.Principal, id string) error {
	if err := signedIn(p); err != nil {
		return err
	}
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		b, err := tx.GetBeneficiary(ctx, id)
		if err != nil {
			return err
		}
		if err := s.Guard.Owns(ctx, p, "beneficiary", b.UserID); err != nil {
			return err
		}
		if err := tx.LockUser(ctx, p.UserID); err != nil {
			return err
		}
		rules, err := tx.ListRules(ctx, p.UserID)
		if err != nil {
			return err
		}
		for _, r := range rules {
			if r.DestinationType == allocation.DestinationBeneficiary && r.DestinationID == id {
				return &ConflictError{Reason: "a rule still sends money to this beneficiary; delete the rule first"}
			}
		}
		pending, err := tx.BeneficiaryHasPendingTransfer(ctx, id)
		if err != nil {
			return err
		}
		if pending {
			return &ConflictError{Reason: "a transfer to this beneficiary is still in progress"}
		}
		return tx.DeleteBeneficiary(ctx, id)
	})
	if err != nil {
		return err
	}
	s.record(ctx, p, audit.BeneficiaryRemoved, audit.Meta{"beneficiary_id": id})
	return nil
}

// ---- rules ----

// CreateRule saves a draft. Drafts need no KYC (FR-06) and are not validated
// against the others: that happens when the rule is activated.
func (s *Service) CreateRule(ctx context.Context, p identity.Principal, in RuleInput) (Rule, error) {
	if err := signedIn(p); err != nil {
		return Rule{}, err
	}
	if err := in.validate(true); err != nil {
		return Rule{}, err
	}
	var out Rule
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		if err := tx.LockUser(ctx, p.UserID); err != nil {
			return err
		}
		if err := s.ownDestination(ctx, tx, p, in.DestinationType, in.DestinationID); err != nil {
			return err
		}
		r, err := tx.InsertRule(ctx, Rule{UserID: p.UserID, Name: in.Name, DestinationType: in.DestinationType,
			DestinationID: in.DestinationID, Method: in.Method, Amount: money.Kobo(in.Amount), BPS: in.BPS,
			Priority: in.Priority, Status: RuleDraft})
		if errors.Is(err, ErrDuplicateDestination) {
			return &ConflictError{Reason: "you already have a rule for this destination"}
		}
		out = r
		return err
	})
	if err != nil {
		return Rule{}, err
	}
	s.record(ctx, p, audit.RuleCreated, audit.Meta{"rule_id": out.ID})
	return out, nil
}

func (s *Service) ownDestination(ctx context.Context, tx Tx, p identity.Principal, t allocation.DestinationType, id string) error {
	switch t {
	case allocation.DestinationWallet:
		w, err := tx.GetWallet(ctx, id)
		if err != nil {
			return err
		}
		return s.Guard.Owns(ctx, p, "wallet", w.UserID)
	default:
		b, err := tx.GetBeneficiary(ctx, id)
		if err != nil {
			return err
		}
		return s.Guard.Owns(ctx, p, "beneficiary", b.UserID)
	}
}

func (s *Service) ListRules(ctx context.Context, p identity.Principal) ([]Rule, error) {
	if err := signedIn(p); err != nil {
		return nil, err
	}
	var out []Rule
	err := s.Store.RunInTx(ctx, func(tx Tx) (err error) { out, err = tx.ListRules(ctx, p.UserID); return })
	return out, err
}

// UpdateRule changes amount, method, priority or name. A live rule is checked
// again together with the user's other live rules.
func (s *Service) UpdateRule(ctx context.Context, p identity.Principal, id string, in RuleInput) (Rule, error) {
	if err := signedIn(p); err != nil {
		return Rule{}, err
	}
	if err := in.validate(false); err != nil {
		return Rule{}, err
	}
	var out Rule
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		r, err := s.ownRule(ctx, tx, p, id)
		if err != nil {
			return err
		}
		r.Name, r.Method, r.Amount, r.BPS, r.Priority = in.Name, in.Method, money.Kobo(in.Amount), in.BPS, in.Priority
		if r.Status == RuleActive {
			if err := s.checkLiveSet(ctx, tx, p.UserID, r); err != nil {
				return err
			}
		}
		out = r
		return tx.UpdateRule(ctx, r)
	})
	if err != nil {
		return Rule{}, err
	}
	s.record(ctx, p, audit.RuleUpdated, audit.Meta{"rule_id": id})
	return out, nil
}

// ActivateRule makes a rule live. It needs a verified email and approved KYC
// (FR-06) and must fit with the user's other live rules: at most one rule per
// destination, percentages within 100%, and fixed plus percentage amounts
// within the last salary (when there is one).
func (s *Service) ActivateRule(ctx context.Context, p identity.Principal, id string) (Rule, error) {
	if err := s.Guard.RequireDisbursement(ctx, p, access.ActivateRule); err != nil {
		return Rule{}, err
	}
	var out Rule
	changed := false
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		r, err := s.ownRule(ctx, tx, p, id)
		if err != nil {
			return err
		}
		out = r
		if r.Status == RuleActive {
			return nil
		}
		r.Status = RuleActive
		if err := s.checkLiveSet(ctx, tx, p.UserID, r); err != nil {
			return err
		}
		out, changed = r, true
		return tx.UpdateRule(ctx, r)
	})
	if err != nil {
		return Rule{}, err
	}
	if changed {
		s.record(ctx, p, audit.RuleActivated, audit.Meta{"rule_id": id})
	}
	return out, nil
}

// PauseRule stops a rule from running. It is not gated by KYC: stopping is always allowed.
func (s *Service) PauseRule(ctx context.Context, p identity.Principal, id string) (Rule, error) {
	if err := signedIn(p); err != nil {
		return Rule{}, err
	}
	var out Rule
	changed := false
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		r, err := s.ownRule(ctx, tx, p, id)
		if err != nil {
			return err
		}
		out = r
		if r.Status == RulePaused {
			return nil
		}
		r.Status = RulePaused
		out, changed = r, true
		return tx.UpdateRule(ctx, r)
	})
	if err != nil {
		return Rule{}, err
	}
	if changed {
		s.record(ctx, p, audit.RulePaused, audit.Meta{"rule_id": id})
	}
	return out, nil
}

func (s *Service) DeleteRule(ctx context.Context, p identity.Principal, id string) error {
	if err := signedIn(p); err != nil {
		return err
	}
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		if _, err := s.ownRule(ctx, tx, p, id); err != nil {
			return err
		}
		return tx.DeleteRule(ctx, id)
	})
	if err != nil {
		return err
	}
	s.record(ctx, p, audit.RuleDeleted, audit.Meta{"rule_id": id})
	return nil
}

// RecentRuleRuns is how many of a rule's latest runs the detail carries.
const RecentRuleRuns = 10

// GetRule is the rule detail (PRD FR-17). It reads only: no lock, no change.
// It says whether the rule can run now. A paused or draft rule, an unverified
// email, KYC that is not approved, and a last run that was skipped, failed or
// reversed each add a blocker, so an active rule that cannot pay is not shown
// as working. Someone else's rule looks missing, and the attempt is audited.
func (s *Service) GetRule(ctx context.Context, p identity.Principal, id string) (RuleDetail, error) {
	if err := signedIn(p); err != nil {
		return RuleDetail{}, err
	}
	var out RuleDetail
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		r, err := tx.GetRule(ctx, id)
		if err != nil {
			return err
		}
		if err := s.Guard.Owns(ctx, p, "rule", r.UserID); err != nil {
			return err
		}
		runs, err := tx.RuleRuns(ctx, p.UserID, id, RecentRuleRuns)
		if err != nil {
			return err
		}
		name, err := s.destinationName(ctx, tx, r)
		if err != nil {
			return err
		}
		out = RuleDetail{Rule: r, DestinationName: name, Runs: runs}
		return nil
	})
	if err != nil {
		return RuleDetail{}, err
	}
	// The KYC status comes from its own store, so it is read after the
	// transaction closes. It fails closed: an unreadable status is an error.
	st, err := s.Guard.KYC.Status(ctx, p.UserID)
	if err != nil {
		return RuleDetail{}, fmt.Errorf("read kyc status: %w", err)
	}
	out.Blockers = ruleBlockers(out.Rule, out.Runs, p.EmailVerified, st)
	out.Operational = out.Status == RuleActive && len(out.Blockers) == 0
	return out, nil
}

func (s *Service) destinationName(ctx context.Context, tx Tx, r Rule) (string, error) {
	switch r.DestinationType {
	case allocation.DestinationWallet:
		w, err := tx.GetWallet(ctx, r.DestinationID)
		return w.Name, err
	case allocation.DestinationBeneficiary:
		b, err := tx.GetBeneficiary(ctx, r.DestinationID)
		return b.Name, err
	}
	return "", nil
}

// ruleBlockers lists what keeps a rule from fully working. runs is newest
// first. Only an active rule is judged by its last run: a paused rule runs
// nothing, so its old failures say nothing about now.
func ruleBlockers(r Rule, runs []RuleRun, emailVerified bool, st kyc.Status) []Blocker {
	var out []Blocker
	switch r.Status {
	case RuleDraft:
		out = append(out, Blocker{"rule_draft", "this rule is a draft and runs only after you activate it"})
	case RulePaused:
		out = append(out, Blocker{"rule_paused", "this rule is paused; resume it to run on the next salary"})
	}
	if !emailVerified {
		out = append(out, Blocker{"email_not_verified", "verify your email address to send money"})
	}
	if !kyc.CanDisburse(st) {
		out = append(out, Blocker{"kyc_not_approved", access.NextStep(st)})
	}
	if r.Status == RuleActive && len(runs) > 0 {
		switch last := runs[0]; last.Status {
		case "skipped_insufficient_funds":
			if last.SkipReason == "transfer_limit" {
				out = append(out, Blocker{"last_run_skipped_transfer_limit", "the last run was skipped because it passed a transfer limit"})
			} else {
				out = append(out, Blocker{"last_run_skipped_insufficient_funds", "the last run was skipped because there was not enough money"})
			}
		case "failed":
			out = append(out, Blocker{"last_run_failed", "the last transfer failed and the money returned to your salary account"})
		case "reversed":
			out = append(out, Blocker{"last_run_reversed", "the last transfer was paid and then reversed by the bank"})
		}
	}
	return out
}

// ownRule locks the user's catalog, loads the rule and checks it is theirs.
func (s *Service) ownRule(ctx context.Context, tx Tx, p identity.Principal, id string) (Rule, error) {
	r, err := tx.GetRule(ctx, id)
	if err != nil {
		return Rule{}, err
	}
	if err := s.Guard.Owns(ctx, p, "rule", r.UserID); err != nil {
		return Rule{}, err
	}
	if err := tx.LockUser(ctx, p.UserID); err != nil {
		return Rule{}, err
	}
	// Read again under the lock so a concurrent change is not overwritten.
	return tx.GetRule(ctx, id)
}

// checkLiveSet validates candidate together with the user's other live rules.
func (s *Service) checkLiveSet(ctx context.Context, tx Tx, userID string, candidate Rule) error {
	all, err := tx.ListRules(ctx, userID)
	if err != nil {
		return err
	}
	set := []allocation.Rule{candidate.toAllocation()}
	for _, r := range all {
		if r.Status == RuleActive && r.ID != candidate.ID {
			set = append(set, r.toAllocation())
		}
	}
	salary, err := tx.LastSalary(ctx, userID)
	if err != nil {
		return err
	}
	switch err := allocation.ValidateActive(set, salary); {
	case err == nil:
		return nil
	case errors.Is(err, allocation.ErrPercentageOver100):
		return &ConflictError{Reason: "your active percentage rules would add up to more than 100%"}
	case errors.Is(err, allocation.ErrOverAllocated):
		return &ConflictError{Reason: "your active rules would add up to more than your last salary"}
	case errors.Is(err, allocation.ErrDuplicateDestination):
		return &ConflictError{Reason: "two active rules would send to the same destination"}
	default:
		return err
	}
}
