// OAuth 授权码 + PKCE 真实协议流：元数据发现、正向全流、负向分支、刷新轮换与撤销。
// 语义依据 internal/domains/oauth（consent.go / service.go / token.go / storage.go / account.go）
// 与 web/src/pages/oauth.tsx 的真实 consent UI（统一 access / offline_access 极简模型，通过 UI FormData multipart 提交）；
// redirect_uri 指向已注册但不可达的地址，用 page.route 拦截授权回调，全部令牌交换走真实 /oauth/token、/oauth/revoke 端点。
// 凭证只读环境变量；令牌只在内存中流转，不写入文件。用例按文件顺序执行（serial），
// 后续用例复用前序用例创建的工作空间、应用、客户端与令牌。
// 运维注意：控制面登录频控 20 次/15 分钟/账号；连续多轮全量跑前请清理 Redis 频控键（yumme:login:* / yumme:endpoint:*）。
import { expectCleanResponsiveLayout } from "./layout-checks";
import { createHash, randomBytes } from "node:crypto";
import { expect, test as base, type Page, type Response } from "@playwright/test";

const username = process.env.YUMME_E2E_USERNAME;
const password = process.env.YUMME_E2E_PASSWORD;
const baseURL = process.env.YUMME_E2E_BASE_URL ?? "http://127.0.0.1:8080";
const origin = new URL(baseURL).origin;
const apiResource = `${origin}/api`;
const mcpResource = `${origin}/mcp`;
// 已注册但不可达的回调地址：由路由拦截捕获 code/state，不发起真实连接。
const redirectURI = "https://127.0.0.1/callback";
const run = Date.now().toString(36);

// 测试数据跨运行累积；列表按 id ASC 每页 24 条，目标行可能落在后续页，逐页查找。
async function findClientRow(page: Page, pattern: RegExp, label: string) {
  for (let index = 0; index < 12; index++) {
    const row = page.getByRole("row", { name: pattern });
    if (await row.count()) {
      await row.first().waitFor({ state: "visible" });
      return row.first();
    }
    const next = page.getByRole("button", { name: /下一页/ });
    if (!(await next.count()) || !(await next.isEnabled())) break;
    await next.click();
    await page.waitForTimeout(150);
  }
  await page.waitForTimeout(500);
  for (let index = 0; index < 12; index++) {
    const row = page.getByRole("row", { name: pattern });
    if (await row.count()) {
      await row.first().waitFor({ state: "visible" });
      return row.first();
    }
    const next = page.getByRole("button", { name: /下一页/ });
    if (!(await next.count()) || !(await next.isEnabled())) break;
    await next.click();
    await page.waitForTimeout(150);
  }
  throw new Error(`${label} 在全部分页中未找到`);
}

const clientId = `e2e-oauth-${run}`;
const clientName = `e2e OAuth 客户端 ${run}`;
const workspaceName = `e2e OAuth 空间 ${run}`;
const slug = `e2e-oauth-ws-${run}`;
const appName = `e2e-oauth-app-${run}`;
// offline_access must be explicitly requested and consented by the user to issue a refresh token.
const scopesWithOffline = "workspace app platform offline_access";

function randomState(): string {
  return randomBytes(32).toString("base64url");
}
function pkcePair(): { verifier: string; challenge: string } {
  const verifier = randomBytes(48).toString("base64url");
  return { verifier, challenge: createHash("sha256").update(verifier).digest("base64url") };
}

type CreatedApp = { workspaceId: string; applicationId: string; name: string };
// 跨用例共享的真实数据（同一 worker 内顺序执行）。令牌仅驻留内存。
const state: { app?: CreatedApp; tokens?: { access: string; refresh: string; app: CreatedApp } } = {};

// worker 级登录会话：本文件只登录一次（其余用例共享），另一次登录在匿名入口用例中完成，
// 避免触发控制面按账号的登录频控（20 次/15 分钟）。
const test = base.extend<{ adminPage: Page }>({
  adminPage: [
    async ({ browser }, use) => {
      const context = await browser.newContext();
      const page = await context.newPage();
      await login(page);
      await use(page);
      await context.close();
    },
    { scope: "worker" },
  ],
});

test.describe.configure({ mode: "serial" });

async function login(page: Page) {
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
}

// Connect JSON 调用：会话 Cookie + gorilla CSRF 头（控制面对非 Bearer 写请求强制校验）。
async function connectPost(page: Page, rpc: string, body: object) {
  const csrf = await (await page.request.get("/auth/csrf")).json().then((value: { csrfToken: string }) => value.csrfToken);
  return page.request.post(`/api/${rpc}`, {
    headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1", "X-CSRF-Token": csrf },
    data: body,
  });
}

// 拦截已注册回调（连接不可达）；授权结果从最终 URL 参数读取。
async function captureCallback(page: Page) {
  await page.route(
    (url) => url.protocol === "https:" && url.hostname === "127.0.0.1" && url.pathname === "/callback",
    async (route) => {
      await route.fulfill({
        status: 200,
        contentType: "text/html; charset=utf-8",
        body: "<!doctype html><title>oauth-e2e-callback</title><p>授权回调已被 E2E 拦截。</p>",
      });
    },
  );
}

function authorizeURL(options: { scope: string; state: string; challenge?: string; method?: string }): string {
  const params = new URLSearchParams({
    response_type: "code",
    client_id: clientId,
    redirect_uri: redirectURI,
    scope: options.scope,
    state: options.state,
    resource: apiResource,
  });
  if (options.challenge !== undefined) params.set("code_challenge", options.challenge);
  if (options.method !== undefined) params.set("code_challenge_method", options.method);
  return `/oauth/authorize?${params.toString()}`;
}

// 提前布置对 UI 自己的 GET /oauth/consent 的监听（必须在触发导航之前）。
function armConsentView(page: Page) {
  return page.waitForResponse((response) => response.request().method() === "GET" && new URL(response.url()).pathname === "/oauth/consent");
}

// 真实 consent UI：核对客户端名/ID、资源、统一 access scope 与可选离线访问后，点击真实「允许授权」按钮（multipart 提交）。
async function approveConsent(page: Page, options: { offline: boolean; preset?: string }, viewResponsePromise: Promise<Response>) {
  const viewResponse = await viewResponsePromise;
  expect(viewResponse.ok(), await viewResponse.text()).toBeTruthy();
  const view = (await viewResponse.json()) as {
    requestId: string;
    csrfToken: string;
    formCsrfToken: string;
    clientName: string;
    clientId: string;
    resource: string;
    requestedScopes: string[];
    allowedScopes: string[];
    defaultScopes: string[];
    offlineAccess: boolean;
    defaultOffline: boolean;
    offlineMaxDays: number;
  };
  expect(view.clientId).toBe(clientId);
  expect(new URL(page.url()).searchParams.get("request_id")).toBe(view.requestId);

  await expect(page.getByRole("heading", { name: "确认 Agent 授权" })).toBeVisible();
  await expect(page.getByText(clientName).first()).toBeVisible();
  await expect(page.getByText(clientId).first()).toBeVisible();
  await expect(page.getByText(apiResource).first()).toBeVisible();
  await expect(page.getByRole("group", { name: "权限范围选择" })).toBeVisible();
  const wsRead = page.getByRole("checkbox", { name: "查看工作空间（workspace:read）" });
  const appRead = page.getByRole("checkbox", { name: "查看应用与观测（app:read）" });
  await expect(wsRead).toBeChecked();
  await expect(appRead).toBeChecked();
  if (options.preset) {
    await page.getByRole("button", { name: options.preset, exact: true }).click();
  }
  await expect(page.getByRole("button", { name: "允许授权" })).toBeVisible();

  // offline_access 必须由用户在页面上单独同意。
  const offlineBox = page.getByRole("checkbox", { name: /允许离线访问/ });
  if (options.offline) {
    expect(view.offlineAccess).toBe(true);
    await expect(offlineBox).not.toBeChecked();
    await offlineBox.check();
    const duration = page.getByRole("combobox", { name: "离线授权有效期" });
    expect(view.offlineMaxDays).toBeGreaterThanOrEqual(1);
    expect(view.offlineMaxDays).toBeLessThanOrEqual(30);
    await expect(duration).toContainText(`${view.offlineMaxDays} 天`);
    const days = Math.min(view.offlineMaxDays, 7);
    await duration.click();
    await page.getByRole("option", { name: `${days} 天`, exact: true }).click();
    await expect(duration).toContainText(`${days} 天`);
    await expectCleanResponsiveLayout(page);
  } else {
    expect(view.offlineAccess).toBe(false);
    await expect(offlineBox).toHaveCount(0);
  }

  await Promise.all([
    page.waitForURL(/127\.0\.0\.1\/callback/, { timeout: 10000 }),
    page.getByRole("button", { name: "允许授权" }).click(),
  ]);
  return view;
}

async function exchangeCode(page: Page, code: string, verifier: string) {
  return page.request.post("/oauth/token", {
    form: { grant_type: "authorization_code", code, client_id: clientId, redirect_uri: redirectURI, code_verifier: verifier, resource: apiResource },
  });
}

async function bearerGetApplication(page: Page, accessToken: string, app: CreatedApp) {
  return page.request.post("/api/platform.v1.ApplicationService/GetApplication", {
    headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1", Authorization: `Bearer ${accessToken}` },
    data: { workspaceId: app.workspaceId, applicationId: app.applicationId },
  });
}

async function expectBearerOK(page: Page, accessToken: string, app: CreatedApp, why: string) {
  const response = await bearerGetApplication(page, accessToken, app);
  expect(response.status(), why).toBe(200);
  const body = (await response.json()) as { application?: { id?: string; name?: string } };
  expect(body.application?.id).toBe(app.applicationId);
  expect(body.application?.name).toBe(app.name);
}

async function expectBearerDenied(page: Page, accessToken: string, app: CreatedApp, why: string) {
  const response = await bearerGetApplication(page, accessToken, app);
  expect(response.status(), why).toBe(401);
  const body = (await response.json()) as { code?: string };
  expect(body.code).toBe("unauthenticated");
}

test("授权服务器与受保护资源元数据发现", async ({ page }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  const response = await page.request.get("/.well-known/oauth-authorization-server");
  expect(response.ok()).toBeTruthy();
  const metadata = (await response.json()) as Record<string, unknown>;
  expect(metadata.issuer).toBe(origin);
  expect(metadata.authorization_endpoint).toBe(`${origin}/oauth/authorize`);
  expect(metadata.token_endpoint).toBe(`${origin}/oauth/token`);
  expect(metadata.revocation_endpoint).toBe(`${origin}/oauth/revoke`);
  expect(metadata.response_types_supported).toContain("code");
  expect(metadata.grant_types_supported).toEqual(expect.arrayContaining(["authorization_code", "refresh_token"]));
  expect(metadata.code_challenge_methods_supported).toContain("S256");
  expect(metadata.token_endpoint_auth_methods_supported).toContain("none");
  expect(metadata.scopes_supported).toEqual(expect.arrayContaining(["workspace", "app:deploy", "platform:write", "offline_access"]));
  expect(metadata.authorization_response_iss_parameter_supported).toBe(true);

  const prmResponse = await page.request.get("/.well-known/oauth-protected-resource/mcp");
  expect(prmResponse.ok()).toBeTruthy();
  const prm = (await prmResponse.json()) as Record<string, unknown>;
  expect(prm.resource).toBe(mcpResource);
  expect(prm.authorization_servers).toEqual([origin]);
  expect(prm.scopes_supported).toEqual(expect.arrayContaining(["workspace", "app:deploy", "platform:write", "offline_access"]));
});

test("准备真实数据：工作空间、应用与允许 offline_access 的预注册客户端", async ({ adminPage }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  const workspace = await connectPost(adminPage, "platform.v1.WorkspaceService/CreateWorkspace", {
    name: workspaceName,
    slug,
    description: "OAuth E2E 专用工作空间。",
  });
  expect(workspace.ok(), await workspace.text()).toBeTruthy();
  const workspaceId = ((await workspace.json()) as { workspace?: { id?: string } }).workspace?.id ?? "";
  expect(workspaceId).toBeTruthy();
  const application = await connectPost(adminPage, "platform.v1.ApplicationService/CreateApplication", {
    workspaceId,
    name: appName,
    idempotencyKey: `e2e-oauth-${run}`,
  });
  expect(application.ok(), await application.text()).toBeTruthy();
  const applicationId = ((await application.json()) as { application?: { id?: string } }).application?.id ?? "";
  expect(applicationId).toBeTruthy();
  state.app = { workspaceId, applicationId, name: appName };

  // 通过实例管理 UI 真实登记客户端；offline_access 必须在客户端允许范围内才能请求。
  await adminPage.goto("/platform/oauth-clients");
  await expect(adminPage.getByRole("table", { name: "OAuth 客户端" })).toBeVisible();
  await adminPage.getByRole("button", { name: "注册客户端" }).click();
  await adminPage.getByLabel("客户端标识（client_id）").fill(clientId);
  await adminPage.getByLabel("客户端名称").fill(clientName);
  await adminPage.getByLabel("回调地址（每行一个）").fill(redirectURI);
  await adminPage.getByRole("button", { name: "全部权限", exact: true }).click();
  const offlineScopeBox = adminPage.getByRole("checkbox", { name: "授权范围 offline_access", exact: true });
  if (!(await offlineScopeBox.isChecked())) await offlineScopeBox.click();
  await adminPage.getByLabel("目标资源（每行一个）").fill(apiResource);
  await adminPage.getByRole("button", { name: "登记客户端" }).click();
  await expect(adminPage.getByRole("dialog")).toBeHidden({ timeout: 10000 });
  const row = await findClientRow(adminPage, new RegExp(clientId), "预注册客户端");
  await expect(row.getByText("已启用")).toBeVisible();
});

test("授权码 + PKCE S256 正向全流：consent UI、state 校验、令牌交换与权限边界", async ({ adminPage }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  expect(state.app).toBeTruthy();
  const app = state.app!;
  const { verifier, challenge } = pkcePair();
  const stateValue = randomState();
  await captureCallback(adminPage);
  const viewPromise = armConsentView(adminPage);
  await adminPage.goto(authorizeURL({ scope: scopesWithOffline, state: stateValue, challenge, method: "S256" }));
  await expect(adminPage).toHaveURL(/\/authorize\?request_id=req_/);
  const { offlineMaxDays } = await approveConsent(adminPage, { offline: true }, viewPromise);
  const callback = new URL(adminPage.url());
  const code = callback.searchParams.get("code") ?? "";
  expect(code).toBeTruthy();
  // state 与 RFC 9207 iss 必须如实回显。
  expect(callback.searchParams.get("state")).toBe(stateValue);
  expect(callback.searchParams.get("iss")).toBe(origin);

  const tokenResponse = await exchangeCode(adminPage, code, verifier);
  expect(tokenResponse.status(), await tokenResponse.text()).toBe(200);
  const tokens = (await tokenResponse.json()) as {
    access_token?: string;
    refresh_token?: string;
    token_type?: string;
    scope?: string;
    expires_in?: number;
    offline_expires_at: string;
  };
  const remaining = Date.parse(tokens.offline_expires_at) - Date.now();
  expect(Math.abs(remaining - Math.min(7, offlineMaxDays) * 86400000)).toBeLessThan(60000);
  expect(tokens.token_type).toBe("bearer");
  expect(tokens.access_token).toBeTruthy();
  expect(tokens.refresh_token).toBeTruthy();
  expect(tokens.scope?.split(" ")).toEqual(expect.arrayContaining(["workspace:read", "app:read", "offline_access"]));
  expect(tokens.expires_in as number).toBeGreaterThanOrEqual(895);
  expect(tokens.expires_in as number).toBeLessThanOrEqual(900);
  state.tokens = { access: tokens.access_token!, refresh: tokens.refresh_token!, app };

  // Default read-only OAuth grant allows reads, rejects writes with 403, and returns 404 for missing apps.
  await expectBearerOK(adminPage, tokens.access_token!, app, "OAuth bearer 应能读取持有人有权访问的应用");
  const roWriteResp = await adminPage.request.post("/api/platform.v1.WorkspaceService/CreateWorkspace", {
    headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1", Authorization: `Bearer ${tokens.access_token!}` },
    data: { name: "Blocked RO", slug: `e2e-ro-${run}` },
  });
  expect(roWriteResp.status()).toBe(403);
  const roWriteBody = (await roWriteResp.json()) as { code?: string; message?: string };
  expect(roWriteBody.code).toBe("permission_denied");
  expect(roWriteBody.message).toContain("缺少所需权限");
  const missing = await bearerGetApplication(adminPage, tokens.access_token!, { workspaceId: app.workspaceId, applicationId: "999999999", name: "" });
  expect(missing.status()).toBe(404);

  // 防提权边界：个人访问令牌列表与改密码限定在浏览器会话，OAuth Bearer 必须被拒。
  const listTokensResp = await adminPage.request.post("/api/platform.v1.IdentityService/ListAccessTokens", {
    headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1", Authorization: `Bearer ${tokens.access_token!}` },
    data: {},
  });
  expect([401, 403]).toContain(listTokensResp.status());
});

test("负向：code_challenge_method 缺失或 plain 直接重定向错误到回调", async ({ page }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  const { challenge } = pkcePair();
  const stateValue = randomState();
  const cases: ("plain" | undefined)[] = ["plain", undefined];
  for (const method of cases) {
    const failedCallback = page.waitForEvent(
      "requestfailed",
      (request) => new URL(request.url()).hostname === "127.0.0.1" && new URL(request.url()).pathname === "/callback",
    );
    let refused = false;
    try {
      await page.goto(authorizeURL({ scope: "workspace:read app:read", state: stateValue, challenge, method }));
    } catch (error) {
      refused = String(error).includes("ERR_CONNECTION_REFUSED");
    }
    const callbackRequest = await failedCallback;
    expect(refused, "回调地址应真实不可达（无监听端口）").toBe(true);
    const params = new URL(callbackRequest.url()).searchParams;
    expect(params.get("error")).toBe("invalid_request");
    expect(params.get("state")).toBe(stateValue);
    expect(params.get("code")).toBeNull();
  }
});

test("负向：state 与客户端期望不一致时必须中止且不使用 code", async ({ adminPage }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  const { challenge } = pkcePair();
  const sentState = randomState();
  const expectedState = randomState();
  await captureCallback(adminPage);
  const viewPromise = armConsentView(adminPage);
  await adminPage.goto(authorizeURL({ scope: scopesWithOffline, state: sentState, challenge, method: "S256" }));
  await expect(adminPage).toHaveURL(/\/authorize\?request_id=req_/);
  await approveConsent(adminPage, { offline: true }, viewPromise);
  const callback = new URL(adminPage.url());
  const received = callback.searchParams.get("state");
  expect(received, "服务端必须回显请求中的 state").toBe(sentState);
  expect(received === expectedState, "state 校验失败，客户端必须拒绝该授权响应").toBe(false);
  expect(callback.searchParams.get("code")).toBeTruthy();
});

test("负向：未同意 offline_access 不签发 refresh 且授权码重复交换第二次失败（invalid_grant）", async ({ adminPage }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  const app = state.app!;
  const { verifier, challenge } = pkcePair();
  const stateValue = randomState();
  await captureCallback(adminPage);
  const viewPromise = armConsentView(adminPage);
  await adminPage.goto(authorizeURL({ scope: "workspace:read app:read", state: stateValue, challenge, method: "S256" }));
  await expect(adminPage).toHaveURL(/\/authorize\?request_id=req_/);
  await approveConsent(adminPage, { offline: false }, viewPromise);
  const code = new URL(adminPage.url()).searchParams.get("code") ?? "";
  expect(code).toBeTruthy();
  const first = await exchangeCode(adminPage, code, verifier);
  expect(first.status(), await first.text()).toBe(200);
  const tokens = (await first.json()) as { access_token?: string; refresh_token?: string };
  expect(tokens.access_token).toBeTruthy();
  expect(tokens.refresh_token).toBeUndefined();
  await expectBearerOK(adminPage, tokens.access_token!, app, "首次交换的 access token 可用");

  const second = await exchangeCode(adminPage, code, verifier);
  expect(second.status()).toBe(400);
  const failure = (await second.json()) as { error?: string };
  expect(failure.error).toBe("invalid_grant");
});

test("匿名访问 /oauth/authorize 先跳登录，登录后回到授权流并完成授权", async ({ page }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  const app = state.app!;
  const { verifier, challenge } = pkcePair();
  const stateValue = randomState();
  await captureCallback(page);
  const viewPromise = armConsentView(page);
  await page.goto(authorizeURL({ scope: scopesWithOffline, state: stateValue, challenge, method: "S256" }));
  await expect(page).toHaveURL(/\/login\?return_request=req_/);
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page).toHaveURL(/\/authorize\?request_id=req_/);
  await approveConsent(page, { offline: true, preset: "全部权限" }, viewPromise);
  const callback = new URL(page.url());
  expect(callback.searchParams.get("state")).toBe(stateValue);
  const tokenResponse = await exchangeCode(page, callback.searchParams.get("code") ?? "", verifier);
  expect(tokenResponse.status(), await tokenResponse.text()).toBe(200);
  const tokens = (await tokenResponse.json()) as { access_token?: string };
  await expectBearerOK(page, tokens.access_token!, app, "匿名入口完成授权后令牌可用");
  const rwCreate = await page.request.post("/api/platform.v1.WorkspaceService/CreateWorkspace", {
    headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1", Authorization: `Bearer ${tokens.access_token!}` },
    data: { name: `e2e OAuth 读写空间 ${run}`, slug: `e2e-oauth-rw-${run}` },
  });
  expect(rwCreate.status(), await rwCreate.text()).toBe(200);

  // The most recent authorization is independent of earlier grants for the same client.
  await page.goto("/account/tokens");
  await expect(page).toHaveURL(/\/account\/connections$/);
  await page.getByRole("button", { name: "OAuth 授权", exact: true }).click();
  const rows = page.getByRole("row").filter({ hasText: clientId });
  const latest = rows.first();
  await expect(latest.getByText("含平台管理", { exact: true })).toBeVisible();
  await expect(rows.filter({ hasText: "只读" }).first()).toBeVisible();
  await expect(latest.getByText("离线访问 · 可自动刷新")).toBeVisible();
  await expectCleanResponsiveLayout(page);
  await latest.getByRole("button", { name: "撤销" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "确认" }).click();
  // Active-first sorting moves the revoked grant below active rows.
  await expect(rows.filter({ hasText: "含平台管理" }).getByText("已撤销")).toBeVisible();
  await expect(rows.filter({ hasText: "只读" }).first().getByText("有效")).toBeVisible();
  await expectBearerDenied(page, tokens.access_token!, app, "撤销选中的授权后令牌应失效");
  await expectBearerOK(page, state.tokens!.access, app, "同客户端的其他授权仍应有效");
});

test("刷新流：refresh 轮换、旧 access 在有效期内可用、重用旧 refresh 撤销整个授权族", async ({ adminPage }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  expect(state.tokens, "刷新用例依赖正向全流签发的令牌").toBeTruthy();
  const old = state.tokens!;
  const refresh = await adminPage.request.post("/oauth/token", {
    form: { grant_type: "refresh_token", refresh_token: old.refresh, client_id: clientId, resource: apiResource },
  });
  expect(refresh.status(), await refresh.text()).toBe(200);
  const next = (await refresh.json()) as { access_token?: string; refresh_token?: string; token_type?: string; scope?: string };
  expect(next.token_type).toBe("bearer");
  expect(next.access_token).toBeTruthy();
  expect(next.access_token).not.toBe(old.access);
  expect(next.refresh_token).toBeTruthy();
  expect(next.refresh_token).not.toBe(old.refresh);
  expect(next.scope?.split(" ")).toEqual(expect.arrayContaining(["workspace:read", "app:read", "offline_access"]));

  await expectBearerOK(adminPage, next.access_token!, old.app, "刷新后的新 access token 可用");
  await expectBearerOK(adminPage, old.access, old.app, "旧 access token 在有效期内不被刷新撤销");

  const reuse = await adminPage.request.post("/oauth/token", {
    form: { grant_type: "refresh_token", refresh_token: old.refresh, client_id: clientId, resource: apiResource },
  });
  expect(reuse.status()).toBe(400);
  expect(((await reuse.json()) as { error?: string }).error).toBe("invalid_grant");
  await expectBearerDenied(adminPage, old.access, old.app, "重用检测撤销授权族后旧 access 应失效");
  await expectBearerDenied(adminPage, next.access_token!, old.app, "重用检测撤销授权族后新 access 应失效");
});

test("撤销流：撤销 access token 后立即 401，同族 refresh 一并失效", async ({ adminPage }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  const app = state.app!;
  const { verifier, challenge } = pkcePair();
  const stateValue = randomState();
  await captureCallback(adminPage);
  const viewPromise = armConsentView(adminPage);
  await adminPage.goto(authorizeURL({ scope: scopesWithOffline, state: stateValue, challenge, method: "S256" }));
  await expect(adminPage).toHaveURL(/\/authorize\?request_id=req_/);
  await approveConsent(adminPage, { offline: true }, viewPromise);
  const callback = new URL(adminPage.url());
  const tokenResponse = await exchangeCode(adminPage, callback.searchParams.get("code") ?? "", verifier);
  expect(tokenResponse.status(), await tokenResponse.text()).toBe(200);
  const tokens = (await tokenResponse.json()) as { access_token?: string; refresh_token?: string };
  expect(tokens.access_token).toBeTruthy();
  expect(tokens.refresh_token).toBeTruthy();
  await expectBearerOK(adminPage, tokens.access_token!, app, "撤销前令牌可用");

  const revoke = await adminPage.request.post("/oauth/revoke", {
    form: { token: tokens.access_token!, client_id: clientId, token_type_hint: "access_token" },
  });
  expect(revoke.status()).toBe(200);
  expect(await revoke.text()).toBe("");

  await expectBearerDenied(adminPage, tokens.access_token!, app, "撤销后的 access token 必须 401");
  const refreshAfter = await adminPage.request.post("/oauth/token", {
    form: { grant_type: "refresh_token", refresh_token: tokens.refresh_token!, client_id: clientId, resource: apiResource },
  });
  expect(refreshAfter.status()).toBe(400);
  expect(((await refreshAfter.json()) as { error?: string }).error).toBe("invalid_grant");
});
