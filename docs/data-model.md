# Yumme 数据字典

[Goose 空库基线](../migrations/01_init.sql) 定义 **43 张业务表、652 列**（含 10 个 `encrypted_*` `TEXT` 密文列，0 个物理外键）。另有迁移记录表 `goose_db_version`。本页列出每个字段的业务含义、可空性和默认值，表间关联见 [ER 图](data-model-er.md)，读写和生命周期见[技术文档](technical.md)。

所有业务表以自增 `BIGINT id` 为主键。领域服务在事务内验证引用、归属、状态和并发条件，数据库不建外键。表内列出主键之外的唯一约束和索引，部分索引的条件限定被索引的行。完整检查约束以空库基线为准。`—` 表示未声明默认值。机器写入允许操作者为空。`audit_events`、`oauth_sessions`、`oidc_identity_bindings` 只有 `id` 和 `created_at` 两个公共字段。

创建应用可以早于环境配置。启用环境后才有真实部署。运行配置版本、发布代次和状态都按 `application_deployments.id` 区分，同名重建会取得新 ID。历史记录保留原部署身份，禁止用新部署接管旧记录。日志与指标由观测存储管理，归档和备份负载位于对象存储。

| 领域 | 业务表 |
| --- | --- |
| 身份与授权 | [`users`](#users)、[`access_tokens`](#access_tokens)、[`one_time_tokens`](#one_time_tokens)、[`idempotency_keys`](#idempotency_keys)、[`oauth_clients`](#oauth_clients)、[`oauth_grants`](#oauth_grants)、[`oauth_sessions`](#oauth_sessions)、[`oidc_providers`](#oidc_providers)、[`oidc_identity_bindings`](#oidc_identity_bindings)、[`user_totp_credentials`](#user_totp_credentials) |
| 审计与运行时设置 | [`audit_events`](#audit_events)、[`settings`](#settings) |
| 空间、应用与清理 | [`workspaces`](#workspaces)、[`workspace_members`](#workspace_members)、[`applications`](#applications)、[`application_members`](#application_members)、[`application_cleanup_jobs`](#application_cleanup_jobs)、[`shared_variables`](#shared_variables) |
| 集群、仓库与证书 | [`clusters`](#clusters)、[`registries`](#registries)、[`worker_certificates`](#worker_certificates) |
| 源码与构建 | [`source_snapshots`](#source_snapshots)、[`application_git_sources`](#application_git_sources)、[`build_config_revisions`](#build_config_revisions)、[`application_build_secrets`](#application_build_secrets)、[`builds`](#builds)、[`build_attempts`](#build_attempts) |
| 环境与部署绑定 | [`environments`](#environments)、[`environment_clusters`](#environment_clusters)、[`application_environments`](#application_environments)、[`application_deployments`](#application_deployments) |
| 运行配置、发布与状态 | [`runtime_config_revisions`](#runtime_config_revisions)、[`application_releases`](#application_releases)、[`application_domain_claims`](#application_domain_claims)、[`deployment_operations`](#deployment_operations)、[`application_runtime_states`](#application_runtime_states) |
| 模板与数据库备份 | [`catalog_templates`](#catalog_templates)、[`storage_targets`](#storage_targets)、[`database_backup_policies`](#database_backup_policies)、[`database_backups`](#database_backups)、[`database_restores`](#database_restores) |
| 通知中心 | [`notification_channels`](#notification_channels)、[`notification_deliveries`](#notification_deliveries) |

## 身份与授权

### users

每个账号一行。共 13 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 账号身份，授权和所有主体关联的数字主键 |
| `username` | TEXT | 否 | — | 规范化的唯一登录名 |
| `password_hash` | TEXT | 是 | — | 登录密码哈希，未设密时为空 |
| `status` | TEXT | 否 | `'ACTIVE'` | 账号启用或停用，实时鉴权 |
| `auth_version` | BIGINT | 否 | `1` | 账号凭证世代，改密等操作使旧凭证失效 |
| `instance_admin` | BOOLEAN | 否 | `false` | 全局管理员资格，保护最后一位管理员 |
| `totp_enabled` | BOOLEAN | 否 | `false` | 轻量 2FA 启用标记；TOTP 密钥存放在 `user_totp_credentials`，避免每次 `Access.Refresh` 解密开销 |
| `email` | TEXT | 是 | — | 加密邮箱，支持等值匹配与唯一约束 |
| `phone` | TEXT | 是 | — | 可选加密电话，个人资料读写 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_users_email` | `UNIQUE (email)` |
| `uk_users_username` | `UNIQUE (username)` |

### access_tokens

每个个人访问令牌一行。共 13 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `user_id` | BIGINT | 否 | — | 令牌归属人 |
| `name` | TEXT | 否 | — | 用户识别令牌的备注名 |
| `token_hash` | TEXT | 否 | — | 凭据摘要，认证按其查找 |
| `auth_version` | BIGINT | 否 | — | 签发时账号凭证世代，对照用户当前值 |
| `scopes` | JSONB | 否 | `'["workspace:read","app:read"]'` | 规范化层级权限范围数组（非空），实际权限与账户角色取交集 |
| `expires_at` | TIMESTAMPTZ | 否 | — | 令牌失效时间 |
| `revoked_at` | TIMESTAMPTZ | 是 | — | 单独撤销时间 |
| `last_used_at` | TIMESTAMPTZ | 是 | — | 最近使用时间，供个人连接管理 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_access_tokens_token_hash` | `UNIQUE (token_hash)` |
| `idx_access_tokens_user_created` | `(user_id, created_at DESC, id)` |

### one_time_tokens

每次激活、重置或注册授权一行。共 11 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `purpose` | TEXT | 否 | — | 区分激活、重置、worker 注册 |
| `target_id` | BIGINT | 否 | — | 由用途决定指向用户或集群 |
| `token_hash` | TEXT | 否 | — | 按摘要定位一次性授权 |
| `expires_at` | TIMESTAMPTZ | 否 | — | 兑换期限与过期清理 |
| `consumed_at` | TIMESTAMPTZ | 是 | — | 注册令牌消费时间，账号兑换路径直接删行 |
| `revoked_at` | TIMESTAMPTZ | 是 | — | 重发时废弃旧令牌，阻断重复兑换 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_one_time_tokens_token_hash` | `UNIQUE (token_hash)` |
| `idx_one_time_tokens_expiry` | `(expires_at)` |
| `idx_one_time_tokens_target` | `(purpose, target_id, created_at DESC)` |

### idempotency_keys

每个有期限的写请求结果一行。共 12 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | `0` | 请求的空间范围，0 表示实例级 |
| `actor_id` | BIGINT | 否 | — | 请求者，参与唯一键 |
| `action` | TEXT | 否 | — | 操作类型，部分路径拼入应用与部署范围 |
| `key` | TEXT | 否 | — | 原始请求键，按 UTF-8 计 1～128 字节 |
| `fingerprint` | TEXT | 否 | — | 辨别同键不同载荷 |
| `result_id` | BIGINT | 否 | — | 回读结果行，具体表由操作决定 |
| `expires_at` | TIMESTAMPTZ | 否 | — | 超期后允许复用，支持后台清理 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_idempotency_keys_business_key` | `UNIQUE (workspace_id, actor_id, action, key)` |
| `idx_idempotency_keys_expiry` | `(expires_at)` |

### oauth_clients

每个 OAuth 客户端一行。共 12 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `client_id` | TEXT | 否 | — | OAuth 协议中客户端公开使用的字符串标识 |
| `name` | TEXT | 否 | — | 授权页与管理列表展示名 |
| `source` | TEXT | 否 | — | 手动或 CIMD，控制动态扩展及清理 |
| `redirect_uris` | JSONB | 否 | — | 允许的回调地址 |
| `scopes` | JSONB | 否 | — | 允许申请的权限范围 |
| `resources` | JSONB | 否 | — | 允许的目标资源集合 |
| `active` | BOOLEAN | 否 | `true` | 停用时撤销相关授权和会话 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 登记时间，动态客户端清理条件 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_oauth_clients_client_id` | `UNIQUE (client_id)` |

### oauth_grants

每次用户授权一行。共 12 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `user_id` | BIGINT | 否 | — | 同意授权的用户 |
| `oauth_client_id` | BIGINT | 否 | — | 关联 oauth_clients.id 的内部行号 |
| `resource` | TEXT | 否 | — | 本次授权的具体受众 |
| `scopes` | JSONB | 否 | — | 实际授予的层级权限范围与可选 `offline_access`（非空数组） |
| `auth_version` | BIGINT | 否 | — | 授权时用户凭证世代 |
| `expires_at` | TIMESTAMPTZ | 否 | — | 授权绝对期限 |
| `revoked_at` | TIMESTAMPTZ | 是 | — | 用户或管理端撤销时间 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `idx_oauth_grants_client` | `(oauth_client_id)` |
| `idx_oauth_grants_owner` | `(user_id, created_at DESC, id)` |

### oauth_sessions

每个协议凭证或 PKCE 记录一行。共 8 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `kind` | TEXT | 否 | — | 区分 code、access、refresh、pkce |
| `signature` | TEXT | 否 | — | 协议库提供的查询标识，与 kind 联合唯一 |
| `grant_id` | BIGINT | 否 | — | 关联授权，支持整组撤销 |
| `payload` | JSONB | 否 | — | 重建协议请求的序列化内容 |
| `active` | BOOLEAN | 否 | `true` | 单个协议记录是否有效，支持消费与撤销 |
| `expires_at` | TIMESTAMPTZ | 否 | — | 后台过期裁剪的时间依据 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_oauth_sessions_business_key` | `UNIQUE (kind, signature)` |
| `idx_oauth_sessions_expiry` | `(expires_at)` |
| `idx_oauth_sessions_grant` | `(grant_id, kind)` |

### oidc_providers

每个外部身份源一行。共 13 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `name` | TEXT | 否 | — | 稳定的登录入口名与密文绑定标识 |
| `display_name` | TEXT | 否 | — | 登录页展示名 |
| `issuer` | TEXT | 否 | — | 身份签发方地址 |
| `client_id` | TEXT | 否 | — | 本系统在外部身份源注册的客户端标识 |
| `encrypted_client_secret` | TEXT | 否 | — | 与外部身份源通信所用的客户端密文 |
| `scopes` | JSONB | 否 | `'["openid", "profile", "email"]'` | 请求的身份信息范围 |
| `enabled` | BOOLEAN | 否 | `true` | 是否开放登录 |
| `auto_provision` | BOOLEAN | 否 | `false` | 允许首次登录自动建户 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_oidc_providers_issuer` | `UNIQUE (issuer)` |
| `uk_oidc_providers_name` | `UNIQUE (name)` |

### oidc_identity_bindings

每个外部身份到本地账号的映射一行。共 6 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `bound_provider_id` | BIGINT | 是 | — | 建立绑定时的身份源 ID，登录匹配使用 issuer 和 subject |
| `issuer` | TEXT | 否 | — | 签发方身份，删除提供方后仍保留 |
| `subject` | TEXT | 否 | — | 签发方下的唯一主体标识 |
| `user_id` | BIGINT | 否 | — | 映射到本地用户 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_oidc_identity_bindings_business_key` | `UNIQUE (issuer, subject)` |
| `idx_oidc_identity_bindings_user` | `(user_id)` |

### user_totp_credentials

每个用户至多一条 TOTP 双因素认证凭据。`pending_expires_at` 与 `confirmed_at` 互斥且恰有一项非空。共 11 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `user_id` | BIGINT | 否 | — | 所属账号 ID（`> 0`） |
| `encrypted_secret` | TEXT | 否 | — | Base32 TOTP 密钥的 AES-256-GCM 密文（`ENC(v1.…)`，长度 48～87428） |
| `credential_version` | BIGINT | 否 | `1` | 凭据版本号（`>= 1`） |
| `pending_expires_at` | TIMESTAMPTZ | 是 | — | 待确认绑定过期时间，与 `confirmed_at` 互斥 |
| `confirmed_at` | TIMESTAMPTZ | 是 | — | 已确认生效时间，与 `pending_expires_at` 互斥 |
| `last_used_step` | BIGINT | 否 | `0` | 最近成功匹配的时间步（`>= 0`），防止一次性验证码重放 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_user_totp_credentials_user_id` | `UNIQUE (user_id)` |

## 审计与实例设置

### audit_events

每个可追踪动作一行。共 11 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 是 | — | 空间审计可见范围，实例事件为空 |
| `application_id` | BIGINT | 是 | — | 应用上下文 |
| `actor_id` | BIGINT | 是 | — | 真实操作用户，系统动作可空 |
| `action` | TEXT | 否 | — | 业务动作，兼作筛选和去重条件 |
| `object_type` | TEXT | 否 | — | 目标资源类型 |
| `object_id` | TEXT | 否 | — | 资源标识，允许非数值业务键 |
| `result` | TEXT | 否 | — | 操作结果，终端会话也记录不同结局 |
| `metadata` | JSONB | 否 | `'{}'` | 可公开的结构化补充信息 |
| `trace_id` | TEXT | 否 | `''` | 关联请求、日志与追踪，支持过滤 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 审计发生时间、排序、游标和留存裁剪 |

| 约束或索引 | 定义 |
| --- | --- |
| `idx_audit_events_actor_created` | `(actor_id, created_at DESC, id) WHERE (actor_id IS NOT NULL)` |
| `idx_audit_events_created` | `(created_at DESC, id DESC)` |
| `idx_audit_events_workspace_created` | `(workspace_id, created_at DESC, id) WHERE (workspace_id IS NOT NULL)` |

### settings

统一运行时设置表，按 `(scope_type, scope_id, setting_key)` 逐行存储。`INSTANCE` 行固定 `scope_id = 0`（当前键：`audit.retention_days`、`auth.oauth_enabled`、`auth.oauth_offline_max_days`）；`WORKSPACE` 行以 `scope_id = workspaces.id` 稀疏存储工作空间覆盖项（删除即恢复跟随全局），避免可空唯一键的方言差异。共 10 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `scope_type` | TEXT | 否 | — | 作用域类型：`INSTANCE` 或 `WORKSPACE` |
| `scope_id` | BIGINT | 否 | `0` | 作用域 ID；`INSTANCE` 固定为 `0`，`WORKSPACE` 为 `workspaces.id`（`> 0`） |
| `setting_key` | TEXT | 否 | — | 配置键（非空且最长 128 字符），如 `audit.retention_days`（1～36500）、`auth.oauth_enabled`（`true`/`false`）、`auth.oauth_offline_max_days`（1～30） |
| `value` | TEXT | 否 | — | 配置值文本（最长 4096 字符），由应用层按配置键严格校验并解析 |
| `revision` | BIGINT | 否 | `1` | 并发修改检测（按作用域维护修订号） |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_settings_scope_key` | `UNIQUE (scope_type, scope_id, setting_key)` |

## 空间、应用与清理

### workspaces

每个工作空间一行。共 10 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `name` | TEXT | 否 | — | 允许修改的空间显示名 |
| `slug` | TEXT | 否 | — | 工作空间的稳定标识，用于 URL 和命名空间，最长 30 位 |
| `description` | TEXT | 否 | `''` | 空间说明 |
| `status` | TEXT | 否 | `'ACTIVE'` | 活跃或归档，控制访问和新增 |
| `revision` | BIGINT | 否 | `1` | 修改和归档的乐观锁 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_workspaces_slug` | `UNIQUE (slug)` |

### workspace_members

每个空间用户组合一行。共 8 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 成员所属空间 |
| `user_id` | BIGINT | 否 | — | 成员账号 |
| `role` | TEXT | 否 | — | 空间管理员或普通成员，约束最后一位管理员 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_workspace_members_business_key` | `UNIQUE (workspace_id, user_id)` |
| `idx_workspace_members_user` | `(user_id, workspace_id)` |

### applications

每个应用一行。共 12 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 所属空间，限定名称唯一范围 |
| `name` | TEXT | 否 | — | 应用名及资源命名前缀，最长 30 位，回收结束后才可重用 |
| `description` | TEXT | 否 | `''` | 可编辑说明 |
| `deploy_mode` | TEXT | 否 | `'SOURCE'` | 创建模式，影响入口与可用操作 |
| `template_slug` | TEXT | 否 | `''` | 模板应用引用的 catalog_templates.slug，关联仍在用的模板时禁止删除模板 |
| `status` | TEXT | 否 | `'ACTIVE'` | 活跃、已归档、已删除，控制名称复用 |
| `revision` | BIGINT | 否 | `1` | 编辑、归档和删除并发保护 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `idx_applications_workspace_created` | `(workspace_id, created_at DESC, id)` |
| `uk_applications_reserved_name` | `UNIQUE (workspace_id, name) WHERE (status = ANY (ARRAY['ACTIVE', 'ARCHIVED']))` |

### application_members

每个应用用户授权一行。共 9 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 空间授权范围与批量撤权条件 |
| `application_id` | BIGINT | 否 | — | 获授权应用 |
| `user_id` | BIGINT | 否 | — | 被授权的空间成员 |
| `role` | TEXT | 否 | — | 该应用内维护、开发或只读权限 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_application_members_business_key` | `UNIQUE (application_id, user_id)` |
| `idx_application_members_user` | `(user_id, workspace_id, application_id)` |
| `idx_application_members_workspace_member` | `(workspace_id, user_id)` |

### application_cleanup_jobs

单部署一条任务，整应用按涉及的集群各一条任务。共 16 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 空间归属，未完成任务阻止归档 |
| `application_id` | BIGINT | 否 | — | 清理对象的应用 |
| `deployment_id` | BIGINT | 是 | — | 单部署清理的目标 ID。整应用清理为空，按应用和集群去重 |
| `cluster_id` | BIGINT | 否 | — | 负责执行任务的集群 |
| `cluster_uid` | TEXT | 否 | `''` | 冻结的实际集群身份，防止错误接管 |
| `delete_volumes` | BOOLEAN | 否 | `false` | 是否已确认清理持久卷 |
| `state` | TEXT | 否 | `'PENDING'` | PENDING、WAITING_VOLUMES 或 FAILED，完成后移除任务 |
| `error_code` | TEXT | 否 | `''` | 清理失败类型与重试提示 |
| `lease_revision` | BIGINT | 否 | `0` | 每次领取递增，防止旧回执覆盖 |
| `connection_epoch` | BIGINT | 否 | `0` | 领取时的连接代次，拒收旧连接回执 |
| `lease_until` | TIMESTAMPTZ | 否 | `now()` | 租约失效时间及重试调度 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 最初申请人，异步完成时用于审计 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `idx_application_cleanup_jobs_dispatch` | `(cluster_id, state, lease_until, id)` |
| `idx_application_cleanup_jobs_workspace` | `(workspace_id, state)` |
| `uk_application_cleanup_jobs_cluster` | `UNIQUE (application_id, cluster_id) WHERE (deployment_id IS NULL)` |
| `uk_application_cleanup_jobs_slot` | `UNIQUE (deployment_id) WHERE (deployment_id IS NOT NULL)` |

### shared_variables

实例级或工作空间级共享变量，支持按环境（`environment_id > 0`）覆盖；敏感值仅存密文（`plain_value` 保持 `''`），并支持按 `consumer_scope_mode` 与 `allowed_target_ids` 显式授权消费方。共 16 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `scope_type` | TEXT | 否 | — | 作用域类型：`INSTANCE` 或 `WORKSPACE` |
| `scope_id` | BIGINT | 否 | `0` | `INSTANCE` 固定为 `0`，`WORKSPACE` 为 `workspaces.id`（`> 0`） |
| `environment_id` | BIGINT | 否 | `0` | `0` 表示全环境通用值，`> 0` 表示指定环境覆盖 |
| `name` | TEXT | 否 | — | 变量名（匹配 `^[A-Za-z_][A-Za-z0-9_]{0,127}$`） |
| `sensitive` | BOOLEAN | 否 | — | 是否为敏感变量（决定明文/密文列互斥） |
| `plain_value` | TEXT | 否 | `''` | 非敏感变量明文值；敏感变量固定为空串 |
| `encrypted_value` | TEXT | 是 | — | 敏感变量 AES-256-GCM 密文（`ENC(v1.…)`，长度 48～87428）；非敏感为 NULL |
| `consumer_scope_mode` | TEXT | 否 | — | 消费授权模式：非敏感固定 `ALL`；`INSTANCE` 敏感允许 `ALL`/`SELECTED_WORKSPACES`/`SELECTED_APPS`；`WORKSPACE` 敏感允许 `ALL`/`SELECTED_APPS` |
| `allowed_target_ids` | JSONB | 否 | `'[]'` | 受限授权时的目标空间或应用 ID 数组 |
| `description` | TEXT | 否 | `''` | 变量用途说明 |
| `revision` | BIGINT | 否 | `1` | 并发修改乐观锁版本号（`>= 1`） |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_shared_variables_scope_env_name` | `UNIQUE (scope_type, scope_id, environment_id, name)` |
| `idx_shared_variables_lookup` | `(scope_type, scope_id, environment_id, id)` |

## 集群、仓库与证书

### clusters

每个集群登记和最近连接状态一行。共 24 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `name` | TEXT | 否 | — | 管理员显示名 |
| `worker_id` | TEXT | 否 | — | worker 注册身份，唯一 |
| `status` | TEXT | 否 | `'ACTIVE'` | 启用、排空或停用 |
| `cluster_uid` | TEXT | 否 | `''` | worker 实际连接的集群 UID |
| `os` | TEXT | 否 | `''` | 执行平台操作系统 |
| `arch` | TEXT | 否 | `''` | 调度与镜像架构匹配 |
| `connected_at` | TIMESTAMPTZ | 是 | — | 当前或最近连接建立时间 |
| `last_seen` | TIMESTAMPTZ | 是 | — | 心跳新鲜度与可用性 |
| `build_ready` | BOOLEAN | 否 | `false` | 能否承接构建 |
| `runtime_ready` | BOOLEAN | 否 | `false` | 能否承接运行任务 |
| `ingress_ready` | BOOLEAN | 否 | `false` | 入口能力，对 HTTP 有意义 |
| `metrics_ready` | BOOLEAN | 否 | `false` | 指标能力与资格检查 |
| `readiness_reason` | TEXT | 否 | `''` | 就绪诊断信息 |
| `capacity` | INTEGER | 否 | `1` | 手动配置的容量 |
| `concurrency_mode` | TEXT | 否 | `'AUTO'` | 自动或手动容量选择 |
| `auto_capacity` | INTEGER | 否 | `1` | worker 推导的并发容量 |
| `revision` | BIGINT | 否 | `1` | 管理配置的并发版本 |
| `connection_epoch` | BIGINT | 否 | `0` | 连接递增代次，隔离旧会话 |
| `connection_owner` | TEXT | 否 | `''` | 当前连接所属控制面进程 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_clusters_worker_id` | `UNIQUE (worker_id)` |

### registries

每个镜像仓库一行。共 17 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `name` | TEXT | 否 | — | 仓库显示名 |
| `url` | TEXT | 否 | — | 仓库源地址及凭据目标验证 |
| `provider` | TEXT | 否 | `'CUSTOM'` | 仓库类型：`BUILTIN`、`DOCKER_HUB`、`GHCR`、`HARBOR`、`ACR`、`CUSTOM`；与 `is_builtin` 由 CHECK 约束保持同步 |
| `is_builtin` | BOOLEAN | 否 | `false` | 是否为平台内置托管仓库（等价于 `provider = 'BUILTIN'`） |
| `cache_mode` | TEXT | 否 | `'off'` | 路由到此仓库的 BuildKit 缓存模式：`off`、`min`、`max` |
| `repository_prefix` | TEXT | 否 | `''` | 仓库级路径，与环境前缀拼接 |
| `username` | TEXT | 否 | `''` | 可选认证用户 |
| `encrypted_password` | TEXT | 是 | — | 仓库访问口令密文 |
| `status` | TEXT | 否 | `'ACTIVE'` | 是否允许使用 |
| `revision` | BIGINT | 否 | `1` | 当前配置版本 |
| `verified_at` | TIMESTAMPTZ | 是 | — | 验证成功时间 |
| `verified_revision` | BIGINT | 是 | — | 实际通过验证的配置版本 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

### worker_certificates

每张已签发的 worker 证书一行。共 13 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `serial` | TEXT | 否 | — | 证书序列号，用于查验和撤销 |
| `cluster_id` | BIGINT | 否 | — | 签发给哪个集群，每集群最多一张未撤销证书 |
| `worker_id` | TEXT | 否 | — | 签发时绑定的 worker 身份 |
| `certificate_sha256` | TEXT | 否 | — | 证书整体指纹，用于实际身份核验 |
| `not_before` | TIMESTAMPTZ | 否 | — | 有效期起点 |
| `not_after` | TIMESTAMPTZ | 否 | — | 有效期终点 |
| `revoked_at` | TIMESTAMPTZ | 是 | — | 吊销时间，参与有效证书唯一约束 |
| `rotated_from` | TEXT | 是 | — | 轮换前证书序列号，追溯链路 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_worker_certificates_certificate_sha256` | `UNIQUE (certificate_sha256)` |
| `uk_worker_certificates_serial` | `UNIQUE (serial)` |
| `idx_worker_certificates_cluster` | `(cluster_id, created_at DESC)` |
| `uk_worker_certificates_one_live_per_cluster` | `UNIQUE (cluster_id) WHERE (revoked_at IS NULL)` |

## 源码与构建

### source_snapshots

每个源码归档一行，涵盖上传、校验、可用及过期状态。共 18 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 上传的空间范围 |
| `application_id` | BIGINT | 否 | — | 所属源码应用 |
| `state` | TEXT | 否 | `'PENDING'` | 待上传、已接收、已验证或过期 |
| `storage_key` | TEXT | 否 | — | 对象存储定位符，校验后切换 |
| `sha256` | TEXT | 否 | — | 预期且验证通过的归档摘要 |
| `compressed_bytes` | BIGINT | 否 | — | 压缩大小，验收和限制 |
| `expanded_bytes` | BIGINT | 否 | `0` | 解压后的归档大小，检查配额 |
| `file_bytes` | BIGINT | 否 | `0` | 普通文件的字节合计 |
| `entry_count` | BIGINT | 否 | `0` | 条目数，过期清空清单后仍可保留统计 |
| `dockerfile` | TEXT | 否 | `''` | 上传指定及校验后的 Dockerfile 路径 |
| `entries` | JSONB | 否 | `'[]'` | 文件与目录清单，参与构建方式选择和 API 展示 |
| `expires_at` | TIMESTAMPTZ | 否 | — | 会话或已验证快照的清理期限 |
| `completed_at` | TIMESTAMPTZ | 是 | — | 通过验证时刻，当前受 READY 条件约束 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 上传者，上传会话加载明确校验身份 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_source_snapshots_storage_key` | `UNIQUE (storage_key)` |
| `idx_source_snapshots_application` | `(application_id, created_at DESC, id)` |
| `idx_source_snapshots_expiry` | `(expires_at) WHERE (state <> 'EXPIRED')` |

### application_git_sources

每个应用当前 Git 配置一行。共 17 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 配置归属空间和密文身份 |
| `application_id` | BIGINT | 否 | — | 每个应用唯一绑定 |
| `repo_url` | TEXT | 否 | — | 当前远端地址 |
| `branch` | TEXT | 否 | `'main'` | 默认拉取分支与事件过滤条件 |
| `username` | TEXT | 否 | `''` | 可选 Git 用户名 |
| `encrypted_token` | TEXT | 是 | — | Git 令牌密文。有值时使用 TOKEN 认证，空值表示 NONE |
| `auto_deploy` | BOOLEAN | 否 | `true` | 新触发构建默认是否自动部署 |
| `webhook_enabled` | BOOLEAN | 否 | `true` | 是否接收推送事件 |
| `webhook_token` | TEXT | 否 | — | Webhook 路由标识，用于定位配置 |
| `encrypted_webhook_secret` | TEXT | 否 | — | 独立的验签密钥密文 |
| `last_commit_sha` | TEXT | 否 | `''` | 最近触发提交，供配置页展示 |
| `last_triggered_at` | TIMESTAMPTZ | 是 | — | 最近触发时间 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建者，Webhook 触发身份的后备来源 |
| `updated_by` | BIGINT | 是 | — | 最近配置操作者，Webhook 首选触发身份 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_application_git_sources_application_id` | `UNIQUE (application_id)` |
| `uk_application_git_sources_webhook_token` | `UNIQUE (webhook_token)` |
| `idx_application_git_sources_workspace` | `(workspace_id, id)` |

### build_config_revisions

每次保存的构建配置一行。共 9 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 配置空间范围 |
| `application_id` | BIGINT | 否 | — | 版本所属应用 |
| `revision` | BIGINT | 否 | — | 应用内版本号，支持并发检测和历史读取 |
| `spec` | JSONB | 否 | — | 基础上下文、构建参数和密钥引用等 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_build_config_revisions_business_key` | `UNIQUE (application_id, revision)` |

### application_build_secrets

每个应用命名构建密钥一行。共 11 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 空间权限条件 |
| `application_id` | BIGINT | 否 | — | 密钥所属应用 |
| `name` | TEXT | 否 | — | 应用内唯一名称与构建可见标识 |
| `purpose` | TEXT | 否 | `''` | 用户填写的用途说明 |
| `encrypted_value` | TEXT | 否 | — | 加密保存的密钥内容 |
| `status` | TEXT | 否 | `'ACTIVE'` | 控制新构建解析密钥的资格 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_application_build_secrets_business_key` | `UNIQUE (application_id, name)` |
| `idx_application_build_secrets_application` | `(workspace_id, application_id, id)` |

### builds

每次构建请求及其唯一产物一行。共 41 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 构建所属空间 |
| `application_id` | BIGINT | 否 | — | 构建所属应用，队列按应用互斥 |
| `actor_id` | BIGINT | 否 | — | 实际发起人，用于重新鉴权和审计 |
| `actor_auth_version` | BIGINT | 否 | — | 自动发布复核发起人凭证世代 |
| `source_type` | TEXT | 否 | `'SNAPSHOT'` | 区分上传快照与 Git |
| `source_snapshot_id` | BIGINT | 是 | — | 快照来源标识，Git 为空 |
| `source_sha256` | TEXT | 否 | `''` | 冻结摘要，worker 下载授权核对 |
| `git_repo_url` | TEXT | 否 | `''` | 受理时的 Git 远端 |
| `git_branch` | TEXT | 否 | `''` | 受理时分支 |
| `git_commit_sha` | TEXT | 否 | `''` | 请求固定的提交，可留空 |
| `config_revision` | BIGINT | 否 | — | 快照或 Git 构建使用的已保存配置版本，0 表示未使用已保存配置 |
| `config_snapshot` | JSONB | 否 | — | 合入覆盖、方法和密钥引用后的实际构建参数 |
| `policy_revision` | BIGINT | 否 | — | 受理时使用的默认环境版本 |
| `cluster_id` | BIGINT | 是 | — | 实际执行集群，领取前可空 |
| `registry_id` | BIGINT | 否 | — | 输出仓库标识，供凭证解析和回收 |
| `repository` | TEXT | 否 | — | 冻结的镜像完整路径 |
| `platform` | TEXT | 否 | — | 镜像目标架构与可领取平台 |
| `claimed_cluster_name` | TEXT | 否 | `''` | worker 领取构建时冻结的集群显示名称 |
| `deployment_id` | BIGINT | 是 | — | 自动发布受理时确定的目标部署。仅构建时为空 |
| `auto_deploy_handled` | BOOLEAN | 否 | `false` | 自动发布已成功或已永久跳过，排除后续扫描 |
| `runtime_config_revision` | BIGINT | 是 | — | 非空表示申请自动发布，数值指向目标部署的已确认配置版本 |
| `expected_serving_release` | BIGINT | 是 | — | 受理时预期的服务中发布 |
| `expected_runtime_generation` | BIGINT | 是 | — | 预期运行代次，防止过期构建覆盖新部署 |
| `retry_of` | BIGINT | 是 | — | 本次重试对应的原构建 |
| `state` | TEXT | 否 | `'QUEUED'` | 构建执行状态与终态 |
| `stage` | TEXT | 否 | `''` | 细分执行阶段 |
| `desired_state` | TEXT | 否 | `'RUN'` | 期望运行或取消，可先于实际状态改变 |
| `stop_reason` | TEXT | 否 | `''` | 超时、替代或主动停止等原因 |
| `error_code` | TEXT | 否 | `''` | 执行失败分类 |
| `queue_reason` | TEXT | 否 | `''` | 排队等待原因 |
| `version` | BIGINT | 否 | `1` | 构建变化计数，对外展示 |
| `artifact_digest` | TEXT | 否 | `''` | 镜像内容摘要 |
| `artifact_state` | TEXT | 否 | `''` | 等待验证、已验证、残留、无效或已回收 |
| `artifact_verified_at` | TIMESTAMPTZ | 是 | — | 验证成功时间，也是自动发布资格条件 |
| `finished_at` | TIMESTAMPTZ | 是 | — | 构建终态时间 |
| `deadline_at` | TIMESTAMPTZ | 否 | — | 超时截止时间，供队列和执行方使用 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 构建队列、历史、保留排序和截止时间基准 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `idx_builds_active` | `(id) WHERE (state <> ALL (ARRAY['SUCCEEDED', 'FAILED', 'CANCELED', 'TIMED_OUT', 'LOST']))` |
| `idx_builds_application` | `(workspace_id, application_id, created_at DESC, id DESC)` |
| `idx_builds_autodeploy` | `(created_at, id) WHERE ((runtime_config_revision IS NOT NULL) AND (auto_deploy_handled = false) AND (state = 'SUCCEEDED') AND (artifact_state = 'VERIFIED') AND (artifact_verified_at IS NOT NULL))` |
| `idx_builds_cluster_active` | `(cluster_id, id) WHERE ((state <> ALL (ARRAY['SUCCEEDED', 'FAILED', 'CANCELED', 'TIMED_OUT'])) AND (cluster_id IS NOT NULL))` |
| `idx_builds_queue` | `(created_at, id) WHERE (state = 'QUEUED')` |
| `idx_builds_source_snapshot` | `(source_snapshot_id) WHERE (source_snapshot_id IS NOT NULL)` |
| `idx_builds_verifying` | `(id) WHERE (artifact_state = 'VERIFYING')` |

### build_attempts

每次实际领取构建后的调度记录一行。共 19 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 空间范围与回收检查 |
| `application_id` | BIGINT | 否 | — | 部分唯一约束保证同应用仅一个占用者 |
| `build_id` | BIGINT | 否 | — | 所属构建，唯一 |
| `cluster_id` | BIGINT | 否 | — | 实际占用容量的集群 |
| `worker_id` | TEXT | 否 | — | 认领 worker 身份 |
| `job_name` | TEXT | 否 | — | 重投时稳定的 Job 名 |
| `job_uid` | TEXT | 否 | `''` | 已观察的真实 Job 身份 |
| `event_seq` | BIGINT | 否 | `0` | 已确认事件序号 |
| `last_event_hash` | TEXT | 否 | `''` | 识别同序不同内容的重报 |
| `dispatch_count` | INTEGER | 否 | `0` | 首次派发及重投计数 |
| `next_dispatch_at` | TIMESTAMPTZ | 否 | `now()` | 下次可重投时间 |
| `last_event_at` | TIMESTAMPTZ | 是 | — | 最近一次执行事件，失联判定 |
| `reconciling_at` | TIMESTAMPTZ | 是 | — | 开始核对执行状态的时间 |
| `stopped_at` | TIMESTAMPTZ | 是 | — | 执行资源释放时间。空值表示仍占用应用的构建名额 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 领取时刻，失联判断和首次事件前的时间基准 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_build_attempts_build_id` | `UNIQUE (build_id)` |
| `uk_build_attempts_job_name` | `UNIQUE (job_name)` |
| `idx_build_attempts_cluster_occupancy` | `(cluster_id) WHERE (stopped_at IS NULL)` |
| `idx_build_attempts_workspace_occupancy` | `(workspace_id) WHERE (stopped_at IS NULL)` |
| `uk_build_attempts_application_occupied` | `UNIQUE (application_id) WHERE (stopped_at IS NULL)` |

## 环境与部署绑定

### environments

每个实例部署环境一行。共 20 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `slug` | TEXT | 否 | — | 稳定环境标识，组成命名空间和地址 |
| `name` | TEXT | 否 | — | 界面显示名 |
| `description` | TEXT | 否 | `''` | 管理员说明 |
| `build_cluster_id` | BIGINT | 是 | — | 构建优先集群，未指定时回退运行默认集群 |
| `registry_id` | BIGINT | 否 | — | 环境的镜像输出仓库 |
| `repository_prefix` | TEXT | 否 | `''` | 环境级附加路径 |
| `base_domain` | TEXT | 否 | `''` | 应用默认域名根 |
| `resource_default_cpu_millis` | BIGINT | 否 | `250` | 默认 CPU 毫核 |
| `resource_default_memory_mib` | BIGINT | 否 | `256` | 默认内存 MiB |
| `resource_limit_cpu_millis` | BIGINT | 否 | `2000` | CPU 允许上限 |
| `resource_limit_memory_mib` | BIGINT | 否 | `2048` | 内存允许上限 |
| `auto_recovery_enabled` | BOOLEAN | 否 | `false` | 新发布是否允许失败自动恢复 |
| `sort_order` | INTEGER | 否 | `100` | 展示顺序 |
| `is_default` | BOOLEAN | 否 | `false` | 省略目标时选择该环境，也是生成默认域名时省略环境标识的唯一条件 |
| `revision` | BIGINT | 否 | `1` | 管理并发检测及执行策略版本 |
| `created_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_environments_slug` | `UNIQUE (slug)` |
| `uk_environments_default` | `UNIQUE (is_default) WHERE (is_default = true)` |

### environment_clusters

每个环境与运行集群的关联一行。共 8 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `environment_id` | BIGINT | 否 | — | 绑定的环境 |
| `cluster_id` | BIGINT | 否 | — | 允许放置的集群 |
| `is_default` | BOOLEAN | 否 | `false` | 该环境的默认运行集群 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_environment_clusters_pair` | `UNIQUE (environment_id, cluster_id)` |
| `idx_environment_clusters_cluster` | `(cluster_id)` |
| `uk_environment_clusters_default` | `UNIQUE (environment_id) WHERE (is_default = true)` |

### application_environments

每个应用与环境的启用关系一行。共 9 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 空间过滤范围 |
| `application_id` | BIGINT | 否 | — | 启用主体应用 |
| `environment_id` | BIGINT | 否 | — | 绑定的环境 |
| `status` | TEXT | 否 | `'ACTIVE'` | 应用是否允许在此环境运行，与部署删除状态区分 |
| `created_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_application_environments_app_env` | `UNIQUE (application_id, environment_id)` |
| `idx_application_environments_env` | `(environment_id)` |
| `idx_application_environments_ws_app` | `(workspace_id, application_id)` |

### application_deployments

每个独立部署实例一行。共 15 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 独立部署实例主键，作用域关联的唯一身份 |
| `workspace_id` | BIGINT | 否 | — | 所属空间 |
| `application_id` | BIGINT | 否 | — | 所属应用 |
| `environment_id` | BIGINT | 否 | — | 创建时固定的环境 |
| `cluster_id` | BIGINT | 否 | — | 创建时绑定的物理目标 |
| `slug` | TEXT | 否 | — | 环境内不变的部署标识 |
| `name` | TEXT | 否 | — | 可编辑显示名 |
| `description` | TEXT | 否 | `''` | 可编辑说明 |
| `address_suffix` | TEXT | 否 | — | 部署独占的六位地址后缀，生成 HTTP 默认域名 |
| `status` | TEXT | 否 | `'ACTIVE'` | 在用或删除中 |
| `revision` | BIGINT | 否 | `1` | 编辑显示信息时校验版本 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_application_deployments_key` | `UNIQUE (application_id, environment_id, slug)` |
| `idx_application_deployments_env_cluster` | `(environment_id, cluster_id)` |
| `idx_application_deployments_ws_app_env` | `(workspace_id, application_id, environment_id)` |

## 运行配置、发布与状态

### runtime_config_revisions

每个部署的每版运行配置一行。共 13 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 配置归属空间 |
| `application_id` | BIGINT | 否 | — | 所属应用 |
| `environment_id` | BIGINT | 否 | — | 配置所在环境 |
| `deployment_id` | BIGINT | 否 | — | 关联部署的稳定 ID，区分不同环境及同名重建 |
| `deployment_name` | TEXT | 否 | `'default'` | 所属部署的 slug，用于展示和按名称筛选 |
| `revision` | BIGINT | 否 | — | 部署内配置版本，支持恢复历史 |
| `confirmed` | BOOLEAN | 否 | `false` | 控制是否可用于发布 |
| `spec` | JSONB | 否 | — | 端口、资源、变量、文件、卷、探针等完整配置及密文 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_runtime_config_revisions_business_key` | `UNIQUE (deployment_id, revision)` |
| `idx_runtime_config_revisions_application_time` | `(application_id, environment_id, deployment_name, created_at DESC)` |

### application_releases

每次受理发布的不可变内容一行。共 29 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 发布归属空间 |
| `application_id` | BIGINT | 否 | — | 发布归属应用 |
| `environment_id` | BIGINT | 否 | — | 目标环境 |
| `deployment_id` | BIGINT | 否 | — | 关联部署的稳定 ID，区分不同环境及同名重建 |
| `deployment_name` | TEXT | 否 | `'default'` | 所属部署的 slug，用于展示和按名称筛选 |
| `build_id` | BIGINT | 是 | — | 引用已验证构建，直部署可空 |
| `runtime_config_revision` | BIGINT | 否 | — | 所用运行配置版本 |
| `registry_id` | BIGINT | 是 | — | 镜像仓库关联，可空 |
| `repository` | TEXT | 否 | `''` | 冻结镜像路径 |
| `digest` | TEXT | 否 | `''` | 冻结构建镜像摘要 |
| `artifact_tag` | TEXT | 否 | `''` | 冻结构建镜像标签（含 Git 分支/提交或构建 ID，最长 128 字符） |
| `git_branch` | TEXT | 否 | `''` | 冻结构建来源 Git 分支（最长 255 字符） |
| `git_commit_sha` | TEXT | 否 | `''` | 冻结构建来源 Git 提交 SHA（7～64 位小写十六进制，可空串） |
| `image_ref` | TEXT | 否 | `''` | 直部署镜像引用 |
| `platform` | TEXT | 否 | — | 发布目标架构 |
| `placement_snapshot` | JSONB | 否 | — | 冻结位置、集群身份、运行类型和默认域名 |
| `domains` | JSONB | 否 | — | 当次发布的完整域名集合 |
| `encrypted_resolved_env` | TEXT | 是 | — | 发布时冻结的已解析变量密文快照（AES-256-GCM `ENC(v1.…)`，长度 48～1,400,000） |
| `resolved_env_refs` | JSONB | 是 | — | 发布时冻结的变量引用来源元数据数组（供审计与溯源） |
| `previous_serving_id` | BIGINT | 是 | — | 受理时正在服务的版本，供失败恢复 |
| `rollback_of` | BIGINT | 是 | — | 回滚或恢复所取的历史版本 |
| `source` | TEXT | 否 | — | 部署、回滚、恢复或晋级来源 |
| `replicas` | INTEGER | 否 | `1` | 当次冻结的期望副本数 |
| `auto_recovery_enabled` | BOOLEAN | 否 | `false` | 当次冻结的失败恢复策略 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 发布发起人，API 的 actor 来源 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `idx_application_releases_build` | `(build_id) WHERE (build_id IS NOT NULL)` |
| `idx_application_releases_deployment` | `(deployment_id, id)` |

### application_domain_claims

每个占用中的全局域名一行。共 13 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `domain` | TEXT | 否 | — | 规范化、实例全局唯一的域名 |
| `workspace_id` | BIGINT | 否 | — | 占用者空间 |
| `application_id` | BIGINT | 否 | — | 占用者应用 |
| `environment_id` | BIGINT | 否 | — | 占用者环境 |
| `deployment_id` | BIGINT | 否 | — | 关联部署的稳定 ID，区分不同环境及同名重建 |
| `deployment_name` | TEXT | 否 | `'default'` | 所属部署的 slug，用于展示和按名称筛选 |
| `is_default` | BOOLEAN | 否 | `false` | 用于每个部署最多一个默认域名的部分唯一索引 |
| `tls_secret_name` | TEXT | 否 | `''` | 派发时读取的当前 TLS 证书 Secret 名 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_application_domain_claims_domain` | `UNIQUE (domain)` |
| `idx_application_domain_claims_application` | `(application_id, deployment_id)` |
| `uk_application_domain_claims_default` | `UNIQUE (deployment_id) WHERE is_default` |

### deployment_operations

每次部署、回滚、启停或恢复命令一行。共 25 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 操作归属空间 |
| `application_id` | BIGINT | 否 | — | 目标应用 |
| `environment_id` | BIGINT | 否 | — | 目标环境 |
| `deployment_id` | BIGINT | 否 | — | 关联部署的稳定 ID，区分不同环境及同名重建 |
| `deployment_name` | TEXT | 否 | `'default'` | 所属部署的 slug，用于展示和按名称筛选 |
| `release_id` | BIGINT | 否 | — | 所操作的发布 |
| `generation` | BIGINT | 否 | — | 实例内单调代次，隔离旧命令 |
| `action` | TEXT | 否 | — | 操作类型，包含启停 |
| `state` | TEXT | 否 | — | 操作状态，QUEUED、APPLYING、WAITING_READY、RECONCILING 属于在途状态 |
| `error_code` | TEXT | 否 | `''` | 失败原因 |
| `recovery_of` | BIGINT | 是 | — | 被恢复的失败操作，防止重复恢复 |
| `event_seq` | BIGINT | 否 | `0` | 已接收的事件序号 |
| `last_event_hash` | TEXT | 否 | `''` | 识别相同序号下不同事件 |
| `deployment_uid` | TEXT | 否 | `''` | 跨事件核验 Deployment 身份 |
| `hook_state` | TEXT | 否 | `''` | Pre-deploy Hook 两阶段屏障状态：`''`、`ARMED`、`RUNNING`、`SUCCEEDED`、`FAILED`；与 `hook_job_uid` 同空或同非空 |
| `hook_job_uid` | TEXT | 否 | `''` | 已授权的唯一 Hook Job UID，与 `hook_state` 同空或同非空 |
| `last_observed_at` | TIMESTAMPTZ | 是 | — | 拒绝时间倒退的观测 |
| `next_dispatch_at` | TIMESTAMPTZ | 否 | `now()` | 可再次派发时刻 |
| `dispatch_count` | INTEGER | 否 | `0` | 派发比较并交换所用计数 |
| `finished_at` | TIMESTAMPTZ | 是 | — | 终结时间 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 操作发起人，失败自动恢复沿用该身份 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_deployment_operations_generation` | `UNIQUE (deployment_id, generation)` |
| `idx_deployment_operations_history` | `(deployment_id, id)` |
| `idx_deployment_operations_pending` | `(next_dispatch_at, id) WHERE (state = ANY (ARRAY['QUEUED', 'APPLYING', 'WAITING_READY', 'RECONCILING']))` |
| `uk_deployment_operations_one_active` | `UNIQUE (deployment_id) WHERE (state = ANY (ARRAY['QUEUED', 'APPLYING', 'WAITING_READY', 'RECONCILING']))` |
| `uk_deployment_operations_one_recovery` | `UNIQUE (recovery_of) WHERE (recovery_of IS NOT NULL)` |

### application_runtime_states

每个已产生运行意图的部署当前状态一行。共 27 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 运行状态归属空间 |
| `application_id` | BIGINT | 否 | — | 归属应用，归档时检查所有部署 |
| `environment_id` | BIGINT | 否 | — | 部署所在环境 |
| `deployment_id` | BIGINT | 否 | — | 关联部署的稳定 ID，区分不同环境及同名重建 |
| `deployment_name` | TEXT | 否 | `'default'` | 所属部署的 slug，用于展示和按名称筛选 |
| `cluster_id` | BIGINT | 是 | — | 首次运行冻结的集群 |
| `worker_id` | TEXT | 否 | `''` | 首次运行冻结的 worker |
| `cluster_uid` | TEXT | 否 | `''` | 首次运行冻结的集群 UID |
| `policy_revision` | BIGINT | 是 | — | 首次放置的环境版本 |
| `runtime_type` | TEXT | 否 | `''` | 首次运行后固定的 `HTTP`、`TCP`、`WORKER` 或 `CRONJOB`（CHECK 约束校验；仅 `HTTP` 持有 `default_domain`） |
| `default_domain` | TEXT | 否 | `''` | 首次运行冻结的默认公网域名 |
| `generation` | BIGINT | 否 | `0` | 最新受理的运行代次 |
| `desired_state` | TEXT | 否 | `'RUN'` | 期望启动或停止 |
| `desired_release_id` | BIGINT | 是 | — | 希望生效的发布 |
| `serving_release_id` | BIGINT | 是 | — | 实际在服务或上次服务的发布 |
| `active_operation_id` | BIGINT | 是 | — | 当前在途操作引用，参与派发与停止 |
| `serving_generation` | BIGINT | 否 | `0` | 上次进入服务的代次 |
| `observed_generation` | BIGINT | 否 | `0` | 最新观测对应代次 |
| `observed_state` | TEXT | 否 | `'NOT_DEPLOYED'` | 运行健康与停止状态 |
| `desired_replicas` | INTEGER | 否 | `1` | 当前期望副本数，停止时可归零 |
| `ready_replicas` | INTEGER | 否 | `0` | 实际就绪副本数 |
| `last_observed_at` | TIMESTAMPTZ | 是 | — | 健康新鲜度和过期扫描依据 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_application_runtime_states_slot` | `UNIQUE (deployment_id)` |
| `idx_application_runtime_states_cluster` | `(cluster_id) WHERE (cluster_id IS NOT NULL)` |
| `idx_application_runtime_states_workspace` | `(workspace_id, application_id)` |
| `idx_runtime_states_stale` | `(last_observed_at) WHERE (observed_state <> ALL (ARRAY['STOPPED', 'NOT_DEPLOYED', 'UNKNOWN']))` |

## 模板与数据库备份

### catalog_templates

每个可部署模板定义一行。共 12 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `slug` | TEXT | 否 | — | 目录业务键，与 spec.id 对齐 |
| `source` | TEXT | 否 | `'CUSTOM'` | 内置或自定义，决定删除和重置权限 |
| `category` | TEXT | 否 | — | 列表分类筛选与索引 |
| `enabled` | BOOLEAN | 否 | `true` | 是否允许用于新部署 |
| `sort_order` | INTEGER | 否 | `100` | 列表排序 |
| `spec` | JSONB | 否 | — | 模板定义，包含名称、摘要和部署参数。id 与 category 必须与索引列一致 |
| `revision` | BIGINT | 否 | `1` | 管理修改、禁用和删除的并发版本 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_catalog_templates_slug` | `UNIQUE (slug)` |
| `idx_catalog_templates_category` | `(category, enabled, sort_order, id)` |

### storage_targets

外部 S3 兼容对象存储目标配置。`NULL` 目标 ID 指向平台内置主存储，正整数 ID 冻结至对应外部目标。共 19 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `name` | TEXT | 否 | — | 存储目标显示名（非空唯一） |
| `provider` | TEXT | 否 | — | 服务商类型：`S3`、`R2`、`B2`、`RUSTFS`、`MINIO`、`CUSTOM_S3` |
| `endpoint` | TEXT | 否 | — | S3 兼容 Endpoint（`http://` 或 `https://`） |
| `region` | TEXT | 否 | `'us-east-1'` | 存储区域 |
| `bucket` | TEXT | 否 | — | 目标 Bucket 名称（非空） |
| `prefix` | TEXT | 否 | `''` | 对象键前缀 |
| `path_style` | BOOLEAN | 否 | `true` | 是否使用 Path-style 访问 |
| `access_key_hint` | TEXT | 否 | `''` | 非敏感展示提示（如 Access Key 后四位） |
| `encrypted_credentials` | TEXT | 否 | — | `{access_key, secret_key}` 的 AES-256-GCM 密文（`ENC(v1.…)`，长度 48～87428） |
| `encryption_mode` | TEXT | 否 | `'OPTIONAL'` | 备份加密策略：`OPTIONAL` 或 `REQUIRED`（`REQUIRED` 禁止跳过加密） |
| `status` | TEXT | 否 | `'ACTIVE'` | 状态：`ACTIVE` 或 `DISABLED` |
| `revision` | BIGINT | 否 | `1` | 并发修改乐观锁版本号（`>= 1`） |
| `verified_at` | TIMESTAMPTZ | 是 | — | 最近连通性验证成功时间 |
| `verified_revision` | BIGINT | 否 | `0` | 已通过验证的配置版本（与 `verified_at` 配对约束） |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_storage_targets_name` | `UNIQUE (name)` |
| `idx_storage_targets_status` | `(status, id)` |

### database_backup_policies

每个部署至多一条定时备份策略。共 18 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 策略的空间授权边界 |
| `application_id` | BIGINT | 否 | — | 目标数据库应用 |
| `environment_id` | BIGINT | 否 | — | 定时目标环境 |
| `deployment_id` | BIGINT | 否 | — | 关联部署的稳定 ID，区分不同环境及同名重建 |
| `engine` | TEXT | 否 | — | 保存策略时选用的引擎 |
| `enabled` | BOOLEAN | 否 | `false` | 是否参与定时扫描 |
| `cron_expr` | TEXT | 否 | — | 定时表达式 |
| `retention_count` | INTEGER | 否 | `7` | 保留的成功备份份数 |
| `storage_target_id` | BIGINT | 是 | — | 备份目标存储 ID；`NULL` 为内置主存储，正整数为外部 `storage_targets.id` |
| `encrypt_backups` | BOOLEAN | 否 | `false` | 是否对产出的备份执行流式加密 |
| `next_run_at` | TIMESTAMPTZ | 是 | — | 已计算的下次触发时刻，供扫描排序 |
| `last_evaluated_at` | TIMESTAMPTZ | 是 | — | 最近一次到期调度判断时间，包括跳过排队的情况 |
| `revision` | BIGINT | 否 | `1` | 管理员保存策略的并发控制 |
| `created_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_database_backup_policies_deployment` | `UNIQUE (deployment_id)` |
| `idx_database_backup_policies_due` | `(next_run_at) WHERE ((enabled = true) AND (next_run_at IS NOT NULL))` |
| `idx_database_backup_policies_storage_target` | `(storage_target_id) WHERE (storage_target_id IS NOT NULL)` |

### database_backups

每次手动或定时备份的任务及产物一行。共 23 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 备份可见空间 |
| `application_id` | BIGINT | 否 | — | 数据库应用 |
| `environment_id` | BIGINT | 否 | — | 备份来源环境 |
| `deployment_id` | BIGINT | 否 | — | 关联部署的稳定 ID，区分不同环境及同名重建 |
| `policy_id` | BIGINT | 是 | — | 定时备份的来源策略 ID，手动备份为空。策略删除后保留原始 ID |
| `cluster_id` | BIGINT | 否 | — | 领取备份任务的集群 |
| `engine` | TEXT | 否 | — | 备份格式及工具选择 |
| `state` | TEXT | 否 | — | 备份、完成与对象删除状态 |
| `storage_target_id` | BIGINT | 是 | — | 冻结的备份目标存储 ID；`NULL` 为内置主存储，切换策略不改写历史 |
| `object_key` | TEXT | 否 | `''` | 备份负载在对象存储的位置 |
| `size_bytes` | BIGINT | 否 | `0` | 已上传字节数 |
| `sha256` | TEXT | 否 | `''` | 备份负载完整性校验值 |
| `error_message` | TEXT | 否 | `''` | 失败说明 |
| `is_encrypted` | BOOLEAN | 否 | `false` | 备份负载是否已流式加密（列名不以 `encrypted` 开头，与密文列计数区分） |
| `encryption_version` | TEXT | 否 | `''` | 加密算法版本标识；与 `is_encrypted` 配对约束 |
| `ciphertext_size_bytes` | BIGINT | 否 | `0` | 加密后的密文字节数；未加密时固定为 `0` |
| `started_at` | TIMESTAMPTZ | 是 | — | 开始执行时刻和超时扫描依据 |
| `finished_at` | TIMESTAMPTZ | 是 | — | 任务结束时间 |
| `created_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `idx_database_backups_app` | `(workspace_id, application_id, deployment_id, id DESC)` |
| `idx_database_backups_dispatch` | `(cluster_id, state, id) WHERE (state = ANY (ARRAY['QUEUED', 'RUNNING']))` |
| `idx_database_backups_storage_target` | `(storage_target_id) WHERE (storage_target_id IS NOT NULL)` |

### database_restores

每次从备份执行恢复一行。共 16 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `workspace_id` | BIGINT | 否 | — | 恢复授权空间 |
| `application_id` | BIGINT | 否 | — | 恢复的目标应用 |
| `environment_id` | BIGINT | 否 | — | 当前与来源相同的环境 |
| `deployment_id` | BIGINT | 否 | — | 关联部署的稳定 ID，区分不同环境及同名重建 |
| `backup_id` | BIGINT | 否 | — | 所选来源备份标识 |
| `cluster_id` | BIGINT | 否 | — | 恢复任务的目标集群 |
| `engine` | TEXT | 否 | — | 当前复制自备份的引擎 |
| `state` | TEXT | 否 | — | 恢复执行进度和终态 |
| `error_message` | TEXT | 否 | `''` | 失败说明 |
| `started_at` | TIMESTAMPTZ | 是 | — | 开始执行及超时判定 |
| `finished_at` | TIMESTAMPTZ | 是 | — | 恢复完成时间 |
| `created_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `CURRENT_TIMESTAMP` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `idx_database_restores_app` | `(workspace_id, application_id, deployment_id, id DESC)` |
| `idx_database_restores_dispatch` | `(cluster_id, state, id) WHERE (state = ANY (ARRAY['QUEUED', 'RUNNING']))` |

## 通知中心

### notification_channels

每个通知渠道配置一行。配置内容整块以 AES-256-GCM 密文存储。共 13 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `name` | TEXT | 否 | — | 渠道显示名（非空唯一） |
| `channel_type` | TEXT | 否 | — | 渠道类型：`WEBHOOK`、`FEISHU`、`SLACK`、`DISCORD`、`TELEGRAM`、`EMAIL` |
| `enabled` | BOOLEAN | 否 | `true` | 是否启用投递 |
| `scope_mode` | TEXT | 否 | `'ALL_WORKSPACES'` | 投递范围：`ALL_WORKSPACES` 或 `SELECTED_WORKSPACES`（归档空间仅移除 ID，不自动翻转模式） |
| `events` | JSONB | 否 | `'[]'` | 订阅事件白名单数组（`DEPLOY_SUCCEEDED`、`DEPLOY_FAILED`、`BUILD_FAILED`、`BACKUP_SUCCEEDED`、`BACKUP_FAILED` 等） |
| `workspace_ids` | JSONB | 否 | `'[]'` | `SELECTED_WORKSPACES` 模式下的空间 ID 数组 |
| `encrypted_config` | TEXT | 否 | — | 规范化渠道配置的 AES-256-GCM 密文（`ENC(v1.…)`，长度 48～87428） |
| `revision` | BIGINT | 否 | `1` | 并发修改乐观锁版本号（`>= 1`） |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_notification_channels_name` | `UNIQUE (name)` |
| `idx_notification_channels_enabled` | `(enabled, id)` |

### notification_deliveries

每条通知投递任务（Outbox）一行。按 `(channel_id, dedup_key)` 幂等去重，支持多副本认领租约与重试。共 20 列。

| 字段 | PostgreSQL 类型 | 可空 | 默认值 | 用途 |
| --- | --- | --- | --- | --- |
| `id` | BIGINT | 否 | 自增 | 数据库生成的行主键，唯一定位此记录 |
| `channel_id` | BIGINT | 否 | — | 目标通知渠道 ID（`> 0`） |
| `event_type` | TEXT | 否 | — | 触发事件类型（非空） |
| `workspace_id` | BIGINT | 是 | — | 关联空间 ID（非空时 `> 0`） |
| `application_id` | BIGINT | 是 | — | 关联应用 ID（非空时 `> 0`） |
| `cluster_id` | BIGINT | 是 | — | 关联集群 ID（非空时 `> 0`） |
| `dedup_key` | TEXT | 否 | — | 渠道内幂等去重键（非空） |
| `payload` | JSONB | 否 | `'{}'` | 投递事件结构化载荷对象 |
| `state` | TEXT | 否 | — | 投递状态：`PENDING`、`SENDING`、`SUCCEEDED`、`FAILED` |
| `attempt_count` | INTEGER | 否 | `0` | 已尝试投递次数（`>= 0`） |
| `next_attempt_at` | TIMESTAMPTZ | 否 | `now()` | 下次可认领重试时间 |
| `claimed_by` | TEXT | 否 | `''` | 当前认领副本标识 |
| `claim_token` | TEXT | 否 | `''` | 当前认领令牌，防止过期写回覆盖 |
| `claim_expires_at` | TIMESTAMPTZ | 是 | — | 认领租约过期时间 |
| `last_error` | TEXT | 否 | `''` | 最近一次投递失败摘要 |
| `sent_at` | TIMESTAMPTZ | 是 | — | 成功送达时间 |
| `created_at` | TIMESTAMPTZ | 否 | `now()` | 行建立时间，用于追溯创建时刻 |
| `updated_at` | TIMESTAMPTZ | 否 | `now()` | 最近变更时间，需由写路径维护 |
| `created_by` | BIGINT | 是 | — | 创建记录的用户，无人操作时可空 |
| `updated_by` | BIGINT | 是 | — | 最后修改记录的用户，机器写入可空 |

| 约束或索引 | 定义 |
| --- | --- |
| `uk_notification_deliveries_channel_dedup` | `UNIQUE (channel_id, dedup_key)` |
| `idx_notification_deliveries_channel` | `(channel_id, id DESC)` |
| `idx_notification_deliveries_due` | `(next_attempt_at, id) WHERE (state = 'PENDING')` |
| `idx_notification_deliveries_sending_expiry` | `(claim_expires_at) WHERE (state = 'SENDING')` |
