-- +goose Up

-- One row per settled reserved-account credit. A credit is a fact: it is never
-- edited or deleted, and the provider cannot give us the same one twice.
CREATE TABLE salary_credits (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id            uuid        NOT NULL, -- FK to users is added when that table exists
    provider           text        NOT NULL CHECK (provider <> ''),
    provider_reference text        NOT NULL CHECK (provider_reference <> ''),
    amount_kobo        bigint      NOT NULL CHECK (amount_kobo > 0),
    settled_at         timestamptz NOT NULL, -- when the provider says the money was available
    created_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT salary_credits_provider_reference_key UNIQUE (provider, provider_reference)
);

-- One execution per credit: the same payment is never split twice.
CREATE TABLE split_executions (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    salary_credit_id uuid        NOT NULL REFERENCES salary_credits (id),
    source           text        NOT NULL CHECK (source IN ('automatic', 'manual')),
    status           text        NOT NULL CHECK (status IN (
        'pending', 'successful', 'partially_completed', 'failed')),
    created_at       timestamptz NOT NULL DEFAULT now(),
    completed_at     timestamptz,
    CONSTRAINT split_executions_salary_credit_key UNIQUE (salary_credit_id),
    CONSTRAINT split_executions_completed_check
        CHECK ((status = 'pending') = (completed_at IS NULL))
);

-- One row per rule evaluated. requested_kobo and available_kobo are a snapshot
-- from the allocation engine; they are what a Skipped line reports.
CREATE TABLE execution_lines (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    execution_id     uuid        NOT NULL REFERENCES split_executions (id),
    rule_id          uuid        NOT NULL, -- FK to split_rules is added when that table exists
    destination_type text        NOT NULL CHECK (destination_type IN ('wallet', 'beneficiary')),
    destination_id   uuid        NOT NULL,
    priority         smallint    NOT NULL CHECK (priority BETWEEN 1 AND 10),
    requested_kobo   bigint      NOT NULL CHECK (requested_kobo >= 0),
    available_kobo   bigint      NOT NULL CHECK (available_kobo >= 0),
    status           text        NOT NULL CHECK (status IN (
        'pending', 'successful', 'failed', 'skipped_insufficient_funds')),
    idempotency_key  text        NOT NULL CHECK (idempotency_key <> ''),
    created_at       timestamptz NOT NULL DEFAULT now(),
    completed_at     timestamptz,
    CONSTRAINT execution_lines_idempotency_key_key UNIQUE (idempotency_key),
    CONSTRAINT execution_lines_execution_rule_key UNIQUE (execution_id, rule_id),
    -- All-or-nothing: only a skipped line may ask for more than was available.
    CONSTRAINT execution_lines_funds_check
        CHECK (status = 'skipped_insufficient_funds'
               OR (requested_kobo > 0 AND requested_kobo <= available_kobo)),
    CONSTRAINT execution_lines_completed_check
        CHECK ((status = 'pending') = (completed_at IS NULL))
);

-- Credits are immutable facts. Reuses the ledger's insert-only guard.
CREATE TRIGGER salary_credits_insert_only BEFORE UPDATE OR DELETE OR TRUNCATE ON salary_credits
    FOR EACH STATEMENT EXECUTE FUNCTION reject_ledger_change();

-- +goose StatementBegin
CREATE FUNCTION reject_history_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% on % is not allowed: execution history is never erased', TG_OP, TG_TABLE_NAME
        USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER split_executions_no_delete BEFORE DELETE OR TRUNCATE ON split_executions
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();
CREATE TRIGGER execution_lines_no_delete BEFORE DELETE OR TRUNCATE ON execution_lines
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- Final states never regress. A final row is frozen; a pending row may only
-- move forward. Backstop for the Go state machine and for raw SQL.
-- +goose StatementBegin
CREATE FUNCTION guard_execution_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.salary_credit_id IS DISTINCT FROM OLD.salary_credit_id
       OR NEW.source IS DISTINCT FROM OLD.source
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'execution % identity columns are immutable', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'split_execution_immutable';
    END IF;
    IF OLD.status <> 'pending' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'execution % is % and final; it cannot change to %', OLD.id, OLD.status, NEW.status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'split_execution_final_state';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER split_executions_guard BEFORE UPDATE ON split_executions
    FOR EACH ROW EXECUTE FUNCTION guard_execution_update();

-- +goose StatementBegin
CREATE FUNCTION guard_execution_line_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.execution_id IS DISTINCT FROM OLD.execution_id
       OR NEW.rule_id IS DISTINCT FROM OLD.rule_id
       OR NEW.destination_type IS DISTINCT FROM OLD.destination_type
       OR NEW.destination_id IS DISTINCT FROM OLD.destination_id
       OR NEW.priority IS DISTINCT FROM OLD.priority
       OR NEW.requested_kobo IS DISTINCT FROM OLD.requested_kobo
       OR NEW.available_kobo IS DISTINCT FROM OLD.available_kobo
       OR NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'execution line % identity and amount columns are immutable', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'execution_line_immutable';
    END IF;
    IF OLD.status <> 'pending' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'execution line % is % and final; it cannot change to %', OLD.id, OLD.status, NEW.status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'execution_line_final_state';
    END IF;
    -- Skipped is decided when the line is created; it is never a later outcome.
    IF OLD.status = 'pending' AND NEW.status = 'skipped_insufficient_funds' THEN
        RAISE EXCEPTION 'execution line % cannot move from pending to skipped', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'execution_line_final_state';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER execution_lines_guard BEFORE UPDATE ON execution_lines
    FOR EACH ROW EXECUTE FUNCTION guard_execution_line_update();

-- +goose Down
DROP TABLE execution_lines;
DROP TABLE split_executions;
DROP TABLE salary_credits;
DROP FUNCTION guard_execution_line_update();
DROP FUNCTION guard_execution_update();
DROP FUNCTION reject_history_delete();
