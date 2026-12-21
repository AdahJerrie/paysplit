// Package walletmove lets a user move money from one of their wallets back to
// their own salary account (PRD FR-11). It is an internal movement: a ledger
// journal between two accounts of the same user, no provider call, no fee, and
// no Beneficiary transfer.
//
// Every move carries an Idempotency-Key. The first request with a key moves the
// money; a retry with the same key and the same wallet and amount gets the
// first answer and moves nothing; the same key with anything else is refused.
//
// No SQL or HTTP code lives here.
package walletmove

import (
	"context"
	"errors"
	"regexp"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/audit"
	"paysplit/internal/identity"
	"paysplit/internal/money"
)

var (
	// ErrWalletNotFound is the store's answer for a wallet that is missing, is
	// deleted, or is someone else's. The service turns it into access.ErrNotFound
	// so the three look the same and the attempt is audited.
	ErrWalletNotFound = errors.New("wallet not found")
	// ErrNoSalaryAccount means the user has no salary account to move money to.
	ErrNoSalaryAccount = errors.New("no salary account to move money to")
	// ErrInsufficientFunds means the wallet holds less than the amount.
	ErrInsufficientFunds = errors.New("the wallet holds less than the amount to move")
	// ErrKeyReused means the Idempotency-Key was used before for another wallet
	// or another amount, so it cannot be answered from the first request.
	ErrKeyReused = errors.New("this Idempotency-Key was already used for a different move")
)

var (
	keyRe = regexp.MustCompile(`^[A-Za-z0-9._-]{8,64}$`)
	idRe  = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

const StatusSuccessful = "successful"

// Result is one move. Replayed is true when it is the answer to a retry. The
// balances are the wallet and salary account as they stand now.
type Result struct {
	ID            string
	WalletID      string
	Reference     string
	Amount        money.Kobo
	Fee           money.Kobo // always 0: an internal movement has no fee
	Status        string
	CreatedAt     time.Time
	Replayed      bool
	WalletBalance money.Kobo
	SalaryBalance money.Kobo
}

// Store does the whole move in one database transaction: it serialises the
// user's money movements, answers a repeated key, checks the wallet and its
// balance, posts the journal and records the movement. All of it commits, or
// none of it does.
type Store interface {
	Move(ctx context.Context, userID, walletID, key string, amount money.Kobo) (Result, error)
}

// Guard is access.Guard: the KYC gate for restricted actions, and the audited
// "not found" for a wallet that is not the user's.
type Guard interface {
	RequireDisbursement(ctx context.Context, p identity.Principal, a access.Action) error
	Owns(ctx context.Context, p identity.Principal, resource, ownerID string) error
}

type Service struct {
	Guard Guard
	Store Store
	Audit audit.Recorder
	// AuditFailed is told when the audit note could not be written. The move
	// stands either way.
	AuditFailed func(audit.Action, error)
}

// Move moves amount from the wallet to the user's salary account. KYC approval
// is required, as for every restricted action (FR-06); it does not replace the
// balance check, which the store makes under the user's lock.
func (s *Service) Move(ctx context.Context, p identity.Principal, walletID, key string, amount money.Kobo) (Result, error) {
	if err := s.Guard.RequireDisbursement(ctx, p, access.WalletToSalary); err != nil {
		return Result{}, err
	}
	bad := map[string]string{}
	if amount <= 0 {
		bad["amount_kobo"] = "must be more than zero"
	}
	if !keyRe.MatchString(key) {
		bad["idempotency_key"] = "send an Idempotency-Key header of 8 to 64 letters, digits, dots, dashes or underscores"
	}
	if len(bad) > 0 {
		return Result{}, &identity.ValidationError{Fields: bad}
	}
	if !idRe.MatchString(walletID) {
		return Result{}, s.Guard.Owns(ctx, p, "wallet", "")
	}
	res, err := s.Store.Move(ctx, p.UserID, walletID, key, amount)
	if errors.Is(err, ErrWalletNotFound) {
		return Result{}, s.Guard.Owns(ctx, p, "wallet", "")
	}
	if err != nil {
		return Result{}, err
	}
	if !res.Replayed {
		if err := s.Audit.Record(ctx, p.UserID, audit.WalletToSalary, audit.Meta{"movement": res.ID, "amount_kobo": int64(res.Amount)}); err != nil && s.AuditFailed != nil {
			s.AuditFailed(audit.WalletToSalary, err)
		}
	}
	return res, nil
}
