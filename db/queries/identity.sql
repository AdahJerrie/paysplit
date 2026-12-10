-- name: InsertUser :one
-- ON CONFLICT DO NOTHING returns no row for an email that already exists, so
-- two racing registrations cannot both win and neither errors.
INSERT INTO users (first_name, last_name, email, password_hash)
VALUES (sqlc.arg('first_name'), sqlc.arg('last_name'), sqlc.arg('email'), sqlc.arg('password_hash'))
ON CONFLICT ON CONSTRAINT users_email_key DO NOTHING
RETURNING *;

-- name: GetUserByEmail :one
SELECT * FROM users WHERE email = $1;

-- name: GetUserByID :one
SELECT * FROM users WHERE id = $1;

-- name: MarkEmailVerified :exec
UPDATE users SET email_verified_at = COALESCE(email_verified_at, now()), updated_at = now() WHERE id = $1;

-- name: SetUserPassword :exec
UPDATE users SET password_hash = sqlc.arg('password_hash'), updated_at = now() WHERE id = sqlc.arg('id');

-- name: InvalidateUserTokens :exec
-- A newer link replaces older unused ones of the same purpose.
UPDATE user_tokens SET used_at = now()
 WHERE user_id = sqlc.arg('user_id') AND purpose = sqlc.arg('purpose') AND used_at IS NULL;

-- name: InsertUserToken :one
INSERT INTO user_tokens (user_id, purpose, token_hash, expires_at)
VALUES (sqlc.arg('user_id'), sqlc.arg('purpose'), sqlc.arg('token_hash'),
        now() + make_interval(secs => sqlc.arg('ttl_seconds')::float8))
RETURNING id;

-- name: ConsumeUserToken :one
-- Single use and unexpired, decided by one UPDATE so two requests cannot both
-- win. Expiry is measured on the database clock.
UPDATE user_tokens SET used_at = now()
 WHERE token_hash = sqlc.arg('token_hash') AND purpose = sqlc.arg('purpose')
   AND used_at IS NULL AND expires_at > now()
RETURNING user_id;

-- name: InsertSession :one
INSERT INTO sessions (user_id, token_hash, expires_at)
VALUES (sqlc.arg('user_id'), sqlc.arg('token_hash'), now() + make_interval(secs => sqlc.arg('ttl_seconds')::float8))
RETURNING id, expires_at;

-- name: GetActiveSession :one
SELECT s.id, s.user_id, (u.email_verified_at IS NOT NULL)::boolean AS email_verified
  FROM sessions s JOIN users u ON u.id = s.user_id
 WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > now();

-- name: RevokeSession :exec
UPDATE sessions SET revoked_at = now() WHERE token_hash = $1 AND revoked_at IS NULL;

-- name: RevokeUserSessions :exec
UPDATE sessions SET revoked_at = now() WHERE user_id = $1 AND revoked_at IS NULL;

-- name: InsertAudit :exec
INSERT INTO audit_log (actor_id, action, metadata)
VALUES (sqlc.narg('actor_id')::uuid, sqlc.arg('action'), sqlc.arg('metadata'));

-- name: RateLimitHit :one
-- Fixed window per key on the database clock: the first hit after the window
-- has passed starts a new one. Returns the hits in the current window.
INSERT INTO rate_limits (key, window_start, hits)
VALUES (sqlc.arg('key'), now(), 1)
ON CONFLICT (key) DO UPDATE SET
    hits = CASE WHEN rate_limits.window_start + make_interval(secs => sqlc.arg('window_seconds')::float8) <= now()
                THEN 1 ELSE rate_limits.hits + 1 END,
    window_start = CASE WHEN rate_limits.window_start + make_interval(secs => sqlc.arg('window_seconds')::float8) <= now()
                THEN now() ELSE rate_limits.window_start END
RETURNING hits;
