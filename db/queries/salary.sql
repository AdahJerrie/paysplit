-- name: GetSalaryAccount :one
SELECT user_id, provider, account_number, bank_code, bank_name, account_name, created_at
  FROM salary_accounts WHERE user_id = $1;

-- name: InsertSalaryAccount :one
-- Returns the row only when this call created it; a user's first account wins.
INSERT INTO salary_accounts (user_id, account_number, bank_code, bank_name, account_name, provider)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (user_id) DO NOTHING
RETURNING user_id, provider, account_number, bank_code, bank_name, account_name, created_at;

-- name: EnsureUserSalaryLedgerAccounts :exec
-- A pay-in is booked to the user's salary account and a payout moves money
-- through their in-flight account, so both must exist before money can arrive.
INSERT INTO ledger_accounts (user_id, kind, normal)
SELECT $1::uuid, k, 'liability' FROM unnest(ARRAY['salary', 'in_flight']::text[]) AS k
ON CONFLICT (user_id, kind) WHERE kind IN ('salary', 'in_flight') DO NOTHING;
