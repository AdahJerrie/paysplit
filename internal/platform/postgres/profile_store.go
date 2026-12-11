package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/profile"
)

// ProfileStore keeps each user's country, phone and expected salary day.
type ProfileStore struct{ q *sqlcgen.Queries }

var _ profile.Store = (*ProfileStore)(nil)

func NewProfileStore(pool *pgxpool.Pool) *ProfileStore { return &ProfileStore{q: sqlcgen.New(pool)} }

func (s *ProfileStore) Get(ctx context.Context, userID string) (profile.Profile, bool, error) {
	r, err := s.q.GetUserProfile(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return profile.Profile{}, false, nil
	}
	if err != nil {
		return profile.Profile{}, false, fmt.Errorf("get profile: %w", err)
	}
	p := profile.Profile{Country: r.Country, Phone: r.Phone}
	if r.ExpectedSalaryDay != nil {
		p.ExpectedSalaryDay = int(*r.ExpectedSalaryDay)
	}
	return p, true, nil
}

func (s *ProfileStore) Save(ctx context.Context, userID string, p profile.Profile) error {
	var day *int16
	if p.ExpectedSalaryDay > 0 {
		d := int16(p.ExpectedSalaryDay)
		day = &d
	}
	if err := s.q.UpsertUserProfile(ctx, sqlcgen.UpsertUserProfileParams{UserID: userID, Country: p.Country, Phone: p.Phone, ExpectedSalaryDay: day}); err != nil {
		return fmt.Errorf("save profile: %w", err)
	}
	return nil
}
