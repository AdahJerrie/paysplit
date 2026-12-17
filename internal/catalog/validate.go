package catalog

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"paysplit/internal/allocation"
	"paysplit/internal/identity"
)

var (
	bankCodeRe = regexp.MustCompile(`^[0-9]{3,6}$`)
	nubanRe    = regexp.MustCompile(`^[0-9]{10}$`)
)

type fields map[string]string

func (f fields) err() error {
	if len(f) == 0 {
		return nil
	}
	return &identity.ValidationError{Fields: f}
}

func nameOK(f fields, key, v string, max int) string {
	v = strings.TrimSpace(v)
	switch {
	case v == "":
		f[key] = "is required"
	case utf8.RuneCountInString(v) > max:
		f[key] = "is too long"
	}
	return v
}

// WalletInput is what a user sends to create or change a wallet.
type WalletInput struct {
	Name        string
	Category    WalletCategory
	Target      int64 // kobo; 0 means no target
	Description string
}

func (in *WalletInput) validate() error {
	f := fields{}
	in.Name = nameOK(f, "name", in.Name, 60)
	if !walletCategories[in.Category] {
		f["category"] = "is not a known category"
	}
	if in.Target < 0 {
		f["target"] = "must not be negative"
	}
	in.Description = strings.TrimSpace(in.Description)
	if utf8.RuneCountInString(in.Description) > 500 {
		f["description"] = "is too long"
	}
	return f.err()
}

// BeneficiaryInput is what a user sends to add or change a beneficiary.
// AccountName must be the name the bank returned from name enquiry for this
// bank and account number; the caller (HTTP layer) does the enquiry.
type BeneficiaryInput struct {
	Name          string
	Category      BeneficiaryCategory
	BankCode      string
	BankName      string
	AccountNumber string // empty on update means "keep the stored number"
	AccountName   string
	Narration     string
}

func (in *BeneficiaryInput) validate(needAccount bool) error {
	f := fields{}
	in.Name = nameOK(f, "name", in.Name, 100)
	if !beneficiaryCategories[in.Category] {
		f["category"] = "is not a known category"
	}
	in.BankCode = strings.TrimSpace(in.BankCode)
	if !bankCodeRe.MatchString(in.BankCode) {
		f["bank_code"] = "must be 3 to 6 digits"
	}
	in.BankName = nameOK(f, "bank_name", in.BankName, 100)
	in.AccountNumber = strings.TrimSpace(in.AccountNumber)
	if (needAccount || in.AccountNumber != "") && !nubanRe.MatchString(in.AccountNumber) {
		f["account_number"] = "must be 10 digits"
	}
	// AccountName is not read from the user: it is the name the bank returns.
	in.AccountName = ""
	in.Narration = strings.TrimSpace(in.Narration)
	if utf8.RuneCountInString(in.Narration) > 100 {
		f["narration"] = "is too long"
	}
	return f.err()
}

// RuleInput is what a user sends to create or change a rule. Create uses
// destination fields; update ignores them (a rule's destination never changes).
type RuleInput struct {
	Name            string
	DestinationType allocation.DestinationType
	DestinationID   string
	Method          allocation.Method
	Amount          int64 // kobo, fixed rules
	BPS             int   // basis points, percentage rules
	Priority        int
}

func (in *RuleInput) validate(needDestination bool) error {
	f := fields{}
	in.Name = nameOK(f, "name", in.Name, 100)
	if needDestination {
		if in.DestinationType != allocation.DestinationWallet && in.DestinationType != allocation.DestinationBeneficiary {
			f["destination_type"] = "must be wallet or beneficiary"
		}
		if strings.TrimSpace(in.DestinationID) == "" {
			f["destination_id"] = "is required"
		}
	}
	switch in.Method {
	case allocation.MethodFixed:
		if in.Amount <= 0 {
			f["amount"] = "must be more than zero"
		}
		if in.BPS != 0 {
			f["percentage"] = "does not apply to a fixed amount"
		}
	case allocation.MethodPercentage:
		if in.BPS < 1 || in.BPS > 10000 {
			f["percentage"] = "must be between 0.01% and 100%"
		}
		if in.Amount != 0 {
			f["amount"] = "does not apply to a percentage"
		}
	default:
		f["method"] = "must be fixed or percentage"
	}
	if in.Priority < 1 || in.Priority > 10 {
		f["priority"] = "must be between 1 and 10"
	}
	return f.err()
}
