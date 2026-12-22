# 更新日志

本文件记录 Yumme 平台面向发版的用户可见变更与升级注意事项。

## [Unreleased]

## [v0.2.0] - 2026-12-23

### 新增
- **分层 BuildKit 双 DaemonSet 与节点构建角色一步声明**：`yumme-buildkit` 拆分为共用同名 Service 与 NetworkPolicy 的 shared / dedicated 双 DaemonSet——shared 层运行在普通构建节点（沿用安装档位资源配额与缓存预算），dedicated 层（`yumme-buildkit-dedicated`）仅运行在 `yumme.dev/build-only=true` 标签 + `yumme.dev/build-only=true:NoSchedule` 污点的专用构建机，不设 CPU/内存 limits 吃满整机做并行构建，缓存预算由 `BUILDKIT_DEDICATED_CACHE_SIZE_LIMIT`（默认 `40Gi`）控制；控制台「集群机器」的 `DEDICATED` 构建角色在同一 merge patch 中同步写入标签与污点（`SHARED` / `NONE` 同步清除）；`scripts/join.sh` 新增 `--build-role <none|shared|dedicated>`（默认 `none`）在加入集群时直接声明构建角色，并已支持 `linux/amd64` 与 `linux/arm64` 主机加入（`install.sh` 仍仅认证 amd64）。
- **历史发布配置与镜像产物自动回收**：① 部署 / 回滚收敛后自动清理超出「当前 + 最近 5 个历史发布」的 K8s 发布级 ConfigMap 与 Secret（PVC、工作负载、TLS Secret 与当前/并发发布永不触碰，回滚与发布历史查询不受影响）；② 控制面每小时经 Redis 租约运行 `registry.gc` 后台循环，按引用核验回收未被任何发布引用的镜像产物——被发布引用（含全部可回滚历史）的镜像永久保留，未被引用的已验证产物每应用保留最新 10 个，残留/校验失败与已删除应用的产物即时回收，远端删除后标记 `PRUNED`（`builds.artifact_state` 新增终态），共享 digest 只改行不删远端清单；③ All-in-One 内置仓库新增每日凌晨 3 点 `yumme-registry-gc` CronJob（`concurrencyPolicy: Forbid`）执行 `registry garbage-collect --delete-untagged` 回收 RustFS 桶内无引用镜像层 blob。
- **统一应用模型与三种交付模式（`SOURCE` / `IMAGE` / `TEMPLATE`）**：应用是唯一的一等交付载体，创建应用时在「源码部署（本地上传 / Git Webhook 自动构建）」「镜像直部署（直接指定 OCI/Docker 镜像）」「模板一键部署（内置目录的托管服务与开源应用）」三种模式中选择；工作空间列表提供交付模式筛选，镜像与模板应用隐藏无关的「构建」子视图，应用概览新增「连接与访问信息」卡片（内网地址、端口与连接串汇总，凭据按需解密并记入 `application.connection.reveal` 审计）。
- **内置应用模板目录（9 个模板、4 类）**：数据库（PostgreSQL `18-alpine`、Redis `8-alpine`、MySQL `8.4`）、消息队列（Apache Kafka `3.9.0` KRaft 单节点、Apache Pulsar `4.0.4` Standalone，基于 JVM 建议节点预留至少 1 GiB 可用内存）、对象存储（RustFS，S3 API 9000 + 内网控制台 9001）、开源与可观测应用（Grafana `11.6.0`、VictoriaMetrics `v1.115.0`、VictoriaLogs `v1.20.0`）。模板部署自动生成持久卷、资源默认值、探针与预设变量；敏感变量（数据库密码、管理密码等）部署时以加密随机值生成并密文保存，仅在「连接与访问信息」按需解密。原独立的「一键托管基础数据库」入口由模板一键部署取代。
- **`TCP` 运行类型与 `extra_ports` 附加端口**：`TCP` 应用仅创建集群内网 ClusterIP Service 与 TCP 端口探针，绝不绑定公网域名或 Ingress；`HTTP` 与 `TCP` 应用可声明最多 8 个附加内网端口（同一 Service 上追加 ClusterIP TCP 端口），服务双端口中间件（如 Pulsar 6650+8080、RustFS 9000+9001）。
- **镜像直接部署**：预览与部署可跳过源码上传与构建，直接指定公网或私有 OCI/Docker 镜像引用（如 `nginx:alpine`、`ghcr.io/org/app:v1.2.3`），可选绑定受管仓库凭据拉取私有镜像；发布、回滚、启停与恢复同样适用，控制面无需访问镜像仓库网络。CLI 新增 `yumme deploy --image <ref> [--registry <id>]` 与低阶 `deploy preview/create --image` 支持（CI 环境变量直驱，无需目录绑定），并配套 [GitHub CI/CD 接入指南](docs/github-ci-cd.md) 及仓库 `main` 分支自动推送 GHCR 镜像的 CI 任务。
- **Git 仓库拉取与 Webhook 自动部署**：应用可配置 HTTPS Git 仓库地址、分支与可选加密令牌（`ENC(v1.…)` 密文存储），提供唯一 Webhook URL（`/webhooks/git/:token`）与加密签名密钥，支持 GitHub/Gitea/Forgejo `X-Hub-Signature-256`、通用 `X-Yumme-Signature-256` 与 GitLab `X-Gitlab-Token` 验签；Push 自动构建与手动「从 Git 构建」复用现有 Dockerfile/Railpack + BuildKit 流水线，构建记录保留仓库地址、分支与提交 SHA。
- **并发构建、多节点 BuildKit 池与按机器构建并发配置**：同一应用至多一个运行中构建（PostgreSQL 咨询锁 + 部分唯一索引 `uk_build_attempts_application_occupied` 兜底），提交新构建自动取消同应用排队中的旧构建（`stop_reason = SUPERSEDED`，审计 `build.superseded`），不中断运行中构建且跨应用公平调度（排队原因 `APP_BUSY` 不阻塞其他应用）；构建排队时迟到绑定到有空闲槽位的 worker，`yumme-worker run` 新增 `--build-only`（专职构建）与 `--build-concurrency`（`0` = 按节点资源自动推导，手动上限 32）；`yumme-buildkit` 由单副本升级为 DaemonSet 池（构建节点标签 `yumme.dev/build-node=true`，容忍专用构建污点 `yumme.dev/build-only=true:NoSchedule`，`install.sh` 自动标记首个构建节点），worker 按「上次节点优先 → 应用一致性哈希 → 溢出最空闲节点」做缓存亲和粘性路由，构建按尝试隔离目录互不干扰；执行节点新增并发模式（`AUTO` / `MANUAL`）与心跳自动容量同步，全局管理员可在「全局管理 → 执行节点 → 集群机器」经 `ConfigureClusterMachineBuild`（mTLS 转发为最小 `nodes:patch`，只触碰 `yumme.dev/build-node` 标签、`yumme.dev/build-only` 污点与 `yumme.dev/build-concurrency` 注解，审计 `instance.machine.build_config`）为每台集群机器配置构建角色（`NONE` / `SHARED` / `DEDICATED`）与构建并发（1–32）。
- **容器 Web 终端**：应用维护者与管理员可在应用「运行观测」打开浏览器交互式容器终端（`/bin/sh` 或 `/bin/bash`），经同源校验、RBAC（`runtime:write`）与审计后，由无状态控制面经 worker mTLS 流桥接至目标应用容器；明确拒绝访问 `yumme-system` 与 `kube-system`。
- **应用多副本（`replicas` 1～16）**：`HTTP` / `TCP` / `WORKER` 无状态应用可在运行配置中设置副本数（默认 1，范围 1～16，Web 端与后端契约层双重校验）；声明持久卷（RWO PVC）的应用强制 1 副本（避免 RWO 卷多节点挂载冲突，任一层不满足即 fail-closed 拒绝）；无状态应用发布采用零停机滚动更新（`maxUnavailable: 0`、`maxSurge: 1`），卷应用保持先停后建（`Recreate`）；发布记录冻结受理时副本数，启动 / 重启 / 回滚沿用冻结副本数、停止缩容到 0，发布完成要求全部期望副本就绪且 `EndpointSlices` 就绪端点数达到期望副本数；运行观测展示副本就绪进度（`副本 ready / desired`）与发布副本徽标（`×N`），容器 Web 终端支持按 Pod Name 或 Pod UID 指定目标副本；worker 运行采集器对至多 16 个 Pod 并发跟随日志并产出每 Pod 指标；空库基线 `application_releases.replicas`（CHECK `1..16`）与 `application_runtime_states.desired_replicas` / `ready_replicas` 支撑上述契约。
- **多架构支持（`linux/amd64` + `linux/arm64`）**：新增共享包 `internal/lib/platform` 定义受支持执行平台；执行节点登记、构建受理与调度、部署放置统一按节点自报 OS / 架构（`platform.FromOSArch`）推导并匹配平台，不再硬编码 `linux/amd64`；构建命令统一携带 BuildKit `--opt=platform=<目标平台>`，构建 Pod 与应用 Pod 的 `nodeSelector["kubernetes.io/arch"]` 按平台动态取值，`AcquireForPlatform` 把构建严格路由到匹配架构的就绪 BuildKit 节点（无匹配时快速失败并提示原因）；镜像校验（`registryclient.Verify`）覆盖两个平台（含 `linux/arm64/v8` variant 与多架构 OCI Image Index / Docker Manifest List）；部署拒绝产物平台与运行节点平台不一致，直接镜像发布冻结平台为运行节点平台。
- **运行期多 OIDC 身份源管理（数据库 `oidc_providers`，免重启即时生效）**：全局管理员可在「全局管理」运行时配置多个 OIDC 身份源，可为身份源开启首次登录自动建号（JIT），也可为已有账号绑定身份源返回的 subject；启动配置中的 `oidc-*` 参数仅作为首组身份源的引导种子。
- **可选 VictoriaLogs / VictoriaMetrics 观测数据外迁**：构建/运行日志与 worker 事件流写入 VictoriaLogs，运行时指标采样写入 VictoriaMetrics（保留边界由两者在客户集群侧的保留策略管理，控制面经 worker mTLS 隧道代理查询）；未配置外部地址时回退进程内内存存储（重启即失）。
- **控制面多副本高可用（HA）**：`yumme-server` 支持 `replicas >= 2` 无会话粘滞多副本部署——授权写读经 PostgreSQL 事务级咨询锁跨副本串行化，8 个单例后台循环经 Redis 租约选主（优雅停机即时交还），worker 网关心跳快照、集群机器构建配置、系统组件日志与容器 Web 终端经 Redis Pub/Sub 中继到持有 worker mTLS 流的副本，自动发布/恢复退避与 Git Webhook 频控改为跨副本共享 Redis 键；管理监听新增 `/readyz` 就绪探针（排空标记 + PostgreSQL/Redis 2 秒探测），停机先排空再关监听，All-in-One 清单支持 `SERVER_REPLICAS`（默认 1）与软反亲和；worker 监听服务端证书 30 秒窗口热重载（保留最后可用证书），worker CA 支持最多 8 张证书的 PEM bundle 滚动轮换（首张为签发 CA，其余在过期前持续受信）。

### 变更
- **许可证由 `FSL-1.1-ALv2` 变更为 Apache License 2.0**；代码注释与 git 提交信息规范切换为英文（产品与技术文档仍为中文）。
- **数据库基线整合并精简为 30 张业务表（`migrations/01_init.sql`，Goose 版本 `1`）**：开发期将 v0.2.0 全部新表与新列（`applications.deploy_mode`/`template_id`、`application_git_sources`、`builds` Git 来源列、`application_releases.image_ref`、`oidc_providers` 多 OIDC 身份源、`application_runtime_states` 合并 `application_placements` 等）合并进唯一空库基线，同时移除历史冗余表（`invitations`、`workspace_allocations`、`node_qualifications`、`registry_credential_versions`、`instance_data_keys`、`managed_databases` 等）；构建/运行日志与指标支持外迁至 VictoriaLogs / VictoriaMetrics（未配置时回退内存存储）。
- **默认工作空间标识调整为 `default` 与默认仓库迁至 `yumme-dev/yumme`**：一键安装（`scripts/install.sh`）与 `bootstrap-cluster` 的默认工作空间由 `main` 调整为 `default`（对应运行时命名空间 `prod-default`，并从保留空间名名单移除 `default`）；`scripts/install.sh`、`scripts/join.sh` 默认 GitHub 仓库与 GHCR 前缀同步更新为 `yumme-dev/yumme` 与 `ghcr.io/yumme-dev`；Go 模块路径、Protobuf `go_package`、OTel scope 与发布 `buildinfo` 注入路径同步迁移至 `github.com/yumme-dev/yumme`。
- **精简发布与部署模板为容器化优先**：移除裸机 `deploy/systemd/`、冗余的 `deploy/kubernetes/*.example.yaml`、`deploy/nginx.conf`、早期静态原型 `docs/prototypes/`、`web/SOURCE.md` 与误入库的 `web/test-results/.last-run.json`；GitHub Releases（`.github/workflows/release.yml`）不再发布 `yumme-server` / `yumme-worker` 裸二进制（统一通过 GHCR 多架构镜像分发），保留 `yumme` CLI（`linux`/`darwin`）及 `yumme-deploy-<tag>.tar.gz` 部署清单包与 `SHA256SUMS.txt`。
- **控制台视觉与官网（`yumme-website`）统一**：默认深色 Cool Slate / Deep Graphite 画布 + Signal Emerald（`#10b981`）主强调色，提供深色 / 浅色 / 跟随系统三态主题切换（偏好存储于 `localStorage["yumme:theme"]`，顶栏与登录页均可切换）；品牌标识复用官网 Y 形节点拓扑图 SVG `BrandLogo` 与 `favicon.svg`；主题经符合严格 CSP 的静态脚本 `/theme-init.js` 零闪烁初始化（`script-src 'self'` 不变）；字体改为本地打包的 `@fontsource/ibm-plex-sans` 与 `@fontsource/jetbrains-mono` latin 子集，不再外链 Google Fonts。

### 修复
- **运行观察心跳**：worker 持久运行采集器按固定间隔（默认 30 秒）周期重发运行观察，控制面对同一 Pod 的监控心跳保持 `RUNNING` 并只刷新观察时间，修复健康应用在 90 秒无新观察后被误判为「状态未知」的问题。
- **无状态 worker 事件序号自愈**：部署命令携带下一事件序号（`next_event_seq`）、序号冲突回执携带期望序号（`expected_next_seq`），worker journal 在 Pod 重启后按控制面回执播种并重同步 `deployment` / `runtime-log` 通道序号，消除重启后的 `SEQUENCE_CONFLICT` 日志噪音。
- **Linux CI `gitsource` 时间精度比对修复**：`gitsource.Service` 写后在同事务回读持久化 `TIMESTAMPTZ`（微秒 UTC、无单调时钟）并规范化测试断言，修复 Linux 环境下 `TestSaveGetRoundtripAndSecretOnce` 因纳秒/单调时钟差异导致的 CI 失败。
- **闲置标签页 CSRF 失效自愈**：`yumme_csrf` Cookie 有效期与会话 7 天绝对期限对齐（原为 gorilla/csrf 固定 12 小时默认值，长时间挂机的标签页会话仍有效但 CSRF Cookie 已过期）；CSRF 拒绝统一返回 `403` 并携带 `X-Yumme-Error: csrf_invalid` 响应头，Web 控制台据此单飞静默 `GET /auth/csrf` 刷新令牌并对原请求至多重试一次，不再要求手动刷新页面；业务 `403` 不重试，CSRF 安全属性与来源校验全部保持不变。
- **自动部署扫描与调度索引加固**：`builds` 新增 `auto_deploy_handled` 标记（已消费的自动部署候选翻转为已处理，扫描窗口不再被旧 `auto_deploy` 历史占满），长构建历史下 Git 推送触发的自动部署依旧及时；基线新增活跃构建、节点在途占用、产物校验、自动部署候选、快照引用、发布构建与过期观察共 7 个部分/复合索引；删除应用时在同一事务释放其自定义域名声明，域名立即可复用；过期源码快照回收时清空 `entries` JSONB 大字段；审计事件按实例保留期（默认 90 天）在后台循环中以 1,000 行批次清理。
- **内置仓库空桶 GC 优雅跳过与终端停机状态码修正**：`yumme-registry-gc` CronJob 在全新空仓库（尚未创建 `/docker/registry/v2/repositories` 前缀）按 no-op 退出 0，真实存储/鉴权错误仍原样失败；控制面停机关闭终端 broker 后拒绝新会话返回 `503 Service Unavailable` 并审计 `SHUTDOWN`，不再误报 `429` 容量耗尽。

### 优化
- **BuildKit 按宿主机规格自适应配置**：两层 BuildKit 的 `render-config` initContainer 按宿主机 CPU/内存自适应改写 `max-parallelism` 与 `gckeepstorage`（专用层并发钳位 `[1, 16]`、GC 缓存 `[4, 32] GiB` 全自适应；共享层以档位基线起步、仅 ≥4 CPU 且 >5 GiB 内存的大规格宿主机只增不减），镜像加速源与内部 CA 条目原样保留。
- **应用清理并发化与构建对象自动级联回收**：应用删除的集群清理每批单次代次守卫后按有界并发 4 执行删除，单次清理命令超时预算由 25 秒放宽到 60 秒，历史遗留大量对象的应用可一次清完；Pod 模式构建 Job 携带 1 小时 `TTLSecondsAfterFinished`，尝试认证 Secret 附加指向 Job 的 controller OwnerReference，完成后由 Kubernetes 自动级联清理。
- **稳定性、安全与吞吐内部加固（用户可见行为不变）**：观测写入（运行日志/指标、构建日志与事件）不再跨 VictoriaLogs/VictoriaMetrics HTTP 调用持有数据库行锁，去重改用有界分片缓存并以 `LatestRuntimeLog` 尾部单查询冷启动；授权校验在外部 I/O 前释放实例权限锁与事务，源码上传接收限 16 路并发、`CompleteSourceUpload` 单独 10 分钟超时预算；worker 网关增加 5 秒对端校验缓存与非致命终端命令队列（队满不拆除 worker mTLS 流），worker journal 压缩已完成执行并将高频写盘合并到 50ms 后台刷盘、构建命令统一执行 `DeadlineUnix` 截止；kubelet 指标令牌热加载（401 即时重读）与最多 8 路并发节点抓取、全应用指标按观察间隔单飞合并采集；Git 克隆进程环境清洗、进程组隔离、stderr 64 KiB 上限与 2 GiB 工作树预算；`yumme-buildkit-ingress` NetworkPolicy 将构建后端 TCP/1234 限制为集群内 `yumme-worker` 访问；控制面优雅停机先终结终端会话再关网关并并发排空三个监听。

## [v0.1.0] - 2026-12-13

### 修复与优化（全容器化安装与冷启动提速）
- **免 `git clone` 单行安装与冷启动提速（`install.sh` / `join.sh`）**：支持 `curl -fsSL ... | sudo bash -s -- ...` 单行远程安装与扩容（无本地清单时自动拉取 Release `yumme-deploy-<tag>.tar.gz` 并校对 `SHA256SUMS.txt` 或回退归档包）；cn 区域自动探测腾讯云内网免鉴权加速源（`mirror.ccs.tencentyun.com`）并回退公网加速源，GHCR 优先 `ghcr.dockerproxy.net` 按序回退；k3s 就绪后 4 并发 `k3s crictl pull` 预拉前置镜像及 `local-path` 辅助镜像，并将 `yumme-worker` 独立后台异步预拉；`k3s-install.sh` 日志重定向至 stderr 保证 `--json` stdout 严格纯 JSON；节点签发 CA 显式写入 `keyUsage=keyCertSign` 扩展；`yumme-ca-bundle` 改用 `replace --force` 避开 256 KiB 注解上限；bootstrap/rustfs-init Job 重复安装前删除重建；`bootstrap-cluster` 增加短重试消除 `kube-proxy` NodePort 同步竞态；交互终端支持经 `/dev/tty` 询问 `--acme-email`（`--non-interactive` 绝不等待 stdin，`--dry-run --json` warnings 提示自签证书边界）；新增可选 `--data-dir <path>`（环境变量 `YUMME_DATA_DIR`，`install.sh` 与 `join.sh` 均支持，默认 `/var/lib/rancher/k3s`）：自定义路径时 k3s 运行态与镜像落 `<path>/k3s`、全部持久卷落 `<path>/storage`（避免撑满小系统盘与卸载 k3s 误删业务存储目录），交互终端首次安装未传时经 `/dev/tty` 主动询问数据盘路径并说明默认值与迁移影响，`--dry-run --json` 以 `data_dir`/`k3s_data_dir`/`storage_path` 字段与 warnings 明确反馈最终路径（未指定时建议向用户确认数据盘）。
- **全容器化清单与 `admin htpasswd`**：新增 `yumme-server admin htpasswd --username ... --password-stdin`，`yumme-registry` init 容器直接复用 `yumme-server` 镜像（省去额外 `httpd` 拉取）；readiness 改用免认证 `/debug/health`；关闭 S3 blob 307 跳转（`REGISTRY_STORAGE_REDIRECT_DISABLE=true`）；`yumme-rustfs-init` 容器内先等待 `/health` 就绪再建桶（消除 2 分钟 Job 退避）；server 侧 root init 容器拷贝 CA 私钥至有界 `emptyDir`（1Mi）并 `chown 10001`；`admin-addr` 渲染为 `0.0.0.0:8082`；Traefik 恒写入 `hostPort` 80/443。
- **业务代码两处**：`workerexec` 清理固定契约目录改为「只清空内容保留目录」并容忍挂载点 chmod EPERM（容器化 worker 的 `/run/build-auth` 是 `emptyDir` 挂载点不可 unlink）；`workergateway` 放宽集群级 worker（登记 UID 为 `kube-system` 命名空间 UID）的集群机器清单上报校验（拒绝空未截断上报，不硬编码特定 `worker_id`）。

### 新增
- **现代云控制台界面与交互改版**：重构全局 52px 吸顶顶栏、交互式面包屑切换器与 `⌘K` 快速跳转面板；统一全局管理、工作空间管理与个人账户的左侧分组导航；将应用「部署与运行」拆分为「运行观测（控制 + 实时日志 + 监控曲线）」「发布记录」「运行配置」三个视图；支持拖拽上传源码快照、分页浏览源码快照列表及文件清单弹窗、下拉直选快照构建与聚焦弹窗一键部署。
- **控制面只读 BFF 聚合与源码快照列表接口**：新增 `SourceService.ListSourceSnapshots` 分页接口与 `ApplicationRuntimeSummary` 只读运行摘要（严格按单应用 `capabilities` 裁剪），补充审计列表 `actor_username` 解析。
- **统一四端权限与实例级远程 MCP 入口**：Web 控制台、API、CLI 与远程 `/mcp` 实时共用同一账户角色权限，支持 PAT 与 OAuth（`access` / `offline_access`），提供 `source_upload_files` 等全套交付工具。
- **生产分发与版本注入**：新增 `internal/lib/buildinfo` 与控制面 / worker / CLI 统一 `version`（`--version`）信息注入；新增 `deploy/server.Dockerfile`、`deploy/worker.Dockerfile`（内置 `buildctl` 与校验版 Railpack v0.43.0）、`deploy/systemd/*.example`、`deploy/kubernetes/control-plane.example.yaml` 及 GitHub Actions CI/Release（含 GHCR 容器镜像发布）工作流。
- **全局管理「系统状态」预设只读观测与组件日志**：全局管理员可在「全局管理 → 系统状态」（`/platform/system`）直接查看当前集群 `yumme-system` 核心组件与 `traefik` 网关的运行状态、镜像版本、重启次数与节点启动时间，并按需拉取单个容器尾部日志（支持 100/200/500/1000 行、上次退出日志、关键字筛选与 128 KiB 有界截断，零新增 RBAC、零 Secret/环境变量暴露）；控制面提供 `--disable-system-status`（`DISABLE_SYSTEM_STATUS`）启动开关供托管控制面形态隐藏入口并关闭接口。
- **集群级单 `yumme-worker`、自动 HTTPS 与全容器化一键部署（最低 2C4G）**：一个 k3s 集群仅需运行一个集群级 `yumme-worker`（解绑 `NodeName`/PVC 固定节点交由 `kube-scheduler`、自动抓取全集群就绪节点 Kubelet `/metrics/resource`、上报集群机器 CPU/内存规格、支持容器内 In-Cluster 凭据、`--ingress-cert-resolver` 自动 ACME HTTPS 与 `--state-secret` 将 mTLS 证书持久化至 K8s Secret 实现 0 PVC 真无状态）；新增 `yumme-server admin bootstrap-cluster` 全自动闭环引导、`deploy/all-in-one/` 全容器化清单（支持 `2c4g`/`standard` 档位、默认内置可关闭且直存 RustFS S3 的无状态轻量 `registry:2` 与无状态 rootless BuildKit，全平台仅 PG 与 RustFS 带 PVC），以及区分国内/国外网络、支持 Traefik Let's Encrypt 自动 HTTPS 且对 AI Agent 友好的 `scripts/install.sh` 与 `scripts/join.sh`。

### 改进
- **对象存储慢 I/O 与数据库连接池隔离**：PostgreSQL 默认最大连接池由 10 提升至 25（支持 `YUMME_DB_MAX_OPEN_CONNS` 调优）；为事务内对象存储 `Open` / `Delete` 增加 `10s` 短超时与并发信号量保护，降低对象存储异常对全站请求的拖慢风险。
- **前端构建分包优化**：通过 Vite 8 / Rolldown 拆出独立 `vendor-*` 分包，入口 chunk 缩减至百 KB 级，并消除 Recharts 内联 `<style>` 以保持严格 CSP。

### 修复
- 修复运行配置中「服务与访问入口」与「健康检查」字段分组倒挂以及清空健康探针路径无法保存的问题。
- 修复个人账户页嵌套双 `<main>`、路由 64 位数字 ID 查询参数被 JSON 加引号、以及 `/oauth/consent` 浏览器表单 multipart 提交与反代信任网段频控等一批实机验收缺陷。

### 运维与已知边界
- 当前数据库基线（`migrations/01_init.sql`，版本号 `1` 对应 `v0.1.0`）适用于新空库初始化；后续迁移按 `《两位序号》_v《主》《次》《修订》《摘要》.sql` 关联发版版本号。发版冻结前的跨版本迁移策略与当前限制见 [docs/operations.md](docs/operations.md#7-部署注意事项与当前限制)。
- v0.1.0 定位可信开发者与团队，单 k3s 集群部署；当时暂不含 Git 自动部署、多副本、多集群迁移与 `master-key` 在线轮换（Git 自动部署、控制面多副本高可用与应用多副本已由后续版本支持，多集群迁移与 `master-key` 在线轮换仍属后续范围）。
