import { useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { KeyRound, Plug, Plus, UserRound } from "lucide-react";
import { z } from "zod";
import { IdentityService } from "../gen/platform/v1/identity_pb";
import { Button } from "../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "../components/ui/dialog";
import { ConfirmAction, DataForm, DataTable, Empty, Heading, QueryState, SecretOnce, passwordSchema } from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { RelativeTime } from "../components/relative-time";
import { SidebarLayout } from "../components/sidebar-layout";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge, StatusFromMeta } from "../components/status-badge";
import { platform } from "../lib/platform";
import { invalidateMethods, useRPC, useUser } from "../lib/queries";
import { activeStatusMeta } from "../lib/status";

export function AccountLayout({
  active,
  description,
  children,
}: {
  active: "security" | "tokens" | "connections";
  description?: string;
  children: ReactNode;
}) {
  return (
    <SidebarLayout
      navLabel="个人账户导航"
      header={
        <Heading
          title="个人账户"
          description={description ?? "账户与个人凭证独立于工作空间；只有你能管理自己的访问令牌与 Agent 连接。"}
        />
      }
      groups={[
        {
          items: [
            { to: "/account", label: "账户与安全", icon: UserRound, active: active === "security", exact: true },
            { to: "/account/tokens", label: "个人访问令牌", icon: KeyRound, active: active === "tokens" },
            { to: "/account/connections", label: "Agent 连接", icon: Plug, active: active === "connections" },
          ],
        },
      ]}
    >
      {children}
    </SidebarLayout>
  );
}

export function AccountPage({ tokens = false }: { tokens?: boolean }) {
  const user = useUser();
  const client = useQueryClient();
  return (
    <AccountLayout active={tokens ? "tokens" : "security"}>
      {tokens ? (
        <TokensPage />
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

function TokensPage() {
  const tokens = useRPC(IdentityService.method.listAccessTokens, {});
  const client = useQueryClient();
  const [open, setOpen] = useState(false);
  const [secret, setSecret] = useState("");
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
            令牌权限与你在页面上的业务及管理权限实时一致，最长有效 90 天；不包含改密码与个人凭证管理。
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
              expiresAt: new Date(Date.now() + Number(value.days) * 86400000).toISOString(),
            });
            if (!response.plaintext) throw new Error("服务端没有返回令牌明文，请检查令牌列表后再决定是否重试。");
            setSecret(response.plaintext);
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
        <div className="min-w-0 max-w-2xl">
          <h2 className="text-lg font-semibold">个人访问令牌</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            适用于 API、CLI 与远程 MCP（/mcp），权限随账户角色变更实时生效。
          </p>
        </div>
        {(tokens.data?.tokens.length ?? 0) > 0 && createDialog}
      </div>

      {secret && (
        <SecretOnce
          value={secret}
          title="个人访问令牌已创建"
          copySnippet={`export YUMME_TOKEN='${secret.replaceAll("'", "'\\''")}'`}
          copySnippetLabel="复制 export 命令"
          onDismiss={() => setSecret("")}
        />
      )}

      <QueryState query={tokens} fallback={<TableSkeleton rows={3} cols={4} />}>
        {tokens.data?.tokens.length ? (
          <DataTable
            label="个人访问令牌"
            rows={tokens.data.tokens}
            columns={[
              {
                id: "name",
                title: "令牌",
                cell: (token) => (
                  <div>
                    <p className="font-medium">{token.name}</p>
                    <p className="mt-0.5 text-xs text-muted-foreground">
                      创建于 <RelativeTime value={token.createdAt} />
                    </p>
                  </div>
                ),
              },
              {
                id: "scope",
                title: "权限范围",
                cell: () => (
                  <p className="max-w-xs text-xs text-muted-foreground">
                    与当前账户角色实时一致（不含改密码与凭证管理）
                  </p>
                ),
              },
              {
                id: "expires",
                title: "到期 / 最近使用",
                cell: (token) => (
                  <div className="space-y-0.5 text-xs">
                    <p>
                      到期：<RelativeTime value={token.expiresAt} />
                    </p>
                    <p className="text-muted-foreground">
                      最近使用：<RelativeTime value={token.lastUsedAt} fallback="尚未使用" />
                    </p>
                  </div>
                ),
              },
              {
                id: "action",
                title: "状态与操作",
                cell: (token) =>
                  token.revokedAt ? (
                    <StatusBadge label="已撤销" tone="neutral" />
                  ) : new Date(token.expiresAt).getTime() <= Date.now() ? (
                    <StatusBadge label="已过期" tone="neutral" />
                  ) : (
                    <div className="flex items-center gap-2">
                      <StatusBadge label="有效" tone="success" />
                      <ConfirmAction
                        label="撤销"
                        destructive
                        successToast={`已撤销令牌「${token.name}」`}
                        description={`撤销「${token.name}」后，使用该凭证的 API、CLI 或 MCP 将无法继续请求。不会自动取消已有任务。`}
                        onConfirm={async () => {
                          await platform.identity.revokeAccessToken({ tokenId: token.id });
                          await refresh();
                        }}
                      />
                    </div>
                  ),
              },
            ]}
          />
        ) : (
          <Empty
            icon={<KeyRound className="size-5" />}
            title="还没有个人访问令牌"
            description="创建个人访问令牌后，可直接用于 API、CLI 或远程 MCP（Bearer 认证）。"
          >
            {createDialog}
          </Empty>
        )}
      </QueryState>
    </div>
  );
}
