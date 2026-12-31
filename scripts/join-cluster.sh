#!/usr/bin/env bash
# Yumme remote cluster join script: deploy the cluster-level yumme-worker
# (one instance per cluster, 0 PVC, outbound mTLS to the control plane).
#
# Modes:
#   auto          detect: reachable cluster -> existing-k3s / existing-k8s,
#                 otherwise -> fresh-k3s (install k3s on this Linux host)
#   fresh-k3s     install k3s (server mode) with k3s defaults, then deploy
#   existing-k3s  use the reachable k3s cluster as-is; never installs k3s
#   existing-k8s  use the reachable standard Kubernetes cluster; never installs k3s
#
# Security contract: the one-time worker registration code (--token /
# --token-file) is NEVER echoed to stdout/stderr -- not in --dry-run plans,
# progress logs, or error messages. Prefer --token-file. All shell expansions
# are quoted; the script runs under set -euo pipefail.
#
# Exit codes:
#   0  success (or dry-run plan printed)
#   2  invalid or missing arguments
#   3  required tool missing (kubectl / curl)
#   4  cluster or control plane unreachable
#   5  deploy/cluster-worker package not found or render failed
#   6  kubectl apply / secret creation failed
#   7  k3s install or bootstrap failed
#   8  environment not supported (fresh-k3s requires root on Linux)

set -euo pipefail

MODE=""
DRY_RUN=false
SERVER_URL=""
TOKEN=""
TOKEN_FILE=""
CA_FILE=""
KUBECONFIG_PATH=""
NAMESPACE="yumme-system"
IMAGE="ghcr.io/yumme-dev/yumme-worker:latest"
STORAGE_CLASS=""
INGRESS_CLASS=""
INGRESS_NAMESPACE=""
INGRESS_POD_SELECTOR=""
DISABLE_NETWORK_POLICY=false
BUILDKIT_ADDR=""
WORKER_BUILD_CONCURRENCY="0"

RESOLVED_MODE=""
RESOLVED_STORAGE_CLASS=""
RESOLVED_INGRESS_CLASS=""
RESOLVED_INGRESS_NAMESPACE=""
RESOLVED_INGRESS_POD_SELECTOR=""
SERVER_CA_FILE=""
KCFLAGS=()
SECRET_TMPDIR=""

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PKG_DIR="${SCRIPT_DIR}/../deploy/cluster-worker"
K3S_KUBECONFIG="/etc/rancher/k3s/k3s.yaml"

log() { printf '[yumme-join-cluster] %s\n' "$*" >&2; }

die() {
  local code="$1"
  shift
  printf '[yumme-join-cluster][ERROR][code=%s] %s\n' "${code}" "$*" >&2
  exit "${code}"
}

usage() {
  cat <<'EOF'
用法：
  sudo bash scripts/join-cluster.sh --mode auto \
    --server https://<控制面地址>:8443 --token-file /path/to/register-token \
    [--ca-file /path/to/controlplane-ca.crt] [选项]

模式（--mode，必填）：
  auto          自动选择：kubectl 可连通既有集群 -> existing-k3s（节点
                kubeletVersion 含 +k3s，或本机存在 k3s 二进制/服务）或
                existing-k8s；连不通 -> fresh-k3s
  fresh-k3s     在本 Linux 主机安装 k3s（server 模式），套用 k3s 默认值
                （StorageClass local-path、IngressClass traefik）后部署 worker
  existing-k3s  直接使用可达的 k3s 集群；绝不安装 k3s
  existing-k8s  直接使用可达的标准 Kubernetes 集群；绝不安装 k3s

必填参数：
  --server <url>              控制面 worker 专用 HTTPS 入口（:8443，见
                              deploy/cluster-worker/controlplane-worker-exposure.yaml）
  --token <val>               全局管理员签发的一次性注册码（正式执行必填；
                              优先用 --token-file，避免进入 shell 历史与 ps 输出；
                              --dry-run 预览计划时可不提供）
  --token-file <path>         一次性注册码文件路径（与 --token 二选一）

常用选项：
  --ca-file <path>            控制面 CA 证书 PEM（自签部署；渲染为 worker 的
                              --server-ca-file，并创建 yumme-ca-bundle Secret）
  --kubeconfig <path>         传给 kubectl 的 kubeconfig（fresh-k3s 自动使用
                              /etc/rancher/k3s/k3s.yaml）
  --namespace <ns>            worker 部署命名空间（默认 yumme-system）
  --image <ref>               worker 镜像（默认 ghcr.io/yumme-dev/yumme-worker:latest）
  --storage-class <name>      应用持久卷 StorageClass（existing 模式缺省自动探测
                              集群默认 StorageClass；fresh-k3s 缺省 local-path）
  --ingress-class <name>      应用 IngressClass（缺省 traefik）
  --ingress-namespace <ns>    Ingress 控制器所在命名空间（缺省自动探测）
  --ingress-pod-selector <k=v> Ingress 控制器 Pod 选择器（缺省自动探测；
                              精确圈定 NetworkPolicy 放行来源，勿用 0.0.0.0/0）
  --disable-network-policy    跳过应用命名空间入站 NetworkPolicy 渲染
  --buildkit-addr <addr>      可选 BuildKit gRPC 地址（缺省空 = 本集群不承担构建）
  --worker-build-concurrency <n> 构建并发槽位 0-32（0 = 自动推导）
  --dry-run                   校验全部参数并打印将执行的动作，不做任何改动
  -h, --help                  显示本帮助

安全约定：注册码内容绝不回显（含 --dry-run 与错误信息）；注册码经临时文件
（0600）注入 Kubernetes Secret，不进入命令行参数。

退出码：0 成功；2 参数无效/缺失；3 缺少 kubectl/curl；4 集群不可达；
5 清单包缺失或渲染失败；6 apply/Secret 失败；7 k3s 安装失败；8 环境不支持。
EOF
}

# kc wraps kubectl with the resolved --kubeconfig flags; the ${VAR+...}
# expansion keeps empty arrays compatible with bash 3.2 + set -u.
kc() {
  kubectl ${KCFLAGS[@]+"${KCFLAGS[@]}"} "$@"
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode) MODE="${2:-}"; shift 2 ;;
    --server) SERVER_URL="${2:-}"; shift 2 ;;
    --token) TOKEN="${2:-}"; shift 2 ;;
    --token-file) TOKEN_FILE="${2:-}"; shift 2 ;;
    --ca-file) CA_FILE="${2:-}"; shift 2 ;;
    --kubeconfig) KUBECONFIG_PATH="${2:-}"; shift 2 ;;
    --namespace) NAMESPACE="${2:-}"; shift 2 ;;
    --image) IMAGE="${2:-}"; shift 2 ;;
    --storage-class) STORAGE_CLASS="${2:-}"; shift 2 ;;
    --ingress-class) INGRESS_CLASS="${2:-}"; shift 2 ;;
    --ingress-namespace) INGRESS_NAMESPACE="${2:-}"; shift 2 ;;
    --ingress-pod-selector) INGRESS_POD_SELECTOR="${2:-}"; shift 2 ;;
    --disable-network-policy) DISABLE_NETWORK_POLICY=true; shift ;;
    --buildkit-addr) BUILDKIT_ADDR="${2:-}"; shift 2 ;;
    --worker-build-concurrency) WORKER_BUILD_CONCURRENCY="${2:-}"; shift 2 ;;
    --dry-run) DRY_RUN=true; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die 2 "未知参数: $1（执行 --help 查看可用参数）" ;;
  esac
done

# ---------- argument validation (before any side effect; never logs tokens) ----------

load_token() {
  if [[ -n "${TOKEN}" && -n "${TOKEN_FILE}" ]]; then
    die 2 "--token 与 --token-file 只能提供其一"
  fi
  if [[ -n "${TOKEN_FILE}" ]]; then
    if [[ ! -r "${TOKEN_FILE}" ]]; then
      die 2 "--token-file 不可读: ${TOKEN_FILE}"
    fi
    # 取首个非空行并去掉行尾 CR；awk 只读取，绝不回显内容。
    TOKEN="$(awk 'NF { sub(/\r$/, ""); print; exit }' "${TOKEN_FILE}")"
  fi
}

validate_selector() {
  local value="$1"
  local part
  IFS=',' read -ra parts <<< "${value}"
  for part in "${parts[@]}"; do
    if [[ "${part}" != *=* || "${part}" == =* ]]; then
      die 2 "--ingress-pod-selector 必须是 k=v（逗号分隔多组）: ${value}"
    fi
  done
}

validate_args() {
  case "${MODE}" in
    auto|fresh-k3s|existing-k3s|existing-k8s) ;;
    "") die 2 "缺少必填参数 --mode（auto|fresh-k3s|existing-k3s|existing-k8s）" ;;
    *) die 2 "无效的 --mode: ${MODE}" ;;
  esac
  if [[ -z "${SERVER_URL}" ]]; then
    die 2 "缺少必填参数 --server（控制面 worker 专用 HTTPS 入口，如 https://cp.example.com:8443）"
  fi
  if [[ "${SERVER_URL}" != https://* ]]; then
    die 2 "--server 必须以 https:// 开头（worker 走 mTLS）: ${SERVER_URL}"
  fi
  if [[ ! "${NAMESPACE}" =~ ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$ || ${#NAMESPACE} -gt 63 ]]; then
    die 2 "无效的 --namespace（须为合法 Kubernetes 命名空间名）: ${NAMESPACE}"
  fi
  if [[ -z "${IMAGE}" ]]; then
    die 2 "--image 不能为空"
  fi
  if [[ -n "${INGRESS_POD_SELECTOR}" ]]; then
    validate_selector "${INGRESS_POD_SELECTOR}"
  fi
  if [[ ! "${WORKER_BUILD_CONCURRENCY}" =~ ^[0-9]+$ || ${WORKER_BUILD_CONCURRENCY} -gt 32 ]]; then
    die 2 "--worker-build-concurrency 必须是 0-32 的整数: ${WORKER_BUILD_CONCURRENCY}"
  fi
  if [[ -n "${CA_FILE}" && ! -r "${CA_FILE}" ]]; then
    die 2 "--ca-file 不可读: ${CA_FILE}"
  fi
  # 正式执行（非 dry-run）必须有注册码；该校验先于任何环境探测与改动。
  if [[ "${DRY_RUN}" != "true" && -z "${TOKEN}" ]]; then
    die 2 "缺少注册码：正式执行必须提供 --token-file（推荐）或 --token（--dry-run 预览可不提供）"
  fi
  if [[ -n "${KUBECONFIG_PATH}" && ! -r "${KUBECONFIG_PATH}" ]]; then
    die 2 "--kubeconfig 不可读: ${KUBECONFIG_PATH}"
  fi
  if [[ -n "${KUBECONFIG_PATH}" ]]; then
    KCFLAGS+=(--kubeconfig "${KUBECONFIG_PATH}")
  fi
  if [[ -n "${CA_FILE}" ]]; then
    SERVER_CA_FILE="/etc/yumme/ca/ca.crt"
  fi
}

# ---------- detection helpers (k3s flavor, StorageClass, ingress controller) ----------

# cluster_kubelet_versions prints the kubeletVersion list, or fails when the
# cluster is unreachable.
cluster_kubelet_versions() {
  kc get nodes -o 'jsonpath={.items[*].status.nodeInfo.kubeletVersion}' 2>/dev/null
}

local_k3s_present() {
  command -v k3s >/dev/null 2>&1 \
    || systemctl is-active --quiet k3s 2>/dev/null \
    || systemctl is-active --quiet k3s-agent 2>/dev/null
}

# resolve_mode maps --mode to the concrete execution mode.
resolve_mode() {
  case "${MODE}" in
    fresh-k3s|existing-k3s|existing-k8s)
      RESOLVED_MODE="${MODE}"
      ;;
    auto)
      if ! command -v kubectl >/dev/null 2>&1; then
        log "auto：未安装 kubectl，选择 fresh-k3s"
        RESOLVED_MODE="fresh-k3s"
        return
      fi
      local versions=""
      if versions="$(cluster_kubelet_versions)" && [[ -n "${versions//[[:space:]]/}" ]]; then
        if [[ "${versions}" == *k3s* ]]; then
          RESOLVED_MODE="existing-k3s"
        else
          RESOLVED_MODE="existing-k8s"
        fi
        return
      fi
      # 版本查询为空（可能 RBAC 受限或集群不可达）：可达且本机有 k3s 视为
      # existing-k3s，可达无 k3s 视为 existing-k8s，不可达走 fresh-k3s。
      if kc get nodes >/dev/null 2>&1; then
        if local_k3s_present; then
          RESOLVED_MODE="existing-k3s"
        else
          RESOLVED_MODE="existing-k8s"
        fi
      else
        log "auto：kubectl 无法访问既有集群，选择 fresh-k3s"
        RESOLVED_MODE="fresh-k3s"
      fi
      ;;
  esac
}

# ensure_cluster_reachable guards the existing-* execution paths.
ensure_cluster_reachable() {
  command -v kubectl >/dev/null 2>&1 || die 3 "未找到 kubectl（existing 模式必需）"
  kc get nodes >/dev/null 2>&1 || die 4 "无法访问 Kubernetes 集群（检查 --kubeconfig 与 kubeconfig 上下文）"
}

detect_storage_class() {
  RESOLVED_STORAGE_CLASS=""
  local out name def first=""
  out="$(kc get sc -o custom-columns='NAME:.metadata.name,DEFAULT:.metadata.annotations.storageclass\.kubernetes\.io/is-default-class' --no-headers 2>/dev/null || true)"
  while read -r name def _rest; do
    [[ -z "${name}" ]] && continue
    [[ -z "${first}" ]] && first="${name}"
    if [[ "${def}" == "true" ]]; then
      RESOLVED_STORAGE_CLASS="${name}"
      return
    fi
  done <<< "${out}"
  RESOLVED_STORAGE_CLASS="${first}"
}

# detect_ingress_pair finds (namespace, pod selector) of a well-known
# ingress controller. Sets DETECTED_INGRESS_NS / DETECTED_INGRESS_SEL.
detect_ingress_pair() {
  DETECTED_INGRESS_NS=""
  DETECTED_INGRESS_SEL=""
  local ns
  if ns="$(kc get pods -A -l app.kubernetes.io/name=traefik -o 'jsonpath={.items[0].metadata.namespace}' 2>/dev/null)" && [[ -n "${ns}" ]]; then
    DETECTED_INGRESS_NS="${ns}"
    DETECTED_INGRESS_SEL="app.kubernetes.io/name=traefik"
    return 0
  fi
  if ns="$(kc get pods -A -l app.kubernetes.io/name=ingress-nginx -o 'jsonpath={.items[0].metadata.namespace}' 2>/dev/null)" && [[ -n "${ns}" ]]; then
    DETECTED_INGRESS_NS="${ns}"
    DETECTED_INGRESS_SEL="app.kubernetes.io/name=ingress-nginx"
    return 0
  fi
  return 1
}

# resolve_defaults fills unset configuration. fresh-k3s uses k3s built-in
# defaults; existing modes auto-detect from the live cluster.
resolve_defaults() {
  if [[ "${RESOLVED_MODE}" == "fresh-k3s" ]]; then
    RESOLVED_STORAGE_CLASS="${STORAGE_CLASS:-local-path}"
    RESOLVED_INGRESS_CLASS="${INGRESS_CLASS:-traefik}"
    RESOLVED_INGRESS_NAMESPACE="${INGRESS_NAMESPACE:-kube-system}"
    RESOLVED_INGRESS_POD_SELECTOR="${INGRESS_POD_SELECTOR:-app.kubernetes.io/name=traefik}"
    return
  fi

  if [[ -n "${STORAGE_CLASS}" ]]; then
    RESOLVED_STORAGE_CLASS="${STORAGE_CLASS}"
  else
    detect_storage_class
    log "自动探测 StorageClass: ${RESOLVED_STORAGE_CLASS:-（空 = 集群默认）}"
  fi

  if [[ -n "${INGRESS_CLASS}" ]]; then
    RESOLVED_INGRESS_CLASS="${INGRESS_CLASS}"
  else
    RESOLVED_INGRESS_CLASS="traefik"
  fi

  if [[ -n "${INGRESS_NAMESPACE}" && -n "${INGRESS_POD_SELECTOR}" ]]; then
    RESOLVED_INGRESS_NAMESPACE="${INGRESS_NAMESPACE}"
    RESOLVED_INGRESS_POD_SELECTOR="${INGRESS_POD_SELECTOR}"
  elif detect_ingress_pair; then
    RESOLVED_INGRESS_NAMESPACE="${INGRESS_NAMESPACE:-${DETECTED_INGRESS_NS}}"
    RESOLVED_INGRESS_POD_SELECTOR="${INGRESS_POD_SELECTOR:-${DETECTED_INGRESS_SEL}}"
    log "自动探测 Ingress 控制器: namespace=${RESOLVED_INGRESS_NAMESPACE} selector=${RESOLVED_INGRESS_POD_SELECTOR}"
  else
    RESOLVED_INGRESS_NAMESPACE="${INGRESS_NAMESPACE:-kube-system}"
    RESOLVED_INGRESS_POD_SELECTOR="${INGRESS_POD_SELECTOR:-app.kubernetes.io/name=traefik}"
    log "未探测到已知 Ingress 控制器，使用默认: namespace=${RESOLVED_INGRESS_NAMESPACE} selector=${RESOLVED_INGRESS_POD_SELECTOR}"
  fi
}

# ---------- rendering & apply ----------

require_package() {
  [[ -f "${PKG_DIR}/00-rbac.yaml" && -f "${PKG_DIR}/10-yumme-worker.yaml" ]] \
    || die 5 "未找到 ${PKG_DIR}/{00-rbac.yaml,10-yumme-worker.yaml}（请保持发布归档中的 scripts/ 与 deploy/cluster-worker/ 相对结构）"
}

render_worker_manifest() {
  local file="${PKG_DIR}/10-yumme-worker.yaml"
  local content
  content="$(cat "${file}")"
  content="${content//yumme-system/${NAMESPACE}}"
  local netpol="false"
  [[ "${DISABLE_NETWORK_POLICY}" == "true" ]] && netpol="true"
  content="${content//\$\{IMAGE_YUMME_WORKER\}/${IMAGE}}"
  content="${content//\$\{SERVER_ADDR\}/${SERVER_URL}}"
  content="${content//\$\{SERVER_CA_FILE\}/${SERVER_CA_FILE}}"
  content="${content//\$\{STORAGE_CLASS\}/${RESOLVED_STORAGE_CLASS}}"
  content="${content//\$\{INGRESS_CLASS\}/${RESOLVED_INGRESS_CLASS}}"
  content="${content//\$\{INGRESS_NAMESPACE\}/${RESOLVED_INGRESS_NAMESPACE}}"
  content="${content//\$\{INGRESS_POD_SELECTOR\}/${RESOLVED_INGRESS_POD_SELECTOR}}"
  content="${content//\$\{DISABLE_NETWORK_POLICY\}/${netpol}}"
  content="${content//\$\{BUILDKIT_ADDR\}/${BUILDKIT_ADDR}}"
  content="${content//\$\{WORKER_BUILD_CONCURRENCY\}/${WORKER_BUILD_CONCURRENCY}}"
  # shellcheck disable=SC2016 # literal '${' placeholder leftover check
  if [[ "${content}" == *'${'* ]]; then
    die 5 "清单渲染后仍残留未替换的占位符"
  fi
  printf '%s' "${content}"
}

apply_rbac() {
  log "应用 RBAC: ${PKG_DIR}/00-rbac.yaml"
  local content
  content="$(cat "${PKG_DIR}/00-rbac.yaml")"
  content="${content//yumme-system/${NAMESPACE}}"
  printf '%s\n' "${content}" | kc apply -f - >/dev/null || die 6 "应用 RBAC 清单失败"
}

apply_worker() {
  render_worker_manifest | kc apply -f - >/dev/null || die 6 "应用 worker Deployment 失败"
  log "已应用 Deployment/yumme-worker（namespace=${NAMESPACE}）"
}

# Secret creation pipes create --dry-run=client output through apply; the
# token travels via a 0600 temp file and is never placed on a command line.
apply_secrets() {
  SECRET_TMPDIR="$(mktemp -d)"
  chmod 0700 "${SECRET_TMPDIR}"
  printf '%s\n' "${TOKEN}" > "${SECRET_TMPDIR}/register-token"
  chmod 0600 "${SECRET_TMPDIR}/register-token"
  log "写入注册码 Secret: yumme-worker-bootstrap（值不回显）"
  kc -n "${NAMESPACE}" create secret generic yumme-worker-bootstrap \
    --from-file=register-token="${SECRET_TMPDIR}/register-token" \
    --dry-run=client -o yaml 2>/dev/null | kc apply -f - >/dev/null \
    || die 6 "创建 yumme-worker-bootstrap Secret 失败"
  if [[ -n "${CA_FILE}" ]]; then
    log "写入控制面 CA Secret: yumme-ca-bundle（ca.crt / ca-bundle.crt）"
    kc -n "${NAMESPACE}" create secret generic yumme-ca-bundle \
      --from-file=ca.crt="${CA_FILE}" \
      --from-file=ca-bundle.crt="${CA_FILE}" \
      --dry-run=client -o yaml 2>/dev/null | kc apply -f - >/dev/null \
      || die 6 "创建 yumme-ca-bundle Secret 失败"
  fi
}

cleanup_secrets_tmpdir() {
  if [[ -n "${SECRET_TMPDIR}" ]]; then
    rm -rf "${SECRET_TMPDIR}"
    SECRET_TMPDIR=""
  fi
}
trap cleanup_secrets_tmpdir EXIT

# ---------- fresh-k3s install ----------

install_k3s() {
  command -v curl >/dev/null 2>&1 || die 3 "安装 k3s 需要 curl"
  local install_url="https://get.k3s.io"
  local mirror_args=()
  if [[ "${YUMME_K3S_INSTALL_MIRROR:-}" == "cn" ]]; then
    install_url="https://rancher-mirror.rancher.cn/k3s/k3s-install.sh"
    mirror_args=(INSTALL_K3S_MIRROR=cn)
  fi
  log "正在安装 k3s（server 模式）..."
  if ! curl -sfL "${install_url}" \
      "${mirror_args[@]+${mirror_args[@]}}" \
      INSTALL_K3S_EXEC="server --write-kubeconfig-mode 600" \
      sh - ; then
    die 7 "k3s 安装失败（可重试或设置 YUMME_K3S_INSTALL_MIRROR=cn 使用国内镜像）"
  fi
  KCFLAGS=(--kubeconfig "${K3S_KUBECONFIG}")
  wait_for_nodes
}

wait_for_nodes() {
  local _
  for _ in $(seq 1 60); do
    if kc get nodes --no-headers >/dev/null 2>&1; then
      log "k3s 集群就绪"
      return
    fi
    sleep 5
  done
  die 7 "k3s 集群 5 分钟内未就绪（排查 journalctl -u k3s）"
}

# ---------- plan (dry-run) ----------

print_plan() {
  log "解析模式: ${RESOLVED_MODE}（--mode ${MODE}）"
  log "server=${SERVER_URL} namespace=${NAMESPACE} image=${IMAGE}"
  log "storage-class=${RESOLVED_STORAGE_CLASS:-（集群默认）} ingress-class=${RESOLVED_INGRESS_CLASS}"
  log "ingress-namespace=${RESOLVED_INGRESS_NAMESPACE} ingress-pod-selector=${RESOLVED_INGRESS_POD_SELECTOR}"
  log "disable-network-policy=${DISABLE_NETWORK_POLICY} buildkit-addr=${BUILDKIT_ADDR:-（空）} build-concurrency=${WORKER_BUILD_CONCURRENCY}"
  if [[ -n "${CA_FILE}" ]]; then
    log "ca-file=${CA_FILE}（渲染为 --server-ca-file /etc/yumme/ca/ca.crt）"
  else
    log "未提供 --ca-file：worker 走系统信任根（控制面需使用公共可信证书）"
  fi
  if [[ -n "${TOKEN}" || -n "${TOKEN_FILE}" ]]; then
    log "注册码来源: $([[ -n "${TOKEN_FILE}" ]] && printf -- '--token-file %s' "${TOKEN_FILE}" || printf -- '--token（内容不回显）')"
  else
    log "注册码: 未提供（正式执行前必须提供 --token-file 或 --token）"
  fi
  log "--dry-run 计划（不会改动系统）:"
  if [[ "${RESOLVED_MODE}" == "fresh-k3s" ]]; then
    log "  1. 安装 k3s（server 模式，write-kubeconfig-mode 600；YUMME_K3S_INSTALL_MIRROR=cn 可走国内镜像）"
  fi
  log "  1. kubectl apply -f ${PKG_DIR}/00-rbac.yaml"
  log "  2. kubectl -n ${NAMESPACE} create/apply Secret yumme-worker-bootstrap (register-token=<redacted>)"
  if [[ -n "${CA_FILE}" ]]; then
    log "  3. kubectl -n ${NAMESPACE} create/apply Secret yumme-ca-bundle (ca.crt/ca-bundle.crt <- ${CA_FILE})"
  fi
  log "  4. 渲染并 apply ${PKG_DIR}/10-yumme-worker.yaml（Deployment/yumme-worker）"
}

# ---------- main ----------

main() {
  load_token
  validate_args
  resolve_mode

  if [[ "${RESOLVED_MODE}" == "fresh-k3s" ]]; then
    if [[ "${DRY_RUN}" != "true" ]]; then
      [[ "$(uname -s)" == "Linux" ]] || die 8 "fresh-k3s 仅支持 Linux 主机（当前: $(uname -s)）"
      [[ "$(id -u)" -eq 0 ]] || die 8 "安装 k3s 需要 root（请用 sudo 运行，或改用 --mode existing-*）"
    fi
    resolve_defaults
  elif [[ "${DRY_RUN}" == "true" ]]; then
    # dry-run 下探测失败只影响打印的默认值，回退到文档化默认值。
    if command -v kubectl >/dev/null 2>&1 && kc get nodes >/dev/null 2>&1; then
      resolve_defaults
    else
      resolve_defaults_fallback
    fi
  else
    ensure_cluster_reachable
    if [[ "${RESOLVED_MODE}" == "existing-k3s" ]]; then
      local versions
      versions="$(cluster_kubelet_versions || true)"
      if [[ "${versions}" != *k3s* ]] && ! local_k3s_present; then
        log "提示: 目标集群节点未见 +k3s kubeletVersion，请确认 --mode existing-k3s 选型（继续执行）"
      fi
    fi
    resolve_defaults
  fi

  require_package

  if [[ "${DRY_RUN}" == "true" ]]; then
    print_plan
    exit 0
  fi

  if [[ "${RESOLVED_MODE}" == "fresh-k3s" ]]; then
    install_k3s
  fi

  apply_rbac
  apply_secrets
  apply_worker

  log "完成: Deployment/yumme-worker 已部署，将出站连接 ${SERVER_URL}"
  log "可在控制面「全局管理 -> 执行节点 -> 集群机器」确认集群登记"
}

# dry-run 下集群不可达时给 existing 模式一个确定的默认值集合（与 help 一致）。
resolve_defaults_fallback() {
  RESOLVED_STORAGE_CLASS="${STORAGE_CLASS:-}"
  RESOLVED_INGRESS_CLASS="${INGRESS_CLASS:-traefik}"
  RESOLVED_INGRESS_NAMESPACE="${INGRESS_NAMESPACE:-kube-system}"
  RESOLVED_INGRESS_POD_SELECTOR="${INGRESS_POD_SELECTOR:-app.kubernetes.io/name=traefik}"
}

main "$@"
