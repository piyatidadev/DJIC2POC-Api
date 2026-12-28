# DJIC2POC-Api

Backend of the DJI C2 POC: `c2-server` (Go 1.26 + Fiber v2) and the
deployment files for the whole system. The web console lives in
[djic2poc-client](https://gitlab.com/djic2poc/djic2poc-client).

Design reference: `DJI_C2_POC_design.html` (14 Dec 2026).

## Status

| Done | Next |
|---|---|
| platform (config, log, PostgreSQL, Redis, migrations) | control: field test with a real aircraft, then takeoff from the console |
| auth: login, refresh rotation, logout, `/me`, user admin, lockout | control of the camera alone (capability `payload`) |
| append-only `audit_log`: writes and `GET /audit` (admin) | live: DVR recordings |
| fleet: pairing codes, bind, update_topo, approve/reject/suspend, MQTT users | |
| live: open and close video (RTMP into SRS), lens switching, stream keys and play tokens; WebRTC, HTTP-FLV, HLS out | |
| geo: flight zones (allowed, no-fly), `/zones` (every role reads, admin edits); flying in a no-fly zone or outside the allowed ones raises an alert; serves the offline map | |
| events: HMS alarms, other device events, zone breaches, takeoff/landing, battery, wind and video link, `GET /alerts`, acknowledge | |
| telemetry: live status, flights, `GET /flights` and `/flights/{id}/track` | |
| control: click-to-fly with the pilot's consent, stop, return home, photo; tested with `c2-sim` only | |
| media: Pilot 2 uploads to MinIO (STS), thumbnails, photos page API | |
| settings: `GET /settings` (admin), read-only: DJI app, addresses for Pilot 2, limits; never the secrets | |
| compose (traefik, postgres+postgis, redis, mosquitto, c2-server, web), CI | |

## Layout

```
cmd/c2-server/        main: config → modules → HTTP
internal/platform/    config, logger, db, redisx, apperr, httpx
internal/auth/        domain, password (argon2id), token (JWT), usecase,
                      repository (pg + redis), handler, middleware, authtest
internal/fleet/       domain (+ capability table), usecase, repository
                      (pg + Mosquitto dynamic security), handler (web,
                      Pilot bind, MQTT update_topo), fleettest
internal/media/       domain, usecase (Pilot upload flow, list/filter, thumbnails,
                      retention), repository (pg + MinIO), handler (web +
                      Pilot), thumb (512 px JPEG), mediatest
internal/telemetry/   osd to live status, flights and tracks; WebSocket and
                      flight history (web)
internal/events/       device events (HMS, return home, stick control lost) and
                      zone breaches to hms_event; handler (web: list, acknowledge)
internal/live/         live video: commands to the controller, SRS hooks,
                      play tokens; handler (web + SRS)
internal/geo/          flight zones, GeoJSON to PostGIS; handler (web; admin edits),
                      offline map file
internal/control/      click-to-fly: control sessions, checks before a flight, commands,
                      heartbeat; handler (web, operators)
internal/audit/       append-only audit writer, search; handler (web, admin)
migrations/           SQL, embedded in the binary, applied on start
api/openapi.yaml      web API contract (/api/v1)
deploy/               compose.yaml, compose.dev.yaml, traefik, secrets, map
```

Each module follows handler → usecase → repository. Other modules protect
routes with `middleware.RequireAuth` and `middleware.RequireRole`; the
role check always happens on the server. `RequireAuth` also asks the auth
module whether the user's sessions were ended (disabled, role or password
changed; a per-user cutoff in Redis), so such a token is refused at once
rather than after `ACCESS_TTL`. If Redis is down it fails closed.

## Run locally

Requires Docker with Compose 2.24+ (Docker Desktop, or Docker Engine in
WSL). Clone both projects from https://gitlab.com/djic2poc side by side:

```
DJI C2 POC/
├─ DJIC2POC-Api/
└─ DJIC2POC-Client/
```

Then, in `DJIC2POC-Api`, create the database volume (once per machine) and
start everything (web, c2-server, PostgreSQL/PostGIS, Redis, Mosquitto,
Traefik); the migrations are applied on start:

```sh
docker volume create dji-c2_pgdata
docker compose -f Docker-compose.yaml up -d --build
```

(`-f` is needed on Linux; Windows and macOS also find the file without it.)

Open http://localhost and log in as `admin` / `admindev1234`.
Stop with `docker compose -f Docker-compose.yaml down`. The database lives in
the external volume `dji-c2_pgdata`, so restarts, `down` and even `down -v`
keep it; only `docker volume rm dji-c2_pgdata` deletes it.

The dev stack uses fixed, committed values from `deploy/.env.dev` and
`deploy/dev-secrets/`, so it needs no setup. Ports 80, 1883 (MQTT for a
remote controller on the LAN), 1935 (RTMP), 8000/udp (WebRTC), 9000 (MinIO S3) and 127.0.0.1:3434 / 6379 must be free. To
bind a real controller, set `MQTT_PUBLIC_URL` and `C2_PUBLIC_URL` in
`deploy/.env.dev` to this PC's LAN IP.

A real server instead copies `deploy/.env.example` to `deploy/.env`, runs
`sh deploy/gen-secrets.sh`, `docker volume create dji-c2_pgdata` and starts
`docker compose -f deploy/compose.yaml --env-file deploy/.env up -d`.

To work on the backend, run `c2-server` with `go run` instead of in Docker:

```sh
powershell -ExecutionPolicy Bypass -File scripts/run-local.ps1   # Windows
sh scripts/run-local.sh                                           # Linux / macOS / WSL
```

The script starts Postgres, Redis, Mosquitto, MinIO and Traefik from the dev stack,
stops the containerised c2-server, and runs `go run ./cmd/c2-server` on
`:8080` with the values from `deploy/.env.dev` and `deploy/dev-secrets/`
(variables already set in the shell win). Pass `-NoDocker` / `--no-docker`
when the dependencies are already up. Then run `npm run dev` in the client;
Next.js forwards `/api/*` to `http://localhost:8080`.

## Tests

```sh
go test ./...                                                    # unit
TEST_PG_DSN=postgres://postgres:develop@localhost:3434/c2_test?sslmode=disable \
  go test -tags integration ./...                                # needs PostGIS
```

The integration tests use the dev stack's PostGIS (`localhost:3434`, login
from `deploy/.env.dev`). Create the test database once, and again if the
`dji-c2_pgdata` volume is recreated:

```sh
docker compose -f Docker-compose.yaml exec postgres psql -U postgres -c "CREATE DATABASE c2_test"
```

The fleet's broker test needs Mosquitto 2.1 with `deploy/mosquitto/mosquitto.conf`
(the dev stack's one works, admin password from `deploy/dev-secrets/mqtt_admin_password`):

```sh
TEST_MQTT_URL=tcp://localhost:1883 TEST_MQTT_PASSWORD=mqttdev1234 \
  go test -tags integration ./internal/fleet/repository/
```

In VS Code, add `"gopls": {"buildFlags": ["-tags=integration"]}` to your
settings so the `*_integration_test.go` files are analysed.

## Fleet

Registering a remote controller and its aircraft (doc: ลงทะเบียน fleet):

1. An admin creates a code: `POST /api/v1/fleet/enrollments` → 6 digits,
   15 minutes, single use (only its SHA-256 is stored).
2. The pilot opens Pilot 2 → Cloud Service → Open Platform, enters our
   H5 URL and the code. The page calls `POST /pilot-api/v1/bind` with the
   code and the SNs from the JSBridge. The controller becomes a `pending`
   device and gets an `X-Auth-Token` (24 h) plus its own Mosquitto user
   (username = SN, random password), which may only use its own
   `thing/product/{sn}/…` and `sys/product/{sn}/…` topics.
3. Pilot 2 connects to MQTT and publishes `update_topo`; c2-server adds the
   aircraft as `pending`, records the pairing in `gateway_link`, lets the
   controller publish that aircraft's `osd`/`state`, and answers on
   `status_reply`.
4. The admin names the devices, sets the capability (`view` / `payload` /
   `fly`, capped by the model in `internal/fleet/domain/models.go`) and
   approves. Other modules ask `ActiveDevice(sn)` before using a device's
   data, so nothing from a pending, rejected or suspended SN reaches users.

Suspend disables the controller's MQTT user (Mosquitto disconnects it);
approve turns it back on. Reject deletes the MQTT user and the token.

Mosquitto disconnects a client whenever its password, roles or ACLs
change. The fleet therefore only changes the broker when needed: an
aircraft's topics are granted once per controller–aircraft pair (at bind
when the H5 page sends `aircraft_sn`, otherwise at the first
`update_topo`) and kept across power cycles.

Devices from DJI that are not in the capability table can still be
approved, but only as `view` until the table is updated. The Matrice 4 and
RC Plus 2 rows and every `fly_to` flag come from the design document and
must be confirmed with a real controller.

## Media (photos)

Doc: รูปถ่าย — upload automatically, make thumbnails, pin them on the map.

1. Pilot 2 calls the DJI media routes on the `api_host` it got at bind
   (Traefik sends `/storage/api/` and `/media/api/` to c2-server), with its
   `X-Auth-Token`. Only **approved** controllers may upload.
   - `POST /media/api/v1/workspaces/{ws}/files/tiny-fingerprints` and
     `…/fast-upload`: which files we already have (never uploaded twice).
   - `POST /storage/api/v1/workspaces/{ws}/sts`: temporary MinIO keys
     (`MEDIA_STS_TTL`, 1 h) whose session policy only allows writing under
     `c2-media/ws/{ws}/{rc_sn}/`.
   - Pilot uploads straight to MinIO through Traefik `:9000`.
   - `POST /media/api/v1/workspaces/{ws}/upload-callback`: c2-server checks
     the object exists under that controller's prefix and that the aircraft
     SN is approved, then stores the row (shoot position, altitudes, gimbal
     yaw, time, lens from the file name) in `media_file`.
2. A worker makes a 512 px JPEG per photo into `c2-thumbs`, one at a time
   (up to 3 tries; rows still waiting are picked up after a restart).
3. The web console reads `GET /api/v1/media` (grid, keyset paging),
   `/media/points` (map pins, up to 5,000), `/media/facets` (filter
   values) and `/media/{id}` (metadata + links). Every role may read them.
   Images are presigned MinIO links (`MEDIA_URL_TTL`, 30 min) signed for
   `MINIO_PUBLIC_URL`, so browsers load them from MinIO, not c2-server.
4. Files older than `MEDIA_KEEP_DAYS` (365) are deleted daily, rows and
   objects.

Lens comes from the DJI file name: `_W` wide, `_Z` zoom, `_T` thermal (ir),
`_V` visible, `_S` super resolution. Times that Pilot sends without a zone
are read in `MEDIA_LOCAL_TZ`.

`minio-init` (compose) creates the buckets and the MinIO user `c2-server`
whose policy covers only `c2-media` and `c2-thumbs`; c2-server never uses
the root login. MinIO no longer publishes images (its Docker Hub and
quay.io repositories are gone), so compose uses Chainguard's build,
`cgr.dev/chainguard/minio:latest`, for both `minio` and `minio-init`. Set
`MINIO_IMAGE` to pin a digest or use another MinIO build.

## Live video

Doc: ภาพสด. SRS 5 (`deploy/srs/srs.conf`) takes RTMP and serves it three ways.

1. Pilot 2 reports its cameras in `state` (`live_capacity`); c2-server keeps
   the last one per controller in Redis.
2. An operator calls `POST /api/v1/devices/{sn}/live/start`. c2-server makes a
   new stream id and key and sends `live_start_push` with
   `SRS_RTMP_PUBLIC/{id}?key=…` for the main camera, then waits up to 10 s for
   `services_reply`.
3. SRS asks `POST /internal/srs` (its `http_hooks`; not routed by Traefik) on
   every publish and play. A right key turns the stream `live`; after a link
   drop it is `starting` again and the same key still works.
4. The web page asks `POST /api/v1/live/streams/{id}/play` for the WHEP,
   HTTP-FLV and HLS paths. Their token is checked when playback starts and
   lasts 5 minutes. HLS `.ts` files are not checked by SRS: only the random
   stream id in their name protects them.
5. `PUT /api/v1/devices/{sn}/live/lens` sends `live_lens_change`. The choices
   are the camera's `switchable_video_types`; the lens in use comes from the
   controller's `live_status`, so a change by the pilot shows too. `c2-sim`
   reports the change but its test picture stays the same.

To see it without a drone, let `c2-sim` send a test picture. It needs FFmpeg;
the one in the SRS container will do:

```sh
go run ./cmd/c2-sim -api http://localhost -mqtt tcp://localhost:1883 -admin admin:admindev1234 \
  -ffmpeg "docker exec -i dji-c2-srs-1 ./objs/ffmpeg/bin/ffmpeg"
```

## Click-to-fly

Doc: Click-to-fly. `internal/control`; needs an RC Plus 2, an aircraft with
capability `fly` and an operator.

1. `POST /api/v1/control/sessions` sends `cloud_control_auth_request`. The pilot
   has 60 s to accept on the controller. c2-server then makes a broker login
   limited to the controller's `drc/up` and `drc/down`, sends `drc_mode_enter`
   and the session is `authorized`. The WebSocket tells every console.
2. `POST …/{id}/check` runs the checks without sending anything; `flyto` and
   `takeoff` run them again: position at most 5 s old, the straight path inside
   the allowed zones and clear of no-fly zones, at most 1.5 km from the takeoff
   point, 20 to 120 m above it, at most 12 m/s, and more than 25 % battery left
   back at the takeoff point (an estimate). **Without an active allowed zone
   nothing may be flown to.**
3. Every command is written to `command_log` before it is sent; if that fails
   it is not sent, except stop, return home and giving control back. No answer
   in 10 s is `timeout`: the aircraft may still have done it, and nothing is
   sent again by itself.
4. A session ends when the operator or an admin releases it, the pilot takes
   control back (nothing more is sent to the aircraft's flight then), the link
   is gone for 5 minutes, or the user or a device loses the right. It survives
   a restart of c2-server, which goes on sending the 1 s heartbeat.

There is one session per aircraft, held by a unique index in PostgreSQL
(the doc has a Redis lock). This assumes a single c2-server.

DJI takes target heights as WGS84 ellipsoid height, at least 2 m. c2-server
computes it as takeoff point + chosen height, so it does not know about hills
or buildings at the target. Around Bangkok the ground lies below the ellipsoid:
with a takeoff point at −22 m the lowest target is 24 m.

`CONTROL_TAKEOFF_ENABLED` is off: DJI's RC Plus 2 page does not say what
`takeoff_to_point` measures `target_height` from. c2-server sends the ellipsoid
height, as DJI documents it for docks. Check that on a real aircraft before
turning it on; until then the pilot takes off.

`c2-sim` plays the pilot: `-pilot accept|deny|ignore`, and `-revoke-after 30s`
takes control back. Draw an allowed zone around its home point first.

## Offline map

`GET /api/v1/map/basemap.pmtiles` serves `MAP_FILE`, one PMTiles file with the
map of Thailand, in byte ranges and without login. Compose mounts `deploy/map/`
for it; [deploy/map/README.md](deploy/map/README.md) tells how to make the file.
Without the file the console uses OpenStreetMap, which needs internet.

## Configuration

| Variable | Default | |
|---|---|---|
| `C2_ENV` | `prod` | `dev` allows `COOKIE_SECURE=false` and pretty logs |
| `C2_HTTP_ADDR` | `:8080` | |
| `PG_DSN`, `PG_PASSWORD_FILE` | — | password is read from the secret file |
| `REDIS_URL` | `redis://localhost:6379/0` | |
| `JWT_KEY_FILE` | — | ≥ 32 bytes |
| `ACCESS_TTL` / `REFRESH_TTL` | `15m` / `168h` | |
| `LOGIN_MAX_FAIL` / `LOGIN_LOCKOUT` | `5` / `1m` | per IP + username |
| `LOGIN_IP_MAX_FAIL` / `LOGIN_IP_WINDOW` | `30` / `15m` | per IP over all usernames; a success does not reset it |
| `LOGIN_HASH_CONCURRENCY` | `4` | argon2id hashes at once (64 MiB each); more waits ≤ 5 s, then 503 |
| `TRUSTED_PROXIES` | — | CIDRs whose `X-Forwarded-For` is trusted |
| `BOOTSTRAP_ADMIN_USER`, `BOOTSTRAP_ADMIN_PASSWORD_FILE` | `admin` | used only when `users` is empty |
| `MIGRATE_ON_START` | `true` | |
| `TELEMETRY_KEEP_DAYS` | `180` | daily `telemetry_point` partitions older than this are dropped hourly |
| `C2_WORKSPACE_ID` | zero UUID | fixed workspace of the POC; must be a UUID |
| `MQTT_URL` | — | broker for c2-server, e.g. `tcp://mosquitto:1883`; empty = no broker (bind fails with `mqtt_unavailable`) |
| `MQTT_USERNAME`, `MQTT_PASSWORD_FILE` | `admin` | Mosquitto dynamic security admin |
| `MQTT_PUBLIC_URL` | `ssl://C2_PUBLIC_HOST:8883` | broker URL given to Pilot 2 at bind |
| `C2_PUBLIC_URL` | `https://C2_PUBLIC_HOST` | API host given to Pilot 2 at bind |
| `ENROLLMENT_TTL` / `PILOT_TOKEN_TTL` | `15m` / `24h` | pairing code / `X-Auth-Token` lifetime |
| `BIND_MAX_FAIL` / `BIND_LOCKOUT` | `10` / `15m` | wrong pairing codes per IP |
| `MINIO_URL` | — | how c2-server reaches MinIO, e.g. `http://minio:9000`; empty = uploads off |
| `MINIO_PUBLIC_URL` | `https://C2_PUBLIC_HOST:9000` | S3 URL for Pilot 2 and photo links |
| `MINIO_ACCESS_KEY`, `MINIO_SECRET_KEY_FILE` | `c2-server` | c2-server's MinIO user (not root) |
| `MINIO_REGION` | `us-east-1` | |
| `MEDIA_BUCKET` / `THUMB_BUCKET` | `c2-media` / `c2-thumbs` | |
| `MEDIA_KEEP_DAYS` | `365` | |
| `MEDIA_STS_TTL` / `MEDIA_URL_TTL` | `1h` / `30m` | Pilot upload keys (15m–12h) / presigned links |
| `CONTROL_TAKEOFF_ENABLED` | `false` | takeoff from the console, see Click-to-fly |
| `MAP_FILE` | — | offline map (PMTiles), see Offline map; compose sets `/map/basemap.pmtiles` |
| `SRS_RTMP_PUBLIC` | `rtmp://C2_PUBLIC_HOST:1935/live` | where Pilot 2 pushes live video |
| `SRS_CANDIDATE` | `C2_PUBLIC_HOST` | compose only: address browsers send WebRTC to; use an IP for Firefox |
| `MEDIA_LOCAL_TZ` | `Asia/Bangkok` | zone of Pilot times without one |

Every secret `X` can be given as `X_FILE` (Docker secret) or, in dev, `X`.

## Release

GitLab CI builds `registry.gitlab.com/djic2poc/djic2poc-api/c2-server:<commit>`
on every push to `main` (merge requests only check that it builds).
The POC server pulls by tag (`C2_SERVER_TAG`) and `docker compose up -d`;
roll back by setting the previous tag. Schema changes only via migrations.
