package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/identity"
	"paysplit/internal/platform/postgres/sqlcgen"
)

// IdentityStore is identity.Store and identity.Limiter on PostgreSQL. Every
// time (expiry, revocation, rate-limit windows) is the database's clock.
type IdentityStore struct{ pool *pgxpool.Pool }

var (
	_ identity.Store   = (*IdentityStore)(nil)
	_ identity.Limiter = (*IdentityStore)(nil)
)

func NewIdentityStore(pool *pgxpool.Pool) *IdentityStore { return &IdentityStore{pool: pool} }

func (s *IdentityStore) RunInTx(ctx context.Context, fn func(identity.Tx) error) error {
	return RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(&identityTx{q: sqlcgen.New(tx)})
	})
}

// Allow counts one attempt in its own statement, outside any caller
// transaction, so a refused attempt is still counted.
func (s *IdentityStore) Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, error) {
	hits, err := sqlcgen.New(s.pool).RateLimitHit(ctx, sqlcgen.RateLimitHitParams{Key: key, WindowSeconds: window.Seconds()})
	if err != nil {
		return false, fmt.Errorf("rate limit hit: %w", err)
	}
	return int(hits) <= limit, nil
}

type identityTx struct{ q *sqlcgen.Queries }

func toUser(u sqlcgen.User) identity.User {
	out := identity.User{ID: u.ID, FirstName: u.FirstName, LastName: u.LastName, Email: u.Email, PasswordHash: u.PasswordHash}
	if u.EmailVerifiedAt.Valid {
		t := u.EmailVerifiedAt.Time
		out.EmailVerifiedAt = &t
	}
	return out
}

func notFound(err error, what string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.ErrNotFound
	}
	return fmt.Errorf("%s: %w", what, err)
}

func (t *identityTx) CreateUser(ctx context.Context, n identity.NewUser) (identity.User, bool, error) {
	u, err := t.q.InsertUser(ctx, sqlcgen.InsertUserParams{
		FirstName: n.FirstName, LastName: n.LastName, Email: n.Email, PasswordHash: n.PasswordHash,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return identity.User{}, false, nil // the email is taken
	}
	if err != nil {
		return identity.User{}, false, fmt.Errorf("insert user: %w", err)
	}
	return toUser(u), true, nil
}

func (t *identityTx) UserByEmail(ctx context.Context, email string) (identity.User, error) {
	u, err := t.q.GetUserByEmail(ctx, email)
	if err != nil {
		return identity.User{}, notFound(err, "get user by email")
	}
	return toUser(u), nil
}

func (t *identityTx) UserByID(ctx context.Context, id string) (identity.User, error) {
	u, err := t.q.GetUserByID(ctx, id)
	if err != nil {
		return identity.User{}, notFound(err, "get user by id")
	}
	return toUser(u), nil
}

func (t *identityTx) MarkEmailVerified(ctx context.Context, userID string) error {
	if err := t.q.MarkEmailVerified(ctx, userID); err != nil {
		return fmt.Errorf("mark email verified: %w", err)
	}
	return nil
}

func (t *identityTx) SetPassword(ctx context.Context, userID, hash string) error {
	if err := t.q.SetUserPassword(ctx, sqlcgen.SetUserPasswordParams{ID: userID, PasswordHash: hash}); err != nil {
		return fmt.Errorf("set password: %w", err)
	}
	return nil
}

func (t *identityTx) InvalidateTokens(ctx context.Context, userID, purpose string) error {
	if err := t.q.InvalidateUserTokens(ctx, sqlcgen.InvalidateUserTokensParams{UserID: userID, Purpose: purpose}); err != nil {
		return fmt.Errorf("invalidate tokens: %w", err)
	}
	return nil
}

func (t *identityTx) IssueToken(ctx context.Context, userID, purpose string, hash []byte, ttl time.Duration) (string, error) {
	id, err := t.q.InsertUserToken(ctx, sqlcgen.InsertUserTokenParams{UserID: userID, Purpose: purpose, TokenHash: hash, TtlSeconds: ttl.Seconds()})
	if err != nil {
		return "", fmt.Errorf("issue token: %w", err)
	}
	return id, nil
}

func (t *identityTx) ConsumeToken(ctx context.Context, purpose string, hash []byte) (string, error) {
	uid, err := t.q.ConsumeUserToken(ctx, sqlcgen.ConsumeUserTokenParams{TokenHash: hash, Purpose: purpose})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", identity.ErrInvalidToken
	}
	if err != nil {
		return "", fmt.Errorf("consume token: %w", err)
	}
	return uid, nil
}

func (t *identityTx) CreateSession(ctx context.Context, userID string, hash []byte, ttl time.Duration) (string, error) {
	r, err := t.q.InsertSession(ctx, sqlcgen.InsertSessionParams{UserID: userID, TokenHash: hash, TtlSeconds: ttl.Seconds()})
	if err != nil {
		return "", fmt.Errorf("create session: %w", err)
	}
	return r.ID, nil
}

func (t *identityTx) SessionByHash(ctx context.Context, hash []byte) (identity.Principal, error) {
	r, err := t.q.GetActiveSession(ctx, hash)
	if err != nil {
		return identity.Principal{}, notFound(err, "get session")
	}
	return identity.Principal{UserID: r.UserID, SessionID: r.ID, EmailVerified: r.EmailVerified}, nil
}

func (t *identityTx) RevokeSession(ctx context.Context, hash []byte) error {
	if err := t.q.RevokeSession(ctx, hash); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	return nil
}

func (t *identityTx) RevokeUserSessions(ctx context.Context, userID string) error {
	if err := t.q.RevokeUserSessions(ctx, userID); err != nil {
		return fmt.Errorf("revoke user sessions: %w", err)
	}
	return nil
}

// Enqueue is ON CONFLICT DO NOTHING: a repeated key is the same message.
func (t *identityTx) Enqueue(ctx context.Context, m identity.OutboxMessage) error {
	if err := t.q.EnqueueOutbox(ctx, sqlcgen.EnqueueOutboxParams{Topic: m.Topic, IdempotencyKey: m.Key, Payload: m.Payload}); err != nil {
		return fmt.Errorf("enqueue %s: %w", m.Topic, err)
	}
	return nil
}

func (t *identityTx) Audit(ctx context.Context, e identity.AuditEvent) error {
	meta := e.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("audit metadata: %w", err)
	}
	var actor *string
	if e.ActorID != "" {
		actor = &e.ActorID
	}
	if err := t.q.InsertAudit(ctx, sqlcgen.InsertAuditParams{ActorID: actor, Action: e.Action, Metadata: b}); err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	return nil
}
