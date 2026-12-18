# Development secrets — NOT secret

These fixed values let `docker compose -f Docker-compose.yaml up` (repo root) start the dev stack
with no setup. They are committed on purpose and are only used by
`deploy/compose.dev.yaml`.

| File | Value |
|---|---|
| Postgres login | user `postgres`, password `develop`, database `postgres` (`POSTGRES_*` in `deploy/.env.dev`) |
| `jwt_key` | 48-byte dev key |
| `bootstrap_admin_password` | `admindev1234` (log in as `admin`) |

Never use them on a server reachable by anyone else. Real deployments use
`deploy/secrets/` created by `deploy/gen-secrets.sh` (git-ignored).
