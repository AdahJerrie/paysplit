// Package memstore is an in-memory split.Store for tests. It behaves like the
// database where it matters: a transaction works on a copy and keeps it only
// if the function returns nil, and one transaction runs at a time (the way a
// second writer waits on a lock until the first commits).
//
// It is a test double, not a second implementation to trust: the Postgres
// integration tests are the proof for locking and constraints.
package memstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"paysplit/internal/allocation"
	"paysplit/internal/ledger"
	"paysplit/internal/money"
	"paysplit/internal/split"
	"paysplit/internal/webhook"
)

// Line is a stored execution line: the NewLine plus the id the database would
// have given it.
type Line struct {
	ID string
	split.NewLine
}

// InboxRow is a stored webhook_inbox row.
type InboxRow struct {
	Type, Status, Note string
	Payload            []byte
}

// DB is the whole in-memory database. Tests set it up through the exported
// fields and read results from them after the service has run.
type DB struct {
	mu sync.Mutex

	Credits map[string]split.Credit
	// CreditRefs maps provider+reference to a credit id (the unique index).
	CreditRefs map[string]string
	// Inbox is keyed by provider+event id.
	Inbox    map[string]InboxRow
	Accounts map[string]split.Accounts // by user
	Wallets  map[string]string         // wallet id -> owner user
	PSP      string
	Fees     string // the provider-fees expense account

	Executions map[string]split.NewExecution // by execution id
	ExecIDs    map[string]string             // credit id -> execution id
	Lines      []Line
	Journals   map[string][]ledger.Posting // by reference
	Outbox     []split.OutboxMessage
	Notes      []split.Notification
	// Issues are reconciliation issues, keyed by kind|reference.
	Issues map[string]string

	// FailPost, when set, is asked before every journal post (1-based count).
	FailPost func(n int) error
}

var ErrInjected = errors.New("injected failure")

func New() *DB {
	return &DB{
		Credits:    map[string]split.Credit{},
		CreditRefs: map[string]string{},
		Inbox:      map[string]InboxRow{},
		Accounts:   map[string]split.Accounts{},
		Wallets:    map[string]string{},
		PSP:        "psp",
		Fees:       "provider-fees",
		Executions: map[string]split.NewExecution{},
		ExecIDs:    map[string]string{},
		Journals:   map[string][]ledger.Posting{},
		Issues:     map[string]string{},
	}
}

// clone copies what a transaction may change. Accounts and wallets are
// read-only inside a transaction and are shared.
func (d *DB) clone() *DB {
	c := &DB{
		Accounts: d.Accounts, Wallets: d.Wallets, PSP: d.PSP, Fees: d.Fees,
		Credits:    map[string]split.Credit{},
		CreditRefs: map[string]string{},
		Inbox:      map[string]InboxRow{},
		Executions: map[string]split.NewExecution{},
		ExecIDs:    map[string]string{},
		Journals:   map[string][]ledger.Posting{},
		Issues:     map[string]string{},
		FailPost:   d.FailPost,
	}
	for k, v := range d.Issues {
		c.Issues[k] = v
	}
	for k, v := range d.Credits {
		c.Credits[k] = v
	}
	for k, v := range d.CreditRefs {
		c.CreditRefs[k] = v
	}
	for k, v := range d.Inbox {
		c.Inbox[k] = v
	}
	for k, v := range d.Executions {
		c.Executions[k] = v
	}
	for k, v := range d.ExecIDs {
		c.ExecIDs[k] = v
	}
	for k, v := range d.Journals {
		c.Journals[k] = v
	}
	c.Lines = append([]Line(nil), d.Lines...)
	c.Outbox = append([]split.OutboxMessage(nil), d.Outbox...)
	c.Notes = append([]split.Notification(nil), d.Notes...)
	return c
}

func (d *DB) commit(w *DB) {
	d.Credits, d.CreditRefs, d.Inbox, d.Issues = w.Credits, w.CreditRefs, w.Inbox, w.Issues
	d.Executions, d.ExecIDs, d.Lines, d.Journals, d.Outbox, d.Notes =
		w.Executions, w.ExecIDs, w.Lines, w.Journals, w.Outbox, w.Notes
}

func (d *DB) InTx(_ context.Context, fn func(split.Tx) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	work := d.clone()
	if err := fn(&Tx{db: work}); err != nil {
		return err // work is dropped: rollback
	}
	d.commit(work)
	return nil
}

// Balance is a liability balance: credits minus debits.
func (d *DB) Balance(account string) money.Kobo {
	var b money.Kobo
	for _, ps := range d.Journals {
		for _, p := range ps {
			if p.AccountID != account {
				continue
			}
			if p.Direction == ledger.Credit {
				b += p.Amount
			} else {
				b -= p.Amount
			}
		}
	}
	return b
}

// Tx implements split.Tx.
type Tx struct{ db *DB }

func (t *Tx) Credit(_ context.Context, id string) (split.Credit, error) {
	c, ok := t.db.Credits[id]
	if !ok {
		return split.Credit{}, split.ErrCreditNotFound
	}
	return c, nil
}

func (t *Tx) Accounts(_ context.Context, user string) (split.Accounts, error) {
	return t.db.Accounts[user], nil
}

func (t *Tx) WalletAccount(_ context.Context, user, wallet string) (string, error) {
	if t.db.Wallets[wallet] != user {
		return "", split.ErrUnknownWallet
	}
	return "acct-" + wallet, nil
}

func (t *Tx) LockUser(context.Context, string) error { return nil }

func (t *Tx) SalaryBalance(_ context.Context, account string) (money.Kobo, error) {
	return t.db.Balance(account), nil
}

// UnsplitCredits counts the user's credits that have no execution.
// BeneficiaryOutflow sums the user's beneficiary lines that still hold money.
// The in-memory store has no timestamps, so every line counts as "today".
func (t *Tx) BeneficiaryOutflow(_ context.Context, user string) (money.Kobo, error) {
	var sum money.Kobo
	for _, l := range t.db.Lines {
		if l.DestinationType != allocation.DestinationBeneficiary || (l.Status != split.LinePending && l.Status != split.LineSuccessful) {
			continue
		}
		if credit := t.db.Credits[t.db.Executions[l.ExecutionID].CreditID]; credit.UserID == user {
			sum += l.Requested
		}
	}
	return sum, nil
}

func (t *Tx) UnsplitCredits(_ context.Context, user string) (int, error) {
	n := 0
	for id, c := range t.db.Credits {
		if c.UserID != user {
			continue
		}
		if _, ok := t.db.ExecIDs[id]; !ok {
			n++
		}
	}
	return n, nil
}

func (t *Tx) InsertBalanceCredit(_ context.Context, user string, amount money.Kobo, _ time.Time) (string, error) {
	id := fmt.Sprintf("credit-balance-%d", len(t.db.Credits)+1)
	t.db.Credits[id] = split.Credit{ID: id, UserID: user, Amount: amount}
	return id, nil
}

func (t *Tx) PSPAccount(context.Context) (string, error) { return t.db.PSP, nil }

func (t *Tx) ProviderFeesAccount(context.Context) (string, error) { return t.db.Fees, nil }

func (t *Tx) InsertExecution(_ context.Context, e split.NewExecution) (string, error) {
	if _, dup := t.db.ExecIDs[e.CreditID]; dup {
		return "", split.ErrAlreadyExecuted
	}
	id := "exec-" + e.CreditID
	t.db.ExecIDs[e.CreditID] = id
	t.db.Executions[id] = e
	return id, nil
}

func (t *Tx) InsertLine(_ context.Context, l split.NewLine) error {
	for _, have := range t.db.Lines {
		if have.IdempotencyKey == l.IdempotencyKey {
			return errors.New("duplicate idempotency key")
		}
	}
	t.db.Lines = append(t.db.Lines, Line{ID: fmt.Sprintf("line-%d", len(t.db.Lines)+1), NewLine: l})
	return nil
}

func (t *Tx) PostJournal(_ context.Context, ref string, _ split.JournalEvent, ps []ledger.Posting) error {
	if t.db.FailPost != nil {
		if err := t.db.FailPost(len(t.db.Journals) + 1); err != nil {
			return err
		}
	}
	if err := ledger.Validate(ps); err != nil {
		return err
	}
	if _, dup := t.db.Journals[ref]; dup {
		return errors.New("duplicate journal reference")
	}
	t.db.Journals[ref] = ps
	return nil
}

// Enqueue ignores a repeated key, like ON CONFLICT DO NOTHING.
func (t *Tx) Enqueue(_ context.Context, m split.OutboxMessage) error {
	for _, have := range t.db.Outbox {
		if have.Key == m.Key {
			return nil
		}
	}
	t.db.Outbox = append(t.db.Outbox, m)
	return nil
}

func (t *Tx) Notify(_ context.Context, n split.Notification) error {
	t.db.Notes = append(t.db.Notes, n)
	return nil
}

func (t *Tx) LockExecution(_ context.Context, id string) (split.ExecutionRecord, error) {
	e, ok := t.db.Executions[id]
	if !ok {
		return split.ExecutionRecord{}, fmt.Errorf("execution %s not found", id)
	}
	return split.ExecutionRecord{ID: id, CreditID: e.CreditID, Status: e.Status}, nil
}

func (t *Tx) LineByTransferReference(_ context.Context, ref string) (split.LineRecord, error) {
	for _, l := range t.db.Lines {
		if split.TransferReference(l.IdempotencyKey) == ref {
			return split.LineRecord{
				ID: l.ID, ExecutionID: l.ExecutionID, IdempotencyKey: l.IdempotencyKey,
				Requested: l.Requested, Status: l.Status,
			}, nil
		}
	}
	return split.LineRecord{}, split.ErrLineNotFound
}

func (t *Tx) LineStatuses(_ context.Context, executionID string) ([]split.LineStatus, error) {
	var out []split.LineStatus
	for _, l := range t.db.Lines {
		if l.ExecutionID == executionID {
			out = append(out, l.Status)
		}
	}
	return out, nil
}

func (t *Tx) SetLineStatus(_ context.Context, id string, to split.LineStatus, at time.Time) (bool, error) {
	for i, l := range t.db.Lines {
		if l.ID != id {
			continue
		}
		if l.Status != split.LinePending {
			return false, nil
		}
		t.db.Lines[i].Status, t.db.Lines[i].CompletedAt = to, &at
		return true, nil
	}
	return false, split.ErrLineNotFound
}

// ReverseLine moves a successful line to reversed, keeping its completion time.
func (t *Tx) ReverseLine(_ context.Context, id string) (bool, error) {
	for i, l := range t.db.Lines {
		if l.ID != id {
			continue
		}
		if l.Status != split.LineSuccessful {
			return false, nil
		}
		t.db.Lines[i].Status = split.LineReversed
		return true, nil
	}
	return false, split.ErrLineNotFound
}

func (t *Tx) SetExecutionStatus(_ context.Context, id string, to split.Status, at time.Time) (bool, error) {
	e, ok := t.db.Executions[id]
	if !ok {
		return false, fmt.Errorf("execution %s not found", id)
	}
	if e.Status != split.StatusPending {
		return false, nil
	}
	e.Status, e.CompletedAt = to, &at
	t.db.Executions[id] = e
	return true, nil
}

// ClaimInbox implements webhook.Tx. The in-memory transaction lock stands in
// for the row lock the database takes.
func (t *Tx) ClaimInbox(_ context.Context, provider, eventID, eventType string, payload []byte) (string, error) {
	k := provider + "|" + eventID
	if row, ok := t.db.Inbox[k]; ok {
		return row.Status, nil
	}
	t.db.Inbox[k] = InboxRow{Type: eventType, Status: webhook.InboxReceived, Payload: payload}
	return webhook.InboxReceived, nil
}

func (t *Tx) FinishInbox(_ context.Context, provider, eventID, status, note string, _ time.Time) error {
	k := provider + "|" + eventID
	row, ok := t.db.Inbox[k]
	if !ok {
		return fmt.Errorf("inbox row %s was not claimed", k)
	}
	row.Status, row.Note = status, note
	t.db.Inbox[k] = row
	return nil
}

// RaiseIssue implements webhook.Tx: one issue per kind and reference.
func (t *Tx) RaiseIssue(_ context.Context, kind, reference, _, detail string) error {
	k := kind + "|" + reference
	if _, ok := t.db.Issues[k]; !ok {
		t.db.Issues[k] = detail
	}
	return nil
}

func (t *Tx) InsertCredit(_ context.Context, c webhook.NewCredit) (string, bool, error) {
	k := c.Provider + "|" + c.ProviderRef
	if id, dup := t.db.CreditRefs[k]; dup {
		return id, false, nil
	}
	id := "credit-" + c.ProviderRef
	t.db.CreditRefs[k] = id
	t.db.Credits[id] = split.Credit{ID: id, UserID: c.UserID, Amount: c.Amount}
	return id, true, nil
}

// WebhookStore adapts DB to webhook.Store (its InTx takes a webhook.Tx).
type WebhookStore struct{ DB *DB }

func (w WebhookStore) InTx(_ context.Context, fn func(webhook.Tx) error) error {
	d := w.DB
	d.mu.Lock()
	defer d.mu.Unlock()
	work := d.clone()
	if err := fn(&Tx{db: work}); err != nil {
		return err
	}
	d.commit(work)
	return nil
}

func (w WebhookStore) RecordFailure(_ context.Context, provider, eventID, eventType string, payload []byte, message string, _ time.Time) error {
	d := w.DB
	d.mu.Lock()
	defer d.mu.Unlock()
	k := provider + "|" + eventID
	if row, ok := d.Inbox[k]; ok && (row.Status == webhook.InboxProcessed || row.Status == webhook.InboxIgnored) {
		return nil
	}
	d.Inbox[k] = InboxRow{Type: eventType, Status: webhook.InboxFailed, Note: message, Payload: payload}
	return nil
}

// SplitStore adapts DB to split.Store. DB itself has InTx(func(split.Tx)), so
// it already satisfies the interface; this alias exists so callers can name
// both adapters the same way.
type SplitStore struct{ DB *DB }

func (s SplitStore) InTx(ctx context.Context, fn func(split.Tx) error) error {
	return s.DB.InTx(ctx, fn)
}
