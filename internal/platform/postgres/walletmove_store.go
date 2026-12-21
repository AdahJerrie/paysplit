package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/walletmove"
)

// WalletMoveStore is walletmove.Store on PostgreSQL. One Move call is one
// RunInTx: the journal and the wallet_movements row commit together or not at
// all, so a failed move leaves nothing behind.
type WalletMoveStore struct{ pool *pgxpool.Pool }

var _ walletmove.Store = (*WalletMoveStore)(nil)

func NewWalletMoveStore(pool *pgxpool.Pool) *WalletMoveStore { return &WalletMoveStore{pool: pool} }

func (s *WalletMoveStore) Move(ctx context.Context, userID, walletID, key string, amount money.Kobo) (walletmove.Result, error) {
	var res walletmove.Result
	err := RunInTx(ctx, s.pool, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)

		// The same lock a balance run takes (Run Now, the webhook split), so a move
		// cannot land between a run reading the salary balance and posting its
		// journals, and two moves of one wallet cannot both pass the balance check.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('balance-run:' || $1::text, 0))`, userID); err != nil {
			return fmt.Errorf("lock user %s: %w", userID, err)
		}

		salary, err := q.GetUserAccountID(ctx, sqlcgen.GetUserAccountIDParams{UserID: userID, Kind: string(AccountSalary)})
		if errors.Is(err, pgx.ErrNoRows) {
			return walletmove.ErrNoSalaryAccount
		}
		if err != nil {
			return fmt.Errorf("salary account of user %s: %w", userID, err)
		}

		// A retry: same user, same key. Answer from the first request, and
		// refuse the key if it is now asked for something else.
		var (
			id, prevWallet, ref string
			prevAmount          int64
			at                  time.Time
		)
		err = tx.QueryRow(ctx, `SELECT id::text, wallet_id::text, amount_kobo, reference, created_at
			FROM wallet_movements WHERE user_id = $1::uuid AND idempotency_key = $2`, userID, key).
			Scan(&id, &prevWallet, &prevAmount, &ref, &at)
		switch {
		case err == nil:
			if !strings.EqualFold(prevWallet, walletID) || money.Kobo(prevAmount) != amount {
				return walletmove.ErrKeyReused
			}
			res = walletmove.Result{ID: id, WalletID: prevWallet, Reference: ref, Amount: amount, Status: walletmove.StatusSuccessful, CreatedAt: at, Replayed: true}
			return s.fillBalances(ctx, tx, prevWallet, salary, &res)
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("look up wallet move %s: %w", key, err)
		}

		// A wallet's id is its ledger account id; this also refuses a deleted
		// wallet and one that belongs to someone else.
		wallet, err := q.GetUserWalletAccountID(ctx, sqlcgen.GetUserWalletAccountIDParams{ID: walletID, UserID: userID})
		if errors.Is(err, pgx.ErrNoRows) {
			return walletmove.ErrWalletNotFound
		}
		if err != nil {
			return fmt.Errorf("wallet account %s: %w", walletID, err)
		}
		held, err := AccountBalance(ctx, tx, wallet)
		if err != nil {
			return err
		}
		if held < amount {
			return walletmove.ErrInsufficientFunds
		}

		postings, err := ledger.WalletToSalary(wallet, salary, amount)
		if err != nil {
			return fmt.Errorf("wallet move journal: %w", err)
		}
		journalRef := "wallet_to_salary:" + userID + ":" + key
		if err := PostJournal(ctx, tx, journalRef, EventWalletToSalary, postings); err != nil {
			return fmt.Errorf("post wallet move: %w", err)
		}
		err = tx.QueryRow(ctx, `INSERT INTO wallet_movements (user_id, wallet_id, amount_kobo, idempotency_key, journal_reference)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5) RETURNING id::text, reference, created_at`,
			userID, wallet, int64(amount), key, journalRef).Scan(&id, &ref, &at)
		if err != nil {
			return fmt.Errorf("record wallet move: %w", err)
		}
		res = walletmove.Result{ID: id, WalletID: wallet, Reference: ref, Amount: amount, Status: walletmove.StatusSuccessful, CreatedAt: at}
		return s.fillBalances(ctx, tx, wallet, salary, &res)
	})
	if err != nil {
		return walletmove.Result{}, err
	}
	return res, nil
}

// fillBalances reads both balances from the ledger, inside the same transaction.
func (s *WalletMoveStore) fillBalances(ctx context.Context, tx pgx.Tx, wallet, salary string, res *walletmove.Result) error {
	w, err := AccountBalance(ctx, tx, wallet)
	if err != nil {
		return err
	}
	sal, err := AccountBalance(ctx, tx, salary)
	if err != nil {
		return err
	}
	res.WalletBalance, res.SalaryBalance = w, sal
	return nil
}
