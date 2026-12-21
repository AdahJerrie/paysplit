-- name: ListTransactions :many
-- One flat list: salary credits, one row per execution line that moved or
-- tried to move money (skipped lines are not transactions), and one row per
-- move from a wallet back to the salary account. The same text id ('cr_<uuid>',
-- 'ln_<uuid>' or 'wm_<uuid>') is what the detail and receipt endpoints take.
-- A wallet move is filed under its wallet, so filtering by wallet finds it.
WITH tx AS (
  SELECT 'cr_' || c.id::text AS id, 'salary_received'::text AS type, 'successful'::text AS status,
         c.provider_reference AS reference, c.amount_kobo AS amount_kobo, c.settled_at AS occurred_at,
         'Salary received'::text AS description, ''::text AS destination_id, ''::text AS destination_name,
         c.id::text AS credit_id, ''::text AS rule_name, ''::text AS execution_id
    FROM salary_credits c
   WHERE c.user_id = $1::uuid AND c.provider <> 'paysplit'
  UNION ALL
  SELECT 'ln_' || l.id::text,
         CASE l.destination_type WHEN 'wallet' THEN 'wallet_allocation' ELSE 'beneficiary_transfer' END,
         l.status, transfer_reference(l.idempotency_key), l.requested_kobo, COALESCE(l.completed_at, l.created_at),
         (CASE l.destination_type WHEN 'wallet' THEN 'Allocation to ' ELSE 'Transfer to ' END
            || COALESCE(w.name, b.name, 'removed destination'))::text,
         l.destination_id::text, COALESCE(w.name, b.name, '')::text,
         c.id::text, COALESCE(r.name, '')::text, e.id::text
    FROM execution_lines l
    JOIN split_executions e ON e.id = l.execution_id
    JOIN salary_credits c ON c.id = e.salary_credit_id AND c.user_id = $1::uuid
    LEFT JOIN split_rules r ON r.id = l.rule_id
    LEFT JOIN wallets w ON l.destination_type = 'wallet' AND w.id = l.destination_id
    LEFT JOIN beneficiaries b ON l.destination_type = 'beneficiary' AND b.id = l.destination_id
   WHERE l.status <> 'skipped_insufficient_funds'
  UNION ALL
  SELECT 'wm_' || m.id::text, 'wallet_to_salary'::text, 'successful'::text, m.reference, m.amount_kobo, m.created_at,
         ('Moved from ' || COALESCE(w.name, 'removed wallet') || ' to salary account')::text,
         m.wallet_id::text, COALESCE(w.name, '')::text,
         ''::text, ''::text, ''::text
    FROM wallet_movements m
    LEFT JOIN wallets w ON w.id = m.wallet_id
   WHERE m.user_id = $1::uuid
)
SELECT id, type, status, reference, amount_kobo, occurred_at, description, destination_id, destination_name,
       credit_id, rule_name, execution_id
  FROM tx
 WHERE ($2::text = '' OR type = $2)
   AND ($3::text = '' OR status = $3)
   AND ($4::text = '' OR destination_id = $4)
   AND ($5::timestamptz IS NULL OR occurred_at >= $5)
   AND ($6::timestamptz IS NULL OR occurred_at < $6)
   AND ($7::text = '' OR reference ILIKE '%' || $7 || '%' ESCAPE '\' OR description ILIKE '%' || $7 || '%' ESCAPE '\')
   AND ($8::text = '' OR id = $8)
 ORDER BY occurred_at DESC, id DESC
 LIMIT $9 OFFSET $10;
