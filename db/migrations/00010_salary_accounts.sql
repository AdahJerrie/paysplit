-- +goose Up

-- The reserved bank account each user gives their employer. The user id is the
-- provider's account reference, so a pay-in webhook finds the user from it.
-- One account per user; a bank account number is never shared by two users.
-- Rows are never deleted.
CREATE TABLE salary_accounts (
    user_id        uuid        PRIMARY KEY REFERENCES users (id),
    provider       text        NOT NULL DEFAULT 'monnify' CHECK (provider IN ('monnify')),
    account_number text        NOT NULL CHECK (account_number ~ '^[0-9]{10}$'),
    bank_code      text        NOT NULL CHECK (bank_code <> ''),
    bank_name      text        NOT NULL,
    account_name   text        NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX salary_accounts_number_key ON salary_accounts (bank_code, account_number);

CREATE TRIGGER salary_accounts_no_delete BEFORE DELETE OR TRUNCATE ON salary_accounts
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- +goose Down
DROP TABLE salary_accounts;
