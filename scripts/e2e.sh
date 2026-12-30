#!/usr/bin/env bash
# End-to-end Playwright runner against an ephemeral yumme-server, temporary
# PostgreSQL database, and isolated Redis DB index.
# Compatible with macOS bash 3.2 and Linux CI.
set -eu

server_bin=${YUMME_E2E_SERVER_BIN:-bin/yumme-server}
test -x "$server_bin" || { echo "Missing ${server_bin}; run make build-server first" >&2; exit 1; }

pg_container=${YUMME_E2E_PG_CONTAINER:-yumme-postgres-1}
pg_host=${YUMME_E2E_PG_HOST:-localhost}
pg_port=${YUMME_E2E_PG_PORT:-5432}
pg_user=${YUMME_E2E_PG_USER:-demo}
pg_password=${YUMME_E2E_PG_PASSWORD:-$pg_user}
database=${YUMME_E2E_PG_DATABASE:-yumme_e2e_$$}

redis_container=${YUMME_E2E_REDIS_CONTAINER:-yumme-redis-1}
redis_host=${YUMME_E2E_REDIS_HOST:-127.0.0.1}
redis_port=${YUMME_E2E_REDIS_PORT:-6379}
redis_db=${YUMME_E2E_REDIS_DB:-13}

object_store_endpoint=${YUMME_E2E_OBJECT_STORE_ENDPOINT:-http://127.0.0.1:9000}
object_store_bucket=${YUMME_E2E_OBJECT_STORE_BUCKET:-yumme-test}
# Pass object store credentials only via environment variables.
export OBJECT_STORE_ACCESS_KEY=${YUMME_E2E_OBJECT_STORE_ACCESS_KEY:-yumme-demo}
export OBJECT_STORE_SECRET_KEY=${YUMME_E2E_OBJECT_STORE_SECRET_KEY:-yumme-demo-secret}

username=${YUMME_E2E_USERNAME:-e2eadmin}
password=${YUMME_E2E_PASSWORD:-e2e-admin-password}

find_free_port() {
  node -e 'const net = require("node:net"); const s = net.createServer(); s.listen(0, "127.0.0.1", () => { console.log(s.address().port); s.close(); });'
}

run_pg_sql() {
  if command -v psql >/dev/null 2>&1; then
    PGPASSWORD="$pg_password" psql -h "$pg_host" -p "$pg_port" -U "$pg_user" -d postgres -v ON_ERROR_STOP=1 -c "$1" >/dev/null
  else
    docker exec "$pg_container" psql -U "$pg_user" -d postgres -v ON_ERROR_STOP=1 -c "$1" >/dev/null
  fi
}

flush_redis_db() {
  if command -v redis-cli >/dev/null 2>&1; then
    redis-cli -h "$redis_host" -p "$redis_port" -n "$redis_db" FLUSHDB >/dev/null
  elif command -v docker >/dev/null 2>&1 && docker exec "$redis_container" redis-cli ping >/dev/null 2>&1; then
    docker exec "$redis_container" redis-cli -n "$redis_db" FLUSHDB >/dev/null
  else
    node -e '
      const net = require("node:net");
      const host = process.argv[1];
      const port = Number(process.argv[2]);
      const db = process.argv[3];
      const sock = net.createConnection({ host, port });
      let buf = "";
      sock.setTimeout(5000);
      sock.on("connect", () => {
        sock.write(`*2\r\n$6\r\nSELECT\r\n$${Buffer.byteLength(db)}\r\n${db}\r\n*1\r\n$7\r\nFLUSHDB\r\n*1\r\n$4\r\nQUIT\r\n`);
      });
      sock.on("data", (chunk) => { buf += chunk.toString("utf8"); });
      sock.on("end", () => {
        const lines = buf.trim().split("\r\n");
        if (lines.length < 2 || lines[0] !== "+OK" || lines[1] !== "+OK") {
          console.error("Unexpected Redis response:", buf);
          process.exit(1);
        }
      });
      sock.on("timeout", () => { console.error("Redis flush timeout"); process.exit(1); });
      sock.on("error", (err) => { console.error(err.message); process.exit(1); });
    ' "$redis_host" "$redis_port" "$redis_db"
  fi
}

public_port=${YUMME_E2E_PUBLIC_PORT:-$(find_free_port)}
admin_port=${YUMME_E2E_ADMIN_PORT:-$(find_free_port)}
while [ "$admin_port" = "$public_port" ]; do
  admin_port=$(find_free_port)
done

worker_port=$(find_free_port)
while [ "$worker_port" = "$public_port" ] || [ "$worker_port" = "$admin_port" ]; do
  worker_port=$(find_free_port)
done

dsn="postgres://${pg_user}:${pg_password}@${pg_host}:${pg_port}/${database}?sslmode=disable"
public_base="http://127.0.0.1:${public_port}"
admin_base="http://127.0.0.1:${admin_port}"
server_log=$(mktemp)
tls_dir=$(mktemp -d)
server_pid=""

cleanup() {
  if [ -n "${server_pid:-}" ]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  run_pg_sql "DROP DATABASE IF EXISTS \"$database\" WITH (FORCE)" >/dev/null 2>&1 || true
  flush_redis_db >/dev/null 2>&1 || true
  rm -rf "$tls_dir"
  rm -f "$server_log"
  rm -rf web/test-results
}
trap cleanup EXIT INT TERM

cat > "$tls_dir/ca.cnf" <<'EOF'
[req]
distinguished_name = dn
x509_extensions = ca_ext
prompt = no
[dn]
CN = E2E Worker CA
[ca_ext]
basicConstraints = critical, CA:TRUE
keyUsage = critical, keyCertSign, cRLSign
EOF
cat > "$tls_dir/server.cnf" <<'EOF'
[req]
distinguished_name = dn
prompt = no
[dn]
CN = E2E Worker Server
[server_ext]
subjectAltName = IP:127.0.0.1
keyUsage = digitalSignature, keyEncipherment
extendedKeyUsage = serverAuth
EOF
openssl req -x509 -newkey rsa:2048 -nodes -days 365 -config "$tls_dir/ca.cnf" -keyout "$tls_dir/worker-ca.key" -out "$tls_dir/worker-ca.crt" >/dev/null 2>&1
openssl req -new -newkey rsa:2048 -nodes -config "$tls_dir/server.cnf" -keyout "$tls_dir/worker.key" -out "$tls_dir/worker.csr" >/dev/null 2>&1
openssl x509 -req -in "$tls_dir/worker.csr" -CA "$tls_dir/worker-ca.crt" -CAkey "$tls_dir/worker-ca.key" -CAcreateserial -days 365 -extfile "$tls_dir/server.cnf" -extensions server_ext -out "$tls_dir/worker.crt" >/dev/null 2>&1
chmod 0600 "$tls_dir/worker-ca.key" "$tls_dir/worker-ca.crt" "$tls_dir/worker.key" "$tls_dir/worker.crt"

MASTER_KEY=$(openssl rand -base64 32)
export MASTER_KEY

# Clear any stale rate-limit keys in the dedicated test Redis DB.
flush_redis_db

run_pg_sql "DROP DATABASE IF EXISTS \"$database\" WITH (FORCE)"
run_pg_sql "CREATE DATABASE \"$database\" OWNER \"$pg_user\""

"$server_bin" migrate --database-url "$dsn" >/dev/null
printf '%s' "$password" | "$server_bin" admin init --database-url "$dsn" --username "$username" --password-stdin >/dev/null

"$server_bin" serve \
  --database-url "$dsn" \
  --redis-addr "redis://${redis_host}:${redis_port}/${redis_db}" \
  --public-addr "127.0.0.1:${public_port}" \
  --admin-addr "127.0.0.1:${admin_port}" \
  --worker-addr "127.0.0.1:${worker_port}" \
  --worker-ca-cert "${tls_dir}/worker-ca.crt" \
  --worker-ca-key "${tls_dir}/worker-ca.key" \
  --worker-cert "${tls_dir}/worker.crt" \
  --worker-key "${tls_dir}/worker.key" \
  --trusted-proxy-cidrs "127.0.0.1/32,::1/128" \
  --public-base-url "$public_base" \
  --object-store-endpoint "$object_store_endpoint" \
  --object-store-bucket "$object_store_bucket" \
  --allow-local-http >"$server_log" 2>&1 &
server_pid=$!

ready=0
for _ in $(seq 1 100); do
  if curl -fsS "${admin_base}/healthz" 2>/dev/null | grep -q '"status":"ok"'; then
    ready=1
    break
  fi
  if ! kill -0 "$server_pid" 2>/dev/null; then
    break
  fi
  sleep 0.1
done
if [ "$ready" -ne 1 ]; then
  echo "E2E server failed to become ready on ${admin_base}/healthz" >&2
  tail -n 60 "$server_log" >&2 || true
  exit 1
fi

YUMME_E2E_BASE_URL="$public_base" \
YUMME_E2E_USERNAME="$username" \
YUMME_E2E_PASSWORD="$password" \
pnpm --dir web exec playwright test --reporter=list "$@"
