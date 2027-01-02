import { useMemo, useState, type ReactNode } from "react";
import { Link, useNavigate } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  Activity,
  Bell, Database, Braces, BookOpen,
  Blocks,
  Container,
  FileClock,
  FolderKanban,
  KeyRound,
  Layers,
  LoaderCircle,
  Pencil,
  Plus,
  Search,
  Server,
  Settings2,
  ShieldCheck,
  UserPlus,
  Users as UsersIcon,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { z } from "zod";
import { IdentityService, type User } from "../gen/platform/v1/identity_pb";
import { OAuthAdminService, type OAuthClient } from "../gen/platform/v1/oauth_admin_pb";
import { WorkspaceService } from "../gen/platform/v1/resources_pb";
import { Button } from "../components/ui/button";
import { Badge } from "../components/ui/badge";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Switch } from "../components/ui/switch";
import { Tooltip, TooltipContent, TooltipTrigger } from "../components/ui/tooltip";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "../components/ui/dialog";
import {
  ConfirmAction,
  DataForm,
  DataTable,
  Empty,
  Heading,
  Notice,
  Pager,
  QueryState,
  SecretOnce,
  required,
} from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { RelativeTime } from "../components/relative-time";
import { SidebarLayout } from "../components/sidebar-layout";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge, StatusFromMeta } from "../components/status-badge";
import { entityInitial } from "../lib/format";
import { ScopeSelector } from "../components/scope-selector";
import { errorMessage, formatTime, oauthScopes, platform, roleLabel } from "../lib/platform";
import { OFFLINE_ACCESS_SCOPE, canonicalizeScopes } from "../lib/scopes";
import { invalidateMethods, useExternalLogin, useRPC, useUser } from "../lib/queries";
import { activeStatusMeta } from "../lib/status";
import { sessionOptions } from "../session";
import { CreateWorkspaceDialog, useCursor } from "./workspaces";
import { AuditEvents } from "./audit";
import { ClustersPage, OIDCProvidersPage, RegistriesPage, RuntimeSettingsPage } from "./inventory";
import { EnvironmentsPage } from "./environments";
import { SystemStatusPage } from "./system-status";
import { TemplatesPage } from "./templates";

import { SharedVariablesPage } from "./shared-variables";
import { StorageTargetsPage } from "./storage";
import { NotificationsPage } from "./notifications";
import { ApiDocsPage } from "./api-docs";

export function PlatformPage({
  users = false,
  tab,
}: {
  users?: boolean;
  tab?: "clusters" | "registries" | "environments" | "templates" | "system" | "settings" | "oidc" | "oauth-clients" | "audit" | "variables" | "storage" | "notifications" | "api-docs";
}) {
  const user = useUser();
  const session = useQuery(sessionOptions);
  const showSystemStatus = session.data?.systemStatusDisabled !== true;
  if (!user.instanceAdmin) {
    return (
      <div className="page">
        <Notice tone="error">此页面仅供全局管理员使用。</Notice>
      </div>
    );
  }
  const activeKey = users ? "users" : tab ?? "workspaces";

  const infraItems = [
    { to: "/platform/clusters", label: "集群管理", icon: Server, active: activeKey === "clusters" },
    { to: "/platform/registries", label: "输出仓库", icon: Container, active: activeKey === "registries" },
    { to: "/platform/environments", label: "环境与集群", icon: Layers, active: activeKey === "environments" },
    { to: "/platform/variables", label: "共享变量", icon: Braces, active: activeKey === "variables" },
    { to: "/platform/storage", label: "对象存储", icon: Database, active: activeKey === "storage" },
    { to: "/platform/notifications", label: "通知中心", icon: Bell, active: activeKey === "notifications" },
    { to: "/platform/api-docs", label: "API 文档", icon: BookOpen, active: activeKey === "api-docs" },
    { to: "/platform/templates", label: "应用模板", icon: Blocks, active: activeKey === "templates" },
    ...(showSystemStatus
      ? [{ to: "/platform/system", label: "系统状态", icon: Activity, active: activeKey === "system" }]
      : []),
  ];

  return (
    <SidebarLayout
      navLabel="全局管理导航"
      header={
        <Heading
          title="全局管理"
          description="实例级基础设施、安全策略与租户治理；工作空间角色不享有此处管理权限。"
        />
      }
      groups={[
        {
          title: "租户与访问",
          items: [
            { to: "/platform/workspaces", label: "工作空间", icon: FolderKanban, active: activeKey === "workspaces" },
            { to: "/platform/users", label: "用户与安全", icon: UsersIcon, active: activeKey === "users" },
            { to: "/platform/oidc", label: "OIDC 身份源", icon: ShieldCheck, active: activeKey === "oidc" },
            { to: "/platform/oauth-clients", label: "OAuth 客户端", icon: KeyRound, active: activeKey === "oauth-clients" },
          ],
        },
        {
          title: "基础设施",
          items: infraItems,
        },
        {
          title: "策略与合规",
          items: [
            { to: "/platform/settings", label: "运行时设置", icon: Settings2, active: activeKey === "settings" },
            { to: "/platform/audit", label: "全局审计", icon: FileClock, active: activeKey === "audit" },
          ],
        },
      ]}
    >
      {users ? (
        <Users />
      ) : tab === "variables" ? (
        <SharedVariablesPage scopeType="INSTANCE" />
      ) : tab === "storage" ? (
        <StorageTargetsPage />
      ) : tab === "notifications" ? (
        <NotificationsPage />
      ) : tab === "api-docs" ? (
        <ApiDocsPage />
      ) : tab === "clusters" ? (
        <ClustersPage />
      ) : tab === "registries" ? (
        <RegistriesPage />
      ) : tab === "environments" ? (
        <EnvironmentsPage />
      ) : tab === "templates" ? (
        <TemplatesPage />
      ) : tab === "system" ? (
        <SystemStatusPage />
      ) : tab === "settings" ? (
        <RuntimeSettingsPage />
      ) : tab === "oidc" ? (
        <OIDCProvidersPage />
      ) : tab === "oauth-clients" ? (
        <OAuthClientsPage />
      ) : tab === "audit" ? (
        <GlobalAudit />
      ) : (
        <Workspaces />
      )}
    </SidebarLayout>
  );
}

export const PlatformVariablesRoute = () => <PlatformPage tab="variables" />;
export const PlatformStorageRoute = () => <PlatformPage tab="storage" />;
export const PlatformNotificationsRoute = () => <PlatformPage tab="notifications" />;
export const PlatformApiDocsRoute = () => <PlatformPage tab="api-docs" />;
export const PlatformWorkspacesRoute = () => <PlatformPage />;
export const PlatformUsersRoute = () => <PlatformPage users />;
export const PlatformClustersRoute = () => <PlatformPage tab="clusters" />;
export const PlatformRegistriesRoute = () => <PlatformPage tab="registries" />;
export const PlatformEnvironmentsRoute = () => <PlatformPage tab="environments" />;
export const PlatformTemplatesRoute = () => <PlatformPage tab="templates" />;
export const PlatformSystemRoute = () => <PlatformPage tab="system" />;
export const PlatformOAuthClientsRoute = () => <PlatformPage tab="oauth-clients" />;
export const PlatformAuditRoute = () => <PlatformPage tab="audit" />;
export const PlatformSettingsRoute = () => <PlatformPage tab="settings" />;
export const PlatformOIDCRoute = () => <PlatformPage tab="oidc" />;

function GlobalAudit() {
  const pagination = useCursor();
  return <AuditEvents {...pagination} />;
}

function Workspaces() {
  const { cursor, onPage } = useCursor();
  const [createOpen, setCreateOpen] = useState(false);
  const [search, setSearch] = useState("");
  const query = useRPC(WorkspaceService.method.listWorkspaces, { limit: 24, cursor });
  const allWorkspaces = query.data?.workspaces ?? [];
  const trimmedSearch = search.trim().toLowerCase();
  const filteredWorkspaces = useMemo(() => {
    if (!trimmedSearch) return allWorkspaces;
    return allWorkspaces.filter(
      (ws) =>
        ws.name.toLowerCase().includes(trimmedSearch) ||
        ws.slug.toLowerCase().includes(trimmedSearch) ||
        ws.description.toLowerCase().includes(trimmedSearch),
    );
  }, [allWorkspaces, trimmedSearch]);

  return (
    <div className="stack">
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div className="min-w-0 max-w-2xl">
          <h2 className="text-lg font-semibold">全部工作空间</h2>
          <p className="mt-0.5 text-xs text-muted-foreground">
            全局管理员自动具备所有空间的业务管理能力。当前仅展示活跃工作空间，归档空间请从空间管理内处理。
          </p>
        </div>
        {allWorkspaces.length > 0 && (
          <CreateWorkspaceDialog
            open={createOpen}
            onOpenChange={setCreateOpen}
            trigger={
              <Button size="sm">
                <Plus />
                创建空间
              </Button>
            }
          />
        )}
      </div>

      {allWorkspaces.length > 0 && (
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative w-full max-w-sm">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
            <Input
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              placeholder="按名称、标识或说明筛选工作空间…"
              aria-label="筛选工作空间"
              className="pl-8 pr-8"
            />
            {search && (
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label="清空空间筛选"
                className="absolute right-1 top-1/2 size-6 -translate-y-1/2 text-muted-foreground hover:text-foreground"
                onClick={() => setSearch("")}
              >
                <X className="size-3.5" aria-hidden="true" />
              </Button>
            )}
          </div>
          {trimmedSearch && query.data?.nextCursor && (
            <span className="text-xs text-muted-foreground">当前仅筛选已加载页</span>
          )}
        </div>
      )}

      <QueryState query={query} fallback={<TableSkeleton rows={3} cols={5} />}>
        {allWorkspaces.length ? (
          filteredWorkspaces.length ? (
            <>
              <DataTable
                label="全部工作空间"
                rows={filteredWorkspaces}
                columns={[
                  {
                    id: "name",
                    title: "工作空间",
                    className: "min-w-[160px]",
                    cell: (workspace) => (
                      <div className="flex items-center gap-2.5">
                        <span className="flex size-8 shrink-0 items-center justify-center rounded-md border bg-surface-subtle text-xs font-semibold">
                          {entityInitial(workspace.name)}
                        </span>
                        <div className="min-w-0">
                          <Link
                            className="text-link block truncate font-medium"
                            to="/w/$workspaceSlug/apps"
                            params={{ workspaceSlug: workspace.slug }}
                          >
                            {workspace.name}
                          </Link>
                          <code className="text-xs text-muted-foreground">{workspace.slug}</code>
                        </div>
                      </div>
                    ),
                  },
                  {
                    id: "description",
                    title: "说明",
                    className: "min-w-[140px]",
                    cell: (workspace) => (
                      <p className="max-w-md break-words text-sm text-muted-foreground">
                        {workspace.description || "—"}
                      </p>
                    ),
                  },
                  {
                    id: "apps",
                    title: "活跃应用",
                    className: "whitespace-nowrap",
                    cell: (workspace) => (
                      <span className="text-sm tabular-nums text-muted-foreground">
                        {workspace.activeApplicationCount}
                      </span>
                    ),
                  },
                  {
                    id: "role",
                    title: "业务权限",
                    className: "whitespace-nowrap",
                    cell: (workspace) => <Badge variant="outline">{roleLabel(workspace.role)}</Badge>,
                  },
                  {
                    id: "actions",
                    title: "管理",
                    className: "whitespace-nowrap",
                    cell: (workspace) => (
                      <Button asChild variant="outline" size="sm">
                        <Link to="/w/$workspaceSlug/manage/settings" params={{ workspaceSlug: workspace.slug }}>
                          空间管理
                        </Link>
                      </Button>
                    ),
                  },
                ]}
              />
              <Pager cursor={cursor} nextCursor={query.data?.nextCursor} onPage={onPage} />
            </>
          ) : (
            <Empty
              icon={<Search className="size-5" />}
              title="没有匹配的工作空间"
              description="当前筛选条件下未找到工作空间，可清空关键词后重试。"
            >
              <Button size="sm" variant="outline" onClick={() => setSearch("")}>
                清空筛选
              </Button>
            </Empty>
          )
        ) : (
          <Empty
            icon={<FolderKanban className="size-5" />}
            title="尚无工作空间"
            description="创建工作空间后即可邀请成员并在其中创建与部署应用。"
          >
            <CreateWorkspaceDialog
              open={createOpen}
              onOpenChange={setCreateOpen}
              trigger={
                <Button size="sm">
                  <Plus />
                  创建空间
                </Button>
              }
            />
          </Empty>
        )}
      </QueryState>
    </div>
  );
}

function Users() {
  const externalLogin = useExternalLogin();
  const [resetTarget, setResetTarget] = useState<User>();
  const [resetPassword, setResetPassword] = useState("");
  const [resetError, setResetError] = useState("");
  const [resetPending, setResetPending] = useState(false);
  const [bindingUser, setBindingUser] = useState<{ id: string; username: string }>();
  const [editingUser, setEditingUser] = useState<User>();
  const [draftAdmin, setDraftAdmin] = useState(false);
  const [draftActive, setDraftActive] = useState(true);
  const [editError, setEditError] = useState("");
  const [savingEdit, setSavingEdit] = useState(false);
  const [search, setSearch] = useState("");
  const [roleFilter, setRoleFilter] = useState("ALL");
  const [statusFilter, setStatusFilter] = useState("ALL");
  const query = useRPC(IdentityService.method.listUsers, {});
  const current = useUser();
  const client = useQueryClient();
  const navigate = useNavigate();
  const [secret, setSecret] = useState("");
  const refresh = () =>
    invalidateMethods(client, ["ListUsers", "ListWorkspaceMembers", "ListApplicationMembers", "ListAuditEvents"]);
  const allUsers = query.data?.users ?? [];
  const activeAdminCount = allUsers.filter((u) => u.instanceAdmin && u.status === "ACTIVE").length;
  const trimmedSearch = search.trim().toLowerCase();
  const filteredUsers = useMemo(
    () =>
      allUsers.filter((u) => {
        if (trimmedSearch && !u.username.toLowerCase().includes(trimmedSearch) && !u.id.toLowerCase().includes(trimmedSearch)) {
          return false;
        }
        if (roleFilter === "ADMIN" && !u.instanceAdmin) return false;
        if (roleFilter === "USER" && u.instanceAdmin) return false;
        if (statusFilter !== "ALL" && u.status !== statusFilter) return false;
        return true;
      }),
    [allUsers, trimmedSearch, roleFilter, statusFilter],
  );
  const hasUserFilter = Boolean(trimmedSearch || roleFilter !== "ALL" || statusFilter !== "ALL");
  const openEdit = (user: User) => {
    setEditingUser(user);
    setDraftAdmin(user.instanceAdmin);
    setDraftActive(user.status === "ACTIVE");
    setEditError("");
  };
  const isOnlyActiveAdmin =
    !!editingUser && editingUser.instanceAdmin && editingUser.status === "ACTIVE" && activeAdminCount <= 1;
  const hasEditChanges =
    !!editingUser &&
    (draftAdmin !== editingUser.instanceAdmin || (draftActive ? "ACTIVE" : "DISABLED") !== editingUser.status);

  const saveEdit = async () => {
    if (!editingUser || savingEdit) return;
    const nextStatus = draftActive ? "ACTIVE" : "DISABLED";
    const adminChanged = draftAdmin !== editingUser.instanceAdmin;
    const statusChanged = nextStatus !== editingUser.status;
    if (!adminChanged && !statusChanged) {
      setEditingUser(undefined);
      return;
    }
    setSavingEdit(true);
    setEditError("");
    try {
      if (adminChanged) {
        await platform.identity.setUserInstanceAdmin({ userId: editingUser.id, instanceAdmin: draftAdmin });
      }
      if (statusChanged) {
        await platform.identity.setUserStatus({ userId: editingUser.id, status: nextStatus });
      }
      const editedSelfDisabled = editingUser.id === current.id && nextStatus === "DISABLED";
      const editedSelfDemoted = editingUser.id === current.id && !draftAdmin;
      toast.success(`已更新 ${editingUser.username} 的用户信息`);
      setEditingUser(undefined);
      if (editedSelfDisabled) {
        await client.cancelQueries();
        client.clear();
        window.location.assign("/login");
      } else if (editedSelfDemoted) {
        await client.invalidateQueries({ queryKey: sessionOptions.queryKey });
        await navigate({ to: "/" });
      } else {
        await refresh();
      }
    } catch (err) {
      setEditError(errorMessage(err));
    } finally {
      setSavingEdit(false);
    }
  };

  return (
    <div className="stack">
      <Dialog open={!!resetTarget} onOpenChange={(open) => { if (!open && !resetPending) { setResetTarget(undefined); setResetPassword(""); setResetError(""); } }}>
        <DialogContent>
          <DialogHeader><DialogTitle>重置 2FA</DialogTitle><DialogDescription>重置 {resetTarget?.username} 的 2FA 将移除 TOTP，并立即使其所有会话和 PAT 失效。</DialogDescription></DialogHeader>
          <form className="space-y-4" onSubmit={(event) => { event.preventDefault(); if (!resetTarget || resetPending) return; if (!resetPassword) { setResetError("请输入管理员密码。"); return; } void (async () => { setResetPending(true); setResetError(""); try { await platform.identity.resetUserTOTP({ userId: resetTarget.id, password: resetPassword }); setResetPassword(""); setResetTarget(undefined); toast.success("2FA 已重置。"); await refresh(); } catch (error) { setResetError(errorMessage(error)); } finally { setResetPending(false); } })(); }}>
            <Label htmlFor="reset-totp-password">管理员密码</Label><Input id="reset-totp-password" type="password" autoComplete="current-password" value={resetPassword} onChange={(event) => setResetPassword(event.target.value)} />
            {resetError && <Notice tone="error">{resetError}</Notice>}
            <DialogFooter><Button type="submit" disabled={resetPending}>确认</Button></DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 max-w-2xl">
          <h2 className="text-lg font-semibold">用户与安全</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            管理实例用户的全局管理员身份、账户状态与密码重置。身份变更实时生效；停用账户或重置密码会立即使该用户既有会话与个人访问令牌失效；管理员不可查看或操作他人的个人 PAT。
          </p>
        </div>
        <CreateUserDialog
          onCreated={() => invalidateMethods(client, ["ListUsers", "ListAuditEvents"])}
          trigger={
            <Button size="sm">
              <UserPlus />
              创建用户
            </Button>
          }
        />
      </div>

      {allUsers.length > 0 && (
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative w-full max-w-xs">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
            <Input
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              placeholder="按用户名或 ID 筛选…"
              aria-label="筛选用户"
              className="pl-8 pr-8"
            />
            {search && (
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label="清空用户筛选"
                className="absolute right-1 top-1/2 size-6 -translate-y-1/2 text-muted-foreground hover:text-foreground"
                onClick={() => setSearch("")}
              >
                <X className="size-3.5" aria-hidden="true" />
              </Button>
            )}
          </div>
          <Select value={roleFilter} onValueChange={setRoleFilter}>
            <SelectTrigger className="w-36" aria-label="按实例身份筛选">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="ALL">全部身份</SelectItem>
              <SelectItem value="ADMIN">全局管理员</SelectItem>
              <SelectItem value="USER">普通用户</SelectItem>
            </SelectContent>
          </Select>
          <Select value={statusFilter} onValueChange={setStatusFilter}>
            <SelectTrigger className="w-32" aria-label="按账户状态筛选">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="ALL">全部状态</SelectItem>
              <SelectItem value="ACTIVE">正常</SelectItem>
              <SelectItem value="DISABLED">已停用</SelectItem>
            </SelectContent>
          </Select>
          {hasUserFilter && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => {
                setSearch("");
                setRoleFilter("ALL");
                setStatusFilter("ALL");
              }}
            >
              清空筛选
            </Button>
          )}
        </div>
      )}

      <Dialog
        open={!!editingUser}
        onOpenChange={(open) => {
          if (!open && !savingEdit) {
            setEditingUser(undefined);
            setEditError("");
          }
        }}
      >
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>编辑用户「{editingUser?.username}」</DialogTitle>
            <DialogDescription>
              调整该用户的实例级身份与账户状态；全局管理员身份变更实时生效，停用账户将立即使既有会话与个人访问令牌失效。
            </DialogDescription>
          </DialogHeader>
          {editingUser && (
            <div className="space-y-4">
              <div className="flex items-center justify-between gap-3 rounded-lg border bg-surface-subtle/50 px-3.5 py-2.5">
                <div className="flex items-center gap-2.5">
                  <span className="flex size-7 shrink-0 items-center justify-center rounded-full border bg-card text-xs font-semibold">
                    {entityInitial(editingUser.username)}
                  </span>
                  <div>
                    <p className="text-sm font-medium">{editingUser.username}</p>
                    <p className="font-mono text-[11px] text-muted-foreground">ID #{editingUser.id}</p>
                  </div>
                </div>
                {editingUser.id === current.id && <Badge variant="secondary">当前账户</Badge>}
              </div>

              <div className="flex items-start justify-between gap-4 rounded-lg border p-3.5">
                <div className="space-y-1">
                  <label htmlFor="edit-user-admin" className="text-sm font-medium">
                    全局管理员
                  </label>
                  <p className="text-xs leading-relaxed text-muted-foreground">
                    {draftAdmin
                      ? "拥有全部工作空间及全局管理权限（集群、仓库、策略、用户与全局审计）。"
                      : "仅可访问已被加入的工作空间及已授权的应用。"}
                  </p>
                </div>
                <Switch
                  id="edit-user-admin"
                  aria-label="全局管理员"
                  checked={draftAdmin}
                  disabled={savingEdit || (isOnlyActiveAdmin && draftAdmin)}
                  onCheckedChange={setDraftAdmin}
                />
              </div>

              <div className="flex items-start justify-between gap-4 rounded-lg border p-3.5">
                <div className="space-y-1">
                  <div className="flex items-center gap-2">
                    <label htmlFor="edit-user-active" className="text-sm font-medium">
                      账户状态
                    </label>
                    <StatusFromMeta meta={activeStatusMeta(draftActive ? "ACTIVE" : "DISABLED")} />
                  </div>
                  <p className="text-xs leading-relaxed text-muted-foreground">
                    正常状态可正常登录并使用个人访问令牌；停用后将立即拒绝访问。
                  </p>
                </div>
                <Switch
                  id="edit-user-active"
                  aria-label="启用账户"
                  checked={draftActive}
                  disabled={savingEdit || (isOnlyActiveAdmin && draftActive)}
                  onCheckedChange={setDraftActive}
                />
              </div>

              {isOnlyActiveAdmin ? (
                <Notice tone="info">
                  当前为实例中最后一位正常状态的全局管理员，请先将其他正常用户设为全局管理员后再降级或停用。
                </Notice>
              ) : editingUser.id === current.id && editingUser.instanceAdmin && !draftAdmin ? (
                <Notice tone="info">取消自身全局管理员身份后，你将立即退出全局管理视角。</Notice>
              ) : null}

              {editingUser.status === "ACTIVE" && !draftActive && (
                <Notice tone="info">停用账户后，该用户的既有会话与个人访问令牌将立即失效。</Notice>
              )}

              {editError && <Notice tone="error">{editError}</Notice>}

              <DialogFooter>
                <Button
                  type="button"
                  variant="outline"
                  disabled={savingEdit}
                  onClick={() => {
                    setEditingUser(undefined);
                    setEditError("");
                  }}
                >
                  取消
                </Button>
                <Button type="button" disabled={savingEdit || !hasEditChanges} onClick={saveEdit}>
                  {savingEdit ? (
                    <>
                      <LoaderCircle className="animate-spin" />
                      正在保存…
                    </>
                  ) : (
                    "保存更改"
                  )}
                </Button>
              </DialogFooter>
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={!!bindingUser} onOpenChange={(open) => !open && setBindingUser(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>绑定「{bindingUser?.username}」的团队身份</DialogTitle>
            <DialogDescription>请核对身份源提供的稳定 subject。绑定后该外部身份可登录此账户。</DialogDescription>
          </DialogHeader>
          {bindingUser && (
            <DataForm
              key={bindingUser.id}
              fields={[{ name: "subject", label: "外部身份 subject", required: true, schema: required.max(1024) }]}
              submitLabel="确认绑定团队身份"
              toastSuccess="团队身份已绑定"
              onCancel={() => setBindingUser(undefined)}
              onSubmit={async ({ subject }) => {
                await platform.oauthAdmin.bindExternalIdentity({ userId: bindingUser.id, subject: subject.trim() });
                setBindingUser(undefined);
                await invalidateMethods(client, ["ListAuditEvents"]);
              }}
            />
          )}
        </DialogContent>
      </Dialog>

      {secret && <SecretOnce value={secret} title="密码重置链接已生成" onDismiss={() => setSecret("")} />}

      <QueryState query={query} fallback={<TableSkeleton rows={4} cols={4} />}>
        {allUsers.length ? (
          filteredUsers.length ? (
            <DataTable
              label="实例用户"
              rows={filteredUsers}
              columns={[
                {
                  id: "name",
                  title: "用户",
                  className: "min-w-[160px]",
                  cell: (user) => (
                    <div className="flex items-center gap-2.5">
                      <span className="flex size-7 shrink-0 items-center justify-center rounded-full border bg-surface-subtle text-xs font-semibold">
                        {entityInitial(user.username)}
                      </span>
                      <div>
                        <div className="flex flex-wrap items-center gap-2 font-medium">
                          <span>{user.username}</span>
                          {user.id === current.id && <Badge variant="secondary">当前账户</Badge>}
                        </div>
                        <p className="font-mono text-[11px] text-muted-foreground">ID #{user.id}</p>
                      </div>
                    </div>
                  ),
                },
                {
                  id: "role",
                  title: "实例身份",
                  className: "whitespace-nowrap",
                  cell: (user) => (
                    <Badge variant={user.instanceAdmin ? "default" : "outline"}>
                      {user.instanceAdmin ? "全局管理员" : "普通用户"}
                    </Badge>
                  ),
                },
                {
                  id: "status",
                  title: "账户状态",
                  className: "whitespace-nowrap",
                  cell: (user) => <StatusFromMeta meta={activeStatusMeta(user.status)} />,
                },
                {
                  id: "totp",
                  title: "双重认证",
                  cell: (user) => <Badge variant="outline">{user.totpEnabled ? "已开启 2FA" : "未开启"}</Badge>,
                },
                {
                  id: "actions",
                  title: "安全操作",
                  cell: (user) => {
                    const guardDisable = user.instanceAdmin && user.status === "ACTIVE" && activeAdminCount <= 1;
                    return (
                      <div className="flex flex-wrap gap-2">
                        <Button variant="outline" size="sm" onClick={() => openEdit(user)}>
                          <Pencil className="size-3.5" aria-hidden="true" />
                          编辑
                        </Button>
                        {guardDisable ? (
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <span tabIndex={0} className="inline-flex">
                                <Button variant="outline" size="sm" disabled>
                                  停用
                                </Button>
                              </span>
                            </TooltipTrigger>
                            <TooltipContent>当前为实例最后一位正常状态的全局管理员，不能停用。</TooltipContent>
                          </Tooltip>
                        ) : (
                          <ConfirmAction
                            label={user.status === "ACTIVE" ? "停用" : "启用"}
                            destructive={user.status === "ACTIVE"}
                            successToast={user.status === "ACTIVE" ? `已停用 ${user.username}` : `已重新启用 ${user.username}`}
                            description={
                              user.status === "ACTIVE"
                                ? `停用 ${user.username} 将立即终止其身份访问。最后一位全局管理员不能被停用。`
                                : `重新启用 ${user.username}，此前失效的会话及 PAT 不会恢复。`
                            }
                            onConfirm={async () => {
                              await platform.identity.setUserStatus({
                                userId: user.id,
                                status: user.status === "ACTIVE" ? "DISABLED" : "ACTIVE",
                              });
                              if (user.id === current.id) {
                                await client.cancelQueries();
                                client.clear();
                                window.location.assign("/login");
                              } else {
                                await refresh();
                              }
                            }}
                          />
                        )}
                        {externalLogin.data && user.status === "ACTIVE" && (
                          <Button
                            variant="outline"
                            size="sm"
                            onClick={() => setBindingUser({ id: user.id, username: user.username })}
                          >
                            绑定团队身份
                          </Button>
                        )}
                        {user.id === current.id && user.totpEnabled ? (
                          <Tooltip><TooltipTrigger asChild><span tabIndex={0}><Button size="sm" disabled>重置 2FA</Button></span></TooltipTrigger><TooltipContent>请前往 /account 关闭自己的两步验证。</TooltipContent></Tooltip>
                        ) : (
                          <Button size="sm" variant="destructive" disabled={!user.totpEnabled || user.status !== "ACTIVE" || user.id === current.id} onClick={() => setResetTarget(user)}>重置 2FA</Button>
                        )}
                        <ConfirmAction
                          label="重置密码"
                          disabled={user.status !== "ACTIVE"}
                          description={`为 ${user.username} 生成一次性密码重置链接，原有会话及 PAT 将立即失效。请通过安全渠道发送链接。`}
                          onConfirm={async () => {
                            const response = await platform.identity.createPasswordReset({ userId: user.id });
                            if (!response.token) throw new Error("服务端未返回重置令牌");
                            setSecret(`${window.location.origin}/reset-password#token=${encodeURIComponent(response.token)}`);
                            if (user.id === current.id) await client.cancelQueries();
                          }}
                        />
                      </div>
                    );
                  },
                },
              ]}
            />
          ) : (
            <Empty
              icon={<Search className="size-5" />}
              title="没有匹配的用户"
              description="当前筛选条件下未找到用户，可清空筛选后重试。"
            >
              <Button
                size="sm"
                variant="outline"
                onClick={() => {
                  setSearch("");
                  setRoleFilter("ALL");
                  setStatusFilter("ALL");
                }}
              >
                清空筛选
              </Button>
            </Empty>
          )
        ) : (
          <Empty icon={<UsersIcon className="size-5" />} title="没有用户" description="当前没有可显示的实例用户。" />
        )}
      </QueryState>
    </div>
  );
}


// 创建用户：无初始密码，激活链接（含一次性令牌）只展示一次，须在到期前完成首次登录设置。
function CreateUserDialog({
  trigger,
  onCreated,
}: {
  trigger: ReactNode;
  onCreated: () => Promise<void> | void;
}) {
  const [open, setOpen] = useState(false);
  const [instanceAdmin, setInstanceAdmin] = useState(false);
  const [activation, setActivation] = useState<{ link: string; expiresAt: string }>();

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!next) setActivation(undefined);
        setOpen(next);
      }}
    >
      {trigger && <DialogTrigger asChild>{trigger}</DialogTrigger>}
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>创建用户</DialogTitle>
          <DialogDescription>
            新账户没有初始密码；创建成功后展示一次性激活链接，用户在到期前通过链接设置密码完成激活。
          </DialogDescription>
        </DialogHeader>
        {activation ? (
          <div className="space-y-4">
            <SecretOnce
              value={activation.link}
              title="激活链接已生成（仅展示一次）"
              onDismiss={() => {
                setActivation(undefined);
                setOpen(false);
              }}
            />
            <Notice tone="info">
              链接有效期至 {formatTime(activation.expiresAt)}；到期未激活将失效，届时可重新生成密码重置链接。
            </Notice>
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                onClick={() => {
                  setActivation(undefined);
                  setOpen(false);
                }}
              >
                完成并关闭
              </Button>
            </DialogFooter>
          </div>
        ) : (
          <div className="space-y-4">
            <DataForm
              key="create-user"
              submitLabel="创建用户"
              toastSuccess="用户已创建"
              onCancel={() => setOpen(false)}
              fields={[
                {
                  name: "username",
                  label: "用户名",
                  required: true,
                  schema: required.regex(
                    /^[a-z][a-z0-9_.-]{0,62}$/i,
                    "使用字母开头的 1～63 位字母、数字、点、横线或下划线",
                  ),
                  hint: "创建后不可修改；用户以该名称登录。",
                },
              ]}
              onSubmit={async (value) => {
                const response = await platform.identity.createUser({
                  username: value.username,
                  instanceAdmin,
                });
                if (!response.activationToken) throw new Error("服务端未返回激活令牌");
                setActivation({
                  link: `${window.location.origin}/reset-password#token=${encodeURIComponent(response.activationToken)}`,
                  expiresAt: response.expiresAt,
                });
                await onCreated();
              }}
            >
              <div className="flex items-start justify-between gap-4 rounded-lg border p-3.5">
                <div className="space-y-1">
                  <Label htmlFor="create-user-admin" className="font-medium">
                    全局管理员
                  </Label>
                  <p className="text-xs leading-relaxed text-muted-foreground">
                    全局管理员拥有全部工作空间及全局管理权限；普通用户仅可访问被加入的工作空间。
                  </p>
                </div>
                <Switch
                  id="create-user-admin"
                  aria-label="全局管理员"
                  checked={instanceAdmin}
                  onCheckedChange={setInstanceAdmin}
                />
              </div>
            </DataForm>
          </div>
        )}
      </DialogContent>
    </Dialog>
  );
}

const splitLines = (value: string) =>
  value
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
const advisoryRedirect = (raw: string) => {
  try {
    const url = new URL(raw);
    return (
      !!url.host &&
      !url.username &&
      !url.password &&
      !url.hash &&
      (url.protocol === "https:" ||
        (url.protocol === "http:" &&
          (/^127\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(url.hostname) || url.hostname === "[::1]")))
    );
  } catch {
    return false;
  }
};
const redirectUrisField = z
  .string()
  .trim()
  .min(1, "请至少填写一个回调地址")
  .refine((value) => splitLines(value).length <= 20, "回调地址最多 20 个")
  .refine(
    (value) => splitLines(value).every(advisoryRedirect),
    "每个回调地址必须是 https，或 http 环回地址（127.x / [::1]），且不含账号信息或片段",
  );
const resourcesField = z.string().trim().min(1, "请至少填写一个资源标识");
const sourceLabel = (source: string) =>
  source === "MANUAL" || source === "pre-registered"
    ? "预登记"
    : source === "first-party"
      ? "内置官方"
      : source === "CIMD"
        ? "CIMD 自动登记"
        : source === "cimd-unverified-publisher"
          ? "CIMD 自动登记（未验证）"
          : source;

function OAuthClientsPage() {
  const { cursor, onPage } = useCursor();
  const [createOpen, setCreateOpen] = useState(false);
  const [inspecting, setInspecting] = useState<OAuthClient>();
  const [clientIdInput, setClientIdInput] = useState("");
  const [nameInput, setNameInput] = useState("");
  const [redirectUrisInput, setRedirectUrisInput] = useState("");
  const [selectedBusinessScopes, setSelectedBusinessScopes] = useState<string[]>([]);
  const [allowOfflineScope, setAllowOfflineScope] = useState(false);
  const [resourceInput, setResourceInput] = useState("");
  const [formKey, setFormKey] = useState(0);
  const client = useQueryClient();
  const query = useRPC(OAuthAdminService.method.listOAuthClients, { limit: 24, cursor });
  const origin = typeof window !== "undefined" ? window.location.origin : "";
  const suggestedResources = origin ? [`${origin}/api`, `${origin}/mcp`] : [];

  const resetCreateState = () => {
    setClientIdInput("");
    setNameInput("");
    setRedirectUrisInput("");
    setSelectedBusinessScopes([]);
    setAllowOfflineScope(false);
    setResourceInput("");
    setFormKey((k) => k + 1);
  };

  const appendResource = (url: string) => {
    setResourceInput((prev) => {
      const lines = splitLines(prev);
      if (lines.includes(url)) return prev;
      return [...lines, url].join("\n");
    });
    setFormKey((k) => k + 1);
  };

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 max-w-2xl">
          <h2 className="text-lg font-semibold">OAuth 客户端</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            管理预登记与 CIMD 自动登记的公共客户端；停用客户端将立即撤销其全部既有授权。当前不支持在线编辑或物理删除已登记客户端。
          </p>
        </div>
        <Dialog
          open={createOpen}
          onOpenChange={(next) => {
            setCreateOpen(next);
            if (!next) resetCreateState();
          }}
        >
          {(query.data?.clients.length ?? 0) > 0 && (
            <DialogTrigger asChild>
              <Button size="sm">
                <Plus />
                注册客户端
              </Button>
            </DialogTrigger>
          )}
          <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-2xl">
            <DialogHeader>
              <DialogTitle>注册 OAuth 公共客户端</DialogTitle>
              <DialogDescription>登记无密钥公共客户端；client_id 重复会返回冲突，不做覆盖。</DialogDescription>
            </DialogHeader>
            <DataForm
              key={formKey}
              submitLabel="登记客户端"
              toastSuccess="已注册 OAuth 客户端"
              onCancel={() => {
                setCreateOpen(false);
                resetCreateState();
              }}
              fields={[
                { name: "clientId", label: "客户端标识（client_id）", value: clientIdInput, required: true, schema: required.max(2048) },
                { name: "name", label: "客户端名称", value: nameInput, required: true, schema: required.max(200) },
                {
                  name: "redirectUris",
                  label: "回调地址（每行一个）",
                  type: "textarea",
                  value: redirectUrisInput,
                  required: true,
                  schema: redirectUrisField,
                  hint: "https 或 http 环回地址（127.x / [::1]）。",
                },
                {
                  name: "resources",
                  label: "目标资源（每行一个）",
                  type: "textarea",
                  value: resourceInput,
                  required: true,
                  schema: resourcesField,
                  hint: "本实例 API（/api）或远程 MCP（/mcp）规范地址。",
                },
              ]}
              onValuesChange={(name, value) => {
                if (name === "clientId") setClientIdInput(value);
                else if (name === "name") setNameInput(value);
                else if (name === "redirectUris") setRedirectUrisInput(value);
                else if (name === "resources") setResourceInput(value);
              }}
              onSubmit={async (value) => {
                const business = canonicalizeScopes(selectedBusinessScopes);
                const submittedScopes = [
                  ...business,
                  ...(allowOfflineScope ? [OFFLINE_ACCESS_SCOPE] : []),
                ].filter((scope) => oauthScopes.includes(scope));
                await platform.oauthAdmin.registerOAuthClient({
                  clientId: value.clientId,
                  name: value.name,
                  redirectUris: splitLines(value.redirectUris),
                  scopes: submittedScopes,
                  resources: splitLines(value.resources),
                });
                setCreateOpen(false);
                resetCreateState();
                await invalidateMethods(client, ["ListOAuthClients"]);
              }}
            >
              <div className="space-y-3 rounded-lg border p-3.5">
                <div>
                  <p className="text-sm font-medium">授权范围（可留空）</p>
                  <p className="mt-0.5 text-xs text-muted-foreground">勾选客户端可请求的业务权限范围；授权父权限自动涵盖全部子权限。</p>
                </div>
                <ScopeSelector
                  value={selectedBusinessScopes}
                  onChange={setSelectedBusinessScopes}
                  showPlatform
                  allowEmpty
                />
                <div className="border-t pt-2.5">
                  <label className="flex cursor-pointer items-center gap-2 text-sm">
                    <Checkbox
                      aria-label={`授权范围 ${OFFLINE_ACCESS_SCOPE}`}
                      checked={allowOfflineScope}
                      onChange={(event) => setAllowOfflineScope(event.target.checked)}
                    />
                    <span>允许离线刷新</span>
                    <code className="inline-code text-xs">{OFFLINE_ACCESS_SCOPE}</code>
                  </label>
                </div>
              </div>
              {suggestedResources.length > 0 && (
                <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                  <span>快捷填入本实例资源：</span>
                  {suggestedResources.map((url) => (
                    <Button
                      key={url}
                      type="button"
                      variant="outline"
                      size="sm"
                      className="h-7 px-2 font-mono text-[11px]"
                      onClick={() => appendResource(url)}
                    >
                      + {url.endsWith("/mcp") ? "/mcp" : "/api"}
                    </Button>
                  ))}
                </div>
              )}
            </DataForm>
          </DialogContent>
        </Dialog>
      </div>

      <Dialog open={!!inspecting} onOpenChange={(open) => !open && setInspecting(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{inspecting?.name}</DialogTitle>
            <DialogDescription>OAuth 客户端完整回调与资源配置</DialogDescription>
          </DialogHeader>
          {inspecting && (
            <dl className="space-y-4 text-sm">
              <div>
                <dt className="text-xs font-medium text-muted-foreground">客户端标识</dt>
                <dd className="mt-1">
                  <CopyableValue value={inspecting.clientId} label="客户端标识" truncate={false} />
                </dd>
              </div>
              <div>
                <dt className="text-xs font-medium text-muted-foreground">回调地址（{inspecting.redirectUris.length}）</dt>
                <dd className="mt-1 space-y-1">
                  {inspecting.redirectUris.map((uri) => (
                    <code key={uri} className="inline-code block break-all">
                      {uri}
                    </code>
                  ))}
                </dd>
              </div>
              <div>
                <dt className="text-xs font-medium text-muted-foreground">目标资源（{inspecting.resources.length}）</dt>
                <dd className="mt-1 space-y-1">
                  {inspecting.resources.map((res) => (
                    <code key={res} className="inline-code block break-all">
                      {res}
                    </code>
                  ))}
                </dd>
              </div>
            </dl>
          )}
        </DialogContent>
      </Dialog>

      <QueryState query={query} fallback={<TableSkeleton rows={3} cols={6} />}>
        {query.data?.clients.length ? (
          <>
            <DataTable
              label="OAuth 客户端"
              rows={query.data.clients}
              columns={[
                {
                  id: "name",
                  title: "客户端",
                  cell: (row) => (
                    <div className="space-y-1">
                      <p className="font-medium">{row.name}</p>
                      <CopyableValue value={row.clientId} label="客户端标识" head={14} tail={6} />
                    </div>
                  ),
                },
                {
                  id: "source",
                  title: "来源",
                  cell: (row) => <Badge variant="outline">{sourceLabel(row.source)}</Badge>,
                },
                {
                  id: "scopes",
                  title: "授权范围",
                  cell: (row) => (
                    <div className="flex flex-wrap gap-1">
                      {row.scopes.length ? (
                        row.scopes.map((s) => (
                          <code key={s} className="inline-code text-[11px]">
                            {s}
                          </code>
                        ))
                      ) : (
                        <span className="text-xs text-muted-foreground">—</span>
                      )}
                    </div>
                  ),
                },
                {
                  id: "status",
                  title: "状态",
                  cell: (row) => (
                    <StatusBadge label={row.active ? "已启用" : "已停用"} tone={row.active ? "success" : "neutral"} />
                  ),
                },
                {
                  id: "createdAt",
                  title: "创建时间",
                  cell: (row) => <RelativeTime value={row.createdAt} clampFuture className="text-xs text-muted-foreground" />,
                },
                {
                  id: "actions",
                  title: "管理",
                  cell: (row) => (
                    <div className="flex flex-wrap gap-2">
                      <Button variant="outline" size="sm" onClick={() => setInspecting(row)}>
                        详情
                      </Button>
                      <ConfirmAction
                        label={row.active ? "停用" : "启用"}
                        destructive={row.active}
                        successToast={row.active ? `已停用客户端「${row.name}」` : `已启用客户端「${row.name}」`}
                        description={
                          row.active
                            ? `停用「${row.name}」会立即撤销该客户端的全部既有授权；重新启用不会恢复这些授权。`
                            : `重新启用「${row.name}」。此前因停用撤销的授权不会恢复，客户端需重新发起授权。`
                        }
                        onConfirm={async () => {
                          await platform.oauthAdmin.setOAuthClientActive({ clientId: row.clientId, active: !row.active });
                          await invalidateMethods(client, ["ListOAuthClients"]);
                        }}
                      />
                    </div>
                  ),
                },
              ]}
            />
            <Pager cursor={cursor} nextCursor={query.data.nextCursor} onPage={onPage} />
          </>
        ) : (
          <Empty
            icon={<KeyRound className="size-5" />}
            title="尚无 OAuth 客户端"
            description="登记预登记公共客户端，或由第三方通过 CIMD 自动登记后在此统一管理。"
          >
            <Button size="sm" onClick={() => setCreateOpen(true)}>
              <Plus />
              注册客户端
            </Button>
          </Empty>
        )}
      </QueryState>
    </div>
  );
}
