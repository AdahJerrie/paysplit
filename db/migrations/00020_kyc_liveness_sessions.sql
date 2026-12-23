-- +goose Up

-- The liveness sessions PaySplit opened for users at the verification vendor.
-- The table is what ties a vendor session to ONE user: the user finishes only
-- the session recorded here for them, whatever a redirect or a request says.
-- A user has at most one open session; starting a new one closes the old.
-- The session's URL (it carries a secret) is never stored.
-- Rows are never deleted. A session is closed, with an outcome, never removed.
CREATE TABLE kyc_liveness_sessions (
    id                  uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id             uuid        NOT NULL REFERENCES users (id),
    provider_session_id text        NOT NULL CHECK (length(provider_session_id) BETWEEN 1 AND 100),
    created_at          timestamptz NOT NULL DEFAULT now(),
    closed_at           timestamptz,
    outcome             text        CHECK (outcome IN ('used', 'failed', 'expired', 'unusable', 'replaced')),
    CHECK ((closed_at IS NULL) = (outcome IS NULL))
);

-- A vendor session belongs to exactly one row, so it cannot be attached to a second user.
CREATE UNIQUE INDEX kyc_liveness_sessions_provider_key ON kyc_liveness_sessions (provider_session_id);
CREATE UNIQUE INDEX kyc_liveness_sessions_one_open ON kyc_liveness_sessions (user_id) WHERE closed_at IS NULL;

CREATE TRIGGER kyc_liveness_sessions_no_delete BEFORE DELETE OR TRUNCATE ON kyc_liveness_sessions
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- +goose Down
DROP TABLE kyc_liveness_sessions;
