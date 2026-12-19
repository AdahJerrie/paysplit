-- +goose Up

-- 00017 refused a posting whose journal was not created in the current
-- transaction, by comparing the journal's created_at with transaction_timestamp().
-- That also refuses a restore: pg_dump carries the original created_at, row
-- triggers fire during COPY, and so loading a backup into a fresh database
-- failed unless somebody knew to disable the trigger first.
--
-- Compare the posting's own created_at with its journal's instead. Both default
-- to now(), which is the transaction's start time, so postings written with
-- their journal match, and a restore matches because it carries both original
-- values. A posting added to a settled journal later gets now(), which cannot
-- equal that journal's older timestamp, so the guard still holds.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION reject_late_posting() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    born timestamptz;
BEGIN
    SELECT created_at INTO born FROM journals WHERE id = NEW.journal_id;
    IF born IS NULL OR born <> NEW.created_at THEN
        RAISE EXCEPTION 'journal % was written at %, this posting at %: a posting belongs to the journal it was written with',
            NEW.journal_id, born, NEW.created_at
            USING ERRCODE = 'restrict_violation', CONSTRAINT = 'posting_joins_open_journal';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION reject_late_posting() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    born timestamptz;
BEGIN
    SELECT created_at INTO born FROM journals WHERE id = NEW.journal_id;
    IF born IS NULL OR born <> transaction_timestamp() THEN
        RAISE EXCEPTION 'journal % was committed already: its postings cannot be added to', NEW.journal_id
            USING ERRCODE = 'restrict_violation', CONSTRAINT = 'posting_joins_open_journal';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
