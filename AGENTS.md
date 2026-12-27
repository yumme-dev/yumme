# 项目约定

## 语言与仓库操作

- 新增或修改的代码注释与 git 提交信息必须使用英文，并遵循仓库格式；产品与技术文档（`docs/`、`README.md`、`CHANGELOG.md`）默认继续使用中文，除非明确要求使用其他语言。
- 发布标签必须先打 `rc` 预发布版本（如 `v0.2.0-rc.1`）用于构建与实机验收；**任何正式版本标签（如 `v0.2.0`）必须先经负责人明确确认后才能创建或推送**，禁止未经确认直接打正式版 tag。
- 直接在当前分支工作；如需隔离开发，先与负责人确认，不自行创建 worktree。
- 修改保持最小范围，不顺手重构无关代码；实现前说明假设、权衡和验证目标。
- Yumme 当前处于开发期，默认允许破坏式修改。数据库结构、历史数据和接口契约无需兼容旧版本。负责人明确提出兼容要求时，再按指定范围处理。

## 运行方式

- 控制面（`yumme-server`）必须无状态运行：进程重启、重建或迁移到其他节点后，不依赖本地磁盘上遗留的文件。需要持久保存的数据放在 PostgreSQL、Redis、S3 兼容对象存储（默认 RustFS，保存源码归档等大文件）等外部存储，不写入进程所在的磁盘。
- 控制面不得把本地磁盘当作持久存储，不得在运行期间生成并要求保留文件，也不得读取日志文件作为业务依据。日志可以写入本地文件，重启后允许丢失。
- 控制面的配置通过环境变量、命令行参数，或以只读方式挂载的 ConfigMap（密钥和证书使用 Secret）提供。程序不在运行中改写这些文件。
- worker 运行在用户的节点上，主动连接控制面并执行任务，用来替代 SSH：不要求用户提供 SSH 密钥，也不要求控制面能直连节点。worker 可以使用本地文件，例如身份证书和事件 journal。
- 新增或修改控制面功能不得引入对本地磁盘持久状态的依赖。实现前发现必须依赖时，先与负责人确认，不自行引入。

## 产品与技术文档

- [产品文档](docs/product.md)和[技术文档](docs/technical.md)是项目的主文档。每次修改代码、接口、界面、配置、数据或部署时，在同一变更更新两份主文档的对应章节，核对文档与实现及测试一致。若改动只影响内部实现，在产品文档记录受影响的使用路径及验证，避免把内部调整描述成功能变化。
- 详细资料可以放在 `docs/` 的子文档中，从主文档链接，公共契约以主文档为准。明确区分当前行为与后续范围。完成的临时实施方案在吸收有效内容后删除，移除或迁移时一并更新引用。
- **禁止在仓库中记录并提交验收记录**：不要把实机验收流水、演练记录、耗时实测或个人测试环境信息（主机名、公网 IP、个人域名、同机无关服务等）写入并提交到仓库的代码、测试、文档或技能文件中。

## 按任务加载技能

开始实现或评审前，根据实际涉及的事项读取对应的 `SKILL.md`。跨领域改动读取各相关技能。表中的路径也可供未自动发现项目技能的工具直接读取。

| 涉及事项 | 技能 |
| --- | --- |
| 新增、修改、删除或评审配置项，判断维护方与用户管理员的配置归属 | [yumme-config](.agents/skills/yumme-config/SKILL.md) |
| 后端 API、领域分层、BFF、进程架构或实例配置 | [yumme-backend](.agents/skills/yumme-backend/SKILL.md) |
| 表结构、迁移、GORM 模型、数据访问或 SQL 方言 | [db-modeling](.agents/skills/db-modeling/SKILL.md) |
| Web 页面、组件、交互、文案或原型 | [yumme-frontend](.agents/skills/yumme-frontend/SKILL.md) |
| 产品范围、空间与应用模型、应用创建、角色权限、管理入口或 Agent 能力 | [yumme-product](.agents/skills/yumme-product/SKILL.md) |
| 构建方式、部署与回滚、启停、资源命名、域名、集群隔离或资源清理 | [yumme-runtime](.agents/skills/yumme-runtime/SKILL.md) |
| 平台日志、指标、trace、审计标识或观测端点 | [yumme-observability](.agents/skills/yumme-observability/SKILL.md) |
| 单测、集成测试、冒烟、Playwright E2E 或实机全链路联调验证 | [yumme-verify](.agents/skills/yumme-verify/SKILL.md) |

## 质量与验证硬约束

- **前端控件与导航规范门禁**：`make check-web-controls`（已纳入 `make test` 与 CI）禁止在 `web/src/components/ui/` 外残留裸 `<select>`、`<textarea>`、`<details>`/`<summary>`、原生复选框/单选框或未隐藏 `file` 输入，并禁止在导航条使用隐藏滚动条的横向裁切（须自动换行）。
- **响应式防裁切验收**：Playwright E2E 须使用 [layout-checks.ts](web/e2e/layout-checks.ts) 在 `375 / 768 / 1024 / 1440` 四档校验页面无横向溢出，且每个可见 `<nav>` 容器及全部导航项无内部横向裁切或超出容器边界。
- **角色 × 资源闭环核对**：新增、修改或评审任何管理页与产品工作流前，必须按「创建 / 查看 / 编辑（含角色与状态调整）/ 启停 / 删除或撤销 / 审计」完整闭环核对，不只围绕已有按钮写测试而遗漏核心管理动作。
- **CI 对等门禁**：涉及后端、权限、数据模型、CI 或前端改动时，提交前必须在本地跑通与 `.github/workflows/release.yml` 完全一致的 `make web-build && go vet ./... && make test && make integration-test && make smoke && make e2e`（`make integration-test` 含 `./migrations/...` 基线校验）。
- **门禁先行（Gate-First）**：变更完成后先跑通与 CI 对等的全量自动化门禁，依靠自动化验证全量回归，不以全仓人工/AI 复查替代测试。
- **增量评审四查（Delta-Only Review）**：日常 review 只审 `git diff` 及直接关联调用点，聚焦四类机器难以替代的检查：① 架构、配置归属（`yumme-config`）、无状态与 PG/MySQL 可移植性；② 并发、事务边界、幂等与越权；③ 主文档与公共契约同步；④ 本次变更是否配齐对应层级的自动化测试。
- **缺陷转测试铁律（Bug-to-Test）**：review 或验收发现的任何缺陷，修复时必须补写能复现它的自动化回归测试，同类问题后续交由门禁自动拦截。
