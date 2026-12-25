# 架构总览

两张图帮助快速建立全局认识：**部署架构**回答"进程跑在哪、怎么连"，**代码模块分层**回答"代码怎么归类、依赖朝哪流"。约定与细则见 [技术文档](technical.md)，实际配置见 [运维手册](operations.md)。

## 一、部署架构

```mermaid
flowchart TB
    subgraph clients["客户端"]
        browser["浏览器：React 控制台<br/>（二进制内嵌，无需单独前端部署）"]
        agent["CLI / Agent<br/>（CLI 与远程 MCP 均支持 PAT 或 OAuth）"]
    end

    subgraph control["控制面进程 bin/yumme-server serve（模块化单体）"]
        public_listener["公共监听 :8080<br/>页面 + /api Connect RPC + /oauth<br/>+ /mcp 远程 MCP（PAT 直接可用，OAuth 授权后可用）<br/>+ /webhooks/git/ Git Webhook + /ws/ 容器 Web 终端<br/>+ /transfer 源码与产物传输"]
        admin_listener["管理监听 :8082（只绑回环）<br/>/healthz + /metrics（--metrics-pull）<br/>公网不可达"]
        worker_listener["worker 网关 :8443<br/>mTLS 双向流长连接"]
        services["业务域服务<br/>账号 / 空间 / 应用 / 构建 / 部署 / 审计<br/>zap JSON 日志 + OTel SDK"]
        public_listener --> services
        worker_listener --> services
    end

    subgraph instance_infra["实例基础设施"]
        pg[("PostgreSQL<br/>业务事实源")]
        redis[("Redis<br/>会话 + 在线 TTL")]
        objectstore[("RustFS（S3 兼容）<br/>源码归档")]
        victoria[("VictoriaLogs / VictoriaMetrics<br/>构建日志、部署事件与指标外迁（可选）")]
    end

    subgraph worker_node["worker 集群（可多集群，可在客户网络）"]
        workerproc["bin/yumme-worker run<br/>集群级：每 k3s 集群 1 个无状态容器<br/>mTLS 证书与状态存 K8s Secret（0 PVC）<br/>journal 保证事件不丢、重投幂等"]
        subgraph k3s["k3s 集群"]
            buildkit["无状态 rootless BuildKit DaemonSet<br/>yumme-buildkit / yumme-buildkit-dedicated"]
            apprt["应用运行时 Deployment<br/>命名空间 &lt;env&gt;-&lt;space&gt;（prod 为 prod-&lt;space&gt;）"]
            registry[("输出镜像仓库 registry:2<br/>All-in-One 默认内置（S3 后端，可关闭）<br/>全局管理员统一管理，可改用外部仓库")]
        end
    end

    traefik["Traefik Ingress（集群内置）"]
    collector["OTel Collector（可选）"]
    prometheus["Prometheus（可选）"]

    browser -->|"HTTPS"| public_listener
    agent -->|"Connect RPC / Streamable HTTP MCP"| public_listener
    services --> pg
    services --> redis
    services --> objectstore
    workerproc -->|"mTLS 注册（一次性注册码）+ 双向流"| worker_listener
    workerproc -->|"buildctl 直连构建"| buildkit
    workerproc -->|"驱动、观察与按需 pods/log"| apprt
    buildkit -->|"push 镜像"| registry
    apprt -->|"pull 镜像"| registry
    visitors["终端用户"] -->|"应用名-后缀.应用根域名"| traefik
    traefik --> apprt
    services -.->|"构建日志/事件与指标查询（外迁可选，victoria-*-url）"| victoria
    prometheus -->|"pull /metrics"| admin_listener
    services -.->|"OTLP push（--otel-endpoint）"| collector
    workerproc -.->|"OTLP push"| collector
```

部署要点速查：

| 项 | 说明 |
|---|---|
| 常驻进程 | 控制面（支持多副本 HA）+ 集群级 worker ×1（每 k3s 集群一个）+ BuildKit DaemonSet |
| 按需客户端 | CLI（`yumme`）——不新增任何常驻服务 |
| 控制面监听 | :8080 页面/API/传输（传输自带 10 分钟截止，业务 30s 超时预算）、:8082 管理面 /healthz 与 /metrics 只绑回环、:8443 worker mTLS |
| 数据与备份 | PostgreSQL（事实源）+ master-key 必须成套备份；对象存储里的源码归档是可再生的缓冲，建议同点备份但非恢复前提。控制面无状态，不依赖本地磁盘 |
| 命名约定 | 构建 `build-<空间名>`、运行 `prod-<空间名>`、Deployment `<应用名>-<部署名>`、地址 `<应用名>-<后缀>.<根域名>` |
| 网络边界 | worker 主动外连控制面，客户网络只需放行控制面 8443 入站；运行命名空间只放行同命名空间与 Traefik 入站 |
| 可观测性 | pull：serve `--metrics-pull` 暴露 `/metrics`；push：`--otel-endpoint`（或 `OTEL_EXPORTER_OTLP_ENDPOINT`）推 OTLP，三进程统一 |
| 一次性命令 | `migrate`（带锁迁移）、`admin init`（首位全局管理员）、`yumme-worker register`（一次性注册码登记） |

## 二、代码模块分层

```mermaid
flowchart TB
    subgraph entry["① 入口装配"]
        cmdsrv["cmd/yumme-server<br/>控制面分发件"]
        cmdcli["cmd/yumme<br/>按需客户端分发件"]
        cmdworker["cmd/yumme-worker<br/>集群级执行进程"]
        cpcli["controlplane/cli<br/>serve · migrate · admin"]
        cpsrv["controlplane/server<br/>装配全部域服务与网关"]
        webui["controlplane/webui<br/>嵌入 React SPA"]
    end

    subgraph edge["② 传输与聚合"]
        tr["transport<br/>Connect handlers"]
        wg["transport/workergateway<br/>控制面 mTLS 网关"]
        wc["transport/workerclient · transport/workercli<br/>长连接、命令装配与 journal"]
        ccli["transport/clientcli<br/>CLI 客户端"]
        term["transport/terminal<br/>WebSocket 容器终端桥接"]
        mcp["bff/console · bff/mcp<br/>控制台只读聚合 · 实例级远程 MCP（PAT / OAuth）"]
    end

    subgraph domains["③ 业务领域 internal/domains"]
        d1["账号与权限<br/>identity · session · oauth · authorization · audit"]
        d2["平台资源<br/>workspace · application · buildsecret · runtimeconfig"]
        d3["构建与执行<br/>build · deployment · source · gitsource<br/>inventory · enrollment"]
    end

    subgraph infra["④ 基础设施 internal/infra"]
        i1["store：GORM + gen DAO + goose 迁移"]
        i2["kube（k3s 适配） · kubeexec（容器 exec） · workerexec（执行内核）<br/>buildrunner（构建 Pod 逻辑）"]
        i3["registryclient · sourcearchive · objectstore（S3） · testkit<br/>gitclone（Git 浅克隆） · victoria（日志 / 指标）"]
    end

    subgraph common["⑤ 公共库 internal/lib（域无关）"]
        cm1["naming：命名规范校验 · catalog：内置应用模板目录<br/>runtimeconfig：运行配置与端口校验 · buildinfo：版本注入"]
        cm2["observability：trace · metric · log"]
        cm3["security：密钥盒 / ID / 摘要 · clientip：来源解析"]
        cm4["startupconfig：启动配置 · workerprotocol：worker 命令协议"]
    end

    contract["契约：api/platform/v1 → gen/go（Go）+ web/src/gen（TS）"]
    webapp["web/ React SPA（Tailwind 4 + shadcn/ui）"]

    cmdsrv --> cpcli
    cmdsrv --> webui
    cmdcli --> ccli
    cmdworker --> wc
    cmdr --> i2
    wc --> i2
    cpcli --> cpsrv
    cpsrv --> mcp
    cpsrv --> term
    cpsrv --> tr
    cpsrv --> wg
    tr --> domains
    mcp --> domains
    term --> wg
    wg --> domains
    domains --> infra
    tr -.-> contract
    ccli -.-> contract
    wc -.-> contract
    wg -.-> contract
    webapp -.-> contract
    entry -.-> cm2
    edge -.-> cm2
    domains -.-> cm2
    infra -.-> cm2
```

分层规则（详见 [后端代码分层与模块化](../.agents/skills/yumme-backend/SKILL.md#后端代码分层与模块化)）：

1. **依赖严格单向**：①→②→③→④；公共库⑤不依赖任何业务域，领域不 import 传输与装配细节。
2. **域内高内聚**：模型、数据访问、服务同域组织；域间只通过对方显式导出的接口依赖，禁止跨域直查对方数据表或引用内部 struct。
3. **数据访问收口**：常规 CRUD 走 GORM（gen DAO 按域渗透中），复杂 SQL（CTE、锁、RETURNING）集中在各域的数据访问文件；PG 特有能力一律以英文注释标注数据库专有（PostgreSQL-specific）并写明 MySQL 替代方案（新增与修改的代码注释一律使用英文）——业务代码不出现 SQL 字符串。
4. **可观测性统一**：三信号 SDK 初始化只在 `internal/lib/observability`；业务侧只取 logger（`LoggerFrom(ctx)` 注入 trace_id）与 meter。
5. **分发边界**：`yumme-server` 嵌入 Web 并提供网关服务端；`yumme-worker` 消费 proto 命令并依赖纯运行配置类型与校验。`make check-binary-deps` 检查三个入口各自的依赖。
