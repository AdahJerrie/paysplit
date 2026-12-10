// Package idstore is an in-memory identity.Store for tests. It follows the
// same rules as the SQL: single-use tokens, expiry by one clock, rollback on
// error, an email stored once.
package idstore

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"paysplit/internal/identity"
)

type token struct {
	id, userID, purpose string
	hash                []byte
	expires             time.Time
	used                bool
}

type session struct {
	id, userID string
	hash       []byte
	expires    time.Time
	revoked    bool
}

type state struct {
	users    map[string]identity.User // by id
	tokens   []token
	sessions []session
	outbox   []identity.OutboxMessage
	audit    []identity.AuditEvent
	seq      int
}

func (s state) clone() state {
	c := state{users: map[string]identity.User{}, seq: s.seq}
	for k, v := range s.users {
		c.users[k] = v
	}
	c.tokens = append([]token(nil), s.tokens...)
	c.sessions = append([]session(nil), s.sessions...)
	c.outbox = append([]identity.OutboxMessage(nil), s.outbox...)
	c.audit = append([]identity.AuditEvent(nil), s.audit...)
	return c
}

// Store is identity.Store. The clock is shared by the store and its limiter.
type Store struct {
	mu  sync.Mutex
	st  state
	now time.Time
	// FailOn makes the named Tx method return an error, once armed.
	FailOn string
}

func New() *Store {
	return &Store{st: state{users: map[string]identity.User{}}, now: time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)}
}

func (s *Store) Now() time.Time          { s.mu.Lock(); defer s.mu.Unlock(); return s.now }
func (s *Store) Advance(d time.Duration) { s.mu.Lock(); defer s.mu.Unlock(); s.now = s.now.Add(d) }

func (s *Store) RunInTx(ctx context.Context, fn func(identity.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.st.clone()
	if err := fn(&tx{s: s}); err != nil {
		s.st = before
		return err
	}
	return nil
}

// Inspection helpers for tests. Not part of identity.Store.

func (s *Store) Users() []identity.User {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []identity.User
	for _, u := range s.st.users {
		out = append(out, u)
	}
	return out
}
func (s *Store) Outbox() []identity.OutboxMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]identity.OutboxMessage(nil), s.st.outbox...)
}
func (s *Store) Audit() []identity.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]identity.AuditEvent(nil), s.st.audit...)
}
func (s *Store) ActiveSessions(userID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, x := range s.st.sessions {
		if x.userID == userID && !x.revoked && x.expires.After(s.now) {
			n++
		}
	}
	return n
}

// StoredSecrets returns every byte string the store holds that could contain a
// password or raw token, for tests that look for leaks.
func (s *Store) StoredText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b bytes.Buffer
	for _, m := range s.st.outbox {
		b.WriteString(m.Key + string(m.Payload))
	}
	for _, a := range s.st.audit {
		fmt.Fprintf(&b, "%v", a)
	}
	return b.String()
}

type tx struct{ s *Store }

func (t *tx) fail(name string) error {
	if t.s.FailOn == name {
		return fmt.Errorf("idstore: injected failure in %s", name)
	}
	return nil
}

func (t *tx) CreateUser(_ context.Context, n identity.NewUser) (identity.User, bool, error) {
	if err := t.fail("CreateUser"); err != nil {
		return identity.User{}, false, err
	}
	for _, u := range t.s.st.users {
		if u.Email == n.Email {
			return identity.User{}, false, nil
		}
	}
	t.s.st.seq++
	u := identity.User{ID: fmt.Sprintf("user-%d", t.s.st.seq), FirstName: n.FirstName, LastName: n.LastName, Email: n.Email, PasswordHash: n.PasswordHash}
	t.s.st.users[u.ID] = u
	return u, true, nil
}

func (t *tx) UserByEmail(_ context.Context, email string) (identity.User, error) {
	for _, u := range t.s.st.users {
		if u.Email == email {
			return u, nil
		}
	}
	return identity.User{}, identity.ErrNotFound
}

func (t *tx) UserByID(_ context.Context, id string) (identity.User, error) {
	if u, ok := t.s.st.users[id]; ok {
		return u, nil
	}
	return identity.User{}, identity.ErrNotFound
}

func (t *tx) MarkEmailVerified(_ context.Context, id string) error {
	u, ok := t.s.st.users[id]
	if !ok {
		return identity.ErrNotFound
	}
	if u.EmailVerifiedAt == nil {
		now := t.s.now
		u.EmailVerifiedAt = &now
		t.s.st.users[id] = u
	}
	return nil
}

func (t *tx) SetPassword(_ context.Context, id, hash string) error {
	u, ok := t.s.st.users[id]
	if !ok {
		return identity.ErrNotFound
	}
	u.PasswordHash = hash
	t.s.st.users[id] = u
	return nil
}

func (t *tx) InvalidateTokens(_ context.Context, userID, purpose string) error {
	for i := range t.s.st.tokens {
		k := &t.s.st.tokens[i]
		if k.userID == userID && k.purpose == purpose {
			k.used = true
		}
	}
	return nil
}

func (t *tx) IssueToken(_ context.Context, userID, purpose string, hash []byte, ttl time.Duration) (string, error) {
	if err := t.fail("IssueToken"); err != nil {
		return "", err
	}
	t.s.st.seq++
	id := fmt.Sprintf("tok-%d", t.s.st.seq)
	t.s.st.tokens = append(t.s.st.tokens, token{id: id, userID: userID, purpose: purpose, hash: hash, expires: t.s.now.Add(ttl)})
	return id, nil
}

func (t *tx) ConsumeToken(_ context.Context, purpose string, hash []byte) (string, error) {
	for i := range t.s.st.tokens {
		k := &t.s.st.tokens[i]
		if k.purpose == purpose && bytes.Equal(k.hash, hash) && !k.used && k.expires.After(t.s.now) {
			k.used = true
			return k.userID, nil
		}
	}
	return "", identity.ErrInvalidToken
}

func (t *tx) CreateSession(_ context.Context, userID string, hash []byte, ttl time.Duration) (string, error) {
	if err := t.fail("CreateSession"); err != nil {
		return "", err
	}
	t.s.st.seq++
	id := fmt.Sprintf("sess-%d", t.s.st.seq)
	t.s.st.sessions = append(t.s.st.sessions, session{id: id, userID: userID, hash: hash, expires: t.s.now.Add(ttl)})
	return id, nil
}

func (t *tx) SessionByHash(_ context.Context, hash []byte) (identity.Principal, error) {
	for _, x := range t.s.st.sessions {
		if bytes.Equal(x.hash, hash) && !x.revoked && x.expires.After(t.s.now) {
			u := t.s.st.users[x.userID]
			return identity.Principal{UserID: x.userID, SessionID: x.id, EmailVerified: u.Verified()}, nil
		}
	}
	return identity.Principal{}, identity.ErrNotFound
}

func (t *tx) RevokeSession(_ context.Context, hash []byte) error {
	for i := range t.s.st.sessions {
		if bytes.Equal(t.s.st.sessions[i].hash, hash) {
			t.s.st.sessions[i].revoked = true
		}
	}
	return nil
}

func (t *tx) RevokeUserSessions(_ context.Context, userID string) error {
	for i := range t.s.st.sessions {
		if t.s.st.sessions[i].userID == userID {
			t.s.st.sessions[i].revoked = true
		}
	}
	return nil
}

// Enqueue is ON CONFLICT DO NOTHING on the key, like the real outbox.
func (t *tx) Enqueue(_ context.Context, m identity.OutboxMessage) error {
	for _, o := range t.s.st.outbox {
		if o.Key == m.Key {
			return nil
		}
	}
	t.s.st.outbox = append(t.s.st.outbox, m)
	return nil
}

func (t *tx) Audit(_ context.Context, e identity.AuditEvent) error {
	t.s.st.audit = append(t.s.st.audit, e)
	return nil
}

// Limiter is identity.Limiter with the same fixed-window rule as the SQL.
type Limiter struct {
	mu      sync.Mutex
	st      *Store
	windows map[string]struct {
		start time.Time
		hits  int
	}
}

func NewLimiter(st *Store) *Limiter {
	return &Limiter{st: st, windows: map[string]struct {
		start time.Time
		hits  int
	}{}}
}

func (l *Limiter) Allow(_ context.Context, key string, limit int, window time.Duration) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.st.Now()
	w, ok := l.windows[key]
	if !ok || !w.start.Add(window).After(now) {
		w.start, w.hits = now, 0
	}
	w.hits++
	l.windows[key] = w
	return w.hits <= limit, nil
}
