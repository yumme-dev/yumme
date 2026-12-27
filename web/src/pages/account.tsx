import { useState, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { KeyRound, Plus, UserRound } from "lucide-react";
import { z } from "zod";
import { IdentityService } from "../gen/platform/v1/identity_pb";
import { ConnectionGuide } from "../components/connection-guide";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "../components/ui/dialog";
import { ConfirmAction, DataForm, DataTable, Empty, Heading, Notice, QueryState, SecretOnce, passwordSchema } from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { RelativeTime } from "../components/relative-time";
import { SidebarLayout } from "../components/sidebar-layout";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge, StatusFromMeta } from "../components/status-badge";
import { formatTime, platform } from "../lib/platform";
import { invalidateMethods, useRPC, useUser } from "../lib/queries";
import { activeStatusMeta } from "../lib/status";

function AccountLayout({
  active,
  children,
}: {
  active: "security" | "credentials";
  children: ReactNode;
}) {
  return (
    <SidebarLayout
      navLabel="个人账户导航"
      header={
        <Heading
          title="个人账户"
          description="管理你的账户安全、个人访问令牌和客户端授权。"
        />
      }
      groups={[
        {
          items: [
            { to: "/account", label: "账户与安全", icon: UserRound, active: active === "security", exact: true },
            { to: "/account/connections", label: "令牌与授权", icon: KeyRound, active: active === "credentials" },
          ],
        },
      ]}
    >
      {children}
    </SidebarLayout>
  );
}

export function AccountPage({ credentials = false }: { credentials?: boolean }) {
  const user = useUser();
  const client = useQueryClient();
  return (
    <AccountLayout active={credentials ? "credentials" : "security"}>
      {credentials ? (
        <CredentialsPage />
      ) : (
        <div className="grid items-start gap-6 xl:grid-cols-2">
          <section className="section space-y-5">
            <div>
              <h2 className="section-title">账户资料</h2>
              <p className="mt-1 text-sm text-muted-foreground">本地身份资料由实例管理，当前不支持修改用户名。</p>
            </div>
            <dl className="metadata">
              <div>
                <dt>用户名</dt>
                <dd className="font-medium">{user.username}</dd>
              </div>
              <div>
                <dt>账户类型</dt>
                <dd>{user.instanceAdmin ? "全局管理员" : "普通用户"}</dd>
              </div>
              <div>
                <dt>账户 ID</dt>
                <dd>
                  <CopyableValue value={user.id} label="账户 ID" truncate={false} />
                </dd>
              </div>
              <div>
                <dt>状态</dt>
                <dd>
                  <StatusFromMeta meta={activeStatusMeta(user.status)} />
                </dd>
              </div>
            </dl>
          </section>

          <section className="section space-y-5">
            <div>
              <h2 className="section-title">修改密码</h2>
              <p className="mt-1 text-sm text-muted-foreground">
                修改成功后，现有会话与个人访问令牌将立即失效，需重新登录。
              </p>
            </div>
            <DataForm
              fields={[
                {
                  name: "oldPassword",
                  label: "当前密码",
                  type: "password",
                  required: true,
                  schema: z.string().min(1, "请填写当前密码。"),
                  autoComplete: "current-password",
                },
                {
                  name: "newPassword",
                  label: "新密码",
                  type: "password",
                  required: true,
                  schema: passwordSchema,
                  hint: "12～128 个字节。",
                  autoComplete: "new-password",
                },
                {
                  name: "confirm",
                  label: "确认新密码",
                  type: "password",
                  required: true,
                  schema: z.string().min(1, "请再次输入新密码以确认。"),
                  autoComplete: "new-password",
                },
              ]}
              submitLabel="更新密码并重新登录"
              onSubmit={async (values) => {
                await platform.identity.changePassword(values);
                await client.cancelQueries();
                client.clear();
                window.location.assign("/login");
              }}
            />
          </section>
        </div>
      )}
    </AccountLayout>
  );
}

function CredentialsPage() {
  const user = useUser();
  const tokens = useRPC(IdentityService.method.listAccessTokens, {});
  const connectionKey = ["oauth-connections", user.id, user.authVersion.toString()];
  const connections = useQuery({
    queryKey: connectionKey,
    queryFn: ({ signal }) => platform.listConnections(signal),
    retry: false,
  });
  const [filter, setFilter] = useState<"all" | "pat" | "oauth">("all");
  const records = [
    ...(tokens.data?.tokens ?? []).map((token) => ({
      ...token, kind: "pat" as const, revoked: Boolean(token.revokedAt),
    })),
    ...(connections.data?.connections ?? []).map((connection) => ({
      ...connection, kind: "oauth" as const, name: connection.clientId,
    })),
  ].sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt));
  const rows = records.filter((record) => filter === "all" || record.kind === filter);
  const pending = tokens.isPending || connections.isPending;
  const client = useQueryClient();
  const [open, setOpen] = useState(false);
  const [createdToken, setCreatedToken] = useState<{ plaintext: string; allowWrite: boolean } | null>(null);
  const refresh = () => invalidateMethods(client, ["ListAccessTokens"]);

  const createDialog = (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        <Button size="sm">
          <Plus />
          创建令牌
        </Button>
      </DialogTrigger>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>创建个人访问令牌</DialogTitle>
          <DialogDescription>
            只查看应用、日志和指标时选只读。构建、部署和修改配置需要读写。两种权限都受当前账户角色限制，均不能改密码或管理个人凭证。
          </DialogDescription>
        </DialogHeader>
        <DataForm
          submitLabel="创建令牌"
          toastSuccess="个人访问令牌已创建，请立即保存"
          onCancel={() => setOpen(false)}
          fields={[
            {
              name: "name",
              label: "令牌名称",
              placeholder: "例如 laptop-cli",
              required: true,
              schema: z
                .string()
                .trim()
                .min(1, "请填写令牌名称（例如 laptop-cli）。")
                .max(100, "令牌名称不能超过 100 个字符，请精简后重试。"),
            },
            {
              name: "access",
              label: "访问权限",
              value: "read",
              required: true,
              options: [
                { value: "read", label: "只读" },
                { value: "write", label: "读写" },
              ],
              hint: "默认只读，遵循最小权限原则；构建、部署或修改配置需选「读写」。权限不会超出当前账户角色，创建后不可修改。",
              schema: z.enum(["read", "write"]),
            },
            {
              name: "days",
              label: "有效期",
              value: "30",
              required: true,
              options: [
                { value: "7", label: "7 天" },
                { value: "30", label: "30 天" },
                { value: "90", label: "90 天" },
              ],
              schema: z.enum(["7", "30", "90"]),
            },
          ]}
          onSubmit={async (value) => {
            const response = await platform.identity.createAccessToken({
              name: value.name,
              allowWrite: value.access === "write",
              expiresAt: new Date(Date.now() + Number(value.days) * 86400000).toISOString(),
            });
            if (!response.plaintext) throw new Error("服务端没有返回令牌明文，请检查令牌列表后再决定是否重试。");
            setFilter("all");
            setCreatedToken({ plaintext: response.plaintext, allowWrite: value.access === "write" });
            setOpen(false);
            await refresh();
          }}
        />
      </DialogContent>
    </Dialog>
  );

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 flex-1 basis-80">
          <h2 className="text-lg font-semibold">令牌与授权</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            CLI、远程 MCP 和 API 都能使用个人令牌。点「接入指南」查看命令和配置。通过浏览器登录 CLI 或 MCP 时，每次确认都会生成一条 OAuth 授权。
          </p>
          <p className="mt-1 text-sm text-muted-foreground">
            默认只读。部署或修改配置需选读写，实际权限受账户角色限制。如需更改权限，请撤销旧凭证后重新创建或授权。
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          <ConnectionGuide />
          {createDialog}
        </div>
      </div>

      {createdToken && (
        <div className="space-y-3">
          <SecretOnce
            value={createdToken.plaintext}
            title="个人访问令牌已创建"
            copySnippet={`export YUMME_TOKEN=${createdToken.plaintext}`}
            onDismiss={() => setCreatedToken(null)}
          />
          <div className="space-y-2.5 rounded-lg border bg-surface-subtle/60 p-4 text-sm">
            <div className="flex flex-wrap items-center gap-2">
              <Badge variant={createdToken.allowWrite ? "warning" : "secondary"}>
                {createdToken.allowWrite ? "读写" : "只读"}
              </Badge>
              <span className="text-muted-foreground">
                {createdToken.allowWrite
                  ? "可在当前账户角色范围内执行构建、部署和配置修改。"
                  : "当前为只读令牌，只能查询应用、日志和指标；构建、部署或修改配置需要创建「读写」令牌。"}
              </span>
            </div>
            <ul className="list-disc space-y-1 pl-5 text-xs leading-relaxed text-muted-foreground">
              <li>
                <strong className="text-foreground">CLI</strong>：运行 <code className="inline-code break-all">yumme auth token --server {typeof window !== "undefined" ? window.location.origin : "https://your-yumme-host"} --token-stdin</code> 后粘贴令牌原文（不要加 <code className="inline-code">Bearer</code>），或使用上方「复制环境变量」在 CI 中通过 <code className="inline-code">YUMME_TOKEN</code> 传入。
              </li>
              <li>
                <strong className="text-foreground">远程 MCP</strong>：在 JSON <code className="inline-code">headers</code> 中填 <code className="inline-code">Authorization: Bearer &lt;令牌&gt;</code>；若客户端有独立「Bearer Token」输入框则只粘贴原文。
              </li>
              <li>
                <strong className="text-foreground">HTTP API</strong>：在请求头添加 <code className="inline-code">Authorization: Bearer &lt;令牌&gt;</code>。
              </li>
            </ul>
            <ConnectionGuide triggerLabel="查看完整接入命令与配置" />
          </div>
        </div>
      )}

      <div className="space-y-3">
        <div role="group" aria-label="按凭证类型筛选" className="flex flex-wrap gap-1">
          {([["all", "全部"], ["pat", "个人令牌"], ["oauth", "OAuth 授权"]] as const).map(([value, label]) => (
            <Button
              key={value}
              size="sm"
              variant={filter === value ? "secondary" : "ghost"}
              aria-pressed={filter === value}
              onClick={() => setFilter(value)}
            >
              {label}
            </Button>
          ))}
        </div>
        {connections.data?.disabled && (
          <Notice>实例未启用 OAuth。可创建个人令牌用于 API、CLI 和远程 MCP。</Notice>
        )}
        {tokens.error && <QueryState query={tokens}>{null}</QueryState>}
        {connections.error && <QueryState query={connections}>{null}</QueryState>}
        {rows.length ? (
          <DataTable
            label="令牌与授权"
            rows={rows}
            columns={[
              {
                id: "name",
                title: "名称 / 客户端",
                cell: (record) => (
                  <div className="min-w-32 max-w-xs">
                    <p className="break-all font-medium">{record.name}</p>
                    <p className="mt-1 text-xs text-muted-foreground">
                      创建于 <RelativeTime value={record.createdAt} />
                    </p>
                  </div>
                ),
              },
              {
                id: "source",
                title: "来源与权限",
                cell: (record) => (
                  <div className="min-w-32 max-w-xs space-y-1">
                    <div className="flex flex-wrap gap-1">
                      <Badge variant={record.allowWrite ? "warning" : "secondary"}>{record.allowWrite ? "读写" : "只读"}</Badge>
                      <Badge variant="outline">{record.kind === "pat" ? "个人令牌 · PAT" : "浏览器授权 · OAuth"}</Badge>
                    </div>
                    <p className="break-all text-xs text-muted-foreground">
                      {record.kind === "pat" ? "API、CLI 与远程 MCP" : record.resource}
                    </p>
                  </div>
                ),
              },
              {
                id: "expires",
                title: "到期与使用情况",
                cell: (record) => (
                  <div className="min-w-32 space-y-1 text-xs">
                    <p>到期 <RelativeTime value={record.expiresAt} /></p>
                    <p className="text-muted-foreground">
                      {record.kind === "pat" ? (
                        <>最近使用 <RelativeTime value={record.lastUsedAt} fallback="尚未使用" /></>
                      ) : record.scopes.includes("offline_access") ? "离线访问 · 可自动刷新" : "临时访问 · 不自动刷新"}
                    </p>
                  </div>
                ),
              },
              {
                id: "action",
                title: "状态与操作",
                cell: (record) => {
                  if (record.revoked) return <StatusBadge label="已撤销" tone="neutral" />;
                  if (Date.parse(record.expiresAt) <= Date.now()) return <StatusBadge label="已过期" tone="neutral" />;
                  return (
                    <div className="flex items-center gap-2">
                      <StatusBadge label="有效" tone="success" />
                      <ConfirmAction
                        key={`${record.kind}-${record.id}`}
                        label="撤销"
                        variant="outline"
                        destructive
                        title={record.kind === "pat" ? "撤销个人令牌？" : "撤销 OAuth 授权？"}
                        successToast={record.kind === "pat" ? "已撤销个人令牌" : "已撤销 OAuth 授权"}
                        description={record.kind === "pat"
                          ? `撤销「${record.name}」后，使用该凭证的 API、CLI 或 MCP 将无法继续请求。不会自动取消已有任务。`
                          : `撤销「${record.name}」于 ${formatTime(record.createdAt)} 对 ${record.resource} 的授权后，该连接无法继续访问或刷新凭据。其他授权和已受理的任务不受影响。`}
                        onConfirm={async () => {
                          if (record.kind === "pat") {
                            await platform.identity.revokeAccessToken({ tokenId: record.id });
                            await refresh();
                          } else {
                            await platform.revokeConnection(record.id);
                            await client.invalidateQueries({ queryKey: connectionKey });
                          }
                        }}
                      />
                    </div>
                  );
                },
              },
            ]}
          />
        ) : pending ? (
          <TableSkeleton rows={3} cols={4} />
        ) : !tokens.error && !connections.error ? (
          <Empty
            icon={<KeyRound className="size-5" />}
            title={filter === "pat" ? "暂无个人令牌" : filter === "oauth" ? "暂无 OAuth 授权" : "暂无令牌或授权"}
            description={filter === "pat" || connections.data?.disabled ? "点击「创建令牌」，为脚本或 CI 生成专用凭证。" : "打开「接入指南」，从 CLI 或 MCP 客户端登录并授权。"}
          />
        ) : null}
        <p className="text-xs text-muted-foreground">两种方式都沿用你的账户权限，均不能修改密码或管理个人凭证。撤销只影响选中的记录。</p>
      </div>
    </div>
  );
}
