-- +goose Up
CREATE TABLE user_profiles (
    user_id            uuid PRIMARY KEY REFERENCES users (id),
    country            text        NOT NULL CHECK (country ~ '^[A-Z]{2}$'),
    phone              text        NOT NULL CHECK (phone ~ '^\+[1-9][0-9]{7,14}$'),
    expected_salary_day smallint   CHECK (expected_salary_day BETWEEN 1 AND 31),
    updated_at         timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE user_profiles;
