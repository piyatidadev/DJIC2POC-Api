-- 0003: flights and flight tracks.
-- Tracks are stored at 1 point per second per aircraft (latest high-rate
-- values live in Redis) and partitioned by UTC day, so old data is removed by
-- dropping a whole partition (doc: เก็บ 180 วัน).

CREATE TABLE flight (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workspace_id   uuid        NOT NULL,
    aircraft_sn    text        NOT NULL REFERENCES device (sn),
    rc_sn          text REFERENCES device (sn),
    started_at     timestamptz NOT NULL,           -- left the ground
    ended_at       timestamptz,                    -- landed and still for 30 s
    takeoff_geom   geometry(Point, 4326),
    takeoff_ell    double precision,               -- ellipsoid height of the takeoff point (m)
    distance_m     double precision NOT NULL DEFAULT 0,
    max_elevation  double precision,               -- highest height above takeoff (m)
    photo_count    integer     NOT NULL DEFAULT 0,
    CONSTRAINT flight_period CHECK (ended_at IS NULL OR ended_at >= started_at)
);
CREATE INDEX flight_aircraft_started_idx ON flight (aircraft_sn, started_at DESC);
CREATE INDEX flight_started_idx ON flight (workspace_id, started_at DESC);
-- At most one open flight per aircraft.
CREATE UNIQUE INDEX flight_open_key ON flight (aircraft_sn) WHERE ended_at IS NULL;

CREATE TABLE telemetry_point (
    aircraft_sn  text        NOT NULL,
    ts           timestamptz NOT NULL,
    geom         geometry(Point, 4326) NOT NULL,
    height_ell   double precision,                 -- osd.height (ellipsoid, m)
    elevation    double precision,                 -- osd.elevation (above takeoff, m)
    h_speed      real,
    v_speed      real,
    heading      real,
    battery      smallint,
    mode_code    smallint,
    flight_id    uuid,
    PRIMARY KEY (aircraft_sn, ts)
) PARTITION BY RANGE (ts);
-- No foreign keys here: this is the hottest insert path and rows are only
-- written by c2-server after the SN check.

CREATE INDEX telemetry_point_flight_idx ON telemetry_point (flight_id, ts);

-- Catches rows outside every daily partition (e.g. a wrong device clock) so
-- an insert never fails. Should stay empty; check it when it does not.
CREATE TABLE telemetry_point_default PARTITION OF telemetry_point DEFAULT;

-- Creates daily partitions from yesterday to days_ahead days from today (UTC).
-- Safe to run repeatedly; c2-server runs it at start and every hour.
CREATE FUNCTION telemetry_ensure_partitions(days_ahead integer DEFAULT 7) RETURNS integer
LANGUAGE plpgsql AS $$
DECLARE
    today   date := (now() AT TIME ZONE 'UTC')::date;
    d       date;
    part    text;
    created integer := 0;
BEGIN
    FOR d IN SELECT generate_series(today - 1, today + days_ahead, interval '1 day')::date LOOP
        part := 'telemetry_point_' || to_char(d, 'YYYYMMDD');
        IF to_regclass(part) IS NULL THEN
            BEGIN
                EXECUTE format(
                    'CREATE TABLE %I PARTITION OF telemetry_point FOR VALUES FROM (%L) TO (%L)',
                    part,
                    d::timestamp AT TIME ZONE 'UTC',
                    (d + 1)::timestamp AT TIME ZONE 'UTC');
                created := created + 1;
            EXCEPTION WHEN check_violation THEN
                -- The default partition already holds rows for this day; move
                -- them out by hand. Keep creating the other days meanwhile.
                RAISE WARNING 'telemetry partition % not created: default partition has rows for that day', part;
            END;
        END IF;
    END LOOP;
    RETURN created;
END;
$$;

-- Drops daily partitions whose whole day is older than keep_days.
CREATE FUNCTION telemetry_drop_partitions(keep_days integer DEFAULT 180) RETURNS integer
LANGUAGE plpgsql AS $$
DECLARE
    cutoff  date := (now() AT TIME ZONE 'UTC')::date - keep_days;
    r       record;
    dropped integer := 0;
BEGIN
    IF keep_days < 1 THEN
        RAISE EXCEPTION 'keep_days must be >= 1';
    END IF;
    FOR r IN
        SELECT c.relname
        FROM pg_inherits i
        JOIN pg_class c ON c.oid = i.inhrelid
        JOIN pg_class p ON p.oid = i.inhparent
        WHERE p.relname = 'telemetry_point' AND c.relname ~ '^telemetry_point_[0-9]{8}$'
    LOOP
        IF to_date(substr(r.relname, 17), 'YYYYMMDD') < cutoff THEN
            EXECUTE format('DROP TABLE %I', r.relname);
            dropped := dropped + 1;
        END IF;
    END LOOP;
    RETURN dropped;
END;
$$;

SELECT telemetry_ensure_partitions(7);
