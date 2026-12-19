package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/webhook"
)

// WebhookStore is webhook.Store on PostgreSQL. One InTx call is one RunInTx:
// the inbox row, the credit, every journal, the execution and its lines, the
// outbox messages and the notifications commit together or not at all.
type WebhookStore struct{ pool *pgxpool.Pool }

var _ webhook.Store = (*WebhookStore)(nil)

func NewWebhookStore(pool *pgxpool.Pool) *WebhookStore { return &WebhookStore{pool: pool} }

func (s *WebhookStore) InTx(ctx context.Context, fn func(webhook.Tx) error) error {
	return RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(&webhookTx{splitTx: &splitTx{tx: tx, q: sqlcgen.New(tx)}})
	})
}

// RecordFailure runs in its own transaction after the work rolled back.
func (s *WebhookStore) RecordFailure(ctx context.Context, provider, eventID, eventType string, payload []byte, message string, _ time.Time) error {
	if !json.Valid(payload) {
		payload = []byte(`{}`) // the inbox column is jsonb; a bad body must not hide the failure
	}
	err := sqlcgen.New(s.pool).RecordWebhookFailure(ctx, sqlcgen.RecordWebhookFailureParams{
		Provider: provider, EventID: eventID, EventType: eventType, Payload: payload, ErrorMessage: message,
	})
	if err != nil {
		return fmt.Errorf("record webhook failure: %w", err)
	}
	return nil
}

type webhookTx struct{ *splitTx }

func (t *webhookTx) ProviderFeesAccount(ctx context.Context) (string, error) {
	return ProviderFeesAccountID(ctx, t.tx)
}

// ClaimInbox: insert if new, then lock the row. A concurrent delivery of the
// same event blocks on the insert (unique index) or on the row lock until the
// first transaction ends, then reads its final status.
func (t *webhookTx) ClaimInbox(ctx context.Context, provider, eventID, eventType string, payload []byte) (string, error) {
	if err := t.q.InsertWebhookInbox(ctx, sqlcgen.InsertWebhookInboxParams{
		Provider: provider, EventID: eventID, EventType: eventType, Payload: payload,
	}); err != nil {
		return "", fmt.Errorf("insert webhook inbox: %w", err)
	}
	row, err := t.q.LockWebhookInbox(ctx, sqlcgen.LockWebhookInboxParams{Provider: provider, EventID: eventID})
	if err != nil {
		return "", fmt.Errorf("lock webhook inbox: %w", err)
	}
	return row.Status, nil
}

func (t *webhookTx) FinishInbox(ctx context.Context, provider, eventID, status, note string, at time.Time) error {
	var done *time.Time
	if status == webhook.InboxProcessed || status == webhook.InboxIgnored {
		done = &at
	}
	if err := t.q.FinishWebhookInbox(ctx, sqlcgen.FinishWebhookInboxParams{
		Provider: provider, EventID: eventID, Status: status, ErrorMessage: note, ProcessedAt: timestamptz(done),
	}); err != nil {
		return fmt.Errorf("finish webhook inbox: %w", err)
	}
	return nil
}

// RaiseIssue inserts one reconciliation issue per (kind, reference) in the
// event's own transaction; a repeat changes nothing.
func (t *webhookTx) RaiseIssue(ctx context.Context, kind, reference, lineID, detail string) error {
	var line *string
	if lineID != "" {
		line = &lineID
	}
	if err := t.q.InsertReconciliationIssue(ctx, sqlcgen.InsertReconciliationIssueParams{
		Kind: kind, Reference: reference, LineID: line, Detail: detail,
	}); err != nil {
		return fmt.Errorf("raise reconciliation issue: %w", err)
	}
	return nil
}

func (t *webhookTx) InsertCredit(ctx context.Context, c webhook.NewCredit) (string, bool, error) {
	row, err := t.q.InsertSalaryCreditIfNew(ctx, sqlcgen.InsertSalaryCreditIfNewParams{
		UserID: c.UserID, Provider: c.Provider, ProviderReference: c.ProviderRef,
		AmountKobo: int64(c.Amount), SettledAt: timestamptz(&c.SettledAt),
	})
	if err == nil {
		return row.ID, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, fmt.Errorf("insert salary credit: %w", err)
	}
	have, err := t.q.GetSalaryCreditByProviderReference(ctx, sqlcgen.GetSalaryCreditByProviderReferenceParams{
		Provider: c.Provider, ProviderReference: c.ProviderRef,
	})
	if err != nil {
		return "", false, fmt.Errorf("get existing salary credit: %w", err)
	}
	if have.AmountKobo != int64(c.Amount) || have.UserID != c.UserID {
		return "", false, fmt.Errorf("provider reference %s was credited as %d kobo to %s, now reported as %d kobo to %s",
			c.ProviderRef, have.AmountKobo, have.UserID, int64(c.Amount), c.UserID)
	}
	return have.ID, false, nil
}
