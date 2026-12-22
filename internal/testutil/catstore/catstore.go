// Package catstore is an in-memory catalog.Store for tests. A transaction works
// on a copy and replaces the data only when it returns nil.
package catstore

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"paysplit/internal/access"
	"paysplit/internal/catalog"
	"paysplit/internal/money"
)

type data struct {
	Wallets       map[string]catalog.Wallet
	Beneficiaries map[string]catalog.Beneficiary
	AccountEnc    map[string]string // beneficiary id -> ciphertext
	Rules         map[string]catalog.Rule
	deleted       map[string]bool
	Balances      map[string]money.Kobo
	Allocated     map[string]money.Kobo        // wallet id -> total split into it
	MovedBack     map[string]money.Kobo        // wallet id -> total moved back to salary
	Pending       map[string]bool              // beneficiary id -> transfer in progress
	Runs          map[string][]catalog.RuleRun // rule id -> runs, newest first
	LastSalary    map[string]money.Kobo
	Outbox        []catalog.OutboxMessage
	seq           int
}

func newData() *data {
	return &data{Wallets: map[string]catalog.Wallet{}, Beneficiaries: map[string]catalog.Beneficiary{},
		AccountEnc: map[string]string{}, Rules: map[string]catalog.Rule{}, deleted: map[string]bool{},
		Balances: map[string]money.Kobo{}, Allocated: map[string]money.Kobo{}, MovedBack: map[string]money.Kobo{}, Pending: map[string]bool{}, Runs: map[string][]catalog.RuleRun{}, LastSalary: map[string]money.Kobo{}}
}

func (d *data) clone() *data {
	c := newData()
	for k, v := range d.Wallets {
		c.Wallets[k] = v
	}
	for k, v := range d.Beneficiaries {
		c.Beneficiaries[k] = v
	}
	c.Outbox = append(c.Outbox, d.Outbox...)
	for k, v := range d.AccountEnc {
		c.AccountEnc[k] = v
	}
	for k, v := range d.Rules {
		c.Rules[k] = v
	}
	for k, v := range d.deleted {
		c.deleted[k] = v
	}
	for k, v := range d.Balances {
		c.Balances[k] = v
	}
	for k, v := range d.Allocated {
		c.Allocated[k] = v
	}
	for k, v := range d.MovedBack {
		c.MovedBack[k] = v
	}
	for k, v := range d.Pending {
		c.Pending[k] = v
	}
	for k, v := range d.Runs {
		c.Runs[k] = append([]catalog.RuleRun(nil), v...)
	}
	for k, v := range d.LastSalary {
		c.LastSalary[k] = v
	}
	c.seq = d.seq
	return c
}

// DB is the shared state; tests read and set fields directly between calls.
type DB struct {
	mu    sync.Mutex
	d     *data
	Locks int // LockUser calls that committed or not: counts every call
}

func New() *DB { return &DB{d: newData()} }

func (db *DB) SetBalance(walletID string, k money.Kobo) { db.d.Balances[walletID] = k }

// SetTotals sets what a wallet took in from splits and what was moved back;
// the balance is SetBalance.
func (db *DB) SetTotals(walletID string, allocated, movedBack money.Kobo) {
	db.d.Allocated[walletID], db.d.MovedBack[walletID] = allocated, movedBack
}

// SetRuns sets the runs RuleRuns returns for a rule, newest first.
func (db *DB) SetRuns(ruleID string, runs ...catalog.RuleRun) { db.d.Runs[ruleID] = runs }
func (db *DB) SetLastSalary(userID string, k money.Kobo)      { db.d.LastSalary[userID] = k }
func (db *DB) SetPending(benID string, v bool)                { db.d.Pending[benID] = v }
func (db *DB) Rule(id string) catalog.Rule                    { return db.d.Rules[id] }
func (db *DB) Wallet(id string) catalog.Wallet                { return db.d.Wallets[id] }
func (db *DB) Deleted(id string) bool                         { return db.d.deleted[id] }
func (db *DB) Ciphertext(benID string) string                 { return db.d.AccountEnc[benID] }
func (db *DB) CountRules() int                                { return len(db.d.Rules) }

// Outbox is what committed transactions queued, in order.
func (db *DB) Outbox() []catalog.OutboxMessage { return db.d.Outbox }

var _ catalog.Store = (*DB)(nil)

func (db *DB) RunInTx(ctx context.Context, fn func(catalog.Tx) error) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	work := db.d.clone()
	if err := fn(&tx{db: db, d: work}); err != nil {
		return err
	}
	db.d = work
	return nil
}

type tx struct {
	db *DB
	d  *data
}

func (t *tx) LockUser(context.Context, string) error { t.db.Locks++; return nil }

func (t *tx) Enqueue(_ context.Context, m catalog.OutboxMessage) error {
	t.d.Outbox = append(t.d.Outbox, m)
	return nil
}

func (t *tx) next(prefix string) string {
	t.d.seq++
	return fmt.Sprintf("%s-%d", prefix, t.d.seq)
}

func (t *tx) InsertWallet(_ context.Context, w catalog.Wallet) (catalog.Wallet, error) {
	for _, o := range t.d.Wallets {
		if o.UserID == w.UserID && !t.d.deleted[o.ID] && lower(o.Name) == lower(w.Name) {
			return catalog.Wallet{}, &catalog.ConflictError{Reason: "you already have a wallet with this name"}
		}
	}
	w.ID = t.next("wallet")
	w.CreatedAt = time.Unix(int64(t.d.seq), 0).UTC()
	t.d.Wallets[w.ID] = w
	return w, nil
}

func lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func (t *tx) GetWallet(_ context.Context, id string) (catalog.Wallet, error) {
	w, ok := t.d.Wallets[id]
	if !ok || t.d.deleted[id] {
		return catalog.Wallet{}, access.ErrNotFound
	}
	return w, nil
}

func (t *tx) ListWallets(_ context.Context, userID string) ([]catalog.WalletView, error) {
	var out []catalog.WalletView
	for _, w := range t.d.Wallets {
		if w.UserID == userID && !t.d.deleted[w.ID] {
			out = append(out, catalog.WalletView{Wallet: w, Balance: t.d.Balances[w.ID]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (t *tx) UpdateWallet(_ context.Context, w catalog.Wallet) error {
	t.d.Wallets[w.ID] = w
	return nil
}
func (t *tx) WalletBalance(_ context.Context, id string) (money.Kobo, error) {
	return t.d.Balances[id], nil
}
func (t *tx) WalletTotals(_ context.Context, id string) (catalog.WalletTotals, error) {
	return catalog.WalletTotals{Allocated: t.d.Allocated[id], MovedBack: t.d.MovedBack[id], Balance: t.d.Balances[id]}, nil
}
func (t *tx) RuleRuns(_ context.Context, _, ruleID string, limit int) ([]catalog.RuleRun, error) {
	runs := t.d.Runs[ruleID]
	if len(runs) > limit {
		runs = runs[:limit]
	}
	return append([]catalog.RuleRun(nil), runs...), nil
}
func (t *tx) DeleteWallet(_ context.Context, id string) error { t.d.deleted[id] = true; return nil }

func (t *tx) InsertBeneficiary(_ context.Context, b catalog.Beneficiary, enc string) error {
	t.d.Beneficiaries[b.ID] = b
	t.d.AccountEnc[b.ID] = enc
	return nil
}

func (t *tx) GetBeneficiary(_ context.Context, id string) (catalog.Beneficiary, error) {
	b, ok := t.d.Beneficiaries[id]
	if !ok || t.d.deleted[id] {
		return catalog.Beneficiary{}, access.ErrNotFound
	}
	return b, nil
}

func (t *tx) ListBeneficiaries(_ context.Context, userID string) ([]catalog.Beneficiary, error) {
	var out []catalog.Beneficiary
	for _, b := range t.d.Beneficiaries {
		if b.UserID == userID && !t.d.deleted[b.ID] {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (t *tx) UpdateBeneficiary(_ context.Context, b catalog.Beneficiary, enc *string) error {
	t.d.Beneficiaries[b.ID] = b
	if enc != nil {
		t.d.AccountEnc[b.ID] = *enc
	}
	return nil
}

func (t *tx) BeneficiaryHasPendingTransfer(_ context.Context, id string) (bool, error) {
	return t.d.Pending[id], nil
}
func (t *tx) DeleteBeneficiary(_ context.Context, id string) error {
	t.d.deleted[id] = true
	return nil
}

func (t *tx) InsertRule(_ context.Context, r catalog.Rule) (catalog.Rule, error) {
	for _, o := range t.d.Rules {
		if o.UserID == r.UserID && !t.d.deleted[o.ID] && o.DestinationType == r.DestinationType && o.DestinationID == r.DestinationID {
			return catalog.Rule{}, catalog.ErrDuplicateDestination
		}
	}
	r.ID = t.next("rule")
	r.CreatedAt = time.Unix(int64(t.d.seq), 0).UTC()
	t.d.Rules[r.ID] = r
	return r, nil
}

func (t *tx) GetRule(_ context.Context, id string) (catalog.Rule, error) {
	r, ok := t.d.Rules[id]
	if !ok || t.d.deleted[id] {
		return catalog.Rule{}, access.ErrNotFound
	}
	return r, nil
}

func (t *tx) ListRules(_ context.Context, userID string) ([]catalog.Rule, error) {
	var out []catalog.Rule
	for _, r := range t.d.Rules {
		if r.UserID == userID && !t.d.deleted[r.ID] {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

func (t *tx) UpdateRule(_ context.Context, r catalog.Rule) error { t.d.Rules[r.ID] = r; return nil }
func (t *tx) DeleteRule(_ context.Context, id string) error      { t.d.deleted[id] = true; return nil }

func (t *tx) LastSalary(_ context.Context, userID string) (money.Kobo, error) {
	return t.d.LastSalary[userID], nil
}
