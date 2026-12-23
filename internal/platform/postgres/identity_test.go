package postgres_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"paysplit/internal/identity"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/secret"
)

// pgHasher keeps the tests independent of argon2's cost.
type pgHasher struct{}

func (pgHasher) Hash(p string) (string, error) { return "h:" + p, nil }
func (pgHasher) Verify(p, enc string) (bool, bool, error) {
	return enc == "h:"+p, false, nil
}

type idFixture struct {
	execFixture
	st  *postgres.IdentityStore
	svc *identity.Service
}

func newIDFixture(t *testing.T) idFixture {
	f := newExecFixture(t)
	st := postgres.NewIdentityStore(f.pool)
	return idFixture{execFixture: f, st: st, svc: &identity.Service{Store: st, Hasher: pgHasher{}, Limiter: st, Sealer: idTestCipher}}
}

const idPW = "correct horse 9 battery"

func (f idFixture) email(t *testing.T) string {
	return "t-" + strings.ReplaceAll(f.uuid(t), "-", "") + "@example.com"
}

func (f idFixture) register(t *testing.T, email string) error {
	return f.svc.Register(f.ctx, identity.RegisterInput{FirstName: "A", LastName: "B", Email: email, Password: idPW, ConfirmPassword: idPW})
}

func (f idFixture) userID(t *testing.T, email string) string {
	var id string
	must(t, f.pool.QueryRow(f.ctx, `SELECT id FROM users WHERE email=$1`, email).Scan(&id))
	return id
}

// emailToken reads the raw token out of the newest queued email of a template.
func (f idFixture) emailToken(t *testing.T, userID, template string) string {
	var sealed, id string
	must(t, f.pool.QueryRow(f.ctx, `SELECT payload->'data'->>'token_sealed', payload->'data'->>'token_id' FROM outbox_messages
		WHERE topic='email.send' AND payload->>'template'=$1 AND payload->>'user_id'=$2
		ORDER BY created_at DESC, id DESC LIMIT 1`, template, userID).Scan(&sealed, &id))
	tok, err := idTestCipher.Decrypt(sealed, secret.EmailTokenContext(id))
	must(t, err)
	if n := f.count(t, `SELECT count(*) FROM outbox_messages WHERE payload::text LIKE '%' || $1 || '%'`, tok); n != 0 {
		t.Fatal("raw token stored in the outbox")
	}
	return tok
}

func (f idFixture) count(t *testing.T, q string, args ...any) int {
	var n int
	must(t, f.pool.QueryRow(f.ctx, q, args...).Scan(&n))
	return n
}

func TestIdentityFlowOnPostgres(t *testing.T) {
	f := newIDFixture(t)
	email := f.email(t)
	must(t, f.register(t, email))
	uid := f.userID(t, email)

	var hash string
	var verified bool
	must(t, f.pool.QueryRow(f.ctx, `SELECT password_hash, email_verified_at IS NOT NULL FROM users WHERE id=$1`, uid).Scan(&hash, &verified))
	if hash != "h:"+idPW || verified {
		t.Fatalf("hash %q verified %v", hash, verified)
	}

	if _, err := f.svc.Login(f.ctx, email, idPW); !errors.Is(err, identity.ErrEmailNotVerified) {
		t.Fatalf("got %v", err)
	}
	tok := f.emailToken(t, uid, identity.TemplateVerifyEmail)
	must(t, f.svc.VerifyEmail(f.ctx, tok))
	if err := f.svc.VerifyEmail(f.ctx, tok); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("a link works once: %v", err)
	}

	// Only hashes are stored: the raw token is nowhere in the tables.
	if n := f.count(t, `SELECT count(*) FROM user_tokens WHERE user_id=$1 AND encode(token_hash,'escape') = $2`, uid, tok); n != 0 {
		t.Fatal("raw token stored")
	}

	res, err := f.svc.Login(f.ctx, email, idPW)
	must(t, err)
	if n := f.count(t, `SELECT count(*) FROM sessions WHERE user_id=$1 AND encode(token_hash,'escape') = $2`, uid, res.Token); n != 0 {
		t.Fatal("raw session token stored")
	}
	p, err := f.svc.Authenticate(f.ctx, res.Token)
	must(t, err)
	if p.UserID != uid || !p.EmailVerified {
		t.Fatalf("principal %+v", p)
	}
	must(t, f.svc.Logout(f.ctx, p, res.Token))
	if _, err := f.svc.Authenticate(f.ctx, res.Token); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("got %v", err)
	}

	// A failed sign-in is audited even though the request ended in an error.
	if _, err := f.svc.Login(f.ctx, email, "wrong password 1"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("got %v", err)
	}
	if n := f.count(t, `SELECT count(*) FROM audit_log WHERE actor_id=$1 AND action='login_failed'`, uid); n != 1 {
		t.Fatalf("%d login_failed rows", n)
	}
	// No secret anywhere in the audit rows or queued mail.
	if n := f.count(t, `SELECT count(*) FROM audit_log WHERE actor_id=$1 AND (metadata::text LIKE '%'||$2||'%' OR metadata::text LIKE '%'||$3||'%')`, uid, idPW, res.Token); n != 0 {
		t.Fatal("secret in audit log")
	}
}

func TestConcurrentRegistrationsOfOneEmailCreateOneUser(t *testing.T) {
	f := newIDFixture(t)
	email := f.email(t)
	var wg sync.WaitGroup
	var failed atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 5 per hour is the limit: refused attempts are fine, errors are not.
			if err := f.register(t, email); err != nil && !errors.Is(err, identity.ErrRateLimited) {
				failed.Add(1)
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := f.count(t, `SELECT count(*) FROM users WHERE email=$1`, email); n != 1 || failed.Load() != 0 {
		t.Fatalf("%d users, %d failures", n, failed.Load())
	}
	// The owner has at least one live link. Racing re-registrations may each
	// leave one (both go to the owner's inbox), so no exact count is asserted.
	uid := f.userID(t, email)
	if n := f.count(t, `SELECT count(*) FROM user_tokens WHERE user_id=$1 AND purpose='verify_email' AND used_at IS NULL`, uid); n < 1 {
		t.Fatalf("%d live verification tokens", n)
	}
}

func TestOneVerificationLinkVerifiesOnceUnderRace(t *testing.T) {
	f := newIDFixture(t)
	email := f.email(t)
	must(t, f.register(t, email))
	tok := f.emailToken(t, f.userID(t, email), identity.TemplateVerifyEmail)
	var wg sync.WaitGroup
	var wins atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f.svc.VerifyEmail(f.ctx, tok); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d winners, want 1", wins.Load())
	}
}

func TestExpiryIsDecidedByTheDatabaseClock(t *testing.T) {
	f := newIDFixture(t)
	email := f.email(t)
	must(t, f.register(t, email))
	uid := f.userID(t, email)
	tok := f.emailToken(t, uid, identity.TemplateVerifyEmail)

	_, err := f.pool.Exec(f.ctx, `UPDATE user_tokens SET expires_at = now() - interval '1 second' WHERE user_id=$1`, uid)
	must(t, err)
	if err := f.svc.VerifyEmail(f.ctx, tok); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("expired link accepted: %v", err)
	}
	must(t, f.svc.ResendVerification(f.ctx, email))
	must(t, f.svc.VerifyEmail(f.ctx, f.emailToken(t, uid, identity.TemplateVerifyEmail)))

	res, err := f.svc.Login(f.ctx, email, idPW)
	must(t, err)
	if _, err := f.svc.Authenticate(f.ctx, res.Token); err != nil {
		t.Fatal(err)
	}
	_, err = f.pool.Exec(f.ctx, `UPDATE sessions SET expires_at = now() - interval '1 second' WHERE user_id=$1`, uid)
	must(t, err)
	if _, err := f.svc.Authenticate(f.ctx, res.Token); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("expired session accepted: %v", err)
	}
	// The lifetime set at login is the configured one, from the database's now().
	res, err = f.svc.Login(f.ctx, email, idPW)
	must(t, err)
	var ok bool
	must(t, f.pool.QueryRow(f.ctx, `SELECT expires_at BETWEEN now() + interval '6 days 23 hours' AND now() + interval '7 days 1 minute'
		FROM sessions WHERE user_id=$1 ORDER BY created_at DESC LIMIT 1`, uid).Scan(&ok))
	if !ok {
		t.Fatal("session lifetime is not 7 days")
	}
}

func TestPasswordResetOnPostgresEndsEverySession(t *testing.T) {
	f := newIDFixture(t)
	email := f.email(t)
	must(t, f.register(t, email))
	uid := f.userID(t, email)
	must(t, f.svc.VerifyEmail(f.ctx, f.emailToken(t, uid, identity.TemplateVerifyEmail)))
	a, err := f.svc.Login(f.ctx, email, idPW)
	must(t, err)
	b, err := f.svc.Login(f.ctx, email, idPW)
	must(t, err)

	must(t, f.svc.RequestPasswordReset(f.ctx, email))
	must(t, f.svc.ResetPassword(f.ctx, f.emailToken(t, uid, identity.TemplateResetPassword), "brand new pass 5", "brand new pass 5"))
	for _, s := range []string{a.Token, b.Token} {
		if _, err := f.svc.Authenticate(f.ctx, s); !errors.Is(err, identity.ErrUnauthenticated) {
			t.Fatalf("session survived the reset: %v", err)
		}
	}
	if _, err := f.svc.Login(f.ctx, email, "brand new pass 5"); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT count(*) FROM outbox_messages WHERE topic='email.send' AND payload->>'template'='password_changed' AND payload->>'user_id'=$1`, uid); n != 1 {
		t.Fatalf("%d password_changed emails", n)
	}
}

func TestRateLimitOnPostgres(t *testing.T) {
	f := newIDFixture(t)
	key := "test:" + f.uuid(t)
	for i := 1; i <= 3; i++ {
		ok, err := f.st.Allow(f.ctx, key, 3, time.Hour)
		must(t, err)
		if !ok {
			t.Fatalf("attempt %d refused", i)
		}
	}
	if ok, _ := f.st.Allow(f.ctx, key, 3, time.Hour); ok {
		t.Fatal("4th attempt allowed")
	}
	if ok, _ := f.st.Allow(f.ctx, "test:"+f.uuid(t), 3, time.Hour); !ok {
		t.Fatal("another key is affected")
	}
	// The window passing starts a fresh count.
	_, err := f.pool.Exec(f.ctx, `UPDATE rate_limits SET window_start = now() - interval '2 hours' WHERE key=$1`, key)
	must(t, err)
	if ok, _ := f.st.Allow(f.ctx, key, 3, time.Hour); !ok {
		t.Fatal("a new window must allow again")
	}
	if n := f.count(t, `SELECT hits FROM rate_limits WHERE key=$1`, key); n != 1 {
		t.Fatalf("hits %d after reset", n)
	}

	// Twenty racing attempts against a limit of 5: exactly 5 get through.
	race := "test:" + f.uuid(t)
	var wg sync.WaitGroup
	var allowed atomic.Int32
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, err := f.st.Allow(context.Background(), race, 5, time.Hour); err == nil && ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 5 {
		t.Fatalf("%d allowed, want 5", allowed.Load())
	}
}

func TestIdentityTablesRefuseWhatTheyShould(t *testing.T) {
	f := newIDFixture(t)
	email := f.email(t)
	must(t, f.register(t, email))
	uid := f.userID(t, email)
	must(t, f.svc.VerifyEmail(f.ctx, f.emailToken(t, uid, identity.TemplateVerifyEmail)))
	_, err := f.svc.Login(f.ctx, email, "wrong password 1")
	if !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatal(err)
	}
	var auditID int64
	must(t, f.pool.QueryRow(f.ctx, `SELECT id FROM audit_log WHERE actor_id=$1 LIMIT 1`, uid).Scan(&auditID))

	tests := []struct {
		name, sql string
		args      []any
		code      string
	}{
		{"delete a user", `DELETE FROM users WHERE id=$1`, []any{uid}, pgRestrict},
		{"truncate users", `TRUNCATE users, user_tokens, sessions, kyc_profiles, kyc_identifiers, salary_accounts, wallets, beneficiaries, split_rules, user_profiles, wallet_movements, kyc_liveness_sessions`, nil, pgRestrict},
		{"upper-case email", `INSERT INTO users (first_name,last_name,email,password_hash) VALUES ('a','b','Mixed@Example.com','x')`, nil, pgCheckViolation},
		{"duplicate email", `INSERT INTO users (first_name,last_name,email,password_hash) VALUES ('a','b',$1,'x')`, []any{email}, "23505"},
		{"empty first name", `INSERT INTO users (first_name,last_name,email,password_hash) VALUES ('','b','e-'||gen_random_uuid()||'@x.co','x')`, nil, pgCheckViolation},
		{"short token hash", `INSERT INTO user_tokens (user_id,purpose,token_hash,expires_at) VALUES ($1,'verify_email','\x00',now())`, []any{uid}, pgCheckViolation},
		{"unknown token purpose", `INSERT INTO user_tokens (user_id,purpose,token_hash,expires_at) VALUES ($1,'other',decode(md5('a')||md5('b'),'hex'),now())`, []any{uid}, pgCheckViolation},
		{"token for a missing user", `INSERT INTO user_tokens (user_id,purpose,token_hash,expires_at) VALUES (gen_random_uuid(),'verify_email',decode(md5('c')||md5('d'),'hex'),now())`, nil, "23503"},
		{"edit an audit row", `UPDATE audit_log SET action='x' WHERE id=$1`, []any{auditID}, pgRestrict},
		{"delete an audit row", `DELETE FROM audit_log WHERE id=$1`, []any{auditID}, pgRestrict},
		{"truncate the audit log", `TRUNCATE audit_log`, nil, pgRestrict},
		{"empty audit action", `INSERT INTO audit_log (action) VALUES ('')`, nil, pgCheckViolation},
		{"zero rate-limit hits", `INSERT INTO rate_limits (key,hits) VALUES ('k-'||gen_random_uuid(),0)`, nil, pgCheckViolation},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.pool.Exec(f.ctx, tc.sql, tc.args...)
			wantCode(t, err, tc.code)
		})
	}
}

// idTestCipher seals tokens in these tests; the key is fixed and worthless.
var idTestCipher = func() *secret.Cipher {
	c, err := secret.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		panic(err)
	}
	return c
}()
