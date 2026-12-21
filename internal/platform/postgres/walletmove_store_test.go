package postgres_test

import (
	"errors"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/transactions"
	"paysplit/internal/walletmove"
)

// moveFixture is a user with 100,000 kobo paid in, 60,000 of it allocated to one
// wallet, so the wallet holds 60,000 and the salary account 40,000.
type moveFixture struct {
	kycFixture
	user, salary, wallet string
	store                *postgres.WalletMoveStore
}

func newMoveFixture(t *testing.T) moveFixture {
	t.Helper()
	f := newKYCFixture(t)
	m := moveFixture{kycFixture: f, user: f.newUser(t), store: postgres.NewWalletMoveStore(f.pool)}
	var err error
	m.salary, err = postgres.CreateUserAccount(f.ctx, f.pool, m.user, postgres.AccountSalary)
	must(t, err)
	m.wallet = m.newWallet(t, "Rent pot")
	psp, err := postgres.PSPAccountID(f.ctx, f.pool)
	must(t, err)
	payIn, err := ledger.PayIn(psp, m.salary, 100_000)
	must(t, err)
	alloc, err := ledger.AllocateToWallet(m.salary, m.wallet, 60_000)
	must(t, err)
	must(t, postgres.RunInTx(f.ctx, f.pool, func(tx pgx.Tx) error {
		if err := postgres.PostJournal(f.ctx, tx, "movefx-payin-"+m.user, postgres.EventPayIn, payIn); err != nil {
			return err
		}
		return postgres.PostJournal(f.ctx, tx, "movefx-alloc-"+m.user, postgres.EventWalletAllocation, alloc)
	}))
	return m
}

// newWallet opens a wallet (its id is its ledger account id) with no money in it.
func (m moveFixture) newWallet(t *testing.T, name string) string {
	t.Helper()
	id, err := postgres.CreateUserAccount(m.ctx, m.pool, m.user, postgres.AccountWallet)
	must(t, err)
	_, err = m.pool.Exec(m.ctx, `INSERT INTO wallets (id, user_id, name, category) VALUES ($1, $2, $3, 'savings')`, id, m.user, name)
	must(t, err)
	return id
}

func (m moveFixture) bal(t *testing.T, account string) money.Kobo {
	t.Helper()
	b, err := postgres.AccountBalance(m.ctx, m.pool, account)
	must(t, err)
	return b
}

func (m moveFixture) rows(t *testing.T) int {
	t.Helper()
	var n int
	must(t, m.pool.QueryRow(m.ctx, `SELECT count(*) FROM wallet_movements WHERE user_id = $1::uuid`, m.user).Scan(&n))
	return n
}

func TestWalletMoveMovesMoneyBackAndAppearsInTransactions(t *testing.T) {
	m := newMoveFixture(t)
	res, err := m.store.Move(m.ctx, m.user, m.wallet, "move-key-0001", 25_000)
	must(t, err)
	if res.Replayed || res.Fee != 0 || res.Status != "successful" || res.Amount != 25_000 || res.WalletID != m.wallet || res.ID == "" || res.Reference[:3] != "wm_" {
		t.Fatalf("%+v", res)
	}
	if res.WalletBalance != 35_000 || res.SalaryBalance != 65_000 {
		t.Fatalf("balances in the answer: %+v", res)
	}
	if m.bal(t, m.wallet) != 35_000 || m.bal(t, m.salary) != 65_000 || m.rows(t) != 1 {
		t.Fatalf("ledger: wallet %d salary %d rows %d", m.bal(t, m.wallet), m.bal(t, m.salary), m.rows(t))
	}

	ts := postgres.NewTransactionStore(m.pool)
	list, err := ts.List(m.ctx, m.user, transactions.Query{Type: "wallet_to_salary"}, 20, 0)
	must(t, err)
	if len(list) != 1 || list[0].ID != "wm_"+res.ID || list[0].Status != "successful" || list[0].AmountKobo != 25_000 ||
		list[0].Reference != res.Reference || list[0].Description != "Moved from Rent pot to salary account" || list[0].DestinationID != m.wallet {
		t.Fatalf("%+v", list)
	}
	if got, _ := ts.List(m.ctx, m.user, transactions.Query{DestinationID: m.wallet}, 20, 0); len(got) != 1 {
		t.Fatalf("filter by wallet finds the move: %+v", got)
	}
	one, err := ts.Get(m.ctx, m.user, "wm_"+res.ID)
	must(t, err)
	if one.Reference != res.Reference {
		t.Fatalf("%+v", one)
	}
	// Nobody else sees it.
	if _, err := ts.Get(m.ctx, m.newUser(t), "wm_"+res.ID); !errors.Is(err, transactions.ErrNotFound) {
		t.Fatalf("another user's lookup: %v", err)
	}
}

func TestWalletMoveRetryMovesNothingTwice(t *testing.T) {
	m := newMoveFixture(t)
	first, err := m.store.Move(m.ctx, m.user, m.wallet, "move-key-0002", 10_000)
	must(t, err)
	again, err := m.store.Move(m.ctx, m.user, m.wallet, "move-key-0002", 10_000)
	must(t, err)
	if !again.Replayed || again.ID != first.ID || again.Reference != first.Reference || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("first %+v again %+v", first, again)
	}
	if again.WalletBalance != 50_000 || m.bal(t, m.wallet) != 50_000 || m.bal(t, m.salary) != 50_000 || m.rows(t) != 1 {
		t.Fatalf("a retry moved money: wallet %d salary %d rows %d", m.bal(t, m.wallet), m.bal(t, m.salary), m.rows(t))
	}
	// The same key for anything else is refused, and moves nothing either.
	other := m.newWallet(t, "Travel")
	for name, tc := range map[string]struct {
		wallet string
		amount money.Kobo
	}{"another amount": {m.wallet, 10_001}, "another wallet": {other, 10_000}} {
		if _, err := m.store.Move(m.ctx, m.user, tc.wallet, "move-key-0002", tc.amount); !errors.Is(err, walletmove.ErrKeyReused) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if m.bal(t, m.wallet) != 50_000 || m.rows(t) != 1 {
		t.Fatal("a refused key changed something")
	}
	// Keys belong to a user: someone else may use the same text.
	m2 := newMoveFixture(t)
	if _, err := m2.store.Move(m2.ctx, m2.user, m2.wallet, "move-key-0002", 1); err != nil {
		t.Fatalf("another user's key: %v", err)
	}
}

func TestWalletMoveRefusals(t *testing.T) {
	m := newMoveFixture(t)
	if _, err := m.store.Move(m.ctx, m.user, m.wallet, "move-key-0003", 60_001); !errors.Is(err, walletmove.ErrInsufficientFunds) {
		t.Fatalf("more than the wallet holds: %v", err)
	}
	// Exactly the balance is allowed, and leaves the wallet at zero.
	if _, err := m.store.Move(m.ctx, m.user, m.wallet, "move-key-0004", 60_000); err != nil {
		t.Fatalf("the whole balance: %v", err)
	}
	if m.bal(t, m.wallet) != 0 || m.bal(t, m.salary) != 100_000 {
		t.Fatalf("wallet %d salary %d", m.bal(t, m.wallet), m.bal(t, m.salary))
	}
	if _, err := m.store.Move(m.ctx, m.user, m.wallet, "move-key-0005", 1); !errors.Is(err, walletmove.ErrInsufficientFunds) {
		t.Fatalf("an empty wallet: %v", err)
	}
	if m.rows(t) != 1 {
		t.Fatalf("a refused move left a row: %d", m.rows(t))
	}

	// Someone else's wallet and a wallet that does not exist look the same.
	stranger := m.newUser(t)
	if _, err := m.store.Move(m.ctx, stranger, m.wallet, "move-key-0006", 1); !errors.Is(err, walletmove.ErrNoSalaryAccount) {
		t.Fatalf("a user with no salary account: %v", err)
	}
	if _, err := postgres.CreateUserAccount(m.ctx, m.pool, stranger, postgres.AccountSalary); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.Move(m.ctx, stranger, m.wallet, "move-key-0006", 1); !errors.Is(err, walletmove.ErrWalletNotFound) {
		t.Fatalf("another user's wallet: %v", err)
	}
	if _, err := m.store.Move(m.ctx, m.user, "00000000-0000-0000-0000-000000000000", "move-key-0007", 1); !errors.Is(err, walletmove.ErrWalletNotFound) {
		t.Fatalf("a wallet that does not exist: %v", err)
	}
}

// Many requests at once, each with its own key, can never take out more than
// the wallet holds: the user lock serialises them.
func TestConcurrentMovesNeverOverdrawTheWallet(t *testing.T) {
	m := newMoveFixture(t)
	const n = 10 // 10 x 7,000 asked of a 60,000 wallet: 8 fit, 2 do not
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		ok, bad int
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := m.store.Move(m.ctx, m.user, m.wallet, "concurrent-key-"+string(rune('a'+i)), 7_000)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, walletmove.ErrInsufficientFunds):
				bad++
			default:
				t.Errorf("move %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 8 || bad != 2 || m.bal(t, m.wallet) != 4_000 || m.bal(t, m.salary) != 96_000 || m.rows(t) != 8 {
		t.Fatalf("ok %d refused %d wallet %d salary %d rows %d", ok, bad, m.bal(t, m.wallet), m.bal(t, m.salary), m.rows(t))
	}
}

// The same request sent many times at once moves the money once and every
// caller is told about that one move.
func TestConcurrentRetriesOfOneMoveMoveOnce(t *testing.T) {
	m := newMoveFixture(t)
	const n = 8
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		ids   = map[string]int{}
		fresh int
	)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := m.store.Move(m.ctx, m.user, m.wallet, "double-click-0001", 20_000)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("%v", err)
				return
			}
			ids[res.ID]++
			if !res.Replayed {
				fresh++
			}
		}()
	}
	wg.Wait()
	if len(ids) != 1 || fresh != 1 || m.rows(t) != 1 || m.bal(t, m.wallet) != 40_000 || m.bal(t, m.salary) != 60_000 {
		t.Fatalf("ids %v fresh %d rows %d wallet %d salary %d", ids, fresh, m.rows(t), m.bal(t, m.wallet), m.bal(t, m.salary))
	}
}

// The movement table is insert-only, like the ledger it points into.
func TestWalletMovementsCannotBeChanged(t *testing.T) {
	m := newMoveFixture(t)
	if _, err := m.store.Move(m.ctx, m.user, m.wallet, "move-key-0008", 1_000); err != nil {
		t.Fatal(err)
	}
	_, err := m.pool.Exec(m.ctx, `UPDATE wallet_movements SET amount_kobo = 1 WHERE user_id = $1::uuid`, m.user)
	wantCode(t, err, "23001") // restrict_violation
	_, err = m.pool.Exec(m.ctx, `DELETE FROM wallet_movements WHERE user_id = $1::uuid`, m.user)
	wantCode(t, err, "23001")
}
