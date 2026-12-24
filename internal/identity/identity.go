// Package identity is registration, email verification, sign-in, sessions and
// password reset. It knows nothing about SQL, HTTP or a hashing library: those
// arrive through the small interfaces below.
package identity

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strings"
	"time"
	"unicode"
)

var (
	// ErrInvalidCredentials is the one answer for a wrong password and an
	// unknown email, so sign-in cannot be used to find out who has an account.
	ErrInvalidCredentials = errors.New("invalid email or password")
	// ErrEmailNotVerified is returned only after the password was right.
	ErrEmailNotVerified = errors.New("email address is not verified")
	// ErrRateLimited means too many attempts; try again later.
	ErrRateLimited = errors.New("too many attempts, try again later")
	// ErrInvalidToken covers unknown, expired, used and wrong-purpose tokens alike.
	ErrInvalidToken = errors.New("link or code is invalid or has expired")
	// ErrUnauthenticated means no valid session.
	ErrUnauthenticated = errors.New("not signed in")
	// ErrNotFound is what a store returns for a missing row.
	ErrNotFound = errors.New("not found")
)

// ValidationError lists what is wrong, by field, in words a user can act on.
type ValidationError struct{ Fields map[string]string }

func (e *ValidationError) Error() string {
	keys := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ": " + e.Fields[k]
	}
	return "invalid input: " + strings.Join(parts, "; ")
}

// Token purposes.
const (
	PurposeVerifyEmail   = "verify_email"
	PurposeResetPassword = "reset_password"
)

// Outbox topic and email templates. The email adapter (Phase 8) renders them.
const (
	TopicEmail            = "email.send"
	TemplateVerifyEmail   = "verify_email"
	TemplateResetPassword = "reset_password"
	TemplatePasswordReset = "password_changed"
)

// Audit actions.
const (
	AuditRegister          = "register"
	AuditRegisterDuplicate = "register_duplicate"
	AuditEmailVerified     = "email_verified"
	AuditVerifyResent      = "verification_resent"
	AuditLoginSuccess      = "login_success"
	AuditLoginFailed       = "login_failed"
	AuditLoginUnverified   = "login_blocked_unverified"
	AuditLogout            = "logout"
	AuditResetRequested    = "password_reset_requested"
	AuditPasswordReset     = "password_reset"
)

type User struct {
	ID              string
	FirstName       string
	LastName        string
	Email           string
	PasswordHash    string
	EmailVerifiedAt *time.Time
}

func (u User) Verified() bool { return u.EmailVerifiedAt != nil }

type NewUser struct{ FirstName, LastName, Email, PasswordHash string }

// Principal is who a request is acting as.
type Principal struct {
	UserID        string
	SessionID     string
	EmailVerified bool
}

type OutboxMessage struct {
	Topic   string
	Key     string
	Payload []byte
}

// Sealer encrypts a value under a context. *secret.Cipher implements it. The
// raw one-time token is sealed before it is queued, so the outbox (which is
// append-only and never deleted) never holds a usable token.
type Sealer interface {
	Encrypt(plaintext, context string) (string, error)
}

// EmailJob is the payload of an email.send message; same shape as split.EmailJob.
type EmailJob struct {
	Template string         `json:"template"`
	UserID   string         `json:"user_id"`
	Data     map[string]any `json:"data,omitempty"`
}

type AuditEvent struct {
	ActorID  string // empty when nobody is signed in
	Action   string
	Metadata map[string]any
}

// Store runs work in one transaction. All identity writes that belong together
// (a user and its verification email, a reset and the revoked sessions) commit
// or roll back together.
type Store interface {
	RunInTx(ctx context.Context, fn func(Tx) error) error
}

// Tx times (expiry, revocation) are decided by the database's clock, so the
// service passes lengths of time, never clock readings.
type Tx interface {
	// CreateUser reports created=false, and writes nothing, if the email exists.
	CreateUser(ctx context.Context, u NewUser) (user User, created bool, err error)
	UserByEmail(ctx context.Context, email string) (User, error)
	UserByID(ctx context.Context, id string) (User, error)
	MarkEmailVerified(ctx context.Context, userID string) error
	SetPassword(ctx context.Context, userID, hash string) error

	// InvalidateTokens retires the user's unused tokens of one purpose.
	InvalidateTokens(ctx context.Context, userID, purpose string) error
	IssueToken(ctx context.Context, userID, purpose string, hash []byte, ttl time.Duration) (id string, err error)
	// ConsumeToken marks a valid token used and returns its owner, or ErrInvalidToken.
	ConsumeToken(ctx context.Context, purpose string, hash []byte) (userID string, err error)

	CreateSession(ctx context.Context, userID string, hash []byte, ttl time.Duration) (sessionID string, err error)
	// SessionByHash returns an unexpired, unrevoked session, or ErrNotFound.
	SessionByHash(ctx context.Context, hash []byte) (Principal, error)
	RevokeSession(ctx context.Context, hash []byte) error
	RevokeUserSessions(ctx context.Context, userID string) error

	Enqueue(ctx context.Context, m OutboxMessage) error
	Audit(ctx context.Context, e AuditEvent) error
}

// Limiter counts attempts in a fixed window. It must not take part in the
// caller's transaction: an attempt that is refused still has to be counted.
type Limiter interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (bool, error)
}

// DeviceBook remembers which networks a user has signed in from. Seen is called
// after every successful sign-in; the first sign-in from a network the user
// has not used before (and after the user has used another) must lead to a
// "new sign-in" email. client is what WithClient recorded. at is the sign-in time.
type DeviceBook interface {
	Seen(ctx context.Context, userID, client string, at time.Time) error
}

type clientCtxKey struct{}

// UnknownClient is counted when nothing called WithClient. Every attempt then
// shares one bucket per email address, which is what WithClient exists to avoid.
const UnknownClient = "unknown"

// WithClient records which client an attempt came from (an address, or an
// address range). The attempt limits that protect one email address are keyed
// by address and client together, so somebody who knows a person's email cannot
// spend that person's whole budget and leave them unable to sign in or reset
// their password. Every HTTP request through httpapi carries it.
func WithClient(ctx context.Context, client string) context.Context {
	if client == "" {
		client = UnknownClient
	}
	return context.WithValue(ctx, clientCtxKey{}, client)
}

// ClientOf returns what WithClient recorded, or UnknownClient.
func ClientOf(ctx context.Context) string {
	if c, ok := ctx.Value(clientCtxKey{}).(string); ok && c != "" {
		return c
	}
	return UnknownClient
}

// Hasher is the password hashing port (argon2id in production).
type Hasher interface {
	Hash(password string) (string, error)
	// Verify reports whether the password matches, and whether the stored hash
	// was made with weaker settings than today's and should be replaced.
	Verify(password, encoded string) (ok, needsRehash bool, err error)
}

// NormalizeEmail trims, lower-cases and validates an email address.
func NormalizeEmail(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "", errors.New("is required")
	}
	if len(s) > 254 {
		return "", errors.New("is too long")
	}
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || a.Name != "" {
		return "", errors.New("is not a valid email address")
	}
	at := strings.LastIndex(s, "@")
	if at < 1 || !strings.Contains(s[at+1:], ".") || strings.HasSuffix(s, ".") {
		return "", errors.New("is not a valid email address")
	}
	return s, nil
}

// Password rules, shown to the user and enforced here: 10 to 128 characters,
// at least one letter and one digit.
const (
	MinPasswordLen = 10
	MaxPasswordLen = 128
)

// PasswordProblem returns why a password is not acceptable, or "".
func PasswordProblem(p string) string {
	n := len([]rune(p))
	switch {
	case n < MinPasswordLen:
		return fmt.Sprintf("must be at least %d characters", MinPasswordLen)
	case len(p) > MaxPasswordLen:
		return fmt.Sprintf("must be at most %d characters", MaxPasswordLen)
	}
	var letter, digit bool
	for _, r := range p {
		letter = letter || unicode.IsLetter(r)
		digit = digit || unicode.IsDigit(r)
	}
	if !letter || !digit {
		return "must contain at least one letter and one number"
	}
	// An offline floor under the breach check, which needs the network. Both
	// of these pass every length and variety rule and are guessed early.
	if distinctRunes(p) < minDistinct {
		return fmt.Sprintf("must use at least %d different characters", minDistinct)
	}
	if hasRun(p, maxRun) {
		return fmt.Sprintf("must not contain %d or more characters in order", maxRun)
	}
	return ""
}

const (
	// minDistinct refuses "aaaaaaaaaa1" and "abababab12" without naming
	// patterns: a password built from two or three characters is weak however
	// they are arranged.
	minDistinct = 5
	// maxRun refuses a password holding "abcdef" or "987654". Shorter runs
	// turn up inside ordinary passwords.
	maxRun = 6
)

func distinctRunes(p string) int {
	seen := map[rune]struct{}{}
	for _, r := range p {
		seen[r] = struct{}{}
	}
	return len(seen)
}

// hasRun reports whether p holds n or more characters each one step up or one
// step down from the last.
func hasRun(p string, n int) bool {
	r := []rune(p)
	up, down := 1, 1
	for i := 1; i < len(r); i++ {
		switch {
		case r[i] == r[i-1]+1:
			up, down = up+1, 1
		case r[i] == r[i-1]-1:
			up, down = 1, down+1
		default:
			up, down = 1, 1
		}
		if up >= n || down >= n {
			return true
		}
	}
	return false
}

// PersonalPasswordProblem returns why a password must not be used by this
// particular person, or "". A password that holds the owner's own name or the
// front of their email address is the first thing anybody who knows them
// tries, and no length rule catches it.
func PersonalPasswordProblem(password string, personal ...string) string {
	lower := strings.ToLower(password)
	for _, v := range personal {
		v = strings.ToLower(strings.TrimSpace(v))
		if i := strings.IndexByte(v, '@'); i > 0 {
			v = v[:i]
		}
		// Short words appear inside ordinary passwords by chance.
		if len([]rune(v)) >= 4 && strings.Contains(lower, v) {
			return "must not contain your name or email address"
		}
	}
	if strings.Contains(lower, "paysplit") {
		return "must not contain the name of this service"
	}
	return ""
}

// Breaches says whether a password is known to have been exposed in a data
// breach somewhere else. Reusing such a password is what makes credential
// stuffing work, and no rule about length or variety can see it.
//
// It is consulted over the network, so it is best effort: the service lets a
// registration or a reset through when the answer cannot be had, rather than
// turning somebody else's outage into one of its own.
type Breaches interface {
	Breached(ctx context.Context, password string) (bool, error)
}
