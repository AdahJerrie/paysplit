-- +goose Up

-- The BVN (or NIN) that passed verification, kept encrypted so the salary
-- account can be created later without asking for it again. The value is an
-- envelope made by internal/secret, bound to this user, never plain text.
-- Rows are never deleted. A user whose identity has not passed has no row.
CREATE TABLE kyc_identifiers (
    user_id    uuid        PRIMARY KEY REFERENCES users (id),
    id_type    text        NOT NULL CHECK (id_type IN ('bvn', 'nin')),
    id_enc     text        NOT NULL CHECK (id_enc LIKE 'v1:%'),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TRIGGER kyc_identifiers_no_delete BEFORE DELETE OR TRUNCATE ON kyc_identifiers
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- +goose Down
DROP TABLE kyc_identifiers;
