// Package email turns outbox "email.send" jobs into plain-text messages and
// hands them to a sender. It knows nothing about SQL or any provider.
package email

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"paysplit/internal/secret"
	"paysplit/internal/worker"
)

var (
	// ErrRejected means the provider refused the message and retrying will not
	// help (bad address, bad sender, bad key).
	ErrRejected = errors.New("email rejected by the provider")
	// ErrUserNotFound means the job names a user who does not exist.
	ErrUserNotFound = errors.New("email recipient not found")
	// ErrUnknownTemplate and ErrBadJob are job faults: the same job will never render.
	ErrUnknownTemplate = errors.New("unknown email template")
	ErrBadJob          = errors.New("malformed email job")
)

// Message is one email. Key makes a retry harmless: a provider that supports
// idempotency keys sends a given key once.
type Message struct {
	To      string
	Subject string
	Text    string
	Key     string
}

// Sender delivers a message. Return ErrRejected (wrapped is fine) for a
// refusal that retrying cannot fix; any other error is retried later.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// Recipient is the little the templates need to know about a user.
type Recipient struct {
	Email     string
	FirstName string
}

// Users looks a recipient up by user id.
type Users interface {
	Recipient(ctx context.Context, userID string) (Recipient, error)
}

// Job is the payload of an email.send outbox message.
type Job struct {
	Template string         `json:"template"`
	UserID   string         `json:"user_id"`
	Data     map[string]any `json:"data"`
}

// ParseJob reads a payload. Numbers stay exact (kobo are integers).
func ParseJob(payload []byte) (Job, error) {
	var j Job
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&j); err != nil || j.Template == "" || j.UserID == "" {
		return Job{}, ErrBadJob
	}
	return j, nil
}

// Opener decrypts a sealed value. *secret.Cipher implements it.
type Opener interface {
	Decrypt(value, context string) (string, error)
}

// Handler is the worker handler for the email.send topic.
type Handler struct {
	Users   Users
	Sender  Sender
	BaseURL string // the web app's address, for links in emails
	// Opener unseals one-time tokens that identity queued encrypted. Without it
	// a job that carries a sealed token cannot be sent.
	Opener Opener
}

// Handle renders and sends one job. Errors never carry the address, the token
// or the body, because the worker stores the error text.
func (h *Handler) Handle(ctx context.Context, m worker.Message) error {
	job, err := ParseJob(m.Payload)
	if err != nil {
		return fmt.Errorf("%w: %v", worker.ErrPermanent, err)
	}
	if err := h.unseal(&job); err != nil {
		return fmt.Errorf("%w: %v", worker.ErrPermanent, err)
	}
	rcpt, err := h.Users.Recipient(ctx, job.UserID)
	switch {
	case errors.Is(err, ErrUserNotFound):
		return fmt.Errorf("%w: %v", worker.ErrPermanent, err)
	case err != nil:
		return fmt.Errorf("look up recipient: %w", err)
	}
	subject, text, err := Render(job, rcpt, h.BaseURL)
	if err != nil {
		return fmt.Errorf("%w: %v", worker.ErrPermanent, err)
	}
	err = h.Sender.Send(ctx, Message{To: rcpt.Email, Subject: subject, Text: text, Key: m.Key})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrRejected):
		return fmt.Errorf("%w: %v", worker.ErrPermanent, err)
	default:
		return fmt.Errorf("send: %w", err)
	}
}

// unseal turns a sealed token back into the raw one, in memory only. The error
// text never contains the token.
func (h *Handler) unseal(job *Job) error {
	sealed, ok := job.Data["token_sealed"].(string)
	if !ok {
		return nil // no sealed token: nothing to do (other templates)
	}
	id, _ := job.Data["token_id"].(string)
	if h.Opener == nil || id == "" {
		return ErrBadJob
	}
	raw, err := h.Opener.Decrypt(sealed, secret.EmailTokenContext(id))
	if err != nil {
		return ErrBadJob
	}
	job.Data["token"] = raw
	return nil
}

// oneLine keeps a user-supplied value from adding lines to an email.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
