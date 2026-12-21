-- +goose Up

-- One row per move of a user's own money from a wallet back to their salary
-- account (PRD FR-11). The money itself is the ledger journal named by
-- journal_reference; this row says who asked, for which wallet, and under which
-- Idempotency-Key, so that
--   * a retry with the same key is answered with the first result and moves
--     nothing (FR-11: duplicate requests cannot move the same funds twice),
--   * the move shows in the transaction list, receipts and statements (FR-22),
--   * "total moved back" for a wallet can be summed (FR-10).
-- The table is insert-only, like the ledger it points into: a move that
-- happened is never edited. A failed move leaves no row, because it is one
-- database transaction with the journal.
CREATE TABLE wallet_movements (
    id                uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id           uuid        NOT NULL REFERENCES users (id),
    wallet_id         uuid        NOT NULL,
    amount_kobo       bigint      NOT NULL CHECK (amount_kobo > 0),
    idempotency_key   text        NOT NULL CHECK (idempotency_key ~ '^[A-Za-z0-9._-]{8,64}$'),
    reference         text        NOT NULL UNIQUE DEFAULT ('wm_' || replace(gen_random_uuid()::text, '-', '')),
    journal_reference text        NOT NULL UNIQUE REFERENCES journals (reference),
    created_at        timestamptz NOT NULL DEFAULT now(),
    -- the wallet must belong to the same user
    CONSTRAINT wallet_movements_wallet_fk FOREIGN KEY (wallet_id, user_id) REFERENCES wallets (id, user_id),
    -- the backstop for a retry that slips past the application check
    CONSTRAINT wallet_movements_key UNIQUE (user_id, idempotency_key)
);
CREATE INDEX wallet_movements_user_time_idx ON wallet_movements (user_id, created_at DESC);
CREATE INDEX wallet_movements_wallet_idx ON wallet_movements (wallet_id);

CREATE TRIGGER wallet_movements_insert_only BEFORE UPDATE OR DELETE OR TRUNCATE ON wallet_movements
    FOR EACH STATEMENT EXECUTE FUNCTION reject_ledger_change();

-- +goose Down
DROP TABLE wallet_movements;
