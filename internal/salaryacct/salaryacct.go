// Package salaryacct creates and returns the reserved bank account a user
// gives their employer. Money paid into it arrives by webhook and is credited
// to that user (the account reference is the user id).
//
// It has no database or HTTP code: the provider (Monnify), the store, the
// identity vault and the user directory are interfaces defined here.
package salaryacct

import (
	"context"
	"errors"
	"fmt"

	"paysplit/internal/access"
	"paysplit/internal/audit"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/secret"
)

var (
	// ErrNotFound means the user has no salary account yet.
	ErrNotFound = errors.New("salary account not found")
	// ErrRejected means the provider refused for good: retrying will not help.
	ErrRejected = errors.New("salary account rejected by provider")
	// ErrUnavailable means the provider could not answer (outage, timeout,
	// rate limit, unreadable reply). Nothing was saved; the caller may retry.
	ErrUnavailable = errors.New("salary account provider unavailable")
)

// Account is a reserved bank account. Number is the 10-digit NUBAN.
type Account struct {
	Number      string
	BankCode    string
	BankName    string
	AccountName string
}

// ReserveRequest is what the provider needs. Reference must be the user id:
// it is how a later pay-in webhook finds the user, and it makes a repeated
// request ask for the same account instead of a new one.
type ReserveRequest struct {
	Reference     string
	AccountName   string
	CustomerName  string
	CustomerEmail string
	BVN           string // set when the verified identifier is a BVN
	NIN           string // set when it is a NIN (Monnify takes either)
}

// Provider reserves accounts. Reserve must return the existing account when
// the reference was already used.
type Provider interface {
	Reserve(ctx context.Context, req ReserveRequest) (Account, error)
}

// Store keeps one account per user. Save returns the account that ends up
// stored: the given one, or the earlier one if another request won the race.
type Store interface {
	Get(ctx context.Context, userID string) (Account, error) // ErrNotFound when absent
	Save(ctx context.Context, userID string, a Account) (Account, error)
}

// Customer is the contact data the provider asks for.
type Customer struct{ FirstName, LastName, Email string }

type Customers interface {
	Customer(ctx context.Context, userID string) (Customer, error)
}

// Identifiers returns the encrypted number that passed verification, or
// kyc.ErrNoIdentifier. postgres.IdentifierVault implements it.
type Identifiers interface {
	Load(ctx context.Context, userID string) (kyc.IDType, string, error)
}

// Gate is the access check; access.Guard implements it.
type Gate interface {
	RequireDisbursement(ctx context.Context, p identity.Principal, a access.Action) error
}

// Service creates salary accounts.
type Service struct {
	Gate      Gate
	Provider  Provider
	Store     Store
	Vault     Identifiers
	Cipher    *secret.Cipher
	Customers Customers
	Audit     audit.Recorder
	// AuditFailed is told when the audit write fails; the account is already
	// created by then, so it is reported and not returned.
	AuditFailed func(audit.Action, error)
	// ProviderName is written to the audit record ("monnify", "hepaid").
	ProviderName string
}

// Get returns the caller's own salary account, or ErrNotFound.
func (s *Service) Get(ctx context.Context, p identity.Principal) (Account, error) {
	if p.UserID == "" {
		return Account{}, identity.ErrUnauthenticated
	}
	return s.Store.Get(ctx, p.UserID)
}

// Create returns the caller's salary account, making it first if needed. The
// second result is true only when this call created it. The user must be
// signed in, email verified and KYC approved. A user who already has an
// account gets it back without any call to the provider.
func (s *Service) Create(ctx context.Context, p identity.Principal) (Account, bool, error) {
	if err := s.Gate.RequireDisbursement(ctx, p, access.CreateSalaryAcct); err != nil {
		return Account{}, false, err
	}
	switch a, err := s.Store.Get(ctx, p.UserID); {
	case err == nil:
		return a, false, nil
	case !errors.Is(err, ErrNotFound):
		return Account{}, false, fmt.Errorf("read salary account: %w", err)
	}

	idType, enc, err := s.Vault.Load(ctx, p.UserID)
	if err != nil {
		return Account{}, false, err // kyc.ErrNoIdentifier is reported as is
	}
	idNumber, err := s.Cipher.Decrypt(enc, kyc.IdentifierContext(p.UserID))
	if err != nil {
		return Account{}, false, errors.New("decrypt stored identifier")
	}
	c, err := s.Customers.Customer(ctx, p.UserID)
	if err != nil {
		return Account{}, false, fmt.Errorf("read customer: %w", err)
	}
	name := c.FirstName + " " + c.LastName

	rq := ReserveRequest{Reference: p.UserID, AccountName: name, CustomerName: name, CustomerEmail: c.Email}
	if idType == kyc.NIN {
		rq.NIN = idNumber
	} else {
		rq.BVN = idNumber
	}
	got, err := s.Provider.Reserve(ctx, rq)
	if err != nil {
		return Account{}, false, err
	}
	saved, err := s.Store.Save(ctx, p.UserID, got)
	if err != nil {
		return Account{}, false, fmt.Errorf("save salary account: %w", err)
	}
	created := saved == got
	if created {
		if err := s.Audit.Record(ctx, p.UserID, audit.SalaryAccountCreated, audit.Meta{"provider": s.providerName()}); err != nil && s.AuditFailed != nil {
			s.AuditFailed(audit.SalaryAccountCreated, err)
		}
	}
	return saved, created, nil
}

func (s *Service) providerName() string {
	if s.ProviderName == "" {
		return "unknown"
	}
	return s.ProviderName
}
