-- +goose Up

-- Guard 1: a posting may only join a journal that is being written now.
--
-- The ledger is already insert-only, and every journal must balance. Together
-- those stop a journal being edited or deleted, but not a *balanced pair* of
-- postings being added to a journal that was committed long ago: the deferred
-- balance check recomputes the journal and still finds zero. That would change
-- what a settled transaction says. A journal's postings are written in the same
-- transaction as the journal itself, so anything else is refused. now() is the
-- transaction's start time, which is what journals.created_at defaults to.
-- +goose StatementBegin
CREATE FUNCTION reject_late_posting() RETURNS trigger LANGUAGE plpgsql AS $$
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

CREATE TRIGGER postings_join_open_journal BEFORE INSERT ON postings
    FOR EACH ROW EXECUTE FUNCTION reject_late_posting();

-- Guard 2: an account PaySplit holds for a user may never go below zero.
--
-- salary, wallet and in_flight are what PaySplit owes one person. A negative
-- balance would mean the person owes PaySplit money, which no flow in the
-- product can produce: it would be a bug in the split, a reversal or Run Now.
-- The platform's own accounts (psp_clearing, provider_fees) are not covered;
-- clearing swings either way by design and fees only rise.
--
-- Deferred, so a transaction may take money out and put it back before it
-- commits. Only a debit can make a balance negative, so a credit returns at
-- once.
-- +goose StatementBegin
CREATE FUNCTION check_account_not_overdrawn() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    owner uuid;
    side  text;
    bal   bigint;
BEGIN
    IF NEW.direction = 'credit' THEN
        RETURN NULL;
    END IF;
    SELECT user_id, normal INTO owner, side FROM ledger_accounts WHERE id = NEW.account_id;
    IF owner IS NULL OR side <> 'liability' THEN
        RETURN NULL;
    END IF;
    SELECT COALESCE(sum(CASE direction WHEN 'credit' THEN amount_kobo ELSE -amount_kobo END), 0)
      INTO bal
      FROM postings
     WHERE account_id = NEW.account_id;
    IF bal < 0 THEN
        RAISE EXCEPTION 'account % would be overdrawn (balance %)', NEW.account_id, bal
            USING ERRCODE = 'check_violation', CONSTRAINT = 'account_not_overdrawn';
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE CONSTRAINT TRIGGER postings_not_overdrawn
    AFTER INSERT ON postings
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION check_account_not_overdrawn();

-- +goose Down
DROP TRIGGER postings_not_overdrawn ON postings;
DROP TRIGGER postings_join_open_journal ON postings;
DROP FUNCTION check_account_not_overdrawn();
DROP FUNCTION reject_late_posting();
