-- name: InsertInAppNotification :one
INSERT INTO in_app_notifications (user_id, kind, title, body, metadata)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: ListInAppNotifications :many
SELECT * FROM in_app_notifications WHERE user_id = $1 ORDER BY created_at DESC, id;
