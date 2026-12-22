package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/access"
	"paysplit/internal/allocation"
	"paysplit/internal/catalog"
	"paysplit/internal/money"
	"paysplit/internal/payment"
	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/secret"
	"paysplit/internal/worker"
)

// CatalogStore is catalog.Store on PostgreSQL.
type CatalogStore struct{ pool *pgxpool.Pool }

var _ catalog.Store = (*CatalogStore)(nil)

func NewCatalogStore(pool *pgxpool.Pool) *CatalogStore { return &CatalogStore{pool: pool} }

func (s *CatalogStore) RunInTx(ctx context.Context, fn func(catalog.Tx) error) error {
	return RunInTx(ctx, s.pool, func(tx pgx.Tx) error { return fn(&catalogTx{tx: tx, q: sqlcgen.New(tx)}) })
}

type catalogTx struct {
	tx pgx.Tx
	q  *sqlcgen.Queries
}

var _ catalog.Tx = (*catalogTx)(nil)

// catalogNotFound turns "no such row" into the not-found answer. An id that is
// not a uuid at all (a path like /rules/null) can match no row either, so
// Postgres's invalid_text_representation (22P02) is the same answer, not a 500.
func catalogNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return access.ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		return access.ErrNotFound
	}
	return err
}

func constraintOf(err error, code string) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == code {
		return pgErr.ConstraintName
	}
	return ""
}

func (t *catalogTx) LockUser(ctx context.Context, userID string) error {
	if _, err := t.q.LockUserCatalog(ctx, userID); err != nil {
		return fmt.Errorf("lock user %s: %w", userID, err)
	}
	return nil
}

// ---- wallets ----

func kobo(v *int64) money.Kobo {
	if v == nil {
		return 0
	}
	return money.Kobo(*v)
}

func koboPtr(k money.Kobo) *int64 {
	if k == 0 {
		return nil
	}
	v := int64(k)
	return &v
}

func toWallet(r sqlcgen.Wallet) catalog.Wallet {
	return catalog.Wallet{ID: r.ID, UserID: r.UserID, Name: r.Name, Category: catalog.WalletCategory(r.Category),
		Target: kobo(r.TargetKobo), Description: r.Description, CreatedAt: r.CreatedAt.Time}
}

func (t *catalogTx) InsertWallet(ctx context.Context, w catalog.Wallet) (catalog.Wallet, error) {
	id, err := CreateUserAccount(ctx, t.tx, w.UserID, AccountWallet)
	if err != nil {
		return catalog.Wallet{}, fmt.Errorf("open wallet ledger account: %w", err)
	}
	row, err := t.q.InsertWallet(ctx, sqlcgen.InsertWalletParams{ID: id, UserID: w.UserID, Name: w.Name,
		Category: string(w.Category), TargetKobo: koboPtr(w.Target), Description: w.Description})
	if constraintOf(err, "23505") == "wallets_user_name_key" {
		return catalog.Wallet{}, &catalog.ConflictError{Reason: "you already have a wallet with this name"}
	}
	if err != nil {
		return catalog.Wallet{}, fmt.Errorf("insert wallet: %w", err)
	}
	return toWallet(row), nil
}

func (t *catalogTx) GetWallet(ctx context.Context, id string) (catalog.Wallet, error) {
	row, err := t.q.GetWallet(ctx, id)
	if err != nil {
		return catalog.Wallet{}, catalogNotFound(err)
	}
	return toWallet(row), nil
}

func (t *catalogTx) ListWallets(ctx context.Context, userID string) ([]catalog.WalletView, error) {
	rows, err := t.q.ListWalletsWithBalance(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list wallets: %w", err)
	}
	out := make([]catalog.WalletView, 0, len(rows))
	for _, r := range rows {
		w := toWallet(sqlcgen.Wallet{ID: r.ID, UserID: r.UserID, Name: r.Name, Category: r.Category,
			TargetKobo: r.TargetKobo, Description: r.Description, CreatedAt: r.CreatedAt})
		out = append(out, catalog.WalletView{Wallet: w, Balance: money.Kobo(r.BalanceKobo)})
	}
	return out, nil
}

func (t *catalogTx) UpdateWallet(ctx context.Context, w catalog.Wallet) error {
	err := t.q.UpdateWallet(ctx, sqlcgen.UpdateWalletParams{ID: w.ID, Name: w.Name, Category: string(w.Category),
		TargetKobo: koboPtr(w.Target), Description: w.Description})
	if constraintOf(err, "23505") == "wallets_user_name_key" {
		return &catalog.ConflictError{Reason: "you already have a wallet with this name"}
	}
	return err
}

func (t *catalogTx) WalletBalance(ctx context.Context, id string) (money.Kobo, error) {
	return AccountBalance(ctx, t.tx, id)
}

func (t *catalogTx) WalletTotals(ctx context.Context, id string) (catalog.WalletTotals, error) {
	r, err := t.q.GetWalletTotals(ctx, id)
	if err != nil {
		return catalog.WalletTotals{}, fmt.Errorf("wallet totals %s: %w", id, err)
	}
	return catalog.WalletTotals{Allocated: money.Kobo(r.Allocated), MovedBack: money.Kobo(r.MovedBack), Balance: money.Kobo(r.Balance)}, nil
}

func (t *catalogTx) DeleteWallet(ctx context.Context, id string) error {
	return t.q.SoftDeleteWallet(ctx, id)
}

// ---- beneficiaries ----

func toBeneficiary(r sqlcgen.Beneficiary) catalog.Beneficiary {
	return catalog.Beneficiary{ID: r.ID, UserID: r.UserID, Name: r.Name, Category: catalog.BeneficiaryCategory(r.Category),
		BankCode: r.BankCode, BankName: r.BankName, AccountLast4: r.AccountLast4, AccountName: r.AccountName,
		Narration: r.Narration, CreatedAt: r.CreatedAt.Time}
}

func (t *catalogTx) InsertBeneficiary(ctx context.Context, b catalog.Beneficiary, enc string) error {
	return t.q.InsertBeneficiary(ctx, sqlcgen.InsertBeneficiaryParams{ID: b.ID, UserID: b.UserID, Name: b.Name,
		Category: string(b.Category), BankCode: b.BankCode, BankName: b.BankName, AccountNumberEnc: enc,
		AccountLast4: b.AccountLast4, AccountName: b.AccountName, Narration: b.Narration})
}

func (t *catalogTx) GetBeneficiary(ctx context.Context, id string) (catalog.Beneficiary, error) {
	row, err := t.q.GetBeneficiary(ctx, id)
	if err != nil {
		return catalog.Beneficiary{}, catalogNotFound(err)
	}
	return toBeneficiary(row), nil
}

func (t *catalogTx) ListBeneficiaries(ctx context.Context, userID string) ([]catalog.Beneficiary, error) {
	rows, err := t.q.ListBeneficiaries(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list beneficiaries: %w", err)
	}
	out := make([]catalog.Beneficiary, 0, len(rows))
	for _, r := range rows {
		out = append(out, toBeneficiary(r))
	}
	return out, nil
}

func (t *catalogTx) UpdateBeneficiary(ctx context.Context, b catalog.Beneficiary, enc *string) error {
	p := sqlcgen.UpdateBeneficiaryParams{ID: b.ID, Name: b.Name, Category: string(b.Category), BankCode: b.BankCode,
		BankName: b.BankName, AccountName: b.AccountName, Narration: b.Narration, AccountNumberEnc: enc}
	if enc != nil {
		last4 := b.AccountLast4
		p.AccountLast4 = &last4
	}
	return t.q.UpdateBeneficiary(ctx, p)
}

func (t *catalogTx) BeneficiaryHasPendingTransfer(ctx context.Context, id string) (bool, error) {
	return t.q.BeneficiaryHasPendingTransfer(ctx, id)
}

func (t *catalogTx) DeleteBeneficiary(ctx context.Context, id string) error {
	return t.q.SoftDeleteBeneficiary(ctx, id)
}

// ---- rules ----

func toRule(r sqlcgen.SplitRule) catalog.Rule {
	out := catalog.Rule{ID: r.ID, UserID: r.UserID, Name: r.Name, Method: allocation.Method(r.Method),
		Amount: kobo(r.AmountKobo), Priority: int(r.Priority), Status: catalog.RuleStatus(r.Status), CreatedAt: r.CreatedAt.Time}
	if r.Bps != nil {
		out.BPS = int(*r.Bps)
	}
	if r.WalletID != nil {
		out.DestinationType, out.DestinationID = allocation.DestinationWallet, *r.WalletID
	} else if r.BeneficiaryID != nil {
		out.DestinationType, out.DestinationID = allocation.DestinationBeneficiary, *r.BeneficiaryID
	}
	return out
}

func bpsPtr(v int) *int32 {
	if v == 0 {
		return nil
	}
	x := int32(v)
	return &x
}

func (t *catalogTx) InsertRule(ctx context.Context, r catalog.Rule) (catalog.Rule, error) {
	p := sqlcgen.InsertRuleParams{UserID: r.UserID, Name: r.Name, Method: string(r.Method), AmountKobo: koboPtr(r.Amount),
		Bps: bpsPtr(r.BPS), Priority: int32(r.Priority), Status: string(r.Status)}
	if r.DestinationType == allocation.DestinationWallet {
		id := r.DestinationID
		p.WalletID = &id
	} else {
		id := r.DestinationID
		p.BeneficiaryID = &id
	}
	row, err := t.q.InsertRule(ctx, p)
	switch constraintOf(err, "23505") {
	case "split_rules_one_per_wallet", "split_rules_one_per_beneficiary":
		return catalog.Rule{}, catalog.ErrDuplicateDestination
	}
	if err != nil {
		return catalog.Rule{}, fmt.Errorf("insert rule: %w", err)
	}
	return toRule(row), nil
}

func (t *catalogTx) GetRule(ctx context.Context, id string) (catalog.Rule, error) {
	row, err := t.q.GetRule(ctx, id)
	if err != nil {
		return catalog.Rule{}, catalogNotFound(err)
	}
	return toRule(row), nil
}

func (t *catalogTx) ListRules(ctx context.Context, userID string) ([]catalog.Rule, error) {
	rows, err := t.q.ListRules(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list rules: %w", err)
	}
	out := make([]catalog.Rule, 0, len(rows))
	for _, r := range rows {
		out = append(out, toRule(r))
	}
	return out, nil
}

// RuleRuns reads the latest runs of one rule. A skipped line moved no money, so
// it has no transaction; every other line is a transaction 'ln_<line id>'.
func (t *catalogTx) RuleRuns(ctx context.Context, userID, ruleID string, limit int) ([]catalog.RuleRun, error) {
	rows, err := t.q.ListRuleRuns(ctx, sqlcgen.ListRuleRunsParams{UserID: userID, RuleID: ruleID, RowLimit: int32(limit)})
	if err != nil {
		return nil, fmt.Errorf("list rule runs: %w", err)
	}
	out := make([]catalog.RuleRun, 0, len(rows))
	for _, r := range rows {
		run := catalog.RuleRun{ExecutionID: r.ExecutionID, CreditID: r.CreditID, Status: r.Status, SkipReason: r.SkipReason.String,
			RequestedKobo: r.RequestedKobo, AvailableKobo: r.AvailableKobo, At: r.At.Time}
		if r.Status != "skipped_insufficient_funds" {
			run.TransactionID = "ln_" + r.ID
		}
		out = append(out, run)
	}
	return out, nil
}

func (t *catalogTx) UpdateRule(ctx context.Context, r catalog.Rule) error {
	return t.q.UpdateRule(ctx, sqlcgen.UpdateRuleParams{ID: r.ID, Name: r.Name, Method: string(r.Method),
		AmountKobo: koboPtr(r.Amount), Bps: bpsPtr(r.BPS), Priority: int32(r.Priority), Status: string(r.Status)})
}

func (t *catalogTx) DeleteRule(ctx context.Context, id string) error {
	return t.q.SoftDeleteRule(ctx, id)
}

// Enqueue is ON CONFLICT DO NOTHING: a repeated key is the same message.
func (t *catalogTx) Enqueue(ctx context.Context, m catalog.OutboxMessage) error {
	if err := t.q.EnqueueOutbox(ctx, sqlcgen.EnqueueOutboxParams{Topic: m.Topic, IdempotencyKey: m.Key, Payload: m.Payload}); err != nil {
		return fmt.Errorf("enqueue %s: %w", m.Topic, err)
	}
	return nil
}

func (t *catalogTx) LastSalary(ctx context.Context, userID string) (money.Kobo, error) {
	v, err := t.q.GetLastSalaryKobo(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return money.Kobo(v), err
}

// ---- sources for the money flow ----

// ActiveRulesSource implements webhook.Rules: the user's live rules, with a
// display label for each destination.
type ActiveRulesSource struct{ pool *pgxpool.Pool }

func NewActiveRulesSource(pool *pgxpool.Pool) *ActiveRulesSource {
	return &ActiveRulesSource{pool: pool}
}

func (s *ActiveRulesSource) ActiveRules(ctx context.Context, userID string) ([]allocation.Rule, error) {
	rows, err := sqlcgen.New(s.pool).ListActiveRules(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("list active rules: %w", err)
	}
	out := make([]allocation.Rule, 0, len(rows))
	for _, r := range rows {
		rule := allocation.Rule{ID: r.ID, Name: r.Name, DestinationLabel: r.Label, Method: allocation.Method(r.Method),
			Amount: kobo(r.AmountKobo), Priority: int(r.Priority), CreatedAt: r.CreatedAt.Time}
		if r.Bps != nil {
			rule.BPS = int(*r.Bps)
		}
		if r.WalletID != nil {
			rule.DestinationType, rule.DestinationID = allocation.DestinationWallet, *r.WalletID
		} else if r.BeneficiaryID != nil {
			rule.DestinationType, rule.DestinationID = allocation.DestinationBeneficiary, *r.BeneficiaryID
		}
		out = append(out, rule)
	}
	return out, nil
}

// BeneficiaryResolver implements worker.BeneficiaryResolver: the only place an
// account number is decrypted. It is called by the transfer worker, never by an
// HTTP handler.
type BeneficiaryResolver struct {
	pool   *pgxpool.Pool
	cipher *secret.Cipher
}

var _ worker.BeneficiaryResolver = (*BeneficiaryResolver)(nil)

func NewBeneficiaryResolver(pool *pgxpool.Pool, c *secret.Cipher) *BeneficiaryResolver {
	return &BeneficiaryResolver{pool: pool, cipher: c}
}

func (r *BeneficiaryResolver) Resolve(ctx context.Context, userID, destinationID string) (payment.Destination, error) {
	row, err := sqlcgen.New(r.pool).ResolveBeneficiary(ctx, sqlcgen.ResolveBeneficiaryParams{ID: destinationID, UserID: userID})
	if errors.Is(err, pgx.ErrNoRows) {
		return payment.Destination{}, worker.ErrNoBeneficiary
	}
	if err != nil {
		return payment.Destination{}, fmt.Errorf("resolve beneficiary: %w", err)
	}
	number, err := r.cipher.Decrypt(row.AccountNumberEnc, "beneficiary.account:"+destinationID)
	if err != nil {
		// Not "no beneficiary": the row exists, so refunding the salary would be
		// wrong. A person must look (wrong key or damaged value).
		return payment.Destination{}, fmt.Errorf("decrypt account of beneficiary %s: %w", destinationID, err)
	}
	return payment.Destination{BankCode: row.BankCode, AccountNumber: number, AccountName: row.AccountName}, nil
}
