import { createRootRoute, createRoute, createRouter, lazyRouteComponent, Outlet, redirect } from "@tanstack/react-router";
import { ConsoleRoot, AuthenticatedShell } from "./Console";
import { AuthPage } from "./pages/auth";
import { AccountPage } from "./pages/account";
import {
  ApplicationsPage,
  ApplicationAccess,
  ApplicationBasic,
  ApplicationLayout,
  WorkspaceHome,
  WorkspaceLayout,
  WorkspaceManagement,
} from "./pages/workspaces";
import { Notice } from "./components/console-kit";
import { errorMessage } from "./lib/platform";

const search = (raw: Record<string, unknown>): { cursor?: string } => ({
  cursor: typeof raw.cursor === "string" ? raw.cursor : undefined,
});
const deploySearch = (raw: Record<string, unknown>): { cursor?: string; artifactId?: string; deploy?: string } => ({
  ...search(raw),
  artifactId: typeof raw.artifactId === "string" ? raw.artifactId : undefined,
  deploy: typeof raw.deploy === "string" ? raw.deploy : undefined,
});

const root = createRootRoute({
  component: ConsoleRoot,
  notFoundComponent: () => (
    <div className="page">
      <Notice>页面不存在，请从顶部返回工作空间。</Notice>
    </div>
  ),
  errorComponent: ({ error }) => (
    <div className="page">
      <Notice tone="error">页面加载失败：{errorMessage(error)}</Notice>
    </div>
  ),
});

const login = createRoute({
  getParentRoute: () => root,
  path: "/login",
  validateSearch: (raw: Record<string, unknown>): { redirect?: string; return_request?: string; oidc_failed?: boolean } => ({
    oidc_failed: raw.oidc_failed === true || raw.oidc_failed === "true" ? true : undefined,
    redirect: typeof raw.redirect === "string" ? raw.redirect : undefined,
    return_request: typeof raw.return_request === "string" ? raw.return_request : undefined,
  }),
  component: () => <AuthPage mode="login" />,
});
const reset = createRoute({ getParentRoute: () => root, path: "/reset-password", component: () => <AuthPage mode="reset" /> });
const authenticated = createRoute({ getParentRoute: () => root, id: "authenticated", component: AuthenticatedShell });
const home = createRoute({ getParentRoute: () => authenticated, path: "/", validateSearch: search, component: WorkspaceHome });
const account = createRoute({ getParentRoute: () => authenticated, path: "/account", component: () => <AccountPage /> });
const tokens = createRoute({ getParentRoute: () => authenticated, path: "/account/tokens", component: () => <AccountPage tokens /> });
const connections = createRoute({
  getParentRoute: () => authenticated,
  path: "/account/connections",
  component: lazyRouteComponent(() => import("./pages/oauth"), "ConnectionsPage"),
});
const authorize = createRoute({
  getParentRoute: () => authenticated,
  path: "/authorize",
  validateSearch: (raw: Record<string, unknown>): { request_id?: string } => ({
    request_id: typeof raw.request_id === "string" ? raw.request_id : undefined,
  }),
  component: lazyRouteComponent(() => import("./pages/oauth"), "OAuthConsentPage"),
});

const global = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform",
  beforeLoad: () => {
    throw redirect({ to: "/platform/workspaces" });
  },
});
const globalWorkspaces = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/workspaces",
  validateSearch: search,
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformWorkspacesRoute"),
});
const globalUsers = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/users",
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformUsersRoute"),
});
const globalNodes = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/nodes",
  validateSearch: search,
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformNodesRoute"),
});
const globalRegistries = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/registries",
  validateSearch: search,
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformRegistriesRoute"),
});
const globalEnvironments = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/environments",
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformEnvironmentsRoute"),
});
const globalTemplates = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/templates",
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformTemplatesRoute"),
});
const globalSystem = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/system",
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformSystemRoute"),
});
const globalPolicy = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/policy",
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformPolicyRoute"),
});
const globalSettings = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/settings",
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformSettingsRoute"),
});
const globalOIDC = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/oidc",
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformOIDCRoute"),
});
const globalOAuthClients = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/oauth-clients",
  validateSearch: search,
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformOAuthClientsRoute"),
});
const globalAudit = createRoute({
  getParentRoute: () => authenticated,
  path: "/platform/audit",
  validateSearch: search,
  component: lazyRouteComponent(() => import("./pages/platform"), "PlatformAuditRoute"),
});

const workspace = createRoute({ getParentRoute: () => authenticated, path: "/w/$workspaceSlug", component: WorkspaceLayout });
const apps = createRoute({ getParentRoute: () => workspace, path: "apps", validateSearch: search, component: ApplicationsPage });
const app = createRoute({ getParentRoute: () => workspace, path: "apps/$applicationSlug", component: ApplicationLayout });
const overview = createRoute({
  getParentRoute: () => app,
  path: "/",
  component: lazyRouteComponent(() => import("./pages/overview"), "ApplicationOverview"),
});
const basic = createRoute({ getParentRoute: () => app, path: "settings/basic", component: ApplicationBasic });
const access = createRoute({ getParentRoute: () => app, path: "settings/access", validateSearch: search, component: ApplicationAccess });
const builds = createRoute({
  getParentRoute: () => app,
  path: "builds",
  validateSearch: search,
  component: lazyRouteComponent(() => import("./pages/builds"), "BuildsPage"),
});
const newBuild = createRoute({
  getParentRoute: () => app,
  path: "builds/new",
  validateSearch: (raw: Record<string, unknown>): { snapshotId?: string; retryOf?: string } => ({
    snapshotId: typeof raw.snapshotId === "string" ? raw.snapshotId : undefined,
    retryOf: typeof raw.retryOf === "string" ? raw.retryOf : undefined,
  }),
  component: lazyRouteComponent(() => import("./pages/builds"), "NewBuildPage"),
});
const buildDetail = createRoute({
  getParentRoute: () => app,
  path: "builds/$buildId",
  component: lazyRouteComponent(() => import("./pages/builds"), "BuildDetailPage"),
});
const buildSettings = createRoute({
  getParentRoute: () => app,
  path: "builds/settings",
  validateSearch: search,
  component: lazyRouteComponent(() => import("./pages/builds"), "BuildSettingsPage"),
});
const legacyBuildSettings = createRoute({
  getParentRoute: () => app,
  path: "settings/build",
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/w/$workspaceSlug/apps/$applicationSlug/builds/settings", params });
  },
});
const deployments = createRoute({
  getParentRoute: () => app,
  path: "deployments",
  validateSearch: deploySearch,
  component: lazyRouteComponent(() => import("./pages/deployments"), "DeploymentsPage"),
});
const deploymentReleases = createRoute({
  getParentRoute: () => app,
  path: "deployments/releases",
  validateSearch: deploySearch,
  component: lazyRouteComponent(() => import("./pages/deployments"), "DeploymentReleasesPage"),
});
const deploymentDetail = createRoute({
  getParentRoute: () => app,
  path: "deployments/$operationId",
  component: lazyRouteComponent(() => import("./pages/deployments"), "DeploymentDetailPage"),
});
const backups = createRoute({
  getParentRoute: () => app,
  path: "backups",
  component: lazyRouteComponent(() => import("./pages/backups"), "BackupsPage"),
});
const source = createRoute({
  getParentRoute: () => app,
  path: "builds/source",
  validateSearch: search,
  component: lazyRouteComponent(() => import("./pages/source"), "SourcePage"),
});
const legacySource = createRoute({
  getParentRoute: () => app,
  path: "source",
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/w/$workspaceSlug/apps/$applicationSlug/builds/source", params });
  },
});
const runtime = createRoute({
  getParentRoute: () => app,
  path: "deployments/runtime-config",
  component: lazyRouteComponent(() => import("./pages/runtime"), "RuntimePage"),
});
const legacyRuntime = createRoute({
  getParentRoute: () => app,
  path: "settings/runtime",
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config", params });
  },
});
const manage = createRoute({ getParentRoute: () => workspace, path: "manage", component: Outlet });
const manageIndex = createRoute({
  getParentRoute: () => manage,
  path: "/",
  beforeLoad: ({ params }) => {
    throw redirect({ to: "/w/$workspaceSlug/manage/settings", params });
  },
});
const settings = createRoute({ getParentRoute: () => manage, path: "settings", component: () => <WorkspaceManagement tab="settings" /> });
const members = createRoute({ getParentRoute: () => manage, path: "members", validateSearch: search, component: () => <WorkspaceManagement tab="members" /> });
const workspaceAudit = createRoute({ getParentRoute: () => manage, path: "audit", validateSearch: search, component: () => <WorkspaceManagement tab="audit" /> });

const routeTree = root.addChildren([
  login,
  reset,
  authenticated.addChildren([
    home,
    account,
    tokens,
    connections,
    authorize,
    global,
    globalWorkspaces,
    globalUsers,
    globalNodes,
    globalRegistries,
    globalEnvironments,
    globalTemplates,
    globalSystem,
    globalPolicy,
    globalSettings,
    globalOIDC,
    globalOAuthClients,
    globalAudit,
    workspace.addChildren([
      apps,
      app.addChildren([
        overview,
        basic,
        access,
        runtime,
        legacyRuntime,
        source,
        legacySource,
        builds,
        newBuild,
        buildDetail,
        buildSettings,
        legacyBuildSettings,
        deployments,
        deploymentReleases,
        deploymentDetail,
        backups,
      ]),
      manage.addChildren([manageIndex, settings, members, workspaceAudit]),
    ]),
  ]),
]);

// 所有路由查询参数均为扁平字符串/布尔，采用标准 URLSearchParams 避免 BIGINT 数字 ID 被 JSON 序列化加引号。
function parseFlatSearch(searchStr: string): Record<string, unknown> {
  const params = new URLSearchParams(searchStr.startsWith("?") ? searchStr.slice(1) : searchStr);
  const out: Record<string, string> = {};
  params.forEach((value, key) => {
    out[key] = value;
  });
  return out;
}

function stringifyFlatSearch(searchObj: Record<string, unknown>): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(searchObj)) {
    if (value === undefined || value === null || value === "") continue;
    params.set(key, String(value));
  }
  const encoded = params.toString();
  return encoded ? `?${encoded}` : "";
}

export const router = createRouter({
  routeTree,
  defaultPreload: "intent",
  scrollRestoration: true,
  parseSearch: parseFlatSearch,
  stringifySearch: stringifyFlatSearch,
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
