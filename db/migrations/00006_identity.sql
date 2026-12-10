-- +goose Up

-- Accounts. An email is stored lower-cased and is unique. Users are never
-- deleted: ledger accounts and history point at them by id.
CREATE TABLE users (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    first_name        text        NOT NULL CHECK (first_name <> ''),
    last_name         text        NOT NULL CHECK (last_name <> ''),
    email             text        NOT NULL CHECK (email <> '' AND email = lower(email)),
    password_hash     text        NOT NULL CHECK (password_hash <> ''),
    email_verified_at timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT users_email_key UNIQUE (email)
);

CREATE TRIGGER users_no_delete BEFORE DELETE OR TRUNCATE ON users
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- One-time links for email verification and password reset. Only the SHA-256
-- of the token is stored, so a leaked table cannot be used to verify or reset.
-- Single use: used_at is set once, atomically, by the UPDATE that consumes it.
CREATE TABLE user_tokens (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid        NOT NULL REFERENCES users (id),
    purpose    text        NOT NULL CHECK (purpose IN ('verify_email', 'reset_password')),
    token_hash bytea       NOT NULL CHECK (octet_length(token_hash) = 32),
    expires_at timestamptz NOT NULL,
    used_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT user_tokens_token_hash_key UNIQUE (token_hash)
);
CREATE INDEX user_tokens_user_purpose_idx ON user_tokens (user_id, purpose) WHERE used_at IS NULL;

-- Server-side sessions. The cookie or bearer value is random; only its SHA-256
-- is stored. Signing out or resetting a password revokes at once.
CREATE TABLE sessions (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid        NOT NULL REFERENCES users (id),
    token_hash bytea       NOT NULL CHECK (octet_length(token_hash) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    CONSTRAINT sessions_token_hash_key UNIQUE (token_hash)
);
CREATE INDEX sessions_user_idx ON sessions (user_id) WHERE revoked_at IS NULL;

-- Fixed-window counters for rate limiting, one row per key, on the database
-- clock. Keys hold hashes, never raw emails. A denied attempt still counts, so
-- this is written outside the transaction of the work it protects.
CREATE TABLE rate_limits (
    key          text        PRIMARY KEY CHECK (key <> ''),
    window_start timestamptz NOT NULL DEFAULT now(),
    hits         integer     NOT NULL CHECK (hits > 0)
);

-- Who did what, and when. Append only; metadata never holds passwords, tokens
-- or other secrets.
CREATE TABLE audit_log (
    id       bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at       timestamptz NOT NULL DEFAULT now(),
    actor_id uuid,
    action   text        NOT NULL CHECK (action <> ''),
    metadata jsonb       NOT NULL DEFAULT '{}'
);
CREATE INDEX audit_log_actor_idx ON audit_log (actor_id, id);

-- +goose StatementBegin
CREATE FUNCTION reject_audit_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% on % is not allowed: the audit log is append only', TG_OP, TG_TABLE_NAME
        USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER audit_log_append_only BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION reject_audit_change();
CREATE TRIGGER audit_log_no_truncate BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION reject_audit_change();

-- +goose Down
DROP TABLE audit_log;
DROP FUNCTION reject_audit_change();
DROP TABLE rate_limits;
DROP TABLE sessions;
DROP TABLE user_tokens;
DROP TABLE users;
