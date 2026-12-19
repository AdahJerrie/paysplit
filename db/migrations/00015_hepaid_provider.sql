-- +goose Up

-- HePaid becomes a second payment provider next to Monnify. Two tables only
-- accepted Monnify, so a HePaid webhook or salary account would have been
-- refused by the database. Nothing else changes: the provider column stays
-- part of the inbox idempotency key (provider, event_id), so the two providers
-- can never collide.
ALTER TABLE webhook_inbox DROP CONSTRAINT webhook_inbox_provider_check;
ALTER TABLE webhook_inbox ADD CONSTRAINT webhook_inbox_provider_check
    CHECK (provider IN ('monnify', 'bytid', 'hepaid'));

ALTER TABLE salary_accounts DROP CONSTRAINT salary_accounts_provider_check;
ALTER TABLE salary_accounts ADD CONSTRAINT salary_accounts_provider_check
    CHECK (provider IN ('monnify', 'hepaid'));

-- +goose Down
ALTER TABLE salary_accounts DROP CONSTRAINT salary_accounts_provider_check;
ALTER TABLE salary_accounts ADD CONSTRAINT salary_accounts_provider_check
    CHECK (provider IN ('monnify'));
ALTER TABLE webhook_inbox DROP CONSTRAINT webhook_inbox_provider_check;
ALTER TABLE webhook_inbox ADD CONSTRAINT webhook_inbox_provider_check
    CHECK (provider IN ('monnify', 'bytid'));
