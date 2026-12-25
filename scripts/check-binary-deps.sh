#!/usr/bin/env bash
set -euo pipefail

check_dependencies() {
  local entry=$1 forbidden=$2 dependencies matches
  dependencies=$(go list -deps "$entry")
  matches=$(awk -v pattern="$forbidden" '$0 ~ pattern' <<< "$dependencies")
  if [[ -n "$matches" ]]; then
    printf '%s 包含超出分发边界的依赖\n%s\n' "$entry" "$matches" >&2
    return 1
  fi
}

database='^gorm[.]io/|^github[.]com/jackc/pgx/|/internal/infra/store(/|$)'
kubernetes='^k8s[.]io/client-go/|/internal/infra/(kube|workerexec)(/|$)'
server='/internal/(controlplane|domains|bff)(/|$)|/internal/transport/workergateway(/|$)'
worker='/internal/transport/(workercli|workerclient)(/|$)'
# 对象存储（S3 SDK）只属于控制面：源码归档由控制面读写，CLI 与 worker 经控制面传输，不直连存储。
objectstore='/internal/infra/objectstore(/|$)|^github[.]com/aws/'

check_dependencies ./cmd/yumme "$database|$kubernetes|$server|$worker|$objectstore"
check_dependencies ./cmd/yumme-server "$kubernetes|$worker|/internal/transport/clientcli(/|$)"
check_dependencies ./cmd/yumme-worker "$database|$server|$objectstore|/internal/transport/clientcli(/|$)"
