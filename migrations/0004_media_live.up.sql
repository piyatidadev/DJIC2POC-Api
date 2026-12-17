-- 0004: photos/videos uploaded by Pilot 2, and live streams.

CREATE TABLE media_file (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id       uuid        NOT NULL,
    fingerprint        text        NOT NULL,       -- from upload-callback; used by fast-upload
    tiny_fingerprint   text,                       -- answers tiny-fingerprints
    name               text        NOT NULL,       -- original file name from the drone
    object_key         text        NOT NULL,       -- c2-media: ws/{workspace}/{rc_sn}/...
    thumb_key          text,                       -- c2-thumbs, set once the 512 px thumbnail exists
    aircraft_sn        text REFERENCES device (sn),
    rc_sn              text REFERENCES device (sn),
    flight_id          uuid REFERENCES flight (id) ON DELETE SET NULL,
    drone_model_key    text,
    payload_model_key  text,
    sub_file_type      smallint,
    is_original        boolean     NOT NULL DEFAULT true,
    geom               geometry(Point, 4326),      -- metadata.shoot_position
    absolute_alt       double precision,
    relative_alt       double precision,
    gimbal_yaw         double precision,
    created_time       timestamptz,                -- when the photo was taken
    size_bytes         bigint CHECK (size_bytes IS NULL OR size_bytes >= 0),
    uploaded_at        timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX media_file_fingerprint_key ON media_file (workspace_id, fingerprint);
CREATE INDEX media_file_tiny_fingerprint_idx ON media_file (workspace_id, tiny_fingerprint);
CREATE INDEX media_file_geom_idx ON media_file USING gist (geom);           -- search by map box
CREATE INDEX media_file_created_idx ON media_file (workspace_id, created_time DESC);
CREATE INDEX media_file_aircraft_idx ON media_file (aircraft_sn, created_time DESC);
CREATE INDEX media_file_flight_idx ON media_file (flight_id);
CREATE INDEX media_file_uploaded_idx ON media_file (uploaded_at);           -- 365-day cleanup

CREATE TABLE live_stream (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    aircraft_sn      text        NOT NULL REFERENCES device (sn),
    video_id         text        NOT NULL,         -- {sn}/{camera_index}/{video_index}
    url_type         smallint    NOT NULL,         -- 1 RTMP, 4 WebRTC (WHIP)
    quality          smallint    NOT NULL DEFAULT 3 CHECK (quality BETWEEN 0 AND 4),
    stream_key_hash  bytea       NOT NULL,         -- per start; checked by SRS on_publish
    status           text        NOT NULL DEFAULT 'starting'
                     CHECK (status IN ('starting', 'live', 'stopped', 'failed')),
    started_by       uuid        NOT NULL REFERENCES users (id),
    started_at       timestamptz NOT NULL DEFAULT now(),
    ended_at         timestamptz,
    CONSTRAINT live_stream_period CHECK (ended_at IS NULL OR ended_at >= started_at)
);
CREATE UNIQUE INDEX live_stream_key_key ON live_stream (stream_key_hash);
-- One running stream per camera feed.
CREATE UNIQUE INDEX live_stream_active_key ON live_stream (video_id) WHERE status IN ('starting', 'live');
CREATE INDEX live_stream_aircraft_idx ON live_stream (aircraft_sn, started_at DESC);

-- DVR files SRS wrote for a stream, moved into c2-recordings.
CREATE TABLE recording (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    live_stream_id  uuid        NOT NULL REFERENCES live_stream (id) ON DELETE CASCADE,
    object_key      text        NOT NULL,
    duration_s      double precision CHECK (duration_s IS NULL OR duration_s >= 0),
    size_bytes      bigint CHECK (size_bytes IS NULL OR size_bytes >= 0),
    created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX recording_stream_idx ON recording (live_stream_id);
CREATE INDEX recording_created_idx ON recording (created_at);   -- 90-day cleanup
