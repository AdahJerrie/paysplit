-- name: GetUserAccountID :one
-- For kind 'salary' or 'in_flight' only: each user has exactly one of each.
SELECT id FROM ledger_accounts
 WHERE user_id = sqlc.arg('user_id')::uuid AND kind = sqlc.arg('kind')::text;

-- name: GetUserWalletAccountID :one
-- Until the wallets table exists (Phase 8), a wallet's id is its ledger account id.
SELECT id FROM ledger_accounts
 WHERE id = $1 AND user_id = sqlc.arg('user_id')::uuid AND kind = 'wallet';
