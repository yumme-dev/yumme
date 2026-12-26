import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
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
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.1.0",
        currentCommit: "1a2b3c4d5e6f7089",
        latestVersion: "v0.1.0",
        releaseUrl: "",
        publishedAt: "",
        upgradeAvailable: false,
        checkDisabled: false,
        checkError: "",
        imagePrefix: "ghcr.io/yumme-dev",
        workerReady: true,
        workerReason: "",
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
    expect(calls.CheckPlatformUpgrade).toBeUndefined();
  });

  it("非全局管理员访问被拒绝", async () => {
    mountSystemPage(
      {
        CheckPlatformUpgrade: () => ({
          currentVersion: "v0.1.0",
          currentCommit: "",
          latestVersion: "v0.1.0",
          releaseUrl: "",
          publishedAt: "",
          upgradeAvailable: false,
          checkDisabled: false,
          checkError: "",
          imagePrefix: "ghcr.io/yumme-dev",
          workerReady: true,
          workerReason: "",
        }),
      },
      { admin: false },
    );
    expect(await screen.findByText("此页面仅供全局管理员使用。")).toBeTruthy();
  });

  it("未接入集群时规范化旧提示并提供前往集群管理直链", async () => {
    mountSystemPage({
      ListSystemComponents: () => ({ components: [], reason: "请先配置平台运行节点。" }),
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.3.0",
        currentCommit: "",
        latestVersion: "v0.3.0",
        releaseUrl: "",
        publishedAt: "",
        upgradeAvailable: false,
        checkDisabled: false,
        checkError: "",
        imagePrefix: "ghcr.io/yumme-dev",
        workerReady: false,
        workerReason: "请先配置平台运行节点。",
      }),
    });
    expect(await screen.findByText("请先接入集群并完成注册。")).toBeTruthy();
    expect(screen.queryByText(/平台运行节点/)).toBeNull();
    expect(screen.getByRole("button", { name: "接入检查" })).toBeTruthy();
    const links = screen.getAllByRole("link", { name: /前往集群管理/ });
    expect(links.length).toBeGreaterThanOrEqual(2);
    expect(links[0]!.getAttribute("href")).toBe("/platform/clusters");
  });
});

describe("全局管理 · 平台版本与一键自升级", () => {
  const upgradeInfo = {
    currentVersion: "v0.2.0",
    currentCommit: "1a2b3c4d5e6f7089",
    latestVersion: "v0.3.0",
    releaseUrl: "https://github.com/yumme-dev/yumme/releases/tag/v0.3.0",
    publishedAt: "2026-12-10T00:00:00Z",
    upgradeAvailable: true,
    checkDisabled: false,
    checkError: "",
    imagePrefix: "ghcr.io/yumme-dev",
    workerReady: true,
    workerReason: "",
  };
  const components = [
    {
      uid: "u1",
      namespace: "yumme-system",
      name: "yumme-server",
      podName: "yumme-server-abc",
      container: "server",
      image: "ghcr.io/yumme-dev/yumme-server:v0.2.0",
      phase: "Running",
      ready: true,
      restarts: 0,
      nodeName: "node-1",
      startedAt: "2026-12-12T15:00:00Z",
    },
  ];

  function mountWithUpgrade(extra: Record<string, Handler> = {}) {
    return mountSystemPage({
      ListSystemComponents: () => ({ observedAt: "2026-12-12T16:00:00Z", components }),
      CheckPlatformUpgrade: () => upgradeInfo,
      ...extra,
    });
  }

  it("版本横幅展示当前与最新版本，一键升级提交 v0.3.0 并刷新观测", async () => {
    const user = userEvent.setup();
    const calls = mountWithUpgrade({
      TriggerPlatformUpgrade: (req) => ({
        targetVersion: req.targetVersion,
        serverImage: "ghcr.io/yumme-dev/yumme-server:v0.3.0",
        workerImage: "ghcr.io/yumme-dev/yumme-worker:v0.3.0",
        migrateJobName: "yumme-migrate-v0-3-0",
        message: "",
      }),
    });

    expect(await screen.findByText("平台版本与升级")).toBeTruthy();
    expect(await screen.findByText("v0.2.0")).toBeTruthy();
    expect(screen.getByText("1a2b3c4")).toBeTruthy();
    expect(screen.getByText("有新版本可用：v0.3.0")).toBeTruthy();
    const link = screen.getByRole("link", { name: "查看发布说明" });
    expect(link.getAttribute("href")).toBe("https://github.com/yumme-dev/yumme/releases/tag/v0.3.0");
    expect(link.getAttribute("target")).toBe("_blank");
    expect(link.getAttribute("rel")).toBe("noreferrer");

    await user.click(screen.getByRole("button", { name: "一键升级" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("平台一键自升级")).toBeTruthy();
    expect(within(dialog).getByText("① 使用新镜像运行一次性数据库迁移 Job（失败则自动中止，现网服务零影响）")).toBeTruthy();
    expect(within(dialog).getByText("ghcr.io/yumme-dev")).toBeTruthy();

    // Target version is prefilled with the latest known release.
    const input = within(dialog).getByLabelText("目标版本") as HTMLInputElement;
    expect(input.value).toBe("v0.3.0");

    await user.click(within(dialog).getByRole("button", { name: "确认并开始升级" }));
    await waitFor(() => expect(calls.TriggerPlatformUpgrade).toHaveLength(1));
    expect(calls.TriggerPlatformUpgrade![0]).toMatchObject({ targetVersion: "v0.3.0" });

    // Dialog closes and both observation scopes are refetched.
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(calls.ListSystemComponents!.length).toBeGreaterThan(1));
    await waitFor(() => expect(calls.CheckPlatformUpgrade!.length).toBeGreaterThan(1));
    expect(await screen.findByText(/yumme-migrate-v0-3-0/)).toBeTruthy();
  });

  it("非法目标版本被拦截并提示格式要求，不触发升级接口", async () => {
    const user = userEvent.setup();
    const calls = mountWithUpgrade();

    await screen.findByText("平台版本与升级");
    await user.click(screen.getByRole("button", { name: "一键升级" }));
    const dialog = await screen.findByRole("dialog");
    const input = within(dialog).getByLabelText("目标版本") as HTMLInputElement;
    await user.clear(input);
    await user.type(input, "latest");

    expect((within(dialog).getByRole("button", { name: "确认并开始升级" }) as HTMLButtonElement).disabled).toBe(true);
    expect(within(dialog).getByText(/目标版本格式不正确/)).toBeTruthy();
    expect(calls.TriggerPlatformUpgrade).toBeUndefined();
  });
});
