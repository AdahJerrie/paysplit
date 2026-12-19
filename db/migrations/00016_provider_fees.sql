-- +goose Up

-- A provider can charge a fee on money that arrives (HePaid does). PaySplit
-- pays it, so it is an expense of the platform, not something taken from the
-- user. 'provider_fees' is a single platform account (no user) that increases
-- on debit, like an asset. The fee is its own journal ('provider_fee': debit
-- provider_fees, credit psp_clearing), so the pay-in journal and the user's
-- salary balance are untouched, and psp_clearing still equals the money the
-- provider really holds for us.
ALTER TABLE ledger_accounts DROP CONSTRAINT ledger_accounts_kind_check;
ALTER TABLE ledger_accounts ADD CONSTRAINT ledger_accounts_kind_check
    CHECK (kind IN ('psp_clearing', 'provider_fees', 'salary', 'wallet', 'in_flight'));

ALTER TABLE ledger_accounts DROP CONSTRAINT ledger_accounts_check;
ALTER TABLE ledger_accounts ADD CONSTRAINT ledger_accounts_normal_check
    CHECK (normal = CASE kind
        WHEN 'psp_clearing' THEN 'asset'
        WHEN 'provider_fees' THEN 'expense'
        ELSE 'liability' END);

ALTER TABLE ledger_accounts DROP CONSTRAINT ledger_accounts_check1;
ALTER TABLE ledger_accounts ADD CONSTRAINT ledger_accounts_platform_check
    CHECK ((kind IN ('psp_clearing', 'provider_fees')) = (user_id IS NULL));

CREATE UNIQUE INDEX ledger_accounts_one_fees
    ON ledger_accounts (kind) WHERE kind = 'provider_fees';

ALTER TABLE journals DROP CONSTRAINT journals_event_check;
ALTER TABLE journals ADD CONSTRAINT journals_event_check CHECK (event IN (
    'pay_in', 'wallet_allocation', 'payout_started',
    'payout_confirmed', 'payout_failed', 'payout_reversed', 'wallet_to_salary',
    'provider_fee'));

-- +goose Down
ALTER TABLE journals DROP CONSTRAINT journals_event_check;
ALTER TABLE journals ADD CONSTRAINT journals_event_check CHECK (event IN (
    'pay_in', 'wallet_allocation', 'payout_started',
    'payout_confirmed', 'payout_failed', 'payout_reversed', 'wallet_to_salary'));
DROP INDEX ledger_accounts_one_fees;
ALTER TABLE ledger_accounts DROP CONSTRAINT ledger_accounts_platform_check;
ALTER TABLE ledger_accounts ADD CONSTRAINT ledger_accounts_check1
    CHECK ((kind = 'psp_clearing') = (user_id IS NULL));
ALTER TABLE ledger_accounts DROP CONSTRAINT ledger_accounts_normal_check;
ALTER TABLE ledger_accounts ADD CONSTRAINT ledger_accounts_check
    CHECK (normal = CASE kind WHEN 'psp_clearing' THEN 'asset' ELSE 'liability' END);
ALTER TABLE ledger_accounts DROP CONSTRAINT ledger_accounts_kind_check;
ALTER TABLE ledger_accounts ADD CONSTRAINT ledger_accounts_kind_check
    CHECK (kind IN ('psp_clearing', 'salary', 'wallet', 'in_flight'));
