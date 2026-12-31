# Yumme 第一期运维手册

面向自部署与独立托管实例的安装、配置、升级与限制说明。产品只含控制面（`yumme-server serve`）与 worker（`yumme-worker run`）两类常驻进程；CLI 为按需启动的客户端。PostgreSQL、Redis、S3 兼容对象存储（默认 RustFS）、Kubernetes（k3s）、镜像仓库是安装方自备的外部基础设施，产品代码本身不内置这些服务；面向自部署开箱体验，仓库另提供先装 k3s、再全容器化部署上述依赖的一键安装脚本与清单（见下文「部署拓扑与一键安装」）。控制面无状态，不把业务数据写入本地磁盘：配置来自环境变量、命令行参数或只读挂载的配置文件，源码归档保存在对象存储。使用路径见 [产品文档](product.md)，实现及验证边界见 [技术文档](technical.md)。


### 远端集群、出口策略与 2FA 应急操作

- 控制面 `serve` 可用 `--outbound-allow-private-cidrs` 和 `--outbound-allow-hosts` 配置按用途隔离的私网例外，格式分别为 `storage=10.0.0.0/8` 与 `smtp=.mail.internal`；支持逗号分隔或重复传参，用途为 `storage`、`notification`、`smtp`、`registry`。
- `scripts/join-cluster.sh --mode auto|fresh-k3s|existing-k3s|existing-k8s` 接入远端集群；还需 `--server` 和 `--token-file`。`deploy/cluster-worker/` 提供 RBAC、worker 清单和控制面 `:8443` 暴露模板（NodePort、LoadBalancer 或 TLS 透传三选一，TLS 在控制面终止）。worker 主动出站连接控制面。
- worker 的 `--ingress-namespace`、`--ingress-pod-selector` 指定 NetworkPolicy 放行的入口控制器；`--disable-network-policy` 禁止创建该策略。节点监控直连 kubelet `:10250` 的 `/metrics/resource` 和 `/stats/summary`，需要 `nodes/metrics`、`nodes/stats` 的 get 权限及 kubelet webhook 授权，不授予 `nodes/proxy`。
- 账号失去 TOTP 时，维护方可执行 `yumme-server admin reset-totp --username <用户名> --database-url <连接串>`，或通过 `DATABASE_URL` 提供数据库地址。命令直接执行，无交互确认；它删除凭据、使会话失效并记录系统审计。浏览器的全局管理员也可执行 `ResetUserTOTP`。

## 0. 部署拓扑与一键安装（一眼看懂）

| 主机数量 | 推荐部署方式 | 核心说明 |
| --- | --- | --- |
| **1 台主机（最低 2 核 4G，推荐 4C8G+）** | 运行 [scripts/install.sh](../scripts/install.sh) 全容器化 All-in-One | 先装 k3s（关闭 `servicelb` 与 `metrics-server`，不额外安装 Docker），在 `yumme-system` 中容器化部署 PG、Redis、RustFS、内置轻量私有仓库（默认开启，S3 后端直存 RustFS `yumme-registry` 桶，可 `--external-registry` 关闭）、无状态 rootless BuildKit（shared / dedicated 分层双 DaemonSet，首个构建节点由安装脚本自动标记）、`yumme-server` 与 1 个集群级无状态 `yumme-worker`（证书存 K8s Secret，0 PVC）。整个平台仅 PG 与 RustFS 带 PVC；检测到 ≤4.5 GiB 内存自动启用 [2c4g.env](../deploy/all-in-one/profiles/2c4g.env) 轻量调优 |
| **2 台及以上（同集群平滑扩容）** | 新机器运行 [scripts/join.sh](../scripts/join.sh)（或原生 `k3s agent`） | **一个 k3s 集群只需要运行一个集群级 `yumme-worker`**。新节点加入后自动进入 `kube-scheduler` 调度池并纳入全集群 Kubelet 指标采集，不需要在新节点重复装 `yumme-worker` 或 BuildKit；加入命令可用 `--build-role shared`（普通构建节点）或 `--build-role dedicated`（专用构建机，自动写入 `yumme.dev/build-only` 标签与 NoSchedule 污点）声明构建角色，也可事后给节点打上 `yumme.dev/build-node=true` 标签把它纳入共享构建节点池（对应 BuildKit DaemonSet 自动在该节点运行），还可追加只承担构建角色的 `yumme-worker`（`--build-only`） |
| **多台分离（控制数据与执行解耦 / 多集群多环境）** | 将 PG/Redis/RustFS/仓库外迁至独立机或云托管，或向同一控制面登记多个独立 k3s 集群（每集群 1 个集群级 worker + N 台 `k3s agent`） | 控制面无状态可随时迁移重建；在「全局管理 → 基础设施 → 集群管理」登记各集群并在「环境与集群」为每个环境（如 `dev` / `staging` / `prod`）勾选关联集群（环境-集群多对多，每环境恰一个默认集群）、仓库与根域名，实现跨集群环境隔离与零重构建 Promote；同一应用的每个环境还可按需创建多个部署实例（附加部署绑定环境已关联的其他集群）；构建负载通过节点标签 `yumme.dev/build-node=true` 圈定构建节点，专用构建节点再加污点 `yumme.dev/build-only=true:NoSchedule` 隔离应用负载，同一应用的构建按缓存亲和优先回到上次使用的构建节点 |

- **免 `git clone` 单行远程安装与扩容**：`scripts/install.sh` 支持直接经 `curl -fsSL <脚本URL> | sudo bash -s -- ...` 管道运行（本机缺少 `deploy/all-in-one/` 时自动按版本拉取 Release 压缩包 `yumme-deploy-<tag>.tar.gz` 并校对 `SHA256SUMS.txt`，无发布包或 `latest`/`main` 时自动回退多源拉取轻量清单文件，结束后自动清理临时目录；亦支持 `--bundle-url` / `--repo` / `YUMME_ALL_IN_ONE_DIR` 覆盖）；两个脚本均认证 `linux/amd64` 与 `linux/arm64` 主机（其他架构预检报错退出，`--force` 可跳过检查）；安装完成后输出的 `join_command` 同样为免 `git clone` 的 `curl | sudo bash` 单行命令。
- **自动 HTTPS（Traefik ACME）与零手工闭环初始化**：`scripts/install.sh` 传入 `--acme-email <email>`（可配合 `--acme-staging` 测试）时自动生成 k3s Traefik `HelmChartConfig` 开启 Let's Encrypt HTTP-01（持久化 `/data/acme.json`），为控制台与全部应用域名（经 worker `--ingress-cert-resolver=letsencrypt`）自动签发公网 HTTPS 证书；脚本同时调用 `yumme-server admin bootstrap-cluster --cluster-name "默认集群"` 幂等完成默认集群登记（可通过命令行参数自定义集群名称）、worker 一次性注册码与首次 mTLS 登记、内置私有仓库校验及默认 `prod` 部署环境初始化，安装完毕开箱即用。
- **国内外网络分流**：`scripts/install.sh` 与 `scripts/join.sh` 支持 `--region cn|global|auto`。国内（`cn`）自动切换 `INSTALL_K3S_MIRROR=cn`、写入 `/etc/rancher/k3s/registries.yaml` 镜像加速并为 BuildKit 同步加速源，同时支持 `--image-registry` 与 `--registry-mirror` 覆盖；国外（`global`）直连官方源。
- **多节点构建扩容与并发控制**：BuildKit 拆分为共用同名 Service 的 shared / dedicated 双 DaemonSet（清单 [50-buildkit.yaml](../deploy/all-in-one/manifests/50-buildkit.yaml)）——shared 层调度到标签 `yumme.dev/build-node=true` 且不带 `yumme.dev/build-only` 标签的节点，沿用安装档位资源配额；dedicated 层仅调度到同时带 `build-node=true` 与 `build-only=true` 标签（并带 `yumme.dev/build-only=true:NoSchedule` 污点）的专用构建节点，不设 CPU/内存 limits 吃满整机，缓存预算由 `BUILDKIT_DEDICATED_CACHE_SIZE_LIMIT`（默认 `40Gi`）控制。两层均由 `render-config` initContainer 按宿主机 CPU/内存自适应改写 `max-parallelism` 与 `gckeepstorage`（专用层全自适应；共享层以档位基线起步、仅 ≥4 CPU 且 >5 GiB 内存的大规格宿主机只增不减），镜像加速源与内部 CA 条目原样保留。新节点加入可用 `join.sh --build-role <none|shared|dedicated>`（默认 `none`）声明构建角色（`dedicated` 自动写入标签与污点）；已有节点也可在控制台「全局管理 → 集群管理 → 集群机器」按机器调整。worker 按「上次节点优先 → 应用一致性哈希 → 溢出最空闲节点」的缓存亲和策略调度；并发槽位可用 `yumme-worker run --build-concurrency`（`0` = 自动按节点资源推导）或控制台按机器设置，详见 [§3 worker 登记与运行](#3-worker-登记与运行) 与 [All-in-One 部署指南](../deploy/all-in-one/README.md#多节点构建扩容buildkit-双-daemonset-分层池)。
- **内置私有仓库镜像层每日回收（`yumme-registry-gc` CronJob）**：内置仓库开启时，清单自动部署每日凌晨 3 点（`0 3 * * *`，`concurrencyPolicy: Forbid`）的 CronJob，对 RustFS `yumme-registry` 桶执行 `registry garbage-collect --delete-untagged` 回收无引用镜像层 blob；需要提前手动回收时可一次性触发：`kubectl -n yumme-system create job --from=cronjob/yumme-registry-gc yumme-registry-gc-manual && kubectl -n yumme-system logs -f job/yumme-registry-gc-manual`，执行完删除该手动 Job 即可。使用 `--external-registry` 关闭内置仓库时，该 CronJob 不部署，外置仓库的存储回收按其自身方案处理。
- **数据存储路径 `--data-dir`（可选，环境变量 `YUMME_DATA_DIR`，默认 `/var/lib/rancher/k3s`）**：两个脚本均支持。未传或传默认值时，k3s 运行态与镜像位于 `/var/lib/rancher/k3s`、全部持久卷（PG、RustFS、Traefik ACME 证书及应用 PVC）位于 `/var/lib/rancher/k3s/storage`；传入自定义路径（如 `/data/yumme`）时，k3s 运行态与容器镜像落到 `<path>/k3s`、全部持久卷落到 `<path>/storage`，既防止镜像与业务数据撑满小系统盘，又避免卸载 k3s 误删业务存储目录。`install.sh` 在交互终端（含 `curl | sudo bash` 经 `/dev/tty`）首次安装未传该参数时主动询问并说明用途、非必填与默认值、数据盘建议；`join.sh` 同样接受可选 `--data-dir` 将扩容节点的容器镜像与运行数据落盘到指定数据盘；路径确定后的迁移需走备份恢复流程。
- **对 AI Agent 友好**：两个脚本均支持 `--non-interactive`（全参数/环境变量无交互）、`--dry-run`（仅环境与网络预检，不改动系统）和 `--json`（stdout 严格输出单行 JSON，日志全部走 stderr，含明确退出码与可复制的 `join_command`）。交互终端下脚本会在预检后主动询问 `--data-dir`（数据盘存储路径）与 `--acme-email`（开启 Let's Encrypt 自动 HTTPS）（`--non-interactive` 绝不等待 stdin，未指定 `--data-dir` 时在 `--dry-run --json` 的 `warnings` 中提示默认路径 `/var/lib/rancher/k3s`，未提供邮箱与证书时提示自签边界，`data_dir`/`k3s_data_dir`/`storage_path` 字段反馈最终路径）；AI Agent 替用户执行前应先确认 `--data-dir` 与 `--acme-email` 两项可选配置，见 [AI Agent 执行安装前确认清单](../deploy/all-in-one/README.md#ai-agent-执行安装前确认清单)。详尽命令与 2C4G 内存预算见 [All-in-One 部署指南](../deploy/all-in-one/README.md)。

## 1. 构建与依赖

- 工具链：Go（go.mod 声明版本，工具链 1.27.4 验证）、Node（^22/^24/≥26，pnpm 10）、make、openssl（证书）、docker（本地基础设施，可选）。
- `make build-server` 生成内嵌 Web 控制台的 `bin/yumme-server`（先执行 `make install`）。`make build-cli` 生成 `bin/yumme`，`make build-worker` 生成 `bin/yumme-worker`，这两个目标使用 Go 工具链。三个二进制均通过 `internal/lib/buildinfo` 统一注入编译期版本元信息，并支持 `--version` / `version` 子命令。
- 控制面（`yumme-server`）与集群 worker（`yumme-worker`）生产分发以多架构容器镜像（GHCR）为主，用户客户端（`yumme` CLI）提供 Linux/macOS 预编译二进制；容器化构建与集群部署清单见 [control-plane Dockerfile](../deploy/server.Dockerfile)、[worker Dockerfile](../deploy/worker.Dockerfile)、[All-in-One 部署清单](../deploy/all-in-one/manifests/) 与 `.github/workflows/{ci,release}.yml`，变更记录见 [CHANGELOG](../CHANGELOG.md)。
- 本地 PostgreSQL、Redis 和 RustFS 通过 `docker compose up -d` 启动。`rustfs-init` 随后创建开发桶 `yumme-source` 与集成测试桶 `yumme-test` 并退出。Compose 项目名为 `yumme`，冒烟脚本默认使用 `yumme-postgres-1` 容器。切换本地 Compose 项目时，先停止占用端口的旧 PostgreSQL、Redis 和 RustFS 容器（RustFS 占用 9000 与 9001）。
- 本机开发一键启动：`make dev`（脚本 `scripts/dev.sh`）补启动缺失的 compose 容器，首次运行生成密钥并写入 `var/dev/config.yaml`，在专用库 `yumme_dev` 里迁移并创建管理员 `admin`，再前台启动控制面。迁移基线变化时自动丢弃并重建专用库，`scripts/dev.sh reset` 手动重置。脚本不碰默认库 `demo`，也不重建已有容器（compose 的 postgres 没有命名卷，重建会丢数据）。它只服务本机开发，生产部署按下文「控制面安装与启动」。
- 运行 `yumme-server migrate --database-url …` 通过 Goose 初始化空库。迁移入口使用 PostgreSQL 会话锁，禁止 AutoMigrate。

## 2. 控制面安装与启动

配置文件（可选）：`--config /etc/yumme/config.yaml` 承载全部启动参数（数据库、Redis、监听、密钥、
worker TLS、可观测性），键名与命令行 flag 一致，完整示例见仓库 `config.example.yaml`。
读取优先级：显式命令行参数 > 配置文件 > 环境变量 > 内置默认值；未指定 `--config` 时依次查找
`./config.yaml` 与 `/etc/yumme/config.yaml`。含密钥的文件权限设为 0600；改配置文件需重启进程生效。

1. 准备 PostgreSQL、Redis（会话、频控与 OAuth/OIDC 短时效状态）与 S3 兼容对象存储（保存源码归档，见下文「对象存储」）；可选部署 VictoriaLogs / VictoriaMetrics 承载日志与指标（参数见下表）。
2. `yumme-server migrate --database-url "postgres://user:pass@host:5432/db?sslmode=disable"`。
3. 初始化首位全局管理员（无匿名初始化接口）：
   `yumme-server admin init --database-url … --username <管理员> --password-stdin`
4. 首次安装时用 `openssl rand -base64 32` 生成实例主密钥，通过 Secret 或 `MASTER_KEY` 注入所有副本。主密钥应与数据库分开保管并成套恢复，重启、扩容和升级时使用原值。
   已有部署切换时，保留原 `master-key`，删除原先独立的会话、CSRF 和 OAuth 密钥参数。删除原 OAuth 开关、离线天数与 OIDC 引导参数。新库默认启用 OAuth，要求关闭的实例应在开放外部访问前由本地全局管理员关闭。所有副本应同时切换，避免混用两套签名密钥。无需为密钥合并重加密数据库。
5. 在对象存储里创建桶，并签发只限该桶的访问密钥。控制面启动时会写入、读回并删除一个探针对象，桶不存在或凭据无权限时拒绝启动。
6. 启动：`yumme-server serve`。控制面启动时自动幂等播种内置应用模板目录（`catalog_templates`，按 slug `ON CONFLICT DO NOTHING`：不覆盖运营者已做的编辑、停用与重置）。关键参数（均有同名环境变量，密钥推荐走环境变量）：

| 参数 | 说明 |
|---|---|
| `--database-url` | PostgreSQL 连接地址 |
| `--redis-addr` | Redis 地址或 redis(s) URL；承载会话与跨副本协调（见 [控制面多副本部署](#控制面多副本部署ha)） |
| `--public-addr` | HTTP 监听地址（默认 127.0.0.1:8080） |
| `--admin-addr` | 管理监听：/healthz（存活）、/readyz（就绪）与 /metrics（默认 127.0.0.1:8082，只绑回环，公网不可达，不进反向代理） |
| `--public-base-url` | 明确的公开站点根 URL，不从请求头推断 |
| `--master-key` | 32 字节随机主密钥，使用 Base64 编码。主密钥 丢失则已加密的源码授权令牌、仓库凭据、构建密钥、所有工作空间的数据密钥与实例数据密钥（含账号联系方式等可搜索字段）不可解密，当前不支持轮换，必须随数据库一同备份 |
| `--object-store-endpoint` / `--object-store-bucket` | 对象存储 API 根地址与桶（必填）；端点必须 HTTPS，桶必须预先创建 |
| `--object-store-access-key` / `--object-store-secret-key` | 对象存储访问密钥（必填，推荐用环境变量 `OBJECT_STORE_ACCESS_KEY`、`OBJECT_STORE_SECRET_KEY`） |
| `--object-store-region` | 签名区域，默认 `us-east-1`；RustFS 不校验 |
| `--worker-ca-cert` / `--worker-ca-key` | worker 登记签发 CA；留空禁用登记与 worker 网关 |
| `--worker-cert` / `--worker-key` / `--worker-addr` | worker mTLS 监听的服务端证书与地址（默认 127.0.0.1:8443）；证书文件更新后 30 秒内热加载，无需重启 |
| `--allow-local-http` | 仅开发：允许回环 HTTP（控制台与对象存储端点都适用）；生产必须 HTTPS |
| `--victoria-logs-url` | VictoriaLogs HTTP 根地址；构建日志与 worker 部署事件写入外部存储（应用运行容器日志按需直连 K8s `pods/log` 实时读取，不写入 VictoriaLogs），保留边界由其保留策略管理。留空时构建日志与事件使用进程内内存存储（重启即失） |
| `--victoria-metrics-url` | VictoriaMetrics HTTP 根地址；运行时指标写入外部存储。留空时使用进程内内存存储（重启即失） |
| `--victoria-token` | VictoriaLogs/VictoriaMetrics 可选共享 Bearer 令牌（推荐用环境变量 `VICTORIA_TOKEN`） |
| `--disable-system-status` | 可选关闭「全局管理 → 系统状态」预设只读观测、组件日志入口与平台一键自升级（适用于控制面与客户集群分离的托管控制面形态；开源自部署默认开启） |
| `--upgrade-image-prefix` | 平台一键自升级的镜像仓库前缀（留空为默认 `ghcr.io/yumme-dev`）；自升级镜像仅从该前缀拼接，杜绝任意镜像注入，见 [§6 升级与备份](#6-升级与备份) |
| `--disable-upgrade-check` | 关闭平台新版本在线检查（离线部署适用）；不影响手动输入目标版本触发的自升级 |

全局管理员在「全局管理 → 运行时设置」修改 OAuth 与 OIDC 共用开关、离线授权上限和审计保留天数。保存后所有副本在下一次相关操作时使用新值，无需重启。关闭前确认本地管理员能登录，切换后可用本地账号验证登录并检查 OAuth 发现端点是否返回 404。重新开启前可撤销不再需要的授权。

产品冒烟：`make smoke`（临时库自动清理，验证迁移→管理员→启动→登录→建空间→OAuth 元数据）。

### 控制面多副本部署（HA）

`yumme-server` 无状态，支持 `replicas >= 2` 多副本部署以消除控制面单点。所有副本共用同一 PostgreSQL、Redis 与对象存储，跨副本协调全部走 Redis，控制台会话不需要粘滞路由：任一副本都能服务 Web、API、CLI 与远程 MCP。

- **副本间协调**：授权请求在普通数据库事务内经 `Refresh` 实时读取最新权限事实（无全局咨询锁，跨空间并发互不阻塞，撤销提交后对后续事务即时生效）；11 个单例后台循环（通知分发、构建对账、产物验证、自动发布、观察收敛、源码清理、镜像产物回收、备份调度、备份对账、OAuth 清理、瞬态清理）经 Redis 租约（`yumme:lease:<scope>`）保证每轮至多一个副本执行，副本优雅停机立即释放租约交还存活副本；Redis 短暂不可用时循环整轮跳过（fail-closed），不会多副本重复执行外部清理或对账。
- **探针与排空**：管理监听 `/healthz` 是轻量存活探针（恒 200，不探依赖），`/readyz` 是就绪探针（先查排空标记，再在 2 秒预算内 ping PostgreSQL 与 Redis，排空或依赖失败返回 503）。副本收到退出信号先置 `/readyz` 为 503 再排空，进行中的请求处理完后退出，k8s Service 与负载均衡按 `/readyz` 摘除流量；健康检查应指向管理监听，不进反向代理。
- **扩缩容**：All-in-One 安装编辑 `profiles/2c4g.env` / `profiles/standard.env` 中的 `SERVER_REPLICAS`（默认 `1`，HA 设 `2+`）后执行安装，或对已装实例直接 `kubectl -n yumme-system scale deployment/yumme-server --replicas=<N>`；清单内置按主机名的软反亲和，多副本尽量分散到不同节点（单节点多副本仍可运行），生产 HA 建议至少 2 个节点。worker 网关跨副本中继、Git Webhook 频控（30 次/分钟/(IP, token)）与发布退避在多副本下自动经共享 Redis 键生效，无需额外配置。

### worker 证书热更新与 CA 滚动轮换

- **worker 监听服务端证书热更新**：`--worker-cert` / `--worker-key` 指向的文件内容变化（修改时间或大小）后，进程在 30 秒窗口内自动重新加载并在下一次 TLS 握手生效，mTLS 监听不重启、worker 长连接不断开；文件读取失败或内容损坏时继续使用最后一份可用证书并等待下一窗口重试。All-in-One 部署对应 Secret `yumme-worker-tls`，更新 Secret 后待 kubelet 同步挂载文件即可。
- **worker CA 滚动轮换（零停机）**：`--worker-ca-cert` 接受 1–8 张 CA 证书组成的 PEM bundle：第 1 张是当前签发 CA（须与 `--worker-ca-key` 配对，且有效期覆盖一个完整 worker 证书寿命），其余为仍在有效期内的历史验证 CA（控制面 mTLS 校验与下发给 worker 信任的证书池都包含整份 bundle）。轮换步骤：① 签发新 CA，把「新 CA 证书在前、旧 CA 证书在后」写入 bundle 文件，`--worker-ca-key` 指向新 CA 私钥；② 逐副本滚动重启控制面（CA 属启动配置）；重启后新签发的 worker 证书由新 CA 签发，新旧 CA 同时受信任，旧 CA 签发的存量证书在到期或完成轮换前持续可用。All-in-One 部署 bundle 存于 Secret `yumme-ca-bundle`。

### 对象存储

控制面把源码归档（用户上传的 tar.gz，单个不超过 256 MiB）保存在内置 S3 兼容对象存储，数据库备份可选择内置或外部存储目标，自身不写本地磁盘。对象存储是必选依赖：启动时写入、读回并删除一个探针对象，桶不存在、凭据无权限、证书不受信任或端点不可达时拒绝启动，错误信息会指出原因。运行期间不可用时：源码上传、完成校验和快照下载返回「源码存储不可用，请重新上传」，构建取源码得到 503（构建失败），过期回收失败后下一轮重试。存储明确拒绝或快速失败时，登录、配置管理和已发布应用不受影响；同时控制面默认提供 25 个数据库连接（`MaxIdleConns=10`，可通过 `YUMME_DB_MAX_OPEN_CONNS` 在 `5..200` 之间覆盖），并对事务内对象打开头响应与过期删除实施 10 秒超时及 4 路打开并发上限保护（打开后流式读取体不受该 10 秒超时限制），防止慢速对象存储长期占满连接池。启动检查失败会拒绝启动，所以存储故障期间重启控制面会导致整站不可用，运行期间的降级不适用于重启。

适配层使用路径风格寻址，任何兼容服务都可以使用，默认选择的是 RustFS 1.0.0（Apache-2.0）。已验证的范围是适配层契约与启动检查，见 [技术文档](technical.md#源码归档存储)。部署要点：

1. 镜像固定版本（如 `rustfs/rustfs:1.0.0`），不要用 `latest`。
2. 必须显式设置管理员凭据 `RUSTFS_ACCESS_KEY` 与 `RUSTFS_SECRET_KEY`，或用 `RUSTFS_ACCESS_KEY_FILE`、`RUSTFS_SECRET_KEY_FILE` 读取 Secret 挂载的文件。不设置时 RustFS 使用默认的 `rustfsadmin` / `rustfsadmin`。管理员凭据只用于建桶和签发应用凭据，不交给控制面。
3. 数据目录 `/data` 必须是持久卷。镜像以 uid 10001 运行：命名卷无需处理，绑定宿主目录要先 `chown 10001`。
4. S3 端口 9000 只允许控制面访问。控制台端口 9001 带管理权限，不对公网开放。
5. 端点必须是 HTTPS。在 RustFS 上设置 `RUSTFS_TLS_PATH`，指向含 `rustfs_cert.pem` 与 `rustfs_key.pem` 的目录；或放在终止 TLS 的反向代理之后。证书由私有 CA 签发时，在控制面进程的环境里设置 `SSL_CERT_FILE` 指向该 CA 的 PEM 文件。控制面不提供关闭证书校验的开关，`--allow-local-http` 只放行回环地址。
6. 用管理员凭据创建桶（如 `yumme-source`），再创建只限该桶的应用凭据。控制面不建桶，也不需要建桶权限。

应用凭据的策略如下。已用只含这些动作的用户在 RustFS 1.0.0 上跑通全部适配层契约测试（分片上传、服务端复制和列表），该用户访问其他桶和建桶都被拒绝：

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": ["s3:ListBucket"], "Resource": ["arn:aws:s3:::yumme-source"]},
    {"Effect": "Allow", "Action": ["s3:GetObject", "s3:PutObject", "s3:DeleteObject", "s3:AbortMultipartUpload"], "Resource": ["arn:aws:s3:::yumme-source/*"]}
  ]
}
```

策略与用户可在 RustFS 控制台的 Identity、`rc admin` 或管理 API 中创建，见 [RustFS 用户与策略](https://docs.rustfs.com/en/security-compliance/iam/policies)。

控制面在分片上传中途崩溃时，已写入的分片留在存储里，既不可见也不会被控制面回收。用管理员凭据在桶上配置生命周期规则 `AbortIncompleteMultipartUpload`，建议 1 天。RustFS 1.0.0 接受并回读该规则，到期后的实际清理未验证。

### 身份接入

- 网页默认使用本地账号密码。OIDC 身份源在运行期由全局管理员在「全局管理」增删改（多身份源，免重启即时生效）：在身份提供方注册回调地址 `https://<控制台域名>/auth/oidc/callback`，按身份源开启首次登录自动建号（JIT）或为已有账号绑定返回的 `sub`。身份源只由数据库管理。绑定以 issuer 和 `sub` 为键，邮箱变化不影响绑定；账号创建与空间成员资格仍由 Yumme 管理。
- CLI 可在「个人账户 → 令牌与授权」创建个人访问令牌（PAT，选择名称、访问权限与有效期，默认「只读」，构建/部署/改配置需选「读写」；实际权限与当前账户角色取交集）。使用 `yumme auth token --server <控制台地址> --token-stdin` 交互保存（粘贴 `ym_pat_...` 原文，**不要加 `Bearer`**），或在 CI 中通过 `YUMME_SERVER` 与 `YUMME_TOKEN` 环境变量传入。启用 OAuth 后也可执行 `yumme auth login --server <控制台地址>`，在浏览器授权页选择「只读 / 读写」与离线有效期并确认授权。在同一页面可查看和撤销各次登录授权。
- 在本地项目目录执行 `yumme use <空间名>/<应用名>`。可用 `yumme env list` 查看实例已配置的全部部署环境。确认运行配置后，`yumme deploy --dry-run` 预览文件与目标，`yumme deploy` 上传、构建、部署并等待结果；`deploy`、`runtime-config`、`status`、`logs`、`metrics` 均支持 `--env <环境ID或标识>` 指定目标环境（留空使用默认环境，涵盖 `deploy create/rollback/restart/stop/start/preview/list/status`）。`--build-only` 停在构建阶段，`--no-wait` 返回构建 ID。两者可组合，异步且只构建。未加 `--build-only` 的异步发布由控制面在构建成功后受理，配置或运行版本在此期间发生变化时会拒绝覆盖。用 `--timeout` 调整本地等待时限。若镜像已由外部 CI（如 GitHub Actions）构建并推送至 GHCR 等镜像仓库，可直接执行 `yumme deploy --image <镜像引用> [--registry <id>] [--env <环境>]`（通过 `YUMME_SERVER` / `YUMME_TOKEN` / `YUMME_WORKSPACE` / `YUMME_APPLICATION` 环境变量即可运行，无需本地目录绑定），完整模板与 AI Agent 清单见 [GitHub CI/CD 接入指南](github-ci-cd.md)。跨环境零重构建晋级可执行 `yumme promote --from <源环境> --to <目标环境> [--release <发布ID>]`，直接复用源发布已验证的不可变镜像摘要并应用目标环境的已确认运行配置。
- 已关联的目录可用 `yumme status [--env <环境>]` 查看运行状态、`yumme logs [--env <环境>] [--pod <Pod名>] [--container <容器>] [--tail <行数>] [--since <时间>] [--previous] [--follow]` 按需直连集群读取运行中容器日志、`yumme logs --build <构建 ID>` 查询构建日志，`yumme metrics [--env <环境>]` 查询 CPU 与内存采样。远程 MCP 同样提供 `environment_list`、`app_environments_list`、`app_environment_enable`、`deployment_promote`，以及支持可选 `environmentId` 参数的 `runtime_status`、`runtime_logs`（支持 `podName`/`container`/`tailLines`/`sinceSeconds`/`sinceTime`/`previous`，同步返回实时 `pods` 列表）、`runtime_metrics`（支持 `since`/`until`）、运行配置、部署与数据库备份工具。
- 远程 MCP 统一地址为 `https://<控制台域名>/mcp`，可从「个人账户 → 令牌与授权 → 接入指南」复制。同时支持 OAuth 浏览器登录与 PAT Bearer（即使未启用 OAuth，仍可用 PAT 接入）：在 JSON `headers` 或原始 HTTP 请求头中填写 `Authorization: Bearer <个人访问令牌>`（注意 `Bearer` 后有空格）；若客户端表单有独立的「Bearer Token」输入框则只粘贴 `ym_pat_...` 原文。HTTP API（`<控制台地址>/api/...`）同样接受 `Authorization: Bearer <个人访问令牌>`。两者默认「只读」，需写操作请使用「读写」凭证，实际权限实时等同于账户角色与凭证权限的交集（不含改密码与个人凭证管理）。MCP 可通过 `source_upload_files` 直接提交小规模源码文件（最多 200 个文件、总计 2 MiB），或通过 `source_upload_create` + `HTTP PUT` + `source_upload_complete` 上传大归档，也可使用 CLI 上传的已有快照，并按模块操作工作空间、应用、配置、构建、发布观测及平台管理。
- OAuth 端点包括 `/.well-known/oauth-authorization-server`、`/oauth/authorize`、`/oauth/token` 和 `/oauth/revoke`，支持的 scope 为 `access` 与 `offline_access`，规范资源为 `<base>/api` 与 `<base>/mcp`。远程 MCP 发布 `/.well-known/oauth-protected-resource/mcp`，支持受管客户端与 CIMD。依赖匿名动态注册的客户端需要预先确认兼容性。真实外部身份提供方与目标 MCP 客户端的兼容性仍需逐一验收。

## 3. worker 登记与运行

1. 控制面启用 worker CA（见上）。
2. 全局管理员登记集群并签发一次性注册令牌（「全局管理 → 集群管理」或 `InventoryService.CreateCluster` + `EnrollmentService.CreateClusterRegistration`；All-in-One 一键安装由 `yumme-server admin bootstrap-cluster --cluster-name <名称>` 幂等完成默认集群登记与首个 worker 注册）。
3. worker 机上：`yumme-worker register --server https://控制面:8443 --token <一次性码> --state-dir /var/lib/yumme-worker --server-ca-file <控制面CA>`。状态目录 0700（私钥/证书/CA/身份），注册码一次性、不可重放。
4. 能力就绪：worker 经 mTLS 认证后自探测集群节点身份（如 `kube-system` 命名空间 UID）、OS、架构与构建/运行/入口/指标能力，直接上报到集群记录并附原因说明；控制面直接信任上报内容并据此展示与调度，无线下资格审批环节。
5. `yumme-worker run` 统一以**集群级模式**运行：
   - 一个 k3s 集群只需运行 1 个无状态 `yumme-worker`（推荐容器化部署在 `yumme-system`），以 `kube-system` 命名空间 UID 作为集群身份。容器内留空 `--kube-apiserver`/`--kube-ca-file`/`--kube-token-file` 时自动读取标准 In-Cluster ServiceAccount 凭据（仍经 HTTPS/CA 校验，绝不读 kubeconfig），应用负载交由 `kube-scheduler` 在全集群节点间自动调度，并按 `nodes:list` 并发抓取全部就绪节点的 Kubelet `/metrics/resource`（kubelet 凭据取自 ServiceAccount 令牌文件，60 秒缓存内复用，收到 401 立即重读——projected SA 令牌轮换无需重启 worker；每节点 10 秒超时）；支持 `--register-token-file` 自动引导首次登记、`--state-secret <ns>/<name>` 将 mTLS 证书持久化至 Kubernetes Secret 实现 0 PVC 无状态运行，以及 `--journal-dir` 指定事件 journal 目录（默认 `state-dir/journal`）。构建执行统一经 `buildctl` 调用集群内无状态 rootless `yumme-buildkit` DaemonSet（`--buildkit-addr tcp://yumme-buildkit:1234`，亦支持本地 `unix://...` 守护进程）；旧版单节点与 Pod 嵌套构建模式均已移除。
   - **构建角色与并发槽位**：`--build-only` 使 worker 只上报构建能力（运行 / 入口 / 指标子系统全部关闭），用于在集群内追加专职构建的 worker；`--build-concurrency=<N>` 指定并发构建槽位上限（`0` = 自动：多节点按 BuildKit DaemonSet 池容量推导，单端点按本节点 Allocatable 资源推导——共享节点预留 2 GiB、上限 8，专用构建节点预留 1 GiB、上限 16，每槽位按 2 vCPU + 2 GiB 估算；手动上限 32）。`AUTO` 模式下推导容量随心跳回报（`reported_build_capacity`）实时同步到集群记录。
6. 证书轮换：7 天轮换窗（`/worker/rotate` 自动）；轮换与撤销不影响在途构建下载（节点粒度信任），节点全部证书撤销才阻断。

「全局管理 → 集群管理 → 集群机器」的集群机器清单读取活跃集群 worker 的最新心跳。worker 服务账号需要 Kubernetes `nodes:list`，默认权限清单见 [RBAC 配置](../deploy/all-in-one/manifests/00-namespace-rbac.yaml)。单次最多 256 台，超过上限时标明截断。worker 离线、上报过期或权限不足时，页面显示原因；调度封锁一列反映节点的 `spec.unschedulable`。全局管理员可在同一页面按机器配置构建角色（`NONE` / `SHARED` / `DEDICATED`）与构建并发（`AUTO` / `MANUAL` 1–32）：请求经 `InventoryService.ConfigureClusterMachineBuild` 由活跃 worker 的 mTLS 流转发执行，worker 侧 `nodes:patch` 严格限定只触碰 `yumme.dev/build-node` 标签、`yumme.dev/build-only` 污点与 `yumme.dev/build-concurrency` 注解（不改动节点的其他字段），操作记入 `instance.machine.build_config` 审计；角色为 `NONE` 的机器有效构建并发为 0，仅承担应用运行负载。同一页面还提供构建缓存清理：可对单台 BuildKit 就绪机器或全部就绪构建节点执行 `buildctl prune`（可选 `--all` 彻底清理未使用缓存层），请求同样经活跃 worker 的 mTLS 流转发，worker 对各就绪 BuildKit 后端并发清理并回传逐节点释放字节数，操作记入 `instance.buildkit.prune` 审计。

v0.2.0 起的 worker 能力边界：容器化 worker 镜像（[worker Dockerfile](../deploy/worker.Dockerfile)）已内置 `git`，用于集群内 Git 源码拉取构建；全容器化 All-in-One 清单（[00-namespace-rbac.yaml](../deploy/all-in-one/manifests/00-namespace-rbac.yaml)）中的 `yumme-cluster-worker` ClusterRole 新增 `pods/exec`（`create`、`get`），仅供容器 Web 终端使用——运行时由 worker 侧 `kubeexec` 严格限定为自有 `<环境标识>-<空间名>`（默认 `prod-<空间名>`）命名空间内、携带完整 `yumme.dev/*` 归属标签的应用 Pod，`yumme-system` 与 `kube-system` 显式拒绝，仍不授予 `nodes/proxy`、`pods/attach` 或 `delete namespaces`。

使用 VS Code 调试时，`Go: Control` 读取常规启动配置，`Go: Worker` 按 [启动配置](../.vscode/launch.json) 将本机环境中的执行参数传入 `yumme-worker run`。

## 4. 反向代理与 HTTPS（生产必须）

- 公网入口必须由可信反向代理以 HTTPS 终止，并把全部路径（包括 `/auth/`、`/api/`、`/transfer/`、`/oauth/`、`/mcp/`、`/.well-known/`、`/webhooks/git/`、`/ws/`）转发到 `--public-addr` 且保留原始 Host 头（传输与会话校验 Host 必须等于 `--public-base-url` host，防 DNS 重绑定）；`/transfer/` 的大文件上传需放宽反代的 body 上限（源码上限见运行配置）。管理监听 `--admin-addr`（/healthz、/metrics）不进反向代理，Prometheus 抓取走管理网络或带访问控制的内部通道。
- **Webhook 与 WebSocket 透传（v0.2.0）**：Git Webhook（`/webhooks/git/:token`）与容器终端 WebSocket（`/ws/workspaces/:workspaceId/apps/:appId/terminal`）也走公网入口。反向代理必须支持 `Upgrade: websocket` / `Connection: Upgrade` 透传：Traefik 开箱即用；Nginx 需在对应 location 设置 `proxy_http_version 1.1`、`proxy_set_header Upgrade $http_upgrade`、`proxy_set_header Connection "upgrade"` 并放宽读写超时。终端的同源校验要求实际访问域名与 `--public-base-url` 一致，反代不得改写 Host。
- 反向代理须设置 `X-Forwarded-For`，并用 `--trusted-proxy-cidrs`（配置文件键同名）把代理地址声明为可信：命中时登录与匿名端点频控按转发链右起第一个不可信地址计数。代理必须把对端地址追加到已有转发链（nginx 的 `$proxy_add_x_forwarded_for`；HAProxy `option forwardfor` 追加的独立头行会被合并成一条链处理），不能原样透传客户端自带的头。网段只列代理自身的地址，不要写客户端所在的网段，前缀长度 0 会被拒绝；还要用网络策略或安全组限制只有代理能访问 `--public-addr`，否则同网段的其他主机可以自带转发头。未配置时按直连对端地址计数：代理后全部请求共享同一计数器，登录成败、账号激活、密码重置共用一个计数，`/oauth/authorize` 单独计数，各自在 15 分钟内第 21 次起被拒。代理未携带转发头或链路畸形时回退对端地址计数。解析结果只用于频控，不参与身份与授权判断。
- 应用 HTTPS：支持两种模式——① 在安装时传入 `--acme-email` 启用 Traefik Let's Encrypt ACME（worker 透传 `--ingress-cert-resolver=letsencrypt`），未绑定静态 Secret 的应用域名自动签发公网证书；② 管理员预置 TLS Secret 并通过 `SetDomainTLSSecret` 绑定到域名声明（优先级高于自动 ACME），发布领取时全部域名绑定同一非空 Secret 才下发静态 `spec.tls`，否则失败关闭。
- 本地开发可用 `--allow-local-http`。

## 5. 运行配置与数据保留

- 登录与匿名端点频控：20 次/15 分钟/账号与来源 IP（Redis `yumme:login:*`；`yumme:endpoint:*` 限 `/oauth/authorize`）。来源地址按可信代理配置解析（见 §4），未配置时按直连对端计数。自动化测试连续全量运行前需清理这两个前缀键或等待窗口。
- OAuth 客户端收敛：CIMD 未验证发布者客户端追加资源前校验为实例规范资源（`/api` 或 `/mcp`），单客户端资源数组上限 100；从未建立授权的激活客户端保留 24 小时，由控制面后台清理循环随过期授权请求一并删除。被停用或有授权记录（含已撤销）的客户端保留——停用是管理员意志，删除会被 CIMD 再登记复活。
- 源码保留：快照与上传各自有到期时间；控制面后台循环每 10 分钟清理过期上传与无引用快照；被构建引用的快照仅删除对象、保留墓碑行；在途构建引用的对象绝不删除。收包临时对象（`source/part/` 前缀）超过 1 小时仍在，视为进程崩溃遗留并回收。数据库是源码清单的事实源：对象丢失后，对应快照读取返回「源码存储不可用，请重新上传」。
- 审计事件定期清理：保留窗口读取实例设置（`audit.retention_days`，默认 90 天，可配 1–36500）；控制面后台循环按 1,000 行有界批次删除过期事件，单批不满即停，不与业务写事务争撞长锁。
- 构建日志与部署事件存储在 VictoriaLogs，指标采样存储在 VictoriaMetrics；保留边界由两者在客户集群侧的保留策略管理，控制面经 worker mTLS 隧道代理查询。未配置 `--victoria-logs-url` / `--victoria-metrics-url` 时使用进程内内存存储（重启即失），生产实例应配置外部观测后端。应用运行容器日志改为由 worker 按需直连集群 Kubernetes `pods/log` 实时读取（单次上限 256 KiB、超时 15 秒），不写入 VictoriaLogs 或控制面内存；历史留存边界由节点 kubelet 日志轮转策略管理，已停止应用无运行中容器。
- 空间管理员可在「应用 → 已归档应用」发起删除。平台等待正在执行的构建结束，再由 worker 清理集群资源。若仍有持久卷，需输入应用名单独确认。删除 PVC 前按存储回收策略核对备份和底层数据影响。清理需要更新后的 worker 和对应 RBAC，worker 离线或版本未更新时任务等待。完成后释放名称，原应用 ID 与审计、历史数据的关联继续保留。

## 6. 升级与备份

- **控制台一键自升级（推荐用于 `yumme-server` / `yumme-worker` 的小版本升级）**：全局管理员可在「全局管理 → 系统状态」的「平台版本与升级」横幅在线检查新版本（结果缓存 10 分钟，可强制刷新）并一键自升级，安全顺序与实现边界见 [技术文档](technical.md#平台版本检查与一键自升级)：worker 先以新镜像运行一次性数据库迁移 Job（失败或超时自动中止，任何 Deployment 都不会被触碰，现网服务不受影响），再滚动更新 `yumme-server`（`/readyz` 探针保障零停机）与 `yumme-worker`；目标版本仅接受 `vX.Y.Z` 与 `vX.Y.Z-rc.N`，镜像仅从 `--upgrade-image-prefix`（默认 `ghcr.io/yumme-dev`）拼接，升级复用 worker 既有 `deployments: update` 与 `jobs: create/get` RBAC（零新增权限），动作记入 `instance.platform.upgrade` 审计。离线环境用 `--disable-upgrade-check` 关闭在线检查（手动升级不受影响）；托管控制面（`--disable-system-status`）不提供该入口。自升级只更新 `yumme-server` 与 `yumme-worker` 两个 Deployment；k3s 本体与其余清单组件（PostgreSQL、Redis、RustFS、内置仓库、BuildKit、Traefik）仍按重跑安装脚本 / 清单包的路径升级，两种方式可并存。
- 切换到当前数据库基线时，按下文 [空库重建](#空库重建) 流程更新。开发期数据库结构变化直接合入空库基线 [01_init.sql](../migrations/01_init.sql)（版本 `1`），升级到含基线变更的版本需重建到全新实例；基线冻结后的增量迁移另行按发版版本提供。控制面和 worker 使用同一 Git 版本。
- worker 为无状态进程：Pod 或宿主重启后事件序号与控制面不一致时，控制面在序号冲突回执中携带期望序号（`WorkerRejection.expected_next_seq`），worker journal 自动播种并重同步 `deployment` 通道（运行容器日志已改为按需直连 `pods/log`，详见 [技术文档](technical.md#5-运行观测与平台可观测性)）；升级后 worker 重启不再产生 `SEQUENCE_CONFLICT` 日志噪音。
- **BuildKit 双 DaemonSet 升级说明**：从旧版本（单 `yumme-buildkit` DaemonSet）升级时，重跑安装脚本或重新 apply 新版清单包即可更新为 shared / dedicated 双 DaemonSet（同名 Service、NetworkPolicy 与 ConfigMap 不变，构建流量无感知）；不使用专用构建节点的集群无需其他操作，已打 `yumme.dev/build-only` 标签与污点的专用节点会在清单更新后自动运行 dedicated 层 Pod。
- 控制面停机排空：`yumme-server` 收到退出信号后先把 `/readyz` 置为 503（负载均衡停止路由新流量），再终结全部容器终端会话（CLOSE 帧经存活的 worker mTLS 流送达），随后关闭 worker 网关并等待流收尾，最后并发 Shutdown 公共、worker 与管理三个 HTTP 监听；进行中的请求先处理完再退出，退出收尾停止后台循环并释放 Redis 租约，把单例循环立即交还存活副本。
- 备份必须成套：PostgreSQL + master-key。缺任何一个，源码授权/仓库凭据恢复即不完整。对象存储里的源码归档只是上传到构建完成、快照到期之间的缓冲，用户本地仍有源码；建议随数据库同一恢复点备份该桶，但不备份也不阻碍恢复，丢失的快照需要重新上传，已发布的应用不受影响。
- **应用数据库备份（数据库模板应用）**：PostgreSQL / Redis / MySQL 模板应用的定时备份与手动备份负载保存在所选存储目标中（内置目标使用控制面配置的对象存储桶），对象键为 `backups/<空间ID>/<应用ID>/<备份ID>.<扩展名>`，不引入任何额外持久卷；worker 与备份任务容器只持控制面签名的短期传输令牌，不接触对象存储凭据。`BACKUP` Job 以并列主容器运行 `dump` 与 `transfer`（经共享 `emptyDir` 标记文件协同），确保 Pod 立即进入 `Phase: Running`，避免 k3s `kube-router` 等 CNI NetworkPolicy 在 Init 阶段将 Pod IP 排除在同命名空间 `podSelector` 之外；`RESTORE` 保持 `InitContainer` 边下载边校验 SHA-256 失败关闭。实例级恢复应将 PostgreSQL 与所有选用的备份存储目标纳入同一恢复点；丢失数据库记录或对应目标对象会影响备份恢复。用户在「应用 → 备份与恢复」发起的一键恢复会用所选备份**覆盖**对应环境 `default` 默认部署的应用数据库现有数据（附加部署不在备份恢复范围内），受理时必须输入准确的应用名称确认（详见 [产品文档](product.md#数据库定时备份与一键恢复)）。
- 会话存于 Redis，可整库丢失重建（用户重新登录）；首次切换到派生密钥时，旧会话、CSRF Cookie 和 OAuth 令牌失效。客户端需重新登录或授权。

备份恢复应覆盖三个位置：

| 位置 | 数据与恢复顺序 |
| --- | --- |
| 控制面 | 暂停写入后成套备份 PostgreSQL 与启动配置，建议同时备份对象存储的源码桶。先恢复数据库和源码桶，再恢复密钥并启动同版本控制面。保留 master-key 以解密历史配置、构建密钥、仓库凭据及各空间的数据密钥。构建日志、部署事件与指标存于 VictoriaLogs / VictoriaMetrics，随其自身存储的备份与保留策略管理（内存形态下随重建丢失）；运行容器日志按需直连集群 `pods/log` 读取，不占用控制面存储。 |
| worker | 保留 CA 私钥和证书、服务端 TLS 证书，以及 worker 的状态目录和 journal。恢复到同一受管集群时核对节点身份和证书状态。 |
| 应用运行集群 | 单独备份 k3s 状态、入口证书、镜像仓库的必要历史镜像和应用卷数据。需要应用一致性的卷应先暂停写入，按对应 StorageClass 或存储提供方流程恢复。 |

恢复演练建议使用隔离实例和测试域名，检查工作空间与权限、源码下载、配置解密、日志、worker 重连，以及带卷应用的历史数据。

### 空库重建

[基线 01](../migrations/01_init.sql)（当前开发期合并后的 43 表空库基线，版本号 1；正式发版冻结后通过增量迁移演进）面向空库。同名表冲突会使基线事务回滚。

1. 在旧实例仍运行时，按原流程处理需要清理的工作负载、域名和卷。完成后停止旧控制面和 worker。新实例的数字 ID 会从各表的序列起点开始分配。
2. 为新版准备空 PostgreSQL 库、独立 Redis 实例或逻辑库、新的对象存储桶和 worker 状态目录。执行 `yumme-server migrate`，初始化管理员并启动新版。
3. 重新登记 worker、配置输出仓库与默认部署环境（`/platform/environments`），再创建工作空间与应用，重新上传源码、构建和发布。

## 7. 部署注意事项与当前限制

### 7.1 生产部署要点

- **反代终止 TLS**：公网入口由可信反向代理终止 HTTPS 时，控制面必须启用 `--behind-tls-proxy`（豁免 gorilla/csrf 的直连 TLS 检查；Cookie `Secure`、Host 与 Origin 校验不变），否则 Cookie 会话写请求会被拒绝（403）。
- **输出仓库校验**：输出仓库凭据必须先经全局管理员执行 `VerifyRegistry`（真实网络/认证探测，可选读取引用）通过后方可用于构建与部署；凭据更新会重置校验状态，需重新验证。
- **构建执行形态**：All-in-One 全容器化部署默认以 shared / dedicated 双 DaemonSet 形态运行无状态 rootless `yumme-buildkit`（清单 [50-buildkit.yaml](../deploy/all-in-one/manifests/50-buildkit.yaml)，两层共用同名 Service，各 Pod `tcp://<pod-ip>:1234`，worker 按「上次节点优先 → 应用一致性哈希 → 溢出最空闲节点」粘性调度；无可达 Pod 时回退 `tcp://yumme-buildkit:1234`）：shared 层运行在普通构建节点（`yumme.dev/build-node=true` 且不带 `build-only` 标签，affinity 排除 + 不容忍污点，绝不落专用构建机）并沿用档位资源配额；dedicated 层运行在 `yumme.dev/build-only=true` 标签 + `yumme.dev/build-only=true:NoSchedule` 污点的专用构建节点，不设 CPU/内存 limits，缓存预算由 `BUILDKIT_DEDICATED_CACHE_SIZE_LIMIT`（默认 `40Gi`）控制；两层的 `render-config` initContainer 按宿主机规格自适应改写 `max-parallelism` 与 `gckeepstorage`（详见 [§0 多节点构建扩容与并发控制](#0-部署拓扑与一键安装一眼看懂)）。并发构建按尝试隔离目录互不干扰；若改用宿主机 rootless BuildKit 守护（`--buildkit-addr unix://...` + `--buildctl-path`），宿主机需配置 `uidmap` 与 `kernel.apparmor_restrict_unprivileged_userns=0`，并为守护的 `buildkitd.toml` 单独配置镜像加速；使用 Railpack 时，worker 执行用户需对 `--railpack-path` 二进制具备 `0755` 权限，离线或访问 GitHub 受限环境可预置 `mise` 并通过 `--railpack-frontend-image` 固定前端镜像 digest。集群清单内置 `yumme-buildkit-ingress` NetworkPolicy：TCP/1234 仅允许 `yumme-system` 内 `yumme-worker` 的 Pod 访问，构建后端不对集群外暴露（策略是否生效取决于安装侧 CNI）。
- **非 root 应用镜像**：应用运行容器默认要求 `runAsNonRoot`（固定非 root UID），使用官方镜像时应选择非 root 变体（如 `nginxinc/nginx-unprivileged:alpine`），示例见 [部署示例](../examples/README.md)。
- **混合架构节点（`linux/amd64` + `linux/arm64`）**：集群可混合两种架构的节点，应用 Pod 按 `kubernetes.io/os` / `kubernetes.io/arch` `nodeSelector` 交由 `kube-scheduler` 匹配节点；构建按目标架构严格路由到运行匹配架构 BuildKit 的构建节点，无匹配架构的就绪构建节点时构建快速失败并提示原因。构建产物面向受理时目标集群的架构，部署校验产物平台与运行集群平台一致；直接镜像发布要求镜像与运行节点架构兼容（发布平台冻结为运行节点平台）。
- **k3s 与私有仓库配置**：带端口的私有仓库凭据键使用完整 `host:port`；k3s 的 `certs.d` 目录名须为字面主机名（含端口），`config.yaml` 中避免残留占位 `tls-san`。

### 7.2 当前范围与已知限制

- 当前暂不含：跨集群有状态卷自动迁移、多容器编排、模板应用的公网暴露、Git PR 预览环境、复杂告警/APM/Trace、计费、跨实例自动迁移（单应用多环境与多集群部署及零重构建 Promote 已支持：环境-集群多对多关联，每个环境可关联多个集群并指定默认集群，同一集群可服务多个环境，见 [产品文档](product.md#1-交付方式与首期范围)；单应用多部署实例亦已支持，附加部署绑定环境已关联的其他集群可实现多槽位/灰度发布；控制面本身已支持多副本，见 [控制面多副本部署](#控制面多副本部署ha)；应用运行副本数支持 1～16，挂载持久卷的应用固定 1 副本，见 [技术文档](technical.md#4-运行发布与资源回收)；数据库模板应用的定时备份与一键恢复已支持，见 [产品文档](product.md#数据库定时备份与一键恢复)）。
- 加入脚本 `join.sh` 与一键安装脚本 `install.sh` 均已支持 `linux/amd64` 与 `linux/arm64` 主机（其他架构预检报错退出，`--force` 可跳过检查），`join.sh` 并可通过 `--build-role <none|shared|dedicated>`（默认 `none`）在加入时声明构建角色；控制面 / worker 镜像与应用、构建的平台调度已支持 `linux/amd64` + `linux/arm64`。
- rootless BuildKit 不构成对任意陌生租户代码的强隔离承诺；节点权限最小 RBAC 与 NetworkPolicy 是否生效仍取决于安装侧 CNI 与集群配置。
- 已知权衡：自动化 E2E 连续全量运行前需清理登录/授权频控键或等待频控窗口。测试与自动化验证入口见 [技术文档](technical.md#8-测试与验证入口)。

远程集群可使用 `join-cluster.sh --namespace <命名空间>` 指定 worker、RBAC 和引导 Secret 的命名空间。启用内置仓库时安装脚本为 registry 用途配置集群内域名与节点 IP 的出站例外。
