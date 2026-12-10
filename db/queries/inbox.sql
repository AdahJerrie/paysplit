-- name: InsertWebhookInbox :exec
-- A replay inserts nothing; LockWebhookInbox then finds the existing row.
INSERT INTO webhook_inbox (provider, event_id, event_type, payload)
VALUES ($1, $2, $3, $4)
ON CONFLICT ON CONSTRAINT webhook_inbox_event_key DO NOTHING;

-- name: LockWebhookInbox :one
SELECT * FROM webhook_inbox WHERE provider = $1 AND event_id = $2 FOR UPDATE;

-- name: FinishWebhookInbox :exec
-- processed_at must be set exactly for processed and ignored.
UPDATE webhook_inbox
   SET status = $3, error_message = $4, processed_at = sqlc.narg('processed_at')
 WHERE provider = $1 AND event_id = $2;

-- name: RecordWebhookFailure :exec
-- Run in its own transaction after the work rolled back. Never touches a row
-- that is already processed or ignored.
INSERT INTO webhook_inbox (provider, event_id, event_type, payload, status, error_message)
VALUES ($1, $2, $3, $4, 'failed', $5)
ON CONFLICT ON CONSTRAINT webhook_inbox_event_key DO UPDATE
   SET status = 'failed', error_message = EXCLUDED.error_message
 WHERE webhook_inbox.status IN ('received', 'failed');
