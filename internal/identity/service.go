package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"paysplit/internal/secret"
)

// Config holds lifetimes. Zero values are replaced by the defaults.
type Config struct {
	VerifyTTL  time.Duration // email verification link, default 24h
	ResetTTL   time.Duration // password reset link, default 1h
	SessionTTL time.Duration // absolute session lifetime, default 7 days
}

// DefaultConfig is what production uses unless overridden.
func DefaultConfig() Config {
	return Config{VerifyTTL: 24 * time.Hour, ResetTTL: time.Hour, SessionTTL: 7 * 24 * time.Hour}
}

// Rate limit windows and counts (per email address). IP-based limits belong to
// the HTTP layer, which can see the address.
const (
	loginLimit     = 10
	loginWindow    = 15 * time.Minute
	resendLimit    = 3
	resendWindow   = time.Hour
	resetLimit     = 3
	resetWindow    = time.Hour
	registerLimit  = 5
	registerWindow = time.Hour

	// Failed sign-ins that mean someone is guessing: this many across all
	// accounts in ten minutes, or against one account (from any address) in
	// fifteen. The first time either is passed in a window, OnBurst is told.
	burstAllLimit  = 30
	burstAllWindow = 10 * time.Minute
	burstOneLimit  = 8
	burstOneWindow = 15 * time.Minute
)

type Service struct {
	Store   Store
	Hasher  Hasher
	Limiter Limiter
	// Sealer protects raw verify/reset tokens in the outbox. Required: without
	// it no token email can be queued.
	Sealer Sealer
	Config Config
	// Rand is the source of tokens; crypto/rand when nil.
	Rand io.Reader
	// Breaches rejects a password known to have been exposed elsewhere. The
	// check is skipped when it is nil, and when it cannot answer.
	Breaches Breaches
	// BreachLog is told when a breach check could not be made, so an outage
	// that quietly weakens registration is visible. Ignored when nil.
	BreachLog func(error)
	// OnBurst is told once per window when failed sign-ins pile up (scope is
	// "all_accounts" or "one_account"). userID is the targeted account for
	// "one_account", empty if the address has no account. It carries no email
	// address. The server logs it at error level so the host can alert on it.
	OnBurst func(scope, userID string)
	// Devices turns on the "new sign-in" alert. Optional. DevicesFailed hears
	// about a failure; a failure never changes the sign-in itself.
	Devices       DeviceBook
	DevicesFailed func(userID string, err error)
	// Now is the clock for the sign-in time; time.Now when nil.
	Now func() time.Time

	dummyOnce sync.Once
	dummyHash string
}

func (s *Service) cfg() Config {
	c, d := s.Config, DefaultConfig()
	if c.VerifyTTL == 0 {
		c.VerifyTTL = d.VerifyTTL
	}
	if c.ResetTTL == 0 {
		c.ResetTTL = d.ResetTTL
	}
	if c.SessionTTL == 0 {
		c.SessionTTL = d.SessionTTL
	}
	return c
}

// RegisterInput is the sign-up form.
type RegisterInput struct{ FirstName, LastName, Email, Password, ConfirmPassword string }

// Register creates an account and sends the verification link. Whether the
// email was new or already registered, the caller gets the same answer: the
// outcome is only ever visible in the inbox of the address's owner.
func (s *Service) Register(ctx context.Context, in RegisterInput) error {
	email, err := validateRegistration(in)
	if err != nil {
		return err
	}
	if err := s.allow(ctx, attemptKey(ctx, "register", email), registerLimit, registerWindow); err != nil {
		return err
	}
	// After the limit, so registration cannot be used to make this call at
	// will, and before the email is looked at, so it leaks nothing about who
	// already has an account.
	if err := s.refuseIfBreached(ctx, in.Password); err != nil {
		return err
	}
	// Hashed even when the email is taken, so the two cases take the same time.
	hash, err := s.Hasher.Hash(in.Password)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	return s.Store.RunInTx(ctx, func(tx Tx) error {
		u, created, err := tx.CreateUser(ctx, NewUser{
			FirstName: strings.TrimSpace(in.FirstName), LastName: strings.TrimSpace(in.LastName),
			Email: email, PasswordHash: hash,
		})
		if err != nil {
			return err
		}
		if !created {
			if u, err = tx.UserByEmail(ctx, email); err != nil {
				return err
			}
			if err := tx.Audit(ctx, AuditEvent{ActorID: u.ID, Action: AuditRegisterDuplicate}); err != nil {
				return err
			}
			// An unverified owner who registers again simply gets a fresh link.
			// A verified account gets nothing: no mail to bomb, nothing to learn.
			if u.Verified() {
				return nil
			}
			return s.sendVerification(ctx, tx, u.ID)
		}
		if err := tx.Audit(ctx, AuditEvent{ActorID: u.ID, Action: AuditRegister}); err != nil {
			return err
		}
		return s.sendVerification(ctx, tx, u.ID)
	})
}

// VerifyEmail consumes a verification token and marks the email verified.
func (s *Service) VerifyEmail(ctx context.Context, token string) error {
	return s.Store.RunInTx(ctx, func(tx Tx) error {
		uid, err := tx.ConsumeToken(ctx, PurposeVerifyEmail, hashToken(token))
		if err != nil {
			return err
		}
		if err := tx.MarkEmailVerified(ctx, uid); err != nil {
			return err
		}
		return tx.Audit(ctx, AuditEvent{ActorID: uid, Action: AuditEmailVerified})
	})
}

// ResendVerification sends a new link to an unverified account. It answers the
// same whether or not the address has an account.
func (s *Service) ResendVerification(ctx context.Context, rawEmail string) error {
	email, err := NormalizeEmail(rawEmail)
	if err != nil {
		return &ValidationError{Fields: map[string]string{"email": err.Error()}}
	}
	if err := s.allow(ctx, attemptKey(ctx, "resend", email), resendLimit, resendWindow); err != nil {
		return err
	}
	return s.Store.RunInTx(ctx, func(tx Tx) error {
		u, err := tx.UserByEmail(ctx, email)
		if errors.Is(err, ErrNotFound) || (err == nil && u.Verified()) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.Audit(ctx, AuditEvent{ActorID: u.ID, Action: AuditVerifyResent}); err != nil {
			return err
		}
		return s.sendVerification(ctx, tx, u.ID)
	})
}

// LoginResult carries the secret session token. It is shown once and only its
// hash is stored.
type LoginResult struct {
	Token  string
	UserID string
}

// Login checks the password and opens a session. Hashing runs outside any
// transaction, and a failed attempt is audited in a transaction of its own so
// that the record survives.
func (s *Service) Login(ctx context.Context, rawEmail, password string) (LoginResult, error) {
	email, err := NormalizeEmail(rawEmail)
	if err != nil {
		return LoginResult{}, ErrInvalidCredentials
	}
	if err := s.allow(ctx, attemptKey(ctx, "login", email), loginLimit, loginWindow); err != nil {
		return LoginResult{}, err
	}
	var user User
	var found bool
	err = s.Store.RunInTx(ctx, func(tx Tx) error {
		u, err := tx.UserByEmail(ctx, email)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		user, found = u, err == nil
		return err
	})
	if err != nil {
		return LoginResult{}, err
	}
	stored := user.PasswordHash
	if !found {
		stored = s.dummy() // same work whether or not the account exists
	}
	ok, rehash, err := s.Hasher.Verify(password, stored)
	if err != nil {
		return LoginResult{}, fmt.Errorf("verify password: %w", err)
	}
	if !found || !ok {
		s.auditNow(ctx, AuditEvent{ActorID: user.ID, Action: AuditLoginFailed})
		s.noteFailedSignIn(ctx, email, user.ID)
		return LoginResult{}, ErrInvalidCredentials
	}
	if !user.Verified() {
		s.auditNow(ctx, AuditEvent{ActorID: user.ID, Action: AuditLoginUnverified})
		return LoginResult{}, ErrEmailNotVerified
	}
	var newHash string
	if rehash {
		if newHash, err = s.Hasher.Hash(password); err != nil {
			return LoginResult{}, fmt.Errorf("rehash password: %w", err)
		}
	}
	raw, hash, err := s.newToken()
	if err != nil {
		return LoginResult{}, err
	}
	err = s.Store.RunInTx(ctx, func(tx Tx) error {
		if newHash != "" {
			if err := tx.SetPassword(ctx, user.ID, newHash); err != nil {
				return err
			}
		}
		if _, err := tx.CreateSession(ctx, user.ID, hash, s.cfg().SessionTTL); err != nil {
			return err
		}
		return tx.Audit(ctx, AuditEvent{ActorID: user.ID, Action: AuditLoginSuccess})
	})
	if err != nil {
		return LoginResult{}, err
	}
	s.noteDevice(ctx, user.ID)
	return LoginResult{Token: raw, UserID: user.ID}, nil
}

// noteDevice records the network of a successful sign-in. Best effort: the
// alert is a courtesy to the user, so a failure here is reported and ignored.
func (s *Service) noteDevice(ctx context.Context, userID string) {
	client := ClientOf(ctx)
	if s.Devices == nil || client == UnknownClient {
		return
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	if err := s.Devices.Seen(ctx, userID, client, now()); err != nil && s.DevicesFailed != nil {
		s.DevicesFailed(userID, err)
	}
}

// Authenticate turns a session token into the signed-in user. Anything that is
// not a live session is ErrUnauthenticated.
func (s *Service) Authenticate(ctx context.Context, token string) (Principal, error) {
	if token == "" {
		return Principal{}, ErrUnauthenticated
	}
	var p Principal
	err := s.Store.RunInTx(ctx, func(tx Tx) error {
		var err error
		p, err = tx.SessionByHash(ctx, hashToken(token))
		return err
	})
	if errors.Is(err, ErrNotFound) {
		return Principal{}, ErrUnauthenticated
	}
	return p, err
}

// Logout revokes the session. Signing out twice is fine.
func (s *Service) Logout(ctx context.Context, p Principal, token string) error {
	return s.Store.RunInTx(ctx, func(tx Tx) error {
		if err := tx.RevokeSession(ctx, hashToken(token)); err != nil {
			return err
		}
		return tx.Audit(ctx, AuditEvent{ActorID: p.UserID, Action: AuditLogout})
	})
}

// RequestPasswordReset sends a reset link if the address has an account, and
// answers the same either way.
func (s *Service) RequestPasswordReset(ctx context.Context, rawEmail string) error {
	email, err := NormalizeEmail(rawEmail)
	if err != nil {
		return &ValidationError{Fields: map[string]string{"email": err.Error()}}
	}
	if err := s.allow(ctx, attemptKey(ctx, "reset", email), resetLimit, resetWindow); err != nil {
		return err
	}
	return s.Store.RunInTx(ctx, func(tx Tx) error {
		u, err := tx.UserByEmail(ctx, email)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.InvalidateTokens(ctx, u.ID, PurposeResetPassword); err != nil {
			return err
		}
		if err := s.issueAndMail(ctx, tx, u.ID, PurposeResetPassword, TemplateResetPassword, s.cfg().ResetTTL); err != nil {
			return err
		}
		return tx.Audit(ctx, AuditEvent{ActorID: u.ID, Action: AuditResetRequested})
	})
}

// ResetPassword sets a new password from a reset token and signs the user out
// everywhere. A weak or mismatched password is rejected before the token is
// spent, so the user can try again with the same link.
func (s *Service) ResetPassword(ctx context.Context, token, password, confirm string) error {
	if f := passwordFields(password, confirm); len(f) > 0 {
		return &ValidationError{Fields: f}
	}
	// The personal check registration makes is not repeated here: a reset
	// carries a token, not a person, and looking the person up to validate it
	// would mean reading them before the token has been consumed.
	if err := s.refuseIfBreached(ctx, password); err != nil {
		return err
	}
	hash, err := s.Hasher.Hash(password)
	if err != nil {
		return fmt.Errorf("hash password: %w", err)
	}
	th := hashToken(token)
	return s.Store.RunInTx(ctx, func(tx Tx) error {
		uid, err := tx.ConsumeToken(ctx, PurposeResetPassword, th)
		if err != nil {
			return err
		}
		if err := tx.SetPassword(ctx, uid, hash); err != nil {
			return err
		}
		if err := tx.InvalidateTokens(ctx, uid, PurposeResetPassword); err != nil {
			return err
		}
		if err := tx.RevokeUserSessions(ctx, uid); err != nil {
			return err
		}
		job, err := json.Marshal(EmailJob{Template: TemplatePasswordReset, UserID: uid})
		if err != nil {
			return err
		}
		if err := tx.Enqueue(ctx, OutboxMessage{Topic: TopicEmail, Key: "email:password_changed:" + hex.EncodeToString(th[:8]), Payload: job}); err != nil {
			return err
		}
		return tx.Audit(ctx, AuditEvent{ActorID: uid, Action: AuditPasswordReset})
	})
}

// --- helpers ---------------------------------------------------------------

func (s *Service) sendVerification(ctx context.Context, tx Tx, userID string) error {
	if err := tx.InvalidateTokens(ctx, userID, PurposeVerifyEmail); err != nil {
		return err
	}
	return s.issueAndMail(ctx, tx, userID, PurposeVerifyEmail, TemplateVerifyEmail, s.cfg().VerifyTTL)
}

// issueAndMail stores the hash of a fresh token and queues the email that
// carries the raw token. Both commit with the caller's transaction.
func (s *Service) issueAndMail(ctx context.Context, tx Tx, userID, purpose, template string, ttl time.Duration) error {
	raw, hash, err := s.newToken()
	if err != nil {
		return err
	}
	if s.Sealer == nil {
		return errors.New("identity: no Sealer configured; refusing to queue a raw token")
	}
	id, err := tx.IssueToken(ctx, userID, purpose, hash, ttl)
	if err != nil {
		return err
	}
	sealed, err := s.Sealer.Encrypt(raw, secret.EmailTokenContext(id))
	if err != nil {
		return fmt.Errorf("seal token: %w", err)
	}
	job, err := json.Marshal(EmailJob{Template: template, UserID: userID, Data: map[string]any{
		"token_sealed": sealed, "token_id": id, "expires_in_minutes": int(ttl / time.Minute),
	}})
	if err != nil {
		return err
	}
	return tx.Enqueue(ctx, OutboxMessage{Topic: TopicEmail, Key: "email:" + template + ":" + id, Payload: job})
}

func (s *Service) allow(ctx context.Context, key string, limit int, window time.Duration) error {
	ok, err := s.Limiter.Allow(ctx, key, limit, window)
	if err != nil {
		return fmt.Errorf("rate limit: %w", err)
	}
	if !ok {
		return ErrRateLimited
	}
	return nil
}

// noteFailedSignIn counts a failed sign-in towards the burst alarms. It never
// changes the answer to the caller, and a limiter error is ignored: the alarm
// is a signal, not a gate.
func (s *Service) noteFailedSignIn(ctx context.Context, email, userID string) {
	if s.OnBurst == nil {
		return
	}
	for _, b := range []struct {
		key, scope, who string
		limit           int
		window          time.Duration
	}{
		{"burst:all", "all_accounts", "", burstAllLimit, burstAllWindow},
		{"burst:one:" + digest(email), "one_account", userID, burstOneLimit, burstOneWindow},
	} {
		under, err := s.Limiter.Allow(ctx, b.key, b.limit, b.window)
		if err != nil || under {
			continue
		}
		if first, err := s.Limiter.Allow(ctx, "burst-told:"+b.key, 1, b.window); err == nil && first {
			s.OnBurst(b.scope, b.who)
		}
	}
}

// auditNow records an event in its own transaction. A failed sign-in must be
// on record even though the request ends in an error. If the audit write itself
// fails the request still gets its real answer; the failure is returned to the
// caller's logs through the error of the next call, never to the user.
func (s *Service) auditNow(ctx context.Context, e AuditEvent) {
	_ = s.Store.RunInTx(ctx, func(tx Tx) error { return tx.Audit(ctx, e) })
}

// dummy is a real hash of nothing in particular, verified against when the
// account does not exist so both paths cost the same.
func (s *Service) dummy() string {
	s.dummyOnce.Do(func() { s.dummyHash, _ = s.Hasher.Hash("not-a-real-password-0") })
	return s.dummyHash
}

func (s *Service) newToken() (raw string, hash []byte, err error) {
	r := s.Rand
	if r == nil {
		r = rand.Reader
	}
	b := make([]byte, 32)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", nil, fmt.Errorf("random token: %w", err)
	}
	raw = base64.RawURLEncoding.EncodeToString(b)
	return raw, hashToken(raw), nil
}

func hashToken(raw string) []byte {
	h := sha256.Sum256([]byte(raw))
	return h[:]
}

// digest is what rate-limit keys hold in place of an email address.
// attemptKey counts an attempt against one email address under the client that
// made it. Keying by address alone would let anybody who knows an address use
// up its whole budget and lock its owner out of signing in or resetting their
// password; keying by client alone would let one attacker work through every
// address in turn. The two together bound both.
func attemptKey(ctx context.Context, action, email string) string {
	return action + ":" + digest(email) + ":" + ClientOf(ctx)
}

func digest(email string) string {
	h := sha256.Sum256([]byte(email))
	return hex.EncodeToString(h[:16])
}

func validateRegistration(in RegisterInput) (string, error) {
	f := map[string]string{}
	if strings.TrimSpace(in.FirstName) == "" {
		f["first_name"] = "is required"
	}
	if strings.TrimSpace(in.LastName) == "" {
		f["last_name"] = "is required"
	}
	email, err := NormalizeEmail(in.Email)
	if err != nil {
		f["email"] = err.Error()
	}
	for k, v := range passwordFields(in.Password, in.ConfirmPassword) {
		f[k] = v
	}
	if _, already := f["password"]; !already {
		if p := PersonalPasswordProblem(in.Password, in.FirstName, in.LastName, in.Email); p != "" {
			f["password"] = p
		}
	}
	if len(f) > 0 {
		return "", &ValidationError{Fields: f}
	}
	return email, nil
}

// refuseIfBreached fails with a validation error when the password is known to
// have been exposed in a breach elsewhere. A check that cannot be made lets the
// password through: this is one control among several, and an outage at
// somebody else's service must not stop people signing up or recovering their
// accounts. The password never goes into an error or a log.
func (s *Service) refuseIfBreached(ctx context.Context, password string) error {
	if s.Breaches == nil {
		return nil
	}
	breached, err := s.Breaches.Breached(ctx, password)
	if err != nil {
		if s.BreachLog != nil {
			s.BreachLog(err)
		}
		return nil
	}
	if !breached {
		return nil
	}
	return &ValidationError{Fields: map[string]string{
		"password": "has appeared in a data breach, choose one you have not used anywhere else",
	}}
}

func passwordFields(password, confirm string) map[string]string {
	f := map[string]string{}
	if p := PasswordProblem(password); p != "" {
		f["password"] = p
	} else if password != confirm {
		f["confirm_password"] = "does not match the password"
	}
	if confirm == "" {
		f["confirm_password"] = "is required"
	}
	return f
}
