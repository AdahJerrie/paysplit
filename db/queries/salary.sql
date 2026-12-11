-- name: GetSalaryAccount :one
SELECT user_id, provider, account_number, bank_code, bank_name, account_name, created_at
  FROM salary_accounts WHERE user_id = $1;

-- name: InsertSalaryAccount :one
-- Returns the row only when this call created it; a user's first account wins.
INSERT INTO salary_accounts (user_id, account_number, bank_code, bank_name, account_name)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (user_id) DO NOTHING
RETURNING user_id, provider, account_number, bank_code, bank_name, account_name, created_at;
