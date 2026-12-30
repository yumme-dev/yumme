import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { router } from "../router";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import {
  GetSessionResponseSchema,
  LoginResponseSchema,
  VerifyLoginTOTPResponseSchema,
} from "../gen/platform/v1/identity_pb";

function mount(path: string, user?: { id: string; username: string; status: string; authVersion: bigint; totpEnabled: boolean }) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(
    sessionOptions.queryKey,
    create(GetSessionResponseSchema, user ? { csrfToken: "csrf", user } : { csrfToken: "csrf" }),
  );
  const instance = createRouter({
    routeTree: router.options.routeTree,
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={instance} />
    </QueryClientProvider>,
  );
  return client;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("TOTP 登录与个人账户两步验证", () => {
  it("login 返回 mfaRequired 后切换到 6 位 TOTP 表单，无恢复码入口，支持返回登录与 verifyLoginTOTP", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "ListWorkspaces" ? { workspaces: [] } : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const loginSpy = vi.spyOn(platform.identity, "login").mockResolvedValue(
      create(LoginResponseSchema, { mfaRequired: true, challengeToken: "chal_test_123" }),
    );
    const verifySpy = vi.spyOn(platform.identity, "verifyLoginTOTP").mockResolvedValue(
      create(VerifyLoginTOTPResponseSchema, {}),
    );
    const client = mount("/login");
    const fetchSpy = vi.spyOn(client, "fetchQuery").mockResolvedValue(
      create(GetSessionResponseSchema, {
        csrfToken: "csrf",
        user: { id: "u1", username: "alice", status: "ACTIVE", authVersion: 1n, totpEnabled: true },
      }),
    );

    const user = userEvent.setup();
    await user.type(await screen.findByLabelText("用户名"), "alice");
    await user.type(screen.getByLabelText("密码"), "super-secret-password");
    await user.click(screen.getByRole("button", { name: "登录" }));

    expect(loginSpy).toHaveBeenCalledWith({ username: "alice", password: "super-secret-password" });
    const codeInput = await screen.findByLabelText("6 位动态验证码");
    expect(document.body.textContent).toContain("yumme-server admin reset-totp");
    expect(document.body.textContent).not.toMatch(/恢复码|recovery_code/i);

    await user.click(screen.getByRole("button", { name: "返回登录" }));
    expect(await screen.findByLabelText("用户名")).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "登录" }));
    const retryCodeInput = await screen.findByLabelText("6 位动态验证码");
    await user.type(retryCodeInput, "654321");
    await user.click(screen.getByRole("button", { name: "验证并登录" }));

    await waitFor(() =>
      expect(verifySpy).toHaveBeenCalledWith({ challengeToken: "chal_test_123", code: "654321" }),
    );
    expect(fetchSpy).toHaveBeenCalled();
    expect(codeInput).toBeTruthy();
  });

  it("个人账户页嵌入 TotpSetupCard 并反映 session.user.totpEnabled 状态", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, {}) };
    });
    mount("/account", { id: "u1", username: "bob", status: "ACTIVE", authVersion: 1n, totpEnabled: true });
    expect(await screen.findByRole("region", { name: "两步验证" })).toBeTruthy();
    expect(screen.getByText("已开启两步验证")).toBeTruthy();
    expect(screen.getByRole("button", { name: "关闭两步验证" })).toBeTruthy();
  });
});
