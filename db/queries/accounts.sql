-- name: GetUserAccountID :one
-- For kind 'salary' or 'in_flight' only: each user has exactly one of each.
SELECT id FROM ledger_accounts
 WHERE user_id = sqlc.arg('user_id')::uuid AND kind = sqlc.arg('kind')::text;

-- name: GetUserWalletAccountID :one
-- A wallet's id is its ledger account id. A deleted wallet no longer receives money.
SELECT a.id FROM ledger_accounts a
 WHERE a.id = $1 AND a.user_id = sqlc.arg('user_id')::uuid AND a.kind = 'wallet'
   AND NOT EXISTS (SELECT 1 FROM wallets w WHERE w.id = a.id AND w.deleted_at IS NOT NULL);
