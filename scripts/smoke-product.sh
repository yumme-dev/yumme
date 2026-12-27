#!/usr/bin/env bash
# 产品冒烟：对构建产物做最小真实链路验证（迁移→首位管理员→启动→登录→创建空间→OAuth 元数据）。
# 使用临时数据库 yumme_smoke，结束后删除；需要本机 PostgreSQL/Redis/RustFS（docker compose 基础设施）。
# 对象存储沿用 compose 的集成测试桶 yumme-test：控制面启动时只写入并删除探针对象，不留残余。
set -eu

container=${YUMME_SMOKE_PG_CONTAINER:-yumme-postgres-1}
database=${YUMME_SMOKE_PG_DATABASE:-yumme_smoke}
dsn_user=${YUMME_SMOKE_PG_USER:-demo}
public_addr=${YUMME_SMOKE_PUBLIC_ADDR:-127.0.0.1:18080}
admin_addr=${YUMME_SMOKE_ADMIN_ADDR:-127.0.0.1:18082}
admin_base="http://127.0.0.1:18082"
base_url="http://127.0.0.1:18080"
object_store_endpoint=${YUMME_SMOKE_OBJECT_STORE_ENDPOINT:-http://127.0.0.1:9000}
object_store_bucket=${YUMME_SMOKE_OBJECT_STORE_BUCKET:-yumme-test}
# 凭据只经环境变量传给控制面，与生产推荐方式一致，不出现在进程参数里。
export OBJECT_STORE_ACCESS_KEY=${YUMME_SMOKE_OBJECT_STORE_ACCESS_KEY:-yumme-demo}
export OBJECT_STORE_SECRET_KEY=${YUMME_SMOKE_OBJECT_STORE_SECRET_KEY:-yumme-demo-secret}
username="smoke-admin"
password="smoke-only-password-000"

server_bin=${PLATFORM_BIN:-bin/yumme-server}
test -x "$server_bin" || { echo "缺少 ${server_bin}，请先 make build-server" >&2; exit 1; }
dsn="postgres://$dsn_user:$dsn_user@localhost:5432/$database?sslmode=disable"

cleanup() {
  if [ -n "${server_pid:-}" ]; then
    kill "$server_pid" 2>/dev/null || true
    wait "$server_pid" 2>/dev/null || true
  fi
  docker exec "$container" psql -U "$dsn_user" -d postgres -c "DROP DATABASE IF EXISTS $database" >/dev/null 2>&1 || true
}
trap cleanup EXIT INT TERM

MASTER_KEY=$(openssl rand -base64 32)
export MASTER_KEY

docker exec "$container" psql -U "$dsn_user" -d postgres -c "DROP DATABASE IF EXISTS $database" >/dev/null
docker exec "$container" psql -U "$dsn_user" -d postgres -c "CREATE DATABASE $database OWNER $dsn_user" >/dev/null

"$server_bin" migrate --database-url "$dsn" | grep -q "数据库迁移完成"
printf '%s' "$password" | "$server_bin" admin init --database-url "$dsn" --username "$username" --password-stdin >/dev/null

"$server_bin" serve --database-url "$dsn" --redis-addr localhost:6379 --public-addr "$public_addr" --admin-addr "$admin_addr" --public-base-url "$base_url" --object-store-endpoint "$object_store_endpoint" --object-store-bucket "$object_store_bucket" --allow-local-http &
server_pid=$!

for _ in $(seq 1 80); do
  curl -fsS "$admin_base/healthz" >/dev/null 2>&1 && break
  sleep 0.1
done
curl -fsS "$admin_base/healthz" | grep -q '"status":"ok"' || { echo "healthz 未就绪" >&2; exit 1; }
echo "PASS 迁移与管理员初始化后控制面启动"

cookies=$(mktemp)
csrf=$(curl -fsS -c "$cookies" "$base_url/auth/csrf" | sed -n 's/.*"csrfToken":"\([^"]*\)".*/\1/p')
test -n "$csrf"
curl -fsS -b "$cookies" -c "$cookies" -X POST "$base_url/api/platform.v1.IdentityService/Login" -H "Content-Type: application/json" -H "X-CSRF-Token: $csrf" --data "{\"username\":\"$username\",\"password\":\"$password\"}" | grep -q '"instanceAdmin":true'
echo "PASS 真实登录并识别实例管理员"

csrf=$(curl -fsS -b "$cookies" "$base_url/auth/csrf" | sed -n 's/.*"csrfToken":"\([^"]*\)".*/\1/p')
curl -fsS -b "$cookies" -X POST "$base_url/api/platform.v1.WorkspaceService/CreateWorkspace" -H "Content-Type: application/json" -H "X-CSRF-Token: $csrf" --data '{"name":"冒烟空间","slug":"smoke-space"}' | grep -q '"slug":"smoke-space"'
echo "PASS 创建工作空间并持久化"

curl -fsS "$base_url/.well-known/oauth-authorization-server" | grep -q '"grant_types_supported"'
echo "PASS OAuth 元数据可用"

rm -f "$cookies"
echo "SMOKE PASS"
