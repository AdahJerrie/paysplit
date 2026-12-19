package email_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"paysplit/internal/email"
	"paysplit/internal/secret"
	"paysplit/internal/worker"
)

func job(t *testing.T, payload string) email.Job {
	t.Helper()
	j, err := email.ParseJob([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func TestRender(t *testing.T) {
	r := email.Recipient{Email: "ada@example.com", FirstName: "Ada"}
	tests := []struct {
		name, payload string
		wantSubject   string
		contains      []string
		wantErr       error
	}{
		{"verify link escapes the token", `{"template":"verify_email","user_id":"u","data":{"token":"a+b&c=d","expires_in_minutes":1440}}`,
			"Confirm your email address", []string{"https://app.example.com/verify-email?token=a%2Bb%26c%3Dd", "1440 minutes", "Hi Ada,"}, nil},
		{"reset link", `{"template":"reset_password","user_id":"u","data":{"token":"tok","expires_in_minutes":60}}`,
			"Reset your password", []string{"https://app.example.com/reset-password?token=tok", "60 minutes"}, nil},
		{"password changed", `{"template":"password_changed","user_id":"u"}`,
			"Your password was changed", []string{"signed out everywhere"}, nil},
		{"salary received shows naira from kobo", `{"template":"salary_received","user_id":"u","data":{"amount_kobo":60000000}}`,
			"Salary received", []string{"₦600000.00"}, nil},
		{"reversed", `{"template":"transfer_reversed","user_id":"u","data":{"amount_kobo":5050}}`,
			"A transfer was reversed", []string{"₦50.50"}, nil},
		{"failed", `{"template":"transfer_failed","user_id":"u","data":{"amount_kobo":100}}`,
			"A transfer failed", []string{"₦1.00"}, nil},
		{"insufficient funds", `{"template":"insufficient_funds","user_id":"u","data":{"requested_kobo":200000,"available_kobo":150000}}`,
			"A split was skipped", []string{"₦2000.00", "₦1500.00"}, nil},
		{"limit skip", `{"template":"insufficient_funds","user_id":"u","data":{"requested_kobo":200000,"available_kobo":150000,"reason":"transfer_limit"}}`,
			"A transfer was skipped: limit reached", []string{"₦2000.00", "₦1500.00", "transfer limit"}, nil},
		{"beneficiary changed", `{"template":"beneficiary_changed","user_id":"u","data":{"bank":"GTBank","account_last4":"3210"}}`,
			"A beneficiary's bank details changed", []string{"GTBank ******3210", "change it back"}, nil},
		{"beneficiary changed without a bank", `{"template":"beneficiary_changed","user_id":"u","data":{"account_last4":"3210"}}`, "", nil, email.ErrBadJob},
		{"beneficiary changed without the last four", `{"template":"beneficiary_changed","user_id":"u","data":{"bank":"GTBank"}}`, "", nil, email.ErrBadJob},
		{"unknown template", `{"template":"nope","user_id":"u"}`, "", nil, email.ErrUnknownTemplate},
		{"verify without token", `{"template":"verify_email","user_id":"u","data":{"expires_in_minutes":5}}`, "", nil, email.ErrBadJob},
		{"verify without expiry", `{"template":"verify_email","user_id":"u","data":{"token":"t"}}`, "", nil, email.ErrBadJob},
		{"amount as string", `{"template":"salary_received","user_id":"u","data":{"amount_kobo":"100"}}`, "", nil, email.ErrBadJob},
		{"amount with decimals", `{"template":"salary_received","user_id":"u","data":{"amount_kobo":10.5}}`, "", nil, email.ErrBadJob},
		{"negative amount", `{"template":"salary_received","user_id":"u","data":{"amount_kobo":-1}}`, "", nil, email.ErrBadJob},
		{"missing amount", `{"template":"transfer_failed","user_id":"u"}`, "", nil, email.ErrBadJob},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			subj, text, err := email.Render(job(t, tc.payload), r, "https://app.example.com/")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || subj != tc.wantSubject {
				t.Fatalf("subject %q err %v", subj, err)
			}
			for _, c := range tc.contains {
				if !strings.Contains(text, c) {
					t.Errorf("body lacks %q:\n%s", c, text)
				}
			}
		})
	}
}

func TestANameCannotAddLinesOrHeaders(t *testing.T) {
	r := email.Recipient{Email: "x@example.com", FirstName: "Ada\r\nBcc: evil@example.com"}
	_, text, err := email.Render(job(t, `{"template":"password_changed","user_id":"u"}`), r, "https://a.example")
	if err != nil || strings.Contains(text, "\r") || !strings.HasPrefix(text, "Hi Ada Bcc: evil@example.com,\n\n") {
		t.Fatalf("err %v text %q", err, text)
	}
	_, text, _ = email.Render(job(t, `{"template":"password_changed","user_id":"u"}`), email.Recipient{}, "https://a.example")
	if !strings.HasPrefix(text, "Hello,\n") {
		t.Fatalf("no name: %q", text)
	}
}

func TestParseJobRefusesIncompleteOrBrokenPayloads(t *testing.T) {
	for _, p := range []string{``, `nope`, `{}`, `{"template":"verify_email"}`, `{"user_id":"u"}`, `[]`} {
		if _, err := email.ParseJob([]byte(p)); !errors.Is(err, email.ErrBadJob) {
			t.Errorf("%q: %v", p, err)
		}
	}
}

// ---- handler ----

type users struct {
	r   email.Recipient
	err error
}

func (u users) Recipient(context.Context, string) (email.Recipient, error) { return u.r, u.err }

type sender struct {
	err  error
	sent []email.Message
}

func (s *sender) Send(_ context.Context, m email.Message) error {
	s.sent = append(s.sent, m)
	return s.err
}

const secretToken = "SUPER-SECRET-TOKEN"

func msg(payload string) worker.Message {
	return worker.Message{ID: "m1", Topic: "email.send", Key: "email:verify_email:abc", Payload: []byte(payload)}
}

var verifyJob = `{"template":"verify_email","user_id":"u1","data":{"token":"` + secretToken + `","expires_in_minutes":60}}`

func TestHandleSendsOnceWithTheOutboxKey(t *testing.T) {
	s := &sender{}
	h := &email.Handler{Users: users{r: email.Recipient{Email: "ada@example.com", FirstName: "Ada"}}, Sender: s, BaseURL: "https://app.example.com"}
	if err := h.Handle(context.Background(), msg(verifyJob)); err != nil {
		t.Fatal(err)
	}
	if len(s.sent) != 1 || s.sent[0].To != "ada@example.com" || s.sent[0].Key != "email:verify_email:abc" ||
		!strings.Contains(s.sent[0].Text, "https://app.example.com/verify-email?token="+secretToken) {
		t.Fatalf("sent %+v", s.sent)
	}
}

func TestHandleSortsFailuresIntoRetryAndGiveUp(t *testing.T) {
	ada := email.Recipient{Email: "ada@example.com", FirstName: "Ada"}
	tests := []struct {
		name      string
		payload   string
		users     users
		sendErr   error
		permanent bool
		wantSend  bool
	}{
		{"broken payload", `nope`, users{r: ada}, nil, true, false},
		{"unknown template", `{"template":"zzz","user_id":"u1"}`, users{r: ada}, nil, true, false},
		{"bad data for template", `{"template":"verify_email","user_id":"u1"}`, users{r: ada}, nil, true, false},
		{"user gone", verifyJob, users{err: email.ErrUserNotFound}, nil, true, false},
		{"database down", verifyJob, users{err: errors.New("connection refused")}, nil, false, false},
		{"provider refused", verifyJob, users{r: ada}, email.ErrRejected, true, true},
		{"provider busy", verifyJob, users{r: ada}, errors.New("resend: temporary failure, status 503"), false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &sender{err: tc.sendErr}
			h := &email.Handler{Users: tc.users, Sender: s, BaseURL: "https://app.example.com"}
			err := h.Handle(context.Background(), msg(tc.payload))
			if err == nil {
				t.Fatal("want an error")
			}
			if errors.Is(err, worker.ErrPermanent) != tc.permanent {
				t.Fatalf("permanent = %v, want %v (%v)", errors.Is(err, worker.ErrPermanent), tc.permanent, err)
			}
			if (len(s.sent) == 1) != tc.wantSend {
				t.Fatalf("sent %d", len(s.sent))
			}
			// The worker stores this text: no address, no token.
			if strings.Contains(err.Error(), "ada@example.com") || strings.Contains(err.Error(), secretToken) {
				t.Fatalf("error text leaks: %v", err)
			}
		})
	}
}

func sealedJob(t *testing.T, c *secret.Cipher, id string) string {
	t.Helper()
	sealed, err := c.Encrypt(secretToken, secret.EmailTokenContext(id))
	if err != nil {
		t.Fatal(err)
	}
	return `{"template":"verify_email","user_id":"u1","data":{"token_sealed":"` + sealed + `","token_id":"` + id + `","expires_in_minutes":60}}`
}

func TestHandleUnsealsTheTokenInMemoryOnly(t *testing.T) {
	c, _ := secret.New([]byte("0123456789abcdef0123456789abcdef"))
	s := &sender{}
	h := &email.Handler{Users: users{r: email.Recipient{Email: "ada@example.com", FirstName: "Ada"}}, Sender: s, BaseURL: "https://app.example.com", Opener: c}
	if err := h.Handle(context.Background(), msg(sealedJob(t, c, "tok-1"))); err != nil {
		t.Fatal(err)
	}
	if len(s.sent) != 1 || !strings.Contains(s.sent[0].Text, "https://app.example.com/verify-email?token="+secretToken) {
		t.Fatalf("sent %+v", s.sent)
	}
}

func TestSealedTokenThatCannotBeOpenedIsAPermanentFailureWithoutLeaks(t *testing.T) {
	c, _ := secret.New([]byte("0123456789abcdef0123456789abcdef"))
	other, _ := secret.New([]byte("fedcba9876543210fedcba9876543210"))
	cases := map[string]*email.Handler{
		"no opener": {Users: users{r: email.Recipient{Email: "ada@example.com"}}, Sender: &sender{}, BaseURL: "https://app.example.com"},
		"wrong key": {Users: users{r: email.Recipient{Email: "ada@example.com"}}, Sender: &sender{}, BaseURL: "https://app.example.com", Opener: other},
	}
	for name, h := range cases {
		err := h.Handle(context.Background(), msg(sealedJob(t, c, "tok-1")))
		if !errors.Is(err, worker.ErrPermanent) || strings.Contains(err.Error(), secretToken) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	// A sealed token moved to another token id does not open either.
	h := &email.Handler{Users: users{r: email.Recipient{Email: "ada@example.com"}}, Sender: &sender{}, BaseURL: "https://app.example.com", Opener: c}
	moved := strings.Replace(sealedJob(t, c, "tok-1"), `"token_id":"tok-1"`, `"token_id":"tok-2"`, 1)
	if err := h.Handle(context.Background(), msg(moved)); !errors.Is(err, worker.ErrPermanent) {
		t.Fatalf("moved token: err = %v", err)
	}
}
