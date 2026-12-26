import { useEffect, useRef, useState } from "react";
import { Link, Outlet, useNavigate, useRouterState } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import {
  ArrowLeft,
  Check,
  ChevronsUpDown,
  KeyRound,
  LogOut,
  Plug,
  Search,
  Settings2,
  Shield,
  UserRound,
} from "lucide-react";
import { TooltipProvider } from "./components/ui/tooltip";
import { Toaster } from "./components/ui/sonner";
import { Button } from "./components/ui/button";
import { Input } from "./components/ui/input";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "./components/ui/dropdown-menu";
import { BrandLogo } from "./components/brand-logo";
import { CommandPalette } from "./components/command-palette";
import { Loading, Notice, QueryState } from "./components/console-kit";
import { ThemeToggle } from "./components/theme-toggle";
import { ApplicationService, WorkspaceService, type Application } from "./gen/platform/v1/resources_pb";
import { entityInitial } from "./lib/format";
import { platform, errorMessage } from "./lib/platform";
import { ScopeContext, SessionContext, useRPC, useUser } from "./lib/queries";
import { sessionOptions } from "./session";

export function ConsoleRoot() {
  return (
    <TooltipProvider delayDuration={200}>
      <a
        href="#main-content"
        className="sr-only fixed left-4 top-2 z-50 rounded-md border bg-card px-4 py-2 text-sm shadow-md focus:not-sr-only"
      >
        跳转到主要内容
      </a>
      <Outlet />
      <Toaster />
    </TooltipProvider>
  );
}

export function AuthenticatedShell() {
  const query = useQuery(sessionOptions);
  const client = useQueryClient();
  const navigate = useNavigate();
  const path = useRouterState({ select: (state) => state.location.pathname });
  const previous = useRef("");
  const segments = path.split("/");
  const workspaceSlug = path.startsWith("/w/") ? segments[2] : undefined;
  const applicationSlug = workspaceSlug && segments[3] === "apps" && segments[4] ? segments[4] : undefined;
  const scope = workspaceSlug
    ? `workspace:${workspaceSlug}`
    : path.startsWith("/platform")
      ? "platform"
      : path.startsWith("/account")
        ? "account"
        : "home";
  const [logoutError, setLogoutError] = useState("");
  const [paletteOpen, setPaletteOpen] = useState(false);

  const loginRedirect = path && path !== "/" && !path.startsWith("/login") ? path : undefined;

  useEffect(() => {
    const expire = () => {
      void client.cancelQueries();
      client.clear();
      platform.resetCsrf();
      void navigate({ to: "/login", search: loginRedirect ? { redirect: loginRedirect } : {}, replace: true });
    };
    window.addEventListener("yumme:session-expired", expire);
    return () => window.removeEventListener("yumme:session-expired", expire);
  }, [client, navigate, loginRedirect]);

  useEffect(() => {
    if (query.data?.csrfToken) platform.setCsrfToken(query.data.csrfToken);
    if (query.data && !query.data.user) {
      void navigate({ to: "/login", search: loginRedirect ? { redirect: loginRedirect } : {}, replace: true });
    }
  }, [query.data, navigate, loginRedirect]);

  useEffect(() => {
    const identity = query.data?.user ? `${query.data.user.id}:${query.data.user.authVersion}` : "";
    if (previous.current && previous.current !== identity) {
      // Only wipe cached scope queries when the signed-in user or authVersion changes;
      // keeping the cache across home/workspace/platform navigation avoids jarring refetches.
      const staleUserQueries = {
        predicate: (cached: { queryKey: readonly unknown[] }) =>
          cached.queryKey[0] === "scope" &&
          (cached.queryKey[1] !== query.data?.user?.id ||
            cached.queryKey[2] !== query.data?.user?.authVersion.toString()),
      };
      void client.cancelQueries(staleUserQueries);
      client.removeQueries(staleUserQueries);
      client.getMutationCache().clear();
    }
    previous.current = identity;
  }, [query.data?.user?.id, query.data?.user?.authVersion, client]);

  if (query.isPending) return <Loading label="正在确认安全会话…" />;
  if (query.error) {
    return (
      <main id="main-content" className="page">
        <QueryState query={query}>{null}</QueryState>
      </main>
    );
  }
  if (!query.data?.user) return <Loading label="正在前往登录…" />;
  const user = query.data.user;

  return (
    <SessionContext.Provider value={user}>
      <ScopeContext.Provider value={scope}>
        <header className="sticky top-0 z-30 border-b bg-card/90 backdrop-blur">
          <div className="console-container flex h-13 items-center justify-between gap-2">
            <div className="flex min-w-0 items-center gap-1.5 sm:gap-2">
              <Link
                to="/"
                className="group inline-flex shrink-0 items-center gap-2 rounded-md px-1 py-1 transition-colors hover:text-primary"
              >
                <BrandLogo size="sm" />
              </Link>
              {workspaceSlug ? (
                <>
                  <span
                    aria-hidden="true"
                    className={`select-none text-border-strong ${applicationSlug ? "hidden sm:inline" : ""}`}
                  >
                    /
                  </span>
                  <div className={applicationSlug ? "hidden sm:flex sm:items-center" : "flex min-w-0 items-center"}>
                    <WorkspaceSwitcher workspaceSlug={workspaceSlug} />
                  </div>
                  {applicationSlug && (
                    <>
                      <span aria-hidden="true" className="select-none text-border-strong">
                        /
                      </span>
                      <Link
                        to="/w/$workspaceSlug/apps"
                        params={{ workspaceSlug }}
                        aria-label="返回工作空间应用列表"
                        className="inline-flex size-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-foreground sm:hidden"
                      >
                        <ArrowLeft className="size-3.5" aria-hidden="true" />
                      </Link>
                      <ApplicationSwitcher workspaceSlug={workspaceSlug} applicationSlug={applicationSlug} />
                    </>
                  )}
                </>
              ) : (
                <>
                  <span aria-hidden="true" className="select-none text-border-strong">
                    /
                  </span>
                  <span className="truncate px-1 text-sm font-medium text-muted-foreground">
                    {scope === "account" ? "个人账户" : scope === "platform" ? "全局管理" : "工作空间"}
                  </span>
                </>
              )}
            </div>

            <div className="flex shrink-0 items-center gap-1.5">
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-8 gap-2 px-2 text-muted-foreground sm:px-2.5"
                aria-label="快速跳转"
                onClick={() => setPaletteOpen(true)}
              >
                <Search className="size-3.5" />
                <span className="hidden text-xs md:inline">快速跳转</span>
                <kbd className="hidden rounded border bg-surface-subtle px-1 py-0.5 font-mono text-[10px] leading-none md:inline-block">
                  ⌘K
                </kbd>
              </Button>
              <ThemeToggle />
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button variant="ghost" className="h-8 max-w-44 gap-2 px-1.5 sm:px-2" aria-label="账户菜单">
                    <span className="flex size-6 shrink-0 items-center justify-center rounded-full border bg-surface-subtle text-xs font-semibold">
                      {entityInitial(user.username)}
                    </span>
                    <span className="hidden truncate text-sm sm:inline">{user.username}</span>
                    <ChevronsUpDown className="hidden size-3.5 text-muted-foreground sm:inline" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end" className="w-56">
                  <DropdownMenuLabel className="space-y-0.5">
                    <p className="truncate text-sm font-medium">{user.username}</p>
                    <p className="text-xs font-normal text-muted-foreground">
                      {user.instanceAdmin ? "全局管理员" : "普通用户"}
                    </p>
                  </DropdownMenuLabel>
                  <DropdownMenuSeparator />
                  <DropdownMenuItem asChild>
                    <Link to="/account">
                      <UserRound />
                      个人账户
                    </Link>
                  </DropdownMenuItem>
                  <DropdownMenuItem asChild>
                    <Link to="/account/tokens">
                      <KeyRound />
                      个人访问令牌
                    </Link>
                  </DropdownMenuItem>
                  <DropdownMenuItem asChild>
                    <Link to="/account/connections">
                      <Plug />
                      Agent 连接
                    </Link>
                  </DropdownMenuItem>
                  {user.instanceAdmin && (
                    <>
                      <DropdownMenuSeparator />
                      <DropdownMenuItem asChild>
                        <Link to="/platform/workspaces">
                          <Shield />
                          全局管理
                        </Link>
                      </DropdownMenuItem>
                    </>
                  )}
                  <DropdownMenuSeparator />
                  <DropdownMenuItem asChild>
                    <Link to="/">
                      <ArrowLeft />
                      全部工作空间
                    </Link>
                  </DropdownMenuItem>
                  <DropdownMenuItem
                    onSelect={() => {
                      void (async () => {
                        try {
                          await platform.identity.logout({});
                          await client.cancelQueries();
                          client.clear();
                          platform.resetCsrf();
                          await navigate({ to: "/login" });
                        } catch (reason) {
                          setLogoutError(errorMessage(reason));
                        }
                      })();
                    }}
                  >
                    <LogOut />
                    退出登录
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          </div>
        </header>

        {logoutError && (
          <div className="console-container pt-4">
            <Notice tone="error">{logoutError}</Notice>
          </div>
        )}

        <main id="main-content" key={`${user.id}:${user.authVersion}`} className="min-h-[calc(100dvh-3.25rem)]">
          <Outlet />
        </main>

        <CommandPalette
          open={paletteOpen}
          onOpenChange={setPaletteOpen}
          workspaceSlug={workspaceSlug}
          applicationSlug={applicationSlug}
        />
      </ScopeContext.Provider>
    </SessionContext.Provider>
  );
}

// Computes a compatible sub-route when switching applications so users stay in context.
function compatibleAppSubPath(pathname: string, workspaceSlug: string, currentAppSlug: string, target: Application): string {
  const prefix = `/w/${workspaceSlug}/apps/${currentAppSlug}`;
  if (!pathname.startsWith(prefix)) return "";
  const rest = pathname.slice(prefix.length);
  if (!rest || rest === "/") return "";

  const isSourceTarget = target.deployMode !== "IMAGE" && target.deployMode !== "TEMPLATE";
  if (rest.startsWith("/builds")) {
    if (!isSourceTarget) return "";
    if (rest.startsWith("/builds/source") || rest.startsWith("/builds/new") || rest.startsWith("/builds/settings")) {
      return rest;
    }
    return "/builds";
  }
  if (rest.startsWith("/backups")) {
    return target.deployMode === "TEMPLATE" && target.summary?.backupSupported === true ? "/backups" : "";
  }
  if (rest.startsWith("/deployments")) {
    if (rest.startsWith("/deployments/runtime-config") || rest.startsWith("/deployments/releases")) {
      return rest;
    }
    return "/deployments";
  }
  if (rest.startsWith("/settings/basic") || rest.startsWith("/settings/access")) {
    return rest;
  }
  return "";
}

// 统一交互式面包屑切换器：单触发按钮 + 实体首字母微徽章 + Check 激活态。
function WorkspaceSwitcher({ workspaceSlug }: { workspaceSlug: string }) {
  const [cursor, setCursor] = useState("");
  const [filter, setFilter] = useState("");
  const query = useRPC(WorkspaceService.method.listWorkspaces, { limit: 24, cursor });
  const current = useRPC(WorkspaceService.method.getWorkspace, { slug: workspaceSlug });
  const name = current.data?.workspace?.name ?? workspaceSlug;
  useUser();
  const workspaces = query.data?.workspaces ?? [];
  const showFilter = workspaces.length > 6 || filter.trim().length > 0;
  const term = filter.trim().toLocaleLowerCase();
  const visibleWorkspaces = term
    ? workspaces.filter((ws) => `${ws.name} ${ws.slug}`.toLocaleLowerCase().includes(term))
    : workspaces;
  return (
    <DropdownMenu onOpenChange={(open) => !open && setFilter("")}>
      <DropdownMenuTrigger asChild>
        <Button
          variant="ghost"
          size="sm"
          className="h-8 max-w-[min(46vw,210px)] gap-2 px-2 font-medium"
          aria-label="切换工作空间"
        >
          <span className="flex size-5 shrink-0 items-center justify-center rounded border bg-surface-subtle text-[11px] font-semibold">
            {entityInitial(name)}
          </span>
          <span className="truncate">{name}</span>
          <ChevronsUpDown className="size-3.5 shrink-0 text-muted-foreground" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-64 max-w-[90vw]">
        <DropdownMenuLabel className="text-xs font-medium text-muted-foreground">工作空间</DropdownMenuLabel>
        {showFilter && (
          <div className="px-2 pb-1.5" onKeyDown={(event) => event.stopPropagation()}>
            <Input
              value={filter}
              onChange={(event) => setFilter(event.target.value)}
              placeholder="筛选工作空间…"
              aria-label="筛选切换工作空间"
              className="h-7 text-xs"
            />
          </div>
        )}
        <DropdownMenuSeparator />
        {query.isPending ? (
          <DropdownMenuItem disabled>正在加载…</DropdownMenuItem>
        ) : query.error ? (
          <DropdownMenuItem
            onSelect={(event) => {
              event.preventDefault();
              void query.refetch();
            }}
          >
            加载失败，点击重试
          </DropdownMenuItem>
        ) : visibleWorkspaces.length ? (
          visibleWorkspaces.map((workspace) => (
            <DropdownMenuItem key={workspace.id} asChild>
              <Link
                to="/w/$workspaceSlug/apps"
                params={{ workspaceSlug: workspace.slug }}
                className="flex items-center justify-between gap-2"
              >
                <span className="truncate">{workspace.name}</span>
                {workspace.slug === workspaceSlug && <Check className="size-4 shrink-0 text-foreground" />}
              </Link>
            </DropdownMenuItem>
          ))
        ) : workspaces.length ? (
          <DropdownMenuItem disabled>无匹配工作空间</DropdownMenuItem>
        ) : (
          <DropdownMenuItem disabled>没有可访问空间</DropdownMenuItem>
        )}
        {query.data?.nextCursor && (
          <DropdownMenuItem
            onSelect={(event) => {
              event.preventDefault();
              setCursor(query.data.nextCursor);
            }}
          >
            加载下一页
          </DropdownMenuItem>
        )}
        {cursor && (
          <DropdownMenuItem
            onSelect={(event) => {
              event.preventDefault();
              setCursor("");
            }}
          >
            返回首页
          </DropdownMenuItem>
        )}
        <DropdownMenuSeparator />
        <DropdownMenuItem asChild>
          <Link to="/w/$workspaceSlug/apps" params={{ workspaceSlug }}>
            返回当前空间应用列表
          </Link>
        </DropdownMenuItem>
        <DropdownMenuItem asChild>
          <Link to="/">全部工作空间</Link>
        </DropdownMenuItem>
        {current.data?.workspace?.capabilities.includes("workspace:write") && (
          <DropdownMenuItem asChild>
            <Link to="/w/$workspaceSlug/manage/settings" params={{ workspaceSlug }}>
              <Settings2 />
              空间管理
            </Link>
          </DropdownMenuItem>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

function ApplicationSwitcher({ workspaceSlug, applicationSlug }: { workspaceSlug: string; applicationSlug: string }) {
  const [cursor, setCursor] = useState("");
  const [filter, setFilter] = useState("");
  const pathname = useRouterState({ select: (state) => state.location.pathname });
  const workspace = useRPC(WorkspaceService.method.getWorkspace, { slug: workspaceSlug });
  const query = useRPC(
    ApplicationService.method.listApplications,
    { workspaceId: workspace.data?.workspace?.id ?? "", limit: 24, cursor },
    { enabled: !!workspace.data?.workspace?.id },
  );
  const applications = query.data?.applications ?? [];
  const current = applications.find((application) => application.name === applicationSlug);
  const displayName = current?.name ?? applicationSlug;
  const showFilter = applications.length > 6 || filter.trim().length > 0;
  const term = filter.trim().toLocaleLowerCase();
  const visibleApps = term
    ? applications.filter((app) => `${app.name} ${app.description}`.toLocaleLowerCase().includes(term))
    : applications;
  return (
    <DropdownMenu onOpenChange={(open) => !open && setFilter("")}>
      <DropdownMenuTrigger asChild>
        <Button
          variant="ghost"
          size="sm"
          className="h-8 max-w-[min(40vw,210px)] gap-1.5 px-2 font-medium sm:gap-2"
          aria-label="切换应用"
        >
          <span className="flex size-5 shrink-0 items-center justify-center rounded border bg-surface-subtle text-[11px] font-semibold">
            {entityInitial(displayName)}
          </span>
          <span className="truncate">{displayName}</span>
          <ChevronsUpDown className="size-3.5 shrink-0 text-muted-foreground" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="start" className="w-64 max-w-[90vw]">
        <DropdownMenuLabel className="text-xs font-medium text-muted-foreground">
          {workspace.data?.workspace?.name ?? workspaceSlug} · 应用
        </DropdownMenuLabel>
        {showFilter && (
          <div className="px-2 pb-1.5" onKeyDown={(event) => event.stopPropagation()}>
            <Input
              value={filter}
              onChange={(event) => setFilter(event.target.value)}
              placeholder="筛选应用…"
              aria-label="筛选切换应用"
              className="h-7 text-xs"
            />
          </div>
        )}
        <DropdownMenuSeparator />
        {!workspace.data ? (
          <DropdownMenuItem disabled>正在加载…</DropdownMenuItem>
        ) : query.error ? (
          <DropdownMenuItem
            onSelect={(event) => {
              event.preventDefault();
              void query.refetch();
            }}
          >
            加载失败，点击重试
          </DropdownMenuItem>
        ) : visibleApps.length ? (
          visibleApps.map((application) => {
            const subPath = compatibleAppSubPath(pathname, workspaceSlug, applicationSlug, application);
            return (
              <DropdownMenuItem key={application.id} asChild>
                <Link
                  to={`/w/${workspaceSlug}/apps/${application.name}${subPath}` as never}
                  className="flex items-center justify-between gap-2"
                >
                  <span className="truncate">{application.name}</span>
                  {application.name === applicationSlug && <Check className="size-4 shrink-0 text-foreground" />}
                </Link>
              </DropdownMenuItem>
            );
          })
        ) : applications.length ? (
          <DropdownMenuItem disabled>无匹配应用</DropdownMenuItem>
        ) : (
          <DropdownMenuItem disabled>本空间尚无应用</DropdownMenuItem>
        )}
        {query.data?.nextCursor && (
          <DropdownMenuItem
            onSelect={(event) => {
              event.preventDefault();
              setCursor(query.data.nextCursor);
            }}
          >
            加载下一页
          </DropdownMenuItem>
        )}
        {cursor && (
          <DropdownMenuItem
            onSelect={(event) => {
              event.preventDefault();
              setCursor("");
            }}
          >
            返回首页
          </DropdownMenuItem>
        )}
        <DropdownMenuSeparator />
        <DropdownMenuItem asChild>
          <Link to="/w/$workspaceSlug/apps" params={{ workspaceSlug }}>
            返回「{workspace.data?.workspace?.name ?? workspaceSlug}」全部应用
          </Link>
        </DropdownMenuItem>
        <DropdownMenuItem asChild>
          <Link to="/">切换工作空间</Link>
        </DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
