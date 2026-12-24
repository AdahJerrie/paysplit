-- name: GetNotificationPreferences :one
SELECT user_id, email_receipts, email_summaries, email_reminders, updated_at
  FROM notification_preferences WHERE user_id = $1::uuid;

-- name: UpsertNotificationPreferences :one
INSERT INTO notification_preferences (user_id, email_receipts, email_summaries, email_reminders)
VALUES ($1::uuid, $2, $3, $4)
ON CONFLICT (user_id) DO UPDATE
   SET email_receipts = EXCLUDED.email_receipts, email_summaries = EXCLUDED.email_summaries,
       email_reminders = EXCLUDED.email_reminders, updated_at = now()
RETURNING user_id, email_receipts, email_summaries, email_reminders, updated_at;

-- name: CountLoginDevices :one
SELECT count(*)::int AS n FROM login_devices WHERE user_id = $1::uuid;

-- name: TouchLoginDevice :one
-- True when this network was not known before.
INSERT INTO login_devices (user_id, fingerprint) VALUES ($1::uuid, $2)
ON CONFLICT (user_id, fingerprint) DO UPDATE SET last_seen_at = now()
RETURNING (xmax = 0)::boolean AS inserted;

-- name: PruneLoginDevices :exec
-- Keeps the newest $2 networks of a user.
DELETE FROM login_devices d
 WHERE d.user_id = $1::uuid
   AND d.fingerprint NOT IN (
       SELECT fingerprint FROM login_devices WHERE user_id = $1::uuid
        ORDER BY last_seen_at DESC, fingerprint LIMIT $2::int);

-- name: EnqueueOutboxIfNew :execrows
-- Like EnqueueOutbox, but says whether a message was added (1) or the key was
-- already there (0), so a caller can write a companion row only once.
INSERT INTO outbox_messages (topic, idempotency_key, payload)
VALUES ($1, $2, $3)
ON CONFLICT ON CONSTRAINT outbox_messages_idempotency_key_key DO NOTHING;

-- name: ReceiptLineDetails :one
-- Names for one execution line of this user, found by its idempotency key.
SELECT COALESCE(r.name, '')::text AS rule_name,
       COALESCE(w.name, b.name, '')::text AS destination_name,
       l.destination_type, l.requested_kobo
  FROM execution_lines l
  JOIN split_executions e ON e.id = l.execution_id
  JOIN salary_credits c ON c.id = e.salary_credit_id AND c.user_id = $1::uuid
  LEFT JOIN split_rules r ON r.id = l.rule_id
  LEFT JOIN wallets w ON l.destination_type = 'wallet' AND w.id = l.destination_id
  LEFT JOIN beneficiaries b ON l.destination_type = 'beneficiary' AND b.id = l.destination_id
 WHERE l.idempotency_key = $2;

-- name: ExecutionSummary :one
-- What one execution of this user did, from the lines as they are now.
SELECT e.status, c.amount_kobo AS credited_kobo,
       COALESCE(sum(l.requested_kobo) FILTER (WHERE l.status = 'successful'), 0)::bigint AS moved_kobo,
       (count(l.id) FILTER (WHERE l.status = 'successful'))::int AS paid,
       (count(l.id))::int AS total
  FROM split_executions e
  JOIN salary_credits c ON c.id = e.salary_credit_id AND c.user_id = $1::uuid
  LEFT JOIN execution_lines l ON l.execution_id = e.id
 WHERE e.id = $2::uuid
 GROUP BY e.status, c.amount_kobo;

-- name: MonthlySummaries :many
-- One row per user who was paid in [from, to): the salary received, how many
-- credits that was, and how much of it was moved out (successful lines only).
-- Keyset-paged by user id.
SELECT c.user_id, sum(c.amount_kobo)::bigint AS received_kobo, count(*)::int AS credits,
       COALESCE(sum(m.moved), 0)::bigint AS moved_kobo
  FROM salary_credits c
  LEFT JOIN LATERAL (
        SELECT sum(l.requested_kobo) AS moved
          FROM split_executions e
          JOIN execution_lines l ON l.execution_id = e.id AND l.status = 'successful'
         WHERE e.salary_credit_id = c.id) m ON true
 WHERE c.settled_at >= $1 AND c.settled_at < $2 AND c.user_id > $3::uuid
 GROUP BY c.user_id
 ORDER BY c.user_id
 LIMIT $4;

-- name: ReminderUsers :many
-- Approved users whose expected salary date is the given day. lastDay is true
-- when that day is the last of its month, which also catches days that month
-- does not have (31 in a 30-day month). Keyset-paged by user id.
SELECT p.user_id
  FROM user_profiles p
  JOIN kyc_profiles k ON k.user_id = p.user_id AND k.status = 'approved'
 WHERE (p.expected_salary_day = $1::int OR ($2::boolean AND p.expected_salary_day > $1::int))
   AND p.user_id > $3::uuid
 ORDER BY p.user_id
 LIMIT $4;
