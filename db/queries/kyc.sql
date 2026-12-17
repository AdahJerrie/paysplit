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

-- name: UpsertKYCIdentifier :exec
-- The encrypted identifier that passed verification; a later pass replaces it.
INSERT INTO kyc_identifiers (user_id, id_type, id_enc, id_hash) VALUES ($1, $2, $3, $4)
ON CONFLICT (user_id) DO UPDATE
   SET id_type = EXCLUDED.id_type, id_enc = EXCLUDED.id_enc, id_hash = EXCLUDED.id_hash, updated_at = now();

-- name: GetKYCIdentifier :one
SELECT user_id, id_type, id_enc, created_at, updated_at, id_hash FROM kyc_identifiers WHERE user_id = $1;
