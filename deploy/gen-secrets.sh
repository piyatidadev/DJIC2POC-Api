#!/bin/sh
# Create the Docker secrets used by compose.yaml. Existing files are kept, so
# running it again never rotates a secret by accident.
#
# Permissions: the folder is 0700 (only the deploying user can enter it) and
# files are 0444 so the non-root c2-server container (uid 65532) can read its
# bind-mounted copy. Compose file-based secrets do not support uid/mode.
set -eu
cd "$(dirname "$0")"
mkdir -p secrets
chmod 700 secrets

gen() { # name bytes
  f="secrets/$1"
  if [ -s "$f" ]; then echo "keep    $f"; return; fi
  umask 077
  head -c "$2" /dev/urandom | base64 | tr -d '\n/+=' | head -c "$(( $2 * 4 / 3 ))" > "$f"
  chmod 444 "$f"
  echo "created $f"
}

gen jwt_key 48
gen bootstrap_admin_password 18
gen mqtt_admin_password 24
gen minio_root_password 24
gen minio_c2_password 24

echo
echo "First admin password (change it after the first login):"
cat secrets/bootstrap_admin_password; echo
