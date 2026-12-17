-- +goose Up

-- One person, one account. id_hash is a keyed fingerprint (HMAC-SHA256, see
-- internal/secret Blind) of the BVN or NIN that passed verification: it lets
-- the database refuse a second user with the same number without storing or
-- decrypting the number. Rows saved before this migration have no hash and
-- are not covered; new rows always carry one.
ALTER TABLE kyc_identifiers ADD COLUMN id_hash text;
ALTER TABLE kyc_identifiers ADD CONSTRAINT kyc_identifiers_hash_check
    CHECK (id_hash IS NULL OR id_hash ~ '^[0-9a-f]{64}$');
CREATE UNIQUE INDEX kyc_identifiers_id_hash_key ON kyc_identifiers (id_type, id_hash)
    WHERE id_hash IS NOT NULL;

-- +goose Down
DROP INDEX kyc_identifiers_id_hash_key;
ALTER TABLE kyc_identifiers DROP CONSTRAINT kyc_identifiers_hash_check;
ALTER TABLE kyc_identifiers DROP COLUMN id_hash;
