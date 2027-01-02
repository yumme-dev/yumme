import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { createPlatformConnection } from "../lib/platform";
import { TooltipProvider } from "./ui/tooltip";
import {
  ApiDocsTryItPanel,
  buildSchemaSkeleton,
  evaluateTryItEligibility,
  formatResponseText,
  MAX_SCHEMA_DEPTH,
  redactSensitiveJson,
  type OpenApiOperationLike,
  type OpenApiSchemaLike,
} from "./api-docs-try-it";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

function renderPanel(props: {
  method: string;
  path: string;
  operation: OpenApiOperationLike;
  schemas?: Record<string, OpenApiSchemaLike>;
  fetcher?: typeof fetch;
  fetchWithCsrf?: (url: string, buildInit: (token: string) => RequestInit) => Promise<Response>;
}) {
  return render(
    <TooltipProvider>
      <ApiDocsTryItPanel
        method={props.method}
        path={props.path}
        operation={props.operation}
        schemas={props.schemas ?? {}}
        fetcher={props.fetcher}
        fetchWithCsrf={props.fetchWithCsrf}
      />
    </TooltipProvider>,
  );
}

describe("buildSchemaSkeleton", () => {
  it("递归展开 $ref，并在循环引用与最大深度处安全停止", () => {
    const schemas: Record<string, OpenApiSchemaLike> = {
      CreateInput: {
        type: "object",
        properties: {
          name: { type: "string" },
          count: { type: "integer" },
          bigId: { type: "string", format: "int64" },
          enabled: { type: "boolean" },
          meta: { $ref: "#/components/schemas/Meta" },
          node: { $ref: "#/components/schemas/Node" },
          mode: { type: "string", enum: ["FAST", "SAFE"] },
          tags: { type: "array", items: { type: "string" } },
        },
        "x-oneofs": [{ name: "target", fields: ["name", "node"] }],
      },
      Meta: {
        type: "object",
        properties: {
          label: { type: "string" },
        },
      },
      Node: {
        type: "object",
        properties: {
          child: { $ref: "#/components/schemas/Node" },
          leaf: { type: "string" },
        },
      },
      Deep1: { type: "object", properties: { next: { $ref: "#/components/schemas/Deep2" } } },
      Deep2: { type: "object", properties: { next: { $ref: "#/components/schemas/Deep3" } } },
      Deep3: { type: "object", properties: { next: { $ref: "#/components/schemas/Deep4" } } },
      Deep4: { type: "object", properties: { next: { $ref: "#/components/schemas/Deep5" } } },
      Deep5: { type: "object", properties: { next: { $ref: "#/components/schemas/Deep6" } } },
      Deep6: { type: "object", properties: { value: { type: "string" } } },
    };

    const skeleton = buildSchemaSkeleton({ $ref: "#/components/schemas/CreateInput" }, schemas) as Record<string, unknown>;
    expect(skeleton.name).toBe("");
    expect(skeleton.count).toBe(0);
    expect(skeleton.bigId).toBe("0");
    expect(skeleton.enabled).toBe(false);
    expect(skeleton.mode).toBe("FAST");
    expect(skeleton.meta).toEqual({ label: "" });
    expect(skeleton.tags).toEqual([""]);
    // Secondary oneof field omitted to keep ProtoJSON requests valid.
    expect("node" in skeleton).toBe(false);

    const cyclic = buildSchemaSkeleton({ $ref: "#/components/schemas/Node" }, schemas) as Record<string, unknown>;
    expect(cyclic).toEqual({ child: {}, leaf: "" });

    const deep = buildSchemaSkeleton({ $ref: "#/components/schemas/Deep1" }, schemas, MAX_SCHEMA_DEPTH) as Record<string, unknown>;
    expect(deep).toEqual({ next: { next: { next: { next: { next: {} } } } } });
  });
});

describe("evaluateTryItEligibility", () => {
  it("准确区分安全只读与 fail-safe 写操作", () => {
    expect(evaluateTryItEligibility("get", "/.well-known/oauth-authorization-server", {})).toMatchObject({
      allowed: true,
      isConnectRpc: false,
      isWrite: false,
    });
    expect(evaluateTryItEligibility("head", "/api/openapi.json", {})).toMatchObject({
      allowed: true,
      isConnectRpc: false,
      isWrite: false,
    });
    for (const roMethod of [
      "GetSession",
      "ListWorkspaces",
      "CheckPlatformUpgrade",
      "PreviewBuild",
      "ReadBuildLogs",
      "DescribeThing",
      "SearchItems",
      "InspectNode",
      "ExportData",
      "ValidateConfig",
    ]) {
      expect(
        evaluateTryItEligibility("post", `/api/platform.v1.TestService/${roMethod}`, {
          security: [{ sessionCookie: [] }, { bearerAuth: [] }],
        }),
      ).toMatchObject({ allowed: true, isConnectRpc: true, isWrite: false });
    }
    for (const writeMethod of [
      "TestNotificationChannel",
      "TestStorageTarget",
      "CreateWorkspace",
      "UpdateApplication",
      "DeleteBackup",
      "RevokeAccessToken",
      "ResetUserTOTP",
      "EnableApplicationEnvironment",
      "DisableCluster",
      "TriggerCronJob",
      "StopApp",
      "StartApp",
      "RestartRuntimePod",
      "RollbackDeployment",
      "PromoteDeployment",
      "CleanTemp",
      "UpgradePlatform",
      "RevealApplicationConnection",
      "CustomUnknownAction",
      "CompareRuntimeConfigs",
    ]) {
      expect(
        evaluateTryItEligibility("post", `/api/platform.v1.TestService/${writeMethod}`, {
          security: [{ sessionCookie: [] }],
        }),
      ).toMatchObject({ allowed: true, isConnectRpc: true, isWrite: true });
    }
    expect(evaluateTryItEligibility("post", "/custom/unknown", {})).toMatchObject({
      allowed: true,
      isConnectRpc: false,
      isWrite: true,
    });
  });

  it("拦截 WebSocket、二进制、流式、OAuth 重定向、纯 Bearer、Webhook 与 CSRF 接口", () => {
    expect(evaluateTryItEligibility("get", "/ws/workspaces/{ws}/apps/{app}/terminal", { security: [{ sessionCookie: [] }] })).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("get", "/ws/workspaces/{ws}/apps/{app}/tunnel", { security: [{ sessionCookie: [] }] })).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("put", "/transfer/w/{ws}/apps/{app}/uploads/{u}", { requestBody: { content: { "application/gzip": {} } }, security: [{ sessionCookie: [] }] })).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("post", "/api/upload", { requestBody: { content: { "multipart/form-data": {} } } })).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("get", "/api/binary", { responses: { "200": { content: { "application/octet-stream": {} } } } })).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("get", "/api/events", { responses: { "200": { content: { "text/event-stream": {} } } } })).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("get", "/auth/oidc/callback", {})).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("post", "/auth/oidc/start", {})).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("post", "/mcp", { security: [{ bearerAuth: [] }] })).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("get", "/auth/csrf", {})).toMatchObject({ allowed: false });
    expect(evaluateTryItEligibility("post", "/webhooks/git/{token}", {})).toMatchObject({ allowed: false });

    const cases = [
      evaluateTryItEligibility("post", "/mcp", { security: [{ bearerAuth: [] }] }),
      evaluateTryItEligibility("post", "/custom", { security: [{ unknownAuth: [] }] }),
      evaluateTryItEligibility("options", "/api/test", {}),
      evaluateTryItEligibility("get", "https://example.com/api", {}),
      evaluateTryItEligibility("get", "/\\evil.example", {}),
      evaluateTryItEligibility("get", "/ws/workspaces/{ws}/apps/{app}/terminal", { security: [{ sessionCookie: [] }] }),
      evaluateTryItEligibility("get", "/api/events", { responses: { "200": { content: { "text/event-stream": {} } } } }),
      evaluateTryItEligibility("get", "/api/binary", { responses: { "200": { content: { "application/octet-stream": {} } } } }),
      evaluateTryItEligibility("post", "/webhooks/git/{token}", {}),
    ];
    for (const result of cases) {
      expect(result.allowed).toBe(false);
      if (!result.allowed) {
        expect(result.reason).toContain("上方 cURL 示例");
        expect(result.reason).not.toContain("下方 cURL 示例");
      }
    }
  });
});

describe("response redaction and truncation", () => {
  it("脱敏敏感字段并对超大响应安全截断", () => {
    expect(redactSensitiveJson({ csrfToken: "secret-1", ok: true, nested: { cookie: "a=b" } })).toEqual({
      csrfToken: "[已隐藏]",
      ok: true,
      nested: { cookie: "[已隐藏]" },
    });
    const big = JSON.stringify({ data: "x".repeat(200) });
    const formatted = formatResponseText(big, "application/json", 64);
    expect(formatted.isJson).toBe(true);
    expect(formatted.truncated).toBe(true);
    expect(formatted.text).toContain("已截断");
  });
});

describe("ApiDocsTryItPanel 交互行为", () => {
  it("Connect POST RPC 复用 same-origin、X-CSRF-Token、Connect 协议头，并在 CSRF 失效时自动刷新重试一次", async () => {
    let csrfCounter = 0;
    const seenRequests: { url: string; init?: RequestInit }[] = [];
    const mockFetch = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      seenRequests.push({ url, init });
      if (url === "/auth/csrf") {
        csrfCounter += 1;
        return new Response(JSON.stringify({ csrfToken: `tok-${csrfCounter}` }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        });
      }
      const headers = new Headers(init?.headers);
      if (headers.get("X-CSRF-Token") === "tok-1") {
        return new Response(JSON.stringify({ code: "permission_denied", message: "csrf expired" }), {
          status: 403,
          headers: { "Content-Type": "application/json", "X-Yumme-Error": "csrf_invalid" },
        });
      }
      return new Response(JSON.stringify({ workspaces: [{ id: "ws-1" }], csrfToken: "must-hide" }), {
        status: 200,
        headers: {
          "Content-Type": "application/json",
          "X-Trace-Id": "trace-abc-1234567890",
          "Set-Cookie": "yumme_session=secret-cookie",
        },
      });
    });

    const conn = createPlatformConnection(mockFetch);
    renderPanel({
      method: "post",
      path: "/api/platform.v1.WorkspaceService/ListWorkspaces",
      operation: {
        security: [{ bearerAuth: [] }, { sessionCookie: [] }],
        requestBody: { content: { "application/json": { schema: { type: "object", properties: {} } } } },
      },
      fetchWithCsrf: conn.fetchWithCsrf,
    });

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "发送请求" }));

    const resultPanel = await screen.findByRole("region", { name: "调试响应结果" });
    expect(within(resultPanel).getByText(/HTTP 200/)).toBeTruthy();
    expect(within(resultPanel).getByText(/\d+\s*ms/)).toBeTruthy();
    expect(within(resultPanel).getByText("X-Trace-Id:")).toBeTruthy();
    expect(within(resultPanel).getByText(/"id": "ws-1"/)).toBeTruthy();
    expect(resultPanel.textContent).not.toContain("secret-cookie");
    expect(resultPanel.textContent).not.toContain("must-hide");
    expect(resultPanel.textContent).toContain("[已隐藏]");

    const rpcCalls = seenRequests.filter((item) => item.url === "/api/platform.v1.WorkspaceService/ListWorkspaces");
    expect(rpcCalls).toHaveLength(2);
    expect(rpcCalls[0]?.init?.credentials).toBe("same-origin");
    const firstHeaders = new Headers(rpcCalls[0]?.init?.headers);
    const secondHeaders = new Headers(rpcCalls[1]?.init?.headers);
    expect(firstHeaders.get("X-CSRF-Token")).toBe("tok-1");
    expect(secondHeaders.get("X-CSRF-Token")).toBe("tok-2");
    expect(secondHeaders.get("Content-Type")).toBe("application/json");
    expect(secondHeaders.get("Connect-Protocol-Version")).toBe("1");
  });

  it("非法 JSON 显示 role=alert + aria-invalid=true 并阻止发起请求", async () => {
    const fetchWithCsrf = vi.fn();
    renderPanel({
      method: "post",
      path: "/api/platform.v1.WorkspaceService/ListWorkspaces",
      operation: {
        security: [{ sessionCookie: [] }],
        requestBody: { content: { "application/json": { schema: { type: "object", properties: {} } } } },
      },
      fetchWithCsrf,
    });

    const user = userEvent.setup();
    const textarea = screen.getByLabelText("JSON 请求体");
    await user.clear(textarea);
    await user.type(textarea, "{{invalid");
    await user.click(screen.getByRole("button", { name: "发送请求" }));

    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(textarea.getAttribute("aria-invalid")).toBe("true");
    expect(fetchWithCsrf).not.toHaveBeenCalled();
  });

  it("写操作默认未确认阻止发送，勾选后发送并在完成后自动重置确认状态", async () => {
    const fetchWithCsrf = vi.fn(async () => new Response(JSON.stringify({ ok: true }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    }));
    renderPanel({
      method: "post",
      path: "/api/platform.v1.NotificationService/TestNotificationChannel",
      operation: {
        security: [{ sessionCookie: [] }],
        requestBody: { content: { "application/json": { schema: { type: "object", properties: { id: { type: "string" } } } } } },
      },
      fetchWithCsrf,
    });

    const user = userEvent.setup();
    expect(screen.getByRole("status", { name: "写操作风险提示" })).toBeTruthy();
    const sendButton = screen.getByRole("button", { name: "确认发送写请求" }) as HTMLButtonElement;
    const confirmBox = screen.getByLabelText("我已知晓此操作将真实修改实例数据") as HTMLInputElement;

    expect(confirmBox.checked).toBe(false);
    expect(sendButton.disabled).toBe(true);
    await user.click(sendButton);
    expect(fetchWithCsrf).not.toHaveBeenCalled();

    await user.click(confirmBox);
    expect(sendButton.disabled).toBe(false);
    await user.click(sendButton);

    await screen.findByRole("region", { name: "调试响应结果" });
    expect(fetchWithCsrf).toHaveBeenCalledTimes(1);
    expect(confirmBox.checked).toBe(false);
    expect(sendButton.disabled).toBe(true);
  });

  it("支持通过 AbortController 取消进行中的请求", async () => {
    const mockFetch = vi.fn((_url: RequestInfo | URL, init?: RequestInit) => new Promise<Response>((_resolve, reject) => {
      init?.signal?.addEventListener("abort", () => {
        const err = new Error("aborted");
        err.name = "AbortError";
        reject(err);
      });
    }));
    renderPanel({
      method: "get",
      path: "/.well-known/oauth-authorization-server",
      operation: {},
      fetcher: mockFetch,
    });

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "发送请求" }));
    const cancelButton = await screen.findByRole("button", { name: "取消请求" });
    await user.click(cancelButton);

    await waitFor(() => {
      expect(screen.getByText(/已取消请求/)).toBeTruthy();
    });
  });

  it("在途请求切换路由触发 abort 后，旧请求的 AbortError 不污染新路由状态", async () => {
    const mockFetch = vi.fn((_url: RequestInfo | URL, init?: RequestInit) => new Promise<Response>((_resolve, reject) => {
      init?.signal?.addEventListener("abort", () => {
        const err = new Error("aborted on route change");
        err.name = "AbortError";
        reject(err);
      });
    }));

    const { rerender } = renderPanel({
      method: "get",
      path: "/.well-known/oauth-authorization-server",
      operation: {},
      fetcher: mockFetch,
    });

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "发送请求" }));
    expect(await screen.findByRole("button", { name: "取消请求" })).toBeTruthy();

    // Switch to another operation while the first request is in flight.
    rerender(
      <TooltipProvider>
        <ApiDocsTryItPanel
          method="get"
          path="/api/openapi.json"
          operation={{}}
          schemas={{}}
          fetcher={mockFetch}
        />
      </TooltipProvider>,
    );

    await new Promise((resolve) => setTimeout(resolve, 20));
    expect(screen.queryByText(/已取消请求/)).toBeNull();
    expect(screen.queryByRole("region", { name: "调试响应结果" })).toBeNull();
    expect(screen.getByRole("button", { name: "发送请求" })).toBeTruthy();
  });

  it("不可直调路由渲染中文说明且无发送按钮", () => {
    renderPanel({
      method: "post",
      path: "/mcp",
      operation: { security: [{ bearerAuth: [] }] },
    });
    expect(screen.getByText("不支持页内直接调试")).toBeTruthy();
    expect(screen.getByText(/Bearer 令牌/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: /发送/ })).toBeNull();
  });

  it("拦截全部会话变更与一次性秘密签发/绑定/揭示 RPC，保留只读 GetSession", () => {
    const blockedSession = [
      "/api/platform.v1.IdentityService/Login",
      "/api/platform.v1.IdentityService/VerifyLoginTOTP",
      "/api/platform.v1.IdentityService/Logout",
      "/api/platform.v1.IdentityService/ChangePassword",
      "/api/platform.v1.IdentityService/CompletePasswordReset",
      "/api/platform.v1.IdentityService/SetUserStatus",
      "/api/platform.v1.IdentityService/SetUserInstanceAdmin",
    ];
    for (const p of blockedSession) {
      const res = evaluateTryItEligibility("post", p, { security: [{ sessionCookie: [] }] });
      expect(res.allowed, p).toBe(false);
      if (!res.allowed) expect(res.reason).toContain("会话");
    }

    const blockedSecrets = [
      "/api/platform.v1.IdentityService/CreateAccessToken",
      "/api/platform.v1.IdentityService/CreateUser",
      "/api/platform.v1.IdentityService/CreatePasswordReset",
      "/api/platform.v1.IdentityService/BeginTOTPSetup",
      "/api/platform.v1.IdentityService/ConfirmTOTPSetup",
      "/api/platform.v1.IdentityService/DisableTOTP",
      "/api/platform.v1.IdentityService/ResetUserTOTP",
      "/api/platform.v1.EnrollmentService/CreateClusterRegistration",
      "/api/platform.v1.GitSourceService/SaveGitSource",
      "/api/platform.v1.GitSourceService/RotateWebhookSecret",
      "/api/platform.v1.CatalogService/RevealApplicationConnection",
    ];
    for (const p of blockedSecrets) {
      const res = evaluateTryItEligibility("post", p, { security: [{ sessionCookie: [] }] });
      expect(res.allowed, p).toBe(false);
      if (!res.allowed) expect(res.reason).toContain("上方 cURL 示例");
    }

    expect(
      evaluateTryItEligibility("post", "/api/platform.v1.IdentityService/GetSession", {
        security: [{ sessionCookie: [] }],
      }),
    ).toMatchObject({ allowed: true, isConnectRpc: true, isWrite: false });
    expect(
      evaluateTryItEligibility("post", "/api/platform.v1.WorkspaceService/CreateWorkspace", {
        security: [{ sessionCookie: [] }],
      }),
    ).toMatchObject({ allowed: true, isConnectRpc: true, isWrite: true });
  });

  it("x-optional 字段默认从请求骨架与重置中省略，但保留用户手动输入的空串或 false", async () => {
    const schemas: Record<string, OpenApiSchemaLike> = {
      UpdateRegistryRequest: {
        type: "object",
        properties: {
          registryId: { type: "string" },
          name: { type: "string" },
          username: { type: "string", "x-optional": true },
          password: { type: "string", "x-optional": true },
        },
      },
      UpsertSharedVariableRequest: {
        type: "object",
        properties: {
          key: { type: "string" },
          value: { type: "string", "x-optional": true },
          sensitive: { type: "boolean", "x-optional": true },
          nested: {
            type: "object",
            properties: {
              keep: { type: "string" },
              skipMe: { type: "string", "x-optional": true },
            },
          },
        },
      },
    };

    const regSkeleton = buildSchemaSkeleton({ $ref: "#/components/schemas/UpdateRegistryRequest" }, schemas) as Record<string, unknown>;
    expect(regSkeleton).toEqual({ registryId: "", name: "" });
    expect("username" in regSkeleton).toBe(false);
    expect("password" in regSkeleton).toBe(false);

    const varSkeleton = buildSchemaSkeleton({ $ref: "#/components/schemas/UpsertSharedVariableRequest" }, schemas) as Record<string, unknown>;
    expect(varSkeleton).toEqual({ key: "", nested: { keep: "" } });
    expect("value" in varSkeleton).toBe(false);
    expect("sensitive" in varSkeleton).toBe(false);
    expect("skipMe" in (varSkeleton.nested as Record<string, unknown>)).toBe(false);

    let sentBody = "";
    const fetchWithCsrf = vi.fn(async (_url: string, buildInit: (token: string) => RequestInit) => {
      sentBody = String(buildInit("tok").body ?? "");
      return new Response(JSON.stringify({ ok: true }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    });

    renderPanel({
      method: "post",
      path: "/api/platform.v1.InventoryService/UpdateRegistry",
      operation: {
        security: [{ sessionCookie: [] }],
        requestBody: { content: { "application/json": { schema: { $ref: "#/components/schemas/UpdateRegistryRequest" } } } },
      },
      schemas,
      fetchWithCsrf,
    });

    expect(screen.getByText(/已默认省略可选字段/)).toBeTruthy();
    const user = userEvent.setup();
    const editor = screen.getByLabelText("JSON 请求体") as HTMLTextAreaElement;
    expect(JSON.parse(editor.value)).toEqual({ registryId: "", name: "" });

    // Manually entering paired username + empty password "" must survive format and submission.
    await user.clear(editor);
    editor.focus();
    await user.paste('{"registryId":"r1","name":"harbor","username":"robot","password":""}');
    await user.click(screen.getByRole("button", { name: "格式化 JSON" }));
    expect(JSON.parse(editor.value)).toEqual({ registryId: "r1", name: "harbor", username: "robot", password: "" });

    await user.click(screen.getByLabelText("我已知晓此操作将真实修改实例数据"));
    await user.click(screen.getByRole("button", { name: "确认发送写请求" }));
    await waitFor(() => expect(fetchWithCsrf).toHaveBeenCalledTimes(1));
    expect(JSON.parse(sentBody)).toEqual({ registryId: "r1", name: "harbor", username: "robot", password: "" });

    // Reset restores skeleton omitting x-optional fields again; resending keeps them omitted.
    await user.click(screen.getByRole("button", { name: "重置示例" }));
    expect(JSON.parse(editor.value)).toEqual({ registryId: "", name: "" });
    await user.click(screen.getByLabelText("我已知晓此操作将真实修改实例数据"));
    await user.click(screen.getByRole("button", { name: "确认发送写请求" }));
    await waitFor(() => expect(fetchWithCsrf).toHaveBeenCalledTimes(2));
    expect(JSON.parse(sentBody)).toEqual({ registryId: "", name: "" });

    // UpsertSharedVariable: explicit sensitive=false and nested empty value pass through untouched.
    cleanup();
    let varSentBody = "";
    const varFetch = vi.fn(async (_url: string, buildInit: (token: string) => RequestInit) => {
      varSentBody = String(buildInit("tok").body ?? "");
      return new Response(JSON.stringify({ ok: true }), { status: 200, headers: { "Content-Type": "application/json" } });
    });
    renderPanel({
      method: "post",
      path: "/api/platform.v1.SharedVariableService/UpsertSharedVariable",
      operation: {
        security: [{ sessionCookie: [] }],
        requestBody: { content: { "application/json": { schema: { $ref: "#/components/schemas/UpsertSharedVariableRequest" } } } },
      },
      schemas,
      fetchWithCsrf: varFetch,
    });
    const varEditor = screen.getByLabelText("JSON 请求体") as HTMLTextAreaElement;
    await user.clear(varEditor);
    varEditor.focus();
    await user.paste('{"key":"LOG_LEVEL","value":"info","sensitive":false,"nested":{"keep":"x","skipMe":""}}');
    await user.click(screen.getByLabelText("我已知晓此操作将真实修改实例数据"));
    await user.click(screen.getByRole("button", { name: "确认发送写请求" }));
    await waitFor(() => expect(varFetch).toHaveBeenCalledTimes(1));
    expect(JSON.parse(varSentBody)).toEqual({
      key: "LOG_LEVEL", value: "info", sensitive: false, nested: { keep: "x", skipMe: "" },
    });
  });

  it("深度脱敏全部秘密字段、BuildSecret 白名单投影与模板 specJson，损坏 JSON 不回退原文到 DOM 或剪贴板", async () => {
    const redacted = redactSensitiveJson({
      plaintext: "ym_pat_123",
      token: "tok-1",
      access_token: "at-1",
      refreshToken: "rt-1",
      id_token: "it-1",
      challengeToken: "chal-1",
      challenge_token: "chal-2",
      secret: "sec-1",
      clientSecret: "cs-1",
      webhook_secret: "ws-1",
      password: "pw-1",
      connectionUrl: "postgres://u:p@h/db",
      otpauthUrl: "otpauth://totp/x?secret=ABC",
      registration_token: "reg-1",
      activationToken: "act-1",
      reset_token: "rst-1",
      privateKey: "priv",
      signingKey: "sig",
      api_key: "ak",
      hasPassword: true,
      tokenPrefix: "ym_",
      tokenId: "t-1",
      tokenType: "Bearer",
      tlsSecretName: "my-tls",
      secretVar: { key: "API_KEY", sensitive: true, value: "super-secret", defaultValue: "def-1", default_value: "def-2", content: "pem-body" },
      plainVar: { key: "APP_ENV", sensitive: false, value: "prod" },
      validTpl: { specJson: JSON.stringify({ env: [{ key: "DB_PW", sensitive: true, defaultValue: "s3cr3t" }] }) },
      brokenTpl: { spec_json: '{"env":[{"sensitive":true,"content":"leak-spec"' },
    }) as Record<string, unknown>;

    for (const k of [
      "plaintext", "token", "access_token", "refreshToken", "id_token", "challengeToken", "challenge_token", "secret",
      "clientSecret", "webhook_secret", "password", "connectionUrl", "otpauthUrl",
      "registration_token", "activationToken", "reset_token", "privateKey", "signingKey", "api_key",
    ]) {
      expect(redacted[k], k).toBe("[已隐藏]");
    }
    expect(redacted.hasPassword).toBe(true);
    expect(redacted.tokenPrefix).toBe("ym_");
    expect(redacted.tokenId).toBe("t-1");
    expect(redacted.tokenType).toBe("Bearer");
    expect(redacted.tlsSecretName).toBe("my-tls");
    const secretVar = redacted.secretVar as Record<string, unknown>;
    expect(secretVar.value).toBe("[已隐藏]");
    expect(secretVar.defaultValue).toBe("[已隐藏]");
    expect(secretVar.default_value).toBe("[已隐藏]");
    expect(secretVar.content).toBe("[已隐藏]");
    expect((redacted.plainVar as Record<string, unknown>).value).toBe("prod");
    expect((redacted.validTpl as Record<string, string>).specJson).not.toContain("s3cr3t");
    expect((redacted.validTpl as Record<string, string>).specJson).toContain("[已隐藏]");
    expect((redacted.brokenTpl as Record<string, string>).spec_json).toBe("[已隐藏]");

    // BuildSecret RPC keeps only safe metadata keys; unexpected value & string secret stay hidden.
    const bsCreate = redactSensitiveJson(
      {
        secret: {
          id: "bs-1", name: "NPM_TOKEN", purpose: "build", status: "ACTIVE",
          configured: true, createdAt: "2027-01-01T00:00:00Z", updatedAt: "2027-01-01T00:00:00Z",
          value: "unexpected-secret-val", extra: { nested: "hide-me" },
        },
      },
      "/api/platform.v1.BuildSecretService/CreateBuildSecret",
    ) as { secret: Record<string, unknown> };
    expect(bsCreate.secret.id).toBe("bs-1");
    expect(bsCreate.secret.configured).toBe(true);
    expect(bsCreate.secret.value).toBe("[已隐藏]");
    expect(bsCreate.secret.extra).toBe("[已隐藏]");

    const bsString = redactSensitiveJson(
      { secret: "raw-string-secret" },
      "/api/platform.v1.BuildSecretService/ReplaceBuildSecret",
    ) as Record<string, unknown>;
    expect(bsString.secret).toBe("[已隐藏]");

    const brokenJson = formatResponseText('{"plaintext":"ym_pat_leak"', "application/json");
    expect(brokenJson.isJson).toBe(false);
    expect(brokenJson.text).not.toContain("ym_pat_leak");
    expect(brokenJson.text).toContain("已隐藏原文");

    const brokenTextObj = formatResponseText('{"password":"pw_text_plain_leak"', "text/plain");
    expect(brokenTextObj.text).not.toContain("pw_text_plain_leak");
    const brokenTextArr = formatResponseText('[{"token":"tok_arr_leak"', "text/plain");
    expect(brokenTextArr.text).not.toContain("tok_arr_leak");

    const unknownType = formatResponseText('broken secret payload ym_pat_leak2', null);
    expect(unknownType.isJson).toBe(false);
    expect(unknownType.text).not.toContain("ym_pat_leak2");

    // Verify DOM and clipboard copy never receive leaked plaintext from BuildSecret extra value or broken JSON.
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined);
    const bsFetch = vi.fn(async () =>
      new Response(
        JSON.stringify({
          secret: { id: "bs-9", name: "GH_TOKEN", configured: true, value: "ghp_never_leak" },
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      ),
    );
    renderPanel({
      method: "post",
      path: "/api/platform.v1.BuildSecretService/CreateBuildSecret",
      operation: {
        security: [{ sessionCookie: [] }],
        requestBody: { content: { "application/json": { schema: { type: "object", properties: { name: { type: "string" } } } } } },
      },
      fetchWithCsrf: bsFetch,
    });
    await user.click(screen.getByLabelText("我已知晓此操作将真实修改实例数据"));
    await user.click(screen.getByRole("button", { name: "确认发送写请求" }));
    const bsRegion = await screen.findByRole("region", { name: "调试响应结果" });
    expect(bsRegion.textContent).toContain("bs-9");
    expect(bsRegion.textContent).toContain("true");
    expect(bsRegion.textContent).not.toContain("ghp_never_leak");
    await user.click(within(bsRegion).getByRole("button", { name: "复制响应体" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
    expect(writeText.mock.calls[0]?.[0]).not.toContain("ghp_never_leak");

    cleanup();
    const mockFetch = vi.fn().mockResolvedValue(
      new Response('{"plaintext":"ym_pat_never_show"', {
        status: 200,
        headers: { "Content-Type": "application/json" },
      }),
    );
    renderPanel({
      method: "get",
      path: "/.well-known/oauth-authorization-server",
      operation: {},
      fetcher: mockFetch,
    });
    await user.click(screen.getByRole("button", { name: "发送请求" }));
    const resultRegion = await screen.findByRole("region", { name: "调试响应结果" });
    expect(resultRegion.textContent).not.toContain("ym_pat_never_show");
    expect(resultRegion.textContent).toContain("已隐藏原文");
    await user.click(within(resultRegion).getByRole("button", { name: "复制响应体" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledTimes(2));
    expect(writeText.mock.calls[1]?.[0]).not.toContain("ym_pat_never_show");
  });
});
