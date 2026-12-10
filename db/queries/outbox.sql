-- name: EnqueueOutbox :exec
-- A repeated idempotency_key is one message.
INSERT INTO outbox_messages (topic, idempotency_key, payload)
VALUES ($1, $2, $3)
ON CONFLICT ON CONSTRAINT outbox_messages_idempotency_key_key DO NOTHING;

-- name: ClaimOutbox :one
-- One due message, locked against other workers (SKIP LOCKED) and leased by
-- pushing next_attempt_at forward. A message whose worker died is due again
-- when its lease passes. No row back (pgx.ErrNoRows) means nothing is due.
-- Every time is the database's now(): a worker host's clock never matters.
UPDATE outbox_messages
   SET status = 'in_flight', attempts = attempts + 1,
       next_attempt_at = now() + sqlc.arg('lease_seconds')::float8 * interval '1 second'
 WHERE id = (
        SELECT m.id FROM outbox_messages m
         WHERE m.topic = ANY (sqlc.arg('topics')::text[])
           AND m.status IN ('pending', 'in_flight')
           AND m.next_attempt_at <= now()
         ORDER BY m.next_attempt_at, m.created_at
         LIMIT 1
         FOR UPDATE SKIP LOCKED)
RETURNING *;

-- name: CompleteOutbox :exec
UPDATE outbox_messages
   SET status = 'completed', completed_at = now()
 WHERE id = $1 AND status = 'in_flight';

-- name: RetryOutbox :exec
UPDATE outbox_messages
   SET status = 'pending',
       next_attempt_at = now() + sqlc.arg('delay_seconds')::float8 * interval '1 second',
       last_error = sqlc.arg('last_error')
 WHERE id = sqlc.arg('id') AND status = 'in_flight';

-- name: FailOutbox :exec
UPDATE outbox_messages
   SET status = 'failed', last_error = $2, completed_at = now()
 WHERE id = $1 AND status = 'in_flight';

-- name: GetOutboxMessageByKey :one
SELECT * FROM outbox_messages WHERE idempotency_key = $1;
