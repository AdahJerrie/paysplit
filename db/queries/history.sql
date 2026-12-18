-- name: ListHistoryCredits :many
-- The user's credits, newest first, with the execution if one exists.
SELECT c.id, c.amount_kobo, c.settled_at,
       e.id AS execution_id, e.status AS execution_status, e.source AS execution_source
  FROM salary_credits c
  LEFT JOIN split_executions e ON e.salary_credit_id = c.id
 WHERE c.user_id = $1::uuid
 ORDER BY c.settled_at DESC, c.id DESC
 LIMIT $2 OFFSET $3;

-- name: ListHistoryLines :many
-- Lines of the given executions, only if the credit belongs to the user. A rule
-- or destination that cannot be named shows an empty name rather than hiding the line.
SELECT l.execution_id, COALESCE(r.name, '')::text AS rule_name, l.destination_type,
       COALESCE(w.name, b.name, '')::text AS destination_name,
       l.priority, l.requested_kobo, l.available_kobo, l.status, l.completed_at, l.skip_reason
  FROM execution_lines l
  JOIN split_executions e ON e.id = l.execution_id
  JOIN salary_credits c ON c.id = e.salary_credit_id AND c.user_id = $1::uuid
  LEFT JOIN split_rules r ON r.id = l.rule_id
  LEFT JOIN wallets w ON l.destination_type = 'wallet' AND w.id = l.destination_id
  LEFT JOIN beneficiaries b ON l.destination_type = 'beneficiary' AND b.id = l.destination_id
 WHERE l.execution_id = ANY(($2::text[])::uuid[])
 ORDER BY l.execution_id, l.priority, l.created_at, l.id;

-- name: ListUnsplitCredits :many
-- Credits with no execution yet, oldest first: what Run Now can split.
SELECT c.id, c.amount_kobo, c.settled_at
  FROM salary_credits c
  LEFT JOIN split_executions e ON e.salary_credit_id = c.id
 WHERE c.user_id = $1::uuid AND e.id IS NULL
 ORDER BY c.settled_at, c.id;

-- name: SalaryAccountBalance :one
-- The user's salary ledger account: credits minus debits.
SELECT (COALESCE(sum(p.amount_kobo) FILTER (WHERE p.direction = 'credit'), 0)
      - COALESCE(sum(p.amount_kobo) FILTER (WHERE p.direction = 'debit'), 0))::bigint AS balance_kobo
  FROM ledger_accounts a
  LEFT JOIN postings p ON p.account_id = a.id
 WHERE a.user_id = $1::uuid AND a.kind = 'salary';

-- name: WalletsTotalBalance :one
SELECT (COALESCE(sum(p.amount_kobo) FILTER (WHERE p.direction = 'credit'), 0)
      - COALESCE(sum(p.amount_kobo) FILTER (WHERE p.direction = 'debit'), 0))::bigint AS balance_kobo
  FROM wallets w
  LEFT JOIN postings p ON p.account_id = w.id
 WHERE w.user_id = $1::uuid AND w.deleted_at IS NULL;
