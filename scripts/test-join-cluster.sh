#!/usr/bin/env bash
# Mock-based tests for scripts/join-cluster.sh.
#
# Every scenario runs the real join script against a fake PATH containing a
# scripted `kubectl` (and, where relevant, `k3s` / `curl` stubs), so no real
# cluster, k3s install, or network call ever happens. The mocks never echo
# secret material: the join script passes the registration code via a temp
# file, and the mocks only ever log argument lists.
#
# Coverage:
#   - bash -n syntax gate on scripts/join-cluster.sh
#   - --mode fresh-k3s --dry-run (k3s install planned; curl/k3s NOT invoked)
#   - --mode existing-k3s --dry-run (default StorageClass + traefik detection)
#   - --mode existing-k8s --dry-run (non-traefik ingress + --disable-network-policy)
#   - --mode auto -> existing-k3s / existing-k8s / fresh-k3s (unreachable cluster)
#   - full non-dry-run render+apply against mocks (placeholder substitution)
#   - token redaction: sentinel token must never appear in stdout/stderr/logs
#   - invalid --mode and missing required flags fail with non-zero exit

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
JOIN_SCRIPT="${ROOT_DIR}/scripts/join-cluster.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

PASS=0
FAIL=0

pass() { PASS=$((PASS + 1)); printf 'ok   - %s\n' "$1"; }
fail() {
  FAIL=$((FAIL + 1))
  printf 'FAIL - %s\n' "$1" >&2
}

assert_contains() {
  local file="$1" needle="$2" label="$3"
  if grep -qF -- "${needle}" "${file}"; then
    pass "${label}"
  else
    fail "${label} (missing: ${needle} in ${file})"
  fi
}

assert_not_contains() {
  local file="$1" needle="$2" label="$3"
  if grep -qF -- "${needle}" "${file}"; then
    fail "${label} (forbidden text present: ${needle} in ${file})"
  else
    pass "${label}"
  fi
}

assert_rc() {
  local want="$1" got="$2" label="$3"
  if [[ "${got}" -eq "${want}" ]]; then
    pass "${label} (exit=${got})"
  else
    fail "${label} (want exit=${want}, got ${got})"
  fi
}

# make_mock_dir creates an isolated fake PATH directory with a scripted
# kubectl. Knobs (all optional):
#   MOCK_NO_CLUSTER=1        kubectl cannot reach any cluster (all get nodes fail)
#   MOCK_KUBELET_VERSION     version string for node kubeletVersion queries
#   MOCK_SC_OUTPUT           multi-line "<name> <is-default>" StorageClass list
#   MOCK_TRAEFIK_NS          namespace reported for traefik label query (default kube-system)
#   MOCK_NGINX_NS            namespace reported for ingress-nginx label query (default empty)
#   WITH_K3S=1               also install a k3s binary stub into the fake PATH
#   WITH_CURL=1              install a curl stub that logs and fails (proves non-invocation)
make_mock_dir() {
  local dir="$1"
  mkdir -p "${dir}"

  cat > "${dir}/kubectl" <<'MOCK'
#!/usr/bin/env bash
# Fake kubectl. Scenario behavior is driven by env knobs set by the harness.
set -u
LOG="${MOCK_KUBECTL_LOG:?MOCK_KUBECTL_LOG required}"
printf '%s\n' "$*" >> "${LOG}"

# kubectl accepts flags before the subcommand (e.g. kubectl -n ns get ...);
# locate the first known subcommand token instead of assuming $1.
cmd=""
for a in "$@"; do
  case "${a}" in
    get|create|apply|delete|patch|replace|rollout|scale|expose|version|config)
      cmd="${a}"
      break
      ;;
  esac
done
case "${cmd}" in
  get)
    sub="${2:-}"
    if [[ "${sub}" == "nodes" ]]; then
      if [[ "${MOCK_NO_CLUSTER:-0}" == "1" ]]; then
        echo 'The connection with the server was lost' >&2
        exit 1
      fi
      if [[ "${*}" == *kubeletVersion* ]]; then
        printf '%s ' "${MOCK_KUBELET_VERSION:-v1.31.5+k3s1}"
        exit 0
      fi
      echo "node-1 Ready control-plane,master"
      exit 0
    fi
    if [[ "${sub}" == "sc" ]]; then
      printf '%s\n' "${MOCK_SC_OUTPUT:-local-path true}"
      exit 0
    fi
    if [[ "${sub}" == "pods" ]]; then
      if [[ "${*}" == *"app.kubernetes.io/name=traefik"* ]]; then
        printf '%s' "${MOCK_TRAEFIK_NS:-kube-system}"
        exit 0
      fi
      if [[ "${*}" == *"app.kubernetes.io/name=ingress-nginx"* ]]; then
        printf '%s' "${MOCK_NGINX_NS:-}"
        exit 0
      fi
    fi
    exit 0
    ;;
  create)
    # kubectl -n NS create secret generic NAME --from-file=... : record the
    # secret name only; never log --from-file arguments (they contain temp
    # file paths, not contents, but stay conservative).
    local_name=""
    prev=""
    for a in "$@"; do
      if [[ "${prev}" == "generic" ]]; then local_name="${a}"; fi
      prev="${a}"
    done
    printf 'secret %s\n' "${local_name:-unknown}" >> "${LOG}"
    exit 0
    ;;
  apply)
    shift
    if [[ "${1:-}" == "-f" && "${2:-}" == "-" ]]; then
      tmpstdin="$(mktemp)"
      cat > "${tmpstdin}"
      if [[ -s "${tmpstdin}" ]]; then
        idx="$(find "${MOCK_APPLY_DIR:?MOCK_APPLY_DIR required}" -name 'manifest-*.yaml' 2>/dev/null | wc -l | tr -d ' ')"
        mv "${tmpstdin}" "${MOCK_APPLY_DIR}/manifest-$(printf '%02d' $((idx + 1))).yaml"
        printf 'applied rendered manifest #%s\n' "$((idx + 1))" >> "${LOG}"
      else
        rm -f "${tmpstdin}"
        printf 'applied empty stdin (secret pipeline)\n' >> "${LOG}"
      fi
    else
      printf 'apply %s\n' "${2:-}" >> "${LOG}"
    fi
    exit 0
    ;;
esac
echo "mock kubectl: unhandled invocation: $*" >&2
exit 1
MOCK
  chmod +x "${dir}/kubectl"

  if [[ "${WITH_K3S:-0}" == "1" ]]; then
    printf '#!/usr/bin/env bash\nexit 0\n' > "${dir}/k3s"
    chmod +x "${dir}/k3s"
  fi
  if [[ "${WITH_CURL:-0}" == "1" ]]; then
    cat > "${dir}/curl" <<MOCK
#!/usr/bin/env bash
printf '%s\n' "\$*" >> '${dir}/curl.log'
exit 1
MOCK
    chmod +x "${dir}/curl"
  fi
}

# run_join executes the join script with the fake PATH; extra env knobs are
# given as VAR=value pairs before `--`. Captures stdout/stderr separately and
# also as a combined run.all (the script logs plans to stderr), then returns
# the script exit code.
run_join() {
  local prefix="$1" mockdir="$2"
  shift 2
  local envs=()
  while [[ "${1:-}" != "--" ]]; do
    envs+=("$1")
    shift
  done
  shift
  local rc=0
  (
    export PATH="${mockdir}:${PATH}"
    if [[ "${#envs[@]}" -gt 0 ]]; then
      env "${envs[@]}" bash "${JOIN_SCRIPT}" "$@"
    else
      bash "${JOIN_SCRIPT}" "$@"
    fi
  ) > "${prefix}.out" 2> "${prefix}.err" || rc=$?
  cat "${prefix}.out" "${prefix}.err" > "${prefix}.all"
  return "${rc}"
}

case_setup() {
  local name="$1"
  local dir="${WORK}/${name}"
  mkdir -p "${dir}/apply"
  CASE_DIR="${dir}"
  CASE_APPLY_DIR="${dir}/apply"
  CASE_MOCK_DIR="${dir}/bin"
  echo "=== ${name} ==="
}

# ---------------------------------------------------------------- syntax gate

if bash -n "${JOIN_SCRIPT}"; then
  pass "bash -n scripts/join-cluster.sh"
else
  fail "bash -n scripts/join-cluster.sh"
fi
if [[ -x "${JOIN_SCRIPT}" ]]; then
  pass "scripts/join-cluster.sh is executable"
else
  fail "scripts/join-cluster.sh is not executable"
fi

# ------------------------------------------------------------ scenario A: fresh-k3s --dry-run
case_setup "fresh-k3s-dry-run"
WITH_CURL=1 make_mock_dir "${CASE_MOCK_DIR}" # curl stub must stay uninvoked
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" MOCK_APPLY_DIR="${CASE_APPLY_DIR}" MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" -- \
  --mode fresh-k3s --dry-run --server https://cp.example.com:8443 --token sentinel-not-leaked
assert_rc 0 "$?" "fresh-k3s --dry-run exits 0"
assert_contains "${CASE_DIR}/run.all" "fresh-k3s" "fresh-k3s plan names the mode"
assert_contains "${CASE_DIR}/run.all" "安装 k3s" "fresh-k3s plan includes k3s install"
assert_contains "${CASE_DIR}/run.all" "<redacted>" "fresh-k3s plan redacts the token"
if [[ ! -s "${CASE_MOCK_DIR}/curl.log" ]]; then
  pass "fresh-k3s --dry-run never invokes curl (no install)"
else
  fail "fresh-k3s --dry-run invoked curl: $(cat "${CASE_MOCK_DIR}/curl.log")"
fi

# ------------------------------------------------------------ scenario B: existing-k3s --dry-run (detection)
case_setup "existing-k3s-dry-run"
make_mock_dir "${CASE_MOCK_DIR}"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" \
  MOCK_KUBELET_VERSION="v1.31.5+k3s1" \
  MOCK_SC_OUTPUT=$'fast-ssd false\nlocal-path true' \
  MOCK_TRAEFIK_NS="kube-system" \
  MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" \
  MOCK_APPLY_DIR="${CASE_APPLY_DIR}" -- \
  --mode existing-k3s --dry-run --server https://cp.example.com:8443 --token sentinel-not-leaked
assert_rc 0 "$?" "existing-k3s --dry-run exits 0"
assert_contains "${CASE_DIR}/run.all" "existing-k3s" "existing-k3s plan names the mode"
assert_contains "${CASE_DIR}/run.all" "storage-class=local-path" "existing-k3s detects default StorageClass (not first sc entry)"
assert_contains "${CASE_DIR}/run.all" "ingress-namespace=kube-system" "existing-k3s detects traefik namespace"
assert_contains "${CASE_DIR}/run.all" "selector=app.kubernetes.io/name=traefik" "existing-k3s detects traefik selector"

# ------------------------------------------------------------ scenario C: existing-k8s --dry-run (non-traefik + netpol off)
case_setup "existing-k8s-dry-run"
make_mock_dir "${CASE_MOCK_DIR}"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" \
  MOCK_KUBELET_VERSION="v1.31.2" \
  MOCK_TRAEFIK_NS="" \
  MOCK_NGINX_NS="ingress-nginx" \
  MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" \
  MOCK_APPLY_DIR="${CASE_APPLY_DIR}" -- \
  --mode existing-k8s --dry-run --server https://cp.example.com:8443 \
  --ingress-class nginx \
  --ingress-namespace ingress-nginx \
  --ingress-pod-selector app.kubernetes.io/name=ingress-nginx \
  --disable-network-policy
assert_rc 0 "$?" "existing-k8s --dry-run (tokenless preview) exits 0"
assert_contains "${CASE_DIR}/run.all" "existing-k8s" "existing-k8s plan names the mode"
assert_contains "${CASE_DIR}/run.all" "disable-network-policy=true" "existing-k8s honors --disable-network-policy"
assert_contains "${CASE_DIR}/run.all" "ingress-namespace=ingress-nginx" "existing-k8s keeps explicit ingress namespace"
assert_contains "${CASE_DIR}/run.all" "selector=app.kubernetes.io/name=ingress-nginx" "existing-k8s keeps explicit pod selector"
assert_contains "${CASE_DIR}/run.all" "未提供" "tokenless dry-run states the registration code is missing"

# ------------------------------------------------------------ scenario D: auto -> existing-k3s
case_setup "auto-k3s"
make_mock_dir "${CASE_MOCK_DIR}"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" \
  MOCK_KUBELET_VERSION="v1.31.5+k3s1" \
  MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" \
  MOCK_APPLY_DIR="${CASE_APPLY_DIR}" -- \
  --mode auto --dry-run --server https://cp.example.com:8443 --token sentinel-not-leaked
assert_rc 0 "$?" "auto with +k3s kubeletVersion exits 0"
assert_contains "${CASE_DIR}/run.all" "解析模式: existing-k3s" "auto selects existing-k3s on +k3s nodes"

# ------------------------------------------------------------ scenario E: auto -> existing-k8s
case_setup "auto-k8s"
make_mock_dir "${CASE_MOCK_DIR}" # no k3s stub in PATH
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" \
  MOCK_KUBELET_VERSION="v1.31.2" \
  MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" \
  MOCK_APPLY_DIR="${CASE_APPLY_DIR}" -- \
  --mode auto --dry-run --server https://cp.example.com:8443 --token sentinel-not-leaked
assert_rc 0 "$?" "auto with plain kubeletVersion exits 0"
assert_contains "${CASE_DIR}/run.all" "解析模式: existing-k8s" "auto selects existing-k8s on standard nodes"

# ------------------------------------------------------------ scenario F: auto -> fresh (no reachable cluster)
case_setup "auto-fresh"
WITH_K3S=1 WITH_CURL=1 make_mock_dir "${CASE_MOCK_DIR}" # local k3s stub exists, cluster still unreachable
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" \
  MOCK_NO_CLUSTER=1 \
  MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" \
  MOCK_APPLY_DIR="${CASE_APPLY_DIR}" -- \
  --mode auto --dry-run --server https://cp.example.com:8443 --token sentinel-not-leaked
assert_rc 0 "$?" "auto with unreachable cluster exits 0"
assert_contains "${CASE_DIR}/run.all" "解析模式: fresh-k3s" "auto selects fresh-k3s when no cluster is reachable"
if [[ ! -s "${CASE_MOCK_DIR}/curl.log" ]]; then
  pass "auto -> fresh-k3s --dry-run never invokes curl"
else
  fail "auto -> fresh-k3s --dry-run invoked curl"
fi

# ------------------------------------------------------------ scenario G: real run render+apply + redaction
case_setup "real-existing-k8s"
make_mock_dir "${CASE_MOCK_DIR}"
printf -- "-----BEGIN CERTIFICATE-----\nMOCK-CA\n-----END CERTIFICATE-----\n" > "${CASE_DIR}/ca.crt"
SENTINEL="YUMME_SENTINEL_TOKEN_9f8e7d6c5a4b"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" \
  MOCK_KUBELET_VERSION="v1.31.2" \
  MOCK_TRAEFIK_NS="" \
  MOCK_NGINX_NS="" \
  MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" \
  MOCK_APPLY_DIR="${CASE_APPLY_DIR}" -- \
  --mode existing-k8s --server https://cp.example.com:8443 \
  --token "${SENTINEL}" \
  --ca-file "${CASE_DIR}/ca.crt" \
  --namespace yumme-system \
  --image ghcr.io/yumme-dev/yumme-worker:v9.9.9-test \
  --storage-class fast-ssd \
  --ingress-class nginx \
  --ingress-namespace ingress-nginx \
  --ingress-pod-selector app.kubernetes.io/name=ingress-nginx \
  --disable-network-policy \
  --buildkit-addr tcp://buildkit.buildkit-system.svc.cluster.local:1234 \
  --worker-build-concurrency 4
assert_rc 0 "$?" "existing-k8s real run against mocks exits 0"

MANIFEST="${CASE_APPLY_DIR}/manifest-02.yaml"
if [[ -f "${MANIFEST}" ]]; then
  pass "worker manifest rendered and applied via mocked kubectl"
else
  fail "worker manifest was not applied (no manifest-01.yaml)"
fi
if [[ -f "${MANIFEST}" ]]; then
  assert_contains "${MANIFEST}" 'ghcr.io/yumme-dev/yumme-worker:v9.9.9-test' "rendered manifest substitutes worker image"
  assert_contains "${MANIFEST}" "https://cp.example.com:8443" "rendered manifest substitutes SERVER_ADDR"
  assert_contains "${MANIFEST}" "/etc/yumme/ca/ca.crt" "rendered manifest wires --server-ca-file with --ca-file"
  assert_contains "${MANIFEST}" "fast-ssd" "rendered manifest substitutes storage class"
  assert_contains "${MANIFEST}" "--disable-network-policy=true" "rendered manifest disables network policy"
  assert_contains "${MANIFEST}" "tcp://buildkit.buildkit-system.svc.cluster.local:1234" "rendered manifest substitutes buildkit addr"
  assert_contains "${MANIFEST}" "--build-concurrency=4" "rendered manifest substitutes build concurrency"
  assert_contains "${MANIFEST}" "app.kubernetes.io/name=ingress-nginx" "rendered manifest substitutes ingress pod selector"
  # shellcheck disable=SC2016 # intentional literal '${' placeholder scan
  if grep -qF '${' "${MANIFEST}"; then
    fail "rendered manifest still contains unreplaced placeholders"
  else
    pass "rendered manifest has no unreplaced placeholders"
  fi
fi
KLOG="${CASE_DIR}/kubectl.log"
assert_contains "${CASE_APPLY_DIR}/manifest-01.yaml" "kind: ClusterRole" "RBAC manifest applied first"
assert_contains "${KLOG}" "secret yumme-worker-bootstrap" "bootstrap token secret created"
assert_contains "${KLOG}" "secret yumme-ca-bundle" "CA bundle secret created with --ca-file"
RBAC_LINE="$(grep -n 'applied rendered manifest #1' "${KLOG}" | head -1 | cut -d: -f1)"
SECRET_LINE="$(grep -n 'secret yumme-worker-bootstrap' "${KLOG}" | head -1 | cut -d: -f1)"
MANIFEST_LINE="$(grep -n 'applied rendered manifest #2' "${KLOG}" | head -1 | cut -d: -f1)"
if [[ -n "${RBAC_LINE}" && -n "${SECRET_LINE}" && -n "${MANIFEST_LINE}" \
  && "${RBAC_LINE}" -lt "${SECRET_LINE}" && "${SECRET_LINE}" -lt "${MANIFEST_LINE}" ]]; then
  pass "apply order: RBAC -> secrets -> worker manifest"
else
  fail "apply order wrong (rbac=${RBAC_LINE} secret=${SECRET_LINE} manifest=${MANIFEST_LINE})"
fi
assert_not_contains "${CASE_DIR}/run.all" "${SENTINEL}" "token sentinel absent from stdout and stderr"
assert_not_contains "${KLOG}" "${SENTINEL}" "token sentinel absent from mock kubectl log"
if ! grep -rqF "${SENTINEL}" "${CASE_APPLY_DIR}" 2>/dev/null; then
  pass "token sentinel absent from all applied manifests"
else
  fail "token sentinel leaked into applied manifests"
fi

# Custom namespaces must apply to RBAC, worker identity, and secrets.
case_setup "custom-namespace"
make_mock_dir "${CASE_MOCK_DIR}"
printf 'mock-ca\n' > "${CASE_DIR}/ca.crt"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" \
  MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" MOCK_APPLY_DIR="${CASE_APPLY_DIR}" -- \
  --mode existing-k8s --server https://cp.example.com:8443 --token sentinel \
  --ca-file "${CASE_DIR}/ca.crt" --namespace custom-yumme
assert_rc 0 "$?" "custom namespace run succeeds"
assert_not_contains "${CASE_APPLY_DIR}/manifest-01.yaml" "yumme-system" "RBAC has no default namespace"
assert_not_contains "${CASE_APPLY_DIR}/manifest-02.yaml" "yumme-system" "worker has no default namespace"
assert_contains "${CASE_APPLY_DIR}/manifest-01.yaml" "namespace: custom-yumme" "RBAC uses custom namespace"
assert_contains "${CASE_APPLY_DIR}/manifest-01.yaml" "name: custom-yumme" "Namespace uses custom name"
assert_contains "${CASE_APPLY_DIR}/manifest-02.yaml" "custom-yumme/yumme-worker-identity" "worker identity uses custom namespace"
assert_contains "${CASE_DIR}/kubectl.log" "-n custom-yumme create secret generic yumme-worker-bootstrap" "bootstrap secret uses custom namespace"
assert_contains "${CASE_DIR}/kubectl.log" "-n custom-yumme create secret generic yumme-ca-bundle" "CA secret uses custom namespace"

# Exercise the exact registry configuration block from the installer.
INSTALL_CONFIG_BLOCK="${WORK}/install-config-block.sh"
# Isolate the relevant block rather than evaluating other installer branches.
awk '/outbound-allow-hosts/ { print previous; print; remaining=2; next } remaining > 0 { print; remaining--; next } { previous=$0 }' "${ROOT_DIR}/scripts/install.sh" > "${INSTALL_CONFIG_BLOCK}"
mkdir -p "${WORK}/install/rendered"
YUMME_ETC="${WORK}/install" DETECTED_IP="192.0.2.4" ENABLE_INTERNAL_REGISTRY=true bash "${INSTALL_CONFIG_BLOCK}"
assert_contains "${WORK}/install/rendered/control.yaml" 'outbound-allow-hosts: ["registry=yumme-registry.yumme-system.svc.cluster.local"]' "installer allows internal registry host"
assert_contains "${WORK}/install/rendered/control.yaml" 'outbound-allow-private-cidrs: ["registry=192.0.2.4/32"]' "installer allows registry node IP"
rm "${WORK}/install/rendered/control.yaml"
YUMME_ETC="${WORK}/install" DETECTED_IP="192.0.2.4" ENABLE_INTERNAL_REGISTRY=false bash "${INSTALL_CONFIG_BLOCK}"
if [[ ! -e "${WORK}/install/rendered/control.yaml" ]]; then pass "external registry adds no installer exception"; else fail "external registry added an exception"; fi

# ------------------------------------------------------------ scenario H: token-file redaction
case_setup "token-file-redaction"
make_mock_dir "${CASE_MOCK_DIR}"
TOKEN_FILE="${CASE_DIR}/register-token"
printf '%s\n' "${SENTINEL}" > "${TOKEN_FILE}"
chmod 0600 "${TOKEN_FILE}"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" \
  MOCK_KUBELET_VERSION="v1.31.5+k3s1" \
  MOCK_KUBECTL_LOG="${CASE_DIR}/kubectl.log" \
  MOCK_APPLY_DIR="${CASE_APPLY_DIR}" -- \
  --mode existing-k3s --dry-run --server https://cp.example.com:8443 --token-file "${TOKEN_FILE}"
assert_rc 0 "$?" "--token-file dry-run exits 0"
assert_not_contains "${CASE_DIR}/run.all" "${SENTINEL}" "token-file content absent from stdout and stderr"

# ------------------------------------------------------------ scenario I: invalid --mode
case_setup "invalid-mode"
make_mock_dir "${CASE_MOCK_DIR}"
set +e
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" -- --mode bogus --server https://cp.example.com:8443 --token x
assert_rc 2 "$?" "invalid --mode fails with exit 2"
set -e

# ------------------------------------------------------------ scenario J: missing required flags
case_setup "missing-mode"
make_mock_dir "${CASE_MOCK_DIR}"
set +e
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" -- --server https://cp.example.com:8443 --token x
assert_rc 2 "$?" "missing --mode fails with exit 2"

case_setup "missing-server"
make_mock_dir "${CASE_MOCK_DIR}"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" -- --mode auto --token x
assert_rc 2 "$?" "missing --server fails with exit 2"

case_setup "missing-token"
make_mock_dir "${CASE_MOCK_DIR}"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" -- --mode auto --server https://cp.example.com:8443
assert_rc 2 "$?" "missing token fails with exit 2 (real run, validated before any side effect)"

case_setup "conflicting-token"
make_mock_dir "${CASE_MOCK_DIR}"
run_join "${CASE_DIR}/run" "${CASE_MOCK_DIR}" -- --mode auto --server https://cp.example.com:8443 --token a --token-file /dev/null
assert_rc 2 "$?" "--token together with --token-file fails with exit 2"
set -e

assert_contains "${ROOT_DIR}/scripts/install.sh" '/usr/local/bin/yumme-server --config /etc/yumme/control.yaml admin bootstrap-cluster' "installer passes control config to bootstrap"

# ---------------------------------------------------------------- summary

echo
echo "passed: ${PASS}, failed: ${FAIL}"
if [[ "${FAIL}" -gt 0 ]]; then
  exit 1
fi
exit 0
