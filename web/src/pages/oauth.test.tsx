import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, expect, it, vi } from "vitest";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { platform } from "../lib/platform";
import { router } from "../router";
import { sessionOptions } from "../session";

function mount(path: string) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(sessionOptions.queryKey, create(GetSessionResponseSchema, { csrfToken: "csrf", user: { id: "user-1", username: "dev", status: "ACTIVE", authVersion: 1n } }));
  const instance = createRouter({ routeTree: router.options.routeTree, history: createMemoryHistory({ initialEntries: [path] }) });
  render(<QueryClientProvider client={client}><RouterProvider router={instance} /></QueryClientProvider>);
}
afterEach(() => { cleanup(); vi.restoreAllMocks(); });
it("授权页明确展示客户端、目标资源与权限说明，点击拒绝提交 deny 决定", async () => {
  const fetcher = vi.spyOn(window, "fetch")
    .mockResolvedValueOnce(new Response(JSON.stringify({
      requestId: "req_abcdefghijklmnopqrstuv", csrfToken: "grant-csrf", formCsrfToken: "session-csrf",
      clientName: "Agent A", clientId: "client-a", clientSource: "pre-registered",
      resource: "https://example.test/mcp",
      requestedScopes: ["workspace", "app"], allowedScopes: ["workspace", "app"], defaultScopes: ["workspace:read", "app:read"],
      offlineAccess: true, defaultOffline: false, offlineMaxDays: 30,
    }), { status: 200, headers: { "Content-Type": "application/json" } }))
    .mockResolvedValueOnce(new Response(JSON.stringify({ redirect: "https://client.example/callback?error=access_denied" }), { status: 200, headers: { "Content-Type": "application/json" } }));
  mount("/authorize?request_id=req_abcdefghijklmnopqrstuv");
  expect(await screen.findByText(/Agent A/)).toBeTruthy();
  expect(screen.getByText("https://example.test/mcp")).toBeTruthy();
  expect(screen.getByRole("checkbox", { name: /允许离线访问/ }).hasAttribute("checked")).toBe(false);
  expect(screen.getAllByText("workspace").length).toBeGreaterThanOrEqual(1);
  await userEvent.click(screen.getByRole("button", { name: "拒绝" }));
  expect(fetcher).toHaveBeenCalledTimes(2);
});
function mockPersonalTokens() {
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values = method.name === "ListAccessTokens" ? {
      tokens: [{ id: "1", name: "build-script", scopes: ["workspace:read", "app:read"], createdAt: "2025-01-01T00:00:00Z", expiresAt: "2099-01-01T00:00:00Z" }],
    } : {};
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
}

it("令牌与授权将有效记录排前，支持仅看有效筛选，同 ID 跨类型撤销只影响选中的授权", async () => {
  mockPersonalTokens();
  const record = {
    id: "1", clientId: "agent-a", resource: "https://example.test/mcp", scopes: ["workspace", "app", "offline_access"],
    createdAt: "2026-01-01T00:00:00Z", expiresAt: "2099-01-01T00:00:00Z", revoked: false,
  };
  vi.spyOn(platform, "listConnections").mockResolvedValue({
    connections: [record, { ...record, id: "2", clientId: "expired", createdAt: "2027-01-01T00:00:00Z", expiresAt: "2026-01-02T00:00:00Z", scopes: ["workspace:read", "app:read"] }],
  });
  const revoke = vi.spyOn(platform, "revokeConnection").mockResolvedValue();
  const revokeToken = vi.spyOn(platform.identity, "revokeAccessToken");
  mount("/account/connections");
  const user = userEvent.setup();
  await screen.findByText("build-script");
  await screen.findByText("agent-a");
  // Active agent-a (2026) sorts ahead of expired (2027).
  expect(screen.getAllByRole("row")[1].textContent).toContain("agent-a");
  expect(screen.getByText("日常开发读写")).toBeTruthy();
  expect(screen.getAllByText("只读").length).toBeGreaterThanOrEqual(2);
  expect(screen.getByText("已过期")).toBeTruthy();
  expect(screen.getByText("离线访问 · 可自动刷新")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "仅看有效" }));
  expect(screen.queryByText("expired")).toBeNull();
  expect(screen.getByText("agent-a")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "个人令牌" }));
  expect(screen.queryByText("agent-a")).toBeNull();
  await user.click(screen.getByRole("button", { name: "OAuth 授权" }));
  expect(screen.queryByText("build-script")).toBeNull();
  await user.click(screen.getByRole("button", { name: "撤销" }));
  expect(revoke).not.toHaveBeenCalled();
  await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "确认" }));
  expect(revoke).toHaveBeenCalledWith("1");
  expect(revokeToken).not.toHaveBeenCalled();
});

it("OAuth 不可用时个人令牌仍可管理", async () => {
  mockPersonalTokens();
  vi.spyOn(platform, "listConnections").mockRejectedValue(new Error("无法读取 OAuth 授权记录。"));
  mount("/account/connections");
  expect(await screen.findByText("build-script")).toBeTruthy();
  expect(await screen.findByText("无法读取 OAuth 授权记录。")).toBeTruthy();
  expect(screen.getByRole("button", { name: "撤销" })).toBeTruthy();
});

it.each([true, false])("默认离线勾选由服务端 defaultOffline 驱动（离线 %s）", async (allowOffline) => {
  const requestId = "req_abcdefghijklmnopqrstuv";
  const fetcher = vi.spyOn(window, "fetch")
    .mockResolvedValueOnce(Response.json({
      requestId, csrfToken: "csrf", formCsrfToken: "form", clientId: "custom-client",
      clientName: "Custom Client", requestedScopes: ["workspace", "app"], allowedScopes: ["workspace", "app"],
      defaultScopes: ["workspace", "app"], offlineAccess: true, defaultOffline: true, offlineMaxDays: 14,
    }))
    .mockResolvedValueOnce(new Response("", { status: 403 }));
  mount(`/authorize?request_id=${requestId}`);
  const checkbox = await screen.findByRole("checkbox", { name: /允许离线访问/ });
  expect((checkbox as HTMLInputElement).checked).toBe(true);
  expect(screen.getByRole("combobox", { name: "离线授权有效期" }).textContent).toContain("14 天");
  if (!allowOffline) {
    await userEvent.click(checkbox);
    expect(screen.queryByRole("combobox", { name: "离线授权有效期" })).toBeNull();
  }
  await userEvent.click(screen.getByRole("button", { name: "允许授权" }));
  const body = fetcher.mock.calls[1][1]?.body as FormData;
  expect(body.get("offline_access")).toBe(allowOffline ? "true" : null);
  expect(body.get("offline_days")).toBe(allowOffline ? "14" : null);
});

it.each(["default", "cicd"] as const)("授权页支持层级权限树选择并提交 scope（%s）", async (mode) => {
  const requestId = "req_abcdefghijklmnopqrstuv";
  const fetcher = vi.spyOn(window, "fetch")
    .mockResolvedValueOnce(Response.json({
      requestId, csrfToken: "csrf", formCsrfToken: "form", clientId: "third-party",
      clientName: "Third Party", requestedScopes: ["workspace", "app"], allowedScopes: ["workspace", "app"],
      defaultScopes: ["workspace:read", "app:read"], offlineAccess: false, defaultOffline: false, offlineMaxDays: 30,
    }))
    .mockResolvedValueOnce(new Response("", { status: 403 }));
  mount(`/authorize?request_id=${requestId}`);
  const user = userEvent.setup();
  await screen.findByRole("group", { name: "权限范围选择" });
  if (mode === "cicd") {
    await user.click(screen.getByRole("button", { name: "CI/CD 构建部署" }));
  }
  await user.click(screen.getByRole("button", { name: "允许授权" }));
  const body = fetcher.mock.calls[1][1]?.body as FormData;
  expect(body.getAll("scope")).toEqual(
    mode === "cicd" ? ["workspace:read", "app:read", "app:deploy"] : ["workspace:read", "app:read"],
  );
});

it("接入指南弹窗提供 CLI、远程 MCP 与 HTTP API 三页签及 PAT Bearer 说明", async () => {
  mockPersonalTokens();
  vi.spyOn(platform, "listConnections").mockResolvedValue({ connections: [] });
  mount("/account/connections");
  const user = userEvent.setup();
  await user.click(await screen.findByRole("button", { name: "接入指南" }));
  const dialog = await screen.findByRole("dialog");
  expect(within(dialog).getByText(/yumme auth login --server/)).toBeTruthy();
  expect(within(dialog).getByText(/yumme auth token --server/)).toBeTruthy();
  expect(within(dialog).getByText(/--token-stdin/)).toBeTruthy();
  expect(within(dialog).getAllByText(/YUMME_TOKEN/).length).toBeGreaterThanOrEqual(1);
  expect(within(dialog).getByText(/yumme workspace list/)).toBeTruthy();
  expect(within(dialog).getAllByText(/不要加/).length).toBeGreaterThanOrEqual(1);

  await user.click(within(dialog).getByRole("tab", { name: "远程 MCP" }));
  expect(within(dialog).getByText(`${window.location.origin}/mcp`)).toBeTruthy();
  expect(within(dialog).getByText(/"Authorization": "Bearer <你的个人访问令牌>"/)).toBeTruthy();
  expect(within(dialog).getByText(/Bearer Token/)).toBeTruthy();
  expect(within(dialog).getByText(/me_get/)).toBeTruthy();
  expect(within(dialog).getByText(/workspace_list/)).toBeTruthy();

  await user.click(within(dialog).getByRole("tab", { name: "HTTP API" }));
  expect(within(dialog).getByText(/curl -fsS -X POST/)).toBeTruthy();
  expect(within(dialog).getByText(/ListWorkspaces/)).toBeTruthy();
  expect(within(dialog).getAllByText(/Authorization: Bearer/).length).toBeGreaterThanOrEqual(1);
});
