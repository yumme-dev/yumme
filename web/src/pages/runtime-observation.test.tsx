import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { router } from "../router";
import { platform } from "../lib/platform";
import { parseRuntimeLogLines } from "../lib/runtime";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { GetApplicationResponseSchema, GetWorkspaceResponseSchema, ListWorkspacesResponseSchema } from "../gen/platform/v1/resources_pb";
import {
  ListDeploymentsResponseSchema,
  ListRuntimePodsResponseSchema,
  GetRuntimeLogsResponseSchema,
  GetRuntimeMetricsResponseSchema,
  GetRuntimeStatusResponseSchema,
  RuntimePodSchema,
  type RuntimeMetricSample,
  type RuntimePod,
} from "../gen/platform/v1/deployment_pb";
import { buildTerminalUrl } from "../components/runtime-terminal";
import { axisBytesPerSec, buildIoSeries, formatBytesPerSec } from "../components/runtime-metrics";

// Terminal tests only assert selector rendering and URL assembly; stub xterm to avoid canvas in jsdom.
vi.mock("@xterm/xterm", () => ({
  Terminal: class {
    options: Record<string, unknown> = {};
    loadAddon() {}
    open() {}
    write() {}
    clear() {}
    dispose() {}
    onData() {
      return { dispose() {} };
    }
    onResize() {
      return { dispose() {} };
    }
  },
}));
vi.mock("@xterm/addon-fit", () => ({
  FitAddon: class {
    proposeDimensions() {
      return { cols: 104, rows: 28 };
    }
    fit() {}
    dispose() {}
  },
}));

const encoder = new TextEncoder();
type Message = Record<string, unknown>;
type Handler = (message: Message) => unknown;

class ResizeObserverStub {
  private callback: ResizeObserverCallback;
  constructor(callback: ResizeObserverCallback) {
    this.callback = callback;
  }
  observe(target: Element) {
    this.callback([{ target, contentRect: { width: 640, height: 240, x: 0, y: 0, top: 0, left: 0, right: 640, bottom: 240 } } as ResizeObserverEntry], this as unknown as ResizeObserver);
  }
  unobserve() {}
  disconnect() {}
}

function makePod(name: string, overrides: Partial<Message> = {}): RuntimePod {
  return create(RuntimePodSchema, {
    name,
    uid: `uid-${name}`,
    phase: "Running",
    ready: true,
    restartCount: 0,
    container: "app",
    releaseId: "rel-1",
    startedAt: "2026-11-10T10:00:00Z",
    ...overrides,
  });
}

function makeLogsResponse(overrides: Partial<Message> = {}) {
  return create(GetRuntimeLogsResponseSchema, {
    content: new Uint8Array(),
    truncated: false,
    podName: "",
    podUid: "",
    container: "",
    releaseId: "",
    pods: [],
    ...overrides,
  });
}

type SampleIoOverrides = {
  podUid?: string;
  networkRxBytesPerSec?: bigint;
  networkTxBytesPerSec?: bigint;
  diskReadBytesPerSec?: bigint;
  diskWriteBytesPerSec?: bigint;
};

function makeSample(
  id: string,
  collectedAt: string,
  cpuNanoCores: bigint,
  cpuWindowMillis: bigint,
  memoryBytes: bigint,
  overrides: SampleIoOverrides = {},
): RuntimeMetricSample {
  const { podUid = "pod-1", ...io } = overrides;
  return {
    id,
    workspaceId: "w1",
    applicationId: "a1",
    releaseId: "rel-1",
    generation: 1n,
    podUid,
    cpuNanoCores,
    cpuWindowMillis,
    memoryWorkingSetBytes: memoryBytes,
    collectedAt,
    ...io,
    $typeName: "platform.v1.RuntimeMetricSample",
  };
}

function mount(handlers: Record<string, Handler>) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const calls: Record<string, Message[]> = {};
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, message) => {
    const handler = handlers[method.name];
    (calls[method.name] ??= []).push(message as Message);
    if (!handler) throw new Error(`测试未处理方法 ${method.name}`);
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, handler(message as unknown as Message) as never) };
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(sessionOptions.queryKey, create(GetSessionResponseSchema, { csrfToken: "csrf", user: { id: "user-current", username: "current", status: "ACTIVE", instanceAdmin: false, authVersion: 1n } }));
  const instance = createRouter({ routeTree: router.options.routeTree, history: createMemoryHistory({ initialEntries: ["/w/w1/apps/a1/deployments"] }) });
  render(<QueryClientProvider client={client}><RouterProvider router={instance} /></QueryClientProvider>);
  return calls;
}

function baseHandlers(
  observedState: string,
  replicas: { desiredReplicas: number; readyReplicas: number } = { desiredReplicas: 0, readyReplicas: 0 },
): Record<string, Handler> {
  return {
    ListWorkspaces: () => create(ListWorkspacesResponseSchema, { workspaces: [] }),
    GetWorkspace: () => create(GetWorkspaceResponseSchema, { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }),
    GetApplication: () => create(GetApplicationResponseSchema, { application: { id: "a1", workspaceId: "w1", name: "应用", status: "ACTIVE", revision: 3n, capabilities: ["application:read", "deployment:read", "runtime:read", "logs:read"] } }),
    ListDeployments: () => create(ListDeploymentsResponseSchema, { deployments: [] }),
    GetRuntimeStatus: () => create(GetRuntimeStatusResponseSchema, { status: { workspaceId: "w1", applicationId: "a1", generation: 2n, desiredState: "RUN", observedState, servingReleaseId: "rel-1", observedGeneration: 2n, lastObservedAt: "2026-11-10T10:00:00Z", ...replicas } }),
  };
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe("parseRuntimeLogLines", () => {
  it("strips RFC3339 timestamps, handles lines without timestamps, and drops trailing newline", () => {
    const raw = [
      "2026-12-25T12:00:01.123456789Z server started",
      "2026-12-25T20:00:02+08:00 listening on :8080\r",
      "plain continuation line",
      "",
    ].join("\n");
    expect(parseRuntimeLogLines(encoder.encode(raw))).toEqual([
      { timestamp: "2026-12-25T12:00:01.123456789Z", text: "server started" },
      { timestamp: "2026-12-25T20:00:02+08:00", text: "listening on :8080" },
      { timestamp: "", text: "plain continuation line" },
    ]);
    expect(parseRuntimeLogLines(new Uint8Array())).toEqual([]);
  });
});

describe("应用运行日志与基础监控", () => {
  it("应用未部署时展示明确空态且不请求日志或指标", async () => {
    const calls = mount({ ...baseHandlers("NOT_DEPLOYED") });
    await screen.findByText(/应用当前状态为「尚未部署」，尚无运行中的实例/);
    expect(calls.GetRuntimeLogs).toBeUndefined();
    expect(calls.GetRuntimeMetrics).toBeUndefined();
  });

  it("已停止时隐藏实时日志卡片且不请求日志或指标", async () => {
    const calls = mount({ ...baseHandlers("STOPPED") });
    await screen.findByText(/应用当前已停止，无运行中的容器，启动后可实时查看容器日志与监控/);
    expect(screen.queryByRole("region", { name: "运行日志" })).toBeNull();
    expect(calls.GetRuntimeLogs).toBeUndefined();
    expect(calls.GetRuntimeMetrics).toBeUndefined();
  });

  it("渲染按需日志、支持时间戳切换、关键词高亮与截断提示", async () => {
    const user = userEvent.setup();
    const content = encoder.encode(
      "2026-12-25T12:00:01.500Z 启动 HTTP 服务\n2026-12-25T12:00:02.000Z 健康检查通过\n无时间戳补充行\n",
    );
    mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeLogs: () =>
        makeLogsResponse({
          content,
          truncated: true,
          podName: "api-pod-1",
          podUid: "uid-api-pod-1",
          container: "app",
          pods: [makePod("api-pod-1")],
        }),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });

    expect(await screen.findByText("启动 HTTP 服务")).toBeTruthy();
    expect(screen.getByText(/日志超过单次 256 KiB 上限，已截断尾部/)).toBeTruthy();
    expect(screen.getByText("已显示 3 行 · Pod: api-pod-1 · 容器: app")).toBeTruthy();

    // Timestamps are shown initially and can be toggled off.
    const logRegion = screen.getByRole("log", { name: "应用运行日志" });
    expect(logRegion.querySelectorAll("time").length).toBe(2);
    await user.click(screen.getByRole("button", { name: "时间戳" }));
    expect(logRegion.querySelectorAll("time").length).toBe(0);

    // Search filters visible lines and highlights matches with <mark>.
    await user.type(screen.getByRole("searchbox", { name: "查找已加载日志" }), "健康检查");
    expect(logRegion.textContent).toContain("健康检查通过");
    expect(logRegion.textContent).not.toContain("启动 HTTP 服务");
    expect(logRegion.querySelector("mark")?.textContent).toBe("健康检查");

    // Clear search button restores all lines.
    await user.click(screen.getByRole("button", { name: "清空日志搜索" }));
    expect(logRegion.textContent).toContain("启动 HTTP 服务");

    // Scroll to bottom falls back cleanly without throwing in jsdom.
    await user.click(screen.getByRole("button", { name: "滚动到日志底部" }));
  });

  it("支持按 Error/Warn 日志级别快速过滤，无匹配时提供扩大行数快捷按钮", async () => {
    const user = userEvent.setup();
    const content = encoder.encode(
      "2026-12-25T12:00:01Z INFO service started\n2026-12-25T12:00:02Z WARN retrying upstream\n2026-12-25T12:00:03Z ERROR request failed\n",
    );
    const calls = mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeLogs: (message) =>
        makeLogsResponse({
          content: message.tailLines === 500 ? encoder.encode("2026-12-25T12:00:04Z ERROR deeper hit\n") : content,
          podName: "api-pod-1",
          pods: [makePod("api-pod-1")],
        }),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });

    expect(await screen.findByText("INFO service started")).toBeTruthy();
    const levelGroup = screen.getByRole("group", { name: "日志级别过滤" });
    await user.click(within(levelGroup).getByRole("button", { name: "Error" }));
    const logRegion = screen.getByRole("log", { name: "应用运行日志" });
    expect(logRegion.textContent).toContain("ERROR request failed");
    expect(logRegion.textContent).not.toContain("INFO service started");
    expect(logRegion.textContent).not.toContain("WARN retrying upstream");

    await user.click(within(levelGroup).getByRole("button", { name: "Warn" }));
    expect(logRegion.textContent).toContain("WARN retrying upstream");
    expect(logRegion.textContent).not.toContain("ERROR request failed");

    await user.click(within(levelGroup).getByRole("button", { name: "全部" }));
    await user.type(screen.getByRole("searchbox", { name: "查找已加载日志" }), "deeper");
    await user.click(await screen.findByRole("button", { name: "扩大到 500 行" }));
    await waitFor(() => expect(calls.GetRuntimeLogs.some((m) => m.tailLines === 500)).toBe(true));
  });

  it("Pod 选择器展示实时 Pod 状态并切换 podName，支持行数与上次重启切换", async () => {
    const user = userEvent.setup();
    const pods = [
      makePod("api-pod-1"),
      makePod("api-pod-2", { ready: false, phase: "CrashLoopBackOff", restartCount: 3 }),
    ];
    const calls = mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 2, readyReplicas: 1 }),
      GetRuntimeLogs: (message) =>
        makeLogsResponse({
          content: encoder.encode(
            `2026-12-25T12:00:01Z log from ${message.podName || "api-pod-1"} tail=${message.tailLines} prev=${String(message.previous)}\n`,
          ),
          podName: String(message.podName || "api-pod-1"),
          container: "app",
          pods,
        }),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });

    expect(await screen.findByText("log from api-pod-1 tail=200 prev=false")).toBeTruthy();

    // Switch pod using shadcn Select.
    await user.click(screen.getByRole("combobox", { name: "选择 Pod" }));
    const podOption = await screen.findByRole("option", { name: /api-pod-2.*CrashLoopBackOff.*重启 3 次/ });
    await user.click(podOption);
    await waitFor(() =>
      expect(calls.GetRuntimeLogs.some((message) => message.podName === "api-pod-2")).toBe(true),
    );
    expect(await screen.findByText("log from api-pod-2 tail=200 prev=false")).toBeTruthy();

    // Switch tail lines.
    await user.click(screen.getByRole("combobox", { name: "日志行数" }));
    await user.click(await screen.findByRole("option", { name: "500 行" }));
    await waitFor(() =>
      expect(calls.GetRuntimeLogs.some((message) => message.podName === "api-pod-2" && message.tailLines === 500)).toBe(true),
    );

    // Toggle previous container logs.
    await user.click(screen.getByRole("button", { name: "上次重启" }));
    await waitFor(() =>
      expect(
        calls.GetRuntimeLogs.some(
          (message) => message.podName === "api-pod-2" && message.tailLines === 500 && message.previous === true,
        ),
      ).toBe(true),
    );
    expect(await screen.findByText("log from api-pod-2 tail=500 prev=true")).toBeTruthy();
  });

  it("日志读取失败显示可重试错误并成功恢复", async () => {
    const user = userEvent.setup();
    let failing = true;
    const calls = mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeLogs: () => {
        if (failing) throw new ConnectError("control plane unavailable", Code.Unavailable);
        return makeLogsResponse({
          content: encoder.encode("2026-12-25T12:00:01Z 恢复后的日志\n"),
          podName: "api-pod-1",
          pods: [makePod("api-pod-1")],
        });
      },
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("暂时无法连接控制面");
    expect(screen.getByRole("button", { name: "重新加载" })).toBeTruthy();
    failing = false;
    await user.click(screen.getByRole("button", { name: "重新加载" }));
    expect(await screen.findByText("恢复后的日志")).toBeTruthy();
    expect(calls.GetRuntimeLogs.length).toBeGreaterThan(1);
  });

  it("无运行中 Pod 或容器无输出时展示对应空态", async () => {
    const user = userEvent.setup();
    let hasPods = false;
    mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeLogs: () => makeLogsResponse({ pods: hasPods ? [makePod("api-pod-1")] : [] }),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });
    expect(await screen.findByText("当前部署暂无运行中的 Pod。")).toBeTruthy();
    hasPods = true;
    await user.click(screen.getByRole("button", { name: "刷新" }));
    expect(await screen.findByText("当前容器暂无日志输出。")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "上次重启" }));
    expect(await screen.findByText("当前容器尚无上次重启的日志记录。")).toBeTruthy();
  });

  it("多采样点渲染 CPU/内存图表，窗口切换重新请求对应 since", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const samples = [
      makeSample("s-1", "2026-11-10T09:00:10Z", 500_000_000n, 1000n, 512n * 1024n * 1024n),
      makeSample("s-2", "2026-11-10T09:00:40Z", 250_000_000n, 1000n, 600n * 1024n * 1024n),
      makeSample("s-3", "2026-11-10T09:01:10Z", 1_200_000_000n, 1000n, 700n * 1024n * 1024n),
    ];
    const calls = mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeLogs: () => makeLogsResponse(),
      GetRuntimeMetrics: (message) => {
        expect(message.until).toBe("");
        return create(GetRuntimeMetricsResponseSchema, { samples });
      },
    });
    await screen.findByText("基础监控");
    await vi.waitFor(() => expect(document.querySelector(".recharts-surface")).toBeTruthy());
    expect(screen.getByText("CPU")).toBeTruthy();
    expect(screen.getByText("内存")).toBeTruthy();
    const metricCalls = calls.GetRuntimeMetrics;
    await user.click(screen.getByRole("tab", { name: "6 小时" }));
    await vi.waitFor(() => expect(metricCalls.length).toBeGreaterThan(1));
    const since = Date.parse(String(metricCalls.at(-1)?.since));
    expect(since).toBeLessThanOrEqual(Date.now() - 350 * 60 * 1000);
  });

  it("单采样点降级为真实读数摘要而不绘制趋势图", async () => {
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeLogs: () => makeLogsResponse(),
      GetRuntimeMetrics: () =>
        create(GetRuntimeMetricsResponseSchema, {
          samples: [
            makeSample("s-1", "2026-11-10T09:00:10Z", 812_000_000n, 1000n, 128n * 1024n * 1024n, {
              networkRxBytesPerSec: 2048n,
              diskWriteBytesPerSec: 0n,
            }),
          ],
        }),
    });
    const summary = await screen.findByText(/窗口内只有 1 个采样点/);
    expect(summary.textContent).toContain("812 毫核");
    expect(summary.textContent).toContain("128 MiB");
    expect(summary.textContent).toContain("网络入站 2.0 KiB/s");
    expect(summary.textContent).toContain("磁盘写入 0 B/s");
    expect(summary.textContent).not.toContain("网络出站");
    expect(summary.textContent).not.toContain("磁盘读取");
    expect(document.querySelector(".recharts-surface")).toBeNull();
  });

  it("formatBytesPerSec 与 buildIoSeries 正确格式化速率、按秒聚合多 Pod 且不补零", () => {
    expect(formatBytesPerSec(0)).toBe("0 B/s");
    expect(formatBytesPerSec(512)).toBe("512 B/s");
    expect(formatBytesPerSec(1536)).toBe("1.5 KiB/s");
    expect(formatBytesPerSec(3 * 1024 * 1024)).toBe("3.0 MiB/s");
    expect(formatBytesPerSec(2.5 * 1024 * 1024 * 1024)).toBe("2.5 GiB/s");
    expect(axisBytesPerSec(0)).toBe("0B/s");
    expect(axisBytesPerSec(512)).toBe("512B/s");
    expect(axisBytesPerSec(585.9 * 1024)).toBe("586K/s");
    expect(axisBytesPerSec(1.2 * 1024 * 1024)).toBe("1.2M/s");
    expect(axisBytesPerSec(120 * 1024 * 1024)).toBe("120M/s");
    expect(axisBytesPerSec(2.1 * 1024 * 1024 * 1024)).toBe("2.1G/s");

    const mixed = buildIoSeries([
      makeSample("a-1", "2026-11-10T09:00:10.100Z", 100_000_000n, 1000n, 64n * 1024n * 1024n, {
        podUid: "pod-1",
        networkRxBytesPerSec: 1024n,
        networkTxBytesPerSec: 0n,
        diskReadBytesPerSec: 512n,
      }),
      makeSample("a-2", "2026-11-10T09:00:10.800Z", 100_000_000n, 1000n, 64n * 1024n * 1024n, {
        podUid: "pod-2",
        networkRxBytesPerSec: 2048n,
        // Missing tx and disk read on pod-2 must not drop pod-1's real measurement or fabricate disk write.
      }),
      makeSample("a-3", "2026-11-10T09:00:40Z", 100_000_000n, 1000n, 64n * 1024n * 1024n, {
        podUid: "pod-1",
      }),
    ]);

    expect(mixed.hasNetworkSamples).toBe(true);
    expect(mixed.hasDiskSamples).toBe(true);
    expect(mixed.points).toEqual([
      {
        time: Date.parse("2026-11-10T09:00:10Z"),
        networkRx: 3072,
        networkTx: 0,
        diskRead: 512,
        diskWrite: null,
      },
      {
        time: Date.parse("2026-11-10T09:00:40Z"),
        networkRx: null,
        networkTx: null,
        diskRead: null,
        diskWrite: null,
      },
    ]);

    const legacy = buildIoSeries([
      makeSample("l-1", "2026-11-10T09:00:10Z", 100_000_000n, 1000n, 64n * 1024n * 1024n),
      makeSample("l-2", "2026-11-10T09:00:40Z", 100_000_000n, 1000n, 64n * 1024n * 1024n),
    ]);
    expect(legacy.hasNetworkSamples).toBe(false);
    expect(legacy.hasDiskSamples).toBe(false);
  });

  it("2x2 四图渲染真实多 Pod 网络 IO 与磁盘 IO 速率与峰值", async () => {
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const samples = [
      makeSample("p1-1", "2026-11-10T09:00:10Z", 400_000_000n, 1000n, 256n * 1024n * 1024n, {
        podUid: "pod-1",
        networkRxBytesPerSec: 1024n,
        networkTxBytesPerSec: 2048n,
        diskReadBytesPerSec: 512n * 1024n,
        diskWriteBytesPerSec: 0n,
      }),
      makeSample("p2-1", "2026-11-10T09:00:10Z", 300_000_000n, 1000n, 256n * 1024n * 1024n, {
        podUid: "pod-2",
        networkRxBytesPerSec: 3072n,
        networkTxBytesPerSec: 1024n,
        diskReadBytesPerSec: 512n * 1024n,
        diskWriteBytesPerSec: 0n,
      }),
      makeSample("p1-2", "2026-11-10T09:00:40Z", 500_000_000n, 1000n, 300n * 1024n * 1024n, {
        podUid: "pod-1",
        networkRxBytesPerSec: 2048n,
        networkTxBytesPerSec: 4096n,
        diskReadBytesPerSec: 256n * 1024n,
        diskWriteBytesPerSec: 2n * 1024n * 1024n,
      }),
      makeSample("p2-2", "2026-11-10T09:00:40Z", 400_000_000n, 1000n, 300n * 1024n * 1024n, {
        podUid: "pod-2",
        networkRxBytesPerSec: 512n,
        networkTxBytesPerSec: 1024n,
        diskReadBytesPerSec: 256n * 1024n,
        diskWriteBytesPerSec: 1n * 1024n * 1024n,
      }),
    ];
    mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeLogs: () => makeLogsResponse(),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples }),
    });

    const section = await screen.findByRole("region", { name: "基础监控" });
    await vi.waitFor(() => expect(section.querySelectorAll(".recharts-surface").length).toBe(4));
    expect(within(section).getByText("CPU")).toBeTruthy();
    expect(within(section).getByText("内存")).toBeTruthy();
    expect(within(section).getByText("网络 IO")).toBeTruthy();
    expect(within(section).getByText("磁盘 IO")).toBeTruthy();
    expect(section.textContent).toContain("CPU、内存、网络 IO 与磁盘 IO 均来自 worker 真实采样");
    expect(section.textContent).toContain("当前 2 个 Pod 按秒对齐求和");
    // Latest RX = 2.5 KiB/s, peak RX = 4.0 KiB/s; latest TX = peak TX = 5.0 KiB/s.
    expect(section.textContent).toContain("2.5 KiB/s");
    expect(section.textContent).toContain("入站 RX · 峰值 4.0 KiB/s");
    expect(section.textContent).toContain("出站 TX · 峰值 5.0 KiB/s");
    // Latest read = 512.0 KiB/s, peak read = 1.0 MiB/s; latest write = peak write = 3.0 MiB/s.
    expect(section.textContent).toContain("读取 · 峰值 1.0 MiB/s");
    expect(section.textContent).toContain("写入 · 峰值 3.0 MiB/s");
    expect(within(section).queryByText("暂无网络 IO 采样，等待 worker 下一轮采集")).toBeNull();
    expect(within(section).queryByText("暂无磁盘 IO 采样，等待 worker 下一轮采集")).toBeNull();
  });

  it("历史采样缺少 IO 字段时仅渲染 CPU/内存并诚实提示无 IO 采样", async () => {
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const samples = [
      makeSample("legacy-1", "2026-11-10T09:00:10Z", 500_000_000n, 1000n, 512n * 1024n * 1024n),
      makeSample("legacy-2", "2026-11-10T09:00:40Z", 600_000_000n, 1000n, 540n * 1024n * 1024n),
    ];
    mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeLogs: () => makeLogsResponse(),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples }),
    });

    const section = await screen.findByRole("region", { name: "基础监控" });
    await vi.waitFor(() => expect(section.querySelectorAll(".recharts-surface").length).toBe(2));
    expect(within(section).getByText("暂无网络 IO 采样，等待 worker 下一轮采集")).toBeTruthy();
    expect(within(section).getByText("暂无磁盘 IO 采样，等待 worker 下一轮采集")).toBeTruthy();
    expect(section.textContent).not.toContain("0 B/s");
  });
});

describe("多副本状态与终端副本选择", () => {
  it("期望 3 副本全部就绪时展示副本 3 / 3", async () => {
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 3, readyReplicas: 3 }),
      GetRuntimeLogs: () => makeLogsResponse(),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });
    const badge = await screen.findByText("副本 3 / 3");
    expect(badge.parentElement?.className).toContain("text-success");
  });

  it("部分副本未就绪时副本徽标降级为警告色", async () => {
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 3, readyReplicas: 2 }),
      GetRuntimeLogs: () => makeLogsResponse(),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });
    const badge = await screen.findByText("副本 2 / 3");
    expect(badge.parentElement?.className).toContain("text-warning");
  });

  it("停止的应用展示副本 0 / 0", async () => {
    mount({
      ...baseHandlers("STOPPED"),
    });
    expect(await screen.findByText("副本 0 / 0")).toBeTruthy();
  });

  it("buildTerminalUrl 仅在指定 Pod 时追加 pod 查询参数", () => {
    const wsProtocol = window.location.protocol === "https:" ? "wss:" : "ws:";
    const baseUrl = (shell: string) =>
      `${wsProtocol}//${window.location.host}/ws/workspaces/w1/apps/a1/terminal?shell=${shell}&cols=120&rows=30`;
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 30)).toBe(baseUrl("sh"));
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 30, "")).toBe(baseUrl("sh"));
    expect(buildTerminalUrl("w1", "a1", "bash", 120, 30, "pod-9")).toBe(`${baseUrl("bash")}&pod=pod-9`);
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 30, "pod/with:special?chars")).toBe(
      `${baseUrl("sh")}&pod=${encodeURIComponent("pod/with:special?chars")}`,
    );
  });

  it("即使日志内容为空，也会将 response.pods 的真实 Pod 名称传入容器终端选择器", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 3, readyReplicas: 2 }),
      GetApplication: () =>
        create(GetApplicationResponseSchema, {
          application: {
            id: "a1",
            workspaceId: "w1",
            name: "应用",
            status: "ACTIVE",
            revision: 3n,
            capabilities: ["application:read", "deployment:read", "runtime:read", "runtime:write", "logs:read"],
          },
        }),
      GetRuntimeLogs: () =>
        makeLogsResponse({
          content: new Uint8Array(),
          pods: [makePod("api-live-pod-alpha"), makePod("api-live-pod-beta")],
        }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods: [] }),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });
    expect(await screen.findByText("副本 2 / 3")).toBeTruthy();
    await user.click(await screen.findByRole("tab", { name: /容器终端/ }));
    const podSelect = await screen.findByRole("combobox", { name: "目标副本" });
    await user.click(podSelect);
    const listbox = await screen.findByRole("listbox");
    expect(within(listbox).getByRole("option", { name: /api-live-pod-alpha/ })).toBeTruthy();
    expect(within(listbox).getByRole("option", { name: /api-live-pod-beta/ })).toBeTruthy();
  });

  it("无 logs:read 权限时仍可通过 ListRuntimePods 独立获取终端副本列表", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const calls = mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 2, readyReplicas: 2 }),
      GetApplication: () =>
        create(GetApplicationResponseSchema, {
          application: {
            id: "a1",
            workspaceId: "w1",
            name: "应用",
            status: "ACTIVE",
            revision: 3n,
            capabilities: ["application:read", "deployment:read", "runtime:read", "runtime:write"],
          },
        }),
      ListRuntimePods: () =>
        create(ListRuntimePodsResponseSchema, {
          pods: [makePod("svc-pod-0"), makePod("svc-pod-1")],
        }),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
    });
    await user.click(await screen.findByRole("tab", { name: /容器终端/ }));
    const podSelect = await screen.findByRole("combobox", { name: "目标副本" });
    await user.click(podSelect);
    const listbox = await screen.findByRole("listbox");
    expect(within(listbox).getByRole("option", { name: /svc-pod-0/ })).toBeTruthy();
    expect(within(listbox).getByRole("option", { name: /svc-pod-1/ })).toBeTruthy();
    expect(calls.GetRuntimeLogs).toBeUndefined();
    expect(calls.ListRuntimePods?.length).toBeGreaterThan(0);
  });
});
