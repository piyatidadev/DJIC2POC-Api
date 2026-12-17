-- 0002: fleet registration (doc: "ลงทะเบียน fleet").
-- Devices are identified by their DJI serial number; no new IDs are made.

-- One-time 6-digit codes an admin issues to link a new remote controller.
CREATE TABLE enrollment (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id   uuid        NOT NULL,
    code_hash      bytea       NOT NULL,           -- sha256 of the code; the code itself is never stored
    auto_approve   boolean     NOT NULL DEFAULT false,
    created_by     uuid        NOT NULL REFERENCES users (id),
    created_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,           -- 15 minutes after creation
    used_at        timestamptz,
    used_by_rc_sn  text,
    CONSTRAINT enrollment_used_together CHECK ((used_at IS NULL) = (used_by_rc_sn IS NULL))
);
-- Only unused codes need to be unique; old codes may repeat.
CREATE UNIQUE INDEX enrollment_code_unused_key ON enrollment (code_hash) WHERE used_at IS NULL;
CREATE INDEX enrollment_created_at_idx ON enrollment (created_at);   -- 90-day cleanup

-- Remote controllers (gateways) and aircraft, learned from update_topo.
CREATE TABLE device (
    sn             text PRIMARY KEY,
    workspace_id   uuid        NOT NULL,
    kind           text        NOT NULL CHECK (kind IN ('aircraft', 'rc')),
    domain         integer     NOT NULL,           -- DJI domain-type-sub_type, e.g. 0-99-1 = Matrice 4T
    type           integer     NOT NULL,
    sub_type       integer     NOT NULL,
    model_name     text,
    callsign       text,                           -- name shown to users, unique when set
    status         text        NOT NULL DEFAULT 'pending'
                   CHECK (status IN ('pending', 'active', 'rejected', 'disabled')),
    capability     text        NOT NULL DEFAULT 'view'
                   CHECK (capability IN ('view', 'payload', 'fly')),
    firmware       text,
    thing_version  text,
    last_seen_at   timestamptz,
    approved_by    uuid REFERENCES users (id),
    approved_at    timestamptz,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT device_sn_format CHECK (sn ~ '^[A-Za-z0-9]{6,64}$'),
    CONSTRAINT device_callsign_len CHECK (callsign IS NULL OR char_length(callsign) BETWEEN 1 AND 32),
    CONSTRAINT device_approved_together CHECK ((approved_by IS NULL) = (approved_at IS NULL)),
    -- Only aircraft can fly or carry a payload; a controller is just a gateway.
    CONSTRAINT device_rc_view_only CHECK (kind = 'aircraft' OR capability = 'view')
);
CREATE UNIQUE INDEX device_callsign_key ON device (workspace_id, lower(callsign)) WHERE callsign IS NOT NULL;
CREATE INDEX device_status_idx ON device (workspace_id, status);

-- Which controller an aircraft is connected to, over time.
CREATE TABLE gateway_link (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    rc_sn        text        NOT NULL REFERENCES device (sn),
    aircraft_sn  text        NOT NULL REFERENCES device (sn),
    linked_at    timestamptz NOT NULL DEFAULT now(),
    unlinked_at  timestamptz,
    CONSTRAINT gateway_link_period CHECK (unlinked_at IS NULL OR unlinked_at >= linked_at)
);
-- At any moment an aircraft has at most one controller and vice versa.
CREATE UNIQUE INDEX gateway_link_active_aircraft_key ON gateway_link (aircraft_sn) WHERE unlinked_at IS NULL;
CREATE UNIQUE INDEX gateway_link_active_rc_key ON gateway_link (rc_sn) WHERE unlinked_at IS NULL;
CREATE INDEX gateway_link_aircraft_idx ON gateway_link (aircraft_sn, linked_at DESC);

-- Token the Pilot H5 page uses (X-Auth-Token) plus the per-controller MQTT user.
CREATE TABLE pilot_session (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    rc_sn          text        NOT NULL REFERENCES device (sn),
    token_hash     bytea       NOT NULL,           -- sha256 of the X-Auth-Token
    mqtt_username  text        NOT NULL,           -- equals rc_sn (doc: ผู้ใช้ MQTT ชื่อเท่ากับ SN)
    created_at     timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,           -- 24 hours
    revoked_at     timestamptz
);
CREATE UNIQUE INDEX pilot_session_token_key ON pilot_session (token_hash);
CREATE INDEX pilot_session_rc_active_idx ON pilot_session (rc_sn) WHERE revoked_at IS NULL;
CREATE INDEX pilot_session_created_at_idx ON pilot_session (created_at);   -- 90-day cleanup
