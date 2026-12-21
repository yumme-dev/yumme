import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { router } from "../router";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";

type Message = Record<string, unknown>;
type Handler = (message: Message) => unknown;

function mountSystemPage(
  handlers: Record<string, Handler>,
  opts: { admin?: boolean; systemStatusDisabled?: boolean } = {},
) {
  const { admin = true, systemStatusDisabled = false } = opts;
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const calls: Record<string, Message[]> = {};
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, message) => {
    const handler = handlers[method.name];
    (calls[method.name] ??= []).push(message as Message);
    if (!handler) throw new Error(`测试未处理方法 ${method.name}`);
    return {
      stream: false,
      service: method.parent,
      method,
      header: new Headers(),
      trailer: new Headers(),
      message: create(method.output, handler(message as unknown as Message) as never),
    };
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(
    sessionOptions.queryKey,
    create(GetSessionResponseSchema, {
      csrfToken: "csrf",
      systemStatusDisabled,
      user: { id: "1", username: "admin", status: "active", instanceAdmin: admin, authVersion: 1n },
    }),
  );
  const instance = createRouter({
    routeTree: router.options.routeTree,
    history: createMemoryHistory({ initialEntries: ["/platform/system"] }),
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={instance} />
    </QueryClientProvider>,
  );
  return calls;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("全局管理 · 系统组件只读观测与日志", () => {
  it("全局管理员查看预设系统组件并可打开弹窗查看组件容器日志", async () => {
    const user = userEvent.setup();
    const calls = mountSystemPage({
      ListSystemComponents: () => ({
        observedAt: "2026-12-12T16:00:00Z",
        components: [
          {
            uid: "u1",
            namespace: "yumme-system",
            name: "yumme-server",
            podName: "yumme-server-abc",
            container: "server",
            image: "ghcr.io/yumme-dev/yumme-server:v0.1.0",
            phase: "Running",
            ready: true,
            restarts: 0,
            nodeName: "node-1",
            startedAt: "2026-12-12T15:00:00Z",
          },
          {
            uid: "u2",
            namespace: "kube-system",
            name: "traefik",
            podName: "traefik-xyz",
            container: "traefik",
            image: "rancher/mirrored-library-traefik:3.6.7",
            phase: "Running",
            ready: true,
            restarts: 1,
            nodeName: "node-1",
            startedAt: "2026-12-12T15:00:00Z",
          },
        ],
      }),
      ReadSystemComponentLogs: (req) => ({
        content: req.previous
          ? "2026-12-12T14:59:00Z previous exit log"
          : "2026-12-12T16:00:00Z yumme-server listening on :8080\n",
        truncated: true,
      }),
    });

    expect(await screen.findByText("yumme-server")).toBeTruthy();
    expect(screen.getByText("控制面与 Web 控制台")).toBeTruthy();
    expect(screen.getByText("Traefik 入口与 ACME HTTPS 网关")).toBeTruthy();
    expect(screen.getByText("1 次")).toBeTruthy();

    const logButtons = screen.getAllByRole("button", { name: "查看日志" });
    await user.click(logButtons[0]!);
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText(/yumme-server listening on :8080/)).toBeTruthy();
    expect(within(dialog).getByText(/单次日志已达到 128 KiB 上限并截断/)).toBeTruthy();
    expect(calls.ReadSystemComponentLogs?.[0]).toMatchObject({
      namespace: "yumme-system",
      podName: "yumme-server-abc",
      container: "server",
      tailLines: 200,
      previous: false,
    });

    await user.click(within(dialog).getByRole("switch", { name: "查看上次退出容器日志" }));
    expect(await within(dialog).findByText(/previous exit log/)).toBeTruthy();
  });

  it("托管控制面关闭系统状态开关时隐藏侧栏入口且不调用观测接口", async () => {
    const calls = mountSystemPage({}, { systemStatusDisabled: true });
    expect(await screen.findByText(/已通过控制面启动参数关闭系统组件只读观测/)).toBeTruthy();
    expect(screen.queryByRole("link", { name: "系统状态" })).toBeNull();
    expect(calls.ListSystemComponents).toBeUndefined();
  });

  it("非全局管理员访问被拒绝", async () => {
    mountSystemPage({}, { admin: false });
    expect(await screen.findByText("此页面仅供全局管理员使用。")).toBeTruthy();
  });
});
