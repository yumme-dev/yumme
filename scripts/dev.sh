#!/usr/bin/env bash
# 本机开发一键启动：准备依赖、密钥、专用开发库和首位管理员，再在前台启动控制面。
#
# 用法：
#   scripts/dev.sh            准备环境并启动控制面（前台运行，Ctrl-C 停止），等同 make dev
#   scripts/dev.sh prepare    只准备环境，不启动控制面（VS Code 的 preLaunchTask 使用）
#   scripts/dev.sh reset      丢弃专用开发库与本机状态，下次启动时重新初始化
#
# 每次运行依次做：
#   1. 用 docker compose 启动 PostgreSQL、Redis、RustFS，并创建开发桶（可重复执行）；
#   2. Generate one instance master key in var/dev/config.yaml on first run.
#      （权限 0600；var/ 已被 .gitignore 忽略，不会入库）；
#   3. 使用专用数据库 yumme_dev，不碰 compose 的默认库 demo。开发期迁移基线 migrations/*.sql
#      会原地修改，内容与上次初始化时不同，就丢弃并重建该库，再迁移并创建管理员 admin；
#   4. 构建 var/dev/yumme-server，并以 var/dev/config.yaml 启动控制面。
#
# 专用库是可丢弃的开发数据，不要在里面放需要保留的内容。重建不会清理 RustFS 桶里的旧归档，
# 需要彻底清空时执行 docker compose down -v。
#
# 可选环境变量（只影响本次运行）：
#   YUMME_DEV_PG_DATABASE   专用库名，必须以 yumme_dev 开头，默认 yumme_dev
#   YUMME_DEV_PUBLIC_ADDR   控制台监听地址，默认 127.0.0.1:8080
#   YUMME_DEV_ADMIN_ADDR    管理监听地址，默认 127.0.0.1:8082
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "${root}"

state_dir=var/dev
config_file=${state_dir}/config.yaml
admin_file=${state_dir}/admin.env
schema_file=${state_dir}/schema.sha256
binary=${state_dir}/yumme-server

database=${YUMME_DEV_PG_DATABASE:-yumme_dev}
pg_user=demo # compose.yaml 里 postgres 服务的 POSTGRES_USER
public_addr=${YUMME_DEV_PUBLIC_ADDR:-127.0.0.1:8080}
admin_addr=${YUMME_DEV_ADMIN_ADDR:-127.0.0.1:8082}
admin_username=admin

log() { printf '[dev] %s\n' "$*"; }
die() { printf '[dev] 错误：%s\n' "$*" >&2; exit 1; }

# 重建会 DROP DATABASE，库名必须是专用库，且只含可直接拼进 SQL 的字符。
case "${database}" in
  yumme_dev*) ;;
  *) die "YUMME_DEV_PG_DATABASE 必须以 yumme_dev 开头（当前 ${database}），防止误重建其他库" ;;
esac
case "${database}" in
  *[!a-z0-9_]*) die "YUMME_DEV_PG_DATABASE 只能包含小写字母、数字和下划线" ;;
esac

need() { command -v "${1}" >/dev/null 2>&1 || die "缺少命令 ${1}（${2}）"; }
need docker "启动 PostgreSQL、Redis 和 RustFS"
need go "构建控制面"
need openssl "生成密钥"
docker compose version >/dev/null 2>&1 || die "需要 docker compose 插件"

# client_min_messages=warning 压掉 DROP DATABASE IF EXISTS 在库不存在时的 NOTICE。
psql_admin() {
  docker compose exec -T -e PGOPTIONS="-c client_min_messages=warning" postgres \
    psql -q -v ON_ERROR_STOP=1 -U "${pg_user}" -d postgres -At "$@"
}

sha256_stdin() {
  if command -v shasum >/dev/null 2>&1; then shasum -a 256; else sha256sum; fi | cut -d' ' -f1
}

start_infra() {
  log "启动 PostgreSQL、Redis 和 RustFS"
  # compose 里的 postgres 没有命名卷，数据在容器的匿名卷里，重建容器会丢数据，
  # 所以只补启动缺失的容器；compose.yaml 里的服务定义变了需要重建时请自行 docker compose up -d。
  docker compose up -d --wait --no-recreate postgres redis rustfs
  local output
  if ! output=$(docker compose run --rm -T rustfs-init </dev/null 2>&1); then
    printf '%s\n' "${output}" >&2
    die "创建对象存储桶失败"
  fi
}

write_config() {
  local master_key
  master_key=$(openssl rand -base64 32)
  (
    umask 077
    cat >"${config_file}" <<EOF
# 由 scripts/dev.sh 生成，仅用于本机开发。含密钥，不要提交或分发。
# 丢失 master-key 后，专用库里已加密的数据无法解密；删除本文件会同时让专用库在下次启动时重建。
database-url: "postgres://${pg_user}:${pg_user}@localhost:5432/${database}?sslmode=disable"
redis-addr: "localhost:6379"
master-key: "${master_key}"
object-store-endpoint: "http://127.0.0.1:9000"
object-store-bucket: "yumme-source"
object-store-access-key: "yumme-demo"
object-store-secret-key: "yumme-demo-secret"
allow-local-http: true
EOF
  )
}

ensure_config() {
  mkdir -p "${state_dir}"
  chmod 700 "${state_dir}"
  if [ ! -f "${config_file}" ]; then
    log "首次运行，生成开发配置 ${config_file}"
    write_config
    # 新密钥解不开旧库里的加密数据，清空库的初始化标记，强制重建。
    : >"${schema_file}"
  fi
}

build_server() {
  if [ ! -f internal/controlplane/webui/dist/index.html ]; then
    if [ ! -d web/node_modules ]; then
      log "安装前端依赖"
      make install
    fi
    log "构建内嵌前端产物"
    make web-build
  fi
  log "构建控制面 ${binary}"
  go build -o "${binary}" ./cmd/yumme-server
}

db_exists() { [ "$(psql_admin -c "SELECT 1 FROM pg_database WHERE datname = '${database}'")" = 1 ]; }

needs_rebuild() {
  db_exists || return 0
  [ -f "${schema_file}" ] || return 0
  [ -f "${admin_file}" ] || return 0
  [ "$(cat "${schema_file}")" = "${schema_hash}" ] || return 0
  return 1
}

rebuild_database() {
  log "重建专用库 ${database}（首次初始化，或迁移基线、密钥有变化）"
  psql_admin -c "DROP DATABASE IF EXISTS ${database} WITH (FORCE)"
  psql_admin -c "CREATE DATABASE ${database} OWNER ${pg_user}"
  "${binary}" migrate --config "${config_file}" >/dev/null
  local password
  password=$(openssl rand -base64 24 | tr -d '/+=' | cut -c1-24)
  printf '%s' "${password}" | "${binary}" admin init --config "${config_file}" --username "${admin_username}" --password-stdin >/dev/null
  (
    umask 077
    printf 'YUMME_DEV_ADMIN_USER=%s\nYUMME_DEV_ADMIN_PASSWORD=%s\n' "${admin_username}" "${password}" >"${admin_file}"
  )
  # 全部成功后才写初始化标记；中途失败时下次运行会重新重建。
  printf '%s\n' "${schema_hash}" >"${schema_file}"
}

show_summary() {
  # shellcheck disable=SC1090
  . "${admin_file}"
  cat <<EOF
[dev] 环境就绪
  控制台   http://${public_addr}
  管理员   ${YUMME_DEV_ADMIN_USER} / ${YUMME_DEV_ADMIN_PASSWORD}
  对象存储 http://127.0.0.1:9001（RustFS 控制台，账号 yumme-demo，密码 yumme-demo-secret）
  专用库   ${database}
  配置     ${config_file}
  重置     scripts/dev.sh reset
EOF
}

serve() {
  log "启动控制面，按 Ctrl-C 停止"
  exec "${binary}" serve --config "${config_file}" \
    --public-addr "${public_addr}" --admin-addr "${admin_addr}" --public-base-url "http://${public_addr}"
}

reset() {
  log "丢弃专用库 ${database} 与 ${state_dir} 下的本机状态"
  docker compose up -d --wait --no-recreate postgres
  psql_admin -c "DROP DATABASE IF EXISTS ${database} WITH (FORCE)"
  rm -f "${config_file}" "${admin_file}" "${schema_file}" "${binary}"
  log "已重置，下次运行 scripts/dev.sh 会重新生成密钥并初始化"
}

mode=${1:-up}
case "${mode}" in
  up | prepare)
    start_infra
    ensure_config
    build_server
    schema_hash=$(cat migrations/*.sql | sha256_stdin)
    if needs_rebuild; then
      rebuild_database
    else
      "${binary}" migrate --config "${config_file}" >/dev/null
    fi
    show_summary
    if [ "${mode}" = up ]; then
      serve
    fi
    ;;
  reset)
    reset
    ;;
  *)
    die "未知子命令 ${mode}，可用：prepare、reset，或不带参数直接启动"
    ;;
esac
