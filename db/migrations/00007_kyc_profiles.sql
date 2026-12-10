-- +goose Up

-- What PaySplit remembers about a user's identity verification: the answer of
-- each mandatory step and the overall status. Never the BVN or NIN itself.
-- Approved is only possible with both steps passed, enforced here as well as
-- in Go, so no code path or hand-run UPDATE can approve a user without them.
CREATE TABLE kyc_profiles (
    user_id        uuid PRIMARY KEY REFERENCES users (id),
    identity_check text        NOT NULL DEFAULT 'not_run'
        CHECK (identity_check IN ('not_run', 'passed', 'failed', 'not_found', 'pending')),
    liveness_check text        NOT NULL DEFAULT 'not_run'
        CHECK (liveness_check IN ('not_run', 'passed', 'failed', 'not_found', 'pending')),
    status         text        NOT NULL DEFAULT 'not_started' CHECK (status IN (
        'not_started', 'in_progress', 'pending_review', 'action_required',
        'approved', 'rejected', 'reverification_required')),
    identity_ref   text        NOT NULL DEFAULT '',
    liveness_ref   text        NOT NULL DEFAULT '',
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT kyc_profiles_approved_check
        CHECK (status <> 'approved' OR (identity_check = 'passed' AND liveness_check = 'passed'))
);

-- +goose StatementBegin
CREATE FUNCTION guard_kyc_profile_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.user_id IS DISTINCT FROM OLD.user_id OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'kyc profile % identity columns are immutable', OLD.user_id
            USING ERRCODE = 'check_violation', CONSTRAINT = 'kyc_profile_immutable';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER kyc_profiles_guard BEFORE UPDATE ON kyc_profiles
    FOR EACH ROW EXECUTE FUNCTION guard_kyc_profile_update();
CREATE TRIGGER kyc_profiles_no_delete BEFORE DELETE OR TRUNCATE ON kyc_profiles
    FOR EACH STATEMENT EXECUTE FUNCTION reject_history_delete();

-- +goose Down
DROP TABLE kyc_profiles;
DROP FUNCTION guard_kyc_profile_update();
