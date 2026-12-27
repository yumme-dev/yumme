import { Plug } from "lucide-react";
import { CliInstallCommandBlock, cliLoginCommand } from "./cli-install-hint";
import { CopyButton, CopyableValue } from "./copyable-value";
import { Notice } from "./console-kit";
import { Button } from "./ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "./ui/dialog";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "./ui/tabs";

export function ConnectionGuide({
  triggerLabel = "接入指南",
  defaultTab = "cli",
  triggerVariant = "outline",
}: {
  triggerLabel?: string;
  defaultTab?: "cli" | "mcp" | "api";
  triggerVariant?: "outline" | "secondary" | "default" | "ghost";
} = {}) {
  const origin = typeof window !== "undefined" ? window.location.origin : "";
  const host = origin || "https://your-yumme-host";
  const mcpURL = `${host}/mcp`;
  const cliLogin = cliLoginCommand(origin);
  const cliTokenSave = `yumme auth token --server ${host} --token-stdin`;
  const cliEnvSnippet = `export YUMME_SERVER=${host}\nexport YUMME_TOKEN=<你的个人访问令牌>`;
  const cliVerify = "yumme workspace list";
  const mcpOAuthSnippet = JSON.stringify({ mcpServers: { yumme: { url: mcpURL } } }, null, 2);
  const mcpPatSnippet = JSON.stringify(
    {
      mcpServers: {
        yumme: {
          url: mcpURL,
          headers: {
            Authorization: "Bearer <你的个人访问令牌>",
          },
        },
      },
    },
    null,
    2,
  );
  const apiCurlSnippet = [
    `curl -fsS -X POST "${host}/api/platform.v1.WorkspaceService/ListWorkspaces" \\`,
    `  -H "Authorization: Bearer <你的个人访问令牌>" \\`,
    `  -H "Content-Type: application/json" \\`,
    `  -H "Connect-Protocol-Version: 1" \\`,
    `  -d '{}'`,
  ].join("\n");

  return (
    <Dialog>
      <DialogTrigger asChild>
        <Button variant={triggerVariant} size="sm"><Plug />{triggerLabel}</Button>
      </DialogTrigger>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>CLI、远程 MCP 与 HTTP API 接入指南</DialogTitle>
          <DialogDescription>
            CLI、远程 MCP 和 HTTP API 都同时支持个人访问令牌（PAT）与 OAuth 授权，并共用同一套层级权限（预设含「只读查看」「CI/CD 构建部署」「日常开发读写」）。
          </DialogDescription>
        </DialogHeader>
        <Tabs defaultValue={defaultTab} className="min-w-0">
          <TabsList className="flex h-auto flex-wrap">
            <TabsTrigger value="cli">CLI 接入</TabsTrigger>
            <TabsTrigger value="mcp">远程 MCP</TabsTrigger>
            <TabsTrigger value="api">HTTP API</TabsTrigger>
          </TabsList>

          <TabsContent value="cli" className="mt-3 min-w-0 space-y-4">
            <section className="space-y-2">
              <h3 className="text-sm font-medium">第 1 步：安装 CLI</h3>
              <div className="rounded-md border bg-surface-subtle/60 p-3.5">
                <CliInstallCommandBlock origin={origin} />
              </div>
            </section>

            <section className="space-y-3">
              <h3 className="text-sm font-medium">第 2 步：选择一种方式认证</h3>

              <div className="space-y-2 rounded-md border bg-surface-subtle/60 p-3.5">
                <div className="text-xs font-medium text-foreground">方式 A：浏览器 OAuth 登录（日常开发推荐，支持自动续期）</div>
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-card px-3 py-2">
                  <code className="min-w-0 flex-1 break-all text-xs">{cliLogin}</code>
                  <CopyButton value={cliLogin} text="复制命令" label="CLI 登录命令" />
                </div>
                <p className="text-xs text-muted-foreground">
                  默认请求 <code>workspace app</code> 并启用离线访问（最长 30 天），在浏览器确认页面可自由勾选或缩减权限。只需查询时可加 <code>--read-only</code>；CI 最小权限也可加 <code>--scope workspace:read,app:read,app:deploy</code>。
                </p>
              </div>

              <div className="space-y-2.5 rounded-md border bg-surface-subtle/60 p-3.5">
                <div className="text-xs font-medium text-foreground">方式 B：使用个人访问令牌 PAT（适合脚本、CI/CD 或无浏览器环境）</div>
                <div className="space-y-1.5">
                  <div className="text-xs text-muted-foreground">交互保存（推荐，避免令牌进入命令历史）</div>
                  <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-card px-3 py-2">
                    <code className="min-w-0 flex-1 break-all text-xs">{cliTokenSave}</code>
                    <CopyButton value={cliTokenSave} text="复制命令" label="CLI PAT 保存命令" />
                  </div>
                  <p className="text-xs text-muted-foreground">
                    运行后直接粘贴<strong>令牌原文</strong>（<code>ym_pat_...</code>，<strong>不要加 <code>Bearer</code></strong>），按回车后按 <code>Ctrl+D</code>（Windows 按 <code>Ctrl+Z</code> 回车）结束输入。
                  </p>
                </div>
                <div className="space-y-1.5 border-t pt-2.5">
                  <div className="text-xs text-muted-foreground">环境变量（CI/CD）</div>
                  <div className="space-y-2 rounded-md border bg-card p-3">
                    <pre className="overflow-x-auto text-xs leading-relaxed">{cliEnvSnippet}</pre>
                    <CopyButton value={cliEnvSnippet} text="复制环境变量" label="CLI 环境变量" />
                  </div>
                  <p className="text-xs text-muted-foreground">
                    <code>YUMME_TOKEN</code> 同样填 <code>ym_pat_...</code> 原文，不要加 <code>Bearer</code>。
                  </p>
                </div>
              </div>
            </section>

            <section className="space-y-2">
              <h3 className="text-sm font-medium">第 3 步：验证接入（只读）</h3>
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3.5 py-2.5">
                <code className="min-w-0 flex-1 break-all text-xs">{cliVerify}</code>
                <CopyButton value={cliVerify} text="复制命令" label="CLI 验证命令" />
              </div>
              <p className="text-xs text-muted-foreground">
                返回工作空间 JSON 即表示接入成功（只读令牌也能运行）；执行部署需要 <code>app:deploy</code>，修改配置需要 <code>app:config</code>。
              </p>
            </section>
          </TabsContent>

          <TabsContent value="mcp" className="mt-3 min-w-0 space-y-4">
            <div className="flex min-w-0 flex-wrap items-center justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3.5 py-2.5 text-sm">
              <span className="font-medium">远程 MCP 地址</span>
              <CopyableValue value={mcpURL} label="远程 MCP 地址" truncate={false} />
            </div>

            <section className="space-y-2 rounded-md border bg-surface-subtle/60 p-3.5">
              <div className="text-xs font-medium text-foreground">方式 A：OAuth 浏览器登录（适合支持远程 OAuth 的客户端，如 Claude Code / Cursor / Codex）</div>
              <div className="space-y-2 rounded-md border bg-card p-3">
                <pre className="overflow-x-auto text-xs leading-relaxed">{mcpOAuthSnippet}</pre>
                <CopyButton value={mcpOAuthSnippet} text="复制 JSON 配置" label="MCP OAuth 配置" />
              </div>
              <p className="text-xs text-muted-foreground">
                首次连接时客户端会自动打开浏览器授权，在页面使用统一权限树选择「只读查看」「CI/CD 构建部署」「日常开发读写」或细分权限并确认即可。
              </p>
            </section>

            <section className="space-y-2.5 rounded-md border bg-surface-subtle/60 p-3.5">
              <div className="text-xs font-medium text-foreground">方式 B：个人访问令牌 PAT（通用，无需 OAuth，适合支持自定义请求头的 MCP 客户端）</div>
              <div className="space-y-2 rounded-md border bg-card p-3">
                <pre className="overflow-x-auto text-xs leading-relaxed">{mcpPatSnippet}</pre>
                <CopyButton value={mcpPatSnippet} text="复制 PAT 配置" label="MCP PAT 配置" />
              </div>
              <Notice tone="info">
                <ul className="list-disc space-y-1 pl-4 text-xs">
                  <li>在 JSON <code>headers</code> 或原始 HTTP 请求头中，必须带前缀 <code>Bearer </code>（中间有一个空格），例如 <code>Bearer ym_pat_...</code>。</li>
                  <li>如果客户端表单提供单独的「Bearer Token」输入框，只需粘贴 <code>ym_pat_...</code> 原文，不要重复填写 <code>Bearer</code>。</li>
                </ul>
              </Notice>
            </section>

            <p className="text-xs text-muted-foreground">
              <strong>验证接入</strong>：连接后让 AI 助手调用只读工具 <code>me_get</code> 或 <code>workspace_list</code> 验证连通；需创建构建、部署或改配置时，请授予 <code>app:deploy</code> 或 <code>app:config</code>。
            </p>
          </TabsContent>

          <TabsContent value="api" className="mt-3 min-w-0 space-y-4">
            <div className="space-y-1.5 text-sm text-muted-foreground">
              <p>
                Connect RPC 接口前缀为 <code className="inline-code break-all">{host}/api</code>，请求头需携带 <code className="inline-code break-all">Authorization: Bearer &lt;你的个人访问令牌&gt;</code>（注意 <code>Bearer</code> 后有一个空格）。
              </p>
            </div>
            <section className="space-y-2 rounded-md border bg-surface-subtle/60 p-3.5">
              <div className="text-xs font-medium text-foreground">只读验证命令（curl）</div>
              <div className="space-y-2 rounded-md border bg-card p-3">
                <pre className="overflow-x-auto text-xs leading-relaxed">{apiCurlSnippet}</pre>
                <CopyButton value={apiCurlSnippet} text="复制 curl 命令" label="HTTP API 验证命令" />
              </div>
            </section>
            <p className="text-xs text-muted-foreground">
              返回工作空间列表 JSON 即表示认证通过；个人令牌和 OAuth 令牌均不能调用修改密码或个人凭证管理接口。
            </p>
          </TabsContent>
        </Tabs>
      </DialogContent>
    </Dialog>
  );
}
