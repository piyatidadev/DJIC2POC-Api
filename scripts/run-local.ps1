# Runs c2-server with `go run` against the dev stack's Postgres, Redis and
# Mosquitto and MinIO (from Docker-compose.yaml), using deploy/.env.dev and
# deploy/dev-secrets/. Listens on :8080; `npm run dev` in DJIC2POC-Client
# forwards /api/* to it.
#
#   powershell -ExecutionPolicy Bypass -File scripts/run-local.ps1
#   powershell -ExecutionPolicy Bypass -File scripts/run-local.ps1 -NoDocker   # dependencies already up
#
# Variables already set in the shell win over deploy/.env.dev, e.g.
#   $env:LOG_LEVEL="info"; powershell -ExecutionPolicy Bypass -File scripts/run-local.ps1
param([switch]$NoDocker)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
Set-Location $root

function Set-DefaultEnv([string]$Name, [string]$Value) {
    if (-not (Test-Path "env:$Name")) { Set-Item "env:$Name" $Value }
}

# deploy/.env.dev: KEY=VALUE lines, # comments
foreach ($line in Get-Content 'deploy/.env.dev') {
    if ($line -match '^\s*([A-Za-z_][A-Za-z0-9_]*)=(.*)$') {
        Set-DefaultEnv $Matches[1] $Matches[2].Trim()
    }
}

if (-not $NoDocker) {
    # SRS asks the c2-server on this machine, not the container.
    Set-DefaultEnv 'SRS_HOOK_ORIGIN' 'http://host.docker.internal:8080'
    docker volume create dji-c2_pgdata | Out-Null   # no-op if it exists
    docker compose -f Docker-compose.yaml up -d postgres redis mosquitto minio minio-init srs
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    # Traefik publishes Mosquitto on localhost:1883 and MinIO on :9000; --no-deps keeps it from
    # starting the containerised c2-server and web.
    docker compose -f Docker-compose.yaml up -d --no-deps traefik
    if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
    # Stop the containerised c2-server so it does not run beside this one.
    docker compose -f Docker-compose.yaml stop c2-server
}

# The same settings compose gives c2-server, pointed at localhost.
Set-DefaultEnv 'PG_DSN' "postgres://$($env:POSTGRES_USER)@localhost:3434/$($env:POSTGRES_DB)?sslmode=disable"
Set-DefaultEnv 'PG_PASSWORD' $env:POSTGRES_PASSWORD
Set-DefaultEnv 'REDIS_URL' 'redis://localhost:6379/0'
Set-DefaultEnv 'JWT_KEY_FILE' 'deploy/dev-secrets/jwt_key'
Set-DefaultEnv 'BOOTSTRAP_ADMIN_PASSWORD_FILE' 'deploy/dev-secrets/bootstrap_admin_password'
Set-DefaultEnv 'MQTT_URL' 'tcp://localhost:1883'
Set-DefaultEnv 'MQTT_USERNAME' 'admin'
Set-DefaultEnv 'MQTT_PASSWORD_FILE' 'deploy/dev-secrets/mqtt_admin_password'
Set-DefaultEnv 'MINIO_URL' 'http://localhost:9000'   # through Traefik
Set-DefaultEnv 'MINIO_PUBLIC_URL' 'http://localhost:9000'
Set-DefaultEnv 'MINIO_ACCESS_KEY' 'c2-server'
Set-DefaultEnv 'MINIO_SECRET_KEY_FILE' 'deploy/dev-secrets/minio_c2_password'
Set-DefaultEnv 'MAP_FILE' 'deploy/map/basemap.pmtiles'

Write-Host "c2-server on http://localhost:8080 (Ctrl+C to stop)"
go run ./cmd/c2-server
exit $LASTEXITCODE
