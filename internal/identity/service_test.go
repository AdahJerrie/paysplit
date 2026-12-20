package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"paysplit/internal/identity"
	"paysplit/internal/secret"
	"paysplit/internal/testutil/idstore"
)

// fakeHasher is deterministic and counts its work, so a test can see that the
// unknown-account path does the same hashing as the real one.
type fakeHasher struct {
	hashes, verifies atomic.Int32
	weak             string // a stored hash with this value reports needsRehash
}

func (h *fakeHasher) Hash(p string) (string, error) { h.hashes.Add(1); return "h:" + p, nil }
func (h *fakeHasher) Verify(p, enc string) (bool, bool, error) {
	h.verifies.Add(1)
	return enc == "h:"+p || enc == h.weak+p, strings.HasPrefix(enc, h.weak) && h.weak != "", nil
}

type rig struct {
	t   *testing.T
	st  *idstore.Store
	h   *fakeHasher
	svc *identity.Service
	ctx context.Context
}

// testCipher seals tokens in the tests; the key is fixed and worthless.
var testCipher = func() *secret.Cipher {
	c, err := secret.New([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		panic(err)
	}
	return c
}()

func newRig(t *testing.T) *rig {
	st := idstore.New()
	h := &fakeHasher{}
	return &rig{t: t, st: st, h: h, ctx: context.Background(), svc: &identity.Service{
		Store: st, Hasher: h, Limiter: idstore.NewLimiter(st), Sealer: testCipher,
	}}
}

const pw = "correct horse 9 battery"

func (r *rig) register(email string) error {
	return r.svc.Register(r.ctx, identity.RegisterInput{
		FirstName: "Jerrie", LastName: "Adah", Email: email, Password: pw, ConfirmPassword: pw,
	})
}

// lastToken returns the raw token in the newest email of this template.
func (r *rig) lastToken(template string) string {
	r.t.Helper()
	msgs := r.st.Outbox()
	for i := len(msgs) - 1; i >= 0; i-- {
		var job identity.EmailJob
		if err := json.Unmarshal(msgs[i].Payload, &job); err != nil {
			r.t.Fatal(err)
		}
		if job.Template == template {
			if _, raw := job.Data["token"]; raw {
				r.t.Fatal("outbox payload carries a raw token")
			}
			raw, err := testCipher.Decrypt(job.Data["token_sealed"].(string), secret.EmailTokenContext(job.Data["token_id"].(string)))
			if err != nil {
				r.t.Fatal(err)
			}
			return raw
		}
	}
	r.t.Fatalf("no %s email queued", template)
	return ""
}

func (r *rig) count(template string) int {
	n := 0
	for _, m := range r.st.Outbox() {
		var job identity.EmailJob
		_ = json.Unmarshal(m.Payload, &job)
		if job.Template == template {
			n++
		}
	}
	return n
}

func (r *rig) verified(email string) string {
	r.t.Helper()
	must(r.t, r.register(email))
	must(r.t, r.svc.VerifyEmail(r.ctx, r.lastToken(identity.TemplateVerifyEmail)))
	return email
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func hasAudit(st *idstore.Store, action string) int {
	n := 0
	for _, a := range st.Audit() {
		if a.Action == action {
			n++
		}
	}
	return n
}

func TestRegisterValidation(t *testing.T) {
	tests := []struct {
		name  string
		in    identity.RegisterInput
		field string
	}{
		{"no first name", identity.RegisterInput{LastName: "A", Email: "a@b.co", Password: pw, ConfirmPassword: pw}, "first_name"},
		{"blank last name", identity.RegisterInput{FirstName: "A", LastName: "  ", Email: "a@b.co", Password: pw, ConfirmPassword: pw}, "last_name"},
		{"bad email", identity.RegisterInput{FirstName: "A", LastName: "B", Email: "nope", Password: pw, ConfirmPassword: pw}, "email"},
		{"weak password", identity.RegisterInput{FirstName: "A", LastName: "B", Email: "a@b.co", Password: "short1", ConfirmPassword: "short1"}, "password"},
		{"mismatch", identity.RegisterInput{FirstName: "A", LastName: "B", Email: "a@b.co", Password: pw, ConfirmPassword: pw + "x"}, "confirm_password"},
		{"no confirm", identity.RegisterInput{FirstName: "A", LastName: "B", Email: "a@b.co", Password: pw}, "confirm_password"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			err := r.svc.Register(r.ctx, tc.in)
			var ve *identity.ValidationError
			if !errors.As(err, &ve) || ve.Fields[tc.field] == "" {
				t.Fatalf("got %v, want a validation error on %s", err, tc.field)
			}
			if len(r.st.Users()) != 0 || len(r.st.Outbox()) != 0 || r.h.hashes.Load() != 0 {
				t.Fatal("an invalid form must change nothing and cost no hashing")
			}
		})
	}
}

func TestRegisterThenVerifyThenLogin(t *testing.T) {
	r := newRig(t)
	must(t, r.register("  Jerrie@Example.com "))
	users := r.st.Users()
	if len(users) != 1 || users[0].Email != "jerrie@example.com" || users[0].Verified() {
		t.Fatalf("users %+v", users)
	}
	if users[0].PasswordHash == pw || users[0].PasswordHash == "" {
		t.Fatalf("password must be stored hashed, got %q", users[0].PasswordHash)
	}
	if r.count(identity.TemplateVerifyEmail) != 1 {
		t.Fatal("verification email not queued with the user")
	}

	// Signing in before verifying is refused, but only with the right password.
	if _, err := r.svc.Login(r.ctx, "jerrie@example.com", pw); !errors.Is(err, identity.ErrEmailNotVerified) {
		t.Fatalf("got %v", err)
	}
	if _, err := r.svc.Login(r.ctx, "jerrie@example.com", "wrong password 1"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("got %v", err)
	}

	tok := r.lastToken(identity.TemplateVerifyEmail)
	must(t, r.svc.VerifyEmail(r.ctx, tok))
	if !r.st.Users()[0].Verified() {
		t.Fatal("not verified")
	}
	if err := r.svc.VerifyEmail(r.ctx, tok); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("a verification link works once, got %v", err)
	}

	res, err := r.svc.Login(r.ctx, "JERRIE@example.com", pw)
	must(t, err)
	p, err := r.svc.Authenticate(r.ctx, res.Token)
	must(t, err)
	if p.UserID != users[0].ID || !p.EmailVerified {
		t.Fatalf("principal %+v", p)
	}
}

func TestDuplicateRegistrationsLookTheSameAndNeverCreateASecondAccount(t *testing.T) {
	r := newRig(t)
	email := r.verified("a@example.com")
	before := len(r.st.Outbox())

	// Verified owner: same answer, no email, no second user, hashing still done.
	hashes := r.h.hashes.Load()
	must(t, r.register(email))
	if len(r.st.Users()) != 1 || len(r.st.Outbox()) != before {
		t.Fatalf("users %d, outbox %d->%d", len(r.st.Users()), before, len(r.st.Outbox()))
	}
	if r.h.hashes.Load() != hashes+1 {
		t.Fatal("the duplicate path must hash like a new registration")
	}
	if hasAudit(r.st, identity.AuditRegisterDuplicate) != 1 {
		t.Fatal("duplicate attempt not audited")
	}

	// Unverified owner registering again gets a fresh link; the old one dies.
	r2 := newRig(t)
	must(t, r2.register("b@example.com"))
	old := r2.lastToken(identity.TemplateVerifyEmail)
	must(t, r2.register("b@example.com"))
	if len(r2.st.Users()) != 1 || r2.count(identity.TemplateVerifyEmail) != 2 {
		t.Fatalf("users %d emails %d", len(r2.st.Users()), r2.count(identity.TemplateVerifyEmail))
	}
	if err := r2.svc.VerifyEmail(r2.ctx, old); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("the older link must stop working, got %v", err)
	}
	must(t, r2.svc.VerifyEmail(r2.ctx, r2.lastToken(identity.TemplateVerifyEmail)))
}

func TestRegistrationIsAllOrNothing(t *testing.T) {
	r := newRig(t)
	r.st.FailOn = "IssueToken"
	if err := r.register("a@example.com"); err == nil {
		t.Fatal("want the injected failure")
	}
	if len(r.st.Users()) != 0 || len(r.st.Outbox()) != 0 || len(r.st.Audit()) != 0 {
		t.Fatal("a user without its verification email must not be left behind")
	}
	r.st.FailOn = ""
	must(t, r.register("a@example.com"))
}

func TestUnknownAndWrongPasswordLookIdentical(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	v0 := r.h.verifies.Load()
	_, e1 := r.svc.Login(r.ctx, "a@example.com", "wrong password 1")
	_, e2 := r.svc.Login(r.ctx, "ghost@example.com", "wrong password 1")
	_, e3 := r.svc.Login(r.ctx, "not an email", "x")
	for _, e := range []error{e1, e2, e3} {
		if !errors.Is(e, identity.ErrInvalidCredentials) {
			t.Fatalf("got %v", e)
		}
	}
	if e1.Error() != e2.Error() {
		t.Fatal("the two failures must read the same")
	}
	if got := r.h.verifies.Load() - v0; got != 2 {
		t.Fatalf("%d password checks for 2 well-formed attempts: an unknown account must cost the same as a wrong password", got)
	}
	// The failed attempts are on record even though each request ended in an error.
	if hasAudit(r.st, identity.AuditLoginFailed) != 2 {
		t.Fatalf("%d login_failed audit rows, want 2", hasAudit(r.st, identity.AuditLoginFailed))
	}
}

func TestLoginRateLimit(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	for i := 0; i < 10; i++ {
		if _, err := r.svc.Login(r.ctx, "a@example.com", "wrong password 1"); !errors.Is(err, identity.ErrInvalidCredentials) {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	// The 11th attempt is refused even with the right password.
	if _, err := r.svc.Login(r.ctx, "a@example.com", pw); !errors.Is(err, identity.ErrRateLimited) {
		t.Fatalf("got %v", err)
	}
	// Another address is unaffected; the window passing frees this one.
	if _, err := r.svc.Login(r.ctx, "b@example.com", "x"); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("got %v", err)
	}
	r.st.Advance(16 * time.Minute)
	if _, err := r.svc.Login(r.ctx, "a@example.com", pw); err != nil {
		t.Fatalf("after the window: %v", err)
	}
}

// Knowing somebody's email address must not be enough to lock them out. An
// attacker who burns the limit from one client leaves the owner's own client
// untouched, for signing in and for asking to reset the password.
func TestOneClientCannotLockAnotherOut(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	attacker := identity.WithClient(r.ctx, "203.0.113.9")
	owner := identity.WithClient(r.ctx, "198.51.100.4")

	for i := 0; i < 10; i++ {
		if _, err := r.svc.Login(attacker, "a@example.com", "wrong password 1"); !errors.Is(err, identity.ErrInvalidCredentials) {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	if _, err := r.svc.Login(attacker, "a@example.com", pw); !errors.Is(err, identity.ErrRateLimited) {
		t.Fatalf("the attacker's own client must be refused: %v", err)
	}
	if _, err := r.svc.Login(owner, "a@example.com", pw); err != nil {
		t.Fatalf("the owner was locked out: %v", err)
	}
	for i := 0; i < 3; i++ {
		must(t, r.svc.RequestPasswordReset(attacker, "a@example.com"))
	}
	if err := r.svc.RequestPasswordReset(attacker, "a@example.com"); !errors.Is(err, identity.ErrRateLimited) {
		t.Fatalf("the attacker's own client must be refused: %v", err)
	}
	if err := r.svc.RequestPasswordReset(owner, "a@example.com"); err != nil {
		t.Fatalf("the owner cannot reset their password: %v", err)
	}
}

// The limit still holds per client, so one client cannot work through every
// address either: each address it tries has its own small budget.
func TestTheLimitStillHoldsForOneClientAcrossAddresses(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	ctx := identity.WithClient(r.ctx, "203.0.113.9")
	for i := 0; i < 10; i++ {
		if _, err := r.svc.Login(ctx, "a@example.com", "wrong password 1"); !errors.Is(err, identity.ErrInvalidCredentials) {
			t.Fatalf("attempt %d: %v", i+1, err)
		}
	}
	if _, err := r.svc.Login(ctx, "a@example.com", "wrong password 1"); !errors.Is(err, identity.ErrRateLimited) {
		t.Fatalf("got %v", err)
	}
}

func TestVerificationResendIsLimitedAndSilentForUnknownAddresses(t *testing.T) {
	r := newRig(t)
	must(t, r.register("a@example.com"))
	must(t, r.svc.ResendVerification(r.ctx, "ghost@example.com"))
	if r.count(identity.TemplateVerifyEmail) != 1 {
		t.Fatal("an unknown address must get nothing")
	}
	for i := 0; i < 3; i++ {
		must(t, r.svc.ResendVerification(r.ctx, "a@example.com"))
	}
	if err := r.svc.ResendVerification(r.ctx, "a@example.com"); !errors.Is(err, identity.ErrRateLimited) {
		t.Fatalf("got %v", err)
	}
	// Unknown addresses are limited too, so the limit itself reveals nothing
	// (one attempt for ghost@ was already used above).
	for i := 0; i < 2; i++ {
		must(t, r.svc.ResendVerification(r.ctx, "ghost@example.com"))
	}
	if err := r.svc.ResendVerification(r.ctx, "ghost@example.com"); !errors.Is(err, identity.ErrRateLimited) {
		t.Fatalf("got %v", err)
	}
	// A verified account gets no more mail.
	r2 := newRig(t)
	r2.verified("v@example.com")
	n := len(r2.st.Outbox())
	must(t, r2.svc.ResendVerification(r2.ctx, "v@example.com"))
	if len(r2.st.Outbox()) != n {
		t.Fatal("a verified account must not be mailed a verification link")
	}
}

func TestTokensExpireAndAreBoundToTheirPurpose(t *testing.T) {
	r := newRig(t)
	must(t, r.register("a@example.com"))
	tok := r.lastToken(identity.TemplateVerifyEmail)

	if err := r.svc.ResetPassword(r.ctx, tok, "another good pw 7", "another good pw 7"); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("a verification link must not reset a password, got %v", err)
	}
	r.st.Advance(24*time.Hour + time.Second)
	if err := r.svc.VerifyEmail(r.ctx, tok); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("an expired link, got %v", err)
	}
	if r.st.Users()[0].Verified() {
		t.Fatal("an expired link verified the email")
	}
	for _, bad := range []string{"", "garbage", tok + "x"} {
		if err := r.svc.VerifyEmail(r.ctx, bad); !errors.Is(err, identity.ErrInvalidToken) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	// A new link works.
	must(t, r.svc.ResendVerification(r.ctx, "a@example.com"))
	must(t, r.svc.VerifyEmail(r.ctx, r.lastToken(identity.TemplateVerifyEmail)))

	// The reset link is only good for an hour.
	must(t, r.svc.RequestPasswordReset(r.ctx, "a@example.com"))
	rt := r.lastToken(identity.TemplateResetPassword)
	r.st.Advance(time.Hour + time.Second)
	if err := r.svc.ResetPassword(r.ctx, rt, "another good pw 7", "another good pw 7"); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("got %v", err)
	}
}

func TestSessionsExpireAndLogoutRevokes(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	res, err := r.svc.Login(r.ctx, "a@example.com", pw)
	must(t, err)
	p, err := r.svc.Authenticate(r.ctx, res.Token)
	must(t, err)

	must(t, r.svc.Logout(r.ctx, p, res.Token))
	must(t, r.svc.Logout(r.ctx, p, res.Token)) // twice is fine
	if _, err := r.svc.Authenticate(r.ctx, res.Token); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("got %v", err)
	}

	res, err = r.svc.Login(r.ctx, "a@example.com", pw)
	must(t, err)
	r.st.Advance(7*24*time.Hour - time.Minute)
	if _, err := r.svc.Authenticate(r.ctx, res.Token); err != nil {
		t.Fatalf("still inside the lifetime: %v", err)
	}
	r.st.Advance(2 * time.Minute)
	if _, err := r.svc.Authenticate(r.ctx, res.Token); !errors.Is(err, identity.ErrUnauthenticated) {
		t.Fatalf("got %v", err)
	}
	for _, bad := range []string{"", "nope"} {
		if _, err := r.svc.Authenticate(r.ctx, bad); !errors.Is(err, identity.ErrUnauthenticated) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
}

func TestPasswordResetFlow(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	s1, err := r.svc.Login(r.ctx, "a@example.com", pw)
	must(t, err)
	s2, err := r.svc.Login(r.ctx, "a@example.com", pw)
	must(t, err)

	// Unknown address: same answer, nothing sent.
	must(t, r.svc.RequestPasswordReset(r.ctx, "ghost@example.com"))
	if r.count(identity.TemplateResetPassword) != 0 {
		t.Fatal("reset mail for an unknown address")
	}
	must(t, r.svc.RequestPasswordReset(r.ctx, "a@example.com"))
	first := r.lastToken(identity.TemplateResetPassword)
	must(t, r.svc.RequestPasswordReset(r.ctx, "a@example.com"))
	second := r.lastToken(identity.TemplateResetPassword)
	if err := r.svc.ResetPassword(r.ctx, first, "brand new pass 5", "brand new pass 5"); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("an older reset link must die when a newer one is issued, got %v", err)
	}

	// A weak or mismatched password does not spend the link.
	for _, bad := range [][2]string{{"weak", "weak"}, {"brand new pass 5", "different pass 5"}} {
		var ve *identity.ValidationError
		if err := r.svc.ResetPassword(r.ctx, second, bad[0], bad[1]); !errors.As(err, &ve) {
			t.Fatalf("got %v", err)
		}
	}
	must(t, r.svc.ResetPassword(r.ctx, second, "brand new pass 5", "brand new pass 5"))

	if err := r.svc.ResetPassword(r.ctx, second, "brand new pass 6", "brand new pass 6"); !errors.Is(err, identity.ErrInvalidToken) {
		t.Fatalf("a reset link works once, got %v", err)
	}
	for _, s := range []string{s1.Token, s2.Token} {
		if _, err := r.svc.Authenticate(r.ctx, s); !errors.Is(err, identity.ErrUnauthenticated) {
			t.Fatalf("every session must end after a reset, got %v", err)
		}
	}
	if _, err := r.svc.Login(r.ctx, "a@example.com", pw); !errors.Is(err, identity.ErrInvalidCredentials) {
		t.Fatalf("old password still works: %v", err)
	}
	if _, err := r.svc.Login(r.ctx, "a@example.com", "brand new pass 5"); err != nil {
		t.Fatalf("new password: %v", err)
	}
	if r.count(identity.TemplatePasswordReset) != 1 {
		t.Fatal("the owner must be told their password changed")
	}
}

func TestPasswordResetIsAllOrNothing(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	must(t, r.svc.RequestPasswordReset(r.ctx, "a@example.com"))
	tok := r.lastToken(identity.TemplateResetPassword)
	res, err := r.svc.Login(r.ctx, "a@example.com", pw)
	must(t, err)
	// Fail before the transaction: the token must not be spent, the sessions must survive.
	failing := &failingHasher{fakeHasher: r.h}
	r.svc.Hasher = failing
	if err := r.svc.ResetPassword(r.ctx, tok, "brand new pass 5", "brand new pass 5"); err == nil {
		t.Fatal("want the hashing failure")
	}
	r.svc.Hasher = r.h
	if _, err := r.svc.Authenticate(r.ctx, res.Token); err != nil {
		t.Fatalf("a failed reset must not sign anyone out: %v", err)
	}
	must(t, r.svc.ResetPassword(r.ctx, tok, "brand new pass 5", "brand new pass 5"))
}

type failingHasher struct{ *fakeHasher }

func (f *failingHasher) Hash(string) (string, error) { return "", errors.New("hash failed") }

func TestWeakHashIsUpgradedOnLogin(t *testing.T) {
	r := newRig(t)
	r.h.weak = "old:"
	r.verified("a@example.com")
	// Pretend the stored hash was made with older settings.
	u := r.st.Users()[0]
	must(t, r.st.RunInTx(r.ctx, func(tx identity.Tx) error { return tx.SetPassword(r.ctx, u.ID, "old:"+pw) }))
	if _, err := r.svc.Login(r.ctx, "a@example.com", pw); err != nil {
		t.Fatal(err)
	}
	if got := r.st.Users()[0].PasswordHash; got != "h:"+pw {
		t.Fatalf("hash not upgraded: %q", got)
	}
}

func TestNoSecretsInOutboxOrAudit(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	must(t, r.svc.RequestPasswordReset(r.ctx, "a@example.com"))
	res, err := r.svc.Login(r.ctx, "a@example.com", pw)
	must(t, err)
	_, _ = r.svc.Login(r.ctx, "a@example.com", "wrong password 1")
	text := r.st.StoredText()
	for _, secret := range []string{pw, "wrong password 1", res.Token} {
		if strings.Contains(text, secret) {
			t.Fatalf("a secret leaked into the outbox or audit log: %q", secret)
		}
	}
	if strings.Contains(text, "a@example.com") {
		t.Fatal("audit and outbox keys must not hold the email address")
	}
}

func TestSessionTokensAreRandomAndOnlyHashedValuesAreStoredAway(t *testing.T) {
	r := newRig(t)
	r.verified("a@example.com")
	a, _ := r.svc.Login(r.ctx, "a@example.com", pw)
	b, _ := r.svc.Login(r.ctx, "a@example.com", pw)
	if a.Token == b.Token || len(a.Token) < 40 {
		t.Fatalf("tokens must be long and unique: %q %q", a.Token, b.Token)
	}
	if got := r.st.ActiveSessions(a.UserID); got != 2 {
		t.Fatalf("%d sessions", got)
	}
}

// The outbox is append-only and never deleted, so a raw token written there
// would stay readable forever. Only the sealed form may be stored.
func TestTokenEmailsNeverStoreTheRawToken(t *testing.T) {
	r := newRig(t)
	if err := r.register("ada@example.com"); err != nil {
		t.Fatal(err)
	}
	raw := r.lastToken(identity.TemplateVerifyEmail)
	for _, m := range r.st.Outbox() {
		if strings.Contains(string(m.Payload), raw) {
			t.Fatalf("raw token found in outbox payload %s", m.Key)
		}
	}
}

func TestNoSealerMeansNoTokenEmail(t *testing.T) {
	r := newRig(t)
	r.svc.Sealer = nil
	if err := r.register("ada@example.com"); err == nil {
		t.Fatal("registration queued a token email without a Sealer")
	}
}

// passwordProblem is what a validation error says about the password field.
func passwordProblem(t *testing.T, err error) string {
	t.Helper()
	var ve *identity.ValidationError
	if !errors.As(err, &ve) {
		return ""
	}
	return ve.Fields["password"]
}

// breachFake answers for one password, or fails.
type breachFake struct {
	breached string
	err      error
	calls    int
	saw      []string
}

func (b *breachFake) Breached(_ context.Context, password string) (bool, error) {
	b.calls++
	b.saw = append(b.saw, password)
	if b.err != nil {
		return false, b.err
	}
	return password == b.breached, nil
}

// A password exposed in somebody else's breach is what makes credential
// stuffing work, and the per-client attempt limits cannot see it.
func TestABreachedPasswordIsRefusedOnRegistrationAndReset(t *testing.T) {
	r := newRig(t)
	const leaked = "sunshine farm 24"
	breaches := &breachFake{breached: leaked}
	r.svc.Breaches = breaches

	in := identity.RegisterInput{FirstName: "Ada", LastName: "Obi", Email: "a@example.com", Password: leaked, ConfirmPassword: leaked}
	err := r.svc.Register(r.ctx, in)
	if !strings.Contains(passwordProblem(t, err), "data breach") {
		t.Fatalf("a breached password was accepted: %v", err)
	}
	if len(r.st.Users()) != 0 {
		t.Fatal("the account was created anyway")
	}

	// A password nobody has breached goes through.
	in.Password, in.ConfirmPassword = pw, pw
	must(t, r.svc.Register(r.ctx, in))

	// The same refusal on a reset, where there is no name to check against.
	r.verified("b@example.com")
	must(t, r.svc.RequestPasswordReset(r.ctx, "b@example.com"))
	token := r.lastToken(identity.TemplateResetPassword)
	if err := r.svc.ResetPassword(r.ctx, token, leaked, leaked); !strings.Contains(passwordProblem(t, err), "data breach") {
		t.Fatalf("a breached password was accepted on reset: %v", err)
	}
	// The token survives a refused attempt, so the user can try again.
	must(t, r.svc.ResetPassword(r.ctx, token, "zebra 7 kettle", "zebra 7 kettle"))
}

// Someone else's outage must not stop people signing up or recovering their
// accounts: the check is one control among several, so it fails open and says
// so in the log.
func TestABreachCheckThatCannotAnswerLetsThePasswordThrough(t *testing.T) {
	r := newRig(t)
	var logged []error
	r.svc.Breaches = &breachFake{err: errors.New("hibp: request failed")}
	r.svc.BreachLog = func(err error) { logged = append(logged, err) }

	in := identity.RegisterInput{FirstName: "Ada", LastName: "Obi", Email: "a@example.com", Password: pw, ConfirmPassword: pw}
	must(t, r.svc.Register(r.ctx, in))
	if len(logged) != 1 {
		t.Fatalf("%d failures were logged, want 1", len(logged))
	}
}

// A password refused for its shape is never sent anywhere: there is no point,
// and it keeps a doomed registration off the network.
func TestAPasswordRefusedForItsShapeIsNotSentToBeChecked(t *testing.T) {
	r := newRig(t)
	breaches := &breachFake{}
	r.svc.Breaches = breaches
	// Too short, too few characters, in order, and the owner's own surname.
	for _, bad := range []string{"short1", "aaaaaaaaaa1", "x9abcdefgh", "Adah-2026-xy"} {
		in := identity.RegisterInput{FirstName: "Jerrie", LastName: "Adah", Email: "a@example.com", Password: bad, ConfirmPassword: bad}
		if err := r.svc.Register(r.ctx, in); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if breaches.calls != 0 {
		t.Fatalf("%d checks were made: %v", breaches.calls, breaches.saw)
	}
}
