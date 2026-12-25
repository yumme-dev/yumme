# Yumme 单机 All-in-One（最低 2 核 4G）与多机扩展部署指南

本目录提供一套**先装 k3s、全组件容器化部署**的标准部署方案，适用于单机快速起步，也支持后续随时加机器平滑扩容。主控安装脚本 `install.sh` 与节点加入脚本 `join.sh` 均认证 `linux/amd64` 与 `linux/arm64` 主机（其他架构预检报错退出，`--force` 可跳过检查）；控制面启动时自动幂等播种内置应用模板目录（`catalog_templates`，不覆盖运营者对模板的编辑、停用与重置）。

## 一眼看懂：按主机数量的部署方式

| 主机数量 | 推荐部署方式 | 核心特点 |
| --- | --- | --- |
| **1 台主机**（最低 **2C4G**，推荐 4C8G+） | 运行 [scripts/install.sh](../../scripts/install.sh) | 先安装 k3s，再在 `yumme-system` 中容器化部署 PostgreSQL、Redis、RustFS、内置私有仓库（可关闭，含每日镜像层回收 CronJob）、无状态 rootless BuildKit（shared / dedicated 分层双 DaemonSet，首个构建节点由安装脚本自动标记）、`yumme-server` 与 1 个集群级 `yumme-worker`；不额外安装 Docker |
| **2 台及以上（同集群扩容）** | 新机器运行 [scripts/join.sh](../../scripts/join.sh)（或原生 `k3s agent`） | **一个 k3s 集群只需要一个 `yumme-worker`**；新节点加入后自动进入 `kube-scheduler` 调度池并纳入全集群 Kubelet 指标采集，不需要在新节点重复安装 `yumme-worker` 或 BuildKit；加入命令可用 `--build-role shared`（普通构建节点）或 `--build-role dedicated`（专用构建机，自动写标签与污点）声明构建角色，也可事后打 `yumme.dev/build-node=true` 标签自动运行共享层 BuildKit |
| **多台分离（高负载生产 / 多集群多环境）** | 数据面（PG/Redis/S3/仓库）外迁至独立主机或云托管，或向同一控制面登记多个独立 k3s 集群（每集群 1 个 `yumme-worker` + 多台 `k3s agent`） | 控制面严格无状态，可随时迁移重建；在「全局管理 → 基础设施 → 集群管理」登记各集群，并在「环境与集群」为 `dev` / `staging` / `prod` 等环境勾选关联集群（环境-集群多对多，每环境恰一个默认集群）、仓库与默认根域名，即可实现单应用多环境/多集群部署与零重构建一键晋级（Promote）；同一应用的每个环境还可按需创建多个部署实例（附加部署可绑定环境已关联的其他集群）；构建负载通过节点标签 `yumme.dev/build-node=true` 圈定构建节点，专用构建节点可加污点 `yumme.dev/build-only=true:NoSchedule` 隔离应用负载，同一应用的构建按缓存亲和优先回到上次使用的构建节点 |

### 有状态 vs 无状态边界（极简 2 个 PVC）

整个 `yumme-system` 命名空间**只有 2 个有状态 PVC**：
- **有状态（带 PVC）**：`yumme-postgres`（业务事实源）与 `yumme-rustfs`（S3 对象存储，分两桶存放源码归档与数据库备份 `yumme-source`、内置私有仓库镜像层 `yumme-registry`；数据库模板应用的备份负载同样落在 `yumme-source` 桶的 `backups/<空间ID>/<应用ID>/<备份ID>.<扩展名>` 前缀下，不引入额外 PVC，备份任务容器只持短期签名令牌、不接触对象存储凭据）；
- **无状态（0 PVC，可随时重建或跨节点漂移）**：`yumme-server`、`yumme-worker`（mTLS 证书经 `--state-secret` 存于 Kubernetes Secret）、`yumme-buildkit`（DaemonSet，每构建节点一个，有界 `emptyDir` 缓存）、`yumme-registry`（S3 后端直连 RustFS `yumme-registry` 桶）、`yumme-redis`（纯内存会话/频控缓存）。

## 2 核 4G（`2c4g` 轻量档）内存与防 OOM 基线

`scripts/install.sh --profile auto` 检测到主机内存 ≤ 4.5 GiB 时自动应用 [profiles/2c4g.env](profiles/2c4g.env)：

- **全栈跑在 k3s 内（不叠加 Docker）**：k3s 关闭 `servicelb` 与 `metrics-server`（Yumme 直采 Kubelet `/metrics/resource`）；
- **常驻底座约 1.2~1.5 GiB**：PG `shared_buffers=64MB` / `YUMME_DB_MAX_OPEN_CONNS=10`、Redis `64mb` 关闭持久化、RustFS `256Mi` 上限、内置 `registry:2` `128Mi` 上限、`yumme-server` / `yumme-worker` 配置 `GOMEMLIMIT`；
- **构建防 OOM**：BuildKit `max-parallelism=1`、缓存上限 `4Gi` 并开启自动 GC；推荐配合 `--setup-swap` 为宿主机准备 2~4 GiB Swap。

## 国内外网络适配

- **国内环境（`--region cn`）**：自动启用 `INSTALL_K3S_MIRROR=cn`，为 k3s 和 BuildKit 生成镜像加速配置，并支持 `--image-registry` 与 `--registry-mirror` 覆盖；
- **国外环境（`--region global`）**：直连 `get.k3s.io`、Docker Hub 与 `ghcr.io`；
- **自动探测（`--region auto`，默认）**：探测网络连通性后自动选择。

## 多节点构建扩容（BuildKit 双 DaemonSet 分层池）

BuildKit 拆分为共用同名 Service 与 NetworkPolicy 的两个无状态 rootless DaemonSet（`yumme.dev/buildkit-tier` 分层）；`scripts/install.sh` 在集群尚无构建节点时自动把首个 k3s server 节点标记为构建节点，保证单机安装开箱即可构建，多节点集群可自行改选或追加构建节点。新节点加入集群时，`join.sh` 支持用 `--build-role <none|shared|dedicated>`（默认 `none`）直接声明构建角色，免去手工打标签与污点。

- **shared 层（`yumme-buildkit`）**：调度到标签 `yumme.dev/build-node=true` 且不带 `yumme.dev/build-only` 标签的普通构建节点（affinity 排除 + 不容忍专用污点，绝不落专用构建机），沿用安装档位的 requests/limits 与缓存预算；给任意节点打标签即可使其加入共享构建节点池：

  ```bash
  kubectl label node <节点名> yumme.dev/build-node=true
  # 可选：把节点变成专用构建节点（加入 dedicated 层并拒绝常规应用负载；
  # 或直接在 join.sh 用 --build-role dedicated 一步完成）
  kubectl label node <节点名> yumme.dev/build-only=true
  kubectl taint node <节点名> yumme.dev/build-only=true:NoSchedule
  ```

- **dedicated 层（`yumme-buildkit-dedicated`）**：仅调度到 `yumme.dev/build-node=true` + `yumme.dev/build-only=true` 的专用构建节点并容忍 `yumme.dev/build-only=true:NoSchedule` 污点；不设 CPU/内存 limits、吃满整机做并行构建，缓存预算由 `BUILDKIT_DEDICATED_CACHE_SIZE_LIMIT`（默认 `40Gi`）控制。
- **按宿主机规格自适应配置**：两层共用同一段 `render-config` initContainer 脚本，按宿主机 CPU/内存自适应改写 `max-parallelism` 与 `gckeepstorage`（专用层全自适应，并发钳位 `[1, 16]`、GC 缓存钳位 `[4, 32] GiB`；共享层以档位基线起步、仅 ≥4 CPU 且 >5 GiB 内存的大规格宿主机只增不减），镜像加速源与内部 CA 条目原样保留。
- **缓存亲和粘性调度**：`yumme-worker` 通过 `pods:list` 发现各就绪 BuildKit Pod（不分层统一发现），同一应用的构建优先调度到上次使用的节点（复用层缓存），其次按应用一致性哈希选主，均无空闲槽位时溢出到最空闲的就绪节点；同一应用同时至多一个运行中构建，排队中的旧构建在新构建提交时自动取消（`SUPERSEDED`）。
- **并发槽位**：每节点构建槽位默认自动推导（每槽位按 2 vCPU + 2 GiB 估算：共享节点预留 2 GiB、上限 8，专用构建节点预留 1 GiB、上限 16；2C4G 自动 = 1、4C8G = 2、8C16G = 4）。可用 `yumme-worker run --build-concurrency=<N>`（`0` = 自动，手动上限 32）覆盖，或在控制台「全局管理 → 集群管理 → 集群机器」按机器设置构建角色（`NONE` / `SHARED` / `DEDICATED`）与并发模式（`AUTO` / `MANUAL` 1–32）；控制台配置经活跃 worker 的 mTLS 流转发为最小的 `nodes:patch`（`DEDICATED` 在同一 patch 中写入 `yumme.dev/build-only` 标签与污点，`SHARED` / `NONE` 同步清除）并记入审计。
- **专职构建 worker（可选）**：需要更高构建吞吐时，可追加 `yumme-worker run --build-only`，该 worker 只承担构建能力；构建在排队时不绑定节点，开始时才分配给有空闲槽位的 worker。

## 内置私有仓库每日镜像层回收（`yumme-registry-gc`）

开启内置私有仓库时，清单自动部署每日凌晨 3 点（`0 3 * * *`，`concurrencyPolicy: Forbid`）的 `yumme-registry-gc` CronJob，以与运行中 registry 相同的 `REGISTRY_STORAGE*` 环境变量直连 RustFS `yumme-registry` 桶执行 `registry garbage-collect --delete-untagged`，回收反复构建产生的无引用镜像层与悬空 blob；GC Job 不监听任何端口，与运行中的 registry Deployment 无冲突。需要提前手动回收时可一次性触发（执行完删除手动 Job）：

```bash
kubectl -n yumme-system create job --from=cronjob/yumme-registry-gc yumme-registry-gc-manual
kubectl -n yumme-system logs -f job/yumme-registry-gc-manual
```

使用 `--external-registry` 关闭内置仓库时，该 CronJob 不部署，外置仓库的存储回收按其自身方案处理。

## 控制面多副本（HA）

`yumme-server` 无状态（0 PVC），支持 `replicas >= 2` 多副本部署以消除控制面单点：所有副本共用 PostgreSQL、Redis 与 RustFS，跨副本协调全部走共享 Redis（后台循环租约、worker 网关跨副本中继、频控与退避键），控制台、API、CLI、远程 MCP 与容器 Web 终端均无需会话粘滞，任一副本可服务。

- **设置副本数**：编辑所用档位 `profiles/2c4g.env` 或 `profiles/standard.env` 的 `SERVER_REPLICAS`（默认 `1`，HA 设 `2` 或更高）后执行安装；已安装实例可直接扩缩：`kubectl -n yumme-system scale deployment/yumme-server --replicas=2`。清单内置按主机名的软反亲和，多副本尽量分散到不同节点（单节点多副本也可运行），生产 HA 建议至少 2 个节点。
- **探针**：`livenessProbe` 指向管理端口 `/healthz`（轻量存活，恒 200），`readinessProbe` 指向 `/readyz`（排空标记 + PostgreSQL/Redis 在 2 秒预算内 ping，失败或排空返回 503）；副本退出先置 `/readyz` 为 503，滚动更新与缩容自动摘除流量。

## 平台一键自升级与构建缓存清理

- **控制台一键自升级**：全局管理员可在「全局管理 → 系统状态」的「平台版本与升级」横幅在线检查新版本（GitHub Releases 查询结果缓存 10 分钟，可强制刷新；离线时降级提示且不影响手动升级）并一键自升级 `yumme-server` 与 `yumme-worker`：worker 先运行一次性数据库迁移 Job（失败自动中止，现网服务不受影响），再滚动更新两个 Deployment（`/readyz` 探针保障零停机），全程复用既有 RBAC、零新增权限；目标版本仅接受 `vX.Y.Z` 与 `vX.Y.Z-rc.N`，镜像仅从控制面启动参数 `--upgrade-image-prefix`（默认 `ghcr.io/yumme-dev`，与 GHCR 发布渠道一致）拼接，杜绝任意镜像注入。离线环境可给控制面追加 `--disable-upgrade-check` 关闭在线版本检查（手动输入目标版本的升级不受影响）。k3s 本体与其余清单组件（PostgreSQL、Redis、RustFS、内置仓库、BuildKit、Traefik）不在自升级范围，仍按重跑安装脚本 / 清单包的路径升级；多副本（HA）实例升级时逐副本滚动替换，无需会话粘滞。
- **BuildKit 构建缓存清理**：反复构建累积的层缓存可由全局管理员在「全局管理 → 集群管理 → 集群机器」一键回收——可对单台 BuildKit 就绪机器或全部就绪构建节点执行 `buildctl prune`（确认弹窗可选「彻底清理全部未使用缓存（--all）」），完成后逐节点反馈释放的磁盘空间；清理不影响运行中的应用与在途构建，可作为 `yumme-registry-gc` 镜像层回收之外的日常磁盘维护手段。

## 快速执行（人类与 AI Agent 通用）

### AI Agent 执行安装前确认清单

AI Agent 替用户执行 `scripts/install.sh`（尤其 `--non-interactive`）前，应**主动向用户确认以下两项可选配置**，再按用户选择组装命令行参数：

**① 数据存储路径 `--data-dir <path>`**（环境变量 `YUMME_DATA_DIR`，非必填，默认 `/var/lib/rancher/k3s`）——把以下三点如实告知：

1. **用途**：决定 k3s 运行态、容器镜像与全部持久卷（PostgreSQL、RustFS、Traefik ACME 证书及用户应用 PVC）在宿主机上的落盘位置；
2. **非必填与默认值**：不传也可以，默认使用 `/var/lib/rancher/k3s`（持久卷位于 `/var/lib/rancher/k3s/storage`）；交互终端（含 `curl | sudo bash` 经 `/dev/tty`）首次安装未传时，脚本会主动询问并说明；
3. **数据盘建议与迁移边界**：主机挂载了独立数据盘时建议传入自定义路径（如 `--data-dir /data/yumme`），k3s 运行态与容器镜像落到 `<path>/k3s`、全部持久卷落到 `<path>/storage`，既防止镜像与业务数据撑满小系统盘，又避免日后执行 `k3s-uninstall.sh` 误删业务存储目录；路径确定后的迁移需按既有备份恢复流程执行，脚本不提供在线迁移。

**② ACME 邮箱 `--acme-email <email>`**——把以下三点如实告知，由用户决定选择自动 HTTPS、已有证书还是先用自签证书体验：

1. **用途**：邮箱仅用于向 Let's Encrypt 注册免费公网 HTTPS 证书，并接收续期失败与紧急安全通知，不是登录账号；
2. **非必填**：不提供也可以，直接回车跳过；
3. **影响**：填写邮箱（且域名已解析、80/443 公网可达）→ 控制台与所有应用域名自动签发并无感续期公网可信 HTTPS；跳过 → 使用自签证书，浏览器会提示「不安全」，后续可随时补传 `--acme-email` 幂等重跑切换。

对应行为约定：交互终端（非 `--non-interactive`；含 `curl | sudo bash` 经 `/dev/tty`）首次安装未传 `--data-dir` 或 `--acme-email`/`--tls-cert-file` 时，脚本会在预检后主动询问上述要点；`--non-interactive` 模式绝不等待 stdin，未指定 `--data-dir` 时会在 `--dry-run --json` 的 `warnings` 中提示将使用默认路径 `/var/lib/rancher/k3s` 并建议向用户确认数据盘，未提供邮箱与证书时提示自签证书边界；JSON 结果以 `data_dir`/`k3s_data_dir`/`storage_path` 字段明确反馈最终路径。若用户已有公网证书，则改传 `--tls-cert-file`/`--tls-key-file`。

### 1. 第一台主机免 `git clone` 单行一键安装（含自动 HTTPS 与零手工闭环初始化）

无需克隆仓库：`scripts/install.sh` 检测到本机无 `deploy/all-in-one/` 时会自动按版本拉取对应部署清单包（Release 优先下载 `yumme-deploy-<version>.tar.gz` 并校对 `SHA256SUMS.txt`，`latest`/`main` 回退拉取轻量清单文件，国内自动走多源加速代理）。传入 `--acme-email` 时自动为 k3s 内置 Traefik 启用 Let's Encrypt（HTTP-01）自动签发公网可信 HTTPS 证书，同时覆盖控制台域名与全部应用域名（未传时交互终端经 `/dev/tty` 询问确认，或支持 `--tls-cert-file`/`--tls-key-file` 与自动自签证书）。安装脚本会自动完成默认集群登记（`yumme-server admin bootstrap-cluster --cluster-name`，默认「默认集群」）、worker 首次 mTLS 注册与能力自报、内置私有仓库校验、默认 `prod` 部署环境初始化与默认工作空间 `default` 初始化，安装结束打开浏览器即可直接新建应用部署。主机挂载了独立数据盘时，可追加可选 `--data-dir /data/yumme`（默认 `/var/lib/rancher/k3s`，见上方「AI Agent 执行安装前确认清单」）：

```bash
# 国内主机单行一键安装（自动走国内镜像源与 GitHub 代理）
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/yumme-dev/yumme/main/scripts/install.sh | sudo bash -s -- \
  --console-domain control.example.com \
  --app-domain apps.example.com \
  --data-dir /data/yumme \
  --acme-email ops@example.com \
  --region cn \
  --profile auto \
  --setup-swap \
  --non-interactive \
  --json
```

国外主机直连 GitHub，或关闭内置私有仓库、改用外部镜像仓库（2C4G 下更省内存和磁盘）：

```bash
curl -fsSL https://raw.githubusercontent.com/yumme-dev/yumme/main/scripts/install.sh | sudo bash -s -- \
  --console-domain control.example.com \
  --app-domain apps.example.com \
  --external-registry \
  --region global \
  --non-interactive \
  --json
```

> 离线或私有内网场景仍支持在本地仓库目录执行 `sudo bash scripts/install.sh ...`，或通过 `--bundle-url <tar.gz>` / `YUMME_ALL_IN_ONE_DIR` 指定自定义部署清单来源。

### 2. 后续节点免 `git clone` 一键加入集群（AI Agent 友好）

第一台主机安装完成后会在 JSON 结果（`join_command`）中直接输出可粘贴的免 `git clone` 单行加入命令，也可手动传入参数执行。`join.sh` 同样支持可选 `--data-dir <path>`（环境变量 `YUMME_DATA_DIR`），把扩容节点的容器镜像与运行数据落盘到指定数据盘：

```bash
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/yumme-dev/yumme/main/scripts/join.sh | sudo bash -s -- \
  --server-url https://<主节点内网IP>:6443 \
  --token <k3s-node-token> \
  --data-dir /data/yumme \
  --region cn \
  --registry-endpoint <主节点内网IP>:30500 \
  --registry-ca-b64 '<主节点内部CA的Base64>' \
  --non-interactive \
  --json
```

> 两个脚本均支持 `--dry-run`（仅执行环境预检，不改动系统）、`--non-interactive`（无任何交互提示）和 `--json`（标准输出只打印结构化 JSON，日志走 stderr），可直接由 AI Agent 调度执行并解析结果。
