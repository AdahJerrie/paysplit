-- +goose Up

-- Things the books and the provider disagree about, or that need a person.
-- The reconciler records one row per (kind, reference) and never acts on a
-- mismatch itself: a repeat sweep finds the row and does nothing, so a problem
-- that stays open does not flood the table.
CREATE TABLE reconciliation_issues (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind          text        NOT NULL CHECK (kind IN (
        'transfer_stuck_pending',   -- provider still says pending long after the send
        'unknown_to_provider',      -- we handed a transfer over but the provider has no record
        'conflicting_outcome',      -- provider's answer contradicts a final line
        'reversed_by_provider',     -- status check reports a reversal
        'reversed_disbursement')),  -- a REVERSED_DISBURSEMENT webhook arrived
    reference     text        NOT NULL CHECK (reference <> ''),
    line_id       uuid        REFERENCES execution_lines (id),
    detail        text        NOT NULL DEFAULT '',
    status        text        NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'resolved')),
    created_at    timestamptz NOT NULL DEFAULT now(),
    resolved_at   timestamptz,
    resolved_note text        NOT NULL DEFAULT '',
    CONSTRAINT reconciliation_issues_kind_reference_key UNIQUE (kind, reference),
    CONSTRAINT reconciliation_issues_resolved_check
        CHECK ((status = 'resolved') = (resolved_at IS NOT NULL))
);

CREATE INDEX reconciliation_issues_open_idx ON reconciliation_issues (created_at) WHERE status = 'open';

-- An issue's identity never changes and a resolved one is final. It is the
-- evidence of what was found; only open -> resolved is allowed.
-- +goose StatementBegin
CREATE FUNCTION guard_reconciliation_issue_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.kind IS DISTINCT FROM OLD.kind
       OR NEW.reference IS DISTINCT FROM OLD.reference
       OR NEW.line_id IS DISTINCT FROM OLD.line_id
       OR NEW.detail IS DISTINCT FROM OLD.detail
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'reconciliation issue % identity columns are immutable', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'reconciliation_issue_immutable';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'reconciliation issue % is resolved and final', OLD.id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'reconciliation_issue_final_state';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER reconciliation_issues_guard BEFORE UPDATE ON reconciliation_issues
    FOR EACH ROW EXECUTE FUNCTION guard_reconciliation_issue_update();

CREATE TRIGGER reconciliation_issues_no_delete BEFORE DELETE OR TRUNCATE ON reconciliation_issues
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- +goose Down
DROP TABLE reconciliation_issues;
DROP FUNCTION guard_reconciliation_issue_update();
