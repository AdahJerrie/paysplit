package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/email"
	"paysplit/internal/identity"
	"paysplit/internal/kyc"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/split"
)

// maxLoginDevices is how many networks are remembered per user. The oldest are
// forgotten first, so a network unused for long enough raises the alert again.
const maxLoginDevices = 20

// NoticeStore is what the notifications v2 features read and write: email
// preferences, receipt details, the verification notice and the new sign-in
// alert. Each is a small, separate port on the same pool.
type NoticeStore struct {
	pool *pgxpool.Pool
	q    *sqlcgen.Queries
}

var (
	_ email.Preferences   = (*NoticeStore)(nil)
	_ email.Details       = (*NoticeStore)(nil)
	_ kyc.Notifier        = (*NoticeStore)(nil)
	_ identity.DeviceBook = (*NoticeStore)(nil)
)

func NewNoticeStore(pool *pgxpool.Pool) *NoticeStore {
	return &NoticeStore{pool: pool, q: sqlcgen.New(pool)}
}

// Allows reports whether the user wants a category of optional email. A user
// who never chose gets everything.
func (s *NoticeStore) Allows(ctx context.Context, userID, category string) (bool, error) {
	r, err := s.q.GetNotificationPreferences(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("get notification preferences: %w", err)
	}
	switch category {
	case email.CategoryReceipts:
		return r.EmailReceipts, nil
	case email.CategorySummaries:
		return r.EmailSummaries, nil
	case email.CategoryReminders:
		return r.EmailReminders, nil
	}
	return false, fmt.Errorf("unknown email category %q", category)
}

// Line names what a paid line of this user paid.
func (s *NoticeStore) Line(ctx context.Context, userID, lineKey string) (email.LineInfo, error) {
	r, err := s.q.ReceiptLineDetails(ctx, sqlcgen.ReceiptLineDetailsParams{UserID: userID, IdempotencyKey: lineKey})
	if errors.Is(err, pgx.ErrNoRows) {
		return email.LineInfo{}, email.ErrNoDetails
	}
	if err != nil {
		return email.LineInfo{}, fmt.Errorf("receipt line: %w", err)
	}
	return email.LineInfo{Rule: r.RuleName, Destination: r.DestinationName}, nil
}

// Execution summarises one split of this user.
func (s *NoticeStore) Execution(ctx context.Context, userID, executionID string) (email.ExecutionInfo, error) {
	r, err := s.q.ExecutionSummary(ctx, sqlcgen.ExecutionSummaryParams{UserID: userID, ExecutionID: executionID})
	if errors.Is(err, pgx.ErrNoRows) {
		return email.ExecutionInfo{}, email.ErrNoDetails
	}
	if err != nil {
		return email.ExecutionInfo{}, fmt.Errorf("execution summary: %w", err)
	}
	return email.ExecutionInfo{Status: r.Status, CreditedKobo: r.CreditedKobo, MovedKobo: r.MovedKobo, Paid: int(r.Paid), Total: int(r.Total)}, nil
}

// KYCResult writes the in-app notice and queues the email for an approved or
// rejected verification, in one transaction. The email key holds the user and
// the status, so the same result is told once; the in-app row is written only
// when the email was newly queued.
func (s *NoticeStore) KYCResult(ctx context.Context, userID string, status kyc.Status) error {
	title, body := "Identity verified", "Your identity check is complete and your account is approved."
	if status == kyc.Rejected {
		title, body = "Identity not verified", "Your identity check did not pass. Open verification to see what you can do next."
	}
	job, err := json.Marshal(email.Job{Template: "kyc_result", UserID: userID, Data: map[string]any{"status": string(status)}})
	if err != nil {
		return err
	}
	return RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		n, err := q.EnqueueOutboxIfNew(ctx, sqlcgen.EnqueueOutboxIfNewParams{
			Topic: split.TopicEmail, IdempotencyKey: "email:kyc_result:" + userID + ":" + string(status), Payload: job,
		})
		if err != nil {
			return fmt.Errorf("queue kyc email: %w", err)
		}
		if n == 0 {
			return nil
		}
		return insertNotification(ctx, q, split.Notification{
			UserID: userID, Kind: "kyc_status", Title: title, Body: body, Metadata: map[string]any{"status": string(status)},
		})
	})
}

// Seen records a sign-in from a network. The first sign-in a user ever makes
// only sets the baseline. A later sign-in from a network not seen before
// queues the "new sign-in" email; it is a security notice, so no preference
// switches it off. Only a digest of the network is stored.
func (s *NoticeStore) Seen(ctx context.Context, userID, client string, at time.Time) error {
	sum := sha256.Sum256([]byte(userID + "|" + client))
	fp := hex.EncodeToString(sum[:16])
	return RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.q.WithTx(tx)
		known, err := q.CountLoginDevices(ctx, userID)
		if err != nil {
			return fmt.Errorf("count devices: %w", err)
		}
		inserted, err := q.TouchLoginDevice(ctx, sqlcgen.TouchLoginDeviceParams{UserID: userID, Fingerprint: fp})
		if err != nil {
			return fmt.Errorf("touch device: %w", err)
		}
		if !inserted {
			return nil
		}
		if err := q.PruneLoginDevices(ctx, sqlcgen.PruneLoginDevicesParams{UserID: userID, Keep: maxLoginDevices}); err != nil {
			return fmt.Errorf("prune devices: %w", err)
		}
		if known == 0 {
			return nil
		}
		job, err := json.Marshal(email.Job{Template: "new_login", UserID: userID, Data: map[string]any{
			"at": at.UTC().Format(time.RFC3339), "network": client,
		}})
		if err != nil {
			return err
		}
		return q.EnqueueOutbox(ctx, sqlcgen.EnqueueOutboxParams{
			Topic: split.TopicEmail, IdempotencyKey: "email:new_login:" + userID + ":" + fp[:12] + ":" + at.UTC().Format("20060102"), Payload: job,
		})
	})
}
