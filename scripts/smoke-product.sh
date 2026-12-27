#!/usr/bin/env bash
# Product smoke test against built bin/yumme-server and bin/yumme binaries:
# migration -> initial admin -> login -> workspace -> CLI -> remote /mcp -> PAT revoke.
# Uses an ephemeral database (dropped on exit) and requires local PostgreSQL, Redis, and RustFS.
# Never prints plaintext tokens, passwords, or master keys.
set -eu

container=${YUMME_SMOKE_PG_CONTAINER:-yumme-postgres-1}
pg_host=${YUMME_SMOKE_PG_HOST:-localhost}
pg_port=${YUMME_SMOKE_PG_PORT:-5432}
database=${YUMME_SMOKE_PG_DATABASE:-yumme_smoke}
dsn_user=${YUMME_SMOKE_PG_USER:-demo}
dsn_password=${YUMME_SMOKE_PG_PASSWORD:-$dsn_user}
public_addr=${YUMME_SMOKE_PUBLIC_ADDR:-127.0.0.1:18080}
admin_addr=${YUMME_SMOKE_ADMIN_ADDR:-127.0.0.1:18082}
admin_base="http://${admin_addr}"
base_url="http://${public_addr}"
object_store_endpoint=${YUMME_SMOKE_OBJECT_STORE_ENDPOINT:-http://127.0.0.1:9000}
object_store_bucket=${YUMME_SMOKE_OBJECT_STORE_BUCKET:-yumme-test}
# Pass object store credentials only via environment variables.
export OBJECT_STORE_ACCESS_KEY=${YUMME_SMOKE_OBJECT_STORE_ACCESS_KEY:-yumme-demo}
export OBJECT_STORE_SECRET_KEY=${YUMME_SMOKE_OBJECT_STORE_SECRET_KEY:-yumme-demo-secret}
username="smoke-admin"
password="smoke-only-password-000"

server_bin=${PLATFORM_BIN:-bin/yumme-server}
cli_bin=${CLI_BIN:-bin/yumme}
test -x "$server_bin" || { echo "Missing ${server_bin}; run make build-server first" >&2; exit 1; }
test -x "$cli_bin" || { echo "Missing ${cli_bin}; run make build-cli first" >&2; exit 1; }
dsn="postgres://${dsn_user}:${dsn_password}@${pg_host}:${pg_port}/${database}?sslmode=disable"

run_pg_sql() {
  if command -v psql >/dev/null 2>&1; then
    PGPASSWORD="$dsn_password" psql -h "$pg_host" -p "$pg_port" -U "$dsn_user" -d postgres -v ON_ERROR_STOP=1 -c "$1" >/dev/null
  else
    docker exec "$container" psql -U "$dsn_user" -d postgres -v ON_ERROR_STOP=1 -c "$1" >/dev/null
  fi
}

cookies=$(mktemp)
cli_dir=$(mktemp -d)
server_pid=""

cleanup() {
  if [ -n "${server_pid:-}" ]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  run_pg_sql "DROP DATABASE IF EXISTS \"$database\" WITH (FORCE)" >/dev/null 2>&1 || true
  rm -f "$cookies"
  rm -rf "$cli_dir"
}
trap cleanup EXIT INT TERM

MASTER_KEY=$(openssl rand -base64 32)
export MASTER_KEY

run_pg_sql "DROP DATABASE IF EXISTS \"$database\" WITH (FORCE)"
run_pg_sql "CREATE DATABASE \"$database\" OWNER \"$dsn_user\""

"$server_bin" migrate --database-url "$dsn" | grep -q "数据库迁移完成"
printf '%s' "$password" | "$server_bin" admin init --database-url "$dsn" --username "$username" --password-stdin >/dev/null

"$server_bin" serve \
  --database-url "$dsn" \
  --redis-addr localhost:6379 \
  --public-addr "$public_addr" \
  --admin-addr "$admin_addr" \
  --public-base-url "$base_url" \
  --object-store-endpoint "$object_store_endpoint" \
  --object-store-bucket "$object_store_bucket" \
  --allow-local-http &
server_pid=$!

for _ in $(seq 1 80); do
  curl -fsS "$admin_base/healthz" >/dev/null 2>&1 && break
  sleep 0.1
done
curl -fsS "$admin_base/healthz" | grep -q '"status":"ok"' || { echo "healthz not ready" >&2; exit 1; }
echo "PASS server started after migration and admin init"

csrf=$(curl -fsS -c "$cookies" "$base_url/auth/csrf" | sed -n 's/.*"csrfToken":"\([^"]*\)".*/\1/p')
test -n "$csrf"
curl -fsS -b "$cookies" -c "$cookies" -X POST "$base_url/api/platform.v1.IdentityService/Login" \
  -H "Content-Type: application/json" -H "X-CSRF-Token: $csrf" \
  --data "{\"username\":\"$username\",\"password\":\"$password\"}" | grep -q '"instanceAdmin":true'
echo "PASS login verified instance admin"

csrf=$(curl -fsS -b "$cookies" "$base_url/auth/csrf" | sed -n 's/.*"csrfToken":"\([^"]*\)".*/\1/p')
curl -fsS -b "$cookies" -X POST "$base_url/api/platform.v1.WorkspaceService/CreateWorkspace" \
  -H "Content-Type: application/json" -H "X-CSRF-Token: $csrf" \
  --data '{"name":"Smoke Space","slug":"smoke-space"}' | grep -q '"slug":"smoke-space"'
echo "PASS workspace created and persisted"

curl -fsS "$base_url/.well-known/oauth-authorization-server" | grep -q '"grant_types_supported"'
echo "PASS OAuth authorization server metadata available"

# Mint a temporary full-scope PAT in memory (never echo plaintext).
expires_at=$(node -e 'console.log(new Date(Date.now() + 3600_000).toISOString())')
csrf=$(curl -fsS -b "$cookies" "$base_url/auth/csrf" | sed -n 's/.*"csrfToken":"\([^"]*\)".*/\1/p')
pat_json=$(curl -fsS -b "$cookies" -X POST "$base_url/api/platform.v1.IdentityService/CreateAccessToken" \
  -H "Content-Type: application/json" -H "X-CSRF-Token: $csrf" \
  --data "{\"name\":\"smoke-pat\",\"expiresAt\":\"$expires_at\",\"scopes\":[\"workspace\",\"app\",\"platform\"]}")
pat_id=$(printf '%s' "$pat_json" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0,"utf8")); console.log(d.token && d.token.id || "");')
pat_token=$(printf '%s' "$pat_json" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0,"utf8")); console.log(d.plaintext || "");')
test -n "$pat_id" && test -n "$pat_token"
echo "PASS temporary PAT minted"

# Exercise the compiled yumme CLI binary against the live server.
YUMME_TOKEN="$pat_token" "$cli_bin" --config-dir "$cli_dir" --server "$base_url" --allow-local-http workspace list | grep -q 'smoke-space'
cli_ws_out=$(YUMME_TOKEN="$pat_token" "$cli_bin" --config-dir "$cli_dir" --server "$base_url" --allow-local-http workspace create "CLI Smoke Space" --slug cli-smoke)
cli_ws_id=$(printf '%s' "$cli_ws_out" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0,"utf8")); if (!d.workspace || d.workspace.slug !== "cli-smoke") process.exit(1); console.log(d.workspace.id || "");')
test -n "$cli_ws_id"
YUMME_TOKEN="$pat_token" "$cli_bin" --config-dir "$cli_dir" --server "$base_url" --allow-local-http app list --workspace "$cli_ws_id" | grep -q '{}'
echo "PASS CLI binary workspace and app commands verified"

# Exercise the real remote /mcp Streamable HTTP endpoint.
curl -fsS "$base_url/.well-known/oauth-protected-resource/mcp" | grep -q '"authorization_servers"'
unauth_headers=$(mktemp)
unauth_code=$(curl -sS -D "$unauth_headers" -o /dev/null -w '%{http_code}' -X POST "$base_url/mcp" \
  -H "Content-Type: application/json" -H "Accept: application/json, text/event-stream" \
  --data '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"smoke","version":"1.0"}}}')
test "$unauth_code" = "401"
grep -qi '^www-authenticate: Bearer' "$unauth_headers"
rm -f "$unauth_headers"

mcp_call() {
  curl -fsS -X POST "$base_url/mcp" \
    -H "Authorization: Bearer $pat_token" \
    -H "Content-Type: application/json" \
    -H "Accept: application/json, text/event-stream" \
    --data "$1"
}

mcp_call '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"smoke","version":"1.0"}}}' | grep -q '"protocolVersion"'
tools_resp=$(mcp_call '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}')
printf '%s' "$tools_resp" | grep -q 'runtime_setting_get'
printf '%s' "$tools_resp" | grep -q 'runtime_setting_update'
printf '%s' "$tools_resp" | grep -q 'catalog_deploy_template'

ws_resp=$(mcp_call '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"workspace_list","arguments":{}}}')
printf '%s' "$ws_resp" | grep -q 'smoke-space'
printf '%s' "$ws_resp" | grep -q 'cli-smoke'

get_resp=$(mcp_call '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"runtime_setting_get","arguments":{}}}')
printf '%s' "$get_resp" | grep -q '"auditRetentionDays":90'
printf '%s' "$get_resp" | grep -q '"oauthEnabled":true'
setting_rev=$(printf '%s' "$get_resp" | node -e '
  const raw = require("node:fs").readFileSync(0, "utf8");
  const line = raw.split(/\r?\n/).find((l) => l.startsWith("data: "));
  const body = JSON.parse(line ? line.slice(6) : raw);
  const text = body.result && body.result.content && body.result.content[0] && body.result.content[0].text;
  const parsed = text ? JSON.parse(text) : (body.result && body.result.structuredContent);
  console.log(parsed && parsed.revision !== undefined ? parsed.revision : "");
')
test -n "$setting_rev"

upd_resp=$(mcp_call "{\"jsonrpc\":\"2.0\",\"id\":5,\"method\":\"tools/call\",\"params\":{\"name\":\"runtime_setting_update\",\"arguments\":{\"auditRetentionDays\":120,\"oauthEnabled\":true,\"oauthOfflineMaxDays\":30,\"expectedRevision\":${setting_rev}}}}")
printf '%s' "$upd_resp" | grep -q '"auditRetentionDays":120'
get_after=$(mcp_call '{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"runtime_setting_get","arguments":{}}}')
printf '%s' "$get_after" | grep -q '"auditRetentionDays":120'
echo "PASS remote /mcp contract verified"

# Revoke the temporary PAT and confirm immediate 401 on /mcp.
csrf=$(curl -fsS -b "$cookies" "$base_url/auth/csrf" | sed -n 's/.*"csrfToken":"\([^"]*\)".*/\1/p')
curl -fsS -b "$cookies" -X POST "$base_url/api/platform.v1.IdentityService/RevokeAccessToken" \
  -H "Content-Type: application/json" -H "X-CSRF-Token: $csrf" \
  --data "{\"tokenId\":\"$pat_id\"}" >/dev/null
revoked_code=$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$base_url/mcp" \
  -H "Authorization: Bearer $pat_token" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  --data '{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{}}')
test "$revoked_code" = "401"
echo "PASS revoked PAT rejected immediately on /mcp"

echo "SMOKE PASS"
