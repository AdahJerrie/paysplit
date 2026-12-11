-- +goose Up

-- Saving a salary account now opens the user's salary and in-flight ledger
-- accounts, without which a pay-in cannot be booked. This gives the same
-- accounts to anyone who already has a salary account. Safe to run twice.
INSERT INTO ledger_accounts (user_id, kind, normal)
SELECT s.user_id, k, 'liability'
  FROM salary_accounts s
 CROSS JOIN unnest(ARRAY['salary', 'in_flight']::text[]) AS k
ON CONFLICT (user_id, kind) WHERE kind IN ('salary', 'in_flight') DO NOTHING;

-- +goose Down
-- Ledger accounts are insert-only history, so there is nothing to undo.
SELECT 1;
