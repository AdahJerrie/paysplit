-- name: InsertSalaryCredit :one
-- A repeated (provider, provider_reference) violates salary_credits_provider_reference_key.
INSERT INTO salary_credits (user_id, provider, provider_reference, amount_kobo, settled_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: GetSalaryCredit :one
SELECT * FROM salary_credits WHERE id = $1;

-- name: GetSalaryCreditByProviderReference :one
SELECT * FROM salary_credits WHERE provider = $1 AND provider_reference = $2;

-- name: InsertExecution :one
-- A second execution for one credit violates split_executions_salary_credit_key.
-- completed_at must be NULL exactly when status is 'pending'.
INSERT INTO split_executions (salary_credit_id, source, status, completed_at)
VALUES ($1, $2, $3, sqlc.narg('completed_at'))
RETURNING *;

-- name: GetExecution :one
SELECT * FROM split_executions WHERE id = $1;

-- name: GetExecutionByCredit :one
SELECT * FROM split_executions WHERE salary_credit_id = $1;

-- name: UpdateExecutionStatus :one
-- Compare-and-set: only a pending execution moves. No row back (pgx.ErrNoRows)
-- means it is already final: the caller reads it and decides if that is a replay.
UPDATE split_executions
   SET status = $2, completed_at = $3
 WHERE id = $1 AND status = 'pending'
RETURNING *;

-- name: InsertExecutionLine :one
-- idempotency_key must be deterministic (split.LineIdempotencyKey).
INSERT INTO execution_lines (
    execution_id, rule_id, destination_type, destination_id, priority,
    requested_kobo, available_kobo, status, idempotency_key, completed_at, skip_reason)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, sqlc.narg('completed_at'), sqlc.narg('skip_reason'))
RETURNING *;

-- name: ListExecutionLines :many
SELECT * FROM execution_lines
 WHERE execution_id = $1
 ORDER BY priority, created_at, id;

-- name: GetExecutionLineByIdempotencyKey :one
SELECT * FROM execution_lines WHERE idempotency_key = $1;

-- name: ReverseExecutionLine :one
-- Compare-and-set for the one move out of a final status (FR-27): a provider
-- took back a transfer it had paid. completed_at is left as it was.
UPDATE execution_lines
   SET status = 'reversed'
 WHERE id = $1 AND status = 'successful'
RETURNING id;

-- name: UpdateExecutionLineStatus :one
-- Compare-and-set, as UpdateExecutionStatus. Only pending -> successful|failed.
UPDATE execution_lines
   SET status = $2, completed_at = $3
 WHERE id = $1 AND status = 'pending'
RETURNING *;

-- name: LockExecution :one
-- Serialises the settlement of one execution's lines: the second settler waits
-- here, then sees the first one's result when it re-reads the line.
SELECT * FROM split_executions WHERE id = $1 FOR UPDATE;

-- name: GetExecutionLineByTransferReference :one
-- transfer_reference() is the same function as split.TransferReference and is
-- backed by a unique index.
SELECT * FROM execution_lines WHERE transfer_reference(idempotency_key) = $1;

-- name: ListExecutionLineStatuses :many
SELECT status FROM execution_lines WHERE execution_id = $1;

-- name: InsertSalaryCreditIfNew :one
-- No row back (pgx.ErrNoRows) means the provider reference was already
-- credited. Unlike InsertSalaryCredit this does not abort the transaction.
INSERT INTO salary_credits (user_id, provider, provider_reference, amount_kobo, settled_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT ON CONSTRAINT salary_credits_provider_reference_key DO NOTHING
RETURNING *;
