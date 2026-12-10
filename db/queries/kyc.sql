-- name: InsertKYCProfileIfAbsent :one
-- Returns the user id only when this call created the row.
INSERT INTO kyc_profiles (user_id) VALUES ($1)
ON CONFLICT (user_id) DO NOTHING
RETURNING user_id;

-- name: GetKYCProfile :one
SELECT * FROM kyc_profiles WHERE user_id = $1;

-- name: LockKYCProfile :one
-- Holds the row until the transaction ends, so two events for one user take turns.
SELECT * FROM kyc_profiles WHERE user_id = $1 FOR UPDATE;

-- name: UpdateKYCProfile :exec
UPDATE kyc_profiles
   SET identity_check = sqlc.arg('identity_check'), liveness_check = sqlc.arg('liveness_check'),
       status = sqlc.arg('status'), identity_ref = sqlc.arg('identity_ref'),
       liveness_ref = sqlc.arg('liveness_ref'), updated_at = now()
 WHERE user_id = sqlc.arg('user_id');
