---
name: yumme-verify
description: Yumme 测试与全链路验证规范。在运行前后端单测、真实存储集成测试、产品冒烟、Playwright E2E、对象存储契约测试、实机容器化联调、核验 CLI 与远程 /mcp、排查发版前回归或重置本地测试环境时使用。
---

# Yumme 测试与全链路验证规范

开始验证前，先按改动影响选择对应层级，不要跳过前置门禁，也不要只跑部分用例却对外汇报为全量通过。

## 分层触发矩阵

| 改动类型 | 最低必跑层级 |
| --- | --- |
| 文档、注释与配置示例 | 若未改代码可只核对链接与命令；改了 CI / 构建脚本需跑 L1 |
| Go 领域层、BFF、CLI、MCP 或前端代码 | L1 + 相关 L2/L4 专项 |
| 数据库迁移、对象存储、Redis、OAuth、Auth 或跨模块重构 | L1 + L2 + L3 + L4 |
| 发版前收口或实机问题修复 | L1–L4 全绿后执行 L5 |

## L1 · 快速门禁（每次代码修改必跑）

```bash
make web-build && make test && go vet ./...
```

涵盖：`web/` 的 `tsc -b && vite build`、内嵌产物同步到 `internal/controlplane/webui/dist/`、`scripts/check-binary-deps.sh`（防止控制面/CLI/worker 依赖越界）、`scripts/check-web-controls.sh`（`make check-web-controls`，拦截裸原生表单控件与隐藏滚动条导航裁切）、Go 全包 `-race -count=1`、Vitest 前端单测与 `go vet ./...`。

> CI 对等门禁：涉及代码或构建改动时，提交前本地必须同时跑通 `make web-build && go vet ./... && make test && make integration-test && make smoke && make e2e`，与 `.github/workflows/release.yml` 保持一致。

## L2 · 真实存储集成与对象存储契约

先拉起本机依赖（PostgreSQL、Redis、RustFS，`rustfs-init` 自动建桶 `yumme-source` 与 `yumme-test`）：

```bash
docker compose up -d
make integration-test
```

`make integration-test` 覆盖 `./internal/...` 与 `./migrations/...`（确保数据库基线约束、索引和列数断言在 CI 中真正执行，不会因缺少 `TEST_DATABASE_URL` 被静默跳过）。

专项验证对象存储契约或连接池超时隔离：

```bash
go test ./internal/domains/source/... ./internal/infra/store/... -race -count=1
TEST_OBJECT_STORE_ENDPOINT="http://localhost:9000" \
TEST_OBJECT_STORE_BUCKET="yumme-test" \
TEST_OBJECT_STORE_ACCESS_KEY="yumme-demo" \
TEST_OBJECT_STORE_SECRET_KEY="yumme-demo-secret" \
go test ./internal/infra/objectstore/... -count=1
```

## L3 · 产品、CLI 与远程 `/mcp` 冒烟

```bash
make smoke
```

调用 [smoke-product.sh](../../../scripts/smoke-product.sh)（同时构建 `bin/yumme-server` 与 `bin/yumme`，在存在 `psql` 时直连、否则回退 `docker exec`），在临时库 `yumme_smoke` 上串行验证：Goose 迁移 -> `admin init` -> 启动控制面 -> `/healthz` -> CSRF Cookie 登录 -> 创建工作空间 -> `/.well-known/oauth-authorization-server` 元数据 -> 签发临时全权 PAT -> 实测 `bin/yumme` CLI（`workspace list/create`、`app list`）-> 实测远程 `/mcp`（受保护资源元数据、未鉴权 `401`、`initialize`、`tools/list`、`workspace_list`、`runtime_setting_get/update`）-> 撤销 PAT 并确认 `/mcp` 立即返回 `401`；退出时自动清库与停服，绝不打印明文令牌或密钥。

## L4 · 本机与 CI 一键 Playwright E2E（11 组 spec）

Playwright 配置（[playwright.config.ts](../../../web/playwright.config.ts)）只连接外部已启动的真实 `yumme-server`，按 4 个顺序依赖 project 运行（`workers: 1`）以避免全局状态互相污染：
- `chromium`：`console`、`admin`、`member-permission`、`source-upload`、`workspace-app`、`oauth-flow`、`catalog-lifecycle`（假设 `oauth_enabled=true` 且零环境）；
- `chromium-global-settings`：`admin-settings-oidc`（切换全局 OAuth/OIDC 策略、校验实时 `404`/`200` 与匿名登录页按钮联动、审计筛选，并在 `finally` 中恢复默认）；
- `chromium-environments`：`environments-deployments`（集群/仓库/环境 CRUD 及多环境/多部署切换与单目标自动隐藏；因默认环境不可删，随后执行）；
- `chromium-v040`：`v040-*` 两组 v0.4.0 能力用例（最后执行）。

一键执行入口（自动分配空闲回环端口、临时 PG 库 `yumme_e2e_$$`、专用 Redis DB `13` 并在前后清空频控键，退出自动停服删库并清理 `web/test-results/`）：

```bash
make e2e
```

也可在调试单个 spec 时通过 `scripts/e2e.sh` 透传 Playwright 参数（需已执行 `make build-server`）。全部响应式验证必须调用 `web/e2e/layout-checks.ts` 的 `expectCleanResponsiveLayout`，在 `375 / 768 / 1024 / 1440` 四档检查页面无溢出且每个可见 `<nav>` 容器及全部导航项无内部裁切。

## 前后端测试分工与增量 Review 闭环

- **前后端测试分工**：Vitest 负责复杂表单校验、纯函数、状态分支与边界提示；Playwright E2E 负责真实 API 契约、React Query 缓存刷新、鉴权跳转、跨端联动与 4 档响应式防裁切，避免在 jsdom mock 中重复堆积伪全链路测试。
- **门禁先行（Gate-First）**：变更完成后先跑通 `make web-build && go vet ./... && make test && make integration-test && make smoke && make e2e`，再进入 review。
- **增量评审四查（Delta-Only Review）**：review 只看 `git diff` 及直接关联调用点，聚焦 ① 架构、配置归属（`yumme-config`）、无状态与 PG/MySQL 可移植性；② 并发、事务边界、幂等与越权；③ 主文档与公共契约同步；④ 本次变更是否配齐对应层级的测试。
- **缺陷转测试铁律（Bug-to-Test）**：review 或验收发现的任何缺陷，修复时必须补写能复现它的自动化回归测试。

## L4.5 · 产品闭环与交互态走查清单

跑过自动化测试后，交付前还须逐项复核以下三类“自动化只围绕已有代码写用例时容易漏掉”的问题：

1. **角色 × 资源闭环核对**：对照页面覆盖的每个管理对象（用户、空间、成员、应用、执行节点、输出仓库、OAuth 客户端等），按「创建 / 查看 / 编辑（含角色与状态调整）/ 启停 / 删除或撤销 / 审计」检查是否缺核心管理入口，不能只验证“页面能打开、已有按钮不报错”。
2. **交互展开态与窄屏切换走查**：在真实无头浏览器（或本机预览）中不仅看默认静态首屏，还要展开表单弹窗、下拉框（`Select`）、开关（`Switch`）、校验错误态与跨断点（`375 / 768 / 1024 / 1440`）移动/桌面导航切换，确认无裸原生控件、无文案重叠、无末尾导航项静默截断，且无控制台报错与 React DOM 嵌套警告。
3. **CI 对等复核**：确认所有新改动的静态门禁、单测、真实存储集成测试与 E2E 都在**最后一次编辑之后**全量执行并通过。

## L5 · 实机容器化部署与全链路联调

仅在本地 L1–L4 通过后执行。在负责人指定的目标单节点 k3s All-in-One 测试主机上执行容器化联调（控制台 `<console-domain>`，应用域名 `*.<app-domain>`）。**严禁在任何终端输出、日志、代码或文档中回显密码、主密钥、Session/CSRF 密钥或 PAT 明文；严禁将实机验收记录或目标主机名、公网 IP、个人域名等私密环境信息写入并提交到仓库。**

1. **发版与镜像准备**：按 [项目约定](../../../AGENTS.md) 先打 `vX.Y.Z-rc.N` 预发布标签，触发 `.github/workflows/release.yml` 构建并推送多架构镜像 `ghcr.io/yumme-dev/yumme-server:vX.Y.Z-rc.N`、`ghcr.io/yumme-dev/yumme-worker:vX.Y.Z-rc.N` 与部署归档包；确认对应 GHCR 包为 Public（匿名可拉取）。**严禁未经负责人确认打正式版 tag。**
2. **部署或干净重建测试主机**：
   - **原地升级**：`k3s kubectl -n yumme-system set image` 更新 `deployment/yumme-server` 与 `deployment/yumme-worker` 镜像，随后 `k3s kubectl -n yumme-system rollout status` 确认滚动完成；
   - **干净重建**（涉及数据库基线变更或需清理残留时）：执行 `/usr/local/bin/k3s-uninstall.sh` 并清理 `/etc/yumme`、`/var/lib/rancher`（不要触碰同机其他无关服务），随后执行免 `git clone` 的单行安装 `scripts/install.sh --region <cn|global> --profile auto --version vX.Y.Z-rc.N --console-domain <console-domain> --app-domain <app-domain> --acme-email <email> --non-interactive --json`；
   - 核验：`k3s kubectl -n yumme-system get pods` 全部 `1/1 Running`，集群内仅 2 个 PVC（`yumme-postgres-data`、`yumme-rustfs-data`），无历史孤儿命名空间，默认工作空间 `default` 存在。
3. **严格 TLS 全链路联调（严禁使用 `-k` 或 `ignoreHTTPSErrors: true`）**：
   - **入口与安全基线**：`GET /` 返回 `200`，Let's Encrypt 证书链可信，响应头含严格 CSP（`script-src 'self'`）；会话 Cookie `yumme_csrf` 有效期 7 天（`Max-Age=604800`），CSRF 校验失败返回 `X-Yumme-Error: csrf_invalid`。
   - **无头 Playwright UI 走查**：默认深色主题、亮暗切换、本地字体零外链、四档响应式（`375 / 768 / 1024 / 1440`）无横向裁切，清除 `yumme_csrf` 后原位静默自愈。
   - **Cookie/CSRF RPC 与 CLI**：登录态会话 RPC 冒烟；通过 `CreateAccessToken` 签发临时 PAT（仅保存在内存变量并用后撤销），在隔离 `--config-dir` 下验证 `yumme` CLI，含 `yumme deploy --image` 部署非 root 镜像至 `prod-default` 并验证公网 Let's Encrypt HTTPS 返回 `200`。
   - **远程 `/mcp`**：`GET /.well-known/oauth-protected-resource/mcp`（`200`）；未携带凭证 `POST /mcp` 返回 `401`；携带 Bearer PAT 验证 `initialize`、`tools/list`、`tools/call`。
4. **撤销与收尾清理**：
   - 停止、归档并删除全部临时测试应用，核实 `prod-default` 无残留资源；
   - 在 `finally` / `trap` 中调用 `IdentityService/RevokeAccessToken` 撤销临时 PAT，核验已撤销 PAT 访问立即返回 `401`；
   - 清理本机临时文件（`/tmp` 临时目录与 cookie jar）；
   - 检查 `k3s kubectl logs -n yumme-system deploy/yumme-server` 与 `deploy/yumme-worker` 日志确认无异常错误循环。

## 常见坑与汇报口径

- **自签 CA 站点与无头浏览器**：若验收集群仍使用自签 CA，内置无头浏览器沙箱可能直接断开连接；接口与协议仍坚持使用 `--cacert` / `SSL_CERT_FILE` 严格校验证书链，浏览器 UI 走查需在可信公网证书域名或同版内嵌构建的本机浏览器完成，并在结论中如实写明限制。
- **汇报口径**：只在对话回复中如实报告本次最后一次编辑之后实际运行且直接观测到的命令、通过用例数与具体现象；未运行的项目明确标出待验证，**不将验收记录写入或提交到仓库**。

## 关联文档

- [技术测试与验证入口](../../../docs/technical.md#8-测试与验证入口)
- [部署注意事项与当前限制](../../../docs/operations.md#7-部署注意事项与当前限制)
