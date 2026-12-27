# GitHub CI/CD 接入指南（GHCR + Yumme 自动部署）

本文说明如何把 GitHub 仓库的持续集成与持续部署接入 Yumme，覆盖两种方案：GitHub Actions 构建镜像推送 GHCR 后用 `yumme deploy --image` 自动部署（方案 A），以及 Yumme 内置 Git 拉取 + GitHub Push Webhook 自动构建（方案 B），并解释 Yumme 自身仓库的 CI/CD 工作流。面向人类工程师与 AI Agent，所有命令均可直接复制。

## 1. 概述与方案对比

| 维度 | 方案 A：GitHub Actions → GHCR → `yumme deploy --image` | 方案 B：Yumme 内置 Git 拉取 + Push Webhook |
| --- | --- | --- |
| 触发方式 | push 到 main 先过测试门禁，再由 CI 构建镜像并触发发布 | push 到已配置分支，由 Yumme 直接拉取源码构建 |
| CI YAML | 需要维护一份 deploy workflow | 零 CI YAML，控制台配置即可 |
| 测试 / Lint 门禁 | 构建前强制执行，失败即不部署 | 无（可在 Yumme 构建配置中补充） |
| 宿主机负载 | 零编译负载，构建发生在 GitHub Runner | 构建消耗 Yumme 节点资源 |
| 多架构（amd64/arm64） | docker buildx 原生支持 | 跟随 Yumme 应用构建配置 |
| 镜像存放 | GHCR 或任意 OCI 兼容仓库 | Yumme 内置镜像仓库 |
| 适用场景 | 生产项目、需要前置 CI 门禁、已有 Dockerfile、2C4G 等小主机 | 个人项目、快速接入、无复杂前置流程 |

推荐：正式项目优先方案 A；想最快跑通先用方案 B，两者不冲突，可按仓库共存。

## 2. 方案 A：GitHub Actions → GHCR → Yumme 自动部署

### 2.1 前置准备（Yumme 控制台）

1. 在 Yumme 控制台创建应用（可选「直接部署镜像」模式，或任意已有应用），保存并确认运行配置（端口、健康检查、环境变量等）。运行配置未确认会导致发布预检失败。
2. 创建专用的 Yumme 个人访问令牌（PAT）：建议用具备该应用部署权限的普通账号创建，并在权限选择器中勾选 **「CI/CD 构建部署」** 预设（包含 `workspace:read`、`app:read`、`app:deploy`；PAT 默认仅含只读权限 `workspace:read`、`app:read`，无法触发部署），不要复用管理员长期令牌或授予 `platform` 权限；切勿把令牌写入公开日志或提交进仓库。也可本地执行 `yumme auth token --token-stdin` 保存 PAT（直接粘贴 `ym_pat_...` 原文，不要加 `Bearer`）。
3. 获取 `workspace_id` 与 `application_id`：可在控制台 URL 中读取，或用 CLI 查询：
   ```bash
   yumme workspace list
   yumme app list --workspace <workspace_id>
   ```
4. （可选，仅 GHCR 镜像保持 Private 时）在 Yumme「平台管理 → 镜像仓库」添加 `ghcr.io`：
   - 地址 `https://ghcr.io`，仓库前缀填小写的 `<owner>`；
   - 用户名填 GitHub 用户名，密码填具备 `read:packages` 权限的 GitHub PAT；
   - 执行验证并记录返回的 `registry_id`。
   若 GitHub Package 已设为 Public，则无需配置。

### 2.2 GitHub 仓库配置清单（Variables & Secrets）

| 类型 | 名称 | 必填 | 说明 |
| --- | --- | --- | --- |
| Secret | `YUMME_TOKEN` | 是 | Yumme PAT，用于调用部署 API |
| Variable | `YUMME_SERVER` | 是 | 实例根地址，如 `https://yumme.example.com` |
| Variable | `YUMME_WORKSPACE` | 是 | 工作空间 ID |
| Variable | `YUMME_APPLICATION` | 是 | 应用 ID |
| Variable | `YUMME_REGISTRY_ID` | 否 | 私有 GHCR 镜像时填 Yumme 中 `ghcr.io` 仓库的 ID |
| Variable | `YUMME_CLI_VERSION` | 否 | 固定 CLI 版本（如 `v0.2.0-rc.1`），缺省取最新发布 |

用 GitHub CLI 一次配齐：

```bash
gh secret set YUMME_TOKEN
gh variable set YUMME_SERVER --body "https://yumme.example.com"
gh variable set YUMME_WORKSPACE --body "<workspace_id>"
gh variable set YUMME_APPLICATION --body "<application_id>"
gh variable set YUMME_REGISTRY_ID --body "<registry_id>"   # 仅私有镜像需要
```

### 2.3 完整可复制的 `.github/workflows/deploy-yumme.yml`

```yaml
name: Deploy to Yumme

on:
  push:
    branches: [main]
  workflow_dispatch:

permissions:
  contents: read
  packages: write

# 同一应用的发布串行执行，避免相互覆盖
concurrency:
  group: deploy-yumme
  cancel-in-progress: false

jobs:
  deploy:
    name: 构建镜像并发布到 Yumme
    runs-on: ubuntu-latest
    timeout-minutes: 25
    env:
      YUMME_CLI_VERSION: ${{ vars.YUMME_CLI_VERSION || 'latest' }}
    steps:
      - name: 检出代码
        uses: actions/checkout@v4

      - name: 运行测试门禁（示例占位，替换为真实测试命令）
        run: |
          # 在此运行单元测试、Lint 等前置检查，失败即中止部署
          echo "no tests configured"

      - name: 计算镜像名与短 SHA
        id: meta
        run: |
          # GHCR 镜像路径必须全小写
          image="ghcr.io/$(printf '%s' "${GITHUB_REPOSITORY}" | tr '[:upper:]' '[:lower:]')"
          echo "image=${image}" >> "$GITHUB_OUTPUT"
          echo "short_sha=${GITHUB_SHA::7}" >> "$GITHUB_OUTPUT"

      - name: 配置 Docker Buildx
        uses: docker/setup-buildx-action@v3

      - name: 登录 GHCR
        uses: docker/login-action@v3
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}

      - name: 构建并推送镜像
        uses: docker/build-push-action@v6
        with:
          context: .
          file: ./Dockerfile
          push: true
          tags: |
            ${{ steps.meta.outputs.image }}:main
            ${{ steps.meta.outputs.image }}:sha-${{ steps.meta.outputs.short_sha }}
          cache-from: type=gha
          cache-to: type=gha,mode=max

      - name: 下载并校验 yumme CLI
        run: |
          base="https://github.com/yumme-dev/yumme/releases"
          if [ "${YUMME_CLI_VERSION}" = "latest" ]; then
            prefix="${base}/latest/download"
          else
            prefix="${base}/download/${YUMME_CLI_VERSION}"
          fi
          curl -fsSL -o yumme-linux-amd64 "${prefix}/yumme-linux-amd64"
          curl -fsSL -o SHA256SUMS.txt "${prefix}/SHA256SUMS.txt"
          grep '  yumme-linux-amd64$' SHA256SUMS.txt | sha256sum -c -
          mv yumme-linux-amd64 yumme
          chmod +x yumme
          ./yumme version

      - name: 发布镜像到 Yumme
        env:
          YUMME_SERVER: ${{ vars.YUMME_SERVER }}
          YUMME_TOKEN: ${{ secrets.YUMME_TOKEN }}
          YUMME_WORKSPACE: ${{ vars.YUMME_WORKSPACE }}
          YUMME_APPLICATION: ${{ vars.YUMME_APPLICATION }}
          YUMME_REGISTRY_ID: ${{ vars.YUMME_REGISTRY_ID }}
        run: |
          ref="${{ steps.meta.outputs.image }}:sha-${{ steps.meta.outputs.short_sha }}"
          args=(deploy --image "${ref}")
          if [ -n "${YUMME_REGISTRY_ID}" ]; then
            args+=(--registry "${YUMME_REGISTRY_ID}")
          fi
          # 首次接入可先加 --dry-run 只做预检验证目标与凭据
          ./yumme "${args[@]}" --dry-run
          ./yumme "${args[@]}"
```

说明：

- CLI 通过环境变量 `YUMME_SERVER` / `YUMME_TOKEN` / `YUMME_WORKSPACE` / `YUMME_APPLICATION` 定位目标，**不需要** `yumme use` 目录绑定或本地项目文件，天然适合 CI 环境。
- 最后一步默认阻塞等待发布结束：输出 `SUCCEEDED` 才算成功，`FAILED`/`SUPERSEDED` 会让 Job 失败。若希望受理后立即返回、由控制面继续处理，给 `yumme deploy --image` 追加 `--no-wait`（注意此时 CI 绿不代表发布成功，需另行观察 `yumme deploy list`）。
- `--registry <id>` 仅在镜像为私有且 Yumme 侧配置了 `ghcr.io` 凭据时需要；公共镜像可省略。

### 2.4 常见问题排查

| 现象 | 原因与处理 |
| --- | --- |
| 报错 `RUNTIME_CONFIG_UNCONFIRMED`（退出码 6） | 应用运行配置未确认：先在控制台保存并确认端口、健康检查等配置，再重跑部署 |
| Pod 事件 `ImagePullBackOff` | GHCR 组织/个人包默认 Private：要么在 GitHub Package Settings 设为 Public，要么在 Yumme 配置 `ghcr.io` 仓库凭据并在部署命令传入 `--registry <id>` |
| 报错 `CONFLICT`（退出码 6） | 同一应用已有进行中的发布：等待当前发布结束再触发；保留 workflow 的 `concurrency` 串行队列可从源头避免 |
| GHCR 推送 403 | 仓库 `permissions` 缺少 `packages: write`，或使用的是组织仓库但包策略限制 |

## 3. 方案 B：Yumme 内置 Git 拉取 + GitHub Webhook（零 CI YAML）

步骤 1：在应用「构建 → 构建设置」填写 HTTPS 仓库地址与分支（私有仓库填只读 PAT 作为凭据），勾选「自动发布」与「启用 Webhook」，保存后**立即复制**仅展示一次的：

- Webhook URL：`https://<console>/webhooks/git/<token>`
- Webhook Secret：用于 GitHub 签名校验的随机密钥

步骤 2：在 GitHub 仓库 `Settings → Webhooks → Add webhook`：

- Payload URL：粘贴上一步的 Webhook URL
- Content type：`application/json`
- Secret：粘贴上一步的 Webhook Secret
- 事件：选 `Just the push event`

触发语义：Yumme 自动校验 `X-Hub-Signature-256` 签名；仅匹配已配置分支的 push 才触发构建并按需自动发布。非目标分支或删除分支的推送返回 200 但被忽略。

## 4. Yumme 自身仓库的 CI/CD 工作流说明

- [`.github/workflows/ci.yml`](../.github/workflows/ci.yml)：PR 与 push 到 `main` 执行全量前后端单测、静态检查与真实存储集成测试；push 到 `main` 通过后由 `publish-images` 任务自动构建并推送：
  - `ghcr.io/yumme-dev/yumme-server:main` 与 `:sha-<7位短SHA>`（`linux/amd64` + `linux/arm64` 双架构）
  - `ghcr.io/yumme-dev/yumme-worker:main` 与 `:sha-<7位短SHA>`（`linux/amd64` + `linux/arm64` 双架构）
  - 该任务不推送 `:latest`；镜像使用 GitHub Actions 缓存加速（`cache-from/cache-to: type=gha`）。
- [`.github/workflows/release.yml`](../.github/workflows/release.yml)：推送 `v*` 标签时（按项目约定先推 `-rc.N` 预发布用于实机验收，确认后再推正式版）自动发布 `yumme` CLI（`linux`/`darwin`、`amd64`/`arm64`）、部署清单包（`yumme-deploy-<tag>.tar.gz` + `SHA256SUMS.txt`）与多架构 GHCR 服务端/worker 镜像（含 `:latest`）；服务端与 worker 均通过容器镜像分发，不再提供裸二进制下载。

## 5. AI Agent 自动接入检查清单

供 Claude / Codex / Antigravity 等 Agent 按步骤完成接入，逐项执行并勾选：

1. [ ] 检测仓库 Dockerfile：确认路径、基础镜像与应用监听端口，无则先补一个最小可用 Dockerfile。
2. [ ] 检查 / 读取 Yumme 目标：经 `yumme` CLI（`yumme workspace list`、`yumme app list`）或远端 `/mcp` 获取 `workspace_id`、`application_id`；确认目标应用的运行配置已确认（端口 / 健康检查）。
3. [ ] 写入 GitHub 凭据：`gh secret set YUMME_TOKEN`；`gh variable set` 依次写入 `YUMME_SERVER`、`YUMME_WORKSPACE`、`YUMME_APPLICATION`；私有 GHCR 镜像另配 Yumme `ghcr.io` 仓库并 `gh variable set YUMME_REGISTRY_ID`。
4. [ ] 生成本文 2.3 节的 `.github/workflows/deploy-yumme.yml`（按仓库实际 Dockerfile 路径与测试命令调整）。
5. [ ] 先验通预检：本地或 CI 执行 `yumme deploy --image <镜像引用> --dry-run`，确认解析出的工作空间 / 应用 / 镜像引用无误。
6. [ ] 触发一次实测发布（push 或 `gh workflow run`），用 `yumme deploy list` 或 workflow 日志核验发布输出 `SUCCEEDED`。
7. [ ] 全程禁止在文档、日志或提交中包含真实邮箱、真实域名与真实令牌；示例一律使用 `yumme.example.com` 等占位符。
