#!/usr/bin/env bash
# Reset local E2E database: drop/create dedicated DB, run migrations, and init admin.
# For ephemeral E2E instances only; never point at a database with real data.
# Usage: scripts/reset-e2e.sh [admin_username] [admin_password]
set -eu

container=${YUMME_E2E_PG_CONTAINER:-yumme-postgres-1}
pg_host=${YUMME_E2E_PG_HOST:-localhost}
pg_port=${YUMME_E2E_PG_PORT:-5432}
database=${YUMME_E2E_PG_DATABASE:-yumme_e2e}
dsn_user=${YUMME_E2E_PG_USER:-demo}
dsn_password=${YUMME_E2E_PG_PASSWORD:-$dsn_user}
username=${1:-e2eadmin}
password=${2:-e2e-admin-password}
binary=${E2E_PLATFORM_BIN:-bin/yumme-server}

test -x "$binary" || { echo "Missing ${binary}; run make build-server first" >&2; exit 1; }

run_pg_sql() {
  if command -v psql >/dev/null 2>&1; then
    PGPASSWORD="$dsn_password" psql -h "$pg_host" -p "$pg_port" -U "$dsn_user" -d postgres -v ON_ERROR_STOP=1 -c "$1" >/dev/null
  else
    docker exec "$container" psql -U "$dsn_user" -d postgres -v ON_ERROR_STOP=1 -c "$1" >/dev/null
  fi
}

run_pg_sql "DROP DATABASE IF EXISTS \"$database\" WITH (FORCE)"
run_pg_sql "CREATE DATABASE \"$database\" OWNER \"$dsn_user\""

dsn="postgres://${dsn_user}:${dsn_password}@${pg_host}:${pg_port}/${database}?sslmode=disable"
"$binary" migrate --database-url "$dsn"
printf '%s' "$password" | "$binary" admin init --database-url "$dsn" --username "$username" --password-stdin >/dev/null
echo "E2E database reset (${database}, admin ${username})"
