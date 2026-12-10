package postgres_test

import (
	"errors"
	"testing"

	"paysplit/internal/email"
	"paysplit/internal/platform/postgres"
)

func TestUserDirectoryFindsRecipientsAndReportsMissingOnes(t *testing.T) {
	f := newIDFixture(t)
	addr := f.email(t)
	must(t, f.register(t, addr))
	uid := f.userID(t, addr)

	d := postgres.NewUserDirectory(f.pool)
	r, err := d.Recipient(f.ctx, uid)
	if err != nil || r.Email != addr || r.FirstName == "" {
		t.Fatalf("got %+v, %v", r, err)
	}
	if _, err := d.Recipient(f.ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, email.ErrUserNotFound) {
		t.Fatalf("missing user: %v", err)
	}
}
