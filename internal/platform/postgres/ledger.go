package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/platform/postgres/sqlcgen"
)

type AccountKind string

const (
	AccountSalary   AccountKind = "salary"
	AccountWallet   AccountKind = "wallet"
	AccountInFlight AccountKind = "in_flight"
)

type Event string

const (
	EventPayIn            Event = "pay_in"
	EventWalletAllocation Event = "wallet_allocation"
	EventPayoutStarted    Event = "payout_started"
	EventPayoutConfirmed  Event = "payout_confirmed"
	EventPayoutFailed     Event = "payout_failed"
	EventPayoutReversed   Event = "payout_reversed"
	EventProviderFee      Event = "provider_fee"
	EventWalletToSalary   Event = "wallet_to_salary"
)

// ErrDuplicateJournal means this reference was already posted.
var ErrDuplicateJournal = errors.New("journal reference already posted")

// CreateUserAccount opens a liability account owned by a user.
func CreateUserAccount(ctx context.Context, db sqlcgen.DBTX, userID string, kind AccountKind) (string, error) {
	return sqlcgen.New(db).InsertAccount(ctx, sqlcgen.InsertAccountParams{
		UserID: &userID,
		Kind:   string(kind),
		Normal: string(ledger.NormalLiability),
	})
}

// PSPAccountID returns the single PSP clearing account, creating it if needed.
func PSPAccountID(ctx context.Context, db sqlcgen.DBTX) (string, error) {
	q := sqlcgen.New(db)
	if err := q.EnsurePSPAccount(ctx); err != nil {
		return "", fmt.Errorf("ensure psp account: %w", err)
	}
	return q.GetPSPAccountID(ctx)
}

// ProviderFeesAccountID returns the single provider-fees expense account,
// creating it if needed.
func ProviderFeesAccountID(ctx context.Context, db sqlcgen.DBTX) (string, error) {
	q := sqlcgen.New(db)
	if err := q.EnsureProviderFeesAccount(ctx); err != nil {
		return "", fmt.Errorf("ensure provider fees account: %w", err)
	}
	return q.GetProviderFeesAccountID(ctx)
}

// PostJournal writes one balanced journal inside the caller's transaction.
// reference must be deterministic for the business event, so a retry collides.
// After any error the transaction is unusable: return it from RunInTx.
func PostJournal(ctx context.Context, tx pgx.Tx, reference string, event Event, postings []ledger.Posting) error {
	if err := ledger.Validate(postings); err != nil {
		return err
	}
	q := sqlcgen.New(tx)

	journalID, err := q.InsertJournal(ctx, sqlcgen.InsertJournalParams{
		Reference: reference,
		Event:     string(event),
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "journals_reference_key" {
			return ErrDuplicateJournal
		}
		return fmt.Errorf("insert journal: %w", err)
	}

	for _, p := range postings {
		err := q.InsertPosting(ctx, sqlcgen.InsertPostingParams{
			JournalID:  journalID,
			AccountID:  p.AccountID,
			Direction:  string(p.Direction),
			AmountKobo: int64(p.Amount),
			Currency:   p.Currency,
		})
		if err != nil {
			return fmt.Errorf("insert posting: %w", err)
		}
	}
	return nil
}

// AccountBalance is derived from postings every time; no balance is stored.
func AccountBalance(ctx context.Context, db sqlcgen.DBTX, accountID string) (money.Kobo, error) {
	t, err := sqlcgen.New(db).GetAccountTotals(ctx, accountID)
	if err != nil {
		return 0, fmt.Errorf("account totals: %w", err)
	}
	if ledger.Normal(t.Normal) == ledger.NormalAsset {
		return money.Kobo(t.Debits - t.Credits), nil
	}
	return money.Kobo(t.Credits - t.Debits), nil
}
