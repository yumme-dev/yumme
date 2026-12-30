import { create, toJson } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { afterEach, describe, expect, it, vi } from "vitest";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { createPlatformConnection, can, errorMessage } from "./platform";

const jsonResponse = (schema: Parameters<typeof create>[0], value: Record<string, unknown>) => new Response(JSON.stringify(toJson(schema, create(schema, value))), { status: 200, headers: { "Content-Type": "application/json" } });
afterEach(() => vi.restoreAllMocks());
describe("真实 Connect 安全传输", () => {
  it("先 GET CSRF，再以 Cookie 与 X-CSRF-Token POST GetSession；匿名 user 可为空", async () => {
    const requests: { url: string; init?: RequestInit }[] = [];
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      requests.push({ url: String(input), init });
      if (String(input) === "/auth/csrf") return new Response(JSON.stringify({ csrfToken: "csrf-one" }), { headers: { "Content-Type": "application/json" } });
      return jsonResponse(GetSessionResponseSchema, { csrfToken: "csrf-one" });
    });
    const connection = createPlatformConnection(fetcher);
    const session = await connection.identity.getSession({});
    expect(session.user).toBeUndefined();
    expect(requests[0].url).toBe("/auth/csrf");
    expect(requests[0].init?.credentials).toBe("same-origin");
    expect(requests[1].url).toContain("/api/platform.v1.IdentityService/GetSession");
    expect(requests[1].init?.method).toBe("POST");
    expect(requests[1].init?.credentials).toBe("same-origin");
    expect(new Headers(requests[1].init?.headers).get("X-CSRF-Token")).toBe("csrf-one");
  });
  it("并发请求共享 bootstrap，失败写操作不自动重放", async () => {
    const fetcher = vi.fn(async (input: RequestInfo | URL) => {
      if (String(input) === "/auth/csrf") return new Response('{"csrfToken":"csrf-token"}', { headers: { "Content-Type": "application/json" } });
      if (String(input).includes("Login")) return new Response('{"code":"permission_denied","message":"拒绝"}', { status: 403, headers: { "Content-Type": "application/json" } });
      return jsonResponse(GetSessionResponseSchema, {});
    });
    const connection = createPlatformConnection(fetcher);
    await Promise.all([connection.identity.getSession({}), connection.identity.getSession({})]);
    await expect(connection.identity.login({ username: "root", password: "invalid" })).rejects.toThrow();
    expect(fetcher.mock.calls.filter(([url]) => String(url) === "/auth/csrf")).toHaveLength(1);
    expect(fetcher.mock.calls.filter(([url]) => String(url).includes("Login"))).toHaveLength(1);
  });
  it("源码PUT仍携带Cookie与CSRF且拒绝外部传输地址", async () => {
    const fetcher = vi.fn(async (input: RequestInfo | URL) => String(input) === "/auth/csrf" ? new Response('{"csrfToken":"csrf-upload"}', { headers: { "Content-Type": "application/json" } }) : new Response(null, { status: 204 }));
    const connection = createPlatformConnection(fetcher);
    const file = new File(["archive"], "source.tar.gz");
    await connection.uploadSource("/transfer/source/upload-1", file);
    expect(fetcher).toHaveBeenLastCalledWith("/transfer/source/upload-1", expect.objectContaining({ method: "PUT", body: file, credentials: "same-origin", headers: expect.objectContaining({ "X-CSRF-Token": "csrf-upload" }) }));
    await expect(connection.uploadSource("https://external.example/transfer/secret", file)).rejects.toThrow("地址无效");
    expect(fetcher).toHaveBeenCalledTimes(2);
  });
  it("CSRF bootstrap无效时不发送任何 Connect 写请求", async () => {
    const fetcher = vi.fn(async () => new Response("{}", { headers: { "Content-Type": "application/json" } }));
    await expect(createPlatformConnection(fetcher).identity.login({ username: "test", password: "bad" })).rejects.toThrow("CSRF");
    expect(fetcher).toHaveBeenCalledTimes(1);
  });
});
describe("能力只读取后端结果", () => {
  it("不根据角色或管理员布尔值推导业务权限", () => {
    expect(can({ capabilities: ["application:read"] }, "config:write")).toBe(false);
    expect(can({ capabilities: ["member:write"] }, "member:write")).toBe(true);
    expect(can(undefined, "application:create")).toBe(false);
  });
});

describe("CSRF 静默恢复与主动刷新", () => {
  // 403 + X-Yumme-Error: csrf_invalid is the explicit backend CSRF rejection
  // signature; business RBAC denials never carry this header.
  const csrfRejected = () =>
    new Response(JSON.stringify({ code: "permission_denied", message: "安全校验失败，请刷新页面重试" }), {
      status: 403,
      headers: { "Content-Type": "application/json", "X-Yumme-Error": "csrf_invalid" },
    });
  const csrfTokenOf = (init?: RequestInit) => new Headers(init?.headers).get("X-CSRF-Token");

  it("CSRF 失效的 Connect 请求静默刷新令牌并恰好重放一次成功", async () => {
    let csrfCount = 0;
    const rpcTokens: (string | null)[] = [];
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/auth/csrf") {
        csrfCount += 1;
        return new Response(JSON.stringify({ csrfToken: csrfCount === 1 ? "csrf-one" : "csrf-two" }), { headers: { "Content-Type": "application/json" } });
      }
      rpcTokens.push(csrfTokenOf(init));
      return csrfTokenOf(init) === "csrf-one" ? csrfRejected() : jsonResponse(GetSessionResponseSchema, { csrfToken: "csrf-two" });
    });
    const connection = createPlatformConnection(fetcher);
    const session = await connection.identity.getSession({});
    expect(session.csrfToken).toBe("csrf-two");
    expect(rpcTokens).toEqual(["csrf-one", "csrf-two"]);
    expect(csrfCount).toBe(2);
  });

  it("三个并发的 CSRF 失效请求共享一次单飞刷新并全部成功", async () => {
    let csrfCount = 0;
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/auth/csrf") {
        csrfCount += 1;
        const token = csrfCount === 1 ? "csrf-one" : "csrf-two";
        await new Promise((resolve) => setTimeout(resolve, 0));
        return new Response(JSON.stringify({ csrfToken: token }), { headers: { "Content-Type": "application/json" } });
      }
      return csrfTokenOf(init) === "csrf-two" ? jsonResponse(GetSessionResponseSchema, { csrfToken: "csrf-two" }) : csrfRejected();
    });
    const connection = createPlatformConnection(fetcher);
    const sessions = await Promise.all([connection.identity.getSession({}), connection.identity.getSession({}), connection.identity.getSession({})]);
    expect(sessions.map((s) => s.csrfToken)).toEqual(["csrf-two", "csrf-two", "csrf-two"]);
    expect(csrfCount).toBe(2);
    expect(fetcher.mock.calls.filter(([url]) => String(url).includes("GetSession"))).toHaveLength(6);
  });

  it("持续 CSRF 失效只重放一次并清除缓存，错误文案不再误报权限", async () => {
    let csrfCount = 0;
    let rpcAttempts = 0;
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/auth/csrf") {
        csrfCount += 1;
        return new Response(JSON.stringify({ csrfToken: `csrf-${csrfCount}` }), { headers: { "Content-Type": "application/json" } });
      }
      rpcAttempts += 1;
      return csrfRejected();
    });
    const connection = createPlatformConnection(fetcher);
    const error = await connection.identity.getSession({}).catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(ConnectError);
    expect((error as ConnectError).code).toBe(Code.PermissionDenied);
    expect(rpcAttempts).toBe(2);
    expect(csrfCount).toBe(2);
    const message = errorMessage(error);
    expect(message).not.toContain("没有执行此操作的权限");
    expect(message).toContain("安全校验已失效");
    // The failed cache was reset: the next request fetches a fresh token
    // before sending, and still retries at most once.
    await expect(connection.identity.getSession({})).rejects.toBeInstanceOf(ConnectError);
    expect(csrfCount).toBe(4);
    expect(rpcAttempts).toBe(4);
  });

  it("业务 403 永不重放，且仍按权限错误提示", async () => {
    const fetcher = vi.fn(async (input: RequestInfo | URL) => {
      if (String(input) === "/auth/csrf") return new Response('{"csrfToken":"csrf-one"}', { headers: { "Content-Type": "application/json" } });
      return new Response('{"code":"permission_denied","message":"拒绝"}', { status: 403, headers: { "Content-Type": "application/json" } });
    });
    const connection = createPlatformConnection(fetcher);
    const error = await connection.identity.login({ username: "root", password: "invalid" }).catch((caught: unknown) => caught);
    expect(error).toBeInstanceOf(ConnectError);
    expect((error as ConnectError).code).toBe(Code.PermissionDenied);
    expect(fetcher.mock.calls.filter(([url]) => String(url).includes("Login"))).toHaveLength(1);
    expect(errorMessage(error)).toContain("没有执行此操作的权限");
    expect(errorMessage(error)).toContain("拒绝");
  });

  it("源码上传与撤销连接在 CSRF 失效时静默刷新并重放一次", async () => {
    let csrfCount = 0;
    const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url === "/auth/csrf") {
        csrfCount += 1;
        return new Response(JSON.stringify({ csrfToken: csrfCount === 1 ? "csrf-upload" : "csrf-fresh" }), { headers: { "Content-Type": "application/json" } });
      }
      return csrfTokenOf(init) === "csrf-fresh" ? new Response(null, { status: 204 }) : csrfRejected();
    });
    const connection = createPlatformConnection(fetcher);
    const file = new File(["archive"], "source.tar.gz");
    await connection.uploadSource("/transfer/source/upload-2", file);
    // The retry refresh result stays cached, so revoking right after does not
    // trigger another /auth/csrf round trip.
    await connection.revokeConnection("conn-1");
    expect(csrfCount).toBe(2);
    const uploadCalls = fetcher.mock.calls.filter(([url]) => String(url).startsWith("/transfer/"));
    expect(uploadCalls).toHaveLength(2);
    expect(new Headers(uploadCalls[0][1]?.headers).get("X-CSRF-Token")).toBe("csrf-upload");
    expect(new Headers(uploadCalls[1][1]?.headers).get("X-CSRF-Token")).toBe("csrf-fresh");
    const revokeCalls = fetcher.mock.calls.filter(([url]) => String(url) === "/oauth/connections/revoke");
    expect(revokeCalls).toHaveLength(1);
    expect(new Headers(revokeCalls[0][1]?.headers).get("X-CSRF-Token")).toBe("csrf-fresh");
  });

  it("缓存令牌超过 30 分钟后在下次请求前主动刷新", async () => {
    vi.useFakeTimers();
    try {
      let csrfCount = 0;
      const fetcher = vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        if (String(input) === "/auth/csrf") {
          csrfCount += 1;
          return new Response(JSON.stringify({ csrfToken: csrfCount === 1 ? "csrf-old" : "csrf-new" }), { headers: { "Content-Type": "application/json" } });
        }
        return jsonResponse(GetSessionResponseSchema, { csrfToken: csrfTokenOf(init) ?? "" });
      });
      const connection = createPlatformConnection(fetcher);
      await connection.identity.getSession({});
      expect(csrfCount).toBe(1);
      vi.setSystemTime(Date.now() + 31 * 60 * 1000);
      await connection.identity.getSession({});
      expect(csrfCount).toBe(2);
      // Requests within the freshness window keep using the refreshed token.
      await connection.identity.getSession({});
      expect(csrfCount).toBe(2);
    } finally {
      vi.useRealTimers();
    }
  });
});

describe("credential and session errors", () => {
  it.each([
    { retry: false, credentials: true },
    { retry: false, credentials: false },
    { retry: true, credentials: false },
    { retry: true, credentials: true },
  ])("preserves the session only for credential errors: $retry $credentials", async ({ retry, credentials }) => {
    let csrfCount = 0;
    let rpcCount = 0;
    const expired = vi.fn();
    window.addEventListener("yumme:session-expired", expired);
    const fetcher = vi.fn(async (input: RequestInfo | URL) => {
      if (String(input) === "/auth/csrf") return new Response(JSON.stringify({ csrfToken: `token-${++csrfCount}` }), { headers: { "Content-Type": "application/json" } });
      rpcCount++;
      if (retry && rpcCount === 1) return new Response('{"code":"permission_denied","message":"csrf"}', { status: 403, headers: { "Content-Type": "application/json", "X-Yumme-Error": "csrf_invalid" } });
      if (rpcCount > (retry ? 2 : 1)) return jsonResponse(GetSessionResponseSchema, {});
      return new Response('{"code":"unauthenticated","message":"凭证无效"}', { status: 401, headers: { "Content-Type": "application/json", ...(credentials ? { "X-Yumme-Error": "invalid_credentials" } : {}) } });
    });
    try {
      const client = createPlatformConnection(fetcher);
      let failure: unknown;
      try { await client.identity.getSession({}); } catch (error) { failure = error; }
      expect(failure).toBeInstanceOf(ConnectError);
      expect(errorMessage(failure)).toBe(credentials ? "凭证无效" : "会话已过期，请重新登录。");
      expect(expired).toHaveBeenCalledTimes(credentials ? 0 : 1);
      await client.identity.getSession({});
      expect(csrfCount).toBe((retry ? 2 : 1) + (credentials ? 0 : 1));
    } finally { window.removeEventListener("yumme:session-expired", expired); }
  });
});
