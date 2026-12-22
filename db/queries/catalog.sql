-- name: LockUserCatalog :one
-- NO KEY UPDATE serialises one user's catalog changes without blocking
-- inserts elsewhere that only reference the user row (audit, KYC, sessions).
SELECT id FROM users WHERE id = $1 FOR NO KEY UPDATE;

-- name: InsertWallet :one
INSERT INTO wallets (id, user_id, name, category, target_kobo, description)
VALUES (sqlc.arg('id'), sqlc.arg('user_id'), sqlc.arg('name'), sqlc.arg('category'), sqlc.narg('target_kobo'), sqlc.arg('description'))
RETURNING *;

-- name: GetWallet :one
SELECT * FROM wallets WHERE id = $1 AND deleted_at IS NULL;

-- name: ListWalletsWithBalance :many
SELECT w.*,
       (COALESCE(sum(p.amount_kobo) FILTER (WHERE p.direction = 'credit'), 0)
      - COALESCE(sum(p.amount_kobo) FILTER (WHERE p.direction = 'debit'), 0))::bigint AS balance_kobo
  FROM wallets w
  LEFT JOIN postings p ON p.account_id = w.id
 WHERE w.user_id = $1 AND w.deleted_at IS NULL
 GROUP BY w.id
 ORDER BY w.created_at, w.id;

-- name: UpdateWallet :exec
UPDATE wallets
   SET name = sqlc.arg('name'), category = sqlc.arg('category'), target_kobo = sqlc.narg('target_kobo'),
       description = sqlc.arg('description'), updated_at = now()
 WHERE id = sqlc.arg('id') AND deleted_at IS NULL;

-- name: SoftDeleteWallet :exec
UPDATE wallets SET deleted_at = now(), updated_at = now() WHERE id = $1 AND deleted_at IS NULL;

-- name: InsertBeneficiary :exec
INSERT INTO beneficiaries (id, user_id, name, category, bank_code, bank_name, account_number_enc, account_last4, account_name, narration)
VALUES (sqlc.arg('id'), sqlc.arg('user_id'), sqlc.arg('name'), sqlc.arg('category'), sqlc.arg('bank_code'), sqlc.arg('bank_name'),
        sqlc.arg('account_number_enc'), sqlc.arg('account_last4'), sqlc.arg('account_name'), sqlc.arg('narration'));

-- name: GetBeneficiary :one
SELECT * FROM beneficiaries WHERE id = $1 AND deleted_at IS NULL;

-- name: ListBeneficiaries :many
SELECT * FROM beneficiaries WHERE user_id = $1 AND deleted_at IS NULL ORDER BY created_at, id;

-- name: UpdateBeneficiary :exec
-- A NULL account_number_enc / account_last4 keeps the stored number.
UPDATE beneficiaries
   SET name = sqlc.arg('name'), category = sqlc.arg('category'), bank_code = sqlc.arg('bank_code'),
       bank_name = sqlc.arg('bank_name'), account_name = sqlc.arg('account_name'), narration = sqlc.arg('narration'),
       account_number_enc = COALESCE(sqlc.narg('account_number_enc'), account_number_enc),
       account_last4 = COALESCE(sqlc.narg('account_last4'), account_last4),
       updated_at = now()
 WHERE id = sqlc.arg('id') AND deleted_at IS NULL;

-- name: SoftDeleteBeneficiary :exec
UPDATE beneficiaries SET deleted_at = now(), updated_at = now() WHERE id = $1 AND deleted_at IS NULL;

-- name: BeneficiaryHasPendingTransfer :one
SELECT EXISTS (
    SELECT 1 FROM execution_lines
     WHERE destination_type = 'beneficiary' AND destination_id = $1 AND status = 'pending'
) AS pending;

-- name: ResolveBeneficiary :one
-- Deleted beneficiaries still resolve: a line created before the delete must
-- stay sendable. Only the owner's rows match.
SELECT bank_code, account_number_enc, account_name FROM beneficiaries WHERE id = $1 AND user_id = $2;

-- name: InsertRule :one
INSERT INTO split_rules (user_id, name, wallet_id, beneficiary_id, method, amount_kobo, bps, priority, status)
VALUES (sqlc.arg('user_id'), sqlc.arg('name'), sqlc.narg('wallet_id'), sqlc.narg('beneficiary_id'), sqlc.arg('method'),
        sqlc.narg('amount_kobo'), sqlc.narg('bps'), sqlc.arg('priority'), sqlc.arg('status'))
RETURNING *;

-- name: GetRule :one
SELECT * FROM split_rules WHERE id = $1 AND deleted_at IS NULL;

-- name: ListRules :many
SELECT * FROM split_rules WHERE user_id = $1 AND deleted_at IS NULL ORDER BY created_at, id;

-- name: ListRuleRuns :many
-- The latest times a rule was evaluated for one of this user's credits, newest
-- first. Runs outlive the rule: deleting a rule never removes them. A skipped
-- line moved no money, so it has no transaction id.
SELECT l.id, l.execution_id, c.id AS credit_id, l.status, l.skip_reason, l.requested_kobo, l.available_kobo,
       COALESCE(l.completed_at, l.created_at)::timestamptz AS at
  FROM execution_lines l
  JOIN split_executions e ON e.id = l.execution_id
  JOIN salary_credits c ON c.id = e.salary_credit_id AND c.user_id = sqlc.arg('user_id')
 WHERE l.rule_id = sqlc.arg('rule_id')
 ORDER BY COALESCE(l.completed_at, l.created_at) DESC, l.id DESC
 LIMIT sqlc.arg('row_limit');

-- name: UpdateRule :exec
UPDATE split_rules
   SET name = sqlc.arg('name'), method = sqlc.arg('method'), amount_kobo = sqlc.narg('amount_kobo'),
       bps = sqlc.narg('bps'), priority = sqlc.arg('priority'), status = sqlc.arg('status'), updated_at = now()
 WHERE id = sqlc.arg('id') AND deleted_at IS NULL;

-- name: SoftDeleteRule :exec
UPDATE split_rules SET deleted_at = now(), updated_at = now() WHERE id = $1 AND deleted_at IS NULL;

-- name: ListActiveRules :many
SELECT r.id, r.name, r.wallet_id, r.beneficiary_id, r.method, r.amount_kobo, r.bps, r.priority, r.created_at,
       COALESCE(w.name, b.name)::text AS label
  FROM split_rules r
  LEFT JOIN wallets w ON w.id = r.wallet_id
  LEFT JOIN beneficiaries b ON b.id = r.beneficiary_id
 WHERE r.user_id = $1 AND r.status = 'active' AND r.deleted_at IS NULL
 ORDER BY r.priority, r.created_at, r.id;

-- name: GetLastSalaryKobo :one
SELECT amount_kobo FROM salary_credits WHERE user_id = $1 AND provider <> 'paysplit' ORDER BY settled_at DESC, created_at DESC, id DESC LIMIT 1;
