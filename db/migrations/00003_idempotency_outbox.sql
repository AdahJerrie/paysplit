-- +goose Up

-- Every webhook, exactly once. (provider, event_id) is the idempotency key for
-- inbound events: a replay finds its row and is acknowledged without work.
-- The row is claimed, worked and finished in the same transaction as the
-- ledger change it causes, so "processed" always means the change committed.
-- A failed attempt rolls the row back with everything else; a separate small
-- transaction then records status 'failed' so the problem stays visible.
CREATE TABLE webhook_inbox (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    provider      text        NOT NULL CHECK (provider IN ('monnify', 'bytid')),
    event_id      text        NOT NULL CHECK (event_id <> ''),
    event_type    text        NOT NULL CHECK (event_type <> ''),
    payload       jsonb       NOT NULL,
    status        text        NOT NULL DEFAULT 'received'
        CHECK (status IN ('received', 'processed', 'ignored', 'failed')),
    error_message text        NOT NULL DEFAULT '',
    received_at   timestamptz NOT NULL DEFAULT now(),
    processed_at  timestamptz,
    CONSTRAINT webhook_inbox_event_key UNIQUE (provider, event_id),
    CONSTRAINT webhook_inbox_processed_check
        CHECK ((status IN ('processed', 'ignored')) = (processed_at IS NOT NULL))
);

-- Work to do after a commit, written in the same transaction as the change
-- that needs it. idempotency_key is UNIQUE so enqueueing twice is one message.
-- next_attempt_at doubles as the lease for an in_flight message: a worker that
-- crashed mid-send is reclaimed once the lease has passed.
CREATE TABLE outbox_messages (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    topic           text        NOT NULL CHECK (topic IN (
        'disbursement.transfer', 'email.send', 'notification.in_app')),
    idempotency_key text        NOT NULL CHECK (idempotency_key <> ''),
    payload         jsonb       NOT NULL,
    status          text        NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending', 'in_flight', 'completed', 'failed')),
    attempts        integer     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    last_error      text        NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    completed_at    timestamptz,
    CONSTRAINT outbox_messages_idempotency_key_key UNIQUE (idempotency_key),
    CONSTRAINT outbox_messages_completed_check
        CHECK ((status IN ('completed', 'failed')) = (completed_at IS NOT NULL))
);

-- The worker's claim query scans only what is still open.
CREATE INDEX outbox_messages_due_idx ON outbox_messages (next_attempt_at)
    WHERE status IN ('pending', 'in_flight');

CREATE TABLE in_app_notifications (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid        NOT NULL, -- FK to users is added when that table exists
    kind       text        NOT NULL CHECK (kind IN (
        'salary_received', 'split_executed', 'insufficient_funds',
        'transfer_retrying', 'transfer_failed', 'kyc_status')),
    title      text        NOT NULL,
    body       text        NOT NULL,
    metadata   jsonb       NOT NULL DEFAULT '{}',
    read_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX in_app_notifications_user_idx ON in_app_notifications (user_id, created_at DESC);

-- Final rows are frozen. Inbox and outbox history is evidence; only the
-- forward moves the code makes are allowed.
-- +goose StatementBegin
CREATE FUNCTION guard_webhook_inbox_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.provider IS DISTINCT FROM OLD.provider
       OR NEW.event_id IS DISTINCT FROM OLD.event_id
       OR NEW.event_type IS DISTINCT FROM OLD.event_type
       OR NEW.payload IS DISTINCT FROM OLD.payload
       OR NEW.received_at IS DISTINCT FROM OLD.received_at THEN
        RAISE EXCEPTION 'webhook inbox row % identity columns are immutable', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'webhook_inbox_immutable';
    END IF;
    IF OLD.status IN ('processed', 'ignored') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'webhook inbox row % is % and final', OLD.id, OLD.status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'webhook_inbox_final_state';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER webhook_inbox_guard BEFORE UPDATE ON webhook_inbox
    FOR EACH ROW EXECUTE FUNCTION guard_webhook_inbox_update();

-- +goose StatementBegin
CREATE FUNCTION guard_outbox_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.topic IS DISTINCT FROM OLD.topic
       OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key
       OR NEW.payload IS DISTINCT FROM OLD.payload
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbox message % identity columns are immutable', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'outbox_immutable';
    END IF;
    IF OLD.status IN ('completed', 'failed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'outbox message % is % and final', OLD.id, OLD.status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'outbox_final_state';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER outbox_messages_guard BEFORE UPDATE ON outbox_messages
    FOR EACH ROW EXECUTE FUNCTION guard_outbox_update();

-- Nothing here is ever deleted by the application.
CREATE TRIGGER webhook_inbox_no_delete BEFORE DELETE OR TRUNCATE ON webhook_inbox
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();
CREATE TRIGGER outbox_messages_no_delete BEFORE DELETE OR TRUNCATE ON outbox_messages
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- The provider transfer reference of a line: 'ps_' + first 32 hex of
-- sha256(idempotency_key) (35 chars, under the provider's 64). It must match
-- split.TransferReference byte for byte (a Go test pins one vector). Webhooks
-- name a transfer by this reference, so it is indexed and unique.
-- Declared IMMUTABLE so it can be indexed: convert_to is only STABLE because
-- it depends on the encoding, and this function always asks for UTF8.
-- +goose StatementBegin
CREATE FUNCTION transfer_reference(idempotency_key text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $$ SELECT 'ps_' || substr(encode(sha256(convert_to(idempotency_key, 'UTF8')), 'hex'), 1, 32) $$;
-- +goose StatementEnd

CREATE UNIQUE INDEX execution_lines_transfer_reference_key
    ON execution_lines (transfer_reference(idempotency_key));

-- +goose Down
DROP INDEX execution_lines_transfer_reference_key;
DROP FUNCTION transfer_reference(text);
DROP TABLE in_app_notifications;
DROP TABLE outbox_messages;
DROP TABLE webhook_inbox;
DROP FUNCTION guard_outbox_update();
DROP FUNCTION guard_webhook_inbox_update();
