-- +goose Up
CREATE TABLE ledger_accounts (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    uuid, -- FK to users is added when that table exists
    kind       text NOT NULL CHECK (kind IN ('psp_clearing', 'salary', 'wallet', 'in_flight')),
    normal     text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (normal = CASE kind WHEN 'psp_clearing' THEN 'asset' ELSE 'liability' END),
    CHECK ((kind = 'psp_clearing') = (user_id IS NULL))
);

CREATE UNIQUE INDEX ledger_accounts_one_psp
    ON ledger_accounts (kind) WHERE kind = 'psp_clearing';
CREATE UNIQUE INDEX ledger_accounts_one_per_user
    ON ledger_accounts (user_id, kind) WHERE kind IN ('salary', 'in_flight');

CREATE TABLE journals (
    id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    reference  text NOT NULL UNIQUE CHECK (reference <> ''),
    event      text NOT NULL CHECK (event IN (
        'pay_in', 'wallet_allocation', 'payout_started',
        'payout_confirmed', 'payout_failed', 'wallet_to_salary')),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE postings (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    journal_id  uuid   NOT NULL REFERENCES journals (id),
    account_id  uuid   NOT NULL REFERENCES ledger_accounts (id),
    direction   text   NOT NULL CHECK (direction IN ('debit', 'credit')),
    amount_kobo bigint NOT NULL CHECK (amount_kobo > 0),
    currency    text   NOT NULL CHECK (currency = 'NGN'),
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX postings_journal_id_idx ON postings (journal_id);
CREATE INDEX postings_account_id_idx ON postings (account_id);

-- +goose StatementBegin
CREATE FUNCTION check_journal_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    jid   uuid;
    lines bigint;
    diff  numeric;
BEGIN
    IF TG_TABLE_NAME = 'journals' THEN
        jid := NEW.id;
    ELSE
        jid := NEW.journal_id;
    END IF;

    SELECT count(*),
           COALESCE(sum(CASE direction WHEN 'debit' THEN amount_kobo ELSE -amount_kobo END), 0)
      INTO lines, diff
      FROM postings
     WHERE journal_id = jid;

    IF lines < 2 OR diff <> 0 THEN
        RAISE EXCEPTION 'journal % does not balance (postings %, difference %)', jid, lines, diff
            USING ERRCODE = 'check_violation', CONSTRAINT = 'journal_balanced';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- Deferred: checked at COMMIT, after every posting of the journal is in.
CREATE CONSTRAINT TRIGGER postings_balanced
    AFTER INSERT ON postings
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION check_journal_balanced();

-- Catches a journal committed with no postings at all.
CREATE CONSTRAINT TRIGGER journals_balanced
    AFTER INSERT ON journals
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION check_journal_balanced();

-- +goose StatementBegin
CREATE FUNCTION reject_ledger_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% on % is not allowed: the ledger is insert-only', TG_OP, TG_TABLE_NAME
        USING ERRCODE = 'restrict_violation';
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER postings_insert_only BEFORE UPDATE OR DELETE OR TRUNCATE ON postings
    FOR EACH STATEMENT EXECUTE FUNCTION reject_ledger_change();
CREATE TRIGGER journals_insert_only BEFORE UPDATE OR DELETE OR TRUNCATE ON journals
    FOR EACH STATEMENT EXECUTE FUNCTION reject_ledger_change();
CREATE TRIGGER ledger_accounts_insert_only BEFORE UPDATE OR DELETE OR TRUNCATE ON ledger_accounts
    FOR EACH STATEMENT EXECUTE FUNCTION reject_ledger_change();

-- +goose Down
DROP TABLE postings;
DROP TABLE journals;
DROP TABLE ledger_accounts;
DROP FUNCTION check_journal_balanced();
DROP FUNCTION reject_ledger_change();
