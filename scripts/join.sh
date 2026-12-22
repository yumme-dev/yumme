#!/usr/bin/env bash
# Yumme cluster node join script (AI Agent friendly; adds compute capacity to an existing k3s cluster).
#
# Notes:
#   - A Yumme k3s cluster only needs a single cluster-level yumme-worker;
#   - A new node only joins as a k3s agent: kube-scheduler schedules workloads onto it automatically and it is included in cluster-wide Kubelet metrics collection;
#   - This script handles China/global image mirrors, server connectivity preflight, and syncing the server's built-in private registry CA/registries.yaml;
#   - Supports --non-interactive, --dry-run, --json (stdout emits strict JSON only; all logs go to stderr).

set -euo pipefail

SERVER_URL="${YUMME_K3S_SERVER_URL:-}"
TOKEN="${YUMME_K3S_TOKEN:-}"
REGION="${YUMME_REGION:-auto}"
NODE_NAME="${YUMME_NODE_NAME:-}"
NODE_IP="${YUMME_NODE_IP:-}"
REGISTRY_ENDPOINT="${YUMME_REGISTRY_ENDPOINT:-}"
REGISTRY_CA_FILE="${YUMME_REGISTRY_CA_FILE:-}"
REGISTRY_CA_B64="${YUMME_REGISTRY_CA_B64:-}"
REGISTRY_MIRROR="${YUMME_REGISTRY_MIRROR:-}"
DATA_DIR="${YUMME_DATA_DIR:-}"
NON_INTERACTIVE=false
DRY_RUN=false
JSON_OUTPUT=false
FORCE=false
BUILD_ROLE="none"

CURRENT_STAGE="init"
EXIT_REPORTED=false

usage() {
  cat >&2 <<'EOF'
用法：
  # Remote execution without git clone (China example):
  curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/yumme-dev/yumme/main/scripts/join.sh | sudo bash -s -- \
    --server-url https://<主节点IP>:6443 --token <k3s-node-token> --region cn [选项]

  # Or run from a repo checkout:
  sudo bash scripts/join.sh --server-url https://<主节点IP>:6443 --token <k3s-node-token> [选项]

必填参数：
  --server-url <url>            k3s 主节点 API 地址（例如 https://10.0.0.10:6443）
  --token <token>               k3s 节点加入令牌（主节点默认 /var/lib/rancher/k3s/server/node-token；主节点自定义 --data-dir 时为 <data-dir>/k3s/server/node-token）

常用选项：
  --region <auto|cn|global>     网络区域：国内(cn)、国外(global)或自动探测(auto，默认)
  --node-name <name>            可选自定义节点名（缺省使用宿主机 hostname）
  --node-ip <ip>                可选显式指定本机内网 IP
  --data-dir <path>             本节点 k3s 数据目录（默认 /var/lib/rancher/k3s；自定义如 /data/yumme 时 k3s 运行态与容器镜像落 <path>/k3s，与主节点 install.sh 的 --data-dir 保持一致）
  --registry-endpoint <host:pt> 可选主节点内置私有镜像仓库地址（例如 10.0.0.10:30500）
  --registry-ca-file <path>     可选内部 CA 证书 PEM 文件路径（与 --registry-endpoint 配合）
  --registry-ca-b64 <base64>    可选内部 CA 证书 Base64 内容（便于 AI Agent 单命令执行，无需传文件）
  --registry-mirror <url>       覆盖国内 Docker Hub 镜像加速地址（逗号分隔）
  --build-role <role>           可选节点构建角色：none（默认，不参与构建）、shared（共享构建节点）、dedicated（专用构建节点，自动打 yumme.dev/build-only 标签与 NoSchedule taint）
  --non-interactive             非交互模式（AI Agent 推荐）
  --dry-run                     仅执行环境与网络预检，不改动系统
  --json                        在 stdout 输出严格 JSON 结果（日志全部输出到 stderr）
  --force                       忽略非致命预检告警继续执行
  -h, --help                    显示帮助

退出码约定：
  0  成功 / dry-run 预检通过
  2  参数无效或缺失
  10 权限不足或系统/架构不支持
  11 宿主机资源不足
  12 与主节点 6443 端口连通性检查失败
  20 k3s-agent 安装或启动失败
EOF
}

log() {
  printf '[yumme-join][%s] %s\n' "${CURRENT_STAGE}" "$*" >&2
}

json_escape() {
  local s="${1:-}"
  s="${s//\\/\\\\}"
  s="${s//\"/\\\"}"
  s="${s//$'\n'/\\n}"
  s="${s//$'\r'/\\r}"
  s="${s//$'\t'/\\t}"
  printf '%s' "${s}"
}

emit_error() {
  local code="$1"
  local message="$2"
  local hint="${3:-}"
  EXIT_REPORTED=true
  if [[ "${JSON_OUTPUT}" == "true" ]]; then
    printf '{"ok":false,"code":%d,"stage":"%s","message":"%s","hint":"%s"}\n' \
      "${code}" "$(json_escape "${CURRENT_STAGE}")" "$(json_escape "${message}")" "$(json_escape "${hint}")"
  else
    printf '[yumme-join][ERROR][code=%d][stage=%s] %s\n' "${code}" "${CURRENT_STAGE}" "${message}" >&2
    if [[ -n "${hint}" ]]; then
      printf '[yumme-join][HINT] %s\n' "${hint}" >&2
    fi
  fi
  exit "${code}"
}

on_unexpected_exit() {
  local status=$?
  if [[ "${status}" -ne 0 && "${EXIT_REPORTED}" != "true" ]]; then
    if [[ "${JSON_OUTPUT}" == "true" ]]; then
      printf '{"ok":false,"code":%d,"stage":"%s","message":"节点加入过程中发生未预期错误，请查看 stderr 日志","hint":"检查主节点 6443 与 8472/udp 安全组规则后重试"}\n' \
        "${status}" "$(json_escape "${CURRENT_STAGE}")"
    fi
  fi
}
trap on_unexpected_exit EXIT

# ---------- Data storage paths (--data-dir / YUMME_DATA_DIR env var, default /var/lib/rancher/k3s) ----------
_normalized_data_dir=""

# Validate and normalize a data directory (same rules as install.sh): strip trailing slashes (fall back to / when the result is empty);
# must be an absolute path, must not be the root directory /, and must contain no whitespace or ".." path segments.
# On success writes the normalized result into the global _normalized_data_dir and returns 0; on invalid input returns 1.
validate_data_dir() {
  local p="${1:-}"
  local dotdot_re='(^|/)\.\.(/|$)'
  while [[ "${p}" == */ ]]; do
    p="${p%/}"
  done
  if [[ -z "${p}" ]]; then
    p="/"
  fi
  if [[ "${p}" != /* ]]; then return 1; fi
  if [[ "${p}" == "/" ]]; then return 1; fi
  if [[ "${p}" =~ [[:space:]] ]]; then return 1; fi
  if [[ "${p}" =~ ${dotdot_re} ]]; then return 1; fi
  _normalized_data_dir="${p}"
  return 0
}

# Resolve effective paths from DATA_DIR: default /var/lib/rancher/k3s; with a custom <P>, k3s runtime state and
# container images go to <P>/k3s (the PVC storage path is decided uniformly by the server's install.sh --default-local-storage-path, so agents need not set it).
resolve_data_dirs() {
  local p="${1:-}"
  while [[ "${p}" == */ ]]; do
    p="${p%/}"
  done
  if [[ -z "${p}" || "${p}" == "/var/lib/rancher/k3s" ]]; then
    RESOLVED_DATA_DIR="/var/lib/rancher/k3s"
    K3S_DATA_DIR="/var/lib/rancher/k3s"
  else
    RESOLVED_DATA_DIR="${p}"
    K3S_DATA_DIR="${p}/k3s"
  fi
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --server-url) SERVER_URL="${2:-}"; shift 2 ;;
    --token) TOKEN="${2:-}"; shift 2 ;;
    --region) REGION="${2:-}"; shift 2 ;;
    --node-name) NODE_NAME="${2:-}"; shift 2 ;;
    --node-ip) NODE_IP="${2:-}"; shift 2 ;;
    --data-dir) DATA_DIR="${2:-}"; shift 2 ;;
    --registry-endpoint) REGISTRY_ENDPOINT="${2:-}"; shift 2 ;;
    --registry-ca-file) REGISTRY_CA_FILE="${2:-}"; shift 2 ;;
    --registry-ca-b64) REGISTRY_CA_B64="${2:-}"; shift 2 ;;
    --registry-mirror) REGISTRY_MIRROR="${2:-}"; shift 2 ;;
    --build-role) BUILD_ROLE="${2:-}"; shift 2 ;;
    --non-interactive) NON_INTERACTIVE=true; shift ;;
    --dry-run) DRY_RUN=true; shift ;;
    --json) JSON_OUTPUT=true; shift ;;
    --force) FORCE=true; shift ;;
    -h|--help) usage; EXIT_REPORTED=true; exit 0 ;;
    *) emit_error 2 "未知参数: $1" "执行 --help 查看可用参数" ;;
  esac
done

CURRENT_STAGE="validate-args"
if [[ -z "${SERVER_URL}" ]]; then
  emit_error 2 "缺少必填参数 --server-url" "例如 --server-url https://10.0.0.10:6443"
fi
if [[ "${SERVER_URL}" != https://* ]]; then
  emit_error 2 "--server-url 必须以 https:// 开头" "k3s 控制面端口默认使用 HTTPS 6443"
fi
if [[ -z "${TOKEN}" ]]; then
  emit_error 2 "缺少必填参数 --token" "可从主节点 /var/lib/rancher/k3s/server/node-token 获取"
fi
case "${REGION}" in
  auto|cn|global) ;;
  *) emit_error 2 "无效的 --region: ${REGION}" "仅支持 auto、cn 或 global" ;;
esac
case "${BUILD_ROLE}" in
  none|shared|dedicated) ;;
  *) emit_error 2 "无效的 --build-role: ${BUILD_ROLE}" "仅支持 none、shared 或 dedicated" ;;
esac
if [[ -n "${REGISTRY_CA_FILE}" && ! -f "${REGISTRY_CA_FILE}" ]]; then
  emit_error 2 "指定的 --registry-ca-file 不存在: ${REGISTRY_CA_FILE}" ""
fi

# Validate the optional --data-dir (exit immediately if invalid), then resolve effective paths
if [[ -n "${DATA_DIR}" ]]; then
  if ! validate_data_dir "${DATA_DIR}"; then
    emit_error 2 "无效的 --data-dir: ${DATA_DIR}" "必须是绝对路径（以 / 开头）、不能为根目录 /、不能包含空白字符或 .. 路径段，例如 --data-dir /data/yumme"
  fi
  DATA_DIR="${_normalized_data_dir}"
fi
resolve_data_dirs "${DATA_DIR}"

CURRENT_STAGE="preflight"
OS_NAME="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH_RAW="$(uname -m)"
case "${ARCH_RAW}" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) ARCH="${ARCH_RAW}" ;;
esac

detect_cpu_cores() {
  if command -v nproc >/dev/null 2>&1; then nproc
  elif [[ "${OS_NAME}" == "darwin" ]]; then sysctl -n hw.ncpu
  else echo 2; fi
}
detect_mem_mib() {
  if [[ -r /proc/meminfo ]]; then awk '/MemTotal:/ {printf "%d", $2/1024}' /proc/meminfo
  elif [[ "${OS_NAME}" == "darwin" ]]; then awk -v b="$(sysctl -n hw.memsize)" 'BEGIN {printf "%d", b/1024/1024}'
  else echo 2048; fi
}
detect_region() {
  if [[ "${REGION}" != "auto" ]]; then printf '%s' "${REGION}"; return; fi
  if command -v curl >/dev/null 2>&1; then
    if curl -fsS --connect-timeout 3 --max-time 5 -o /dev/null https://get.k3s.io 2>/dev/null; then
      printf 'global'; return
    fi
    if curl -fsS --connect-timeout 3 --max-time 5 -o /dev/null https://rancher-mirror.rancher.cn 2>/dev/null; then
      printf 'cn'; return
    fi
  fi
  printf 'global'
}

CPU_CORES="$(detect_cpu_cores)"
MEM_MIB="$(detect_mem_mib)"
RESOLVED_REGION="$(detect_region)"
EFFECTIVE_NODE_NAME="${NODE_NAME:-$(hostname)}"

if [[ "${OS_NAME}" != "linux" && "${DRY_RUN}" != "true" ]]; then
  emit_error 10 "集群节点加入仅支持 Linux 主机（当前: ${OS_NAME}）" ""
fi
# Accept both amd64 and arm64 hosts: k3s and the managed build images are
# multi-arch; other architectures still require --force.
if [[ "${ARCH}" != "amd64" && "${ARCH}" != "arm64" && "${DRY_RUN}" != "true" && "${FORCE}" != "true" ]]; then
  emit_error 10 "当前受管应用仅认证 linux/amd64 与 linux/arm64 节点（当前: ${ARCH}）" "如需强行加入请追加 --force"
fi
if [[ "${EUID:-$(id -u)}" -ne 0 && "${DRY_RUN}" != "true" ]]; then
  emit_error 10 "安装 k3s-agent 需要 root 权限" "请使用 sudo bash scripts/join.sh ..."
fi
if [[ "${MEM_MIB}" -lt 900 && "${FORCE}" != "true" ]]; then
  emit_error 11 "可用内存过低（${MEM_MIB} MiB），建议工作节点至少 1 GiB 内存" "使用 --force 可强制继续"
fi

# Check connectivity to the server node on 6443 (only enforced outside dry-run, or when reachable)
SERVER_HOSTPORT="${SERVER_URL#https://}"
SERVER_HOSTPORT="${SERVER_HOSTPORT%%/*}"
SERVER_HOST="${SERVER_HOSTPORT%:*}"
SERVER_PORT="${SERVER_HOSTPORT##*:}"
[[ "${SERVER_HOST}" == "${SERVER_PORT}" ]] && SERVER_PORT="6443"

REACHABLE=false
if command -v curl >/dev/null 2>&1; then
  if curl -sk --connect-timeout 3 --max-time 5 -o /dev/null "${SERVER_URL}/ping" 2>/dev/null || \
     curl -sk --connect-timeout 3 --max-time 5 -o /dev/null "${SERVER_URL}/livez" 2>/dev/null; then
    REACHABLE=true
  fi
fi

if [[ "${DRY_RUN}" == "true" ]]; then
  EXIT_REPORTED=true
  if [[ "${JSON_OUTPUT}" == "true" ]]; then
    printf '{"ok":true,"dry_run":true,"stage":"preflight","os":"%s","arch":"%s","build_role":"%s","cpu_cores":%d,"memory_mib":%d,"node_name":"%s","region":"%s","data_dir":"%s","k3s_data_dir":"%s","server_url":"%s","server_reachable":%s,"sync_registry":%s}\n' \
      "${OS_NAME}" "${ARCH}" "${BUILD_ROLE}" "${CPU_CORES}" "${MEM_MIB}" \
      "$(json_escape "${EFFECTIVE_NODE_NAME}")" "${RESOLVED_REGION}" \
      "$(json_escape "${RESOLVED_DATA_DIR}")" "$(json_escape "${K3S_DATA_DIR}")" \
      "$(json_escape "${SERVER_URL}")" "${REACHABLE}" \
      "$([[ -n "${REGISTRY_ENDPOINT}" ]] && echo true || echo false)"
  else
    log "预检完成（--dry-run 未改动系统）：node=${EFFECTIVE_NODE_NAME} region=${RESOLVED_REGION} build_role=${BUILD_ROLE} reachable=${REACHABLE}"
  fi
  exit 0
fi

if [[ "${REACHABLE}" != "true" && "${FORCE}" != "true" ]]; then
  emit_error 12 "无法访问主节点 ${SERVER_URL}（TCP ${SERVER_PORT}）" "请检查内网连通性与安全组是否放行 6443/tcp 与 8472/udp（Flannel VXLAN）"
fi

# Configure image mirror acceleration and trust for the built-in private registry (so the new node can pull images from the server's built-in registry)
CURRENT_STAGE="configure-registries"
mkdir -p /etc/rancher/k3s
CA_DST="/etc/rancher/k3s/yumme-internal-ca.crt"
HAS_CA=false
if [[ -n "${REGISTRY_CA_FILE}" ]]; then
  cp -f "${REGISTRY_CA_FILE}" "${CA_DST}"
  chmod 0644 "${CA_DST}"
  HAS_CA=true
elif [[ -n "${REGISTRY_CA_B64}" ]]; then
  printf '%s' "${REGISTRY_CA_B64}" | base64 -d > "${CA_DST}"
  chmod 0644 "${CA_DST}"
  HAS_CA=true
fi

if [[ "${RESOLVED_REGION}" == "cn" ]]; then
  K3S_INSTALL_URL="https://rancher-mirror.rancher.cn/k3s/k3s-install.sh"
  K3S_INSTALL_MIRROR="cn"
  if [[ -n "${REGISTRY_MIRROR}" ]]; then
    DEFAULT_DOCKER_MIRRORS="${REGISTRY_MIRROR}"
  else
    _cn_docker_mirrors=""
    _tc_code="$(curl -sS --connect-timeout 2 --max-time 3 -o /dev/null -w '%{http_code}' https://mirror.ccs.tencentyun.com/v2/ 2>/dev/null || true)"
    if [[ "${_tc_code}" == "200" || "${_tc_code}" == "401" ]]; then
      _cn_docker_mirrors="https://mirror.ccs.tencentyun.com,"
    fi
    DEFAULT_DOCKER_MIRRORS="${_cn_docker_mirrors}https://docker.m.daocloud.io,https://docker.1ms.run"
  fi
  # For ghcr.io prefer the mirror with the fastest measured throughput; fall back in order on failure, and ultimately to ghcr.io itself
  DEFAULT_GHCR_MIRRORS="https://ghcr.dockerproxy.net,https://ghcr.nju.edu.cn,https://ghcr.m.daocloud.io"
else
  K3S_INSTALL_URL="https://get.k3s.io"
  K3S_INSTALL_MIRROR=""
  DEFAULT_DOCKER_MIRRORS="${REGISTRY_MIRROR:-}"
  DEFAULT_GHCR_MIRRORS=""
fi

{
  echo "mirrors:"
  if [[ -n "${DEFAULT_DOCKER_MIRRORS}" ]]; then
    echo '  "docker.io":'
    echo "    endpoint:"
    IFS=',' read -ra _mirrors <<< "${DEFAULT_DOCKER_MIRRORS}"
    for m in "${_mirrors[@]}"; do
      m="$(echo "${m}" | xargs)"
      [[ -n "${m}" ]] && printf '      - "%s"\n' "${m}"
    done
  fi
  if [[ -n "${DEFAULT_GHCR_MIRRORS}" ]]; then
    echo '  "ghcr.io":'
    echo "    endpoint:"
    IFS=',' read -ra _ghcr_mirrors <<< "${DEFAULT_GHCR_MIRRORS}"
    for m in "${_ghcr_mirrors[@]}"; do
      m="$(echo "${m}" | xargs)"
      [[ -n "${m}" ]] && printf '      - "%s"\n' "${m}"
    done
  fi
  if [[ -n "${REGISTRY_ENDPOINT}" && "${HAS_CA}" == "true" ]]; then
    echo "configs:"
    printf '  "%s":\n' "${REGISTRY_ENDPOINT}"
    echo "    tls:"
    printf '      ca_file: "%s"\n' "${CA_DST}"
    echo '  "yumme-registry.yumme-system.svc.cluster.local:5000":'
    echo "    tls:"
    printf '      ca_file: "%s"\n' "${CA_DST}"
  fi
} > /etc/rancher/k3s/registries.yaml

# Install and start k3s-agent
CURRENT_STAGE="install-k3s-agent"
# With a custom --data-dir, create the directory first so both the k3s-agent installer and its runtime state live there
mkdir -p "${K3S_DATA_DIR}"
AGENT_EXEC="agent --node-name=${EFFECTIVE_NODE_NAME} --data-dir=${K3S_DATA_DIR}"
if [[ -n "${NODE_IP}" ]]; then
  AGENT_EXEC+=" --node-ip=${NODE_IP}"
fi
# Wire the requested build role into the agent's node labels/taint so the
# cluster-level worker and the BuildKit DaemonSets classify this node without
# manual kubectl steps (shared -> build-node label only; dedicated -> also the
# build-only label plus the NoSchedule taint).
case "${BUILD_ROLE}" in
  shared)
    AGENT_EXEC+=" --node-label=yumme.dev/build-node=true"
    ;;
  dedicated)
    AGENT_EXEC+=" --node-label=yumme.dev/build-node=true --node-label=yumme.dev/build-only=true --node-taint=yumme.dev/build-only=true:NoSchedule"
    ;;
  none) ;;
esac

log "正在将节点 ${EFFECTIVE_NODE_NAME} 加入集群 ${SERVER_URL}（region=${RESOLVED_REGION}，k3s 数据目录=${K3S_DATA_DIR}）..."
if [[ -n "${K3S_INSTALL_MIRROR}" ]]; then
  curl -sfL "${K3S_INSTALL_URL}" | INSTALL_K3S_MIRROR="${K3S_INSTALL_MIRROR}" K3S_URL="${SERVER_URL}" K3S_TOKEN="${TOKEN}" INSTALL_K3S_EXEC="${AGENT_EXEC}" K3S_DATA_DIR="${K3S_DATA_DIR}" sh - >&2 || \
    emit_error 20 "k3s-agent 安装失败（国内镜像源）" "请检查网络或令牌是否正确"
else
  curl -sfL "${K3S_INSTALL_URL}" | K3S_URL="${SERVER_URL}" K3S_TOKEN="${TOKEN}" INSTALL_K3S_EXEC="${AGENT_EXEC}" K3S_DATA_DIR="${K3S_DATA_DIR}" sh - >&2 || \
    emit_error 20 "k3s-agent 安装失败" "国内主机请使用 --region cn"
fi

# Wait for k3s-agent to become active
CURRENT_STAGE="verify-agent"
for _ in $(seq 1 30); do
  if systemctl is-active --quiet k3s-agent 2>/dev/null; then
    break
  fi
  sleep 2
done
if ! systemctl is-active --quiet k3s-agent 2>/dev/null; then
  emit_error 20 "k3s-agent 服务未能进入 active 状态" "请执行 journalctl -u k3s-agent -n 50 排查"
fi

CURRENT_STAGE="done"
EXIT_REPORTED=true
if [[ "${JSON_OUTPUT}" == "true" ]]; then
  printf '{"ok":true,"stage":"done","node_name":"%s","region":"%s","build_role":"%s","data_dir":"%s","k3s_data_dir":"%s","server_url":"%s","registry_synced":%s,"service_active":true,"note":"集群级 yumme-worker 将在数秒内自动发现本节点并纳入调度与指标采集，无需在本节点安装 yumme-worker"}\n' \
    "$(json_escape "${EFFECTIVE_NODE_NAME}")" "${RESOLVED_REGION}" "${BUILD_ROLE}" "$(json_escape "${RESOLVED_DATA_DIR}")" "$(json_escape "${K3S_DATA_DIR}")" "$(json_escape "${SERVER_URL}")" \
    "$([[ -n "${REGISTRY_ENDPOINT}" && "${HAS_CA}" == "true" ]] && echo true || echo false)"
else
  cat >&2 <<EOF

============================================================
节点 ${EFFECTIVE_NODE_NAME} 已成功加入 Yumme k3s 集群！
  - 构建角色: ${BUILD_ROLE}（none=不参与构建 / shared=共享构建节点 / dedicated=专用构建节点）；
  - 集群级 yumme-worker 将在 15 秒内自动发现本节点并在「全局管理 → 执行节点 → 集群机器」展示；
  - 新部署的应用将自动由 kube-scheduler 调度至集群内就绪节点，并自动纳入 Kubelet 指标采集；
  - 无需在本节点安装 yumme-worker 或 BuildKit。
============================================================
EOF
fi
