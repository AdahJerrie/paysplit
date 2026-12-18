-- +goose Up
-- Why a line was skipped. The status stays 'skipped_insufficient_funds' (the
-- final state, guarded by triggers and read by every statement); this says
-- whether the money was short or the transfer limit was reached. NULL on a
-- skipped line means it was saved before this column existed: read it as
-- 'insufficient_funds'. Lines are never updated, so there is no backfill.
ALTER TABLE execution_lines ADD COLUMN skip_reason text;
ALTER TABLE execution_lines ADD CONSTRAINT execution_lines_skip_reason_check
    CHECK (skip_reason IS NULL
           OR (status = 'skipped_insufficient_funds' AND skip_reason IN ('insufficient_funds', 'transfer_limit')));

-- +goose Down
ALTER TABLE execution_lines DROP CONSTRAINT execution_lines_skip_reason_check;
ALTER TABLE execution_lines DROP COLUMN skip_reason;
