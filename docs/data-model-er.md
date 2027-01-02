# Yumme 数据模型 ER 图

[空库基线](../migrations/01_init.sql) 包含 **43 张业务表、652 列**（10 个 `encrypted_*` `TEXT` 密文列，**0 个物理外键**）。图中连线表示领域服务维护的逻辑关系，数据库不设外键。左端和右端分别标注基数，虚线表示非标识关系。字段、可空性和唯一约束见[数据字典](data-model.md)。

## 身份、授权与实例设置

```mermaid
erDiagram
    users ||..o{ access_tokens : "user_id"
    users ||..o{ oauth_grants : "user_id"
    oauth_clients ||..o{ oauth_grants : "oauth_client_id"
    oauth_grants ||..o{ oauth_sessions : "grant_id"
    users ||..o{ oidc_identity_bindings : "user_id"
    oidc_providers o|..o{ oidc_identity_bindings : "bound_provider_id"
    users ||..o| user_totp_credentials : "user_id"
    users o|..o{ audit_events : "actor_id"
    users ||..o{ idempotency_keys : "actor_id"
    users o|..o{ one_time_tokens : "账号激活或密码重置"
    clusters o|..o{ one_time_tokens : "worker 注册"
    settings {
        bigint id PK
        text scope_type UK
        bigint scope_id UK
        text setting_key UK
        text value
        bigint revision
    }
```

OAuth 客户端公开标识为字符串 `client_id`，授权记录关联内部行号。OIDC 通过 `issuer` 与 `subject` 登录，绑定时的身份源 ID 只作来源记录。`settings` 按 `(scope_type, scope_id, setting_key)` 逐行保存（`INSTANCE` 固定 `scope_id = 0`，`WORKSPACE` 稀疏保存覆盖项），审计保留期限由 `audit.retention_days` 控制。

## 工作空间、应用与基础设施

```mermaid
erDiagram
    users ||..o{ workspace_members : "user_id"
    workspaces ||..o{ workspace_members : "workspace_id"
    workspaces ||..o{ applications : "workspace_id"
    applications ||..o{ application_members : "application_id"
    users ||..o{ application_members : "user_id"
    catalog_templates o|..o{ applications : "template_slug"
    applications ||..o{ application_environments : "application_id"
    environments ||..o{ application_environments : "environment_id"
    environments ||..|{ environment_clusters : "environment_id"
    clusters ||..o{ environment_clusters : "cluster_id"
    clusters o|..o{ environments : "build_cluster_id"
    registries ||..o{ environments : "registry_id"
    workspaces o|..o{ shared_variables : "scope_id"
    environments o|..o{ shared_variables : "environment_id"
    clusters ||..o{ worker_certificates : "cluster_id"
    application_environments ||..|{ application_deployments : "应用与环境"
    environment_clusters ||..o{ application_deployments : "环境与集群"
```

应用可以没有环境。每个已建立的绑定都有一个不可单独删除的 `default` 部署。启用状态、环境默认集群、部署实际绑定分别由三张表维护。每个部署创建时分配自己的地址后缀。

## 源码与构建

```mermaid
erDiagram
    applications ||..o| application_git_sources : "application_id"
    applications ||..o{ source_snapshots : "application_id"
    applications ||..o{ build_config_revisions : "application_id"
    applications ||..o{ application_build_secrets : "application_id"
    applications ||..o{ builds : "application_id"
    users ||..o{ builds : "actor_id"
    source_snapshots o|..o{ builds : "source_snapshot_id"
    build_config_revisions o|..o{ builds : "应用与配置版本"
    registries ||..o{ builds : "registry_id"
    builds ||..o| build_attempts : "build_id"
    clusters ||..o{ build_attempts : "cluster_id"
    application_deployments o|..o{ builds : "自动发布目标"
```

构建可以在领取前结束。同一构建的重投沿用原尝试，`stopped_at` 为空时仍占用构建名额。Git 构建记录受理时的仓库、分支和提交标识。构建产物属于应用，可以被多个部署复用。

## 运行、历史与清理

```mermaid
erDiagram
    application_deployments ||..o{ runtime_config_revisions : "deployment_id"
    application_deployments o|..o{ application_releases : "deployment_id"
    builds o|..o{ application_releases : "build_id"
    runtime_config_revisions o|..o{ application_releases : "部署与配置版本"
    application_releases ||..|{ deployment_operations : "release_id"
    application_deployments o|..o{ deployment_operations : "deployment_id"
    application_deployments ||..o| application_runtime_states : "deployment_id"
    application_deployments ||..o{ application_domain_claims : "deployment_id"
    application_releases o|..o| application_runtime_states : "serving_release_id"
    deployment_operations o|..o| application_runtime_states : "active_operation_id"
    applications ||..o{ application_cleanup_jobs : "application_id"
    clusters ||..o{ application_cleanup_jobs : "cluster_id"
    application_deployments o|..o| application_cleanup_jobs : "单部署清理"
```

部署删除后，历史发布、操作仍保留原部署 ID。控制面以部署 ID 和配置版本、部署 ID 和操作代次分别保证唯一。同一部署的多次启停可指向同一发布。当前实际服务版本可以与期望版本不同。

清理单个部署时，`deployment_id` 唯一。清理整应用时该列为空，`(application_id, cluster_id)` 唯一。完成后删除任务行，待确认卷、失败和在途任务均阻止应用最终删除。

## 数据库备份与恢复

```mermaid
erDiagram
    application_deployments ||..o| database_backup_policies : "deployment_id"
    application_deployments o|..o{ database_backups : "deployment_id"
    application_deployments o|..o{ database_restores : "deployment_id"
    database_backup_policies o|..o{ database_backups : "policy_id"
    database_backups ||..o{ database_restores : "backup_id"
    storage_targets o|..o{ database_backup_policies : "storage_target_id"
    storage_targets o|..o{ database_backups : "storage_target_id"
    clusters ||..o{ database_backups : "cluster_id"
    clusters ||..o{ database_restores : "cluster_id"
```

手动备份没有策略 ID，定时备份永久记录来源策略 ID。只允许把已成功的备份恢复到原部署。策略删除、部署删除或同名重建都不会重写历史来源。对象存储保存负载，数据库保存对象键、长度、摘要及加密元数据（`storage_target_id` 为空指向内置主存储，非空冻结至外部 `storage_targets.id`）。

## 通知中心

```mermaid
erDiagram
    notification_channels |o..o{ notification_deliveries : "channel_id"
    workspaces o|..o{ notification_deliveries : "workspace_id"
    applications o|..o{ notification_deliveries : "application_id"
    clusters o|..o{ notification_deliveries : "cluster_id"
```

通知渠道整块加密保存目的地址与认证配置，投递任务（Outbox）按 `(channel_id, dedup_key)` 幂等去重并记录多副本认领租约与重试状态。删除渠道后仍保留历史 `notification_deliveries` 记录及其原始 `channel_id`，对应待投递任务由 Outbox 分发器标记为失败；关联坐标均由应用层逻辑维护，数据库无物理外键。
