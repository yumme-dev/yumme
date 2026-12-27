import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useSearch } from "@tanstack/react-router";
import { ScopeSelector } from "../components/scope-selector";
import { Button } from "../components/ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Checkbox } from "../components/ui/checkbox";
import { Heading, Notice, QueryState } from "../components/console-kit";
import { useUser } from "../lib/queries";
import { canonicalizeScopes, hasPlatformScopes } from "../lib/scopes";

type Consent = {
  requestId: string;
  csrfToken: string;
  formCsrfToken: string;
  clientName: string;
  clientId: string;
  clientSource: string;
  resource: string;
  requestedScopes: string[];
  allowedScopes: string[];
  defaultScopes: string[];
  offlineAccess: boolean;
  defaultOffline: boolean;
  offlineMaxDays: number;
};
const validRequest = (value: string) => /^req_[A-Za-z0-9_-]{20,100}$/.test(value);

export function OAuthConsentPage() {
  const user = useUser();
  const search = useSearch({ strict: false }) as { request_id?: string };
  const id = search.request_id ?? "";
  const [choice, setChoice] = useState<{ id: string; enabled: boolean; days: number }>();
  const [scopeChoice, setScopeChoice] = useState<{ id: string; scopes: string[] }>();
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

  const maxDays = query.data?.offlineMaxDays ?? 30;
  const selection = choice?.id === id ? choice : undefined;
  const offline = Boolean(query.data?.offlineAccess && (selection?.enabled ?? query.data.defaultOffline));
  const days = Math.min(selection?.days ?? maxDays, maxDays);
  const selectedScopes = scopeChoice?.id === id ? scopeChoice.scopes : (query.data?.defaultScopes ?? []);
  const canonicalSelected = canonicalizeScopes(selectedScopes);

  async function decide(allow: boolean) {
    const view = query.data;
    if (!view || pending) return;
    if (allow && canonicalSelected.length === 0) {
      setError("请至少选择一项权限后再允许授权。");
      return;
    }
    setPending(true);
    setError("");
    const form = new FormData();
    form.set("request_id", view.requestId);
    form.set("csrf_token", view.csrfToken);
    form.set("gorilla.csrf.Token", view.formCsrfToken);
    form.set("decision", allow ? "allow" : "deny");
    if (allow) {
      for (const scope of canonicalSelected) {
        form.append("scope", scope);
      }
    }
    if (allow && offline) {
      form.set("offline_access", "true");
      form.set("offline_days", String(days));
    }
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
      <Heading title="确认 Agent 授权" description="核对客户端、目标资源与权限范围后再决定是否允许。" />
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
                <div className="space-y-3 text-sm">
                  <ScopeSelector
                    value={selectedScopes}
                    onChange={(next) => {
                      setScopeChoice({ id, scopes: next });
                      if (next.length > 0) setError("");
                    }}
                    allowedScopes={query.data.allowedScopes}
                    showPlatform={user.instanceAdmin && hasPlatformScopes(query.data.allowedScopes)}
                    disabled={pending}
                  />
                  <p className="text-muted-foreground">权限受账户当前角色限制，不能改密码或管理个人凭证。授权后可在「令牌与授权」随时撤销。</p>
                  <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted-foreground">
                    <span>客户端请求范围</span>
                    {query.data.requestedScopes.map((scope) => (
                      <code key={scope} className="inline-code">{scope}</code>
                    ))}
                  </div>
                </div>
                {query.data.offlineAccess && (
                  <div className="space-y-3 rounded-lg border bg-surface-subtle/60 p-3.5 text-sm">
                    <label className="flex cursor-pointer items-start gap-3">
                      <Checkbox
                        className="mt-0.5"
                        checked={offline}
                        disabled={pending}
                        onChange={(event) => setChoice({ id, enabled: event.target.checked, days })}
                      />
                      <span>
                        <span className="font-medium">允许离线访问</span>
                        <span className="mt-0.5 block text-xs text-muted-foreground">
                          {offline
                            ? "客户端可在授权期内自动刷新凭据。你可以随时在「账户 → 令牌与授权」撤销授权。"
                            : "仅允许临时访问，约 15 分钟后需重新登录。"}
                        </span>
                      </span>
                    </label>
                    {offline && (
                      <div className="flex flex-wrap items-center gap-2 border-t pt-3">
                        <label htmlFor="offline-days">离线授权有效期</label>
                        <Select
                          value={String(days)}
                          disabled={pending}
                          onValueChange={(value) => setChoice({ id, enabled: true, days: Number(value) })}
                        >
                          <SelectTrigger id="offline-days" className="w-28" aria-label="离线授权有效期">
                            <SelectValue />
                          </SelectTrigger>
                          <SelectContent>
                            {Array.from({ length: maxDays }, (_, index) => (
                              <SelectItem key={index} value={String(index + 1)}>{index + 1} 天</SelectItem>
                            ))}
                          </SelectContent>
                        </Select>
                        <span className="text-xs text-muted-foreground">最长 {maxDays} 天，刷新不会延长有效期。</span>
                      </div>
                    )}
                  </div>
                )}
              </section>
              {error && <Notice tone="error">{error}</Notice>}
              <div className="flex flex-wrap gap-3">
                <Button onClick={() => void decide(true)} disabled={pending || canonicalSelected.length === 0}>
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
