-- +goose Up

-- A wallet is a ledger account with a name. Its id is the ledger account's id,
-- so the split service keeps resolving wallets exactly as before.
CREATE TABLE wallets (
    id          uuid PRIMARY KEY REFERENCES ledger_accounts (id),
    user_id     uuid        NOT NULL REFERENCES users (id),
    name        text        NOT NULL CHECK (btrim(name) <> '' AND length(name) <= 60),
    category    text        NOT NULL CHECK (category IN (
        'savings', 'emergency', 'rent', 'bills', 'education', 'travel', 'investment', 'other')),
    target_kobo bigint      CHECK (target_kobo IS NULL OR target_kobo > 0),
    description text        NOT NULL DEFAULT '' CHECK (length(description) <= 500),
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now(),
    deleted_at  timestamptz,
    CONSTRAINT wallets_id_user_key UNIQUE (id, user_id)
);
CREATE UNIQUE INDEX wallets_user_name_key ON wallets (user_id, lower(name)) WHERE deleted_at IS NULL;
CREATE INDEX wallets_user_idx ON wallets (user_id) WHERE deleted_at IS NULL;

-- Bank details of someone the user pays. The account number is stored only as
-- ciphertext (internal/secret) plus its last four digits for masked display.
-- account_name is the name the bank returned at name enquiry: Monnify needs it
-- on every transfer.
CREATE TABLE beneficiaries (
    id                 uuid PRIMARY KEY,
    user_id            uuid        NOT NULL REFERENCES users (id),
    name               text        NOT NULL CHECK (btrim(name) <> '' AND length(name) <= 100),
    category           text        NOT NULL CHECK (category IN (
        'family', 'personal', 'rent', 'utilities', 'education', 'bills', 'other')),
    bank_code          text        NOT NULL CHECK (bank_code ~ '^[0-9]{3,6}$'),
    bank_name          text        NOT NULL CHECK (btrim(bank_name) <> ''),
    account_number_enc text        NOT NULL CHECK (account_number_enc LIKE 'v1:%'),
    account_last4      text        NOT NULL CHECK (account_last4 ~ '^[0-9]{4}$'),
    account_name       text        NOT NULL CHECK (btrim(account_name) <> ''),
    narration          text        NOT NULL DEFAULT '' CHECK (length(narration) <= 100),
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    deleted_at         timestamptz,
    CONSTRAINT beneficiaries_id_user_key UNIQUE (id, user_id)
);
CREATE INDEX beneficiaries_user_idx ON beneficiaries (user_id) WHERE deleted_at IS NULL;

-- One instruction: "send this much, to this destination, at this priority".
-- The destination must belong to the same user (composite foreign keys), and
-- a user has at most one live rule per destination.
CREATE TABLE split_rules (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id        uuid        NOT NULL REFERENCES users (id),
    name           text        NOT NULL CHECK (btrim(name) <> '' AND length(name) <= 100),
    wallet_id      uuid,
    beneficiary_id uuid,
    method         text        NOT NULL CHECK (method IN ('fixed', 'percentage')),
    amount_kobo    bigint      CHECK (amount_kobo IS NULL OR amount_kobo > 0),
    bps            integer     CHECK (bps IS NULL OR bps BETWEEN 1 AND 10000),
    priority       integer     NOT NULL CHECK (priority BETWEEN 1 AND 10),
    status         text        NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'active', 'paused')),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    deleted_at     timestamptz,
    CONSTRAINT split_rules_wallet_owner_fkey
        FOREIGN KEY (wallet_id, user_id) REFERENCES wallets (id, user_id),
    CONSTRAINT split_rules_beneficiary_owner_fkey
        FOREIGN KEY (beneficiary_id, user_id) REFERENCES beneficiaries (id, user_id),
    CONSTRAINT split_rules_one_destination_check
        CHECK ((wallet_id IS NULL) <> (beneficiary_id IS NULL)),
    CONSTRAINT split_rules_method_fields_check CHECK (
        (method = 'fixed' AND amount_kobo IS NOT NULL AND bps IS NULL)
        OR (method = 'percentage' AND bps IS NOT NULL AND amount_kobo IS NULL))
);
CREATE UNIQUE INDEX split_rules_one_per_wallet
    ON split_rules (user_id, wallet_id) WHERE deleted_at IS NULL AND wallet_id IS NOT NULL;
CREATE UNIQUE INDEX split_rules_one_per_beneficiary
    ON split_rules (user_id, beneficiary_id) WHERE deleted_at IS NULL AND beneficiary_id IS NOT NULL;
CREATE INDEX split_rules_active_idx ON split_rules (user_id) WHERE deleted_at IS NULL AND status = 'active';

-- Rows are never deleted (history refers to them); deleting is setting
-- deleted_at, once. Ownership and creation time never change.
-- +goose StatementBegin
CREATE FUNCTION guard_catalog_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR NEW.user_id IS DISTINCT FROM OLD.user_id
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION '% identity columns are immutable', TG_TABLE_NAME
            USING ERRCODE = 'check_violation', CONSTRAINT = 'catalog_identity_immutable';
    END IF;
    IF OLD.deleted_at IS NOT NULL AND NEW.deleted_at IS DISTINCT FROM OLD.deleted_at THEN
        RAISE EXCEPTION '% row was already deleted', TG_TABLE_NAME
            USING ERRCODE = 'check_violation', CONSTRAINT = 'catalog_deleted_is_final';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER wallets_guard BEFORE UPDATE ON wallets
    FOR EACH ROW EXECUTE FUNCTION guard_catalog_update();
CREATE TRIGGER beneficiaries_guard BEFORE UPDATE ON beneficiaries
    FOR EACH ROW EXECUTE FUNCTION guard_catalog_update();
CREATE TRIGGER split_rules_guard BEFORE UPDATE ON split_rules
    FOR EACH ROW EXECUTE FUNCTION guard_catalog_update();

CREATE TRIGGER wallets_no_delete BEFORE DELETE OR TRUNCATE ON wallets
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();
CREATE TRIGGER beneficiaries_no_delete BEFORE DELETE OR TRUNCATE ON beneficiaries
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();
CREATE TRIGGER split_rules_no_delete BEFORE DELETE OR TRUNCATE ON split_rules
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- +goose Down
DROP TABLE split_rules;
DROP TABLE beneficiaries;
DROP TABLE wallets;
DROP FUNCTION guard_catalog_update();
