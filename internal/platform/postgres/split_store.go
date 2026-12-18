package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/split"
)

// SplitStore is split.Store on PostgreSQL. One InTx call is one RunInTx: the
// execution, its lines and every ledger journal commit together or not at all.
type SplitStore struct{ pool *pgxpool.Pool }

var _ split.Store = (*SplitStore)(nil)

func NewSplitStore(pool *pgxpool.Pool) *SplitStore { return &SplitStore{pool: pool} }

func (s *SplitStore) InTx(ctx context.Context, fn func(split.Tx) error) error {
	return RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(&splitTx{tx: tx, q: sqlcgen.New(tx)})
	})
}

type splitTx struct {
	tx pgx.Tx
	q  *sqlcgen.Queries
}

func (t *splitTx) Credit(ctx context.Context, id string) (split.Credit, error) {
	c, err := t.q.GetSalaryCredit(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return split.Credit{}, split.ErrCreditNotFound
	}
	if err != nil {
		return split.Credit{}, fmt.Errorf("get salary credit: %w", err)
	}
	return split.Credit{ID: c.ID, UserID: c.UserID, Amount: money.Kobo(c.AmountKobo)}, nil
}

func (t *splitTx) Accounts(ctx context.Context, userID string) (split.Accounts, error) {
	salary, err := t.q.GetUserAccountID(ctx, sqlcgen.GetUserAccountIDParams{UserID: userID, Kind: string(AccountSalary)})
	if errors.Is(err, pgx.ErrNoRows) {
		return split.Accounts{}, split.ErrNoAccounts
	}
	if err != nil {
		return split.Accounts{}, fmt.Errorf("salary account of user %s: %w", userID, err)
	}
	inFlight, err := t.q.GetUserAccountID(ctx, sqlcgen.GetUserAccountIDParams{UserID: userID, Kind: string(AccountInFlight)})
	if err != nil {
		return split.Accounts{}, fmt.Errorf("in-flight account of user %s: %w", userID, err)
	}
	return split.Accounts{Salary: salary, InFlight: inFlight}, nil
}

func (t *splitTx) WalletAccount(ctx context.Context, userID, walletID string) (string, error) {
	id, err := t.q.GetUserWalletAccountID(ctx, sqlcgen.GetUserWalletAccountIDParams{ID: walletID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", split.ErrUnknownWallet
	}
	if err != nil {
		return "", fmt.Errorf("wallet account %s: %w", walletID, err)
	}
	return id, nil
}

// LockUser serialises balance runs of one user until the transaction ends.
func (t *splitTx) LockUser(ctx context.Context, userID string) error {
	if _, err := t.tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('balance-run:' || $1::text, 0))`, userID); err != nil {
		return fmt.Errorf("lock user %s: %w", userID, err)
	}
	return nil
}

func (t *splitTx) SalaryBalance(ctx context.Context, accountID string) (money.Kobo, error) {
	var n int64
	err := t.tx.QueryRow(ctx, `SELECT (COALESCE(sum(amount_kobo) FILTER (WHERE direction = 'credit'), 0)
		- COALESCE(sum(amount_kobo) FILTER (WHERE direction = 'debit'), 0))::bigint
		FROM postings WHERE account_id = $1::uuid`, accountID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("salary balance of account %s: %w", accountID, err)
	}
	return money.Kobo(n), nil
}

// BeneficiaryOutflow sums the beneficiary lines of the last 24 hours that
// still hold money. The database clock is used on purpose: created_at is set
// by the same clock.
func (t *splitTx) BeneficiaryOutflow(ctx context.Context, userID string) (money.Kobo, error) {
	var n int64
	err := t.tx.QueryRow(ctx, `SELECT COALESCE(SUM(l.requested_kobo), 0)::bigint
		FROM execution_lines l
		JOIN split_executions e ON e.id = l.execution_id
		JOIN salary_credits c ON c.id = e.salary_credit_id
		WHERE c.user_id = $1::uuid AND l.destination_type = 'beneficiary'
		  AND l.status IN ('pending', 'successful')
		  AND l.created_at >= now() - interval '24 hours'`, userID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("sum beneficiary outflow of %s: %w", userID, err)
	}
	return money.Kobo(n), nil
}

func (t *splitTx) UnsplitCredits(ctx context.Context, userID string) (int, error) {
	var n int
	err := t.tx.QueryRow(ctx, `SELECT count(*) FROM salary_credits c
		LEFT JOIN split_executions e ON e.salary_credit_id = c.id
		WHERE c.user_id = $1::uuid AND e.id IS NULL`, userID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count unsplit credits of %s: %w", userID, err)
	}
	return n, nil
}

func (t *splitTx) InsertBalanceCredit(ctx context.Context, userID string, amount money.Kobo, at time.Time) (string, error) {
	var run string
	if err := t.tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&run); err != nil {
		return "", fmt.Errorf("new balance run id: %w", err)
	}
	row, err := t.q.InsertSalaryCreditIfNew(ctx, sqlcgen.InsertSalaryCreditIfNewParams{
		UserID: userID, Provider: split.BalanceProvider, ProviderReference: split.BalanceRefPrefix + run,
		AmountKobo: int64(amount), SettledAt: timestamptz(&at),
	})
	if err != nil {
		return "", fmt.Errorf("insert balance credit: %w", err)
	}
	return row.ID, nil
}

func (t *splitTx) InsertExecution(ctx context.Context, e split.NewExecution) (string, error) {
	row, err := t.q.InsertExecution(ctx, sqlcgen.InsertExecutionParams{
		SalaryCreditID: e.CreditID,
		Source:         string(e.Trigger),
		Status:         string(e.Status),
		CompletedAt:    timestamptz(e.CompletedAt),
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "split_executions_salary_credit_key" {
			return "", split.ErrAlreadyExecuted
		}
		return "", fmt.Errorf("insert execution: %w", err)
	}
	return row.ID, nil
}

func (t *splitTx) InsertLine(ctx context.Context, l split.NewLine) error {
	_, err := t.q.InsertExecutionLine(ctx, sqlcgen.InsertExecutionLineParams{
		ExecutionID:     l.ExecutionID,
		RuleID:          l.RuleID,
		DestinationType: string(l.DestinationType),
		DestinationID:   l.DestinationID,
		Priority:        int16(l.Priority),
		RequestedKobo:   int64(l.Requested),
		AvailableKobo:   int64(l.Available),
		Status:          string(l.Status),
		IdempotencyKey:  l.IdempotencyKey,
		CompletedAt:     timestamptz(l.CompletedAt),
		SkipReason:      pgtype.Text{String: l.SkipReason, Valid: l.SkipReason != ""},
	})
	if err != nil {
		return fmt.Errorf("insert execution line: %w", err)
	}
	return nil
}

func (t *splitTx) PostJournal(ctx context.Context, reference string, event split.JournalEvent, postings []ledger.Posting) error {
	return PostJournal(ctx, t.tx, reference, Event(event), postings)
}

func (t *splitTx) PSPAccount(ctx context.Context) (string, error) {
	return PSPAccountID(ctx, t.tx)
}

// Enqueue is ON CONFLICT DO NOTHING: a repeated key is the same message.
func (t *splitTx) Enqueue(ctx context.Context, m split.OutboxMessage) error {
	if err := t.q.EnqueueOutbox(ctx, sqlcgen.EnqueueOutboxParams{Topic: m.Topic, IdempotencyKey: m.Key, Payload: m.Payload}); err != nil {
		return fmt.Errorf("enqueue %s: %w", m.Topic, err)
	}
	return nil
}

func (t *splitTx) Notify(ctx context.Context, n split.Notification) error {
	return insertNotification(ctx, t.q, n)
}

func insertNotification(ctx context.Context, q *sqlcgen.Queries, n split.Notification) error {
	meta := []byte("{}")
	if n.Metadata != nil {
		var err error
		if meta, err = json.Marshal(n.Metadata); err != nil {
			return fmt.Errorf("notification metadata: %w", err)
		}
	}
	_, err := q.InsertInAppNotification(ctx, sqlcgen.InsertInAppNotificationParams{
		UserID: n.UserID, Kind: n.Kind, Title: n.Title, Body: n.Body, Metadata: meta,
	})
	if err != nil {
		return fmt.Errorf("insert notification: %w", err)
	}
	return nil
}

func (t *splitTx) LockExecution(ctx context.Context, id string) (split.ExecutionRecord, error) {
	e, err := t.q.LockExecution(ctx, id)
	if err != nil {
		return split.ExecutionRecord{}, fmt.Errorf("lock execution %s: %w", id, err)
	}
	return split.ExecutionRecord{ID: e.ID, CreditID: e.SalaryCreditID, Status: split.Status(e.Status)}, nil
}

func (t *splitTx) LineByTransferReference(ctx context.Context, reference string) (split.LineRecord, error) {
	l, err := t.q.GetExecutionLineByTransferReference(ctx, reference)
	if errors.Is(err, pgx.ErrNoRows) {
		return split.LineRecord{}, split.ErrLineNotFound
	}
	if err != nil {
		return split.LineRecord{}, fmt.Errorf("line by transfer reference: %w", err)
	}
	return split.LineRecord{
		ID: l.ID, ExecutionID: l.ExecutionID, IdempotencyKey: l.IdempotencyKey,
		Requested: money.Kobo(l.RequestedKobo), Status: split.LineStatus(l.Status),
	}, nil
}

func (t *splitTx) LineStatuses(ctx context.Context, executionID string) ([]split.LineStatus, error) {
	rows, err := t.q.ListExecutionLineStatuses(ctx, executionID)
	if err != nil {
		return nil, fmt.Errorf("list line statuses: %w", err)
	}
	out := make([]split.LineStatus, len(rows))
	for i, r := range rows {
		out[i] = split.LineStatus(r)
	}
	return out, nil
}

// SetLineStatus is compare-and-set: changed is false if the line was no
// longer pending.
func (t *splitTx) SetLineStatus(ctx context.Context, lineID string, to split.LineStatus, at time.Time) (bool, error) {
	_, err := t.q.UpdateExecutionLineStatus(ctx, sqlcgen.UpdateExecutionLineStatusParams{
		ID: lineID, Status: string(to), CompletedAt: timestamptz(&at),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("set line status: %w", err)
	}
	return true, nil
}

// ReverseLine is compare-and-set: changed is false unless the line was
// successful. The ledger entries are posted by the caller as a new journal.
func (t *splitTx) ReverseLine(ctx context.Context, lineID string) (bool, error) {
	_, err := t.q.ReverseExecutionLine(ctx, lineID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reverse line: %w", err)
	}
	return true, nil
}

func (t *splitTx) SetExecutionStatus(ctx context.Context, id string, to split.Status, at time.Time) (bool, error) {
	_, err := t.q.UpdateExecutionStatus(ctx, sqlcgen.UpdateExecutionStatusParams{
		ID: id, Status: string(to), CompletedAt: timestamptz(&at),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("set execution status: %w", err)
	}
	return true, nil
}

func timestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}
