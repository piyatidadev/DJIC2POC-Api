-- 0005: flight zones, click-to-fly control, command log, HMS events.

-- Allowed flight areas and no-fly zones drawn by admins. Every fly-to target
-- is checked against the active ones (doc: ด่านตรวจจุดหมาย).
CREATE TABLE zone (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id  uuid        NOT NULL,
    name          text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 64),
    kind          text        NOT NULL CHECK (kind IN ('allow', 'nofly')),
    geom          geometry(Polygon, 4326) NOT NULL,
    active        boolean     NOT NULL DEFAULT true,
    created_by    uuid        NOT NULL REFERENCES users (id),
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT zone_geom_valid CHECK (ST_IsValid(geom) AND NOT ST_IsEmpty(geom))
);
CREATE INDEX zone_geom_idx ON zone USING gist (geom);
CREATE INDEX zone_active_idx ON zone (workspace_id, kind) WHERE active;

-- A period during which one user holds flight control of one aircraft.
-- state: requested → authorized (pilot accepted) → ended.
CREATE TABLE control_session (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    aircraft_sn  text        NOT NULL REFERENCES device (sn),
    rc_sn        text        NOT NULL REFERENCES device (sn),
    user_id      uuid        NOT NULL REFERENCES users (id),
    state        text        NOT NULL DEFAULT 'requested'
                 CHECK (state IN ('requested', 'authorized', 'ended')),
    started_at   timestamptz NOT NULL DEFAULT now(),
    authorized_at timestamptz,
    ended_at     timestamptz,
    -- released, pilot_denied, pilot_timeout, pilot_revoked, link_lost, server_restart, error
    end_reason   text,
    CONSTRAINT control_session_ended CHECK ((state = 'ended') = (ended_at IS NOT NULL)),
    CONSTRAINT control_session_reason CHECK (state <> 'ended' OR end_reason IS NOT NULL)
);
-- Backs the Redis lock: one controller per aircraft even if Redis is lost.
CREATE UNIQUE INDEX control_session_open_key ON control_session (aircraft_sn) WHERE state <> 'ended';
CREATE INDEX control_session_user_idx ON control_session (user_id, started_at DESC);

-- Every command sent to a device, and its result (doc: AT-20 compares this
-- with the Mosquitto log). Rows are updated when the reply arrives but never
-- deleted.
CREATE TABLE command_log (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    session_id  uuid REFERENCES control_session (id),   -- null for commands outside click-to-fly
    gateway_sn  text        NOT NULL,                   -- topic thing/product/{gateway_sn}/services
    tid         uuid        NOT NULL,
    bid         uuid        NOT NULL,
    method      text        NOT NULL,
    payload     jsonb       NOT NULL,
    status      text        NOT NULL DEFAULT 'sent'
                CHECK (status IN ('sent', 'ok', 'failed', 'timeout')),  -- timeout = "ไม่ทราบผล"
    result      integer,                                -- services_reply data.result
    reply       jsonb,
    user_id     uuid REFERENCES users (id),             -- null for system commands
    sent_at     timestamptz NOT NULL DEFAULT now(),
    replied_at  timestamptz,
    CONSTRAINT command_log_replied CHECK (status = 'sent' OR status = 'timeout' OR replied_at IS NOT NULL)
);
CREATE UNIQUE INDEX command_log_tid_key ON command_log (tid);
CREATE INDEX command_log_session_idx ON command_log (session_id, sent_at);
CREATE INDEX command_log_sent_idx ON command_log (sent_at DESC);
CREATE INDEX command_log_pending_idx ON command_log (sent_at) WHERE status = 'sent';

CREATE FUNCTION command_log_no_delete() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'command_log rows cannot be deleted (% not allowed)', TG_OP
        USING ERRCODE = 'insufficient_privilege';
END;
$$;
CREATE TRIGGER command_log_no_delete BEFORE DELETE ON command_log
    FOR EACH ROW EXECUTE FUNCTION command_log_no_delete();
CREATE TRIGGER command_log_no_truncate BEFORE TRUNCATE ON command_log
    FOR EACH STATEMENT EXECUTE FUNCTION command_log_no_delete();

-- Health Management System alerts and other device events.
CREATE TABLE hms_event (
    id       bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    sn       text        NOT NULL REFERENCES device (sn),
    level    smallint    NOT NULL CHECK (level BETWEEN 0 AND 2),   -- 0 notice, 1 caution, 2 warning
    code     text        NOT NULL,
    module   smallint,
    message  text        NOT NULL,
    ts       timestamptz NOT NULL,
    ack_by   uuid REFERENCES users (id),
    ack_at   timestamptz,
    CONSTRAINT hms_event_ack_together CHECK ((ack_by IS NULL) = (ack_at IS NULL))
);
CREATE INDEX hms_event_ts_idx ON hms_event (ts DESC);
CREATE INDEX hms_event_sn_ts_idx ON hms_event (sn, ts DESC);
CREATE INDEX hms_event_unacked_idx ON hms_event (level, ts DESC) WHERE ack_at IS NULL;
