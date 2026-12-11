-- name: ListNotifications :many
SELECT id, kind, title, body, read_at, created_at
  FROM in_app_notifications
 WHERE user_id = $1::uuid AND (NOT $2::boolean OR read_at IS NULL)
 ORDER BY created_at DESC, id DESC
 LIMIT $3 OFFSET $4;

-- name: CountUnreadNotifications :one
SELECT count(*) FROM in_app_notifications WHERE user_id = $1::uuid AND read_at IS NULL;

-- name: MarkNotificationRead :execrows
UPDATE in_app_notifications SET read_at = COALESCE(read_at, now())
 WHERE id = $1::uuid AND user_id = $2::uuid;
