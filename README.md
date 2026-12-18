# DJIC2POC-Api

Backend of the DJI C2 POC: `c2-server` (Go 1.26 + Fiber v2) and the
deployment files for the whole system. The web console lives in
[djic2poc-client](https://gitlab.com/djic2poc/djic2poc-client).

Design reference: `DJI_C2_POC_design.html` (14 Dec 2026).

## Status (Sprint 1, part 1)

| Done | Next |
|---|---|
| platform (config, log, PostgreSQL, Redis, migrations) | fleet + Pilot H5 bind |
| auth: login, refresh rotation, logout, `/me`, user admin, lockout | mqttbridge, c2-sim |
| append-only `audit_log` (writes) | telemetry on the map |
| compose (traefik, postgres+postgis, redis, c2-server, web), CI | Mosquitto, MinIO, SRS services |

## Layout

```
cmd/c2-server/        main: config → modules → HTTP
internal/platform/    config, logger, db, redisx, apperr, httpx
internal/auth/        domain, password (argon2id), token (JWT), usecase,
                      repository (pg + redis), handler, middleware, authtest
internal/audit/       append-only audit writer
migrations/           SQL, embedded in the binary, applied on start
api/openapi.yaml      web API contract (/api/v1)
deploy/               compose.yaml, compose.dev.yaml, traefik, secrets
```

Each module follows handler → usecase → repository. Other modules protect
routes with `middleware.RequireAuth` and `middleware.RequireRole`; the
role check always happens on the server.

## Run locally

Requires Docker with Compose 2.24+ (Docker Desktop, or Docker Engine in
WSL). Clone both projects from https://gitlab.com/djic2poc side by side:

```
DJI C2 POC/
├─ DJIC2POC-Api/
└─ DJIC2POC-Client/
```

Then, in `DJIC2POC-Api`, create the database volume (once per machine) and
start everything (web, c2-server, PostgreSQL/PostGIS, Redis, Traefik); the
migrations are applied on start:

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
`deploy/dev-secrets/`, so it needs no setup. Port 80 and 127.0.0.1:5434 /
6379 must be free.

A real server instead copies `deploy/.env.example` to `deploy/.env`, runs
`sh deploy/gen-secrets.sh`, `docker volume create dji-c2_pgdata` and starts
`docker compose -f deploy/compose.yaml --env-file deploy/.env up -d`.

Without Docker for the web, run `c2-server` with `go run ./cmd/c2-server`
(Postgres and Redis from the dev compose) and `npm run dev` in the client;
Next.js forwards `/api/*` to `http://localhost:8080`.

## Tests

```sh
go test ./...                                                    # unit
TEST_PG_DSN=postgres://postgres:develop@localhost:5434/c2_test?sslmode=disable \
  go test -tags integration ./...                                # needs PostGIS
```

The integration tests use the dev stack's PostGIS (`localhost:5434`, login
from `deploy/.env.dev`). Create the test database once, and again if the
`dji-c2_pgdata` volume is recreated:

```sh
docker compose -f Docker-compose.yaml exec postgres psql -U postgres -c "CREATE DATABASE c2_test"
```

In VS Code, add `"gopls": {"buildFlags": ["-tags=integration"]}` to your
settings so the `*_integration_test.go` files are analysed.

## Configuration

| Variable | Default | |
|---|---|---|
| `C2_ENV` | `prod` | `dev` allows `COOKIE_SECURE=false` and pretty logs |
| `C2_HTTP_ADDR` | `:8080` | |
| `PG_DSN`, `PG_PASSWORD_FILE` | — | password is read from the secret file |
| `REDIS_URL` | `redis://localhost:6379/0` | |
| `JWT_KEY_FILE` | — | ≥ 32 bytes |
| `ACCESS_TTL` / `REFRESH_TTL` | `15m` / `168h` | |
| `LOGIN_MAX_FAIL` / `LOGIN_LOCKOUT` | `5` / `15m` | per IP + username |
| `TRUSTED_PROXIES` | — | CIDRs whose `X-Forwarded-For` is trusted |
| `BOOTSTRAP_ADMIN_USER`, `BOOTSTRAP_ADMIN_PASSWORD_FILE` | `admin` | used only when `users` is empty |
| `MIGRATE_ON_START` | `true` | |
| `TELEMETRY_KEEP_DAYS` | `180` | daily `telemetry_point` partitions older than this are dropped hourly |

Every secret `X` can be given as `X_FILE` (Docker secret) or, in dev, `X`.

## Release

GitLab CI builds `registry.gitlab.com/djic2poc/djic2poc-api/c2-server:<commit>`
on every push to `main` (merge requests only check that it builds).
The POC server pulls by tag (`C2_SERVER_TAG`) and `docker compose up -d`;
roll back by setting the previous tag. Schema changes only via migrations.
