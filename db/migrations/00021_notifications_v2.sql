-- +goose Up

-- Which optional emails a user wants. A user with no row gets everything (the
-- defaults below), so nothing has to be written at sign-up. Security and
-- compliance emails (verify, reset, password changed, new sign-in, KYC result,
-- failed or reversed transfers, skipped rules, beneficiary changes) do not
-- look at this table: they always send.
-- No foreign key to users: like in_app_notifications, this is a side table
-- that must never block a money or identity write.
CREATE TABLE notification_preferences (
    user_id         uuid        PRIMARY KEY,
    email_receipts  boolean     NOT NULL DEFAULT true,  -- salary received, per-transfer receipts, split completed
    email_summaries boolean     NOT NULL DEFAULT true,  -- monthly summary
    email_reminders boolean     NOT NULL DEFAULT true,  -- upcoming salary / split reminder
    updated_at      timestamptz NOT NULL DEFAULT now()
);

-- Networks a user has signed in from, so a first sign-in from a new one can be
-- told to the user. Only a 128-bit digest is stored, never the address.
-- No foreign key to users, for the same reason as above.
CREATE TABLE login_devices (
    user_id       uuid        NOT NULL,
    fingerprint   text        NOT NULL CHECK (length(fingerprint) = 32),
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, fingerprint)
);

-- +goose Down
DROP TABLE login_devices;
DROP TABLE notification_preferences;
