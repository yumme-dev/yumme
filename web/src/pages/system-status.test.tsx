import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { router } from "../router";
import { platform } from "../lib/platform";
import { invalidateMethods } from "../lib/queries";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { formatCompactCpuMilli, formatCompactMemoryBytes, formatCompactRate } from "./system-status";

// Radix Select opens a focus-trapped portal that deadlocks jsdom 29's focus
// event adjustment (infinite focus ping-pong). Match cluster-machines.test.tsx
// with a plain non-portal stand-in; real popup behavior is covered by E2E.
vi.mock("../components/ui/select", async () => {
  const React = await import("react");
  type SelectState = { value?: string; onValueChange?: (next: string) => void };
  const SelectContext = React.createContext<SelectState>({});
  const Select = ({
    value,
    onValueChange,
    children,
  }: {
    value?: string;
    onValueChange?: (next: string) => void;
    children?: ReactNode;
  }) =>
    React.createElement(
      SelectContext.Provider,
      { value: { value, onValueChange } },
      React.createElement("div", { "data-slot": "select-mock" }, children),
    );
  const SelectTrigger = ({ children, ...rest }: { children?: ReactNode } & Record<string, unknown>) =>
    React.createElement("button", { type: "button", role: "combobox", ...rest }, children);
  const SelectValue = ({ placeholder }: { placeholder?: string }) => {
    const state = React.useContext(SelectContext);
    return React.createElement("span", null, state.value || placeholder || "");
  };
  const SelectContent = ({ children }: { children?: ReactNode }) =>
    React.createElement("div", { role: "listbox" }, children);
  const SelectItem = ({ value, children }: { value: string; children?: ReactNode }) => {
    const state = React.useContext(SelectContext);
    return React.createElement(
      "button",
      {
        type: "button",
        role: "option",
        "aria-selected": state.value === value,
        onClick: () => state.onValueChange?.(value),
      },
      children,
    );
  };
  return { Select, SelectTrigger, SelectValue, SelectContent, SelectItem };
});

type Message = Record<string, unknown>;
type Handler = (message: Message) => unknown;

function mountSystemPageWithClient(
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
  return { calls, client };
}

function mountSystemPage(
  handlers: Record<string, Handler>,
  opts: { admin?: boolean; systemStatusDisabled?: boolean } = {},
) {
  return mountSystemPageWithClient(handlers, opts).calls;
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
    expect(screen.getByText("重启 1 次")).toBeTruthy();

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

  it("按工作负载聚合多副本 HA、DaemonSet、Job 与老版本缺失降级并支持日志弹窗切换实例", async () => {
    const user = userEvent.setup();
    const calls = mountSystemPage({
      ListSystemComponents: () => ({
        observedAt: "2026-12-12T16:00:00Z",
        components: [
          // 2-replica HA Deployment across 2 nodes.
          {
            uid: "s1",
            namespace: "yumme-system",
            name: "yumme-server",
            podName: "yumme-server-aaa",
            container: "server",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.0",
            phase: "Running",
            ready: true,
            restarts: 0,
            nodeName: "vm-16-4-ubuntu",
            startedAt: "2026-12-12T15:00:00Z",
            workloadKind: "Deployment",
            workloadName: "yumme-server",
            readyReplicas: 2,
            desiredReplicas: 2,
            cpuUsageMilli: 40n,
            memoryWorkingSetBytes: 64n * 1024n * 1024n,
            networkRxBytesPerSec: 1024n,
            networkTxBytesPerSec: 512n,
            diskReadBytesPerSec: 2048n,
            diskWriteBytesPerSec: 0n,
            metricsCollectedAt: "2026-12-12T16:00:00Z",
          },
          {
            uid: "s2",
            namespace: "yumme-system",
            name: "yumme-server",
            podName: "yumme-server-bbb",
            container: "server",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.0",
            phase: "Running",
            ready: false,
            restarts: 2,
            nodeName: "vm-16-5-ubuntu",
            startedAt: "2026-12-12T15:10:00Z",
            workloadKind: "Deployment",
            workloadName: "yumme-server",
            readyReplicas: 2,
            desiredReplicas: 2,
            cpuUsageMilli: 60n,
            memoryWorkingSetBytes: 36n * 1024n * 1024n,
            networkRxBytesPerSec: 1024n,
            networkTxBytesPerSec: 512n,
            diskReadBytesPerSec: 2048n,
            diskWriteBytesPerSec: 0n,
            metricsCollectedAt: "2026-12-12T16:00:00Z",
          },
          // DaemonSet with missing disk IO (must render — instead of 0).
          {
            uid: "b1",
            namespace: "yumme-system",
            name: "yumme-buildkit",
            podName: "yumme-buildkit-node1",
            container: "buildkitd",
            image: "moby/buildkit:rootless",
            phase: "Running",
            ready: true,
            restarts: 0,
            nodeName: "vm-16-4-ubuntu",
            startedAt: "2026-12-12T15:00:00Z",
            workloadKind: "DaemonSet",
            workloadName: "yumme-buildkit",
            readyReplicas: 3,
            desiredReplicas: 3,
            cpuUsageMilli: 1200n,
            memoryWorkingSetBytes: 2n * 1024n * 1024n * 1024n,
          },
          // One-shot Job: no replica count, no load metrics.
          {
            uid: "j1",
            namespace: "yumme-system",
            name: "yumme-rustfs-init",
            podName: "yumme-rustfs-init-xyz",
            container: "init",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.0",
            phase: "Succeeded",
            ready: false,
            restarts: 0,
            nodeName: "vm-16-4-ubuntu",
            startedAt: "2026-12-12T14:50:00Z",
            workloadKind: "Job",
            workloadName: "yumme-rustfs-init",
          },
          // Legacy worker entry without fields 12..22.
          {
            uid: "t1",
            namespace: "kube-system",
            name: "traefik",
            podName: "traefik-legacy",
            container: "traefik",
            image: "rancher/mirrored-library-traefik:3.6.7",
            phase: "Running",
            ready: true,
            restarts: 0,
            nodeName: "vm-16-4-ubuntu",
            startedAt: "2026-12-12T14:50:00Z",
          },
        ],
      }),
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.4.0",
        currentCommit: "1a2b3c4d",
        latestVersion: "v0.4.0",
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
        content: `log from ${req.podName}\n`,
        truncated: false,
      }),
    });

    const table = await screen.findByRole("table", { name: "系统组件运行状态列表" });
    const rows = within(table).getAllByRole("row");
    // 1 header row + 4 grouped component rows (2 yumme-server pods collapsed into 1).
    expect(rows).toHaveLength(5);

    const serverRow = within(table).getByText("yumme-server").closest("tr")!;
    expect(within(serverRow).getByText("共 2 个实例")).toBeTruthy();
    expect(within(serverRow).getByText("2/2")).toBeTruthy();
    expect(within(serverRow).getByText("100m")).toBeTruthy();
    expect(within(serverRow).getByText("100 MiB")).toBeTruthy();
    expect(within(serverRow).getByText("↓2.0K ↑1.0K/s")).toBeTruthy();
    expect(within(serverRow).getByText("R 4.0K W 0B/s")).toBeTruthy();
    expect(within(serverRow).getByText("重启 2 次")).toBeTruthy();
    const multiNodeEl = within(serverRow).getByText("vm-16-4-ubuntu +1");
    expect(multiNodeEl.className).toContain("whitespace-nowrap");

    const buildkitRow = within(table).getByText("yumme-buildkit").closest("tr")!;
    expect(within(buildkitRow).getByText("3/3")).toBeTruthy();
    expect(within(buildkitRow).getByText("1.20 核")).toBeTruthy();
    expect(within(buildkitRow).getByText("2.00 GiB")).toBeTruthy();
    expect(within(buildkitRow).getAllByText("—").length).toBe(2);

    const jobRow = within(table).getByText("yumme-rustfs-init").closest("tr")!;
    expect(within(jobRow).getByText("已完成")).toBeTruthy();
    expect(within(jobRow).getAllByText("—").length).toBeGreaterThanOrEqual(5);

    const traefikRow = within(table).getByText("traefik").closest("tr")!;
    expect(within(traefikRow).getByText("kube-system")).toBeTruthy();
    expect(within(traefikRow).getByText("vm-16-4-ubuntu").className).toContain("whitespace-nowrap");
    expect(within(traefikRow).getAllByText("—").length).toBeGreaterThanOrEqual(5);

    // Multi-replica KPI annotation.
    expect(screen.getByText("共 4 个实例")).toBeTruthy();
    expect(screen.getByText("5 个 Pod")).toBeTruthy();

    // Open log dialog for yumme-server: defaults to abnormal pod yumme-server-bbb.
    await user.click(within(serverRow).getByRole("button", { name: "查看日志" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText(/log from yumme-server-bbb/)).toBeTruthy();

    // Switch replica via shadcn Select to yumme-server-aaa.
    await user.click(within(dialog).getByRole("combobox", { name: "选择实例" }));
    await user.click(await screen.findByRole("option", { name: /yumme-server-aaa/ }));
    expect(await within(dialog).findByText(/log from yumme-server-aaa/)).toBeTruthy();
    expect(calls.ReadSystemComponentLogs?.some((c) => c.podName === "yumme-server-aaa")).toBe(true);

    // Tail line selector has wide enough trigger class so "最近 1000 行" never truncates.
    expect(within(dialog).getByRole("combobox", { name: "拉取行数" }).className).toContain("w-36");
  });

  it("钳制 worker 未来时间偏移、截断长组件名并在紧凑卡展示「只读 · 零密钥」", async () => {
    const base = Date.parse("2026-12-30T13:04:00Z");
    vi.spyOn(Date, "now").mockReturnValue(base);
    const futureObservedAt = new Date(base + 3_000).toISOString();
    const user = userEvent.setup();

    mountSystemPage({
      ListSystemComponents: () => ({
        observedAt: futureObservedAt,
        components: [
          {
            uid: "boot-1",
            namespace: "yumme-system",
            name: "yumme-server-bootstrap",
            podName: "yumme-server-bootstrap-xyz",
            container: "bootstrap",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.0",
            phase: "Succeeded",
            ready: false,
            restarts: 0,
            nodeName: "vm-16-4-ubuntu",
            startedAt: new Date(base + 2_000).toISOString(),
            workloadKind: "Job",
            workloadName: "yumme-server-bootstrap",
          },
          {
            uid: "srv-1",
            namespace: "yumme-system",
            name: "yumme-server",
            podName: "yumme-server-1",
            container: "server",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.0",
            phase: "Running",
            ready: true,
            restarts: 0,
            nodeName: "vm-16-4-ubuntu",
            startedAt: new Date(base - 60_000).toISOString(),
            cpuUsageMilli: 25n,
            memoryWorkingSetBytes: 64n * 1024n * 1024n,
            metricsCollectedAt: "2026-12-30T13:03:00Z",
          },
        ],
      }),
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.4.0",
        currentCommit: "1a2b3c4d",
        latestVersion: "v0.4.0",
        releaseUrl: "",
        publishedAt: "",
        upgradeAvailable: false,
        checkDisabled: false,
        checkError: "",
        imagePrefix: "ghcr.io/yumme-dev",
        workerReady: true,
        workerReason: "",
      }),
    });

    const table = await screen.findByRole("table", { name: "系统组件运行状态列表" });
    expect(screen.getByText((_, node) => node?.tagName === "P" && node.textContent === "worker 刚刚上报")).toBeTruthy();
    expect(screen.queryByText(/秒后/)).toBeNull();
    expect(screen.getByText("只读 · 零密钥")).toBeTruthy();
    expect(screen.queryByText("只读 · 零密钥暴露")).toBeNull();

    const bootName = within(table).getByText("yumme-server-bootstrap");
    expect(bootName.className).toContain("truncate");
    expect(bootName.getAttribute("title")).toBe("yumme-server-bootstrap");

    // Hover CPU cell to verify tooltip formats local time rather than raw ISO string.
    const serverRow = within(table).getByText("yumme-server").closest("tr")!;
    await user.hover(within(serverRow).getByText("25m"));
    const tooltip = await screen.findByRole("tooltip");
    expect(tooltip.textContent).toContain("采样时间：");
    expect(tooltip.textContent).not.toContain("2026-12-30T13:03:00Z");
  });

  it("滚动更新 maxSurge 显示「部分就绪」，ready=0 失败实例显示「异常」", async () => {
    mountSystemPage({
      ListSystemComponents: () => ({
        observedAt: "2026-12-30T13:04:00Z",
        components: [
          // Rolling update maxSurge: desired=2, ready=2, plus 1 new not-yet-ready pod.
          {
            uid: "roll-1",
            namespace: "yumme-system",
            name: "yumme-server",
            podName: "yumme-server-old-1",
            container: "server",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.0",
            phase: "Running",
            ready: true,
            restarts: 0,
            nodeName: "node-1",
            startedAt: "2026-12-30T12:00:00Z",
            workloadKind: "Deployment",
            workloadName: "yumme-server",
            readyReplicas: 2,
            desiredReplicas: 2,
          },
          {
            uid: "roll-2",
            namespace: "yumme-system",
            name: "yumme-server",
            podName: "yumme-server-old-2",
            container: "server",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.0",
            phase: "Running",
            ready: true,
            restarts: 0,
            nodeName: "node-2",
            startedAt: "2026-12-30T12:00:00Z",
            workloadKind: "Deployment",
            workloadName: "yumme-server",
            readyReplicas: 2,
            desiredReplicas: 2,
          },
          {
            uid: "roll-3",
            namespace: "yumme-system",
            name: "yumme-server",
            podName: "yumme-server-new-1",
            container: "server",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.1",
            phase: "Running",
            ready: false,
            restarts: 0,
            nodeName: "node-1",
            startedAt: "2026-12-30T13:03:00Z",
            workloadKind: "Deployment",
            workloadName: "yumme-server",
            readyReplicas: 2,
            desiredReplicas: 2,
          },
          // Failed workload: ready=0 and failing pod.
          {
            uid: "fail-1",
            namespace: "yumme-system",
            name: "yumme-worker",
            podName: "yumme-worker-bad-1",
            container: "worker",
            image: "ghcr.io/yumme-dev/yumme-worker:v0.4.0",
            phase: "Failed",
            ready: false,
            restarts: 3,
            nodeName: "node-1",
            startedAt: "2026-12-30T12:50:00Z",
            workloadKind: "Deployment",
            workloadName: "yumme-worker",
            readyReplicas: 0,
            desiredReplicas: 1,
          },
        ],
      }),
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.4.0",
        currentCommit: "1a2b3c4d",
        latestVersion: "v0.4.0",
        releaseUrl: "",
        publishedAt: "",
        upgradeAvailable: false,
        checkDisabled: false,
        checkError: "",
        imagePrefix: "ghcr.io/yumme-dev",
        workerReady: true,
        workerReason: "",
      }),
    });

    const table = await screen.findByRole("table", { name: "系统组件运行状态列表" });
    const serverRow = within(table).getByText("yumme-server").closest("tr")!;
    const surgeBadge = within(serverRow).getByText("部分就绪").parentElement!;
    expect(surgeBadge.className).toContain("text-warning");

    const workerRow = within(table).getByText("yumme-worker").closest("tr")!;
    const failBadge = within(workerRow).getByText("异常").parentElement!;
    expect(failBadge.className).toContain("text-destructive");
  });

  it("滚动更新 Pending/Init:CrashLoopBackOff 精确分级且 4 方向 IO 独立统计覆盖率", async () => {
    mountSystemPage({
      ListSystemComponents: () => ({
        observedAt: "2026-12-30T13:04:00Z",
        components: [
          // 2/2 + Pending surge pod => 部分就绪 (warning), not 就绪.
          {
            uid: "p1", namespace: "yumme-system", name: "app-pending", podName: "app-pending-1",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "app-pending", readyReplicas: 2, desiredReplicas: 2,
          },
          {
            uid: "p2", namespace: "yumme-system", name: "app-pending", podName: "app-pending-2",
            container: "c", image: "img:1", phase: "Pending", ready: false, restarts: 0,
            workloadKind: "Deployment", workloadName: "app-pending", readyReplicas: 2, desiredReplicas: 2,
          },
          // 2/2 + Init:CrashLoopBackOff => 部分就绪 (warning).
          {
            uid: "i1", namespace: "yumme-system", name: "app-init-partial", podName: "app-init-partial-1",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "app-init-partial", readyReplicas: 2, desiredReplicas: 2,
          },
          {
            uid: "i2", namespace: "yumme-system", name: "app-init-partial", podName: "app-init-partial-2",
            container: "c", image: "img:1", phase: "Init:CrashLoopBackOff", ready: false, restarts: 2,
            workloadKind: "Deployment", workloadName: "app-init-partial", readyReplicas: 2, desiredReplicas: 2,
          },
          // 0/1 + Init:CrashLoopBackOff => 异常 (danger), not 启动中.
          {
            uid: "f1", namespace: "yumme-system", name: "app-init-fail", podName: "app-init-fail-1",
            container: "c", image: "img:1", phase: "Init:CrashLoopBackOff", ready: false, restarts: 4,
            workloadKind: "Deployment", workloadName: "app-init-fail", readyReplicas: 0, desiredReplicas: 1,
          },
          // 3/2 all ready => 就绪 (success), plus complementary missing IO & single-side real zero.
          {
            uid: "s1", namespace: "yumme-system", name: "app-surge-ok", podName: "app-surge-ok-1",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "app-surge-ok", readyReplicas: 3, desiredReplicas: 2,
            diskReadBytesPerSec: 0n,
          },
          {
            uid: "s2", namespace: "yumme-system", name: "app-surge-ok", podName: "app-surge-ok-2",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "app-surge-ok", readyReplicas: 3, desiredReplicas: 2,
            diskWriteBytesPerSec: 100n,
          },
        ],
      }),
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.4.0", currentCommit: "1a2b3c4d", latestVersion: "v0.4.0",
        releaseUrl: "", publishedAt: "", upgradeAvailable: false, checkDisabled: false,
        checkError: "", imagePrefix: "ghcr.io/yumme-dev", workerReady: true, workerReason: "",
      }),
    });

    const table = await screen.findByRole("table", { name: "系统组件运行状态列表" });

    const pendingRow = within(table).getByText("app-pending").closest("tr")!;
    expect(within(pendingRow).getByText("部分就绪").parentElement!.className).toContain("text-warning");

    const initPartialRow = within(table).getByText("app-init-partial").closest("tr")!;
    expect(within(initPartialRow).getByText("部分就绪").parentElement!.className).toContain("text-warning");

    const initFailRow = within(table).getByText("app-init-fail").closest("tr")!;
    expect(within(initFailRow).getByText("异常").parentElement!.className).toContain("text-destructive");

    const surgeOkRow = within(table).getByText("app-surge-ok").closest("tr")!;
    expect(within(surgeOkRow).getByText("就绪").parentElement!.className).toContain("text-success");
    // Complementary missing IO must report independent 1/2 read and 1/2 write coverage (not 2/2).
    expect(within(surgeOkRow).getByText("读 1/2 · 写 1/2")).toBeTruthy();
    expect(within(surgeOkRow).getByText("R 0B W 100B/s")).toBeTruthy();

    // Only app-surge-ok counts toward the top ready KPI (1 / 4).
    expect(screen.getByText("1 / 4")).toBeTruthy();
  });

  it("冷启动 Init:ContainerCreating / Init:PodInitializing / PodInitializing 显示「启动中」，Init 错误显示「异常」，日志下拉保持一致", async () => {
    const user = userEvent.setup();
    mountSystemPage({
      ListSystemComponents: () => ({
        observedAt: "2026-12-30T13:04:00Z",
        components: [
          {
            uid: "c1", namespace: "yumme-system", name: "cold-init-cc", podName: "cold-init-cc-1",
            container: "c", image: "img:1", phase: "Init:ContainerCreating", ready: false, restarts: 0,
            workloadKind: "Deployment", workloadName: "cold-init-cc", readyReplicas: 0, desiredReplicas: 1,
          },
          {
            uid: "c2", namespace: "yumme-system", name: "cold-init-pi", podName: "cold-init-pi-1",
            container: "c", image: "img:1", phase: "Init:PodInitializing", ready: false, restarts: 0,
            workloadKind: "Deployment", workloadName: "cold-init-pi", readyReplicas: 0, desiredReplicas: 1,
          },
          {
            uid: "c3", namespace: "yumme-system", name: "cold-pi", podName: "cold-pi-1",
            container: "c", image: "img:1", phase: "PodInitializing", ready: false, restarts: 0,
            workloadKind: "Deployment", workloadName: "cold-pi", readyReplicas: 0, desiredReplicas: 1,
          },
          {
            uid: "c4", namespace: "yumme-system", name: "bad-pull", podName: "bad-pull-1",
            container: "c", image: "img:1", phase: "Init:ImagePullBackOff", ready: false, restarts: 1,
            workloadKind: "Deployment", workloadName: "bad-pull", readyReplicas: 0, desiredReplicas: 1,
          },
          // Multi-replica with 2/2 ready + 1 Init:ContainerCreating => 部分就绪, log dialog shows 启动中 & 异常.
          {
            uid: "m1", namespace: "yumme-system", name: "rolling-init", podName: "rolling-init-1",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "rolling-init", readyReplicas: 2, desiredReplicas: 2,
          },
          {
            uid: "m2", namespace: "yumme-system", name: "rolling-init", podName: "rolling-init-2",
            container: "c", image: "img:1", phase: "Init:ContainerCreating", ready: false, restarts: 0,
            workloadKind: "Deployment", workloadName: "rolling-init", readyReplicas: 2, desiredReplicas: 2,
          },
          {
            uid: "m3", namespace: "yumme-system", name: "rolling-init", podName: "rolling-init-3",
            container: "c", image: "img:1", phase: "Init:CrashLoopBackOff", ready: false, restarts: 3,
            workloadKind: "Deployment", workloadName: "rolling-init", readyReplicas: 2, desiredReplicas: 2,
          },
        ],
      }),
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.4.0", currentCommit: "1a2b3c4d", latestVersion: "v0.4.0",
        releaseUrl: "", publishedAt: "", upgradeAvailable: false, checkDisabled: false,
        checkError: "", imagePrefix: "ghcr.io/yumme-dev", workerReady: true, workerReason: "",
      }),
      ReadSystemComponentLogs: () => ({ content: "ok\n", truncated: false }),
    });

    const table = await screen.findByRole("table", { name: "系统组件运行状态列表" });
    for (const name of ["cold-init-cc", "cold-init-pi", "cold-pi"]) {
      const row = within(table).getByText(name).closest("tr")!;
      expect(within(row).getByText("启动中").parentElement!.className, name).toContain("text-warning");
    }
    const pullRow = within(table).getByText("bad-pull").closest("tr")!;
    expect(within(pullRow).getByText("异常").parentElement!.className).toContain("text-destructive");

    const rollRow = within(table).getByText("rolling-init").closest("tr")!;
    expect(within(rollRow).getByText("部分就绪").parentElement!.className).toContain("text-warning");

    // Verify log dialog instance selector uses the same Init status classification.
    await user.click(within(rollRow).getByRole("button", { name: "查看日志" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("combobox", { name: "选择实例" }));
    expect(await screen.findByRole("option", { name: /rolling-init-2.*启动中/ })).toBeTruthy();
    expect(await screen.findByRole("option", { name: /rolling-init-3.*Init:CrashLoopBackOff/ })).toBeTruthy();
  });

  it("隔离空 workloadName 孤儿 Pod 与 UID 失配 DS/STS，且截断空页不显示「未发现平台系统组件」", async () => {
    const user = userEvent.setup();
    mountSystemPage({
      ListSystemComponents: () => ({
        observedAt: "2026-12-30T13:04:00Z",
        components: [
          // Healthy Deployment foo + orphan RS pod with label app=foo (empty workloadName).
          {
            uid: "foo-ok", namespace: "yumme-system", name: "foo", podName: "foo-1",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "foo", readyReplicas: 1, desiredReplicas: 1,
            cpuUsageMilli: 10n,
          },
          {
            uid: "foo-orphan", namespace: "yumme-system", name: "foo", podName: "foo-canary-orphan-1",
            container: "c", image: "img:2", phase: "Running", ready: false, restarts: 0,
            workloadKind: "Deployment", workloadName: "",
            cpuUsageMilli: 99n,
          },
          // Verified DS + UID-mismatched old DS (same workloadName, no replica counts).
          {
            uid: "ds-new", namespace: "yumme-system", name: "yumme-buildkit", podName: "bk-new-1",
            container: "bk", image: "bk:2", phase: "Running", ready: true, restarts: 0,
            workloadKind: "DaemonSet", workloadName: "yumme-buildkit", readyReplicas: 2, desiredReplicas: 2,
          },
          {
            uid: "ds-old", namespace: "yumme-system", name: "yumme-buildkit", podName: "bk-old-1",
            container: "bk", image: "bk:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "DaemonSet", workloadName: "yumme-buildkit",
          },
          // Standalone ContainerCreating + 3/2 with 3 real ready pods + complementary network IO.
          {
            uid: "cc-1", namespace: "yumme-system", name: "init-cc", podName: "init-cc-1",
            container: "c", image: "img:1", phase: "ContainerCreating", ready: false, restarts: 0,
            workloadKind: "Deployment", workloadName: "init-cc", readyReplicas: 0, desiredReplicas: 1,
          },
          {
            uid: "s-1", namespace: "yumme-system", name: "net-comp", podName: "net-comp-1",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "net-comp", readyReplicas: 3, desiredReplicas: 2,
            networkRxBytesPerSec: 0n,
          },
          {
            uid: "s-2", namespace: "yumme-system", name: "net-comp", podName: "net-comp-2",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "net-comp", readyReplicas: 3, desiredReplicas: 2,
            networkTxBytesPerSec: 512n,
          },
          {
            uid: "s-3", namespace: "yumme-system", name: "net-comp", podName: "net-comp-3",
            container: "c", image: "img:1", phase: "Running", ready: true, restarts: 0,
            workloadKind: "Deployment", workloadName: "net-comp", readyReplicas: 3, desiredReplicas: 2,
          },
        ],
      }),
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.4.0", currentCommit: "1a2b3c4d", latestVersion: "v0.4.0",
        releaseUrl: "", publishedAt: "", upgradeAvailable: false, checkDisabled: false,
        checkError: "", imagePrefix: "ghcr.io/yumme-dev", workerReady: true, workerReason: "",
      }),
    });

    const table = await screen.findByRole("table", { name: "系统组件运行状态列表" });
    // 1 header + 6 distinct rows (foo, foo-orphan, bk-new, bk-old, init-cc, net-comp).
    expect(within(table).getAllByRole("row")).toHaveLength(7);

    const fooRows = within(table).getAllByText("foo").map((el) => el.closest("tr")!);
    expect(fooRows).toHaveLength(2);
    expect(within(fooRows[0]!).getByText("1/1")).toBeTruthy();
    expect(within(fooRows[0]!).getByText("10m")).toBeTruthy();
    expect(within(fooRows[1]!).getByText("99m")).toBeTruthy();
    expect(within(fooRows[1]!).queryByText("1/1")).toBeNull();

    const bkRows = within(table).getAllByText("yumme-buildkit").map((el) => el.closest("tr")!);
    expect(bkRows).toHaveLength(2);
    expect(within(bkRows[0]!).getByText("2/2")).toBeTruthy();
    expect(within(bkRows[1]!).queryByText("2/2")).toBeNull();

    const ccRow = within(table).getByText("init-cc").closest("tr")!;
    expect(within(ccRow).getByText("启动中").parentElement!.className).toContain("text-warning");

    const netRow = within(table).getByText("net-comp").closest("tr")!;
    expect(within(netRow).getByText("就绪").parentElement!.className).toContain("text-success");
    expect(within(netRow).getByText("RX 1/3 · TX 1/3")).toBeTruthy();
    expect(within(netRow).getByText("↓0B ↑512B/s")).toBeTruthy();
    await user.hover(within(netRow).getByText("↓0B ↑512B/s"));
    const tip = await screen.findByRole("tooltip");
    expect(tip.textContent).toContain("RX 1/3 · TX 1/3");

    // Truncated empty page must render truncation warning instead of "未发现平台系统组件".
    cleanup();
    mountSystemPage({
      ListSystemComponents: () => ({ observedAt: "2026-12-30T13:04:00Z", components: [], truncated: true }),
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.4.0", currentCommit: "1a2b3c4d", latestVersion: "v0.4.0",
        releaseUrl: "", publishedAt: "", upgradeAvailable: false, checkDisabled: false,
        checkError: "", imagePrefix: "ghcr.io/yumme-dev", workerReady: true, workerReason: "",
      }),
    });
    expect(await screen.findByText(/系统组件 Pod 列表已被截断/)).toBeTruthy();
    expect(screen.queryByText("未发现平台系统组件")).toBeNull();
  });

  it("跨刷新按 Pod 身份锚定日志目标：移组保留、反向降级保留、删除与换 UID 关闭且不自动重开", async () => {
    const user = userEvent.setup();
    const podA = (overrides: Record<string, unknown> = {}) => ({
      uid: "uid-a-1",
      namespace: "yumme-system",
      name: "yumme-buildkit",
      podName: "bk-pod-a",
      container: "bk",
      image: "bk:1",
      phase: "Running",
      ready: true,
      restarts: 0,
      nodeName: "node-1",
      startedAt: "2026-12-30T12:00:00Z",
      workloadKind: "DaemonSet",
      workloadName: "yumme-buildkit",
      ...overrides,
    });
    const podB = (overrides: Record<string, unknown> = {}) => ({
      uid: "uid-b-1",
      namespace: "yumme-system",
      name: "yumme-buildkit",
      podName: "bk-pod-b",
      container: "bk",
      image: "bk:2",
      phase: "Running",
      ready: true,
      restarts: 0,
      nodeName: "node-2",
      startedAt: "2026-12-30T12:05:00Z",
      workloadKind: "DaemonSet",
      workloadName: "yumme-buildkit",
      ...overrides,
    });
    // Also verify mixed verified/unverified StatefulSet splits into 2 rows and
    // a named workload whose pods all lack replica counts stays merged into 1 row.
    const extraWorkloads = [
      {
        uid: "sts-new",
        namespace: "yumme-system",
        name: "yumme-postgres",
        podName: "pg-new-0",
        container: "postgres",
        image: "postgres:17",
        phase: "Running",
        ready: true,
        restarts: 0,
        workloadKind: "StatefulSet",
        workloadName: "yumme-postgres",
        readyReplicas: 1,
        desiredReplicas: 1,
      },
      {
        uid: "sts-old",
        namespace: "yumme-system",
        name: "yumme-postgres",
        podName: "pg-old-0",
        container: "postgres",
        image: "postgres:16",
        phase: "Running",
        ready: true,
        restarts: 0,
        workloadKind: "StatefulSet",
        workloadName: "yumme-postgres",
      },
      {
        uid: "legacy-1",
        namespace: "yumme-system",
        name: "yumme-redis",
        podName: "redis-a",
        container: "redis",
        image: "redis:7",
        phase: "Running",
        ready: true,
        restarts: 0,
        workloadKind: "StatefulSet",
        workloadName: "yumme-redis",
      },
      {
        uid: "legacy-2",
        namespace: "yumme-system",
        name: "yumme-redis",
        podName: "redis-b",
        container: "redis",
        image: "redis:7",
        phase: "Running",
        ready: true,
        restarts: 0,
        workloadKind: "StatefulSet",
        workloadName: "yumme-redis",
      },
    ];

    let snapshot = [podA(), podB(), ...extraWorkloads];
    let listCalls = 0;
    const { calls, client } = mountSystemPageWithClient({
      ListSystemComponents: () => {
        listCalls += 1;
        return { observedAt: "2026-12-30T13:04:00Z", components: snapshot };
      },
      CheckPlatformUpgrade: () => ({
        currentVersion: "v0.4.0", currentCommit: "1a2b3c4d", latestVersion: "v0.4.0",
        releaseUrl: "", publishedAt: "", upgradeAvailable: false, checkDisabled: false,
        checkError: "", imagePrefix: "ghcr.io/yumme-dev", workerReady: true, workerReason: "",
      }),
      ReadSystemComponentLogs: (req) => ({ content: `logs:${String(req.podName)}`, truncated: false }),
    });

    const table = await screen.findByRole("table", { name: "系统组件运行状态列表" });
    // Mixed verified/unverified STS splits into 2 rows; named all-unverified STS merges into 1 row.
    const pgRows = within(table).getAllByText("yumme-postgres").map((el) => el.closest("tr")!);
    expect(pgRows).toHaveLength(2);
    expect(within(pgRows[0]!).getByText("1/1")).toBeTruthy();
    expect(within(pgRows[1]!).queryByText("1/1")).toBeNull();
    expect(within(table).getAllByText("yumme-redis")).toHaveLength(1);
    const bkRowsInitial = within(table).getAllByText("yumme-buildkit").map((el) => el.closest("tr")!);
    expect(bkRowsInitial).toHaveLength(1);

    // 1. Open dialog on all-null replica group and explicitly switch to Pod A.
    await user.click(within(bkRowsInitial[0]!).getByRole("button", { name: "查看日志" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText("logs:bk-pod-b")).toBeTruthy();
    await user.click(within(dialog).getByRole("combobox", { name: "选择实例" }));
    await user.click(await screen.findByRole("option", { name: /bk-pod-a/ }));
    expect(await within(dialog).findByText("logs:bk-pod-a")).toBeTruthy();

    const refreshComponents = async () => {
      const before = listCalls;
      await invalidateMethods(client, ["ListSystemComponents"]);
      await waitFor(() => expect(listCalls).toBeGreaterThan(before));
    };

    // 2. Mixed replica snapshot: B stays in baseKey, A moves to :unverified.
    // Dialog must stay open and remain anchored on A without requesting B.
    const logsBeforeMove = calls.ReadSystemComponentLogs?.length ?? 0;
    snapshot = [podA(), podB({ readyReplicas: 1, desiredReplicas: 1 }), ...extraWorkloads];
    await refreshComponents();
    await waitFor(() => expect(within(table).getAllByText("yumme-buildkit")).toHaveLength(2));
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(within(screen.getByRole("dialog")).getByText("yumme-system / bk-pod-a (bk)")).toBeTruthy();
    expect(within(screen.getByRole("dialog")).getByText("logs:bk-pod-a")).toBeTruthy();
    const afterMoveLogs = (calls.ReadSystemComponentLogs ?? []).slice(logsBeforeMove);
    expect(afterMoveLogs.every((req) => req.podName === "bk-pod-a")).toBe(true);

    // 3. Reverse downgrade: replicas missing again, :unverified disappears, A & B return to baseKey.
    const logsBeforeReverse = calls.ReadSystemComponentLogs?.length ?? 0;
    snapshot = [podA(), podB(), ...extraWorkloads];
    await refreshComponents();
    await waitFor(() => expect(within(table).getAllByText("yumme-buildkit")).toHaveLength(1));
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(within(screen.getByRole("dialog")).getByText("yumme-system / bk-pod-a (bk)")).toBeTruthy();
    expect(within(screen.getByRole("dialog")).getByText("logs:bk-pod-a")).toBeTruthy();
    const afterReverseLogs = (calls.ReadSystemComponentLogs ?? []).slice(logsBeforeReverse);
    expect(afterReverseLogs.every((req) => req.podName === "bk-pod-a")).toBe(true);

    // 4. Target A deleted: dialog closes immediately, zero log requests for B, and stays closed when A returns.
    const logsBeforeDelete = calls.ReadSystemComponentLogs?.length ?? 0;
    snapshot = [podB({ readyReplicas: 1, desiredReplicas: 1 }), ...extraWorkloads];
    await refreshComponents();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect((calls.ReadSystemComponentLogs ?? []).slice(logsBeforeDelete)).toHaveLength(0);
    snapshot = [podA(), podB(), ...extraWorkloads];
    await refreshComponents();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect((calls.ReadSystemComponentLogs ?? []).slice(logsBeforeDelete)).toHaveLength(0);

    // 5. Re-open on A, then replace A with same namespace/podName and different UID:
    // dialog closes with zero requests for the new UID or B, and stays closed on subsequent polls.
    const bkRowsAgain = within(table).getAllByText("yumme-buildkit").map((el) => el.closest("tr")!);
    await user.click(within(bkRowsAgain[0]!).getByRole("button", { name: "查看日志" }));
    const dialog2 = await screen.findByRole("dialog");
    await user.click(within(dialog2).getByRole("combobox", { name: "选择实例" }));
    await user.click(await screen.findByRole("option", { name: /bk-pod-a/ }));
    expect(await within(dialog2).findByText("logs:bk-pod-a")).toBeTruthy();

    const logsBeforeReplace = calls.ReadSystemComponentLogs?.length ?? 0;
    snapshot = [podA({ uid: "uid-a-2" }), podB(), ...extraWorkloads];
    await refreshComponents();
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect((calls.ReadSystemComponentLogs ?? []).slice(logsBeforeReplace)).toHaveLength(0);
    snapshot = [podA({ uid: "uid-a-2" }), podB(), ...extraWorkloads];
    await refreshComponents();
    expect(screen.queryByRole("dialog")).toBeNull();
    expect((calls.ReadSystemComponentLogs ?? []).slice(logsBeforeReplace)).toHaveLength(0);
  });

  it("紧凑数值格式化函数正确处理缺失值、真实零与单位进位", () => {
    expect(formatCompactCpuMilli(undefined)).toBe("—");
    expect(formatCompactCpuMilli(0n)).toBe("0m");
    expect(formatCompactCpuMilli(450n)).toBe("450m");
    expect(formatCompactCpuMilli(1250n)).toBe("1.25 核");

    expect(formatCompactMemoryBytes(undefined)).toBe("—");
    expect(formatCompactMemoryBytes(512n)).toBe("512 B");
    expect(formatCompactMemoryBytes(2048n)).toBe("2 KiB");
    expect(formatCompactMemoryBytes(68n * 1024n * 1024n)).toBe("68.0 MiB");
    expect(formatCompactMemoryBytes(256n * 1024n * 1024n)).toBe("256 MiB");
    expect(formatCompactMemoryBytes(1536n * 1024n * 1024n)).toBe("1.50 GiB");

    expect(formatCompactRate(undefined)).toBe("—");
    expect(formatCompactRate(0n)).toBe("0B");
    expect(formatCompactRate(12n * 1024n)).toBe("12.0K");
    expect(formatCompactRate(120n * 1024n)).toBe("120K");
    expect(formatCompactRate(5n * 1024n * 1024n)).toBe("5.0M");
    expect(formatCompactRate(2n * 1024n * 1024n * 1024n)).toBe("2.0G");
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
