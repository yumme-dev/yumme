<div align="center">

<img src="web/public/favicon.svg" alt="Yumme Logo" width="72" height="72" />

# Yumme

**开源、自托管的 Kubernetes 原生 PaaS —— Vercel、Heroku、Railway、Coolify 与 Dokploy 的云原生替代方案。**<br/>
从源码、容器镜像或一键模板出发，几分钟内完成带自动 HTTPS 的 k3s 生产部署——最低单台 2C4G 起步，平滑扩展至多节点高可用集群。

[English](README.md) | **简体中文**

[![官网](https://img.shields.io/badge/官网-yumme.dev-10b981)](https://yumme.dev)
[![Release](https://img.shields.io/github/v/release/yumme-dev/yumme?color=10b981&label=Release)](https://github.com/yumme-dev/yumme/releases)
[![Release](https://github.com/yumme-dev/yumme/actions/workflows/release.yml/badge.svg)](https://github.com/yumme-dev/yumme/actions/workflows/release.yml)
[![Go Version](https://img.shields.io/github/go-mod/go-version/yumme-dev/yumme?color=00ADD8)](go.mod)
[![Platform](https://img.shields.io/badge/Platform-linux%2Famd64%20%7C%20linux%2Farm64-10b981)](#系统架构)
[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)

[官网](https://yumme.dev) · [核心特性](#核心特性) · [快速开始](#快速开始) · [系统架构](#系统架构) · [CLI 与 MCP](#cli-与-ai-agent-mcp) · [本地开发](#本地开发) · [文档导航](#文档导航)

</div>

---

## 核心特性

- **统一应用模型与三种交付模式**：
  - **源码部署** — 支持本地归档上传或接入 Git 仓库 Webhook（`GitHub` / `Gitea` / `Forgejo` / `GitLab` 验签），按源码自动选择 `Dockerfile` 或免配置 **Railpack**，由无根（rootless）BuildKit 构建推送镜像。
  - **镜像直部署** — 跳过构建直接部署公网或私有 OCI 镜像（`yumme deploy --image ghcr.io/org/app:v1.0.0`），完整支持发布、回滚与启停，控制面零镜像仓库网络依赖。
  - **声明式模板一键部署** — 全部模板持久化于控制面数据库（`catalog_templates`），内置 4 类 10 个常用中间件与开源应用模板（**PostgreSQL 18**、**Redis 8**、**MySQL 8.4**、**Apache Kafka 3.9（KRaft）**、**Apache Pulsar 4.0**、**RustFS**、**Grafana**、**VictoriaMetrics**、**VictoriaLogs**、**Gitea**），并支持全局管理员通过控制台或 MCP 以 JSON/YAML 自定义与维护模板，支持 `TCP` 内网服务与多端口 `extra_ports`。
- **单应用多环境、多集群（多对多）与单应用多部署** — 可定义多个部署环境（如 `dev` / `staging` / `prod`）并登记多个 k3s 集群；每个环境通过多对多关联绑定**多个集群（其中恰好一个为默认集群）**，一个集群也可同时服务多个环境。同一应用的每个已启用环境可拥有多个独立**部署实例**——内置不可删除的 `default` 默认部署加上按需新建的槽位（`worker`、`scheduler`、`canary`、`us-west` 等），每条部署创建时即固定不可变的 `(环境, 集群)` 绑定与独立 6 位地址后缀，运行配置、密文加密与日志/指标/终端严格按部署隔离。构建保持应用级并产出不可变摘要镜像；`<env>-<space>` 命名空间按环境隔离；公网域名从不携带部署名；零重构建一键晋级既可跨环境，也可在同一环境内跨部署实例（如 `default` → `canary`）。
- **数据库定时备份与一键恢复** — PostgreSQL / MySQL / Redis 模板应用原生支持 UTC Cron 定时备份、手动备份、保留份数自动修剪与一键覆盖恢复：集群内非 root 一次性 Job 执行，经控制面 AEAD 短期令牌流式直传对象存储（零 SSH、零 S3 凭据泄露），恢复先 fail-closed 校验 SHA-256 摘要，支持浏览器会话认证下载。
- **无状态控制面与多副本高可用（HA）** — `yumme-server` 不依赖任何本地持久磁盘，支持 `replicas >= 2` 无会话粘滞部署：无全局锁事务内实时 RBAC 鉴权、Redis 租约选主调度单例后台循环、跨副本 Redis Pub/Sub 中继（网关 RPC 与容器 Web 终端）、`/readyz` 排空停机，以及 30 秒证书热重载与多 CA 滚动轮换。
- **零 SSH 集群级 Worker 与控制台一键自升级** — 每个 k3s 集群仅需运行 1 个无状态 `yumme-worker`，主动经 mTLS 双向长连接接入控制面（无需 SSH 密钥、无需开放节点入站端口），承担构建、部署、实时日志/指标采集、容器 Web 终端与控制台平台一键自升级（迁移 Job 失败自动中止 → 滚动更新 `yumme-server` → 更新 `yumme-worker`），并由本地 journal 保证事件幂等不丢。
- **异构并发构建、缓存清理与全链路自动 GC** — BuildKit 拆分为 **shared / dedicated** 双 DaemonSet，启动时按宿主机 CPU/内存自适应计算 `max-parallelism` 与缓存 GC 上限，支持控制台单节点/全集群一键 `buildctl prune` 释放构建缓存；同应用构建互斥（新提交自动 `SUPERSEDED` 排队旧单）、多节点缓存亲和粘性路由；部署后自动修剪超出「当前 + 最近 5 个历史发布」的 K8s ConfigMap/Secret；控制面每小时按引用核验回收无主镜像清单（永久保护所有发布/回滚引用），内置仓库每日凌晨自动回收 RustFS S3 无引用镜像层 blob。
- **应用多副本与全链路多架构（`amd64` / `arm64`）** — 无状态应用支持 **1～16 副本**与零停机滚动更新（`maxUnavailable=0, maxSurge=1`），带 RWO 持久卷应用强制单副本 fail-closed 保护；支持每 Pod 实时日志/监控与指定副本 Web 终端（`/bin/sh` / `/bin/bash`）；主控与扩容一键脚本（`install.sh` / `join.sh`）、构建、产物校验与运行调度全面支持 `linux/amd64` 与 `linux/arm64`。
- **四端统一权限、多 OIDC 与远程 MCP** — Web 控制台（深色 / 浅色 / 跟随系统主题）、ConnectRPC API、`yumme` CLI 与 Streamable HTTP `/mcp` 实时共用同一套 RBAC 权限与审计链路，支持运行期多 OIDC 身份源（含 JIT 自动建号）与个人访问令牌（PAT）。
- **轻量 2C4G 全容器化部署** — 单行命令一键部署 k3s 与全套容器化组件（Traefik Let's Encrypt 自动 HTTPS、PostgreSQL 18、Redis 8、RustFS、内置 S3 私有仓库、rootless BuildKit），全平台仅 **2 个 PVC**，单台 2 核 4G 主机即可开箱运行。

---

## 快速开始

### 1. 单机一键自部署（支持 `linux/amd64` 与 `linux/arm64`，最低 2 核 4G，推荐 4 核 8G+）

无需 `git clone`，单行命令即可自动安装 k3s 并在 `yumme-system` 命名空间完成全栈部署：

```bash
# 国内主机（内置镜像加速；传入 --acme-email 自动签发 Let's Encrypt 公网 HTTPS）
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/yumme-dev/yumme/v0.3.0/scripts/install.sh | sudo bash -s -- \
  --console-domain console.example.com \
  --app-domain apps.example.com \
  --acme-email ops@example.com \
  --version v0.3.0 \
  --region cn --profile auto --setup-swap \
  --non-interactive --json
```

<details>
<summary>海外主机直连 GitHub（<code>--region global</code>）</summary>

```bash
curl -fsSL https://raw.githubusercontent.com/yumme-dev/yumme/v0.3.0/scripts/install.sh | sudo bash -s -- \
  --console-domain console.example.com \
  --app-domain apps.example.com \
  --acme-email ops@example.com \
  --version v0.3.0 \
  --region global --profile auto --setup-swap \
  --non-interactive --json
```

</details>

> **提示**：可通过 `--data-dir /data/yumme` 指定独立数据盘存放 k3s 运行态与 PVC，或传入 `--external-registry` 关闭内置私有仓库。完整参数与 AI Agent 安装前确认清单见 [deploy/all-in-one/README.md](deploy/all-in-one/README.md)。

### 2. 多节点扩容与专用构建节点（支持 `amd64` / `arm64`）

新增业务节点或专用构建节点加入同一集群，无需重复安装 `yumme-worker`：

```bash
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/yumme-dev/yumme/v0.3.0/scripts/join.sh | sudo bash -s -- \
  --server-url https://<主节点内网IP>:6443 \
  --token <k3s-node-token> \
  --build-role dedicated \
  --region cn --non-interactive --json
```

- `--build-role none`（默认）：仅运行业务应用，不参与构建。
- `--build-role shared`：同时运行业务应用与共享层 BuildKit。
- `--build-role dedicated`：自动打上 `yumme.dev/build-only=true` 标签与 `NoSchedule` 污点，专职运行不限配额的专用层 BuildKit。

---

## 系统架构

```mermaid
flowchart LR
    Users["Web 控制台 / CLI / MCP / Git Webhook"] -->|"HTTPS · ConnectRPC / Streamable HTTP"| CP["无状态控制面<br/>yumme-server（1..N 副本）"]

    CP --> PG[("PostgreSQL 18<br/>业务事实源")]
    CP --> Redis[("Redis 8<br/>会话、租约与跨副本中继")]
    CP --> S3[("RustFS / S3<br/>源码归档、数据库备份与私有仓库存储")]

    W["集群级 Worker（每集群 1 个）<br/>yumme-worker（0 PVC）"] -->|"主动出站 mTLS 双向流"| CP
    W --> K3S["k3s 集群（amd64 / arm64 · 多环境多集群）"]

    K3S --> BK["BuildKit 双 DaemonSet<br/>shared + dedicated（自适应）"]
    K3S --> RT["应用 Deployment<br/>1..16 副本 + Traefik 自动 HTTPS"]
    K3S -.->|"可选外迁"| OBS["VictoriaLogs / VictoriaMetrics"]
```

| 组件 | 分发方式 | 职责 |
| --- | --- | --- |
| **`yumme-server`** | `ghcr.io/yumme-dev/yumme-server` | 嵌入 React 控制台、ConnectRPC API、远程 `/mcp`、RBAC/OIDC/PAT 认证、构建调度、产物核验与镜像清单 GC |
| **`yumme-worker`** | `ghcr.io/yumme-dev/yumme-worker` | 出站 mTLS 执行代理、本地事件 journal、BuildKit 池粘性路由、K8s 运行时收敛、日志/指标采集与 Web 终端执行 |
| **`yumme`** | [GitHub Releases](https://github.com/yumme-dev/yumme/releases)（`linux` / `darwin`，`amd64` / `arm64`） | 开发者与 CI/CD 命令行客户端 |

---

## CLI 与 AI Agent（MCP）

从 [GitHub Releases](https://github.com/yumme-dev/yumme/releases) 下载对应平台的 `yumme` 二进制，或通过 `make build-cli` 本地编译：

```bash
# 浏览器 OAuth 登录（CI 场景可通过标准输入写入 PAT）
yumme auth login --server https://console.example.com
# echo "$YUMME_TOKEN" | yumme auth token --server https://console.example.com --token-stdin

# 绑定当前目录并从源码构建部署
yumme workspace list
yumme use default/my-app
yumme deploy --dry-run
yumme deploy

# 或直接部署已构建好的 OCI 镜像到指定环境（推荐配合 GitHub Actions）
yumme deploy --image ghcr.io/your-org/my-app:v1.0.0 --env staging

# 查看部署环境、管理应用的多个部署实例，并零重构建一键晋级
yumme env list
yumme deployment list --env prod
yumme deployment create --env prod --slug canary --name "灰度" --clone-from default
yumme promote --from staging --to prod
yumme promote --from prod --to prod --from-deployment default --to-deployment canary
```

- **远程 MCP**：AI Agent 可直接连接控制面 `https://console.example.com/mcp`（Streamable HTTP），通过 OAuth 或 PAT 鉴权，实时遵循同一套工作空间与应用级 RBAC 权限。
- **GitHub CI/CD**：参考 [GitHub CI/CD 接入指南](docs/github-ci-cd.md) 配置 GitHub Actions → GHCR → `yumme deploy --image` 或 Git Webhook 自动部署。

---

## 本地开发

### 环境要求

- **Go** `1.26+`（`go.mod` 指定 `toolchain go1.27.4`，`GOTOOLCHAIN=auto` 会自动拉取）
- **Node.js** `22.13+` / `24 LTS` 与 **pnpm** `10`
- **Docker Compose**（自动拉起 PostgreSQL 18、Redis 8 与 RustFS 1.0）
- **protoc**（仅执行 `make generate` 重新生成协议代码时需要）

### 一键启动开发环境

```bash
pnpm --dir web install --frozen-lockfile
make dev
```

`make dev` 会自动启动 PostgreSQL / Redis / RustFS，在 `var/dev/` 下生成本地开发密钥，初始化独立的 `yumme_dev` 数据库并创建 `admin` 账号（密码输出在终端并保存在 `var/dev/admin.env`），随后在前台启动控制面，访问 <http://127.0.0.1:8080> 即可登录。

### 常用开发命令

| 命令 | 说明 |
| --- | --- |
| `make dev` | 一键启动依赖、专用开发库、管理员与控制面 |
| `make build` | 构建 `bin/yumme-server`、`bin/yumme-worker`、`bin/yumme` |
| `make web-build` | 构建前端产物并同步至 Go 嵌入目录 |
| `make test` | 运行二进制依赖边界检查、前端控件规范检查、Go `-race` 测试与 Vitest |
| `make integration-test` | 基于 Compose 的 PostgreSQL / Redis / RustFS 运行全量集成测试 |
| `make smoke` | 运行控制面、`yumme` CLI 与远程 `/mcp` 端到端冒烟（含 PAT 撤销失效） |
| `make e2e` | 隔离临时库与 Redis DB 运行 9 组 Playwright 端到端测试 |
| `make generate` | 重新生成 Go / TypeScript Protobuf 与 Connect 代码 |

配置优先级为 **显式命令行参数 > 配置文件（`--config`）> 环境变量 > 内置默认值**，完整参数参考 [config.example.yaml](config.example.yaml) 与 [运维手册](docs/operations.md)。

---

## 文档导航

- [产品文档](docs/product.md) — 交付模式、工作空间与权限模型、构建、发布与运行维护
- [技术文档](docs/technical.md) — 进程边界、接口契约、高可用架构、数据模型与测试验证
- [架构图解](docs/architecture.md) — 系统拓扑与控制面/数据面调用流
- [运维手册](docs/operations.md) — All-in-One 部署、多副本 HA、TLS/CA 轮换、GC 与故障排查
- [All-in-One 部署指南](deploy/all-in-one/README.md) — 2C4G 内存预算、资源档位、多节点构建扩容与安装参数
- [GitHub CI/CD 接入指南](docs/github-ci-cd.md) — GitHub Actions 与 Git Webhook 自动部署实践
- [更新日志](CHANGELOG.md) — 版本发布记录与变更说明
- [项目约定](AGENTS.md) — 仓库开发规范与质量门禁

---

## 许可证

本项目采用 **Apache License, Version 2.0（`Apache-2.0`）** 开源协议，详见 [LICENSE](LICENSE)。
