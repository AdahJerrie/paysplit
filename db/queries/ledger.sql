-- name: InsertAccount :one
INSERT INTO ledger_accounts (user_id, kind, normal)
VALUES (sqlc.narg('user_id'), sqlc.arg('kind'), sqlc.arg('normal'))
RETURNING id;

-- name: EnsurePSPAccount :exec
INSERT INTO ledger_accounts (kind, normal)
VALUES ('psp_clearing', 'asset')
ON CONFLICT DO NOTHING;

-- name: EnsureProviderFeesAccount :exec
INSERT INTO ledger_accounts (kind, normal)
VALUES ('provider_fees', 'expense')
ON CONFLICT DO NOTHING;

-- name: GetProviderFeesAccountID :one
SELECT id FROM ledger_accounts WHERE kind = 'provider_fees';

-- name: GetPSPAccountID :one
SELECT id FROM ledger_accounts WHERE kind = 'psp_clearing';

-- name: InsertJournal :one
INSERT INTO journals (reference, event)
VALUES ($1, $2)
RETURNING id;

-- name: InsertPosting :exec
INSERT INTO postings (journal_id, account_id, direction, amount_kobo, currency)
VALUES ($1, $2, $3, $4, $5);

-- name: GetAccountTotals :one
SELECT a.normal,
       COALESCE(sum(p.amount_kobo) FILTER (WHERE p.direction = 'debit'), 0)::bigint  AS debits,
       COALESCE(sum(p.amount_kobo) FILTER (WHERE p.direction = 'credit'), 0)::bigint AS credits
  FROM ledger_accounts a
  LEFT JOIN postings p ON p.account_id = a.id
 WHERE a.id = $1
 GROUP BY a.id;
