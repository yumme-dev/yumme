# Yumme 技术文档

本文维护当前技术契约、实现位置和验收边界。用户路径和权限见 [产品文档](product.md)，部署与排障见 [运维手册](operations.md)。

## 1. 进程与代码分层

控制面以模块化单体运行，内嵌 Web SPA、Connect API、HTTP 传输、后台调度和清理、OAuth、统一的实例级远程 MCP（`/mcp`），以及独立监听的 mTLS worker 网关。worker 在执行宿主机主动连接控制面，负责调度到 Kubernetes 的任务和运行资源、观察与回报。CLI 按需启动；构建 runner 与 BuildKit 受构建任务调用。模块依赖、监听与外部系统见 [部署和代码分层图](architecture.md)。控制面无状态，支持多副本高可用部署（`replicas >= 2`，无需会话粘滞）：授权串行化用 PostgreSQL 事务级咨询锁，11 个单例后台循环用 Redis 租约（`yumme:lease:<scope>`）保证每轮至多一个副本执行，worker 网关的快照与控制流经 Redis 跨副本中继（见下文各节）。控制面优雅停机按序排空：先翻转 `/readyz` 停止接入新流量，再终结容器终端会话（CLOSE 帧经存活的 worker mTLS 流送达 worker），然后关闭 worker 网关，最后并发 Shutdown 公共、worker 与管理三个 HTTP 监听。

| 代码位置 | 职责 |
| --- | --- |
| `cmd/`、`internal/controlplane/` | 分发入口、启动装配和 Web 静态产物 |
| `internal/transport/`、`internal/bff/console/`、`internal/bff/mcp/` | Connect、客户端与 worker 网关；控制台 BFF 只读编排应用列表运行摘要（严格按单应用能力集裁剪）与审计用户名解析；远程 MCP 使用现有领域入口编排 |
| `internal/domains/` | 工作空间、应用、构建与源码、部署与运行配置、数据库备份与恢复、用户授权审计、集群库存和登记等业务事实 |
| `internal/infra/` | PostgreSQL、Redis、S3 兼容对象存储、Kubernetes、BuildKit、归档校验和镜像仓库适配 |
| `internal/lib/` | 无业务域依赖的命名校验、配置、密钥处理、运行配置（`HTTP` / `TCP` / `WORKER`、副本数 1～16 与持久卷 RWO 单副本约束、附加端口校验）、受支持执行平台（`platform`：`linux/amd64` 与 `linux/arm64` 的解析、匹配与默认值）、构建并发容量（`buildconcurrency`：构建角色、并发模式、节点标签/污点/注解常量与槽位推导）、五段 cron 表达式解析与最小触发间隔校验（`cronexpr`）、内置应用模板目录与 OpenTelemetry |

依赖由入口向传输、领域、基础设施流动。领域使用其他领域显式暴露的接口；平台管理和 MCP 不绕过授权或跨域读表。接口由 [Proto](../api/platform/v1/) 定义，`make generate` 生成 Go 与 TypeScript 客户端，`make check-binary-deps` 检查分发边界。

Go 模块路径为 `github.com/yumme-dev/yumme`。控制面、worker 和构建 runner 的默认 OpenTelemetry 服务名分别为 `yumme-control-plane`、`yumme-worker` 和 `yumme-build-runner`。Kubernetes 受管资源的标签前缀为 `yumme.dev/`。

## 2. 数据、配置与授权

PostgreSQL 的表关系见 [数据模型 ER 图](data-model-er.md)，字段、约束和索引见 [逐表数据字典](data-model.md)。

- PostgreSQL 保存用户、成员和授权、OAuth 客户端/授权与 OIDC 身份源、审计与实例设置、工作空间与应用（含交付模式与模板引用）、源码清单、构建及尝试、运行配置版本、发布、域名声明与部署操作（默认连接池上限 `MaxOpenConns=25`、`MaxIdleConns=min(10, maxOpen)`，可通过环境变量 `YUMME_DB_MAX_OPEN_CONNS` 在 `5..200` 之间覆盖）。Redis 负责会话、登录与匿名端点频控、在线状态，以及 OAuth/OIDC 的浏览器跳转、同意与登录短时效状态（TTL 自动过期 + 原子消费，键名用摘要，不落库）；多副本部署时由 `REDIS_ADDR` 建立的共享客户端还承载跨副本协调——后台循环租约（`yumme:lease:*`）、worker 网关心跳快照与控制流中继（`yumme:gw:v1:*`）、发布/恢复退避（`yumme:deploy:*-backoff:*`）、Git Webhook 跨副本频控及 `/readyz` 的 Redis 探测；构建日志、运行日志与 worker 事件流写入 VictoriaLogs，运行时指标写入 VictoriaMetrics（未配置外部地址时回退进程内内存存储，重启即失）；源码归档字节保存在 S3 兼容对象存储（默认 RustFS，见 [源码归档存储](#源码归档存储)），控制面不使用本地磁盘。Goose 通过前向迁移演进 schema，常用访问使用 GORM 与生成 DAO。
- 数据库使用自增 `BIGINT` 主键和 `BIGINT` 资源引用。控制台、CLI、API、Worker 协议中的资源 ID 使用十进制表示，以完整传递 64 位值。OAuth 客户端标识、证书序列号和 Pod UID 等外部业务键按各自协议保存。
- 数据库禁止外键。成员、源码、构建和发布等关系由领域服务在事务中校验记录、作用域和状态。业务键通过唯一约束管理。删除释放应用名称并保留历史对应的原 ID。发布输入、镜像摘要和运行配置版本可追溯。
- 开发期使用单份 [Goose 空库基线](../migrations/01_init.sql) 初始化空库：`migrations/01_init.sql`（Goose 版本 `1`，共 **34 张业务表**，另有 Goose 记录表 `goose_db_version`，其 `id` 列已调整为 `BIGINT`）是当前开发期合并后的唯一空库基线，也是当前唯一的迁移文件：表结构变化直接合入基线重建空库，不叠加增量迁移文件；基线正式冻结后的增量迁移按 `<两位序号>_v<主>_<次>_<修订>_<摘要>.sql` 命名关联发版版本号。统一列序（`id` 置顶、审计五件套置底）；唯一约束与唯一索引一律 `uk_<表>_<说明>`、非唯一索引一律 `idx_<表>_<说明>`（`migrations/schema_test.go` 强制校验）；所有可逆加密列统一为 `TEXT`，按 `ENC(v1.…)`（AES-256-GCM）或 `ENC(v2.…)`（AES256_SIV 可搜索）格式 CHECK 校验，登录密码使用 Argon2id 单向哈希。中间态表由后台循环清理：`one_time_tokens`（消费/撤销/过期）、`idempotency_keys`（24 小时 TTL）、`oauth_sessions`（过期与已消费 `code`/`pkce`）、`application_cleanup_jobs`（`DELETED` 终态审计后删行）。已有部署按 [空库重建](operations.md#空库重建) 操作。`migrations.ApplySQL` 在生产 `public` schema 上保留 Goose 默认全局会话锁，为非 `public` 隔离测试 schema 派生按 schema 名称隔离的咨询锁键，避免并行集成测试互相等待。并发构建相关结构并入基线：`builds.node_id` 改为可空（`QUEUED` 阶段不绑定节点，领取时写入）、`execution_nodes` 新增 `concurrency_mode`（`AUTO` / `MANUAL`，默认 `AUTO`）与 `auto_capacity`（默认 1，存 worker 心跳回报的自动容量）、`build_attempts` 新增部分唯一索引 `uk_build_attempts_application_occupied`（`WHERE occupied`，保证每应用至多一条占用中的构建尝试）。稳定性加固批次并入基线：`builds` 新增 `auto_deploy_handled`（`BOOLEAN NOT NULL DEFAULT FALSE`，消费后的自动部署候选翻转为已处理，保留 `auto_deploy` 历史的同时避免自动部署扫描窗口被旧候选占满而饿死新构建），并新增 7 个部分/复合索引——`idx_builds_active`、`idx_builds_node_active`、`idx_builds_verifying`、`idx_builds_autodeploy`、`idx_builds_source_snapshot`、`idx_application_releases_build`、`idx_runtime_states_stale`——覆盖活跃构建、节点在途占用、产物校验、自动部署候选、源码快照引用、发布构建反查与过期观察巡检等高频扫描；删除应用在同一事务中释放其 `application_domain_claims`，域名随即全局可复用；过期 `source_snapshots` 回收时将 `entries` JSONB 重置为 `'[]'::jsonb` 释放大字段存储，热路径读取一律省略 `entries` 列；`audit_events` 分页排序与 `idx_audit_events_created (created_at DESC, id DESC)` 对齐，过期审计随 `SweepTransient` 后台循环按 1,000 行有界批次清理。声明式应用模板库并入基线：`catalog_templates`（模板目录唯一事实源，`source ∈ {BUILTIN, CUSTOM}`、`category ∈ {DATABASE, MQ, STORAGE, APP}`、`spec JSONB` 存声明式模板规范、乐观并发版本 `revision >= 1`、`uk_catalog_templates_slug` 唯一约束；内置模板由控制面启动时幂等播种，机器写入的审计列为 `NULL`）。数据库备份三表并入基线（见 [数据库定时备份与一键恢复](#数据库定时备份与一键恢复)）：`database_backup_policies`（每应用唯一 `uk_database_backup_policies_app`，`retention_count ∈ [1,90]`、`revision >= 1` CHECK，部分索引 `idx_database_backup_policies_due` 只扫到期启用策略）、`database_backups`（触发方式 / 引擎 / 状态机 CHECK）与 `database_restores`，均无外键、审计列置底，并各带 `idx_database_backups_dispatch` / `idx_database_restores_dispatch` 部分索引（`WHERE state IN ('QUEUED','RUNNING')`）供按节点领取。
- 业务请求进入授权服务后校验数据库中的当前成员关系，使用 Casbin 匹配角色动作。Cookie 会话受 CSRF 与来源保护；PAT 与 OAuth 令牌采用极简全权模型，仅校验受众（`/api` 或 `/mcp`）、撤销状态、有效期与 `AuthVersion`，在业务与平台管理上与当前账户的实时角色权限完全一致；仅账户自举与凭证防提权操作（登录/登出、改密码、PAT 增删查、OAuth 授权同意与个人连接管理、账号联系方式）限定在浏览器会话。全局管理员可通过 `IdentityService.SetUserInstanceAdmin` 授予或取消其他用户的全局管理员身份：事务内通过咨询锁（`lockAdminMutation`）保护最后一位正常状态的全局管理员，记录 `instance.user.admin` 审计，且不递增 `auth_version`——由每次请求内的 `Access.Refresh`（以及实时读取最新用户的 `GetSession.WorkspaceSelfCreate`）从 PostgreSQL 读取最新 `instance_admin` 在 Web/API/CLI/MCP 四端即时生效。OAuth 授权使用授权码和 PKCE，支持 `access` 与 `offline_access` 两个 scope，规范资源限定为 `<base>/api` 与 `<base>/mcp`，支持受管客户端与 CIMD；未建立授权的激活 CIMD 客户端保留 24 小时后由清理循环回收。`/oauth/authorize` 与登录使用同一套来源解析和同样的 20 次/15 分钟上限（授权端点单独计数），来源地址按可信代理网段配置从 `X-Forwarded-For` 解析，解析结果只进频控键。OIDC 登录以 issuer 和 subject 绑定本地账号。授权互斥用 PostgreSQL 事务级咨询锁跨副本保证（键 `0x79756d6d6501`，`pg_advisory_xact_lock` / `pg_advisory_xact_lock_shared`，提交或回滚自动释放）：权限事实变更（`Do(..., exclusive=true)` 与 `PublicMutation`）取排他锁，业务授权读（`Do(..., exclusive=false)` / `DoInTx` / `Authorize`）取共享锁，全部调用在事务开头按相同顺序取锁，跨副本等待不会死锁；一处副本提交的撤销不会在另一副本上被旧角色操作尾随。`Access.Authorize` 在持共享锁的短事务内完成身份复核与授权后即释放锁与数据库事务，对象存储流式传输、观测写入等外部 I/O 不再持锁；无权限事实变更的操作（归档列表、Git 构建受理、gitsource 变更等）走共享锁，避免互斥排队。
- CSRF Cookie `yumme_csrf` 的 `MaxAge` 与会话 7 天绝对期限对齐（此前为 gorilla/csrf 固定 12 小时默认值，长时间挂机的标签页会出现会话仍有效但 CSRF Cookie 已过期、所有写请求被拒绝的问题）；CSRF 校验拒绝（在任何业务处理前拦截）仍返回 `403` 与 `permission_denied` JSON 体，并新增显式响应头 `X-Yumme-Error: csrf_invalid`，同源 Web 控制台据此把这类拒绝与业务 RBAC `403` 区分开：对 CSRF 拒绝执行单飞（single-flight）静默 `GET /auth/csrf` 刷新并对原请求至多重试一次，对业务 `403` 不做任何重试；`HttpOnly`、`Secure`、`SameSite`、Cookie 名与来源/Origin 校验全部保持不变，跨站来源依旧无法读取 `GET /auth/csrf` 响应。
- 构建密钥、运行敏感值和仓库凭据由主密钥保护，查询 DTO 不含明文。worker 只在执行需要的阶段取得该任务所需凭据。数据库与主密钥必须按同一恢复点备份；源码桶建议同点备份，丢失只需重新上传（见 [运维手册](operations.md#6-升级与备份)）。
- 连接、监听、密钥和证书属于启动配置。优先级为显式命令行 > 配置文件 > 环境变量 > 默认值。运行期平台策略与实例设置写入数据库的 `instance_settings` 分组 KV（`group_key` 唯一，敏感键值集中存 `encrypted_secrets`，明文密钥禁止写入 `value` JSONB），由全局管理员修改、免重启即时生效并记录审计。配置项及启动方式见 [运维手册](operations.md#2-控制面安装与启动)。

### 字段加密与等值索引

- `security.GenerateKey()` 使用系统随机源生成 32 字节密钥，以标准 Base64 返回。每次调用生成一份独立密钥，返回值可传给 `security.NewSecretBox` 或用作主密钥启动配置。
- 普通加密列使用 `gorm:"column:列名;type:text;serializer:encrypted"`，通过 AES-256-GCM 和随机 nonce 生成 `ENC(v1.<Base64 密文>)`。模型用值接收者实现 `EncryptionIdentity(column string)`，以稳定的列和资源身份绑定密文。构建密钥按 ID 和版本访问。
- 邮箱、手机号等需要还原和等值查询的字段使用 `gorm:"column:列名;type:text;serializer:encrypted_siv"`，通过 Tink AES256_SIV 生成 `ENC(v2.<Base64 密文>)`。每个工作空间创建时生成独立的 32 字节数据密钥，经主密钥 AES-256-GCM 按空间身份封装为 `ENC(v1.<Base64 密文>)` 写入 `workspaces.encrypted_data_key` 列，字段加密与等值索引子密钥由数据密钥经 HKDF 派生。密文 AAD 只绑定列名。同一空间同一列的相同值产生相同密文，数据库观察者可以辨认重复值；不同空间密钥不同，密文无法跨空间替换、解密或关联。AAD 不含表名和行身份，确定性加密也无法绑定行，所以能写库但没有主密钥的人仍可把同一空间内一行的密文换到另一行，或搬到同名列的另一张表；承担身份语义的列（登录名、找回凭据等）不能只依赖该密文判定归属。两个格式均使用通过 `--master-key`、`MASTER_KEY` 或配置文件 `master-key` 配置的主密钥。当前不支持主密钥轮换，丢失主密钥会使所有空间的数据密钥、实例数据密钥及其可搜索字段永久无法解密，恢复备份需使用原主密钥。数据密钥创建后不再修改，并缓存在进程内存中。当前没有删除空间的功能（只有归档），所以没有密码学销毁流程；将来提供时，需要同时清除含该行的备份并重启持有缓存的实例。
- `store.WhereSearchableField(tx, keys, workspaceID, column, values...)` 用对应空间的数据密钥将原值转换为密文列上的 `=` 或 `IN` 条件，并注入解密上下文。支持完整值精确匹配。写入和查询使用相同的业务规范化规则，调用方继续应用业务授权过滤。按需使用密文列或与 `workspace_id` 组合的索引、唯一约束，确保密文比较区分大小写。
- 不属于任何工作空间的数据（目前只有账号联系方式）使用实例数据密钥：AES256_SIV 的加密与等值索引子密钥由实例主密钥经 HKDF 按用途直接派生（用途 `accounts`），派生密钥不落库（原 `instance_data_keys` 表已移除）。模型用值接收者实现 `EncryptedFieldInstance()` 返回用途（如 `model.InstanceKeyAccounts`），而不是 `EncryptedFieldWorkspace()`，等值查询用 `store.WhereInstanceSearchableField`。HKDF 派生为确定性输出，多个控制面实例无需协调即得到同一把密钥；密钥随主密钥存在，丢失主密钥同样使这些字段永久无法解密。
- `encrypted` 与 `encrypted_siv` 均支持 `string`、`[]byte` 与 `TEXT NOT NULL` 列，并应添加对应的 `ENC` 格式约束。文本长度随原值变化。数据访问层通过 `store.WithFieldEncryption(tx, box, keys...)` 注入加密器（`keys` 为工作空间密钥环，供 `encrypted_siv` 使用；只有 `encrypted` 字段时可省略），使用带标签和完整身份或空间归属的模型执行 `Create`、按记录 `Updates` 或读取。身份或空间归属缺失时模型方法返回空串；空间缺少数据密钥时写入被拒绝。读取时身份或空间列必须先于密文列，默认投影取决于表的列顺序。GORM 拦截加密字段的 map 写入、`Update`、`UpdateColumn` 和使用其他结构体更新加密模型的写法。原生 SQL 须显式传入已编码的密文。
- 可空的可搜索列使用 `serializer:encrypted_siv_null`：空串写成 SQL NULL，读到 NULL 还原为空串，二者都不需要密钥，所以清空字段不依赖密钥环。加密失败时写入一个必然违反 `ENC(v2.…)` 格式 CHECK 的占位值，由数据库拒绝这次写入；写 NULL 会静默丢掉原值，所以可空列不沿用非空列“失败写 NULL”的做法。可空列必须带允许 NULL 的格式 CHECK。
- 账号联系方式：`users.email`、`users.phone` 可空，用实例数据密钥（用途 `accounts`）加密为 `ENC(v2.…)`。读写走专用投影 `model.UserContact`（同表 `users`），不放进 `model.User`：几乎每个请求都会读取 `User`，把加密列放进去会让每一处读用户的代码都要携带密钥环。`identity.Service.SetContact` 与 `GetContact` 只接受会话身份，访问令牌和 OAuth 令牌不能读写个人信息；只传一项时另一项不变，传空串清除。写入前规范化：邮箱去空白、转小写并按 RFC 5322 解析，最长 254 字节；手机号去掉空格、连字符、点和括号后要求 E.164（`+` 加 7 至 15 位数字）。邮箱全实例唯一（`uk_users_email`，同一规范化原值得到同一密文，冲突时返回业务冲突且不带出邮箱），手机号不要求唯一。审计只记录 `account.contact.update`，不记录内容。因为 AAD 只绑定列名，有数据库写权限但没有主密钥的人可以把一个账号的邮箱密文换到另一个账号上，所以邮箱和手机号不能单独作为账号身份凭据，登录与找回只能依赖用户名、口令和令牌。当前只有服务层，没有 API、命令行或界面入口。
- 若业务同时要求按单条资源认证密文并支持等值查询，可为 AES-256-GCM 字段增加独立的 HMAC 索引列。`store.NewEncryptedFieldIndex(cipher, column)` 绑定索引列，索引值由工作空间数据密钥派生的 HMAC 生成：`Value` 生成 64 个十六进制字符的索引并与密文同时写入，`Where` 生成 `=` 或 `IN` 条件。

## 3. 源码与构建

CLI 解析用户授权的本地根路径、构建上下文与忽略规则，预览后打包上传；网页和客户端可通过 `SourceService.ListSourceSnapshots` 分页查询应用源码快照元数据（基于 `idx_source_snapshots_application` 倒序返回，省略大体积 `entries` 列，支持 `ready_only` 筛选，按需调用 `GetSourceSnapshot` 查看文件清单）；远程 MCP 另提供小规模文件直传（`source_upload_files`，最多 200 个文件、原始内容上限 2 MiB，由控制面在内存中经 `sourcearchive.ArchiveMemory` 打包并走同一套对象存储上传与 `Inspect` 校验，不触碰控制面本地磁盘）及标准上传会话工具（`source_upload_create` / `source_upload_complete`）。服务端使用同一归档校验验证压缩包摘要、越界路径、文件类型与配额，再生成不可变源码快照。默认限制为压缩 256 MiB、解压 1 GiB、50,000 个条目，实例配置可降低上限。构建取源码使用无状态的 HMAC-SHA256 签名短期令牌：worker 经 `GET /transfer/source-grants/download` 以 Bearer 头携带令牌下载，不建库表；令牌由主密钥派生的 HMAC 密钥签名，声明绑定构建、尝试与节点，下载时由 `source.Service.OpenBuildGrant` 复核任务事实仍然成立。传输与业务命令使用独立的超时预算：上传接收由 16 槽信号量限流（`PutUpload`），`CompleteSourceUpload` 的 Connect 过程在公共入口单独挂载 10 分钟超时预算（与上传会话寿命对齐），大归档的服务端解包校验不被 30 秒业务超时截断。源码到期时进行后台回收，在途构建继续使用已引用的对象。

### 源码归档存储

控制面无状态，源码归档不写本地磁盘，保存在 S3 兼容对象存储。这是唯一新增的外部基础设施，引入的必要性如下：归档是大二进制，数据模型规定不入库；控制面不得依赖本地磁盘，所以不能用本地目录或需要共享卷的方案；镜像仓库的受限客户端只读元数据，且是运行期配置而不是启动依赖，不适合承载上传内容。对象存储默认选择 RustFS 1.0.0（Apache-2.0）。MinIO 社区版仓库已归档，Garage 使用 AGPLv3，所以不作为默认。适配层只依赖 S3 API，可替换为其他兼容服务。

- **接口与实现**：`internal/infra/objectstore` 定义 `Store`（`Put`、`Open`、`Stat`、`Copy`、`Delete`、`List`、`Check`），业务代码不出现 SDK 类型。`S3` 实现基于 AWS SDK for Go v2 的 `service/s3`，使用路径风格寻址；请求校验和只在 API 要求时计算，内容完整性由控制面的 SHA-256 保证。不使用已弃用的 `feature/s3/manager`。内存实现 `testkit.MemoryObjectStore` 与 `S3` 共用 `storetest` 契约测试，避免测试替身偏离真实语义。
- **启动配置**：`--object-store-endpoint`、`--object-store-bucket`、`--object-store-region`（默认 `us-east-1`）、`--object-store-access-key` 与 `--object-store-secret-key`，环境变量为对应的大写下划线形式，凭据推荐走环境变量。端点必须 HTTPS，`--allow-local-http` 只放行回环地址。访问不继承环境代理，不跟随重定向，不提供关闭证书校验的开关；私有 CA 由进程环境的 `SSL_CERT_FILE` 提供。桶由安装方预先创建，凭据不需要建桶权限。
- **启动检查**：`Check` 对桶做 `HeadBucket`，再写入、读回并删除一个探针对象，失败则拒绝启动。错误文本区分桶不存在、凭据被拒、证书不受信任、端点不可达和非预期状态，不带出端点、请求 ID 或凭据。
- **对象键与逻辑键**：数据库的 `storage_key` 是逻辑键（上传 `upload_<随机串>.tar.gz`，快照 `snapshot_<同一随机串>.tar.gz`，两张表各有格式约束），`objectKey` 把两者确定性地映射到同一个对象 `source/upload_<随机串>.tar.gz`。对象存储没有改名，因此上传完成转为快照时不复制也不删除，不存在“同一归档有两个对象”的中间态。
- **上传**：先把请求体顺序写入临时对象 `source/part/part_<随机串>`，同时计算 SHA-256；长度与摘要都匹配后用服务端复制写到最终键，再开短事务提交状态。复制放在事务之前，是为了不让慢 I/O 占用连接池连接和会话行锁。每个请求使用自己的临时对象，校验失败的请求只删除自己的临时对象，不会破坏并发请求已提交的内容。最终键已存在时按摘要核实后复用，不覆盖异物。临时对象在返回前删除，上传中断或存储失败时会话保持可重试。上传跨过会话到期时间、会话行在途中被清理回收时，提交得到「找不到」，刚写出的最终对象随即删除，不留下无人引用的对象。
- **分片**：`S3.Put` 不足 16 MiB 时单次上传，否则顺序分片上传，内存里只缓冲一片：不足 256 KiB 的小对象只分配自身大小，更大的对象每个并发上传约 16 MiB。只有 `io.EOF` 表示 body 结束，body 返回的其它错误（包括客户端中途断开时 net/http 返回的 `io.ErrUnexpectedEOF`）都按失败处理，不会把截断的内容存成完整对象。失败一律终止分片上传，终止使用独立的、带超时的 context。控制面进程崩溃遗留的未完成分片对 `List` 不可见，由桶的生命周期规则 `AbortIncompleteMultipartUpload` 回收（见 [运维手册](operations.md#对象存储)）。
- **下载**：下载仍由控制面中转，不使用预签名 URL，worker 只需出站访问控制面。`OpenSnapshot` / `OpenBuildGrant` 先获取对象打开并发信号量（`source.Config.MaxConcurrentOpens`，默认 4），再进入事务并以 `TxStoreTimeout`（默认 10 秒）约束事务内的元数据与对象打开头响应；通过 `cancelOnCloseReader` 仅保护打开响应头阶段，避免慢速流式读取被中途取消，同时防止慢速对象存储耗尽 PostgreSQL 连接池。
- **回收**：沿用既有规则（见 [运维手册](operations.md#5-运行配置与数据保留)），先以独立有界删除超时（默认 10 秒）删对象再改行，对象不存在视为已删。另外按名字模式和 1 小时寿命回收 `source/part/` 下进程崩溃遗留的临时对象；寿命依据存储服务端的修改时间。
- **存储错误**：上传、完成校验和快照下载遇到对象缺失、存储不可用或对象流读取失败，一律对外表现为「源码存储不可用，请重新上传」，不带出存储地址等底层文本；构建取源码返回 503，与授权失败的 401 区分；过期回收的存储错误只记日志并在下一轮重试。读取路径上调用方取消和超时原样透传，上传的 Stat 与 Copy 阶段统一按不可用处理。数据库仍是源码清单的事实源。

测试覆盖与运行边界：

- 适配层由 12 项契约测试覆盖（含分片边界、服务端复制、超过一页的列表和遍历期间删除），并在最小权限（仅 `ListBucket`、`GetObject`、`PutObject`、`DeleteObject`、`AbortMultipartUpload`）与私有 CA（`SSL_CERT_FILE`）场景下校验拒绝策略且不泄露端点/凭据。
- 默认 `go test` 与 `make integration-test` 中的产品装配测试使用内存对象存储，真实 S3/RustFS 存储由适配层契约测试覆盖；未配置外部对象存储时，`go test` 另通过 `httptest` 假服务校验分片顺序、失败终止分片上传与 `CopySource` 编码。
- 服务端复制和合并分片的响应头等待操作完成，受传输层 30 秒响应头超时约束（`objectstore.Config.Timeout`）；进程崩溃遗留的未完成分片依赖桶生命周期规则 `AbortIncompleteMultipartUpload` 回收。

### 构建方式自动选择

| 输入 | 行为 |
| --- | --- |
| 指定 Dockerfile | 在已选上下文内验证指定文件，交给 BuildKit。路径不存在、越界或文件不合法时拒绝提交 |
| 未指定，且根目录有 Dockerfile | 选择默认文件并验证后交给 BuildKit，构建失败时保留原错误 |
| 未指定，且根目录没有 Dockerfile | Railpack 按需识别并生成计划，再由同一套 BuildKit 执行 |

受理时以服务端已验证的快照冻结方式与上下文。Railpack 规划器为 v0.43.0，配套前端镜像固定摘要。构建产物、推送验证、部署与回滚走共用流程。具体启动参数和部署注意事项见 [部署注意事项与当前限制](operations.md#7-部署注意事项与当前限制)。

### Git 仓库拉取与 Webhook 自动部署

每个应用可保存一份 Git 源配置（`application_git_sources`，每应用唯一）：HTTPS 仓库地址、分支（默认 `main`）、可选 `TOKEN` 认证（用户名 + `ENC(v1.…)` 加密令牌，AAD 绑定列与资源身份，明文不回显）、`auto_deploy` 与 `webhook_enabled` 开关。保存时生成唯一的 `webhook_token` 与加密签名密钥，可随时轮换（`GitSourceService.RotateWebhookSecret`）。

- **公开 Webhook**：`/webhooks/git/:token` 不经会话认证，由控制面按应用密钥验签：GitHub/Gitea/Forgejo 使用 `X-Hub-Signature-256: sha256=<hex HMAC-SHA256>`，Gitee/通用发送方使用 `X-Yumme-Signature-256`，GitLab 使用 `X-Gitlab-Token`（常数时间比较）。验签通过后解析推送事件中的提交 SHA，`auto_deploy` 开启时自动创建 Git 构建，并记录 `last_commit_sha` 与触发时间。频控以「可信代理解析后的真实客户端 IP + Webhook 令牌」为键：令牌校验先于限流登记（垃圾路径洪泛不占用限流条目），条目写满时淘汰最久未命中的旧条目，保证不同来源的洪泛不会挤掉正常提供方；`NewGitSourceHandler` 限制请求体 ≤1 MiB（`connect.WithReadMaxBytes`）。
- **Git 构建**：`builds.source_type = GIT`，受理时冻结仓库地址、分支与提交 SHA，与源码快照构建互斥（`builds_source_origin_check`，见 [空库基线](../migrations/01_init.sql)）。手动触发走 `GitSourceService.TriggerGitBuild`，Web、ConnectRPC、CLI 与远程 MCP 同一入口。
- **worker 内克隆**：集群 worker 镜像内置 `git`（`deploy/worker.Dockerfile`）。`internal/infra/gitclone` 执行浅克隆：令牌经一次性临时 `GIT_ASKPASS` 脚本注入，不出现在 URL、命令行参数或日志；显式 `-c protocol.file.allow=never`（禁止 file 协议）与 `-c core.symlinks=false`；克隆完成后剥离 `.git` 目录，构建上下文进入既有 Dockerfile/Railpack + BuildKit 流水线，不产生源码快照与对象存储留存。克隆子进程运行在清洗后的最小环境（源码授权、平台密钥等进程环境变量不透传）与独立进程组（`Setpgid`）中，stderr 捕获上限 64 KiB，工作树解压预算 2 GiB。

### 投递、恢复与输出

- 构建受理以统一幂等存储 `idempotency_keys` 去重（含构建、部署及实例级写操作，24 小时 TTL）。调度根据节点自报就绪能力、在线、暂停状态与占用情况选择执行目标；构建在 `QUEUED` 阶段不绑定节点，领取时才绑定到平台架构匹配、在线且具备构建能力、有效槽位未满的 worker，gateway 每个调度 tick 最多认领 8 个构建（见 [并发构建、应用互斥与多节点 BuildKit 池](#并发构建应用互斥与多节点-buildkit-池)）。策略、源码、构建方式以及自动发布所需的配置和并发条件在受理时快照。
- worker 登记使用一次性注册码（统一存于 `one_time_tokens`，`WORKER_REGISTER` 用途）并签发 mTLS 身份（容器内启动支持 `--register-token` / `--register-token-file` 自动引导登记，并可通过 `--state-secret <ns>/<name>` 将 mTLS 证书与 7 天轮换结果持久化在 Kubernetes Secret，实现 0 PVC 真无状态跨节点漂移）；证书登记与撤销状态保存在 `worker_certificates`，登记/轮换事件写入审计。worker 经 mTLS 认证后自探测集群并直接上报节点身份、架构与构建/运行/入口/指标能力位及原因（存于 `execution_nodes`，无线下资格审批环节），控制面按上报内容展示与调度。心跳和连接代次用于状态与投递；心跳同时上报只读集群机器清单与白名单系统组件状态（`yumme-system` 及 `kube-system` 下的 `traefik`），控制面另经活跃 worker mTLS 流按需转发 `ReadSystemComponentLogs`（严格白名单 + 128 KiB 有界尾部日志，不读取 Secret/环境变量；托管控制面可通过 `--disable-system-status` 关闭该入口与接口）。构建阶段覆盖归档下载、规划或构建、推送、镜像校验。集群级模式下（未指定 `--node-name`，推荐默认）**一个 k3s 集群仅需运行一个 `yumme-worker` 容器**，以不可变的 `kube-system` 命名空间 UID 作为集群身份，通过容器内 `buildctl` + `railpack` 直连集群内无状态 rootless BuildKit：worker 以 `pods:list` 发现 `yumme-system` 内就绪的 `yumme-buildkit` DaemonSet Pod 池并按缓存亲和粘性调度，无可达 Pod 时回退集群内 Service `tcp://yumme-buildkit:1234`（见 [并发构建、应用互斥与多节点 BuildKit 池](#并发构建应用互斥与多节点-buildkit-池)），同时向后保留显式 `--node-name` 单节点与宿主机 `unix://` BuildKit 兼容模式。
- 执行消息按任务或尝试标识、连接约束和事件序号验收。worker 的持久 journal 支持断线后重发；控制面以已确认状态恢复。取消或超时先处理在途任务，最终状态取决于执行确认。journal 将高频日志块与 ACK 写盘合并到 50 毫秒后台刷盘（关键状态转换仍同步落盘），已完成且无待确认条目的执行被压缩回收（保留 256 条完成执行的去重窗口），快照单次序列化；发送侧 64 槽出站缓冲吸收突发，逐条 5 秒重发冷却，日志缓冲写满（`ErrSpoolFull`）只影响该条不打断流；构建、克隆与宿主机构建命令一律执行 `DeadlineUnix` 截止。宿主机构建的 `RECONCILE` 恢复在 worker 重启后从持久 metadata 取回源码授权并保持序号语义（`Seq: 0` 与其他发射器一致），worker 启动时清扫遗留的 `attempt-*` 目录。
- 输出仓库由平台统一配置、校验并加密保存凭据；每应用按不可变 ID 生成专用镜像路径。构建校验输出镜像的摘要与目标平台：`registryclient.Verify` 只接受 `linux/amd64` 与 `linux/arm64`（arm64 额外接受 `linux/arm64/v8` variant，并支持多架构 OCI Image Index / Docker Manifest List 中匹配平台的子清单），发布按 digest 拉取。构建日志与事件写入 VictoriaLogs（脱敏窗口与分块边界保持 UTF-8 字符完整），外部仓库管理镜像保留。

### 并发构建、应用互斥与多节点 BuildKit 池

- **应用互斥与排队收敛**：每个应用同一时刻至多一个占用（`occupied`）中的构建尝试。受理事务先对应用取 PostgreSQL 事务级咨询锁（`pg_advisory_xact_lock('build-app/<application_id>')`），再由部分唯一索引 `uk_build_attempts_application_occupied` 兜底；提交新构建（含 Git Webhook 自动构建）时，同应用 `QUEUED` 状态的旧构建被取消（`stop_reason = SUPERSEDED`，审计 `build.superseded`），运行中的构建不受影响。
- **公平调度与多 worker 迟到绑定**：`Claim` 以 `FOR UPDATE SKIP LOCKED` 每次最多扫描 32 条 `QUEUED` 构建记录，同应用仍有占用构建的候选只标记 `queue_reason = APP_BUSY` 并跳过，不阻塞其他应用；worker 网关每个调度 tick 最多认领 8 个构建。`builds.node_id` 允许为空，`Claim` 时才绑定到 `ACTIVE`、具备构建能力（`build_ready`）、平台架构匹配且有效槽位未满的节点，多个 `yumme-worker`（含 `--build-only` 专职构建形态）可并行分担同一实例的构建。
- **按尝试隔离的构建路径**：宿主机构建为每次尝试分配独立目录（`/workspace/attempt-<id>/`、`/run/source-auth/attempt-<id>/`、`/run/build-auth/attempt-<id>/`，含各自的 Railpack 计划与 BuildKit 元数据），结束后即清理，移除原先全局单槽互斥瓶颈；`internal/infra/buildrunner` 的 `ValidateBuildArgsAt` 保证构建参数不越出尝试子树，固定 Pod 路径形态保留兼容。
- **BuildKit 双 DaemonSet 分层池与缓存亲和粘性调度**：`deploy/all-in-one/manifests/50-buildkit.yaml` 按 `yumme.dev/buildkit-tier` 标签拆分为共用 `app.kubernetes.io/name: yumme-buildkit`（同一 Service、同一 `yumme-buildkit-ingress` NetworkPolicy、同一 BuildPool 发现路径）的两个无状态 rootless DaemonSet——`yumme-buildkit`（shared 层）：调度到 `yumme.dev/build-node=true` 且不带 `yumme.dev/build-only` 标签的节点（nodeAffinity 排除 + 不容忍该污点，双层防护绝不落专用构建机），沿用安装档位的 requests/limits 与缓存预算；`yumme-buildkit-dedicated`（dedicated 层）：仅调度到 `build-node=true` + `build-only=true` 的专用构建节点并容忍 `yumme.dev/build-only=true:NoSchedule` 污点，只设保守 requests、不设 CPU/内存 limits 以吃满整机，缓存预算由 `BUILDKIT_DEDICATED_CACHE_SIZE_LIMIT`（默认 `40Gi`）控制。worker 通过 `pods:list` 发现 `yumme-system` 内 Ready 的构建 Pod，结合所在 Node 的 `Allocatable` CPU/内存与标签/污点/注解推导每节点构建槽位；按应用做缓存亲和粘性路由：优先上次使用的节点（层缓存命中），其次按 `application_id` 一致性哈希（rendezvous）选主，两者都无空闲槽位时溢出到最空闲的就绪节点；没有任何 Ready Pod 时回退安装配置的静态 BuildKit 端点。
- **buildkitd.toml 自适应渲染（initContainer）**：两个 DaemonSet 共用同一段 `render-config` BusyBox initContainer 脚本（仅 `BUILDKIT_TIER` 不同），按宿主机 `nproc` 与 `/proc/meminfo` 自适应改写 `max-parallelism` 与 `gckeepstorage`，registry 镜像源与内部 CA 条目逐字保留——dedicated 层全自适应：每 CPU 一个构建槽并按 1 GiB/槽内存预算钳位到 `[1, 16]`（≥2C2G 时最小 2），GC 缓存保留 2× 宿主机内存并钳位到 `[4096, 32768]` MiB；shared 层以安装档位基线起步，仅在大规格宿主机（≥4 CPU 且 >5 GiB 内存）只增不减：并发取 CPU 一半（按 2 GiB/槽与 8 槽封顶），GC 基线最多升至宿主机内存、上限 16384 MiB。
- **按平台架构路由构建（`linux/amd64` + `linux/arm64`）**：构建平台在受理与领取时按执行节点自报 OS/架构推导（`platform.FromOSArch`），`Claim` 只把排队构建绑定到平台匹配的节点。构建命令统一携带 BuildKit `--opt=platform=<目标平台>`（Railpack 与 Dockerfile 前端一致），构建 Pod 的 `nodeSelector["kubernetes.io/os"]` / `["kubernetes.io/arch"]` 按平台动态取值；`buildpool.AcquireForPlatform` 在发现 DaemonSet 后端时把构建严格路由到匹配架构的就绪 BuildKit 节点，无匹配架构后端时快速失败并报「集群中没有匹配 <平台> 架构的就绪 BuildKit 构建节点」（静态单节点回退端点不参与架构过滤，空/未知平台保持历史无架构路由）。
- **自动与手动并发**：`internal/lib/buildconcurrency` 统一推导公式——每槽位按 `2 vCPU + 2 GiB` 估算，共享节点预留 2 GiB、上限 8，专用构建节点预留 1 GiB、上限 16（2C4G 自动 = 1、4C8G = 2、8C16G = 4）；构建角色为 `NONE` 时有效容量为 0，手动覆盖钳位到 `[1, 32]`，否则取 `max(1, 推荐值)`。执行节点以 `concurrency_mode`（`AUTO` / `MANUAL`）选择来源：`AUTO` 由 worker 心跳上报的 `reported_build_capacity` 实时同步到 `execution_nodes.auto_capacity`，`MANUAL` 使用手动槽位数；专用构建节点的手动覆盖也可写到节点注解 `yumme.dev/build-concurrency`。
- **集群机器构建配置入口**：`InventoryService.ConfigureClusterMachineBuild` 让全局管理员在「全局管理 → 执行节点 → 集群机器」为任意 K8s 机器设置构建角色（`NONE` / `SHARED` / `DEDICATED`）与并发模式（`AUTO` / `MANUAL` 1–32）。请求经活跃 worker 的 mTLS 控制流转发（`WorkerMachineBuildConfigRequest` / `WorkerMachineBuildConfigResponse`），由 worker 侧 `nodes/patch` 以单个 JSON merge patch 落到集群，严格限定只触碰 `yumme.dev/build-node` 标签、`yumme.dev/build-only` 标签/污点与 `yumme.dev/build-concurrency` 注解：`DEDICATED` 在同一 patch 中同时写入 `yumme.dev/build-only=true` 标签与 `yumme.dev/build-only=true:NoSchedule` 污点（标签供 `yumme-buildkit-dedicated` DaemonSet 的 nodeSelector 与控制台展示使用，污点始终是 DEDICATED 判定的事实源），`SHARED` / `NONE` 同步清除两者；其余标签、注解与污点逐字保留。结果记入 `instance.machine.build_config` 审计并回传更新后的机器清单。
- **集群机器构建缓存清理入口**：`InventoryService.PruneBuildCache` 让全局管理员在「全局管理 → 执行节点 → 集群机器」对单台机器（`machine_name`）或全部就绪构建节点（`all=true`）执行 BuildKit 构建缓存回收。请求经活跃 worker 的 mTLS 控制流转发（`WorkerBuildCachePruneRequest` / `WorkerBuildCachePruneResponse`；每会话至多 2 个并发清理等待者，等待预算 90 秒；HA 模式下 worker 流在其他副本时经 Redis Pub/Sub 中继并以镜像预算等待），worker 侧 `workerexec.PruneBuildCache`（`internal/infra/workerexec/buildcache.go`）对 BuildPool 发现的全部 Ready 后端并发执行 `buildctl --addr <pod-ip>:1234 prune [--all]`（有界并发 4，单目标默认 60 秒超时，合并输出上限 64 KiB），解析 BuildKit 汇总行的 `Total:` 释放字节数（SI/IEC 单位）逐目标回传；逐目标容错——单台不可用守护进程失败不掩盖其余节点，全部失败折叠为 UNAVAILABLE。结果经 `RecordBuildCachePruneAudit` 记入 `instance.buildkit.prune` 审计（资源类型 `buildkit_cache`，集群级清理对象 ID 为 `all`，元数据含目标数与释放总字节）。

## 4. 运行、发布与资源回收

运行配置保存为独立版本，发布选择已验证镜像和固定配置创建记录。期望运行状态、当前提供服务版本及观测事实分别维护。发布和运行动作带 generation，控制面与 worker 校验当前执行代次，同幂等键并发重复提交在 PostgreSQL `READ COMMITTED` 下如遇预期版本/在途状态冲突会复查已受理幂等记录并返回原结果，停止请求取代在途发布且旧代次无法恢复实例。发布冻结受理时的副本数（`application_releases.replicas`，1～16；回滚沿用目标历史发布的冻结副本数），启动、重启与回滚按冻结副本数恢复期望状态，停止把期望副本数缩到 0。失败或回滚后的旧版本、配置与持久卷按对应生命周期处理。worker 网关每个调度 tick 最多认领 8 个部署操作；无可领取操作时按 32 个候选扫描为观察停更的 serving release 合成观察恢复命令，处于退避中的应用不阻塞队首。自动发布失败退避与观察恢复退避窗口经共享 Redis 键互见（SETNX/SET + TTL，Redis 短暂不可用时回退进程内窗口），同一候选同一窗口只由一个副本受理。关键路径见 [产品操作](product.md#5-配置发布与恢复)。

### 直接镜像部署

`application_releases` 支持纯镜像发布：`build_id`/`registry_id` 为空、`image_ref` 非空（`application_releases_image_origin_check` 保证与产物行互斥）。预览与创建解析并规范化镜像引用（最长 512 字符，digest 引用必须为 `sha256:` + 64 位小写十六进制），镜像引用与构建产物在提交时互斥；`registry_id` 可选绑定平台受管仓库凭据，凭据的 `https://` host 必须是镜像仓库地址的前缀（与派发时凭据物化同一规则；Docker Hub 短名按 `index.docker.io/library/<名称>` 解析）。平台契约与产物发布一致：运行节点自身平台（`linux/amd64` 或 `linux/arm64`）是验收门槛，产物平台与节点平台不一致时拒绝部署；直接镜像发布把发布平台冻结为运行节点平台，不再硬编码 `linux/amd64`。

直接镜像发布不要求控制面访问镜像仓库网络：预览验证、启动、重启、恢复与回滚全部离线完成（`Release.DirectImage`），worker 直接按 `image_ref` 拉取。观察收敛语义：digest 固定的引用要求观察镜像 ID 精确匹配；仅 tag 的引用接受任意已解析 digest（或尚未解析的空值）。幂等键覆盖 `image_ref` + `registry_id`，凭据轮换后重放返回冲突。

| 对象 | 命名或边界 |
| --- | --- |
| 运行与构建命名空间 | `<环境>-<空间名>`（首期 `prod`）与 `build-<空间名>`；均为工作空间级资源 |
| 运行对象 | Deployment 为 `<应用名>-<部署名>`（首期 `default`），资源按受管标签、空间、应用及冻结节点校验归属 |
| 构建对象 | 按应用、构建与尝试标识归属；用于重试、对账及清理 |
| 网络 | 运行命名空间允许同命名空间及 Traefik 的入站流量，实际执行依赖 CNI |
| 域名与证书 | 控制面按照登记路由核验入口。使用显式自定义 HTTPS 时，安装方在运行命名空间预置 TLS Secret 并绑定到域名声明；启用 `--ingress-cert-resolver`（如 `letsencrypt`）时，未显式绑定预置 Secret 的 HTTP 应用 Ingress 自动注入 Traefik ACME 注解以自动签发公网 HTTPS 证书 |

无状态应用支持 1～16 副本（默认 1，`HTTP` / `TCP` / `WORKER` 均可），采用零停机滚动更新（`maxUnavailable: 0`、`maxSurge: 1`）；声明持久卷（RWO PVC）的应用强制 1 副本并采用先停后建（`Recreate`），避免多个进程同时写入——该约束由 `runtimeconfig.Validate`（Web 与后端契约层）与 `kube` 渲染层双重校验，任一层不满足即 fail-closed 拒绝。在集群级 worker 模式下，应用 Pod 与构建 Pod 不再硬编码 `NodeName`（改用按发布冻结平台动态取值的 `kubernetes.io/os` / `kubernetes.io/arch` `NodeSelector`——`linux/amd64` 或 `linux/arm64`，未携带平台的历史发布保持 amd64 选择器——交由 `kube-scheduler` 在集群内匹配平台的就绪节点间自动调度，新加入的 `k3s agent` 立即可用），PVC 亦不预写 `volume.kubernetes.io/selected-node`，交由调度器与 `WaitForFirstConsumer` 自动完成卷绑定；显式 `--node-name` 单节点兼容模式保留固定 `NodeName` 与预写 `selected-node` 行为。配置文件通过 ConfigMap 或 Secret 只读挂载。发布完成至少需要全部期望副本（`desired`）就绪、镜像 digest 与期望值一致、旧副本退出，`HTTP` 应用还需 Service `EndpointSlices` 就绪端点数达到期望副本数及配置路径的入口验证。恢复旧版本以独立发布记录追踪，回滚校验冻结运行位置时仅比对位置业务身份字段，不因数据库时间戳精度或时区差异误判。

归档保留历史与应用名。活动构建和占用结束后，控制面可受理删除，在 `application_cleanup_jobs` 记录清理阶段并发给匹配的执行节点。任务带短租约和版本，worker 删除前验证连接和租约，检查 Kubernetes 平台标识与工作空间、应用归属，使用 UID 和 resourceVersion 做删除前置条件。清理请求可在掉线后重领，归属冲突、权限不足或 Kubernetes 错误可处理后重试。共享命名空间、网络规则、TLS Secret 继续由相应所有者管理。

存在 PVC 时先保留，应用进入等待确认状态。空间管理员通过独立接口输入应用名后，worker 才处理卷声明。worker 返回资源已清空的结果后，控制面在事务内释放应用名称并写入审计。应用记录、构建与发布历史仍使用原 ID；外部镜像和底层卷的数据回收遵循各自基础设施策略。

提交清理与归档空间持有同一工作空间行锁，已受理但尚未完成的清理任务阻止归档空间。

### 统一应用模型与应用模板目录

应用是唯一的一等交付载体，`applications.deploy_mode` 取 `SOURCE`（源码构建）/ `IMAGE`（直接镜像）/ `TEMPLATE`（模板目录）三值（默认 `SOURCE`），`template_id` 仅模板应用非空（≤64 字符，CHECK 约束与模式互斥）；创建校验位于 `internal/domains/application`（`normalizeDeployMode`）。

**模板目录**：`internal/lib/catalog` 内置 9 个单容器模板，分 4 类（内置模板与运营者自定义模板统一以声明式规范持久化在 `catalog_templates` 数据表，见下文「声明式模板库」）：

| 类别 | 模板（默认版本） | 运行类型与端口 |
| --- | --- | --- |
| 数据库 | PostgreSQL（`18-alpine`）、Redis（`8-alpine`）、MySQL（`8.4`） | `TCP`：5432 / 6379 / 3306 |
| 消息队列 | Apache Kafka（`3.9.0`，KRaft 单节点）、Apache Pulsar（`4.0.4`，Standalone，基于 JVM 建议节点预留 ≥ 1 GiB 可用内存） | `TCP`：9092；Pulsar 6650 + 附加端口 `admin` 8080 |
| 对象存储 | RustFS | `HTTP`：9000（`/health` 探针）+ 附加端口 `console` 9001 |
| 开源与可观测应用 | Grafana（`11.6.0`）、VictoriaMetrics（`v1.115.0`）、VictoriaLogs | `HTTP`：3000（`/api/health`）/ 8428、9428（`/health`） |

每个模板声明默认与可选版本、镜像模板、持久卷（挂载点与默认容量）、资源默认值、探针、启动命令/参数与变量。`BuildDeployConfig` 校验版本、存储（1–100 GiB）与资源上限，替换 `{{host}}`/`{{default_domain}}` 占位符，为 `AutoGenerate` 敏感变量生成 24 位随机值（`crypto/rand`），最终经 `runtimeconfig.Validate` 输出可直接部署的运行配置；敏感变量以加密变量（`ENC(v1.…)`）落库，普通查询不返回明文。内置数据库模板（PostgreSQL / Redis / MySQL）的声明式规范额外携带 `BackupSpec` 备份元数据（引擎 `POSTGRES` / `REDIS` / `MYSQL`，声明备份账号变量与端口），为后续数据库备份与恢复能力做数据准备（当前不执行备份）。

**声明式规范与校验**：模板规范以 `catalog.Template` 的 JSON 标签定义 `catalog_templates.spec` 的 schema；`ValidateTemplate` 完成结构校验（版本、镜像、探针、附加端口、变量与可选 `BackupSpec`）后，以模板默认值构建运行配置（`BuildDeployConfig`）并再次通过 `runtimeconfig.Validate`，保证任何通过校验的规范都可直接部署（可部署性不变量）；`MarshalSpecJSON` / `UnmarshalSpecJSON` 负责规范的规范化紧凑 JSON 编解码，落库与返回均使用规范化形式。

**声明式模板库（`internal/domains/catalog`）**：模板目录唯一事实源为 `catalog_templates`。控制面启动时 `SeedBuiltins` 幂等播种全部内置模板（`ON CONFLICT (slug) DO NOTHING`，机器写入的审计列为 `NULL`，绝不覆盖运营者已做的编辑、停用或重置）；`ParseSpecText` 接受 JSON 或 YAML 声明式规范（有大小上限），转为规范化 JSON 后过 `ValidateTemplate` 全量校验；创建、更新、启停、删除与重置均在事务内按 `FOR UPDATE` 行锁加 `revision` 比对做乐观并发控制，并分别写入 `catalog.template.create` / `catalog.template.update` / `catalog.template.enable` / `catalog.template.disable` / `catalog.template.delete` / `catalog.template.reset` 审计；内置模板（`source = BUILTIN`）不可删除，只能停用或重置为出厂规范（重置会重新启用并递增版本号）。模板管理类操作仅实例管理员可执行；模板列表对非管理员自动过滤已停用项（`/platform/templates` 页面传 `include_disabled` 浏览全部）。停用的模板立即对所有调用方拒绝新部署；已部署应用不受影响，「连接与访问信息」卡片继续正常渲染（运行配置与凭据读取部署时冻结的运行配置快照，展示字段按模板目录当前规范渲染）。全局管理入口 `/platform/templates`（`web/src/pages/templates.tsx`）提供浏览（含已停用）、新建（JSON/YAML，可填入示例）、编辑（预填美化 JSON，提交携带 `expectedRevision`）、启停开关、内置重置与自定义删除。

**接口与连接信息**：`api/platform/v1/catalog.proto` 定义 `CatalogService`（浏览与部署：`ListTemplates`、`DeployTemplate`、`GetApplicationConnection`、`RevealApplicationConnection`；模板管理，仅实例管理员：`GetTemplate`、`CreateTemplate`、`UpdateTemplate`、`SetTemplateEnabled`、`DeleteTemplate`、`ResetBuiltinTemplate`），传输实现位于 `internal/transport/catalog.go`。`GetApplicationConnection` 返回内网服务地址（`<应用名>-default.prod-<空间标识>.svc.cluster.local`）、服务端口与附加端口，并按模板连接串模板渲染连接串；`RevealApplicationConnection` 要求运行配置写入权限（`config:write`），按需解密敏感变量并审计 `application.connection.reveal`。应用运行摘要 `ApplicationRuntimeSummary` 新增 `internal_host`、`service_port` 与 `extra_ports` 字段，供控制台 BFF 按权限裁剪展示。

**`TCP` 运行类型与附加端口**：`internal/lib/runtimeconfig` 定义 `TypeHTTP` / `TypeTCP` / `TypeWorker` 与可选 `ExtraPorts`（`extraPorts`，最多 8 个；名称 `^[a-z][a-z0-9-]{0,14}$` 且不得为 `http`/`tcp`，端口 1..65535、互不相同且不等于主端口）。`TCP` 应用不允许探针路径与域名，Kubernetes 侧由 `internal/infra/kube` 创建 ClusterIP Service 与 `TCPSocket` 就绪/存活/启动探针（探针周期缺省 `PeriodSeconds=10`、`TimeoutSeconds=2`、`FailureThreshold=3`），不创建 Ingress；`HTTP` 与 `TCP` 应用的附加端口追加在同一 Service 与容器端口上，全部仅集群内网可达。`WORKER` 应用则不建立任何端口与探针。

### 数据库定时备份与一键恢复

数据库模板应用（PostgreSQL / MySQL / Redis）的定时备份与恢复由 `internal/domains/backup` 领域编排，worker 在集群内以一次性 Job 执行，备份负载经控制面签名的短期授权在 worker 与对象存储之间直传——全程零 SSH、零对象存储凭据下发，控制面本地磁盘不接触任何备份字节：

- **数据模型（并入空库基线，共 34 张业务表）**：`database_backup_policies`（每应用一份策略，`uk_database_backup_policies_app` 唯一，`engine ∈ {POSTGRES, MYSQL, REDIS}`、`retention_count ∈ [1,90]`、`revision >= 1` 乐观锁，部分索引 `idx_database_backup_policies_due` 只扫到期启用策略）、`database_backups`（`trigger_type ∈ {SCHEDULED, MANUAL}`，状态机 `QUEUED → RUNNING → SUCCEEDED / FAILED`，删除路径经 `DELETING → DELETED`；对象键、字节数与 SHA-256 由控制面在流式接收时钉住）与 `database_restores`（状态 `QUEUED → RUNNING → SUCCEEDED / FAILED`）。三表均无外键、按基线统一列序审计列置底，并各带 `idx_database_backups_dispatch` / `idx_database_restores_dispatch` 部分索引（`WHERE state IN ('QUEUED','RUNNING')`）供 worker 网关按节点领取；传输层 `internal/transport/backup.go` 承载 `api/platform/v1/backup.proto` 定义的 7 个 `BackupService` RPC。
- **Cron 解析（`internal/lib/cronexpr`）**：仅依赖 Go 标准库的五段 cron 解析器（`*`、`*/step`、`N`、`A-B`、`A-B/step`，含 Vixie cron「日与星期同时受限时任一匹配」规则），`Next` 按 UTC 整分钟推进并最多向前搜索 4 年；`ValidateMinInterval` 从固定参考日期采样 24 次连续触发，要求任意相邻间隔不小于 15 分钟（`MinBackupInterval`）。`SaveBackupPolicy`（`runtime:write`）通过校验后才落库（默认 `0 2 * * *`、保留 7 份），按 `FOR UPDATE` 行锁加 `expected_revision` 比对做乐观并发控制。
- **零 S3 凭据泄露的签名直传**：控制面用实例主密钥 AEAD（`SecretBox`，AAD 身份 `backup-transfer/v1`）签发 30 分钟（`TransferTokenLifetime`）的 base64url Bearer 传输令牌，载荷绑定动作、记录、空间、应用、对象键与过期时间；worker 派发命令只携带令牌，不携带任何对象存储凭据。上传走 `PUT /transfer/backup-grants/upload`：控制面把字节流式写入对象存储（对象键 `backups/<空间ID>/<应用ID>/<记录ID>.<引擎扩展名>`，扩展名 `.dump` / `.sql.gz` / `.redis.gz`），边写边算 SHA-256 并按 `MaxBackupUploadBytes`（10 GiB）封顶，上传完成在短事务内复核 RUNNING 状态并钉住字节数与摘要；路由拒绝查询串、`Range` 与非 Bearer 头。恢复取回走 `GET /transfer/backup-grants/download` 流式回放。登录用户的浏览器下载挂载在会话中间件内：`GET /transfer/w/{workspace}/apps/{application}/backups/{backup}` 按 `runtime:read` 复查归属后流式回放，`Content-Disposition` 文件名按引擎带扩展名，`X-Backup-SHA256` 携带摘要，无权限访问按 not_found 掩盖存在性。备份传输入口有独立的 25 分钟读写截止（`backupDeadline`），不被业务入口 30 秒超时截断。
- **worker 执行（`kube.RunBackupJob` + `workerexec.RunBackupTask` + 纯标准库 `yumme-worker backup-transfer` CLI）**：任务在 `prod-<空间标识>` 命名空间运行为双容器一次性 Job（dump/restore 容器与 transfer 容器共享 2 GiB 有界 `emptyDir`）：非 root（`RunAsNonRoot` UID/GID 10001、drop ALL capabilities、`RuntimeDefault` seccomp、不自动挂载 ServiceAccount 令牌），`TTLSecondsAfterFinished=3600`、`BackoffLimit=1`、`ActiveDeadlineSeconds` 默认 25 分钟（2 秒轮询）；数据库密码与传输令牌存放在带指向 Job 的 controller `OwnerReference` 的临时不可变 Secret 中，仅以 0400 文件挂载，凭据零命令行、零环境变量暴露，Job 与 Secret 随 TTL 一起被 API 服务器 GC。PostgreSQL 使用应用镜像自带的 `pg_dump -Fc -Z6` / `pg_restore --clean --if-exists --no-owner`；MySQL 使用 `mysqldump --single-transaction --routines --triggers --no-tablespaces | gzip` / `gunzip | mysql`；Redis 由 helper 直接经 TCP 以 RESP2 协议 `SCAN`/`PTTL`/`DUMP` 导出 gzip JSONL，恢复 `FLUSHDB` 后逐条 `RESTORE ... REPLACE`（负 TTL 视为永不过期），全程不重启 Redis、不挂载 PVC。恢复 Job 的下载容器（init 位置）先以 `--expected-sha256` 边写边校验，摘要不匹配即删除本地文件并失败（fail-closed），restore 容器只在 init 容器成功后才运行——校验严格发生在触碰数据库之前。helper 镜像优先解析 `yumme-system/yumme-worker` Deployment 当前镜像，保证 transfer CLI 与执行 worker 同版本；`kube-system` 等系统命名空间显式拒绝，命名空间必须 `prod-` 前缀。
- **调度、认领与对账**：`lifecycle` 新增两个 Redis 租约单例循环——`backup.schedule`（1 分钟间隔 / 3 分钟租约 TTL）用 `FOR UPDATE SKIP LOCKED` 推进到期策略并幂等排队 `SCHEDULED` 备份（应用已删或占用中只推进时间表不排队），`backup.reconcile`（2 分钟间隔 / 5 分钟租约 TTL）把超过 30 分钟（`StaleTaskTimeout`）无进展的 RUNNING 任务收敛为 FAILED，防止失联 worker 永久占住应用的单任务槽位。worker 网关每个调度 tick 每节点至多认领 4 个任务（`maxBackupClaimsPerScheduleTick`），经 mTLS 流下发 `WorkerBackupCommand`，完成回执幂等（终态记录的重复完成直接忽略）；数据库密码在认领时从模板冻结运行配置按需物化，不落任何表。成功备份完成后在完成事务外 best-effort 触发保留修剪：保留最新 `retention_count` 份 SUCCEEDED，其余删除对象存储负载并把行标记 `DELETED`（行保留作为审计线索）。

### 容器 Web 终端

浏览器经 WebSocket `/ws/workspaces/:workspaceId/apps/:appId/terminal`（查询参数 `shell=sh|bash`、`pod`、`container`、`cols`、`rows`；`pod` 可为 Pod Name 或 Pod UID 以指定多副本应用的目标副本，缺省自动优先选择就绪副本）接入。升级前依次校验 Cookie 会话（401）、同源（`Origin` 必须等于 `--public-base-url` host，否则 403）、应用运行写入权限（403/404）与会话容量（429）；打开与结束均写审计（含拒绝原因与退出码）。

控制面 `internal/transport/terminal` 是无状态桥：会话表 + 路由（每 worker 上限 16 会话、空闲 15 分钟回收、STDIN 64 KiB 截断 + 2 秒写超时、STDOUT 帧 ≤16 KiB、窗口缩放限制在 1..500 列/行、缩放队列限深），输入输出帧经既有 worker mTLS 流（`WorkerExecCommand`/`WorkerExecOutput`）转发，全程不落盘。浏览器入站帧上限 64 KiB，浏览器侧每笔写操作受 10 秒写期限保护；`Reserve` / `Run` / `CloseAll` / `CloseNodeSessions` 生命周期在锁保护下收敛，控制帧处理不被数据帧饿死。终端命令经网关非致命队列（256）投递，队满向浏览器返回 `ErrSpoolFull` 而不拆除 worker mTLS 流；worker 掉线由网关 `OnDisconnect` 回调触发 `CloseNodeSessions`，只关闭该节点的会话。

worker 侧 `internal/infra/kubeexec` 调用 `pods/exec`（client-go `remotecommand`）：命名空间一律由空间标识派生 `prod-<空间标识>`，缺 `prod-` 前缀或等于 `yumme-system`/`kube-system` 一律拒绝；目标 Pod 必须携带完整平台归属标签（`yumme.dev/managed-by=worker`、`yumme.dev/workspace`、`yumme.dev/application`），显式指定 Pod（按 Pod Name，回退按 Pod UID 在归属标签匹配的 Pod 中定位）时还要求 `Running`；命令只允许 `/bin/sh`、`/bin/bash`（含 `sh`/`bash` 短名），其余一律 `FORBIDDEN`。拒绝、协议错误与正常退出以 `EXIT` 帧（`FORBIDDEN`/`INVALID`/`NOT_FOUND`/`UNAVAILABLE`/`EXEC_FAILED`/`IDLE_TIMEOUT`/`SHUTDOWN`）回传并审计；会话随 worker 进程消亡。

### 历史发布与镜像产物自动回收

平台对 K8s 历史发布配置与不再被引用的镜像产物做引用核验后的自动回收，被任何发布引用的资源绝不删除：

- **K8s 历史发布配置回收（`kube.Runtime.PruneOldReleases`）**：`DEPLOY` / `ROLLBACK` 收敛为 `OBSERVED` 后由 worker best-effort 触发（10 秒有界超时，失败只写节点日志，绝不影响已发出的终态观察；`STOP` / `RESTART` / `RECONCILE` 不触发），删除超出「当前 + 最近 `DefaultKeepHistoricalReleases`（5）个不同历史发布」的发布级 ConfigMap 与 Secret。PVC、Deployment、Service、Ingress、TLS Secret、当前发布以及 generation 不低于期望代次的新/并发发布永不触碰；删除携带 UID + resourceVersion 前置条件，`IsNotFound` / `IsConflict` 视为已处理。
- **Pod 模式构建 Job 自动清理**：构建 Job 携带 `TTLSecondsAfterFinished = 3600`（完成后 1 小时由 K8s TTL 控制器删除）；尝试认证 Secret 在确认 Job 存在后附加指向该 Job 的 controller OwnerReference（`BlockOwnerDeletion`），Job 消亡时由 K8s 级联删除，无需控制面逐个回收。
- **应用清理并发化**：`kube.Adapter.CleanupApplication` 每批只校验一次 `before(ctx)` 代次守卫，随后以有界并发 4（缓冲信号量）执行删除；workerclient 单次清理命令超时预算由 25 秒放宽到 60 秒，覆盖历史遗留大量对象的应用一次性清理。
- **镜像产物回收（`build.Service.PruneArtifacts` + `registry.gc` 后台循环）**：`builds.artifact_state` 新增 `PRUNED` 终态；控制面每小时经 Redis 租约运行 `registry.gc` 循环（租约 TTL 5 分钟，多副本每轮至多一个副本执行，Redis 不可用时整轮跳过），每轮至多处理 `DefaultPruneArtifactBatch`（50）个候选。候选仅限携带完整镜像事实（repository + digest）的终态构建且 `artifact_state ∈ {VERIFIED, RESIDUAL, INVALID}`，并满足三者之一：应用已 `DELETED`、产物状态为 `RESIDUAL` / `INVALID`、或 `VERIFIED` 产物排在「每应用最新 10 个未被引用产物」（`DefaultKeepArtifactsPerApp`）保留窗口之外（被发布引用的行不占保留窗口名额）。任何被 `application_releases` 行（经 `build_id` 或 `(registry_id, repository, digest)` 镜像来源）引用的产物永远不在候选之列——已部署与可回滚镜像始终受保护；同一 digest 仍被其他非 `PRUNED` 构建共享时只改行状态、不删远端清单。远端删除经 `registryclient.DeleteManifest`（仅放行 digest 固定引用，404 幂等成功，405 归类 `ErrDeleteUnsupported` 并跳过该注册表不中断整轮）在数据库事务外逐条执行，单条失败合并报错、下轮重试；成功后以条件 UPDATE 原子改标 `PRUNED`（写入时再次复核引用与状态）。
- **内置仓库 S3 blob 回收（CronJob `yumme-registry-gc`）**：All-in-One 清单（`deploy/all-in-one/manifests/40-registry.yaml`）新增每日凌晨 3 点（`0 3 * * *`，`concurrencyPolicy: Forbid`）的 CronJob，执行 `registry garbage-collect --delete-untagged /etc/docker/registry/config.yml` 直连 RustFS `yumme-registry` 桶回收无引用镜像层 blob，防止反复构建产生的悬空层无限增长；GC Job 经 `REGISTRY_STORAGE*` 环境变量读取存储配置，不设端口监听，与运行中的 registry Deployment 天然无冲突。

### 统一应用模型与应用模板目录

- **应用观察**来自 Kubernetes Deployment、Pod 状态和事件；控制面通过登记的路由探测应用入口。观测保留时间、节点、实例或发布标识，过期后不能当作当前健康。观察超过 90 秒未更新即视为过期（`staleObservationWindow`，与 `MarkStale` 一致）；`MarkStale` 排除已是 `UNKNOWN` 及停止态的行，30 秒巡检不反复改写。
- **运行观察心跳**：worker 侧持久运行采集器在部署收敛后按 `workerexec.Options.HeartbeatInterval`（默认 30 秒）周期重发 `WorkerDeploymentObservation`（Pod 消失时发送 `LOST`），使控制面 `last_observed_at` 始终新于 90 秒过期窗口；`ApplyObservation` 对 `HTTP` 应用在观察状态为 `RUNNING` 且 `PodUID` 未变时保持 `RUNNING` 并只刷新观察时间，仅在 `PodUID` 变化或应用此前非 `RUNNING` 时重新做入口验证，修复健康应用因短暂无新观察被误标「状态未知」的问题。
- **多副本运行采集**：`WORKER` 应用的运行采集器（`workerexec.runtimeSidecar`）并发跟随至多 16 个 Pod 的容器日志（`maxRuntimeFollowers` 与副本上限一致），并从共享 `metricsHub` 快照为每个 Pod 产出运行指标。
- **无状态 worker 事件序号自愈**：`WorkerDeploymentCommand` 携带 `next_event_seq`（字段 23）、`WorkerRejection` 携带 `expected_next_seq`（字段 5）；序号冲突以 `deployment.SequenceConflictError{ExpectedNextSeq}`（包装 `ErrSequence`）返回期望序号。`workerclient.Journal` 提供 `SeedSequence` / `ResyncSequence`：worker Pod 重启后按命令携带的序号播种，按拒绝回执重同步 `deployment` / `runtime-log` 通道（丢弃过期条目），消除重启后的 `SEQUENCE_CONFLICT` 日志噪音。
- **应用日志**来自 Kubernetes 容器日志 API，经 worker 采集后写入 VictoriaLogs（未配置外部地址时写入进程内内存存储，重启即失），按 Pod UID、容器、重启序号及块序号去重。worker 使用独立的不设全局请求超时的流式客户端跟随日志（未指定 `TailLines` 时不传 `0`，避免跳过启动日志），并按观察间隔定时刷出低频短日志；构建日志在脱敏窗口与分块边界保持 UTF-8 字符完整。worker 的运行日志消息仍用当前操作代次来鉴权，并携带来源 Pod 的发布 ID。新 Pod 出现前继续采集旧 Pod 时，日志仍归旧发布。历史无发布元数据的日志仍可无版本筛选地读取。游标绑定应用和筛选条件，控制台跟随从尾部游标增量读取，并按 Pod UID、容器和重启序号分别流式解码 UTF-8。
- **应用指标**由 worker 读取 Kubelet 资源指标，按平台归属标签关联 Pod，CPU 基于相同容器启动身份的 counter 差值，内存是 working set。集群级模式下，单个 `yumme-worker` 通过 `nodes:list` 动态发现集群内全部就绪节点的 `InternalIP`，使用最小权限 `nodes/metrics: get`（严禁 `nodes/proxy`）抓取各节点 `https://<InternalIP>:10250/metrics/resource` 并汇总全集群受管 Pod 指标，心跳同时上报每台集群机器的 `cpu_millis` 与 `memory_mib` 容量。采样写入 VictoriaMetrics（未配置外部地址时写入进程内内存存储，重启即失），控制面按时间窗口代理查询趋势及缺测状态。
- **观测写入与查询加固**：运行日志/指标与构建日志、事件的写入不再跨 VictoriaLogs/VictoriaMetrics HTTP 调用持有 PostgreSQL `FOR UPDATE` 行锁——同一流（Pod、容器、重启序号）的去重决策收敛到有界分片锁缓存，冷启动以 `LatestRuntimeLog` 尾部查询（`sort by (_time desc) | limit 16`）播种，替代上万块的全流扫描；VictoriaMetrics 指标选择器使用 `__name__=~` 正则匹配，HTTP 连接池按 `MaxIdleConns=64` / `MaxIdleConnsPerHost=32` 调优，历史读取按最新尾部截断。Kubelet 指标采集热加载 `BearerTokenFile`（60 秒缓存，收到 401 立即重读，SA 令牌轮换免重启 worker），多节点并发抓取（最多 8 路，每节点 10 秒超时）；全部应用的指标读取经 `metricsHub` 按观察间隔单飞合并为一次集群抓取，窗口毫秒数与快照同源，消除应用数 × 节点数的采集放大。
- **平台信号**通过 `internal/lib/observability` 统一。W3C trace context 贯穿 HTTP、Connect、后台与 worker；响应 `X-Trace-Id`、JSON 日志字段与审计关联使用同一 trace ID。管理监听提供 `/healthz`（轻量存活探针，恒 200，不探依赖）与 `/readyz`（就绪探针：先查排空标记，再在 2 秒预算内 ping PostgreSQL 与共享 Redis，排空或依赖失败返回 503），启用后提供 Prometheus `/metrics`；OTLP push 可独立启用。多副本部署时负载均衡与 k8s Service 按 `/readyz` 摘除正在排空或不健康的副本。采集配置与数据限制见 [运维手册](operations.md)。
- **平台日志的敏感字段**通过日志专用结构体输出。HTTP 和 Connect 默认省略完整入参和出参。`YUMME_GORM_DEBUG=1` 保留带占位符的 SQL 模板与 PostgreSQL 的 SQLSTATE，参数值和错误正文仅供调用方处理。敏感值通过绑定参数传入 SQL。

### 平台版本检查与一键自升级

- **版本检查（`InventoryService.CheckPlatformUpgrade`，仅全局管理员）**：返回运行版本（`buildinfo.Current()` 的版本号与提交短哈希）与配置的镜像仓库前缀，并在线查询 GitHub Releases API（默认 `https://api.github.com/repos/yumme-dev/yumme/releases/latest`，响应体上限 64 KiB）比较是否已发布更新版本；成功结果在内存缓存 10 分钟，`force_refresh` 请求跳过缓存。检查失败（离线、限流、响应非法）从不使 RPC 失败，降级为 `check_error` 提示并保留手动输入目标版本的路径。`--disable-upgrade-check`（离线部署适用）只关闭在线检查（响应标 `check_disabled`），不影响手动触发的升级；`--disable-system-status` 会整体关闭系统状态与自升级入口（RPC 返回 FailedPrecondition）。worker 通道就绪状态（`worker_ready` / `worker_reason`）取自策略运行节点的系统组件上报。
- **升级触发（`InventoryService.TriggerPlatformUpgrade`，仅全局管理员）**：目标版本必须匹配严格发布标签 `^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`（`buildinfo.ValidReleaseTag`，拒绝 `latest`、分支名、非 rc 预发布与摘要引用）；镜像引用固定由启动配置的 `--upgrade-image-prefix`（默认 `ghcr.io/yumme-dev`，`buildinfo.ValidImagePrefix` 校验）拼接 `<prefix>/yumme-server:<tag>` 与 `<prefix>/yumme-worker:<tag>`，目标版本与来源仓库均不受请求参数控制，杜绝任意镜像注入。请求经活跃 worker 的 mTLS 控制流转发（`WorkerPlatformUpgradeRequest` / `WorkerPlatformUpgradeResponse`；每会话严格串行——至多 1 个等待者，等待预算 120 秒；HA 下经 Redis Pub/Sub 中继以镜像预算等待），迁移失败以 FailedPrecondition 报告且不写审计；成功后经 `RecordPlatformUpgradeAudit` 记入 `instance.platform.upgrade` 审计（资源类型 `platform_release`，元数据含目标版本、双镜像与迁移 Job 名）。
- **worker 侧编排（`workerexec.UpgradePlatform`，`internal/infra/workerexec/upgrade.go`）**：操作严格限定在 `yumme-system` 命名空间，仅触碰携带 `app.kubernetes.io/name=yumme-server` / `yumme-worker` 归属标签的两个 Deployment（否则 FORBIDDEN）：① 以新服务端镜像创建一次性非 root 迁移 Job（`yumme-server-upgrade-<版本>-<随机6位>`，执行 `yumme-server migrate`，凭据取自 `yumme-server-secrets`，服务端 Pod 模板挂有 `yumme-ca-bundle` 卷时同步只读 CA 挂载与 `SSL_CERT_FILE`；`RunAsNonRoot` + UID/GID 10001 + drop ALL capabilities，`TTLSecondsAfterFinished=3600` 保留 1 小时供排查，`BackoffLimit=2`，2 秒轮询、90 秒预算）——迁移失败或超时立即中止（`MIGRATION_FAILED`），任何 Deployment 都不会被触碰；② 全量 Update 滚动更新 `Deployment/yumme-server`（重打 `server` 与 `init-worker-tls` init 容器镜像，写 `yumme.dev/upgraded-to` 注解，`/readyz` 探针保障零停机切换）；③ 同样更新 `Deployment/yumme-worker`。全程只使用 worker 既有 RBAC（`deployments: update` 与 `jobs: create/get`），零新增权限。
- **控制台入口**：「全局管理 → 系统状态」（`web/src/pages/system-status.tsx`）顶部「平台版本与升级」横幅展示当前版本与提交短哈希、在线检查结果（新版本号与发布说明链接或「已是最新」）与「检查更新 / 一键升级」按钮；一键升级确认弹窗按 ①②③ 三步展示安全顺序，要求确认目标版本（前端同形状校验 `vX.Y.Z` / `vX.Y.Z-rc.N`）并明示仅信任的镜像前缀。

### 日志字段标签

需要记录部分入参或出参时，先按字段的日志规则选取必要信息并完成脱敏，再放入嵌入 `observability.LogFields` 的日志结构体，通过 `observability.LogObject` 生成 zap 字段。调用方传入已有的 `SecretBox`，JSON 和 OTLP 使用同一份处理结果。

```go
type diagnosticLog struct {
    observability.LogFields
    Status       string `json:"status"`
    DiagnosticID string `json:"diagnosticId" log:"encrypt"`
    JobReference string `json:"jobReference" log:"encrypt_siv"`
    Token        string `log:"-"`
}

logger.Info("诊断结果", observability.LogObject(box, "diagnostic.finished", "result", diagnosticLog{
    Status:       status,
    DiagnosticID: diagnosticID,
    JobReference: jobReference,
}))
```

- 日志结构体中未标记的普通字段默认按 `log:"plain"` 处理，键名优先取 `json` 标签。嵌套日志结构体同样嵌入 `LogFields`，指针、切片和数组递归应用字段规则。
- 普通字符串统一为有效 UTF-8。超出 `int64` 范围的无符号整数统一以十进制字符串输出。
- `log:"encrypt"` 对字符串和字节切片使用 AES-256-GCM，输出 `ENC(v1.<Base64 密文>)`。日志字段身份由 `log/`、日志事件名、对象键名和字段路径组成。路径各段进行 URL 路径转义，切片使用日志中的下标。
- 允许记录且需要按完整值精确匹配的字段使用 `log:"encrypt_siv"`，通过 `observability.LogObject` 输出 AES256_SIV 密文 `ENC(v2.<Base64 密文>)`。等值匹配身份就是字段名：同一字段名和字段值产生相同密文，跨日志事件可按密文关联检索。持有主密钥的程序可以用 `SecretBox.EncryptSearchableLogField` 生成等值匹配条件，用 `DecryptSearchableLogField` 按字段名还原；仓库目前没有提供检索工具。日志使用主密钥派生的独立密钥，与工作空间数据库密文天然隔离，但该密钥是实例级的：同一字段值在所有空间的日志里产生相同密文，可跨空间关联。无法加密或字段类型不适用时省略对应字段。
- `log:"-"`、`json:"-"`、未嵌入 `LogFields` 的嵌套结构体和任意 map 会被省略。登录密码、认证令牌和私钥使用省略规则。

## 6. 客户端与接口

| 接入 | 契约 |
| --- | --- |
| Web | 登录后使用 Connect RPC。空间、应用、全局管理、个人账户由不同路由承载，授权由服务端校验 |
| CLI | `yumme` 以 PAT 或浏览器 OAuth（`access`）登录，承担目录绑定、本地预览、打包和上传；支持工作空间、应用、构建与运行配置、发布、日志与监控操作；另有 `yumme deploy --image <镜像引用> [--registry <id>]` 直接镜像部署（支持 CI 环境变量直驱，无需本地目录绑定，见 [GitHub CI/CD 接入指南](github-ci-cd.md)） |
| MCP | 控制面 `/mcp` 提供统一 Streamable HTTP 入口，同时支持 PAT 与 OAuth（resource 为 `<base>/mcp`）；按工作空间、应用、运行配置、源码（含小体积文件直传与大文件上传会话）、构建、发布观测、数据库备份与恢复（`backup_policy_get` / `backup_policy_save` / `backup_create` / `backup_list` / `backup_delete` / `backup_restore`）、模板目录与连接信息（`catalog_list_templates`、`catalog_deploy_template`、`app_connection_get`，读取数据库模板库，取代原 `database_*` 工具）与全局管理员模板管理工具（`catalog_template_create` / `catalog_template_update` / `catalog_template_set_enabled` / `catalog_template_delete`）及平台管理模块（含 `platform_user_set_admin`）暴露工具，权限实时等同当前账户 |
| worker | 单独监听上的 mTLS 网关，证书登记、长连接调度、结果与观测回传；不暴露用户业务接口。配置 Redis 后，worker mTLS 流所在副本之外的副本经 Redis 读写集群状态并中继控制流（见下） |
| 公开端点 | `/webhooks/git/:token`（HMAC 验签，无会话认证）与 `/ws/workspaces/:workspaceId/apps/:appId/terminal`（会话 + 同源 + RBAC + 审计）由控制面公开挂载，反代转发要求见 [运维手册](operations.md#4-反向代理与-https-生产必须) |

接口使用稳定 ID、带作用域的游标、结构化错误、修订号或资源代次。应用管理、构建、发布与日志分别授权。worker 网关按会话缓存「已验证对端身份 + 在线状态」5 秒（证书撤销或连接代次变化即时失效），常检从每帧约 3 次 PostgreSQL 查询降为缓存命中，在线状态维护移出网关主锁。配置 Redis 后网关跨副本协作：集群机器与系统组件心跳快照以 `yumme:gw:v1:machines:<nodeID>` / `syscomp:<nodeID>` 共享（90 秒 TTL 与进程内新鲜度窗口一致），本副本无该 worker 流的读请求改取 Redis 快照；`ConfigureClusterMachineBuild`、`ReadSystemComponentLogs`、`PruneBuildCache`、`TriggerPlatformUpgrade` RPC 与容器 Web 终端交互帧经节点专属 Pub/Sub 通道中继到持有该 worker mTLS 流的副本，证书 `Revoke` 与断连事件全集群广播；副本退出时的在线状态清理由 `connection_epoch` 原子检查守卫（不误清接管后的新流），Redis 短暂中断后自动重订阅。远程 MCP 的 `sdk.Server` 与 Streamable HTTP 处理器在启动时单例构建，每请求身份经 `context.Context` 传入工具处理器，不再按请求重建工具 schema。调用示例见 [README](../README.md) 与 [身份接入](operations.md#身份接入)。

## 7. 前端技术选型

生产界面位于 `web/`，由 React 19、TypeScript 与 Vite 构建为 SPA。Go 发行件内嵌 `internal/controlplane/webui/dist/` 构建产物（该目录仅在 Git 中保留 `placeholder.txt` 以满足 `//go:embed dist`，实际静态资源由 `make web-build` 生成），并通过 Vite 8 / Rolldown 的 `codeSplitting.groups` 将大依赖按 `vendor-react`、`vendor-tanstack`、`vendor-radix`、`vendor-charts`、`vendor-rpc` 拆包，首屏入口 chunk 控制在百 KB 级且无超大包告警。样式基于 Tailwind CSS 4 与深 / 浅双主题 OKLCH 语义变量，与官网（`yumme-website`）视觉语言统一：默认深色 Cool Slate / Deep Graphite 画布配 Signal Emerald（`#10b981`）主强调色，浅色 Cool Mineral Paper 配 Deep Emerald（`#059669`），含状态面/边框、`--log-surface` 日志区与 `--chart-limit` 限额参考线；品牌标识复用官网 Y 形节点拓扑图 SVG（`BrandLogo` 组件与 `favicon.svg`），字体采用本地打包的 `@fontsource/ibm-plex-sans`（400–700）与 `@fontsource/jetbrains-mono`（400–600）latin 子集（中文回退系统无衬线字体），零外部字体请求（离线与国内网络不依赖 Google Fonts）；控件采用入库的 shadcn/ui（Radix，含 `dialog`、`dropdown-menu`、`popover`、`select`、`switch`、`tabs`、`tooltip`、`skeleton`、`separator`、`sonner`）、Lucide 图标和 Recharts 图表（图表主题通过组件根 CSS 变量注入，不注入内联 `<style>`）。运行观测的容器 Web 终端基于 `@xterm/xterm` 与 `@xterm/addon-fit`：终端样式以静态 CSS import 进 Vite 样式包，不注入内联 `<style>`，维持严格 CSP。路由、服务端状态、表格和表单分别使用 TanStack Router（查询参数采用扁平 `URLSearchParams` 编解码，避免 64 位数字 ID 被 JSON 加引号）、Query、Table、Form，表单校验使用 Zod。依赖实际版本见 [package.json](../web/package.json)。

控制面静态托管响应头保持严格 `script-src 'self'`、`object-src 'none'`、`frame-ancestors 'none'`，并允许 `style-src 'self' 'unsafe-inline'` 以兼容 Radix Popper 定位样式。主题经零内联脚本的静态脚本 `/theme-init.js`（`web/public/theme-init.js`，随 SPA 静态资源托管）在首帧渲染前设置 `<html>` 的 `data-theme`，实现零闪烁初始化，不放宽 CSP。

普通产品入口从工作空间应用列表（消费控制面 BFF 按权限裁剪后的运行摘要）进入应用详情；独立管理路由（全局管理、工作空间管理、个人账户）采用统一左侧分组导航减少作用域混淆，`lg` 以下窄屏分段导航、应用详情上下文导航（`.context-nav`）与监控时间窗口选择条（`TabsList`）均支持自动换行展示全部入口，禁止通过隐藏滚动条横向裁切。应用详情使用 44px 附着上下文导航条与 `AppIdentityHeader`，将「部署与运行」拆分为 `/deployments`（运行观测）、`/deployments/releases`（发布记录）与 `/deployments/runtime-config`（运行配置）子视图，并将部署新版本及轻量创建操作收口为聚焦 Modal；顶栏提供交互式面包屑切换与 `⌘K` 快速跳转面板。查询键包含当前作用域，变更后刷新相关列表和详情，授权失败按服务端状态呈现。界面使用中文、默认深色并支持深色 / 浅色 / 跟随系统三态主题切换（偏好持久化于 `localStorage["yumme:theme"]`，顶栏与登录页提供切换入口）及语义色彩，适应窄屏（E2E `layout-checks.ts` 在 `375 / 768 / 1024 / 1440` 四档校验页面及全部 `<nav>` 容器无横向溢出或内部裁切）并保留键盘导航。

## 8. 测试与验证入口

| 层级 | 验证内容 | 入口 |
| --- | --- | --- |
| 领域与协议 | 授权与跨作用域拒绝、源码校验与对象存储超时/并发连接池隔离（`internal/domains/source/resilience_test.go`）、任务重投与过期代次、发布冲突、应用删除与卷确认、直接镜像发布、Git 源码构建与 Webhook 验签、模板目录部署配置生成与 `TCP` / 附加端口运行配置校验、声明式模板库的规范校验与数据库持久化（`ValidateTemplate` 可部署性不变量、YAML/JSON 解析、内置模板启动幂等播种不覆盖运营者修改、`FOR UPDATE` 乐观锁冲突、内置模板不可删/可重置与 `catalog.template.*` 审计）、应用多副本范围与 RWO 强制单副本 fail-closed 校验（`TestValidateReplicasRangeAccepted` / `TestValidateVolumesRequireSingleReplica` / `TestApplyRejectsMultiReplicaWithVolumes`）、平台解析与产物/节点平台匹配及按架构构建路由（`internal/lib/platform`、`TestResolvePlatformFollowsNodeArch`、`TestBuildPoolAcquireForPlatformRoutesByArchitecture`）、运行观察心跳与序号冲突回执、终端桥接与 `kubeexec` 归属拒绝、并发构建的应用互斥与排队收敛（`SUPERSEDED` / `APP_BUSY`）、多 worker 迟到绑定与多认领、BuildKit 池缓存亲和粘性调度、心跳自动容量同步与集群机器构建配置（mTLS 转发与最小 `nodes:patch`，DEDICATED 同 patch 写标签与污点）、BuildKit 缓存清理的 `buildctl prune` 释放字节解析与逐目标容错、平台自升级的迁移 Job 失败中止不动 Deployment 与版本标签/镜像前缀校验（`internal/infra/workerexec`、`internal/transport/platform_ops.go` 与 worker 网关/客户端 `platformops`）、历史发布 ConfigMap/Secret 保留窗口回收与受保护对象核验（`TestPruneOldReleasesRetainsRecentHistoryAndProtectedObjects`）、构建 Job TTL 与认证 Secret 的 Job OwnerReference 级联（`TestBuildRunSetsJobTTLAndRecreatesSecretWithJobOwnerReference`）、应用清理每批单次代次守卫与有界并发删除（`TestApplicationCleanupChecksLeaseOncePerBatchAndToleratesNotFound`、`TestRemoveCleanupTargetsRunsDeletesConcurrently`）、镜像产物引用核验回收（保留窗口、引用保护、共享 digest 只改行、删除器失败重试与 405 跳过，`internal/domains/build/gc_test.go`）与 `registryclient.DeleteManifest` 的 digest 固定引用 / 404 幂等 / 405 归类语义、数据库备份与恢复的策略生命周期（乐观版本锁冲突、cron 最小 15 分钟间隔校验、`runtime:read`/`runtime:write` 边界）、手动备份传输与保留修剪、恢复确认名与应用名强校验、调度推进 / 陈旧收敛 / 认领物化失败与传输令牌拒绝（`internal/lib/cronexpr`、`internal/domains/backup/service_test.go`）、备份 Job 双容器规格 / 三引擎命令 / CA 挂载 / 非法规格拒绝 / 失败日志尾部与超时（`internal/infra/kube/backup_test.go`）、helper 镜像解析与任务结果映射（`internal/infra/workerexec/backup_test.go`）、备份 RPC 生命周期 / 授权路由凭据拒绝 / 用户下载处理器（`internal/transport/backup_test.go`）、授权跨副本咨询锁串行化、Redis 后台循环租约互斥与交接、worker 网关跨副本快照/RPC/终端中继（含 Redis 未配置时回退单副本行为）、发布/恢复退避与 Git Webhook 频控跨副本共享、`/readyz` 排空与依赖探测、worker 服务端证书热重载（保留最后可用证书）与 1–8 张 CA bundle 滚动轮换 | `go test ./...`、`make integration-test` |
| 对象存储适配 | `S3` 与内存实现共用的 12 项契约（往返、分片边界、服务端复制、分页列表、遍历期间删除、取消与失败不留对象、可用性检查）；配置校验、启动失败原因、错误不泄露端点与凭据。默认的 `go test` 跑内存实现和 httptest 假服务，跳过真实存储 | 设置 `TEST_OBJECT_STORE_ENDPOINT`、`_BUCKET`、`_ACCESS_KEY`、`_SECRET_KEY` 后运行 `go test ./internal/infra/objectstore/`；`make integration-test` 已带 compose 的 RustFS |
| 字段加密 | 工作空间数据密钥封装与实例 HKDF 派生密钥的用途隔离；可空密文列的 NULL 互转、清空不依赖密钥、失败关闭；账号联系方式的规范化、加密落库、邮箱唯一、令牌身份拒绝与审计不含明文 | `go test ./internal/lib/security/ ./internal/infra/store/ ./internal/domains/identity/`（后两个需要 `TEST_DATABASE_URL`） |
| 前端 | `make check-web-controls` 静态检查控件规范与导航防裁切；Vitest 覆盖权限导航、状态与表单、跟随筛选与编辑闭环、全局管理应用模板页（浏览与分类过滤、新建/编辑规范提交载荷、启停与重置/删除按钮分流）、数据库备份与恢复页（不支持模板的降级展示、策略保存载荷、立即备份、恢复确认名与应用名强校验与删除二次确认）；Playwright 6 组全链路含 `375/768/1024/1440` 四档 `<nav>` 防裁切检查及 OAuth 流程 | `make check-web-controls`、`pnpm --dir web test --run`、`pnpm --dir web test:e2e` |
| 发行件 | 生成接口与 SPA、统一 `internal/lib/buildinfo` 版本注入（`--version` / `version`）、检查不同二进制依赖、多阶段 Dockerfiles（`worker.Dockerfile` 内置 `buildctl` 与固定校验 Railpack v0.43.0）、免 `git clone` 单行远程全容器化 k3s 单机一键安装（自动拉取 Release 清单包 `yumme-deploy-<tag>.tar.gz` 与 SHA-256 校验，含 `2c4g`/`standard` 两档、内置可关闭轻量仓库与国内外分流，可选 `--data-dir` 数据盘路径：默认 `/var/lib/rancher/k3s`，自定义时 k3s 运行态落 `<path>/k3s`、全部持久卷落 `<path>/storage`，交互终端主动询问且 `--dry-run --json` 反馈 `data_dir`/`k3s_data_dir`/`storage_path`）、免克隆 AI 友好 `join.sh` 脚本（同样支持可选 `--data-dir`）与 GitHub Actions CI/Release（`ci.yml` 在 `main` 推送通过后自动推送多架构 GHCR 镜像；`release.yml` 发布 `yumme` CLI、`yumme-deploy-<tag>.tar.gz` 清单包与多架构 GHCR 服务端/worker 镜像，不再提供服务端/worker 裸二进制，见 [GitHub CI/CD 接入指南](github-ci-cd.md)）工作流 | `make generate`、`make web-build`、`make check-binary-deps`、`make smoke`、`cat scripts/install.sh \| bash -s -- --dry-run --json`、`cat scripts/join.sh \| bash -s -- --dry-run --json`、[All-in-One 部署指南](../deploy/all-in-one/README.md)、[CHANGELOG](../CHANGELOG.md) |
| 本机开发环境 | 一键启动脚本：首次初始化、重复运行不重建、迁移基线变化后重建专用库、重置；在 macOS 自带的 bash 3.2 下运行。脚本没有自动化测试，修改后手动执行上述场景 | `make dev`、`scripts/dev.sh prepare`、`scripts/dev.sh reset` |
| 隔离运行环境 | Linux/AMD64 的 Dockerfile 与 Railpack 构建→仓库→HTTPS；运行日志、监控、断线、回滚、隔离、停启保卷和确认删卷；备份及恢复 | [部署注意事项与当前限制](operations.md#7-部署注意事项与当前限制) |

文档与实现更新约定见 [AGENTS.md](../AGENTS.md#产品与技术文档)（实机验收记录不提交至仓库）。
