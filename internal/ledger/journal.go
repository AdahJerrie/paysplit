// Package ledger builds balanced journals. Balances are sums of postings.
// Nothing in this package updates a stored balance in place.
package ledger

import (
	"errors"
	"fmt"

	"paysplit/internal/money"
)

type Normal string

const (
	NormalAsset     Normal = "asset"
	NormalLiability Normal = "liability"
	// NormalExpense increases on debit, like an asset (provider fees).
	NormalExpense Normal = "expense"
)

type Direction string

const (
	Debit           Direction = "debit"
	DirectionCredit Direction = "credit"
)

// Credit is the posting direction. Named this way so it does not collide with
// a salary credit in calling packages that alias this const.
const Credit = DirectionCredit

var (
	ErrUnbalanced = errors.New("journal does not balance")
	ErrEmpty      = errors.New("journal has no postings")
	ErrAmount     = errors.New("posting amount must be positive kobo")
	ErrCurrency   = errors.New("posting currency must be NGN")
	ErrAccount    = errors.New("posting account is required")
)

// Posting is one side of a journal. Amount is always positive; direction carries the sign.
type Posting struct {
	AccountID string
	Direction Direction
	Amount    money.Kobo
	Currency  string
}

// Validate requires debits to equal credits and every amount to be positive kobo.
func Validate(postings []Posting) error {
	if len(postings) < 2 {
		return ErrEmpty
	}
	var debits, credits money.Kobo
	for _, p := range postings {
		if p.AccountID == "" {
			return ErrAccount
		}
		if p.Amount <= 0 {
			return ErrAmount
		}
		if p.Currency != money.CurrencyNGN {
			return ErrCurrency
		}
		switch p.Direction {
		case Debit:
			debits += p.Amount
		case Credit:
			credits += p.Amount
		default:
			return fmt.Errorf("unknown direction %q", p.Direction)
		}
	}
	if debits != credits {
		return fmt.Errorf("%w: debits %d credits %d", ErrUnbalanced, debits, credits)
	}
	return nil
}

// Balance derives an account balance from its postings.
// Assets increase on debit. Liabilities increase on credit.
func Balance(normal Normal, postings []Posting) (money.Kobo, error) {
	var debits, credits money.Kobo
	for _, p := range postings {
		if p.Amount <= 0 {
			return 0, ErrAmount
		}
		if p.Currency != money.CurrencyNGN {
			return 0, ErrCurrency
		}
		switch p.Direction {
		case Debit:
			debits += p.Amount
		case Credit:
			credits += p.Amount
		default:
			return 0, fmt.Errorf("unknown direction %q", p.Direction)
		}
	}
	switch normal {
	case NormalAsset, NormalExpense:
		return debits - credits, nil
	case NormalLiability:
		return credits - debits, nil
	default:
		return 0, fmt.Errorf("unknown account normal %q", normal)
	}
}

func pair(debitAccount, creditAccount string, amount money.Kobo) ([]Posting, error) {
	postings := []Posting{
		{AccountID: debitAccount, Direction: Debit, Amount: amount, Currency: money.CurrencyNGN},
		{AccountID: creditAccount, Direction: Credit, Amount: amount, Currency: money.CurrencyNGN},
	}
	if err := Validate(postings); err != nil {
		return nil, err
	}
	return postings, nil
}

// PayIn records settled salary: the PSP asset increases, and so does what PaySplit owes the user.
func PayIn(pspAccount, salaryAccount string, amount money.Kobo) ([]Posting, error) {
	return pair(pspAccount, salaryAccount, amount)
}

// ProviderFee books a fee the provider kept out of money that arrived: the
// fees expense rises and the PSP clearing asset falls by the same amount.
func ProviderFee(feesAccount, pspAccount string, fee money.Kobo) ([]Posting, error) {
	return pair(feesAccount, pspAccount, fee)
}

// AllocateToWallet moves salary liability into a wallet liability. No provider call.
func AllocateToWallet(salaryAccount, walletAccount string, amount money.Kobo) ([]Posting, error) {
	return pair(salaryAccount, walletAccount, amount)
}

// StartPayout moves salary liability into an in-flight liability until the provider confirms.
func StartPayout(salaryAccount, inFlightAccount string, amount money.Kobo) ([]Posting, error) {
	return pair(salaryAccount, inFlightAccount, amount)
}

// ConfirmPayout settles a confirmed transfer: in-flight liability closes and the PSP asset falls.
func ConfirmPayout(inFlightAccount, pspAccount string, amount money.Kobo) ([]Posting, error) {
	return pair(inFlightAccount, pspAccount, amount)
}

// FailPayout returns in-flight funds to the salary account. It appends a reversal; it does not edit the start posting.
func FailPayout(inFlightAccount, salaryAccount string, amount money.Kobo) ([]Posting, error) {
	return pair(inFlightAccount, salaryAccount, amount)
}

// ReversePayout books money the provider returned after a confirmed payout:
// the PSP clearing asset rises again and the user's salary liability is
// restored. It is a new journal beside the confirmation, never an edit of it.
func ReversePayout(pspAccount, salaryAccount string, amount money.Kobo) ([]Posting, error) {
	return pair(pspAccount, salaryAccount, amount)
}

// WalletToSalary moves a wallet liability back to the salary liability.
func WalletToSalary(walletAccount, salaryAccount string, amount money.Kobo) ([]Posting, error) {
	return pair(walletAccount, salaryAccount, amount)
}
