package postgres_test

import (
	"testing"

	"paysplit/internal/platform/postgres"
)

func TestNotificationStoreListsMarksAndScopesToTheUser(t *testing.T) {
	f := newKYCFixture(t)
	me, other := f.newUser(t), f.newUser(t)
	st := postgres.NewNotificationStore(f.pool)
	add := func(uid, title string) string {
		var id string
		must(t, f.pool.QueryRow(f.ctx, `INSERT INTO in_app_notifications (user_id, kind, title, body) VALUES ($1, 'salary_received', $2, 'b') RETURNING id`, uid, title).Scan(&id))
		return id
	}
	a, b := add(me, "first"), add(me, "second")
	theirs := add(other, "theirs")

	got, err := st.List(f.ctx, me, false, 10, 0)
	must(t, err)
	if len(got) != 2 || got[0].ID != b || got[1].ID != a || got[0].Read {
		t.Fatalf("%+v", got)
	}
	if n, err := st.CountUnread(f.ctx, me); err != nil || n != 2 {
		t.Fatalf("unread %d %v", n, err)
	}
	if ok, err := st.MarkRead(f.ctx, me, theirs); err != nil || ok {
		t.Fatalf("marked someone else's: %v %v", ok, err)
	}
	if ok, err := st.MarkRead(f.ctx, me, a); err != nil || !ok {
		t.Fatalf("mark mine: %v %v", ok, err)
	}
	if ok, _ := st.MarkRead(f.ctx, me, a); !ok {
		t.Fatal("marking twice should still succeed")
	}
	unread, err := st.List(f.ctx, me, true, 10, 0)
	must(t, err)
	if len(unread) != 1 || unread[0].ID != b {
		t.Fatalf("%+v", unread)
	}
	all, _ := st.List(f.ctx, me, false, 10, 0)
	if !all[1].Read {
		t.Fatal("read flag lost")
	}
}
