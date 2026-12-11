-- name: GetUserProfile :one
SELECT country, phone, expected_salary_day FROM user_profiles WHERE user_id = $1::uuid;

-- name: UpsertUserProfile :exec
INSERT INTO user_profiles (user_id, country, phone, expected_salary_day)
VALUES ($1::uuid, $2, $3, $4)
ON CONFLICT (user_id) DO UPDATE
   SET country = EXCLUDED.country, phone = EXCLUDED.phone,
       expected_salary_day = EXCLUDED.expected_salary_day, updated_at = now();
