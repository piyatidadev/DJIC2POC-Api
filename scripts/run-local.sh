#!/bin/sh
# Runs c2-server with `go run` against the dev stack's Postgres, Redis and
# Mosquitto and MinIO (from Docker-compose.yaml), using deploy/.env.dev and
# deploy/dev-secrets/. Listens on :8080; `npm run dev` in DJIC2POC-Client
# forwards /api/* to it. Same as scripts/run-local.ps1, for Linux/macOS/WSL.
#
#   sh scripts/run-local.sh              # starts the dependencies first
#   sh scripts/run-local.sh --no-docker  # dependencies already up
#
# Variables already set in the shell win over deploy/.env.dev, e.g.
#   LOG_LEVEL=info sh scripts/run-local.sh
set -eu
cd "$(dirname "$0")/.."

# deploy/.env.dev: KEY=VALUE lines, # comments
while IFS= read -r line || [ -n "$line" ]; do
	line=$(printf '%s' "$line" | tr -d '\r')
	case "$line" in '' | '#'*) continue ;; esac
	key=${line%%=*}
	val=${line#*=}
	eval "[ -n \"\${$key+x}\" ]" || export "$key=$val"
done < deploy/.env.dev

if [ "${1:-}" != "--no-docker" ]; then
	# SRS asks the c2-server on this machine, not the container.
	export SRS_HOOK_ORIGIN="${SRS_HOOK_ORIGIN:-http://host.docker.internal:8080}"
	docker volume create dji-c2_pgdata >/dev/null # no-op if it exists
	docker compose -f Docker-compose.yaml up -d postgres redis mosquitto minio minio-init srs
	# Traefik publishes Mosquitto on localhost:1883 and MinIO on :9000; --no-deps keeps it from
	# starting the containerised c2-server and web.
	docker compose -f Docker-compose.yaml up -d --no-deps traefik
	# Stop the containerised c2-server so it does not run beside this one.
	docker compose -f Docker-compose.yaml stop c2-server
fi

# The same settings compose gives c2-server, pointed at localhost.
: "${PG_DSN:=postgres://$POSTGRES_USER@localhost:3434/$POSTGRES_DB?sslmode=disable}"
: "${PG_PASSWORD:=$POSTGRES_PASSWORD}"
: "${REDIS_URL:=redis://localhost:6379/0}"
: "${JWT_KEY_FILE:=deploy/dev-secrets/jwt_key}"
: "${BOOTSTRAP_ADMIN_PASSWORD_FILE:=deploy/dev-secrets/bootstrap_admin_password}"
: "${MQTT_URL:=tcp://localhost:1883}"
: "${MQTT_USERNAME:=admin}"
: "${MQTT_PASSWORD_FILE:=deploy/dev-secrets/mqtt_admin_password}"
: "${MINIO_URL:=http://localhost:9000}" # through Traefik
: "${MINIO_PUBLIC_URL:=http://localhost:9000}"
: "${MINIO_ACCESS_KEY:=c2-server}"
: "${MINIO_SECRET_KEY_FILE:=deploy/dev-secrets/minio_c2_password}"
: "${MAP_FILE:=deploy/map/basemap.pmtiles}"
export PG_DSN PG_PASSWORD REDIS_URL JWT_KEY_FILE BOOTSTRAP_ADMIN_PASSWORD_FILE \
	MQTT_URL MQTT_USERNAME MQTT_PASSWORD_FILE \
	MINIO_URL MINIO_PUBLIC_URL MINIO_ACCESS_KEY MINIO_SECRET_KEY_FILE MAP_FILE

echo "c2-server on http://localhost:8080 (Ctrl+C to stop)"
exec go run ./cmd/c2-server
