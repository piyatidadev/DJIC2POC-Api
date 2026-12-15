-- 0001: extensions, users, refresh tokens, append-only audit log.

CREATE EXTENSION IF NOT EXISTS postgis;   -- used by geo/media from sprint 2
CREATE EXTENSION IF NOT EXISTS pgcrypto;  -- gen_random_uuid()

CREATE TABLE users (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    username       text        NOT NULL,
    display_name   text        NOT NULL,
    password_hash  text        NOT NULL,           -- argon2id PHC string
    role           text        NOT NULL CHECK (role IN ('viewer', 'operator', 'admin')),
    disabled       boolean     NOT NULL DEFAULT false,
    last_login_at  timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT users_username_format CHECK (username ~ '^[a-z0-9._-]{3,32}$')
);
CREATE UNIQUE INDEX users_username_key ON users (username);

CREATE TABLE refresh_token (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token_hash  bytea       NOT NULL,              -- sha256 of the raw token
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now(),
    user_agent  text,
    ip          inet
);
CREATE UNIQUE INDEX refresh_token_hash_key ON refresh_token (token_hash);
CREATE INDEX refresh_token_user_active_idx ON refresh_token (user_id) WHERE revoked_at IS NULL;

CREATE TABLE audit_log (
    id       bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    user_id  uuid REFERENCES users (id) ON DELETE SET NULL,
    username text,                                  -- kept even if the user row changes
    action   text        NOT NULL,
    target   text,
    detail   jsonb       NOT NULL DEFAULT '{}'::jsonb,
    ip       inet,
    ts       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_log_ts_idx ON audit_log (ts DESC);
CREATE INDEX audit_log_user_ts_idx ON audit_log (user_id, ts DESC);
CREATE INDEX audit_log_action_ts_idx ON audit_log (action, ts DESC);

-- audit_log is append-only for everyone, whichever role the app connects as.
-- The ON DELETE SET NULL above is the only allowed change and runs as a
-- referential action, which the trigger lets through.
CREATE FUNCTION audit_log_append_only() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND pg_trigger_depth() > 1 THEN
        RETURN NEW;  -- referential action from users delete
    END IF;
    RAISE EXCEPTION 'audit_log is append-only (% not allowed)', TG_OP
        USING ERRCODE = 'insufficient_privilege';
END;
$$;

CREATE TRIGGER audit_log_no_update_delete
    BEFORE UPDATE OR DELETE ON audit_log
    FOR EACH ROW EXECUTE FUNCTION audit_log_append_only();

CREATE TRIGGER audit_log_no_truncate
    BEFORE TRUNCATE ON audit_log
    FOR EACH STATEMENT EXECUTE FUNCTION audit_log_append_only();
