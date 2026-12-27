<div align="center">

<img src="web/public/favicon.svg" alt="Yumme Logo" width="72" height="72" />

# Yumme

**Open-source, self-hosted Kubernetes-native PaaS — an alternative to Vercel, Heroku, Railway, Coolify, and Dokploy.**<br/>
Deploy from source code, OCI images, or one-click templates to HTTPS production on k3s in minutes — starting on a single 2C4G server and scaling smoothly to multi-node HA clusters.

**English** | [简体中文](README.zh-CN.md)

[![Website](https://img.shields.io/badge/Website-yumme.dev-10b981)](https://yumme.dev)
[![Release](https://img.shields.io/github/v/release/yumme-dev/yumme?color=10b981&label=Release)](https://github.com/yumme-dev/yumme/releases)
[![Release](https://github.com/yumme-dev/yumme/actions/workflows/release.yml/badge.svg)](https://github.com/yumme-dev/yumme/actions/workflows/release.yml)
[![Go Version](https://img.shields.io/github/go-mod/go-version/yumme-dev/yumme?color=00ADD8)](go.mod)
[![Platform](https://img.shields.io/badge/Platform-linux%2Famd64%20%7C%20linux%2Farm64-10b981)](#architecture)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

[Website](https://yumme.dev) · [Features](#features) · [Quick Start](#quick-start) · [Architecture](#architecture) · [CLI & MCP](#cli--ai-agent-mcp) · [Local Development](#local-development) · [Documentation](#documentation)

</div>

---

## Features

- **Three Unified Delivery Modes**:
  - **Source Deployment** — Upload source archives or connect Git repositories with signed webhooks (`GitHub`, `Gitea`, `Forgejo`, `GitLab`). Automatically builds via `Dockerfile` or zero-config **Railpack** using rootless BuildKit.
  - **Direct OCI Image** — Deploy public or private container images directly (`yumme deploy --image ghcr.io/org/app:v1.0.0`), with full rollback, start/stop, and zero control-plane registry dependency.
  - **One-Click Declarative App Templates** — DB-backed template catalog (`catalog_templates`) with 10 built-in templates across 4 categories (**PostgreSQL 18**, **Redis 8**, **MySQL 8.4**, **Apache Kafka 3.9 (KRaft)**, **Apache Pulsar 4.0**, **RustFS**, **Grafana**, **VictoriaMetrics**, **VictoriaLogs**, and **Gitea**), plus custom JSON/YAML templates managed in Console/MCP, supporting `TCP` internal services and `extra_ports`.
- **Multi-Environment & Multi-Cluster (M:N) with Single-App Multi-Deployment** — Define multiple deployment environments (e.g., `dev`, `staging`, `prod`) and enroll multiple k3s clusters; each environment binds **many clusters through a many-to-many join with exactly one default cluster**, and one cluster can serve many environments. Every enabled environment hosts multiple independent **deployments per app** — the built-in non-deletable `default` plus on-demand slots (`worker`, `scheduler`, `canary`, `us-west`, …) — each frozen at creation to an immutable `(environment, cluster)` binding with its own 6-char address suffix, config revisions/secret encryption, and isolated logs/metrics/Web Terminal. Builds stay app-level producing immutable digest-pinned images; `<env>-<space>` namespaces isolate per environment; public domains never embed the deployment name; one-click zero-rebuild **Promote** works across environments *and* across deployments within the same environment (e.g., `default` → `canary`).
- **Scheduled Database Backups & One-Click Restore** — Cron-scheduled and on-demand backups for PostgreSQL, MySQL, and Redis template apps via non-root in-cluster Jobs with AEAD short-lived streaming transfer tokens (zero SSH, zero S3 credential exposure), retention pruning, SHA-256 fail-closed restore verification, and browser-authenticated downloads.
- **Stateless Multi-Replica Control Plane (HA)** — `yumme-server` holds zero local disk state and scales to `replicas >= 2` without sticky sessions, with lock-free transactional RBAC checks, Redis lease election for background loops, cross-replica Pub/Sub relay (gateway RPCs & Web Terminals), `/readyz` drain-first shutdown, and 30s hot-reloading TLS certificates with multi-CA rolling rotation.
- **Zero-SSH Cluster-Level Worker & One-Click Self-Upgrade** — One stateless `yumme-worker` per k3s cluster dials out to the control plane over mTLS (no SSH keys, no inbound node ports), managing builds, deployments, pod logs/metrics, container Web Terminals, and console one-click self-upgrades (pre-upgrade migration Job → rolling `yumme-server` → `yumme-worker` update) with durable event journaling.
- **Heterogeneous Concurrent Builds, Cache Pruning & Auto GC** — Split **shared** and **dedicated** BuildKit DaemonSets with adaptive per-node CPU/RAM `max-parallelism` & cache GC, console one-click `buildctl prune` (single node or cluster-wide), per-app build exclusivity (`SUPERSEDED` queue collapse), cache-sticky routing across nodes, automatic K8s historical release ConfigMap/Secret pruning (current + last 5), and reference-checked OCI manifest & S3 blob garbage collection.
- **Multi-Replica Scaling & End-to-End `amd64` / `arm64`** — Scale stateless apps from **1 to 16 replicas** with zero-downtime rolling updates (`maxUnavailable=0, maxSurge=1`), fail-closed RWO volume guards, per-pod live logs/metrics, pod-targeted Web Terminal (`/bin/sh` / `/bin/bash`), and full `linux/amd64` + `linux/arm64` support across `install.sh`, `join.sh`, builds, artifact verification, and deployment scheduling.
- **Unified Auth, RBAC, CLI & Remote MCP** — Web Console (Dark / Light / System themes), ConnectRPC API, `yumme` CLI, and Streamable HTTP `/mcp` enforce the exact same real-time RBAC, runtime multi-OIDC identity providers (with JIT provisioning), PATs, and audit trails.
- **2C4G-Friendly All-in-One Stack** — Single-line containerized k3s installer with automatic Let's Encrypt HTTPS (Traefik), PostgreSQL 18, Redis 8, RustFS (S3), built-in S3-backed OCI registry, rootless BuildKit, and only **2 PVCs** across the entire platform.

---

## Quick Start

### 1. Single-Node Self-Hosting (`linux/amd64` & `linux/arm64`, Minimum 2 vCPU / 4 GiB RAM)

No `git clone` required. The installer deploys k3s and the full containerized Yumme stack in `yumme-system`:

```bash
# Global (direct GitHub)
curl -fsSL https://raw.githubusercontent.com/yumme-dev/yumme/v0.3.0/scripts/install.sh | sudo bash -s -- \
  --console-domain console.example.com \
  --app-domain apps.example.com \
  --acme-email ops@example.com \
  --version v0.3.0 \
  --region global --profile auto --setup-swap \
  --non-interactive --json
```

<details>
<summary>China mainland mirror acceleration (<code>--region cn</code>)</summary>

```bash
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/yumme-dev/yumme/v0.3.0/scripts/install.sh | sudo bash -s -- \
  --console-domain console.example.com \
  --app-domain apps.example.com \
  --acme-email ops@example.com \
  --version v0.3.0 \
  --region cn --profile auto --setup-swap \
  --non-interactive --json
```

</details>

> **Tips**: Pass `--data-dir /data/yumme` to store k3s state and PVCs on a dedicated data disk; pass `--external-registry` to disable the built-in private registry. Full options and AI-agent preflight checklist are in [deploy/all-in-one/README.md](deploy/all-in-one/README.md).

### 2. Multi-Node Cluster & Build Scaling (`amd64` / `arm64`)

Add additional workload or dedicated build nodes to the same cluster — no extra `yumme-worker` installation needed:

```bash
curl -fsSL https://raw.githubusercontent.com/yumme-dev/yumme/v0.3.0/scripts/join.sh | sudo bash -s -- \
  --server-url https://<control-node-ip>:6443 \
  --token <k3s-node-token> \
  --build-role dedicated \
  --region global --non-interactive --json
```

- `--build-role none` (default): app workload node only.
- `--build-role shared`: runs workloads + shared BuildKit DaemonSet.
- `--build-role dedicated`: labels & taints the node (`yumme.dev/build-only=true:NoSchedule`) for the uncapped dedicated BuildKit DaemonSet.

---

## Architecture

```mermaid
flowchart LR
    Users["Web Console / CLI / MCP / Git Webhooks"] -->|"HTTPS · ConnectRPC / Streamable HTTP"| CP["Stateless Control Plane<br/>yumme-server (1..N replicas)"]

    CP --> PG[("PostgreSQL 18<br/>Source of Truth")]
    CP --> Redis[("Redis 8<br/>Sessions, Leases & Pub/Sub Relay")]
    CP --> S3[("RustFS / S3<br/>Source Archives, DB Backups & Registry Blobs")]

    W["Cluster Workers (1 per k3s cluster)<br/>yumme-worker (0 PVC)"] -->|"Outbound mTLS Bi-Stream"| CP
    W --> K3S["k3s Clusters (amd64 / arm64 · Multi-Env)"]

    K3S --> BK["BuildKit DaemonSets<br/>shared + dedicated (Adaptive)"]
    K3S --> RT["App Deployments<br/>1..16 Replicas + Traefik Auto-HTTPS"]
    K3S -.->|"Optional External"| OBS["VictoriaLogs / VictoriaMetrics"]
```

| Component | Distribution | Role |
| --- | --- | --- |
| **`yumme-server`** | `ghcr.io/yumme-dev/yumme-server` | Embedded React SPA, ConnectRPC API, Remote `/mcp`, RBAC/OIDC/PAT auth, scheduler, artifact verifier & manifest GC |
| **`yumme-worker`** | `ghcr.io/yumme-dev/yumme-worker` | Outbound mTLS execution agent with local event journal, BuildKit pool routing, K8s runtime reconciliation, log/metric collection & Web Terminal exec |
| **`yumme`** | [GitHub Releases](https://github.com/yumme-dev/yumme/releases) (`linux` / `darwin`, `amd64` / `arm64`) | Developer & CI/CD CLI client |

---

## CLI & AI Agent (MCP)

Download the prebuilt `yumme` binary from [GitHub Releases](https://github.com/yumme-dev/yumme/releases), or build locally with `make build-cli`:

```bash
# Authenticate via browser OAuth (or stdin PAT for CI/CD)
yumme auth login --server https://console.example.com
# echo "$YUMME_TOKEN" | yumme auth token --server https://console.example.com --token-stdin

# Bind current directory and deploy from source
yumme workspace list
yumme use default/my-app
yumme deploy --dry-run
yumme deploy

# Or deploy a prebuilt OCI image directly (ideal for GitHub Actions)
yumme deploy --image ghcr.io/your-org/my-app:v1.0.0 --env staging

# List environments, manage per-app deployment slots, and promote with zero rebuild
yumme env list
yumme deployment list --env prod
yumme deployment create --env prod --slug canary --name "Canary" --clone-from default
yumme promote --from staging --to prod
yumme promote --from prod --to prod --from-deployment default --to-deployment canary
```

- **Remote MCP**: Connect AI agents directly to `https://console.example.com/mcp` (Streamable HTTP) using OAuth or PAT — all tool calls respect the same per-workspace and per-application RBAC.
- **GitHub CI/CD**: See [docs/github-ci-cd.md](docs/github-ci-cd.md) for GitHub Actions → GHCR → `yumme deploy --image` and Git Webhook setup.

---

## Local Development

### Prerequisites

- **Go** `1.26+` (`go.mod` specifies `toolchain go1.27.4`; `GOTOOLCHAIN=auto` fetches it automatically)
- **Node.js** `22.13+` / `24 LTS` and **pnpm** `10`
- **Docker Compose** (provisions PostgreSQL 18, Redis 8, and RustFS 1.0)
- **protoc** (only required when regenerating Protobuf/Connect code via `make generate`)

### One-Command Dev Startup

```bash
pnpm --dir web install --frozen-lockfile
make dev
```

`make dev` starts PostgreSQL/Redis/RustFS via Docker Compose, generates dev keys under `var/dev/`, migrates an isolated `yumme_dev` database, seeds an `admin` account (credentials printed on startup and saved in `var/dev/admin.env`), and launches `yumme-server` at <http://127.0.0.1:8080>.

### Common Make Targets

| Command | Description |
| --- | --- |
| `make dev` | Start local dependencies and run the control plane in foreground |
| `make build` | Build `bin/yumme-server`, `bin/yumme-worker`, and `bin/yumme` |
| `make web-build` | Build React frontend and sync assets into Go embed directory |
| `make test` | Run binary boundary checks, web control lint, Go `-race` tests, and Vitest |
| `make integration-test` | Run full integration tests against Compose PostgreSQL, Redis, and RustFS |
| `make smoke` | Run end-to-end control-plane smoke test (migrate, login, workspace, CLI, remote `/mcp`, PAT revoke) |
| `make e2e` | Run 9 ordered Playwright E2E specs against an isolated ephemeral DB/Redis/server |
| `make generate` | Regenerate Go & TypeScript Protobuf/Connect bindings |

Configuration follows **CLI flags > config file (`--config`) > environment variables > defaults**; see [config.example.yaml](config.example.yaml) and [docs/operations.md](docs/operations.md) for the complete reference.

---

## Documentation

> Note: Detailed design and operations documentation in `docs/` is currently maintained in Chinese.

- [Product Guide](docs/product.md) — Delivery modes, workspaces & RBAC, builds, releases, and runtime operations
- [Technical Specification](docs/technical.md) — Process boundaries, APIs, HA architecture, data model, and testing strategy
- [Architecture Diagrams](docs/architecture.md) — System topology and control/data flow diagrams
- [Operations Manual](docs/operations.md) — All-in-One deployment, HA scaling, TLS/CA rotation, GC, and troubleshooting
- [All-in-One Deployment Guide](deploy/all-in-one/README.md) — 2C4G memory budgets, profiles, multi-node build scaling, and installer flags
- [GitHub CI/CD Guide](docs/github-ci-cd.md) — Automated deployments via GitHub Actions and Git Webhooks
- [Changelog](CHANGELOG.md) — Version history and release notes

---

## License

Yumme is licensed under the **Apache License, Version 2.0** (`Apache-2.0`). See [LICENSE](LICENSE) for full details.
