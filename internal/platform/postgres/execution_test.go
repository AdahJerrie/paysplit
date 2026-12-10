package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"paysplit/internal/platform/postgres/sqlcgen"
	"paysplit/internal/split"
)

// Like the ledger tests, these share one database where history is never
// deleted. Every test makes its own credits with random ids and references, so
// they do not collide and do not use t.Parallel.

const (
	pgUniqueViolation = "23505"
	pgForeignKey      = "23503"
	pgCheckViolation  = "23514"
	pgRestrict        = "23001"

	naira = int64(100)
)

type execFixture struct {
	ctx  context.Context
	pool *pgxpool.Pool
	q    *sqlcgen.Queries
}

func newExecFixture(t *testing.T) execFixture {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("TEST_DATABASE_URL must be set in CI")
		}
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	must(t, err)
	t.Cleanup(pool.Close)
	return execFixture{ctx: ctx, pool: pool, q: sqlcgen.New(pool)}
}

func (f execFixture) uuid(t *testing.T) string {
	t.Helper()
	var id string
	must(t, f.pool.QueryRow(f.ctx, `SELECT gen_random_uuid()::text`).Scan(&id))
	return id
}

func tstz(t time.Time) pgtype.Timestamptz { return pgtype.Timestamptz{Time: t, Valid: true} }

// completedAt is NULL while pending and set for every final status.
func completedAt(pending bool) pgtype.Timestamptz {
	if pending {
		return pgtype.Timestamptz{}
	}
	return tstz(time.Now())
}

func sameTime(a, b pgtype.Timestamptz) bool {
	return a.Valid == b.Valid && a.Time.Equal(b.Time)
}

func wantConstraint(t *testing.T, err error, code, constraint string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("want SQLSTATE %s on %s, got %v", code, constraint, err)
	}
	if pgErr.Code != code || pgErr.ConstraintName != constraint {
		t.Fatalf("want SQLSTATE %s on %s, got %s on %q (%s)", code, constraint, pgErr.Code, pgErr.ConstraintName, pgErr.Message)
	}
}

func (f execFixture) credit(t *testing.T) sqlcgen.SalaryCredit {
	t.Helper()
	c, err := f.q.InsertSalaryCredit(f.ctx, sqlcgen.InsertSalaryCreditParams{
		UserID:            f.uuid(t),
		Provider:          "monnify",
		ProviderReference: "ref-" + f.uuid(t),
		AmountKobo:        600_000 * naira,
		SettledAt:         tstz(time.Now()),
	})
	must(t, err)
	return c
}

func (f execFixture) execution(t *testing.T, creditID string, status split.Status) sqlcgen.SplitExecution {
	t.Helper()
	e, err := f.q.InsertExecution(f.ctx, sqlcgen.InsertExecutionParams{
		SalaryCreditID: creditID,
		Source:         "automatic",
		Status:         string(status),
		CompletedAt:    completedAt(status == split.StatusPending),
	})
	must(t, err)
	return e
}

// line inserts a line for a fresh rule. requested and available are in kobo.
func (f execFixture) line(t *testing.T, creditID, executionID string, status split.LineStatus, requested, available int64) sqlcgen.ExecutionLine {
	t.Helper()
	ruleID := f.uuid(t)
	key, err := split.LineIdempotencyKey(creditID, ruleID)
	must(t, err)
	l, err := f.q.InsertExecutionLine(f.ctx, sqlcgen.InsertExecutionLineParams{
		ExecutionID:     executionID,
		RuleID:          ruleID,
		DestinationType: "beneficiary",
		DestinationID:   f.uuid(t),
		Priority:        1,
		RequestedKobo:   requested,
		AvailableKobo:   available,
		Status:          string(status),
		IdempotencyKey:  key,
		CompletedAt:     completedAt(status == split.LinePending),
	})
	must(t, err)
	return l
}

// aLine inserts a line in the given status with amounts that satisfy the funds check.
func (f execFixture) aLine(t *testing.T, creditID, executionID string, status split.LineStatus) sqlcgen.ExecutionLine {
	t.Helper()
	if status == split.LineSkippedInsufficientFunds {
		return f.line(t, creditID, executionID, status, 300_000*naira, 250_000*naira)
	}
	return f.line(t, creditID, executionID, status, 100_000*naira, 600_000*naira)
}

func TestDuplicateProviderReferenceRejected(t *testing.T) {
	f := newExecFixture(t)
	first := f.credit(t)

	// Same provider and reference, even for another user and amount.
	_, err := f.q.InsertSalaryCredit(f.ctx, sqlcgen.InsertSalaryCreditParams{
		UserID:            f.uuid(t),
		Provider:          first.Provider,
		ProviderReference: first.ProviderReference,
		AmountKobo:        1,
		SettledAt:         tstz(time.Now()),
	})
	wantConstraint(t, err, pgUniqueViolation, "salary_credits_provider_reference_key")

	// The same reference at another provider is a different payment.
	_, err = f.q.InsertSalaryCredit(f.ctx, sqlcgen.InsertSalaryCreditParams{
		UserID:            first.UserID,
		Provider:          "flutterwave",
		ProviderReference: first.ProviderReference,
		AmountKobo:        first.AmountKobo,
		SettledAt:         tstz(time.Now()),
	})
	must(t, err)

	// A replay finds the credit that already exists, unchanged.
	got, err := f.q.GetSalaryCreditByProviderReference(f.ctx, sqlcgen.GetSalaryCreditByProviderReferenceParams{
		Provider:          first.Provider,
		ProviderReference: first.ProviderReference,
	})
	must(t, err)
	if got.ID != first.ID || got.AmountKobo != 600_000*naira {
		t.Fatalf("credit changed or wrong one returned: %+v", got)
	}
}

func TestSalaryCreditRules(t *testing.T) {
	f := newExecFixture(t)
	ok := sqlcgen.InsertSalaryCreditParams{
		UserID: f.uuid(t), Provider: "monnify", ProviderReference: "ref-" + f.uuid(t),
		AmountKobo: 1, SettledAt: tstz(time.Now()),
	}
	tests := []struct {
		name   string
		mutate func(*sqlcgen.InsertSalaryCreditParams)
	}{
		{"zero amount", func(p *sqlcgen.InsertSalaryCreditParams) { p.AmountKobo = 0 }},
		{"negative amount", func(p *sqlcgen.InsertSalaryCreditParams) { p.AmountKobo = -5 }},
		{"empty provider", func(p *sqlcgen.InsertSalaryCreditParams) { p.Provider = "" }},
		{"empty reference", func(p *sqlcgen.InsertSalaryCreditParams) { p.ProviderReference = "" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := ok
			p.ProviderReference = "ref-" + f.uuid(t)
			tc.mutate(&p)
			_, err := f.q.InsertSalaryCredit(f.ctx, p)
			wantCode(t, err, pgCheckViolation)
		})
	}
}

func TestOneExecutionPerCredit(t *testing.T) {
	f := newExecFixture(t)
	credit := f.credit(t)
	first := f.execution(t, credit.ID, split.StatusPending)

	// A second one, whatever its source or status.
	for _, source := range []string{"automatic", "manual"} {
		_, err := f.q.InsertExecution(f.ctx, sqlcgen.InsertExecutionParams{
			SalaryCreditID: credit.ID,
			Source:         source,
			Status:         string(split.StatusPending),
		})
		wantConstraint(t, err, pgUniqueViolation, "split_executions_salary_credit_key")
	}

	got, err := f.q.GetExecutionByCredit(f.ctx, credit.ID)
	must(t, err)
	if got.ID != first.ID {
		t.Fatalf("the original execution was replaced: %s vs %s", got.ID, first.ID)
	}

	// An execution needs a real credit.
	_, err = f.q.InsertExecution(f.ctx, sqlcgen.InsertExecutionParams{
		SalaryCreditID: f.uuid(t), Source: "automatic", Status: string(split.StatusPending),
	})
	wantCode(t, err, pgForeignKey)
}

func TestExecutionStatusAndCompletionChecks(t *testing.T) {
	f := newExecFixture(t)
	tests := []struct {
		name   string
		status string
		done   pgtype.Timestamptz
	}{
		{"unknown status", "done", completedAt(false)},
		{"display label is not stored", "Partially Completed", completedAt(false)},
		{"pending with a completion time", "pending", completedAt(false)},
		{"final without a completion time", "successful", completedAt(true)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.q.InsertExecution(f.ctx, sqlcgen.InsertExecutionParams{
				SalaryCreditID: f.credit(t).ID, Source: "automatic", Status: tc.status, CompletedAt: tc.done,
			})
			wantCode(t, err, pgCheckViolation)
		})
	}
	_, err := f.q.InsertExecution(f.ctx, sqlcgen.InsertExecutionParams{
		SalaryCreditID: f.credit(t).ID, Source: "cron", Status: "pending",
	})
	wantCode(t, err, pgCheckViolation)
}

func TestDuplicateIdempotencyKeyRejected(t *testing.T) {
	f := newExecFixture(t)
	credit := f.credit(t)
	exec := f.execution(t, credit.ID, split.StatusPending)
	first := f.aLine(t, credit.ID, exec.ID, split.LinePending)

	insert := func(ruleID, key string) error {
		_, err := f.q.InsertExecutionLine(f.ctx, sqlcgen.InsertExecutionLineParams{
			ExecutionID: exec.ID, RuleID: ruleID, DestinationType: "wallet", DestinationID: f.uuid(t),
			Priority: 2, RequestedKobo: 10, AvailableKobo: 10,
			Status: string(split.LinePending), IdempotencyKey: key,
		})
		return err
	}

	// A retry builds the same key and collides instead of paying twice.
	retryKey, err := split.LineIdempotencyKey(credit.ID, first.RuleID)
	must(t, err)
	if retryKey != first.IdempotencyKey {
		t.Fatalf("key is not deterministic: %q vs %q", retryKey, first.IdempotencyKey)
	}
	wantConstraint(t, insert(f.uuid(t), retryKey), pgUniqueViolation, "execution_lines_idempotency_key_key")

	// The same rule twice in one execution, even under a different key.
	wantConstraint(t, insert(first.RuleID, "another-key-"+f.uuid(t)), pgUniqueViolation, "execution_lines_execution_rule_key")

	// A different rule with its own key is fine, and lookup by key finds the original.
	must(t, insert(f.uuid(t), "fresh-key-"+f.uuid(t)))
	got, err := f.q.GetExecutionLineByIdempotencyKey(f.ctx, first.IdempotencyKey)
	must(t, err)
	if got.ID != first.ID {
		t.Fatalf("wrong line for key: %s vs %s", got.ID, first.ID)
	}
	lines, err := f.q.ListExecutionLines(f.ctx, exec.ID)
	must(t, err)
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d", len(lines))
	}
}

func TestSkippedLineStoresRequestedAndAvailable(t *testing.T) {
	f := newExecFixture(t)
	credit := f.credit(t)
	exec := f.execution(t, credit.ID, split.StatusPartiallyCompleted)

	skipped := f.line(t, credit.ID, exec.ID, split.LineSkippedInsufficientFunds, 300_000*naira, 250_000*naira)
	got, err := f.q.GetExecutionLineByIdempotencyKey(f.ctx, skipped.IdempotencyKey)
	must(t, err)
	if got.Status != string(split.LineSkippedInsufficientFunds) || got.RequestedKobo != 300_000*naira || got.AvailableKobo != 250_000*naira {
		t.Fatalf("skipped line lost its amounts: %+v", got)
	}
	if !got.CompletedAt.Valid {
		t.Fatal("a skipped line is final, so it needs a completion time")
	}
}

func TestExecutionLineChecks(t *testing.T) {
	f := newExecFixture(t)
	credit := f.credit(t)
	exec := f.execution(t, credit.ID, split.StatusPending)
	tests := []struct {
		name   string
		mutate func(*sqlcgen.InsertExecutionLineParams)
	}{
		{"paid line asks for more than was available", func(p *sqlcgen.InsertExecutionLineParams) { p.RequestedKobo, p.AvailableKobo = 11, 10 }},
		{"paid line asks for nothing", func(p *sqlcgen.InsertExecutionLineParams) { p.RequestedKobo = 0 }},
		{"negative requested", func(p *sqlcgen.InsertExecutionLineParams) { p.RequestedKobo = -1 }},
		{"negative available", func(p *sqlcgen.InsertExecutionLineParams) { p.AvailableKobo = -1 }},
		{"priority 0", func(p *sqlcgen.InsertExecutionLineParams) { p.Priority = 0 }},
		{"priority 11", func(p *sqlcgen.InsertExecutionLineParams) { p.Priority = 11 }},
		{"unknown destination type", func(p *sqlcgen.InsertExecutionLineParams) { p.DestinationType = "bank" }},
		{"unknown status", func(p *sqlcgen.InsertExecutionLineParams) { p.Status = "sent" }},
		{"empty key", func(p *sqlcgen.InsertExecutionLineParams) { p.IdempotencyKey = "" }},
		{"pending with a completion time", func(p *sqlcgen.InsertExecutionLineParams) { p.CompletedAt = completedAt(false) }},
		{"final without a completion time", func(p *sqlcgen.InsertExecutionLineParams) {
			p.Status = string(split.LineSuccessful)
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := sqlcgen.InsertExecutionLineParams{
				ExecutionID: exec.ID, RuleID: f.uuid(t), DestinationType: "wallet", DestinationID: f.uuid(t),
				Priority: 1, RequestedKobo: 10, AvailableKobo: 10,
				Status: string(split.LinePending), IdempotencyKey: "k-" + f.uuid(t),
			}
			tc.mutate(&p)
			_, err := f.q.InsertExecutionLine(f.ctx, p)
			wantCode(t, err, pgCheckViolation)
		})
	}
}

// The database is the backstop for the Go state machine: raw SQL cannot move a
// final execution either.
func TestFinalExecutionStatusCannotRegress(t *testing.T) {
	f := newExecFixture(t)
	finals := []split.Status{split.StatusSuccessful, split.StatusPartiallyCompleted, split.StatusFailed}

	for _, final := range finals {
		t.Run(string(final), func(t *testing.T) {
			e := f.execution(t, f.credit(t).ID, split.StatusPending)
			done, err := f.q.UpdateExecutionStatus(f.ctx, sqlcgen.UpdateExecutionStatusParams{
				ID: e.ID, Status: string(final), CompletedAt: completedAt(false),
			})
			must(t, err)
			if done.Status != string(final) || !done.CompletedAt.Valid {
				t.Fatalf("pending -> %s did not stick: %+v", final, done)
			}

			// Back to pending, and across to every other final status.
			for _, to := range append([]split.Status{split.StatusPending}, finals...) {
				if to == final {
					continue
				}
				_, err := f.pool.Exec(f.ctx,
					`UPDATE split_executions SET status = $2, completed_at = $3 WHERE id = $1`,
					e.ID, string(to), completedAt(to == split.StatusPending))
				wantConstraint(t, err, pgCheckViolation, "split_execution_final_state")
			}

			// Rewriting the completion time of a final row is a change too.
			_, err = f.pool.Exec(f.ctx, `UPDATE split_executions SET completed_at = now() + interval '1 day' WHERE id = $1`, e.ID)
			wantConstraint(t, err, pgCheckViolation, "split_execution_final_state")

			// A replay that changes nothing is fine.
			_, err = f.pool.Exec(f.ctx, `UPDATE split_executions SET status = status WHERE id = $1`, e.ID)
			must(t, err)

			got, err := f.q.GetExecution(f.ctx, e.ID)
			must(t, err)
			if got.Status != string(final) || !sameTime(got.CompletedAt, done.CompletedAt) {
				t.Fatalf("final execution changed: %+v -> %+v", done, got)
			}
		})
	}
}

func TestFinalLineStatusCannotRegress(t *testing.T) {
	f := newExecFixture(t)

	// Final by update: a pending line settles as successful or failed.
	for _, final := range []split.LineStatus{split.LineSuccessful, split.LineFailed} {
		t.Run(string(final), func(t *testing.T) {
			credit := f.credit(t)
			exec := f.execution(t, credit.ID, split.StatusPending)
			l := f.aLine(t, credit.ID, exec.ID, split.LinePending)
			done, err := f.q.UpdateExecutionLineStatus(f.ctx, sqlcgen.UpdateExecutionLineStatusParams{
				ID: l.ID, Status: string(final), CompletedAt: completedAt(false),
			})
			must(t, err)
			assertLineFrozen(t, f, done)
		})
	}

	// Final from the start: a skipped line is never re-opened.
	t.Run("skipped", func(t *testing.T) {
		credit := f.credit(t)
		exec := f.execution(t, credit.ID, split.StatusFailed)
		assertLineFrozen(t, f, f.aLine(t, credit.ID, exec.ID, split.LineSkippedInsufficientFunds))
	})
}

func assertLineFrozen(t *testing.T, f execFixture, l sqlcgen.ExecutionLine) {
	t.Helper()
	for _, to := range []split.LineStatus{split.LinePending, split.LineSuccessful, split.LineFailed, split.LineSkippedInsufficientFunds} {
		if string(to) == l.Status {
			continue
		}
		_, err := f.pool.Exec(f.ctx,
			`UPDATE execution_lines SET status = $2, completed_at = $3 WHERE id = $1`,
			l.ID, string(to), completedAt(to == split.LinePending))
		wantConstraint(t, err, pgCheckViolation, "execution_line_final_state")
	}
	_, err := f.pool.Exec(f.ctx, `UPDATE execution_lines SET status = status WHERE id = $1`, l.ID)
	must(t, err)

	got, err := f.q.GetExecutionLineByIdempotencyKey(f.ctx, l.IdempotencyKey)
	must(t, err)
	if got.Status != l.Status || !sameTime(got.CompletedAt, l.CompletedAt) {
		t.Fatalf("final line changed: %+v -> %+v", l, got)
	}
}

func TestPendingLineCannotBecomeSkipped(t *testing.T) {
	f := newExecFixture(t)
	credit := f.credit(t)
	l := f.aLine(t, credit.ID, f.execution(t, credit.ID, split.StatusPending).ID, split.LinePending)

	_, err := f.q.UpdateExecutionLineStatus(f.ctx, sqlcgen.UpdateExecutionLineStatusParams{
		ID: l.ID, Status: string(split.LineSkippedInsufficientFunds), CompletedAt: completedAt(false),
	})
	wantConstraint(t, err, pgCheckViolation, "execution_line_final_state")
}

// The update queries are compare-and-set: the first final answer wins and
// anything later, including a duplicate of the same answer, changes nothing.
func TestStatusUpdateIsCompareAndSet(t *testing.T) {
	f := newExecFixture(t)
	credit := f.credit(t)
	exec := f.execution(t, credit.ID, split.StatusPending)
	line := f.aLine(t, credit.ID, exec.ID, split.LinePending)

	t.Run("execution", func(t *testing.T) {
		first, err := f.q.UpdateExecutionStatus(f.ctx, sqlcgen.UpdateExecutionStatusParams{
			ID: exec.ID, Status: string(split.StatusFailed), CompletedAt: completedAt(false),
		})
		must(t, err)
		for _, late := range []split.Status{split.StatusSuccessful, split.StatusFailed, split.StatusPending} {
			_, err := f.q.UpdateExecutionStatus(f.ctx, sqlcgen.UpdateExecutionStatusParams{
				ID: exec.ID, Status: string(late), CompletedAt: completedAt(late == split.StatusPending),
			})
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("late %s: want pgx.ErrNoRows, got %v", late, err)
			}
		}
		got, err := f.q.GetExecution(f.ctx, exec.ID)
		must(t, err)
		if got.Status != string(split.StatusFailed) || !sameTime(got.CompletedAt, first.CompletedAt) {
			t.Fatalf("first answer did not win: %+v", got)
		}
	})

	t.Run("line", func(t *testing.T) {
		first, err := f.q.UpdateExecutionLineStatus(f.ctx, sqlcgen.UpdateExecutionLineStatusParams{
			ID: line.ID, Status: string(split.LineSuccessful), CompletedAt: completedAt(false),
		})
		must(t, err)
		for _, late := range []split.LineStatus{split.LineFailed, split.LineSuccessful, split.LinePending} {
			_, err := f.q.UpdateExecutionLineStatus(f.ctx, sqlcgen.UpdateExecutionLineStatusParams{
				ID: line.ID, Status: string(late), CompletedAt: completedAt(late == split.LinePending),
			})
			if !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("late %s: want pgx.ErrNoRows, got %v", late, err)
			}
		}
		got, err := f.q.GetExecutionLineByIdempotencyKey(f.ctx, line.IdempotencyKey)
		must(t, err)
		if got.Status != string(split.LineSuccessful) || !sameTime(got.CompletedAt, first.CompletedAt) {
			t.Fatalf("first answer did not win: %+v", got)
		}
	})
}

// The Go rules and the database trigger must say the same thing for every
// pair of statuses, so neither can drift from the other.
func TestStateMachineMatchesDatabase(t *testing.T) {
	f := newExecFixture(t)

	t.Run("execution", func(t *testing.T) {
		all := []split.Status{split.StatusPending, split.StatusSuccessful, split.StatusPartiallyCompleted, split.StatusFailed}
		for _, from := range all {
			for _, to := range all {
				t.Run(fmt.Sprintf("%s to %s", from, to), func(t *testing.T) {
					e := f.execution(t, f.credit(t).ID, from)
					var err error
					if from == to {
						// A replay writes nothing new.
						_, err = f.pool.Exec(f.ctx, `UPDATE split_executions SET status = status WHERE id = $1`, e.ID)
					} else {
						_, err = f.pool.Exec(f.ctx,
							`UPDATE split_executions SET status = $2, completed_at = $3 WHERE id = $1`,
							e.ID, string(to), completedAt(to == split.StatusPending))
					}
					allowed := split.CanTransition(from, to) == nil
					if allowed && err != nil {
						t.Fatalf("Go allows %s -> %s but the database refused: %v", from, to, err)
					}
					if !allowed && err == nil {
						t.Fatalf("Go forbids %s -> %s but the database allowed it", from, to)
					}
				})
			}
		}
	})

	t.Run("line", func(t *testing.T) {
		all := []split.LineStatus{split.LinePending, split.LineSuccessful, split.LineFailed, split.LineSkippedInsufficientFunds}
		for _, from := range all {
			for _, to := range all {
				t.Run(fmt.Sprintf("%s to %s", from, to), func(t *testing.T) {
					credit := f.credit(t)
					exec := f.execution(t, credit.ID, split.StatusPending)
					l := f.aLine(t, credit.ID, exec.ID, from)
					var err error
					if from == to {
						_, err = f.pool.Exec(f.ctx, `UPDATE execution_lines SET status = status WHERE id = $1`, l.ID)
					} else {
						_, err = f.pool.Exec(f.ctx,
							`UPDATE execution_lines SET status = $2, completed_at = $3 WHERE id = $1`,
							l.ID, string(to), completedAt(to == split.LinePending))
					}
					allowed := split.CanTransitionLine(from, to) == nil
					if allowed && err != nil {
						t.Fatalf("Go allows %s -> %s but the database refused: %v", from, to, err)
					}
					if !allowed && err == nil {
						t.Fatalf("Go forbids %s -> %s but the database allowed it", from, to)
					}
				})
			}
		}
	})
}

func TestIdentityAndAmountColumnsAreImmutable(t *testing.T) {
	f := newExecFixture(t)
	credit := f.credit(t)
	exec := f.execution(t, credit.ID, split.StatusPending)
	line := f.aLine(t, credit.ID, exec.ID, split.LinePending)
	other := f.credit(t)

	tests := []struct {
		name, sql, constraint string
		args                  []any
	}{
		{"execution moved to another credit", `UPDATE split_executions SET salary_credit_id = $2 WHERE id = $1`, "split_execution_immutable", []any{exec.ID, other.ID}},
		{"execution source rewritten", `UPDATE split_executions SET source = 'manual' WHERE id = $1`, "split_execution_immutable", []any{exec.ID}},
		{"line amount rewritten", `UPDATE execution_lines SET requested_kobo = requested_kobo - 1 WHERE id = $1`, "execution_line_immutable", []any{line.ID}},
		{"line snapshot rewritten", `UPDATE execution_lines SET available_kobo = available_kobo + 1 WHERE id = $1`, "execution_line_immutable", []any{line.ID}},
		{"line key rewritten", `UPDATE execution_lines SET idempotency_key = 'new-key' WHERE id = $1`, "execution_line_immutable", []any{line.ID}},
		{"line destination rewritten", `UPDATE execution_lines SET destination_id = $2 WHERE id = $1`, "execution_line_immutable", []any{line.ID, f.uuid(t)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.pool.Exec(f.ctx, tc.sql, tc.args...)
			wantConstraint(t, err, pgCheckViolation, tc.constraint)
		})
	}
}

func TestExecutionHistoryIsNeverErased(t *testing.T) {
	f := newExecFixture(t)
	credit := f.credit(t)
	exec := f.execution(t, credit.ID, split.StatusPending)
	line := f.aLine(t, credit.ID, exec.ID, split.LinePending)

	tests := []struct {
		name, sql string
		args      []any
	}{
		{"delete credit", `DELETE FROM salary_credits WHERE id = $1`, []any{credit.ID}},
		{"edit credit amount", `UPDATE salary_credits SET amount_kobo = 1 WHERE id = $1`, []any{credit.ID}},
		{"delete execution", `DELETE FROM split_executions WHERE id = $1`, []any{exec.ID}},
		{"delete line", `DELETE FROM execution_lines WHERE id = $1`, []any{line.ID}},
		{"truncate lines", `TRUNCATE execution_lines, reconciliation_issues`, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.pool.Exec(f.ctx, tc.sql, tc.args...)
			wantCode(t, err, pgRestrict)
		})
	}

	got, err := f.q.GetSalaryCredit(f.ctx, credit.ID)
	must(t, err)
	if got.AmountKobo != 600_000*naira {
		t.Fatalf("credit amount changed to %d", got.AmountKobo)
	}
}
