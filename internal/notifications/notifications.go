// Package notifications lists a user's in-app notifications and marks them
// read. The rows are written elsewhere (the split and settlement code); this
// only reads them. No SQL or HTTP code lives here.
package notifications

import (
	"context"
	"errors"
	"time"

	"paysplit/internal/identity"
)

const (
	DefaultLimit = 20
	MaxLimit     = 100
)

// ErrNotFound means there is no such notification for this user.
var ErrNotFound = errors.New("notification not found")

// ErrEmptyPatch means a preferences update named no known field.
var ErrEmptyPatch = errors.New("no preference to change")

type Item struct {
	ID        string
	Kind      string
	Title     string
	Body      string
	Read      bool
	CreatedAt time.Time
}

type Page struct {
	Items   []Item
	Unread  int
	Limit   int
	Offset  int
	HasMore bool
}

// Preferences are the optional emails a user wants. Security and compliance
// emails (sign-in alerts, KYC results, failed or reversed transfers, skipped
// rules, password and beneficiary changes) are not listed because they are
// always sent.
type Preferences struct {
	EmailReceipts  bool // salary received, a receipt per transfer, split completed
	EmailSummaries bool // the monthly summary
	EmailReminders bool // the reminder before the expected salary date
}

// DefaultPreferences is what a user who never chose gets: everything on.
func DefaultPreferences() Preferences {
	return Preferences{EmailReceipts: true, EmailSummaries: true, EmailReminders: true}
}

// PreferencesPatch changes only the fields that are set.
type PreferencesPatch struct {
	EmailReceipts  *bool
	EmailSummaries *bool
	EmailReminders *bool
}

// Apply returns p with the patch applied.
func (patch PreferencesPatch) Apply(p Preferences) Preferences {
	if patch.EmailReceipts != nil {
		p.EmailReceipts = *patch.EmailReceipts
	}
	if patch.EmailSummaries != nil {
		p.EmailSummaries = *patch.EmailSummaries
	}
	if patch.EmailReminders != nil {
		p.EmailReminders = *patch.EmailReminders
	}
	return p
}

// Empty is true when the patch changes nothing.
func (patch PreferencesPatch) Empty() bool {
	return patch.EmailReceipts == nil && patch.EmailSummaries == nil && patch.EmailReminders == nil
}

// Store reads and updates one user's notifications. Every method takes the
// user id, so one user can never touch another's rows.
type Store interface {
	List(ctx context.Context, userID string, unreadOnly bool, limit, offset int) ([]Item, error)
	CountUnread(ctx context.Context, userID string) (int, error)
	// MarkRead sets read_at once; false means no such unread-or-read row of this user.
	MarkRead(ctx context.Context, userID, id string) (bool, error)
	// Preferences returns the user's choices, or DefaultPreferences if none were saved.
	Preferences(ctx context.Context, userID string) (Preferences, error)
	SetPreferences(ctx context.Context, userID string, p Preferences) error
}

type Service struct{ Store Store }

func (s *Service) List(ctx context.Context, p identity.Principal, unreadOnly bool, limit, offset int) (Page, error) {
	if p.UserID == "" {
		return Page{}, identity.ErrUnauthenticated
	}
	rows, err := s.Store.List(ctx, p.UserID, unreadOnly, limit+1, offset)
	if err != nil {
		return Page{}, err
	}
	pg := Page{Limit: limit, Offset: offset, Items: rows}
	if len(rows) > limit {
		pg.HasMore = true
		pg.Items = rows[:limit]
	}
	if pg.Items == nil {
		pg.Items = []Item{}
	}
	if pg.Unread, err = s.Store.CountUnread(ctx, p.UserID); err != nil {
		return Page{}, err
	}
	return pg, nil
}

func (s *Service) MarkRead(ctx context.Context, p identity.Principal, id string) error {
	if p.UserID == "" {
		return identity.ErrUnauthenticated
	}
	ok, err := s.Store.MarkRead(ctx, p.UserID, id)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

// Preferences returns the signed-in user's email choices.
func (s *Service) Preferences(ctx context.Context, p identity.Principal) (Preferences, error) {
	if p.UserID == "" {
		return Preferences{}, identity.ErrUnauthenticated
	}
	return s.Store.Preferences(ctx, p.UserID)
}

// UpdatePreferences applies a patch and returns the result. An empty patch is
// refused so a typo in a field name does not look like success.
func (s *Service) UpdatePreferences(ctx context.Context, p identity.Principal, patch PreferencesPatch) (Preferences, error) {
	if p.UserID == "" {
		return Preferences{}, identity.ErrUnauthenticated
	}
	if patch.Empty() {
		return Preferences{}, ErrEmptyPatch
	}
	cur, err := s.Store.Preferences(ctx, p.UserID)
	if err != nil {
		return Preferences{}, err
	}
	next := patch.Apply(cur)
	if err := s.Store.SetPreferences(ctx, p.UserID, next); err != nil {
		return Preferences{}, err
	}
	return next, nil
}
