package postgres

import (
	"context"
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
	})
	if err != nil {
		return fmt.Errorf("insert execution line: %w", err)
	}
	return nil
}

func (t *splitTx) PostJournal(ctx context.Context, reference string, event split.JournalEvent, postings []ledger.Posting) error {
	return PostJournal(ctx, t.tx, reference, Event(event), postings)
}

func timestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *t, Valid: true}
}
