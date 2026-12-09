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
    requested_kobo, available_kobo, status, idempotency_key, completed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, sqlc.narg('completed_at'))
RETURNING *;

-- name: ListExecutionLines :many
SELECT * FROM execution_lines
 WHERE execution_id = $1
 ORDER BY priority, created_at, id;

-- name: GetExecutionLineByIdempotencyKey :one
SELECT * FROM execution_lines WHERE idempotency_key = $1;

-- name: UpdateExecutionLineStatus :one
-- Compare-and-set, as UpdateExecutionStatus. Only pending -> successful|failed.
UPDATE execution_lines
   SET status = $2, completed_at = $3
 WHERE id = $1 AND status = 'pending'
RETURNING *;
