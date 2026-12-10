-- +goose Up

-- FR-27: a provider can take back money it paid. That is a new fact with its
-- own journal (payout_reversed: PSP clearing -> salary) and its own line status,
-- never an edit of the earlier entries.
ALTER TABLE execution_lines DROP CONSTRAINT execution_lines_status_check;
ALTER TABLE execution_lines ADD CONSTRAINT execution_lines_status_check CHECK (status IN (
    'pending', 'successful', 'failed', 'skipped_insufficient_funds', 'reversed'));

ALTER TABLE journals DROP CONSTRAINT journals_event_check;
ALTER TABLE journals ADD CONSTRAINT journals_event_check CHECK (event IN (
    'pay_in', 'wallet_allocation', 'payout_started',
    'payout_confirmed', 'payout_failed', 'payout_reversed', 'wallet_to_salary'));

ALTER TABLE in_app_notifications DROP CONSTRAINT in_app_notifications_kind_check;
ALTER TABLE in_app_notifications ADD CONSTRAINT in_app_notifications_kind_check CHECK (kind IN (
    'salary_received', 'split_executed', 'insufficient_funds',
    'transfer_retrying', 'transfer_failed', 'transfer_reversed', 'kyc_status'));

-- The line guard now allows exactly one move out of a final status:
-- successful -> reversed, with nothing else about the row changed.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION guard_execution_line_update() RETURNS trigger LANGUAGE plpgsql AS $$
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
    IF OLD.status = 'successful' AND NEW.status = 'reversed' THEN
        IF NEW.completed_at IS DISTINCT FROM OLD.completed_at THEN
            RAISE EXCEPTION 'execution line % keeps its completion time when reversed', OLD.id
                USING ERRCODE = 'check_violation', CONSTRAINT = 'execution_line_final_state';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status <> 'pending' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'execution line % is % and final; it cannot change to %', OLD.id, OLD.status, NEW.status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'execution_line_final_state';
    END IF;
    -- Skipped is decided when the line is created; reversed needs a successful line first.
    IF OLD.status = 'pending' AND NEW.status IN ('skipped_insufficient_funds', 'reversed') THEN
        RAISE EXCEPTION 'execution line % cannot move from pending to %', OLD.id, NEW.status
            USING ERRCODE = 'check_violation', CONSTRAINT = 'execution_line_final_state';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- Refuses (the old checks fail) if reversed rows exist: history is not rewritten.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION guard_execution_line_update() RETURNS trigger LANGUAGE plpgsql AS $$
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

ALTER TABLE in_app_notifications DROP CONSTRAINT in_app_notifications_kind_check;
ALTER TABLE in_app_notifications ADD CONSTRAINT in_app_notifications_kind_check CHECK (kind IN (
    'salary_received', 'split_executed', 'insufficient_funds',
    'transfer_retrying', 'transfer_failed', 'kyc_status'));

ALTER TABLE journals DROP CONSTRAINT journals_event_check;
ALTER TABLE journals ADD CONSTRAINT journals_event_check CHECK (event IN (
    'pay_in', 'wallet_allocation', 'payout_started',
    'payout_confirmed', 'payout_failed', 'wallet_to_salary'));

ALTER TABLE execution_lines DROP CONSTRAINT execution_lines_status_check;
ALTER TABLE execution_lines ADD CONSTRAINT execution_lines_status_check CHECK (status IN (
    'pending', 'successful', 'failed', 'skipped_insufficient_funds'));
