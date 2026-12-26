---
name: yumme-backend
description: 在 Yumme 中设计、修改或评审后端 API、业务领域、包依赖、BFF、进程边界、启动装配或实例配置时使用。
---

# Yumme 后端约定

## 进程与架构边界

- 当前产品只区分控制面和 worker 两类常驻应用进程，优先保持模块化单体。按职责独立分发 `yumme-server`（含 Web 控制台）、`yumme-worker` 和按需运行的 `yumme` CLI。
- 除非存在无法在现有进程内合理满足的必要条件，否则不增加额外的常驻应用进程或独立服务。拆分前说明具体限制、替代方案与运维代价，先与负责人确认。
- 登录、令牌管理，以及第一版之后加入的 OAuth 授权服务和客户端管理，都集成在现有控制面进程代码中；优先使用可嵌入的成熟 Go 库，不为此新增独立身份服务。
- 调度、恢复与清理，以及远程 HTTP MCP 入口，都在控制面内按模块组织；执行任务由现有 worker 承担。
- 本地 CLI 是按需启动的客户端，不新增常驻服务。PostgreSQL、Redis、S3 兼容对象存储（默认 RustFS，仅保存源码归档，因控制面无状态且大二进制不入库而引入）、k3s、镜像仓库等外部基础设施与按任务运行的 BuildKit 保持现有职责；新增基础设施仍需说明必要性，不能借此绕过简化部署的约束。
- Serverless 控制面部署需验证现有长连接、请求外后台循环和持久存储，不默认假设可缩至零。仍遵守控制面 + worker 的进程边界。

## 后端代码分层与模块化

- 按 [项目约定](../../../AGENTS.md)，开发期允许破坏式修改 API 契约、数据库结构和包结构。负责人明确提出兼容要求时，按指定范围保留既有行为。
- 后端代码按「公共库 / 基础设施 / 业务领域 / 传输与聚合」归类，依赖单向：入口装配 → 传输（Connect、gin handler）→ 业务领域 → 基础设施与公共库；领域代码不 import 传输层与装配细节，公共库不依赖任何业务域。
- 公共横切能力（错误码、分页、ID 与时间、校验、配置加载、可观测性埋点）沉淀为独立库供各领域复用，不在各领域复制粘贴；领域无关的纯工具库与业务代码分开归属。
- 业务按领域划分（工作空间、应用、构建、部署、成员与授权、审计等），域内高内聚（模型、数据访问、服务同域组织）；域间只通过对方显式导出的接口依赖，禁止跨域直查对方数据表或引用对方内部 struct。
- 基础设施（数据库、Redis、对象存储、k3s、BuildKit、镜像仓库、OTel）封装在独立适配层，不与业务逻辑混写；业务代码不出现连接串、SQL 字符串、k8s API 对象这类细节。代码布局按本分层落地：`internal/domains/`（业务域）、`internal/infra/`（基础设施适配）、`internal/transport/`（Connect handler 与 worker 网关）、`internal/bff/`（聚合层，现含控制台只读聚合 `bff/console` 与远程 MCP `bff/mcp`）、`internal/controlplane/`（装配：cli/server/webui）；公共类库统一收纳在 `internal/lib/` 下（与 domains/infra 同级成层，现含 `lib/buildinfo`、`lib/catalog`、`lib/naming`、`lib/observability`、`lib/runtimeconfig`、`lib/security`）；新增公共能力默认进 `internal/lib/<名>`，不再新增与 domains 平级的顶层包。lib 内的包必须域无关且不耦合外部系统适配（依赖 gorm/k8s 客户端等的归 infra）。部署配置的传输契约由 proto 定义，共用的纯配置类型与校验放在 `internal/lib/runtimeconfig`。
- 涉及表结构、迁移、GORM 模型、数据访问或 SQL 方言时加载 [db-modeling](../db-modeling/SKILL.md)。
- 需要跨领域聚合的对外接口（如 CMDB、人员与权限、CICD、监控告警这类内部模块的组合查询）由控制面进程内的 BFF 层编排：BFF 只做聚合、裁剪与编排，不写业务规则；领域模块之间不互相直连，前端不直连领域内部接口。BFF 是控制面内的一个分层，不是新进程，不新增常驻服务。现状控制台只读聚合位于 `internal/bff/console`，远程 MCP 位于 `internal/bff/mcp`。

## 实例配置分层

- 实例配置按“何时加载、能否运行中修改”分两层，新增配置先归层再落位：
  - **启动时加载且运行中不可变**（数据库连接、加密密钥、监听地址、worker CA 等）：环境变量 / 命令行参数 / 配置文件（viper，`--config` 指定或默认查找 `./config.yaml`、`/etc/yumme/config.yaml`，示例见 `config.example.yaml`），读取优先级为显式命令行参数 > 配置文件 > 环境变量 > 内置默认；改配置等于重启进程；不得放进数据库。
  - **运行中可修改的实例设置**。当前仅开放 `instance_settings` 的 `retention.days`，由全局管理员维护，使用 `revision` 校验并发并记录审计。集群、环境、仓库和身份源分别由所属领域管理。新增设置前先核对实际消费者。
