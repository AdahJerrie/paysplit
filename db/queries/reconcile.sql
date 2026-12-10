-- name: ListStalePendingTransfers :many
-- Pending beneficiary lines older than min_age_seconds, with the state of the
-- outbox message that sends them. Age is measured by the database's clock.
-- Keyset-paged by id, so a few long-stuck lines can never starve the rest.
SELECT l.id AS line_id, l.execution_id, c.user_id,
       transfer_reference(l.idempotency_key) AS reference,
       l.requested_kobo,
       EXTRACT(EPOCH FROM (now() - l.created_at))::float8 AS age_seconds,
       COALESCE(m.status, '')::text AS message_status
  FROM execution_lines l
  JOIN split_executions e ON e.id = l.execution_id
  JOIN salary_credits c ON c.id = e.salary_credit_id
  LEFT JOIN outbox_messages m ON m.idempotency_key = l.idempotency_key
 WHERE l.status = 'pending'
   AND l.destination_type = 'beneficiary'
   AND l.created_at <= now() - sqlc.arg('min_age_seconds')::float8 * interval '1 second'
   AND l.id > sqlc.arg('after_id')::uuid
 ORDER BY l.id
 LIMIT sqlc.arg('row_limit')::int;

-- name: InsertReconciliationIssue :exec
-- One row per (kind, reference); a repeat is a no-op.
INSERT INTO reconciliation_issues (kind, reference, line_id, detail)
VALUES (sqlc.arg('kind'), sqlc.arg('reference'), sqlc.narg('line_id')::uuid, sqlc.arg('detail'))
ON CONFLICT ON CONSTRAINT reconciliation_issues_kind_reference_key DO NOTHING;

-- name: ListUnreportedReversals :many
-- REVERSED_DISBURSEMENT webhooks stored as ignored (from before reversals were
-- handled) that have no issue yet. Handled ones are 'processed' and are not
-- listed. The event id is '<event type>:<our reference>'.
SELECT i.event_id, split_part(i.event_id, ':', 2)::text AS reference
  FROM webhook_inbox i
 WHERE i.provider = 'monnify'
   AND i.event_type = 'REVERSED_DISBURSEMENT'
   AND i.status = 'ignored'
   AND NOT EXISTS (
        SELECT 1 FROM reconciliation_issues r
         WHERE r.kind = 'reversed_disbursement'
           AND r.reference = split_part(i.event_id, ':', 2))
 ORDER BY i.received_at
 LIMIT sqlc.arg('row_limit')::int;

-- name: ListOpenReconciliationIssues :many
SELECT * FROM reconciliation_issues WHERE status = 'open' ORDER BY created_at, id;
