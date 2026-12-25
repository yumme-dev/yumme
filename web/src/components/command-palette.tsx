import { useEffect, useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import {
  Activity,
  Box,
  FolderKanban,
  Hammer,
  KeyRound,
  LayoutDashboard,
  Plug,
  Search,
  Settings2,
  Shield,
  SlidersHorizontal,
  UserRound,
} from "lucide-react";
import type { LucideIcon } from "lucide-react";
import { ApplicationService, WorkspaceService } from "../gen/platform/v1/resources_pb";
import { useRPC, useUser } from "../lib/queries";
import { sessionOptions } from "../session";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "./ui/dialog";

type CommandItem = {
  id: string;
  group: string;
  label: string;
  hint?: string;
  keywords?: string;
  icon: LucideIcon;
  onSelect: () => void;
};

export function CommandPalette({
  open,
  onOpenChange,
  workspaceSlug,
  applicationSlug,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  workspaceSlug?: string;
  applicationSlug?: string;
}) {
  const user = useUser();
  const session = useQuery(sessionOptions);
  const showSystemStatus = session.data?.systemStatusDisabled !== true;
  const navigate = useNavigate();
  const [query, setQuery] = useState("");
  const [activeIndex, setActiveIndex] = useState(0);

  const workspaces = useRPC(WorkspaceService.method.listWorkspaces, { limit: 24, cursor: "" }, { enabled: open });
  const currentWorkspace = useRPC(
    WorkspaceService.method.getWorkspace,
    { slug: workspaceSlug ?? "" },
    { enabled: open && !!workspaceSlug },
  );
  const apps = useRPC(
    ApplicationService.method.listApplications,
    { workspaceId: currentWorkspace.data?.workspace?.id ?? "", limit: 24, cursor: "" },
    { enabled: open && !!currentWorkspace.data?.workspace?.id },
  );

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === "k") {
        event.preventDefault();
        onOpenChange(!open);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, onOpenChange]);

  useEffect(() => {
    if (!open) {
      setQuery("");
      setActiveIndex(0);
    }
  }, [open]);

  const items = useMemo<CommandItem[]>(() => {
    const go = (to: string, params?: Record<string, string>) => {
      onOpenChange(false);
      void navigate({ to: to as never, params: params as never });
    };
    const list: CommandItem[] = [];

    if (workspaceSlug && applicationSlug) {
      const params = { workspaceSlug, applicationSlug };
      list.push(
        { id: "app-overview", group: `当前应用 · ${applicationSlug}`, label: "应用概览", icon: LayoutDashboard, onSelect: () => go("/w/$workspaceSlug/apps/$applicationSlug", params) },
        { id: "app-obs", group: `当前应用 · ${applicationSlug}`, label: "运行观测（状态 / 日志 / 监控）", icon: Activity, onSelect: () => go("/w/$workspaceSlug/apps/$applicationSlug/deployments", params) },
        { id: "app-rel", group: `当前应用 · ${applicationSlug}`, label: "发布记录", icon: Activity, onSelect: () => go("/w/$workspaceSlug/apps/$applicationSlug/deployments/releases", params) },
        { id: "app-cfg", group: `当前应用 · ${applicationSlug}`, label: "运行配置", icon: SlidersHorizontal, onSelect: () => go("/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config", params) },
        { id: "app-builds", group: `当前应用 · ${applicationSlug}`, label: "构建记录与源码", icon: Hammer, onSelect: () => go("/w/$workspaceSlug/apps/$applicationSlug/builds", params) },
        { id: "app-settings", group: `当前应用 · ${applicationSlug}`, label: "应用设置", icon: Settings2, onSelect: () => go("/w/$workspaceSlug/apps/$applicationSlug/settings/basic", params) },
      );
    }

    if (workspaceSlug && apps.data?.applications.length) {
      for (const app of apps.data.applications) {
        list.push({
          id: `app:${app.id}`,
          group: "当前空间应用",
          label: app.name,
          hint: app.description || undefined,
          icon: Box,
          onSelect: () => go("/w/$workspaceSlug/apps/$applicationSlug", { workspaceSlug, applicationSlug: app.name }),
        });
      }
    }

    if (workspaces.data?.workspaces.length) {
      for (const ws of workspaces.data.workspaces) {
        list.push({
          id: `ws:${ws.id}`,
          group: "工作空间",
          label: ws.name,
          hint: ws.slug,
          icon: FolderKanban,
          onSelect: () => go("/w/$workspaceSlug/apps", { workspaceSlug: ws.slug }),
        });
      }
    }

    list.push(
      { id: "nav-home", group: "导航与账户", label: "全部工作空间", icon: FolderKanban, onSelect: () => go("/") },
      { id: "nav-account", group: "导航与账户", label: "个人账户与密码安全", icon: UserRound, onSelect: () => go("/account") },
      { id: "nav-tokens", group: "导航与账户", label: "个人访问令牌（PAT）", icon: KeyRound, onSelect: () => go("/account/tokens") },
      { id: "nav-conn", group: "导航与账户", label: "Agent 连接与远程 MCP", icon: Plug, onSelect: () => go("/account/connections") },
    );

    if (user.instanceAdmin) {
      list.push(
        { id: "plat-ws", group: "全局管理", label: "全局管理 · 工作空间与接入检查", icon: Shield, onSelect: () => go("/platform/workspaces") },
        { id: "plat-users", group: "全局管理", label: "全局管理 · 用户与安全", icon: Shield, onSelect: () => go("/platform/users") },
        { id: "plat-clusters", group: "全局管理", label: "全局管理 · 集群管理与集群节点", icon: Shield, onSelect: () => go("/platform/clusters") },
        { id: "plat-reg", group: "全局管理", label: "全局管理 · 输出仓库", icon: Shield, onSelect: () => go("/platform/registries") },
        { id: "plat-envs", group: "全局管理", label: "全局管理 · 环境与集群", icon: Shield, onSelect: () => go("/platform/environments") },
        ...(showSystemStatus
          ? [{ id: "plat-sys", group: "全局管理", label: "全局管理 · 系统状态与组件日志", keywords: "yumme-system logs", icon: Shield, onSelect: () => go("/platform/system") }]
          : []),
        { id: "plat-oidc", group: "全局管理", label: "全局管理 · OIDC 身份源", icon: Shield, onSelect: () => go("/platform/oidc") },
        { id: "plat-settings", group: "全局管理", label: "全局管理 · 运行时设置", icon: Shield, onSelect: () => go("/platform/settings") },
        { id: "plat-oauth", group: "全局管理", label: "全局管理 · OAuth 客户端", icon: Shield, onSelect: () => go("/platform/oauth-clients") },
        { id: "plat-audit", group: "全局管理", label: "全局管理 · 全局审计", icon: Shield, onSelect: () => go("/platform/audit") },
      );
    }

    return list;
  }, [workspaceSlug, applicationSlug, apps.data, workspaces.data, user.instanceAdmin, showSystemStatus, navigate, onOpenChange]);

  const filtered = useMemo(() => {
    const term = query.trim().toLocaleLowerCase();
    if (!term) return items;
    return items.filter((item) =>
      `${item.label} ${item.hint ?? ""} ${item.group} ${item.keywords ?? ""}`.toLocaleLowerCase().includes(term),
    );
  }, [items, query]);

  useEffect(() => {
    setActiveIndex(0);
  }, [query]);

  const grouped = useMemo(() => {
    const map = new Map<string, { item: CommandItem; index: number }[]>();
    filtered.forEach((item, index) => {
      const list = map.get(item.group) ?? [];
      list.push({ item, index });
      map.set(item.group, list);
    });
    return [...map.entries()];
  }, [filtered]);

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="w-[calc(100%-2rem)] max-w-lg gap-0 overflow-hidden p-0">
        <DialogHeader className="sr-only">
          <DialogTitle>快速跳转</DialogTitle>
          <DialogDescription>输入关键词快速切换工作空间、应用或管理模块</DialogDescription>
        </DialogHeader>
        <div className="flex items-center gap-2.5 border-b py-2.5 pl-3.5 pr-11">
          <Search className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
          <input
            autoFocus
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            onKeyDown={(event) => {
              if (event.key === "ArrowDown") {
                event.preventDefault();
                setActiveIndex((prev) => (filtered.length ? (prev + 1) % filtered.length : 0));
              } else if (event.key === "ArrowUp") {
                event.preventDefault();
                setActiveIndex((prev) => (filtered.length ? (prev - 1 + filtered.length) % filtered.length : 0));
              } else if (event.key === "Enter" && filtered[activeIndex]) {
                event.preventDefault();
                filtered[activeIndex].onSelect();
              }
            }}
            placeholder="搜索工作空间、应用或模块…"
            aria-label="搜索快速跳转目标"
            className="h-7 w-full bg-transparent text-sm outline-none placeholder:text-muted-foreground"
          />
        </div>
        <div className="max-h-80 overflow-y-auto p-2">
          {grouped.length === 0 ? (
            <p className="px-3 py-8 text-center text-sm text-muted-foreground">没有匹配的跳转目标。</p>
          ) : (
            grouped.map(([group, entries]) => (
              <div key={group} className="mb-2 last:mb-0">
                <p className="px-2.5 py-1 text-[11px] font-semibold text-muted-foreground">{group}</p>
                {entries.map(({ item, index }) => {
                  const Icon = item.icon;
                  const active = index === activeIndex;
                  return (
                    <button
                      key={item.id}
                      type="button"
                      onMouseEnter={() => setActiveIndex(index)}
                      onClick={() => item.onSelect()}
                      className={`flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left text-sm transition-colors ${
                        active ? "bg-accent text-foreground" : "text-foreground/85 hover:bg-accent/60"
                      }`}
                    >
                      <Icon className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
                      <span className="min-w-0 flex-1 truncate">{item.label}</span>
                      {item.hint && <span className="max-w-36 truncate font-mono text-xs text-muted-foreground">{item.hint}</span>}
                    </button>
                  );
                })}
              </div>
            ))
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}
