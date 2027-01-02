import { Code, ConnectError, createClient, type Interceptor } from "@connectrpc/connect";
import { createConnectTransport } from "@connectrpc/connect-web";
import { IdentityService } from "../gen/platform/v1/identity_pb";
import { OAuthAdminService } from "../gen/platform/v1/oauth_admin_pb";
import { ApplicationService, WorkspaceService } from "../gen/platform/v1/resources_pb";
import { RuntimeConfigService } from "../gen/platform/v1/runtime_config_pb";
import { SourceService } from "../gen/platform/v1/source_pb";
import { InventoryService } from "../gen/platform/v1/inventory_pb";
import { EnrollmentService } from "../gen/platform/v1/enrollment_pb";
import { BuildService } from "../gen/platform/v1/build_pb";
import { BuildSecretService } from "../gen/platform/v1/build_secret_pb";
import { CatalogService } from "../gen/platform/v1/catalog_pb";
import { DeploymentService } from "../gen/platform/v1/deployment_pb";
import { BackupService } from "../gen/platform/v1/backup_pb";
import { NotificationService } from "../gen/platform/v1/notification_pb";
import { StorageTargetService } from "../gen/platform/v1/storage_target_pb";
import { SharedVariableService } from "../gen/platform/v1/shared_variable_pb";

export type OAuthConnection = { id: string; clientId: string; resource: string; scopes: string[]; createdAt: string; expiresAt: string; revoked: boolean };

// CSRF token is kept in memory only; the session lives in an HttpOnly cookie
// and no secret is ever written to browser storage.
const CSRF_MAX_AGE_MS = 30 * 60 * 1000;
const TAB_IDLE_REFRESH_MS = 5 * 60 * 1000;
const YUMME_ERROR_HEADER = "x-yumme-error";
const INVALID_CREDENTIALS_MARKER = "invalid_credentials";
const CSRF_INVALID_MARKER = "csrf_invalid";

// Explicit CSRF rejection signature from the session middleware: HTTP 403 with
// the X-Yumme-Error: csrf_invalid marker header (Connect surfaces response
// headers on ConnectError.metadata as lowercase keys). Business RBAC denials
// carry no such header, so they are never mistaken for CSRF failures.
function isCsrfConnectError(error: unknown): boolean {
  return error instanceof ConnectError && error.metadata.get(YUMME_ERROR_HEADER) === CSRF_INVALID_MARKER;
}

function isCredentialsConnectError(error: unknown): boolean {
  return error instanceof ConnectError && error.code === Code.Unauthenticated && error.metadata.get(YUMME_ERROR_HEADER) === INVALID_CREDENTIALS_MARKER;
}
function isSessionExpiredConnectError(error: unknown): boolean {
  return error instanceof ConnectError && error.code === Code.Unauthenticated && !isCredentialsConnectError(error);
}

// Same detection for raw fetch responses; only 403 responses are inspected so
// success bodies are never consumed a second time.
async function isCsrfResponse(response: Response): Promise<boolean> {
  return response.status === 403 && response.headers.get("X-Yumme-Error") === CSRF_INVALID_MARKER;
}

export function createPlatformConnection(fetcher?: typeof fetch) {
  const doFetch: typeof fetch = fetcher ?? ((...args) => fetch(...args));
  let csrfToken = "";
  let csrfFetchedAt = 0;
  let pending: Promise<string> | undefined;
  // Serve the cached token while it is fresh; otherwise (or when forced) join
  // the in-flight refresh so concurrent callers share one /auth/csrf request.
  async function csrf(forceRefresh = false): Promise<string> {
    if (!forceRefresh && csrfToken && Date.now() - csrfFetchedAt < CSRF_MAX_AGE_MS) return csrfToken;
    pending ??= doFetch("/auth/csrf", { credentials: "same-origin", cache: "no-store" })
      .then(async (response) => {
        if (!response.ok) throw new Error("无法初始化安全会话，请重试");
        const data: unknown = await response.json();
        if (!data || typeof data !== "object" || !("csrfToken" in data) || typeof data.csrfToken !== "string" || !data.csrfToken) {
          throw new Error("服务端未返回 CSRF 令牌");
        }
        csrfToken = data.csrfToken;
        csrfFetchedAt = Date.now();
        return csrfToken;
      }).finally(() => { pending = undefined; });
    return pending;
  }
  // Single-flight refresh after an explicit CSRF rejection: if another caller
  // already obtained a different token, reuse it instead of hitting /auth/csrf
  // again; otherwise clear the cache and force one deduplicated refresh.
  async function refreshCsrf(staleToken: string): Promise<string> {
    if (csrfToken && csrfToken !== staleToken) return csrfToken;
    csrfToken = "";
    csrfFetchedAt = 0;
    return csrf(true);
  }
  function setCsrfToken(value: string) {
    if (value) {
      csrfToken = value;
      csrfFetchedAt = Date.now();
    }
  }
  function resetCsrf() {
    csrfToken = "";
    csrfFetchedAt = 0;
  }
  // Send once with the cached token; on an explicit CSRF rejection refresh the
  // token silently and retry at most once. The server rejects CSRF failures
  // before any handler runs, so the replay is side-effect-free; a token that is
  // still rejected is dropped so the next manual action fetches a fresh one.
  async function fetchWithCsrf(url: string, buildInit: (token: string) => RequestInit): Promise<Response> {
    const token = await csrf();
    let response = await doFetch(url, buildInit(token));
    if (await isCsrfResponse(response)) {
      const fresh = await refreshCsrf(token);
      response = await doFetch(url, buildInit(fresh));
      if (await isCsrfResponse(response)) resetCsrf();
    }
    return response;
  }
  // After a long idle period in a hidden tab, drop the cached token so the next
  // request fetches a fresh one (the server may have rotated the cookie in the
  // meantime). Attached only for the default-fetch connection so tests creating
  // many connections with custom fetchers do not accumulate listeners.
  if (!fetcher && typeof document !== "undefined" && typeof document.addEventListener === "function") {
    let hiddenAt = 0;
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "hidden") {
        hiddenAt = Date.now();
      } else if (document.visibilityState === "visible") {
        if (hiddenAt && Date.now() - hiddenAt >= TAB_IDLE_REFRESH_MS) resetCsrf();
        hiddenAt = 0;
      }
    });
  }
  const security: Interceptor = (next) => async (request) => {
    const token = await csrf();
    request.header.set("X-CSRF-Token", token);
    try {
      return await next(request);
    } catch (error) {
      if (isCsrfConnectError(error)) {
        // Explicit CSRF rejection: the server rejected the request before any
        // handler ran, so replaying once with a fresh token is side-effect-free.
        const fresh = await refreshCsrf(token);
        request.header.set("X-CSRF-Token", fresh);
        try {
          return await next(request);
        } catch (retryError) {
          if (isCsrfConnectError(retryError)) {
            // Still rejected: drop the cache so a later manual retry fetches fresh.
            resetCsrf();
          } else if (isSessionExpiredConnectError(retryError) && typeof window !== "undefined") {
            resetCsrf();
            window.dispatchEvent(new Event("yumme:session-expired"));
          }
          throw retryError;
        }
      }
      if (isSessionExpiredConnectError(error) && typeof window !== "undefined") {
        resetCsrf();
        window.dispatchEvent(new Event("yumme:session-expired"));
      }
      // Non-CSRF failures, including business RBAC 403s, are never replayed.
      throw error;
    }
  };
  const transport = createConnectTransport({
    baseUrl: "/api", useHttpGet: false, interceptors: [security],
    fetch: (input, init) => doFetch(input, { ...init, credentials: "same-origin" }),
  });
  return {
    transport,
    identity: createClient(IdentityService, transport),
    oauthAdmin: createClient(OAuthAdminService, transport),
    workspaces: createClient(WorkspaceService, transport),
    applications: createClient(ApplicationService, transport),
    runtime: createClient(RuntimeConfigService, transport),
    sources: createClient(SourceService, transport),
    inventory: createClient(InventoryService, transport),
    enrollment: createClient(EnrollmentService, transport),
    builds: createClient(BuildService, transport),
    buildSecrets: createClient(BuildSecretService, transport),
    deployments: createClient(DeploymentService, transport),
    catalog: createClient(CatalogService, transport),
    backups: createClient(BackupService, transport),
    notifications: createClient(NotificationService, transport),
    storageTargets: createClient(StorageTargetService, transport),
    sharedVariables: createClient(SharedVariableService, transport),
    async externalLoginEnabled(signal?: AbortSignal) {
      const response = await doFetch("/auth/oidc/status", { credentials: "same-origin", cache: "no-store", signal });
      if (!response.ok) return false;
      const data = await response.json() as { enabled?: boolean };
      return data.enabled === true;
    },
    async startExternalLogin(input: { returnRequest?: string; redirect?: string; provider?: string }) {
      const search = input.provider ? `?provider=${encodeURIComponent(input.provider)}` : "";
      const response = await fetchWithCsrf(`/auth/oidc/start${search}`, (token) => ({
        method: "POST", credentials: "same-origin",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": token }, body: JSON.stringify(input),
      }));
      if (response.status === 429) throw new Error("登录尝试过于频繁，请稍后重试。");
      if (!response.ok) throw new Error("外部登录暂不可用，请重试或使用本地账户。");
      const data = await response.json() as { url: string };
      const target = new URL(data.url);
      if (!["http:", "https:"].includes(target.protocol)) throw new Error("外部登录地址无效。");
      window.location.assign(target.href);
    },
    async listConnections(signal?: AbortSignal): Promise<{ connections: OAuthConnection[]; disabled?: boolean }> {
      const response = await doFetch("/oauth/connections", { credentials: "same-origin", cache: "no-store", signal });
      if (response.status === 404) return { connections: [], disabled: true };
      if (!response.ok) throw new Error("无法读取 OAuth 授权记录。");
      return response.json() as Promise<{ connections: OAuthConnection[]; disabled?: boolean }>;
    },
    async revokeConnection(id: string) {
      const response = await fetchWithCsrf("/oauth/connections/revoke", (token) => ({ method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json", "X-CSRF-Token": token }, body: JSON.stringify({ id }) }));
      if (!response.ok) throw new Error("无法撤销连接，请刷新后重试。");
    },
    async uploadSource(path: string, body: File, signal?: AbortSignal) {
      if (!path.startsWith("/transfer/") || path.startsWith("//")) throw new Error("服务端返回的文件传输地址无效");
      const response = await fetchWithCsrf(path, (token) => ({ method: "PUT", credentials: "same-origin", headers: { "X-CSRF-Token": token, "Content-Type": "application/gzip" }, body, signal }));
      if (!response.ok) throw new Error(`源码传输未完成（HTTP ${response.status}），请确认会话和网络后重试。`);
    },
    fetchWithCsrf,
    setCsrfToken,
    resetCsrf,
  };
}

export const platform = createPlatformConnection();
export function errorMessage(error: unknown): string {
  if (error instanceof ConnectError) {
    const detail = error.rawMessage;
    if (isCsrfConnectError(error)) return "安全校验已失效，请重试或刷新页面（如持续出现请检查浏览器 Cookie 设置）。";
    if (isCredentialsConnectError(error)) return detail || "账号、密码或登录凭证无效";
    if (error.code === Code.Unauthenticated) return "会话已过期，请重新登录。";
    if (error.code === Code.PermissionDenied) return `没有执行此操作的权限。${detail}`;
    if (error.code === Code.NotFound) return "资源不存在、已归档，或当前账户无权访问。";
    if (error.code === Code.Aborted || error.code === Code.AlreadyExists) {
      if (!detail || detail === "数据已变化，请刷新后重试") return "数据发生冲突，请刷新后重试。";
      return detail;
    }
    if (error.code === Code.Unavailable) return "暂时无法连接控制面，请检查网络后重试。";
    return detail || "请求未完成，请重试。";
  }
  return error instanceof Error ? error.message : "请求未完成，请重试。";
}

import { ALL_BUSINESS_SCOPES, OFFLINE_ACCESS_SCOPE } from "./scopes";

export const oauthScopes = [...ALL_BUSINESS_SCOPES, OFFLINE_ACCESS_SCOPE];
export const can = (resource: { capabilities: string[] } | undefined, capability: string) => resource?.capabilities.includes(capability) ?? false;
export const formatTime = (value: string) => value && Number.isFinite(Date.parse(value)) ? new Intl.DateTimeFormat("zh-CN", { dateStyle: "medium", timeStyle: "short" }).format(new Date(value)) : "—";
export const roleLabel = (value: string) => ({ admin: "空间管理员", member: "普通成员", instance_admin: "全局管理员", workspace_admin: "空间管理员", viewer: "查看者", developer: "开发者", maintainer: "应用管理员" }[value] ?? value);
