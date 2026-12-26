import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useSearch } from "@tanstack/react-router";
import { Plug } from "lucide-react";
import { Button } from "../components/ui/button";
import { Checkbox } from "../components/ui/checkbox";
import { ConfirmAction, Empty, Heading, Notice, QueryState } from "../components/console-kit";
import { CopyButton, CopyableValue } from "../components/copyable-value";
import { CliInstallCommandBlock, cliLoginCommand } from "../components/cli-install-hint";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge } from "../components/status-badge";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../components/ui/tabs";
import { platform } from "../lib/platform";
import { useUser } from "../lib/queries";
import { AccountLayout } from "./account";

type Consent = {
  requestId: string;
  csrfToken: string;
  formCsrfToken: string;
  clientName: string;
  clientId: string;
  clientSource: string;
  resource: string;
  scopes: string[];
  offlineAccess: boolean;
};
const validRequest = (value: string) => /^req_[A-Za-z0-9_-]{20,100}$/.test(value);

export function ConnectionsPage() {
  const user = useUser();
  const client = useQueryClient();
  const key = ["oauth-connections", user.id, user.authVersion.toString()];
  const query = useQuery({ queryKey: key, queryFn: ({ signal }) => platform.listConnections(signal), retry: false });
  const origin = typeof window !== "undefined" ? window.location.origin : "";
  const mcpURL = `${origin}/mcp`;
  const cliSnippet = cliLoginCommand(origin);
  const mcpSnippet = JSON.stringify({ mcpServers: { yumme: { url: mcpURL } } }, null, 2);

  return (
    <AccountLayout
      active="connections"
      description="Agent 连接由当前账户拥有；授权后的 API、CLI 与远程 MCP 权限与当前账户实时一致。"
    >
      <div className="stack">
        <section className="section space-y-4">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div>
              <h2 className="section-title">远程 MCP 与 CLI 接入</h2>
              <p className="mt-1 text-sm text-muted-foreground">
                统一使用实例地址接入远程 MCP，同时支持浏览器 OAuth 登录与个人访问令牌（Bearer）。
              </p>
            </div>
            <CopyableValue value={mcpURL} label="远程 MCP 地址" truncate={false} />
          </div>

          <Tabs defaultValue="cli" className="w-full">
            <TabsList>
              <TabsTrigger value="cli">CLI 登录</TabsTrigger>
              <TabsTrigger value="mcp">MCP 客户端配置</TabsTrigger>
            </TabsList>
            <TabsContent value="cli" className="mt-2 space-y-3">
              <div className="rounded-md border bg-surface-subtle/60 p-3.5">
                <CliInstallCommandBlock />
              </div>
              <div className="space-y-1.5">
                <div className="text-xs text-muted-foreground">浏览器 OAuth 登录当前实例</div>
                <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3.5 py-2.5">
                  <code className="min-w-0 flex-1 break-all text-xs">{cliSnippet}</code>
                  <CopyButton value={cliSnippet} text="复制命令" label="CLI 登录命令" />
                </div>
              </div>
            </TabsContent>
            <TabsContent value="mcp" className="mt-2">
              <div className="space-y-2.5 rounded-md border bg-surface-subtle/60 p-3.5">
                <pre className="overflow-x-auto text-xs leading-relaxed">{mcpSnippet}</pre>
                <CopyButton value={mcpSnippet} text="复制 JSON 配置" label="MCP 配置" />
              </div>
            </TabsContent>
          </Tabs>
        </section>

        <div className="space-y-3">
          <div>
            <h2 className="text-lg font-semibold">OAuth 连接记录</h2>
            <p className="mt-1 text-sm text-muted-foreground">撤销只阻止后续请求，不会取消已受理的构建或部署。</p>
          </div>
          <QueryState query={query} fallback={<TableSkeleton rows={2} cols={3} />}>
            {query.data?.connections.length ? (
              <ul className="space-y-3">
                {query.data.connections.map((connection) => (
                  <li key={connection.id} className="section space-y-3">
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      <div className="min-w-0 space-y-1">
                        <div className="flex flex-wrap items-center gap-2">
                          <h3 className="break-all font-medium">{connection.clientId}</h3>
                          <StatusBadge
                            label={connection.revoked ? "已撤销" : "已授权"}
                            tone={connection.revoked ? "neutral" : "success"}
                          />
                        </div>
                        <p className="text-xs text-muted-foreground">
                          创建于 <RelativeTime value={connection.createdAt} /> · 到期{" "}
                          <RelativeTime value={connection.expiresAt} />
                        </p>
                      </div>
                      {!connection.revoked && (
                        <ConfirmAction
                          label="撤销连接"
                          title="撤销此 Agent 连接？"
                          description="此客户端后续请求将被拒绝；已开始的构建和部署不会因此取消。"
                          destructive
                          successToast="已撤销 Agent 连接"
                          onConfirm={async () => {
                            await platform.revokeConnection(connection.id);
                            await client.invalidateQueries({ queryKey: key });
                          }}
                        />
                      )}
                    </div>
                    <dl className="grid gap-2 border-t pt-3 text-xs sm:grid-cols-2">
                      <div>
                        <dt className="text-muted-foreground">目标资源</dt>
                        <dd className="mt-0.5 break-all font-mono">{connection.resource}</dd>
                      </div>
                      <div>
                        <dt className="text-muted-foreground">授权范围</dt>
                        <dd className="mt-0.5 break-all font-mono">{connection.scopes.join(" · ") || "—"}</dd>
                      </div>
                    </dl>
                  </li>
                ))}
              </ul>
            ) : (
              <Empty
                icon={<Plug className="size-5" />}
                title="暂无 Agent 连接"
                description="从支持 OAuth 的 CLI 或 MCP 客户端发起连接，完成授权后会在这里显示。"
              />
            )}
          </QueryState>
        </div>
      </div>
    </AccountLayout>
  );
}

export function OAuthConsentPage() {
  const user = useUser();
  const search = useSearch({ strict: false }) as { request_id?: string };
  const id = search.request_id ?? "";
  const [offline, setOffline] = useState(false);
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const [finished, setFinished] = useState("");
  const query = useQuery({
    queryKey: ["oauth-consent", user.id, user.authVersion.toString(), id],
    enabled: validRequest(id),
    retry: false,
    staleTime: Infinity,
    queryFn: async ({ signal }): Promise<Consent> => {
      const response = await fetch(`/oauth/consent?request_id=${encodeURIComponent(id)}`, {
        credentials: "same-origin",
        cache: "no-store",
        signal,
      });
      if (!response.ok) throw new Error("授权请求无效、已过期或不属于当前账户。请返回客户端重新发起。");
      return response.json() as Promise<Consent>;
    },
  });

  async function decide(allow: boolean) {
    const view = query.data;
    if (!view || pending) return;
    setPending(true);
    setError("");
    const form = new FormData();
    form.set("request_id", view.requestId);
    form.set("csrf_token", view.csrfToken);
    form.set("gorilla.csrf.Token", view.formCsrfToken);
    form.set("decision", allow ? "allow" : "deny");
    if (allow && offline) form.set("offline_access", "true");
    try {
      const response = await fetch("/oauth/consent", {
        method: "POST",
        credentials: "same-origin",
        redirect: "error",
        headers: { "X-CSRF-Token": view.formCsrfToken, "X-Yumme-Response-Mode": "manual" },
        body: form,
      });
      if (!response.ok) throw new Error("授权未完成：请求已失效或授权参数无效。请重新发起授权。");
      const result = (await response.json()) as { redirect?: string };
      const target = result.redirect ? new URL(result.redirect) : undefined;
      if (
        !target ||
        (target.protocol !== "https:" &&
          !(target.protocol === "http:" && ["127.0.0.1", "[::1]", "localhost"].includes(target.hostname))) ||
        target.username ||
        target.password
      ) {
        throw new Error("授权回调地址无效，请返回客户端重新发起。");
      }
      setFinished("正在返回客户端。如果没有自动跳转，请返回客户端重新发起授权。");
      window.location.assign(target.href);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "授权请求未完成，请重试。");
    } finally {
      setPending(false);
    }
  }

  if (!validRequest(id)) {
    return (
      <div className="page max-w-2xl">
        <Notice tone="error">授权请求无效，请从客户端重新发起。</Notice>
      </div>
    );
  }

  return (
    <div className="page max-w-2xl">
      <Heading title="确认 Agent 授权" description="核对客户端与目标资源后再决定是否允许。" />
      <QueryState query={query}>
        {finished ? (
          <Notice tone="success">{finished}</Notice>
        ) : (
          query.data && (
            <div className="stack">
              <section className="section space-y-4">
                <h2 className="section-title">授权详情</h2>
                <dl className="metadata">
                  <div>
                    <dt>当前账户</dt>
                    <dd className="font-medium">{user.username}</dd>
                  </div>
                  <div>
                    <dt>客户端</dt>
                    <dd className="break-all">
                      {query.data.clientName} · <code className="inline-code">{query.data.clientId}</code>
                    </dd>
                  </div>
                  <div>
                    <dt>客户端来源</dt>
                    <dd>
                      {query.data.clientSource === "cimd-unverified-publisher"
                        ? "第三方描述，发布者未经验证"
                        : query.data.clientSource}
                    </dd>
                  </div>
                  <div>
                    <dt>目标资源</dt>
                    <dd className="break-all font-mono text-xs">{query.data.resource}</dd>
                  </div>
                </dl>
              </section>
              <section className="section space-y-4">
                <h2 className="section-title">授权权限</h2>
                <p className="text-sm text-muted-foreground">
                  允许后，该客户端将拥有与你当前账户实时一致的业务与管理权限（不含修改密码、个人访问令牌与 OAuth
                  连接管理）。你可以随时在「Agent 连接」中撤销。
                </p>
                <div className="flex flex-wrap gap-2">
                  {query.data.scopes
                    .filter((scope) => scope !== "offline_access")
                    .map((scope) => (
                      <code key={scope} className="inline-code">
                        {scope}
                      </code>
                    ))}
                </div>
                {query.data.offlineAccess && (
                  <label className="flex cursor-pointer items-start gap-3 rounded-lg border bg-surface-subtle/60 p-3.5 text-sm transition-colors hover:border-border-strong">
                    <Checkbox
                      className="mt-0.5"
                      checked={offline}
                      onChange={(event) => setOffline(event.target.checked)}
                    />
                    <span>
                      <span className="font-medium">允许离线访问</span>
                      <span className="mt-0.5 block text-xs text-muted-foreground">
                        单独同意后客户端可刷新凭证；你可以随时撤销连接。
                      </span>
                    </span>
                  </label>
                )}
              </section>
              {error && <Notice tone="error">{error}</Notice>}
              <div className="flex flex-wrap gap-3">
                <Button onClick={() => void decide(true)} disabled={pending}>
                  允许授权
                </Button>
                <Button variant="outline" onClick={() => void decide(false)} disabled={pending}>
                  拒绝
                </Button>
              </div>
            </div>
          )
        )}
      </QueryState>
    </div>
  );
}
