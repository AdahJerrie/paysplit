// Package kycstore is an in-memory kyc.Profiles for tests. Update is atomic,
// as the SQL version is, and records status changes in an audit list.
package kycstore

import (
	"context"
	"sync"

	"paysplit/internal/kyc"
)

type Change struct {
	UserID, From, To string
}

type Store struct {
	mu       sync.Mutex
	profiles map[string]kyc.Profile
	changes  []Change
	// FailGet and FailUpdate make the store return an error.
	FailGet, FailUpdate error
}

func New() *Store { return &Store{profiles: map[string]kyc.Profile{}} }

func (s *Store) Get(_ context.Context, userID string) (kyc.Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailGet != nil {
		return kyc.Profile{}, s.FailGet
	}
	p, ok := s.profiles[userID]
	if !ok {
		return kyc.Profile{}, kyc.ErrNoProfile
	}
	return p, nil
}

func (s *Store) Update(_ context.Context, userID string, fn func(kyc.Profile) kyc.Profile) (kyc.Profile, kyc.Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailUpdate != nil {
		return kyc.Profile{}, kyc.Profile{}, s.FailUpdate
	}
	before, existed := s.profiles[userID]
	after := fn(before)
	after.UserID = userID
	s.profiles[userID] = after
	from := before.Status
	if !existed {
		from = ""
	}
	if from != after.Status {
		s.changes = append(s.changes, Change{UserID: userID, From: string(from), To: string(after.Status)})
	}
	return before, after, nil
}

// Set puts a profile in place directly, for arranging a test.
func (s *Store) Set(p kyc.Profile) { s.mu.Lock(); defer s.mu.Unlock(); s.profiles[p.UserID] = p }

func (s *Store) Changes() []Change {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Change(nil), s.changes...)
}
