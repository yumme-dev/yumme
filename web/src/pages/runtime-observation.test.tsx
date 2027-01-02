import { create } from "@bufbuild/protobuf";
import { Code, ConnectError } from "@connectrpc/connect";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { router } from "../router";
import { platform } from "../lib/platform";
import { invalidateMethods } from "../lib/queries";
import {
  buildMultiPodMetricSeries,
  buildPodColorMap,
  filterRuntimePods,
  parseRuntimeLogLines,
  podSeriesKey,
} from "../lib/runtime";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import {
  ApplicationDeploymentSchema,
  GetApplicationResponseSchema,
  GetWorkspaceResponseSchema,
  ListApplicationDeploymentsResponseSchema,
  ListApplicationEnvironmentsResponseSchema,
  ListWorkspacesResponseSchema,
} from "../gen/platform/v1/resources_pb";
import {
  ListDeploymentsResponseSchema,
  ListRuntimePodEventsResponseSchema,
  ListRuntimePodsResponseSchema,
  GetRuntimeLogsResponseSchema,
  GetRuntimeMetricsResponseSchema,
  GetRuntimeStatusResponseSchema,
  RestartRuntimePodResponseSchema,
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

class MockWebSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;
  static instances: MockWebSocket[] = [];
  url: string;
  binaryType = "blob";
  readyState = MockWebSocket.CONNECTING;
  sent: string[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: unknown }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: (() => void) | null = null;
  constructor(url: string | URL) {
    this.url = String(url);
    MockWebSocket.instances.push(this);
  }
  send(data: string) {
    this.sent.push(data);
  }
  close() {
    if (this.readyState === MockWebSocket.CLOSED) return;
    this.readyState = MockWebSocket.CLOSED;
    this.onclose?.();
  }
  serverOpen() {
    this.readyState = MockWebSocket.OPEN;
    this.onopen?.();
  }
  serverFrame(frame: unknown) {
    this.onmessage?.({ data: frame });
  }
}

const encoder = new TextEncoder();
type Message = Record<string, unknown>;
type Handler = (message: Message) => unknown;

class ResizeObserverStub {
  private callback: ResizeObserverCallback;
  constructor(callback: ResizeObserverCallback) {
    this.callback = callback;
  }
  observe(target: Element) {
    this.callback(
      [{ target, contentRect: { width: 640, height: 240, x: 0, y: 0, top: 0, left: 0, right: 640, bottom: 240 } } as ResizeObserverEntry],
      this as unknown as ResizeObserver,
    );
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
    createdAt: "2026-11-10T09:58:00Z",
    nodeName: "node-prod-a",
    zone: "cn-north-1a",
    podIp: "10.42.0.1",
    hostIp: "192.168.1.10",
    image: "registry.example.com/app:v1",
    imageId: "sha256:abcdef0123456789",
    isCurrentRelease: true,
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

function mount(handlers: Record<string, Handler>, path = "/w/w1/apps/a1/deployments") {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const calls: Record<string, Message[]> = {};
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, message) => {
    const handler = handlers[method.name];
    const recorded = calls[method.name] ?? [];
    calls[method.name] = recorded;
    recorded.push(message as Message);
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
      user: { id: "user-current", username: "current", status: "ACTIVE", instanceAdmin: false, authVersion: 1n },
    }),
  );
  const instance = createRouter({ routeTree: router.options.routeTree, history: createMemoryHistory({ initialEntries: [path] }) });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={instance} />
    </QueryClientProvider>,
  );
  return calls;
}

function baseHandlers(
  observedState: string,
  replicas: { desiredReplicas: number; readyReplicas: number } = { desiredReplicas: 0, readyReplicas: 0 },
): Record<string, Handler> {
  return {
    ListWorkspaces: () => create(ListWorkspacesResponseSchema, { workspaces: [] }),
    GetWorkspace: () => create(GetWorkspaceResponseSchema, { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }),
    GetApplication: () =>
      create(GetApplicationResponseSchema, {
        application: {
          id: "a1",
          workspaceId: "w1",
          name: "应用",
          status: "ACTIVE",
          revision: 3n,
          capabilities: ["application:read", "deployment:read", "runtime:read", "logs:read"],
        },
      }),
    ListDeployments: () => create(ListDeploymentsResponseSchema, { deployments: [] }),
    GetRuntimeStatus: () =>
      create(GetRuntimeStatusResponseSchema, {
        status: {
          workspaceId: "w1",
          applicationId: "a1",
          generation: 2n,
          desiredState: "RUN",
          observedState,
          servingReleaseId: "rel-1",
          observedGeneration: 2n,
          lastObservedAt: "2026-11-10T10:00:00Z",
          ...replicas,
        },
      }),
    ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods: [] }),
    GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples: [] }),
  };
}

afterEach(() => {
  cleanup();
  MockWebSocket.instances = [];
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

describe("filterRuntimePods", () => {
  const pods = [
    makePod("api-alpha", { podIp: "10.42.0.11", zone: "zone-a" }),
    makePod("web-beta", { podIp: "10.42.1.22", zone: "zone-b" }),
    makePod("api-gamma", { podIp: "10.42.2.33", zone: "zone-a", ready: false, statusReason: "CrashLoopBackOff" }),
    makePod("old-delta", { podIp: "10.42.3.44", zone: "zone-b", deleting: true }),
  ];

  it("matches pod name and pod IP identically with trimmed case-insensitive substring", () => {
    expect(filterRuntimePods(pods, "API").map((pod) => pod.name)).toEqual(["api-alpha", "api-gamma"]);
    expect(filterRuntimePods(pods, "  alpha ").map((pod) => pod.name)).toEqual(["api-alpha"]);
    expect(filterRuntimePods(pods, "10.42.1.22").map((pod) => pod.name)).toEqual(["web-beta"]);
    expect(filterRuntimePods(pods, "10.42").map((pod) => pod.name)).toEqual(pods.map((pod) => pod.name));
    expect(filterRuntimePods(pods, "10.42.3").map((pod) => pod.name)).toEqual(["old-delta"]);
    expect(filterRuntimePods(pods, "nomatch")).toEqual([]);
    expect(filterRuntimePods(pods, "")).toHaveLength(4);
  });

  it("filters by ready/abnormal/terminating status facts and zone", () => {
    expect(filterRuntimePods(pods, "", "READY").map((pod) => pod.name)).toEqual(["api-alpha", "web-beta"]);
    expect(filterRuntimePods(pods, "", "ABNORMAL").map((pod) => pod.name)).toEqual(["api-gamma"]);
    expect(filterRuntimePods(pods, "", "TERMINATING").map((pod) => pod.name)).toEqual(["old-delta"]);
    expect(filterRuntimePods(pods, "api", "READY").map((pod) => pod.name)).toEqual(["api-alpha"]);
    expect(filterRuntimePods(pods, "delta", "READY")).toEqual([]);
    expect(filterRuntimePods(pods, "", "ALL", "zone-a").map((pod) => pod.name)).toEqual(["api-alpha", "api-gamma"]);
    expect(filterRuntimePods(pods, "", "READY", "zone-b").map((pod) => pod.name)).toEqual(["web-beta"]);
  });
});

describe("buildPodColorMap 与 buildMultiPodMetricSeries", () => {
  it("normalizes podSeriesKey and assigns deterministic theme tokens", () => {
    expect(podSeriesKey("uid-12.34/ab")).toBe("p_uid_12_34_ab");
    const map = buildPodColorMap([makePod("p1"), makePod("p2")], ["exited-99"]);
    expect(map.get("uid-p1")).toBe("var(--chart-1)");
    expect(map.get("uid-p2")).toBe("var(--chart-2)");
    expect(map.get("exited-99")).toBe("var(--chart-3)");
  });

  it("aligns staggered 30s multi-pod samples, tracks exited pods, and keeps absent IO null", () => {
    const livePods = [makePod("pod-a", { uid: "uid-a" }), makePod("pod-b", { uid: "uid-b" })];
    const samples = [
      makeSample("a1", "2026-11-10T09:00:05Z", 200_000_000n, 1000n, 100n * 1024n * 1024n, {
        podUid: "uid-a",
        networkRxBytesPerSec: 1024n,
        diskReadBytesPerSec: 512n,
      }),
      makeSample("b1", "2026-11-10T09:00:19Z", 500_000_000n, 1000n, 200n * 1024n * 1024n, {
        podUid: "uid-b",
        networkRxBytesPerSec: 4096n,
      }),
      makeSample("a2", "2026-11-10T09:00:36Z", 400_000_000n, 1000n, 150n * 1024n * 1024n, {
        podUid: "uid-a",
        networkRxBytesPerSec: 2048n,
        networkTxBytesPerSec: 0n,
      }),
      makeSample("b2", "2026-11-10T09:00:48Z", 300_000_000n, 1000n, 180n * 1024n * 1024n, {
        podUid: "uid-b",
        networkRxBytesPerSec: 2048n,
      }),
      makeSample("old1", "2026-11-10T09:00:08Z", 100_000_000n, 1000n, 64n * 1024n * 1024n, {
        podUid: "uid-dead-1234",
      }),
    ];

    const multi = buildMultiPodMetricSeries(samples, livePods);
    expect(multi.bucketMs).toBe(30_000);
    expect(multi.descriptors.map((d) => ({ label: d.label, isLive: d.isLive }))).toEqual([
      { label: "pod-a", isLive: true },
      { label: "pod-b", isLive: true },
      { label: "已退出 (uid-dead)", isLive: false },
    ]);
    // Two aligned buckets for CPU/memory.
    expect(multi.rows.cpu).toHaveLength(2);
    expect(multi.stats.cpu["uid-a"]).toEqual({ uid: "uid-a", latest: 400, max: 400, min: 200, count: 2 });
    expect(multi.stats.cpu["uid-b"]).toEqual({ uid: "uid-b", latest: 300, max: 500, min: 300, count: 2 });
    // Absent IO stays null rather than fabricating 0.
    expect(multi.hasSamples.networkRx).toBe(true);
    expect(multi.hasSamples.networkTx).toBe(true);
    expect(multi.rows.networkTx[0]?.[podSeriesKey("uid-a")]).toBe(0);
    expect(multi.rows.networkTx[0]?.[podSeriesKey("uid-b")]).toBeNull();
    expect(multi.hasSamples.diskWrite).toBe(false);
    expect(multi.stats.diskRead["uid-b"]?.count).toBe(0);
  });
});

describe("部署展开 Pod 表格与筛选", () => {
  it("默认展开单部署并渲染富实例表格（IP/节点/可用区/镜像/实时用量/重启/流量/版本徽标）且全文无 namespace", async () => {
    const user = userEvent.setup();
    const pods = [
      makePod("web-7d9f-alpha", {
        podIp: "10.42.0.11",
        cpuUsageMilli: 250n,
        memoryWorkingSetBytes: 128n * 1024n * 1024n,
        cpuLimitMilli: 500n,
        memoryLimitMib: 512n,
        servingTraffic: true,
        restartCount: 2,
        lastTerminationReason: "OOMKilled",
        lastTerminationExitCode: 137,
      }),
      makePod("web-7d9f-beta", {
        podIp: "10.42.0.12",
        ready: false,
        statusReason: "CrashLoopBackOff",
        isCurrentRelease: false,
      }),
    ];
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 2, readyReplicas: 1 }),
      ListRuntimePods: () =>
        create(ListRuntimePodsResponseSchema, {
          pods,
          clusterId: "node-prod",
          clusterName: "prod-k3s",
          workloadName: "web-7d9f6b",
          servingReleaseId: "rel-1",
          desiredReleaseId: "rel-1",
        }),
    });

    expect(await screen.findByText("10.42.0.11")).toBeTruthy();
    expect(screen.getAllByText("node-prod-a")).toHaveLength(2);
    expect(screen.getAllByText("cn-north-1a")).toHaveLength(2);
    expect(screen.getByText("流量已接入")).toBeTruthy();
    expect(screen.getByText("重启 2 次")).toBeTruthy();
    expect(screen.getByText("当前版本")).toBeTruthy();
    expect(screen.getByText("旧版本")).toBeTruthy();
    expect(screen.getAllByText("CrashLoopBackOff").length).toBeGreaterThanOrEqual(1);
    expect(screen.getByText("共 2 个实例")).toBeTruthy();
    const table = screen.getByRole("table", { name: "运行实例列表" });
    expect(table.textContent).toContain("registry.e…pp:v1");
    expect(table.querySelector('[title="registry.example.com/app:v1"]')).toBeTruthy();
    expect(table.textContent).toContain("250 毫核");
    expect(table.textContent).toContain("128 MiB");
    expect(table.textContent).toContain("CPU 上限 500 毫核");
    expect(table.textContent).toContain("内存上限 512 MiB");
    for (const header of ["实例名称", "状态", "运行信息", "节点 / 可用区", "Pod IP", "镜像", "启动时间", "操作"]) {
      expect(within(table).getByRole("columnheader", { name: header })).toBeTruthy();
    }
    expect(screen.getByText(/集群：/)).toBeTruthy();
    expect(screen.getAllByText("prod-k3s").length).toBeGreaterThanOrEqual(2);
    // Collapse and re-expand the Pod sub-table under the deployment row.
    await user.click(screen.getByRole("button", { name: "收起 Pod 实例" }));
    expect(screen.queryByRole("table", { name: "运行实例列表" })).toBeNull();
    await user.click(screen.getByRole("button", { name: "展开 Pod 实例" }));
    expect(await screen.findByRole("table", { name: "运行实例列表" })).toBeTruthy();
    // Hard rule: ZERO namespace anywhere in the UI.
    expect(document.body.textContent).not.toContain("namespace");
    expect(document.body.textContent).not.toContain("命名空间");
  });

  it("多部署仅渲染顶部已选部署实例，切换后默认展开对应 Pod 列表", async () => {
    const user = userEvent.setup();
    const defaultDep = create(ApplicationDeploymentSchema, {
      id: "dep-1",
      workspaceId: "w1",
      applicationId: "a1",
      environmentId: "env-1",
      environmentSlug: "prod",
      clusterId: "c1",
      clusterName: "prod-k3s",
      slug: "default",
      name: "默认部署",
      observedState: "RUNNING",
      desiredReplicas: 1,
      readyReplicas: 1,
      servingReleaseId: "rel-1",
    });
    const tttDep = create(ApplicationDeploymentSchema, {
      id: "dep-2",
      workspaceId: "w1",
      applicationId: "a1",
      environmentId: "env-1",
      environmentSlug: "prod",
      clusterId: "c2",
      clusterName: "ttt-k3s",
      slug: "ttt",
      name: "ttt",
      observedState: "RUNNING",
      desiredReplicas: 1,
      readyReplicas: 1,
      servingReleaseId: "rel-2",
    });
    const calls = mount(
      {
        ...baseHandlers("RUNNING", { desiredReplicas: 1, readyReplicas: 1 }),
        GetApplication: () =>
          create(GetApplicationResponseSchema, {
            application: {
              id: "a1",
              workspaceId: "w1",
              name: "a1",
              status: "ACTIVE",
              revision: 3n,
              capabilities: ["application:read", "deployment:read", "runtime:read", "logs:read"],
            },
          }),
        ListApplicationEnvironments: () =>
          create(ListApplicationEnvironmentsResponseSchema, {
            environments: [
              {
                environmentId: "env-1",
                environmentSlug: "prod",
                environmentName: "生产环境",
                status: "ACTIVE",
                isDefault: true,
              },
            ],
          }),
        ListApplicationDeployments: () => create(ListApplicationDeploymentsResponseSchema, { deployments: [defaultDep, tttDep] }),
        ListRuntimePods: (message) =>
          create(ListRuntimePodsResponseSchema, {
            pods: [
              message.deploymentName === "ttt"
                ? makePod("ttt-pod-0", { podIp: "10.42.9.9" })
                : makePod("default-pod-0", { podIp: "10.42.0.1" }),
            ],
          }),
      },
      "/w/w1/apps/a1/deployments?deployment=ttt",
    );

    const deployTable = await screen.findByRole("table", { name: "部署列表" });
    expect(within(deployTable).getAllByText("ttt")).toHaveLength(2);
    expect(within(deployTable).queryByText("默认部署")).toBeNull();
    expect(screen.queryByText("2 个部署")).toBeNull();
    expect(screen.queryByPlaceholderText("搜索部署名或集群")).toBeNull();
    expect(screen.queryByText("当前观测")).toBeNull();
    expect(await screen.findByText("ttt-pod-0")).toBeTruthy();
    expect(screen.queryByText("default-pod-0")).toBeNull();
    expect(deployTable.querySelectorAll(":scope > tbody > tr")).toHaveLength(2);
    expect(calls.ListRuntimePods?.some((m) => m.deploymentName === "default")).toBe(false);

    // Collapse ttt, then switch back to default via the top switcher; default must auto-expand.
    await user.click(screen.getByRole("button", { name: "收起 Pod 实例" }));
    expect(screen.queryByRole("table", { name: "运行实例列表" })).toBeNull();

    const switcher = screen.getByRole("combobox", { name: "切换部署实例" });
    await user.click(switcher);
    await user.click(await screen.findByRole("option", { name: /默认部署 \(default\)/ }));

    expect(await screen.findByText("default-pod-0")).toBeTruthy();
    expect(within(deployTable).getByText("默认部署")).toBeTruthy();
    expect(within(deployTable).queryByText("ttt")).toBeNull();
    expect(screen.queryByText("ttt-pod-0")).toBeNull();
    expect(deployTable.querySelectorAll(":scope > tbody > tr")).toHaveLength(2);
    expect(screen.getByRole("button", { name: "收起 Pod 实例" })).toBeTruthy();
  });

  it("双环境同名 default 槽位使用复合 scopeKey 隔离折叠与筛选状态，重建同 slug 新 id 时亦重置", async () => {
    const user = userEvent.setup();
    const makeDefaultDep = (envId: string, envSlug: string, id: string, releaseId: string) =>
      create(ApplicationDeploymentSchema, {
        id,
        workspaceId: "w1",
        applicationId: "a1",
        environmentId: envId,
        environmentSlug: envSlug,
        clusterId: "c1",
        clusterName: "cluster-a",
        slug: "default",
        name: "默认部署",
        observedState: "RUNNING",
        desiredReplicas: 1,
        readyReplicas: 1,
        servingReleaseId: releaseId,
      });
    let currentProdId = "dep-prod-1";
    mount(
      {
        ...baseHandlers("RUNNING", { desiredReplicas: 1, readyReplicas: 1 }),
        GetApplication: () =>
          create(GetApplicationResponseSchema, {
            application: {
              id: "a1", workspaceId: "w1", name: "a1", status: "ACTIVE", revision: 3n,
              capabilities: ["application:read", "deployment:read", "runtime:read", "logs:read"],
            },
          }),
        ListApplicationEnvironments: () =>
          create(ListApplicationEnvironmentsResponseSchema, {
            environments: [
              { environmentId: "env-prod", environmentSlug: "prod", environmentName: "生产环境", status: "ACTIVE", isDefault: true },
              { environmentId: "env-dev", environmentSlug: "dev", environmentName: "开发环境", status: "ACTIVE", isDefault: false },
            ],
          }),
        ListApplicationDeployments: (message) =>
          create(ListApplicationDeploymentsResponseSchema, {
            deployments: [
              message.environmentId === "env-dev"
                ? makeDefaultDep("env-dev", "dev", "dep-dev-1", "rel-dev-1")
                : makeDefaultDep("env-prod", "prod", currentProdId, "rel-prod-1"),
            ],
          }),
        ListRuntimePods: (message) =>
          create(ListRuntimePodsResponseSchema, {
            pods: [
              message.environmentId === "env-dev"
                ? makePod("dev-pod-0", { podIp: "10.42.2.1" })
                : makePod("prod-pod-0", { podIp: "10.42.1.1" }),
            ],
          }),
      },
      "/w/w1/apps/a1/deployments?env=prod&deployment=default",
    );

    // Filter and collapse prod/default.
    expect(await screen.findByText("prod-pod-0")).toBeTruthy();
    const searchBox = screen.getByRole("searchbox", { name: "筛选 Pod 名称或 IP" });
    await user.type(searchBox, "prod-pod");
    expect(searchBox).toHaveProperty("value", "prod-pod");
    await user.click(screen.getByRole("button", { name: "收起 Pod 实例" }));
    expect(screen.queryByRole("table", { name: "运行实例列表" })).toBeNull();

    // Switch to dev/default: must auto-expand and clear filter state.
    const envSwitcher = screen.getByRole("combobox", { name: "切换部署环境" });
    await user.click(envSwitcher);
    await user.click(await screen.findByRole("option", { name: /开发环境/ }));
    expect(await screen.findByText("dev-pod-0")).toBeTruthy();
    expect(screen.getByRole("searchbox", { name: "筛选 Pod 名称或 IP" })).toHaveProperty("value", "");
    expect(screen.getByRole("button", { name: "收起 Pod 实例" })).toBeTruthy();

    // Collapse dev/default and switch back to prod/default with rebuilt deployment id.
    await user.click(screen.getByRole("button", { name: "收起 Pod 实例" }));
    currentProdId = "dep-prod-2";
    await user.click(screen.getByRole("combobox", { name: "切换部署环境" }));
    await user.click(await screen.findByRole("option", { name: /生产环境/ }));
    expect(await screen.findByText("prod-pod-0")).toBeTruthy();
    expect(screen.getByRole("button", { name: "收起 Pod 实例" })).toBeTruthy();
  });

  it("同环境同 default slug 仅更换 deployment.id 时亦重置折叠与筛选，且兼容加载期空列表切至真实 id", async () => {
    vi.spyOn(window, "scrollTo").mockImplementation(() => {});
    const user = userEvent.setup();
    const makeDep = (id: string) =>
      create(ApplicationDeploymentSchema, {
        id, workspaceId: "w1", applicationId: "a1", environmentId: "env-prod", environmentSlug: "prod",
        clusterId: "c1", clusterName: "cluster-a", slug: "default", name: "默认部署",
        observedState: "RUNNING", desiredReplicas: 1, readyReplicas: 1, servingReleaseId: "rel-1",
      });
    const base: Record<string, Handler> = {
      ...baseHandlers("RUNNING", { desiredReplicas: 1, readyReplicas: 1 }),
      GetSession: () =>
        create(GetSessionResponseSchema, {
          csrfToken: "csrf",
          user: { id: "user-current", username: "current", status: "ACTIVE", instanceAdmin: false, authVersion: 1n },
        }),
      GetApplication: () =>
        create(GetApplicationResponseSchema, {
          application: {
            id: "a1", workspaceId: "w1", name: "a1", status: "ACTIVE", revision: 3n,
            capabilities: ["application:read", "deployment:read", "runtime:read", "logs:read"],
          },
        }),
      ListApplicationEnvironments: () =>
        create(ListApplicationEnvironmentsResponseSchema, {
          environments: [
            { environmentId: "env-prod", environmentSlug: "prod", environmentName: "生产环境", status: "ACTIVE", isDefault: true },
          ],
        }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods: [makePod("same-pod-0", { podIp: "10.42.1.1" })] }),
    };

    const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
    client.setQueryData(
      sessionOptions.queryKey,
      create(GetSessionResponseSchema, {
        csrfToken: "csrf",
        user: { id: "user-current", username: "current", status: "ACTIVE", instanceAdmin: false, authVersion: 1n },
      }),
    );
    let currentDeps = [] as ReturnType<typeof makeDep>[];
    let deployListCalls = 0;
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _s, _t, _h, message) => {
      const handler =
        method.name === "ListApplicationDeployments"
          ? () => {
              deployListCalls += 1;
              return create(ListApplicationDeploymentsResponseSchema, { deployments: currentDeps });
            }
          : base[method.name];
      if (!handler) throw new Error(`测试未处理方法 ${method.name}`);
      return {
        stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(),
        message: create(method.output, handler(message as unknown as Message) as never),
      };
    });
    const instance = createRouter({
      routeTree: router.options.routeTree,
      history: createMemoryHistory({ initialEntries: ["/w/w1/apps/a1/deployments"] }),
    });
    render(
      <QueryClientProvider client={client}>
        <RouterProvider router={instance} />
      </QueryClientProvider>,
    );

    // Loading/empty deployments list renders virtual default row first, then resolves to real dep-1.
    expect(await screen.findByText("same-pod-0")).toBeTruthy();
    const initialCalls = deployListCalls;
    currentDeps = [makeDep("dep-1")];
    await invalidateMethods(client, ["ListApplicationDeployments"]);
    await waitFor(() => expect(deployListCalls).toBeGreaterThan(initialCalls));
    const deployTable = screen.getByRole("table", { name: "部署列表" });
    await waitFor(() => expect(within(deployTable).getAllByText("cluster-a").length).toBeGreaterThan(0));
    expect(screen.getByRole("button", { name: "收起 Pod 实例" })).toBeTruthy();

    // Filter & collapse dep-1.
    const searchBox = screen.getByRole("searchbox", { name: "筛选 Pod 名称或 IP" });
    await user.type(searchBox, "same-pod");
    await user.click(screen.getByRole("button", { name: "收起 Pod 实例" }));
    expect(screen.queryByRole("table", { name: "运行实例列表" })).toBeNull();

    // Same env, same slug "default", new id dep-2 => auto-expands and clears filter.
    const beforeRebuildCalls = deployListCalls;
    currentDeps = [makeDep("dep-2")];
    await invalidateMethods(client, ["ListApplicationDeployments"]);
    await waitFor(() => expect(deployListCalls).toBeGreaterThan(beforeRebuildCalls));
    expect(await screen.findByText("same-pod-0")).toBeTruthy();
    expect(screen.getByRole("searchbox", { name: "筛选 Pod 名称或 IP" })).toHaveProperty("value", "");
    expect(screen.getByRole("button", { name: "收起 Pod 实例" })).toBeTruthy();
  });

  it("最后观测时间略微超前于当前时间时显示刚刚而非秒后", async () => {
    const futureObservedAt = new Date(Date.now() + 3000).toISOString();
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 1, readyReplicas: 1 }),
      GetRuntimeStatus: () =>
        create(GetRuntimeStatusResponseSchema, {
          status: {
            workspaceId: "w1",
            applicationId: "a1",
            generation: 2n,
            desiredState: "RUN",
            observedState: "RUNNING",
            servingReleaseId: "rel-1",
            observedGeneration: 2n,
            desiredReplicas: 1,
            readyReplicas: 1,
            lastObservedAt: futureObservedAt,
          },
        }),
    });

    const deployTable = await screen.findByRole("table", { name: "部署列表" });
    await waitFor(() => {
      const timeEl = deployTable.querySelector(`time[datetime="${futureObservedAt}"]`);
      expect(timeEl?.textContent).toBe("刚刚");
    });
    expect(deployTable.textContent).not.toContain("秒后");
  });

  it("实例表格搜索框按名称/IP 过滤并支持状态与可用区筛选及重置", async () => {
    const user = userEvent.setup();
    const pods = [
      makePod("api-alpha", { podIp: "10.42.0.11", zone: "zone-a" }),
      makePod("web-beta", { podIp: "10.42.1.22", zone: "zone-b" }),
    ];
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 2, readyReplicas: 2 }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods }),
    });

    expect(await screen.findByText("api-alpha")).toBeTruthy();
    expect(screen.getByText("共 2 个实例")).toBeTruthy();

    const searchBox = screen.getByRole("searchbox", { name: "筛选 Pod 名称或 IP" });
    await user.type(searchBox, "API-");
    expect(await screen.findByText("显示 1 / 2 个实例")).toBeTruthy();
    expect(screen.queryByText("web-beta")).toBeNull();

    await user.click(screen.getByRole("button", { name: "清空实例筛选关键词" }));
    expect(await screen.findByText("共 2 个实例")).toBeTruthy();

    await user.type(searchBox, "10.42.1");
    expect(await screen.findByText("显示 1 / 2 个实例")).toBeTruthy();

    await user.click(screen.getByRole("combobox", { name: "筛选实例状态" }));
    await user.click(await screen.findByRole("option", { name: "运行中（就绪）" }));
    expect(screen.getByText("显示 1 / 2 个实例")).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "重置" }));
    expect(await screen.findByText("共 2 个实例")).toBeTruthy();

    // Zone filter appears when pods report zones.
    await user.click(screen.getByRole("combobox", { name: "筛选可用区" }));
    await user.click(await screen.findByRole("option", { name: "zone-b" }));
    expect(screen.getByText("显示 1 / 2 个实例")).toBeTruthy();
    expect(screen.queryByText("api-alpha")).toBeNull();
  });

  it("终止中的实例按 neutral 状态展示且不提供终端按钮", async () => {
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 2, readyReplicas: 1 }),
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
      ListRuntimePods: () =>
        create(ListRuntimePodsResponseSchema, {
          pods: [
            makePod("api-alpha", { podIp: "10.42.0.11" }),
            makePod("api-omega", { podIp: "10.42.0.99", deleting: true }),
          ],
        }),
    });

    expect(await screen.findByText("终止中")).toBeTruthy();
    const terminatingRow = screen.getByText("api-omega").closest("tr") as HTMLElement;
    expect(within(terminatingRow).queryByRole("button", { name: "终端" })).toBeNull();
    const liveRow = screen.getByText("api-alpha").closest("tr") as HTMLElement;
    expect(within(liveRow).getByRole("button", { name: "终端" })).toBeTruthy();
  });
});

describe("实例事件、详情与重建弹窗", () => {
  it("事件弹窗按需请求 ListRuntimePodEvents 并区分 Warning/Normal 与次数/来源", async () => {
    const user = userEvent.setup();
    const calls = mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 1, readyReplicas: 1 }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods: [makePod("api-alpha", { podIp: "10.42.0.11" })] }),
      ListRuntimePodEvents: () =>
        create(ListRuntimePodEventsResponseSchema, {
          podName: "api-alpha",
          podUid: "uid-api-alpha",
          truncated: true,
          events: [
            {
              type: "Warning",
              reason: "BackOff",
              message: "Back-off restarting failed container app",
              count: 3,
              firstTimestamp: "2026-11-10T09:00:00Z",
              lastTimestamp: "2026-11-10T09:05:00Z",
              sourceComponent: "kubelet",
              involvedFieldPath: "spec.containers{app}",
            },
            {
              type: "Normal",
              reason: "Pulled",
              message: "Container image pulled in 2s",
              count: 1,
              firstTimestamp: "2026-11-10T08:58:00Z",
              lastTimestamp: "2026-11-10T08:58:02Z",
              sourceComponent: "kubelet",
            },
          ],
        }),
    });

    await screen.findByText("api-alpha");
    await user.click(screen.getByRole("button", { name: "事件" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("实例事件：api-alpha");
    expect(within(dialog).getByText("Warning")).toBeTruthy();
    expect(within(dialog).getByText("Normal")).toBeTruthy();
    expect(within(dialog).getByText("BackOff")).toBeTruthy();
    expect(within(dialog).getByText("Pulled")).toBeTruthy();
    expect(dialog.textContent).toContain("Back-off restarting failed container app");
    expect(dialog.textContent).toContain("×3 次");
    expect(dialog.textContent).toContain("kubelet");
    expect(within(dialog).getByText(/事件数量超过 100 条上限/)).toBeTruthy();
    expect(calls.ListRuntimePodEvents?.[0]).toMatchObject({ podName: "api-alpha", limit: 100 });
    expect(dialog.textContent).not.toContain("namespace");
  });

  it("查看详情弹窗展示容器、Init 容器、Condition、退出码且不含 namespace", async () => {
    const user = userEvent.setup();
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 1, readyReplicas: 0 }),
      ListRuntimePods: () =>
        create(ListRuntimePodsResponseSchema, {
          pods: [
            makePod("api-alpha", {
              podIp: "10.42.0.11",
              statusMessage: "container app is waiting",
              containers: [
                {
                  name: "app",
                  init: false,
                  ready: false,
                  restartCount: 2,
                  image: "registry.example.com/app:v1",
                  state: "Waiting",
                  stateReason: "CrashLoopBackOff",
                  stateMessage: "back-off 5m0s restarting failed container",
                  lastTerminationReason: "OOMKilled",
                  lastTerminationExitCode: 137,
                },
                { name: "init-setup", init: true, ready: false, restartCount: 0, state: "Succeeded" },
              ],
              conditions: [
                { type: "Ready", status: "False", reason: "ContainersNotReady", lastTransitionTime: "2026-11-10T09:30:00Z" },
                { type: "PodScheduled", status: "True", reason: "", lastTransitionTime: "2026-11-10T09:00:00Z" },
              ],
            }),
          ],
        }),
    });

    await screen.findByText("api-alpha");
    await user.click(screen.getByRole("button", { name: "更多操作：api-alpha" }));
    await user.click(await screen.findByRole("menuitem", { name: "查看详情" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("实例详情：api-alpha");
    expect(within(dialog).getByText("app")).toBeTruthy();
    expect(within(dialog).getByText("init-setup")).toBeTruthy();
    expect(dialog.textContent).toContain("Init 容器（1）");
    expect(dialog.textContent).toContain("OOMKilled");
    expect(dialog.textContent).toContain("退出码 137");
    expect(dialog.textContent).toContain("back-off 5m0s restarting failed container");
    expect(within(dialog).getByText("ContainersNotReady")).toBeTruthy();
    expect(within(dialog).getByText("PodScheduled")).toBeTruthy();
    expect(dialog.textContent).toContain("container app is waiting");
    expect(dialog.textContent).toContain("未采样");
    expect(dialog.textContent).not.toContain("namespace");
    expect(dialog.textContent).not.toContain("命名空间");
  });

  it("重建实例需要 deployment:write，单副本时展示中断警告并以 podName+podUid 调用 RestartRuntimePod", async () => {
    const user = userEvent.setup();
    const calls = mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 1, readyReplicas: 1 }),
      GetApplication: () =>
        create(GetApplicationResponseSchema, {
          application: {
            id: "a1",
            workspaceId: "w1",
            name: "应用",
            status: "ACTIVE",
            revision: 3n,
            capabilities: [
              "application:read",
              "deployment:read",
              "deployment:write",
              "runtime:read",
              "runtime:write",
              "logs:read",
            ],
          },
        }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods: [makePod("api-alpha", { podIp: "10.42.0.11" })] }),
      RestartRuntimePod: () => create(RestartRuntimePodResponseSchema, { podName: "api-alpha", podUid: "uid-api-alpha" }),
    });

    await screen.findByText("api-alpha");
    await user.click(screen.getByRole("button", { name: "更多操作：api-alpha" }));
    await user.click(await screen.findByRole("menuitem", { name: "重建实例" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("重建实例「api-alpha」？");
    expect(within(dialog).getByText(/短暂中断/)).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "确认重建" }));
    await waitFor(() =>
      expect(calls.RestartRuntimePod?.[0]).toMatchObject({ podName: "api-alpha", podUid: "uid-api-alpha" }),
    );
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(calls.ListRuntimePods!.length).toBeGreaterThan(1));
  });

  it("无 deployment:write 时菜单中不出现重建实例，也无终端按钮", async () => {
    const user = userEvent.setup();
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 1, readyReplicas: 1 }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods: [makePod("api-alpha", { podIp: "10.42.0.11" })] }),
    });

    await screen.findByText("api-alpha");
    expect(screen.queryByRole("button", { name: "终端" })).toBeNull();
    await user.click(screen.getByRole("button", { name: "更多操作：api-alpha" }));
    expect(await screen.findByRole("menuitem", { name: "查看详情" })).toBeTruthy();
    expect(screen.queryByRole("menuitem", { name: "重建实例" })).toBeNull();
  });
});

describe("非运行态守卫与运行日志", () => {
  it("应用未部署时展示明确空态且不请求日志、指标或实例", async () => {
    const calls = mount({ ...baseHandlers("NOT_DEPLOYED") });
    await waitFor(() => expect(screen.getAllByText(/尚未部署/).length).toBeGreaterThan(0));
    expect(calls.GetRuntimeLogs).toBeUndefined();
    expect(calls.GetRuntimeMetrics).toBeUndefined();
    expect(calls.ListRuntimePods).toBeUndefined();
  });

  it("已停止时切换运行日志或基础监控 Tab 仍不触发日志与指标请求", async () => {
    const user = userEvent.setup();
    const calls = mount({ ...baseHandlers("STOPPED") });
    await waitFor(() => expect(screen.getAllByText(/应用当前已停止/).length).toBeGreaterThan(0));
    await user.click(screen.getByRole("tab", { name: /运行日志/ }));
    expect(screen.getByRole("region", { name: "运行日志" }).textContent).toContain("应用当前已停止");
    await user.click(screen.getByRole("tab", { name: "基础监控" }));
    expect(screen.getByRole("region", { name: "基础监控" }).textContent).toContain("应用当前已停止");
    expect(calls.GetRuntimeMetrics).toBeUndefined();
    expect(calls.GetRuntimeLogs).toBeUndefined();
    expect(calls.ListRuntimePods).toBeUndefined();
  });

  it("旧 ?tab=pods 参数归一到基础监控 Tab，未部署直达 ?tab=logs 不发请求", async () => {
    const calls = mount({ ...baseHandlers("NOT_DEPLOYED") }, "/w/w1/apps/a1/deployments?tab=pods");
    await waitFor(() => expect(screen.getAllByText(/尚无运行中的实例/).length).toBeGreaterThan(0));
    expect(screen.getByRole("tab", { name: "基础监控" }).getAttribute("aria-selected")).toBe("true");
    expect(calls.GetRuntimeMetrics).toBeUndefined();
    expect(calls.GetRuntimeLogs).toBeUndefined();

    cleanup();
    const logsCalls = mount({ ...baseHandlers("NOT_DEPLOYED") }, "/w/w1/apps/a1/deployments?tab=logs");
    await waitFor(() => expect(screen.getByRole("region", { name: "运行日志" }).textContent).toContain("尚无运行中的实例"));
    expect(logsCalls.GetRuntimeLogs).toBeUndefined();
    expect(logsCalls.GetRuntimeMetrics).toBeUndefined();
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
    });

    await user.click(await screen.findByRole("tab", { name: /运行日志/ }));
    expect(await screen.findByText("启动 HTTP 服务")).toBeTruthy();
    expect(screen.getByText(/日志超过单次 256 KiB 上限，已截断尾部/)).toBeTruthy();
    expect(screen.getByText("已显示 3 行 · Pod: api-pod-1 · 容器: app")).toBeTruthy();

    const logRegion = screen.getByRole("log", { name: "应用运行日志" });
    expect(logRegion.querySelectorAll("time").length).toBe(2);
    await user.click(screen.getByRole("button", { name: "时间戳" }));
    expect(logRegion.querySelectorAll("time").length).toBe(0);

    await user.type(screen.getByRole("searchbox", { name: "查找已加载日志" }), "健康检查");
    expect(logRegion.textContent).toContain("健康检查通过");
    expect(logRegion.textContent).not.toContain("启动 HTTP 服务");
    expect(logRegion.querySelector("mark")?.textContent).toBe("健康检查");

    await user.click(screen.getByRole("button", { name: "清空日志搜索" }));
    expect(logRegion.textContent).toContain("启动 HTTP 服务");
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
    });

    await user.click(await screen.findByRole("tab", { name: /运行日志/ }));
    expect(await screen.findByText("INFO service started")).toBeTruthy();
    const levelGroup = screen.getByRole("group", { name: "日志级别过滤" });
    await user.click(within(levelGroup).getByRole("button", { name: "Error" }));
    const logRegion = screen.getByRole("log", { name: "应用运行日志" });
    expect(logRegion.textContent).toContain("ERROR request failed");
    expect(logRegion.textContent).not.toContain("INFO service started");

    await user.click(within(levelGroup).getByRole("button", { name: "Warn" }));
    expect(logRegion.textContent).toContain("WARN retrying upstream");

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
    });

    await user.click(await screen.findByRole("tab", { name: /运行日志/ }));
    expect(await screen.findByText("log from api-pod-1 tail=200 prev=false")).toBeTruthy();

    await user.click(screen.getByRole("combobox", { name: "选择 Pod" }));
    const podOption = await screen.findByRole("option", { name: /api-pod-2.*CrashLoopBackOff.*重启 3 次/ });
    await user.click(podOption);
    await waitFor(() =>
      expect(calls.GetRuntimeLogs.some((message) => message.podName === "api-pod-2")).toBe(true),
    );
    expect(await screen.findByText("log from api-pod-2 tail=200 prev=false")).toBeTruthy();

    await user.click(screen.getByRole("combobox", { name: "日志行数" }));
    await user.click(await screen.findByRole("option", { name: "500 行" }));
    await waitFor(() =>
      expect(calls.GetRuntimeLogs.some((message) => message.podName === "api-pod-2" && message.tailLines === 500)).toBe(true),
    );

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
    });
    await user.click(await screen.findByRole("tab", { name: /运行日志/ }));
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("暂时无法连接控制面");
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
    });
    await user.click(await screen.findByRole("tab", { name: /运行日志/ }));
    const logsRegion = await screen.findByRole("region", { name: "运行日志" });
    expect(await within(logsRegion).findByText("当前部署暂无运行中的 Pod。")).toBeTruthy();
    hasPods = true;
    await user.click(within(logsRegion).getByRole("button", { name: "刷新" }));
    expect(await within(logsRegion).findByText("当前容器暂无日志输出。")).toBeTruthy();
    await user.click(within(logsRegion).getByRole("button", { name: "上次重启" }));
    expect(await within(logsRegion).findByText("当前容器尚无上次重启的日志记录。")).toBeTruthy();
  });
});

describe("多 Pod 6 图对比监控与部署汇总", () => {
  it("默认按 Pod 对比渲染 6 张独立折线图及统计表，并支持含已退出实例与部署汇总切换", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const pods = [makePod("api-alpha", { podIp: "10.42.0.11" }), makePod("api-beta", { podIp: "10.42.0.12" })];
    const samples = [
      makeSample("p1-1", "2026-11-10T09:00:10Z", 400_000_000n, 1000n, 256n * 1024n * 1024n, {
        podUid: "uid-api-alpha",
        networkRxBytesPerSec: 1024n,
        networkTxBytesPerSec: 2048n,
        diskReadBytesPerSec: 512n * 1024n,
        diskWriteBytesPerSec: 0n,
      }),
      makeSample("p2-1", "2026-11-10T09:00:10Z", 300_000_000n, 1000n, 200n * 1024n * 1024n, {
        podUid: "uid-api-beta",
        networkRxBytesPerSec: 3072n,
        networkTxBytesPerSec: 1024n,
        diskReadBytesPerSec: 256n * 1024n,
        diskWriteBytesPerSec: 512n,
      }),
      makeSample("p1-2", "2026-11-10T09:00:40Z", 500_000_000n, 1000n, 300n * 1024n * 1024n, {
        podUid: "uid-api-alpha",
        networkRxBytesPerSec: 2048n,
        networkTxBytesPerSec: 4096n,
        diskReadBytesPerSec: 1024n * 1024n,
        diskWriteBytesPerSec: 2n * 1024n * 1024n,
      }),
      makeSample("p2-2", "2026-11-10T09:00:40Z", 200_000_000n, 1000n, 220n * 1024n * 1024n, {
        podUid: "uid-api-beta",
        networkRxBytesPerSec: 512n,
        networkTxBytesPerSec: 1024n,
        diskReadBytesPerSec: 512n * 1024n,
        diskWriteBytesPerSec: 1n * 1024n * 1024n,
      }),
      makeSample("dead-1", "2026-11-10T09:00:10Z", 100_000_000n, 1000n, 100n * 1024n * 1024n, {
        podUid: "uid-exited-99",
      }),
    ];
    const calls = mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 2, readyReplicas: 2 }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods }),
      GetRuntimeMetrics: (message) => {
        expect(message.podUid).toBe("");
        return create(GetRuntimeMetricsResponseSchema, { samples });
      },
    });

    await screen.findByText("CPU 使用量");
    const section = screen.getByRole("region", { name: "基础监控" });
    await vi.waitFor(() => expect(section.querySelectorAll(".recharts-surface").length).toBe(6));
    for (const title of ["CPU 使用量", "内存使用量", "网络入站 RX", "网络出站 TX", "磁盘读取", "磁盘写入"]) {
      expect(within(section).getByText(title)).toBeTruthy();
    }
    const cpuTable = within(section).getByRole("table", { name: "CPU 使用量实例统计" });
    expect(cpuTable.textContent).toContain("api-alpha");
    expect(cpuTable.textContent).toContain("api-beta");
    expect(cpuTable.textContent).toContain("500 毫核");
    expect(cpuTable.textContent).not.toContain("已退出");

    // Toggle exited instances on.
    await user.click(within(section).getByRole("switch", { name: /含已退出实例/ }));
    expect(within(section).getByRole("table", { name: "CPU 使用量实例统计" }).textContent).toContain("已退出 (uid-exit)");

    // Window change refetches metrics with updated since.
    await user.click(within(section).getByRole("tab", { name: "6 小时" }));
    await waitFor(() => expect(calls.GetRuntimeMetrics.length).toBeGreaterThan(1));

    // Switch to aggregate 4-chart mode.
    await user.click(within(section).getByRole("button", { name: "部署汇总" }));
    await vi.waitFor(() => expect(section.querySelectorAll(".recharts-surface").length).toBe(4));
    expect(within(section).getByText("网络 IO")).toBeTruthy();
    expect(within(section).getByText("磁盘 IO")).toBeTruthy();
    expect(section.textContent).toContain("入站 RX · 峰值");
    expect(section.textContent).toContain("出站 TX · 峰值");
  });

  it("单采样点降级为真实读数摘要而不绘制趋势图", async () => {
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    mount({
      ...baseHandlers("RUNNING"),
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
    expect(document.querySelector(".recharts-surface")).toBeNull();
  });

  it("历史采样缺少 IO 字段时仅渲染 CPU/内存并诚实提示无 IO 采样", async () => {
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const samples = [
      makeSample("legacy-1", "2026-11-10T09:00:10Z", 500_000_000n, 1000n, 512n * 1024n * 1024n),
      makeSample("legacy-2", "2026-11-10T09:00:40Z", 600_000_000n, 1000n, 540n * 1024n * 1024n),
    ];
    mount({
      ...baseHandlers("RUNNING"),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples }),
    });

    await screen.findByText("CPU 使用量");
    const section = screen.getByRole("region", { name: "基础监控" });
    await vi.waitFor(() => expect(section.querySelectorAll(".recharts-surface").length).toBe(2));
    expect(within(section).getByText("暂无网络入站采样，等待 worker 下一轮采集")).toBeTruthy();
    expect(within(section).getByText("暂无磁盘写入采样，等待 worker 下一轮采集")).toBeTruthy();
  });

  it("formatBytesPerSec 与 buildIoSeries 正确格式化速率、按秒聚合多 Pod 且不补零", () => {
    expect(formatBytesPerSec(0)).toBe("0 B/s");
    expect(formatBytesPerSec(512)).toBe("512 B/s");
    expect(formatBytesPerSec(1536)).toBe("1.5 KiB/s");
    expect(formatBytesPerSec(3 * 1024 * 1024)).toBe("3.0 MiB/s");
    expect(formatBytesPerSec(2.5 * 1024 * 1024 * 1024)).toBe("2.5 GiB/s");
    expect(axisBytesPerSec(0)).toBe("0B/s");
    expect(axisBytesPerSec(585.9 * 1024)).toBe("586K/s");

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
    ]);
  });
});

describe("Pod ↔ 监控 ↔ 日志 ↔ 终端强联动", () => {
  it("点 Pod 行「监控」隔离单实例对比，点击「对比全部实例」恢复多 Pod", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const pods = [makePod("api-alpha", { podIp: "10.42.0.11" }), makePod("api-beta", { podIp: "10.42.0.12" })];
    const samples = [
      makeSample("m-1", "2026-11-10T09:00:10Z", 100_000_000n, 1000n, 64n * 1024n * 1024n, { podUid: "uid-api-alpha" }),
      makeSample("m-2", "2026-11-10T09:00:10Z", 120_000_000n, 1000n, 72n * 1024n * 1024n, { podUid: "uid-api-beta" }),
      makeSample("m-3", "2026-11-10T09:00:40Z", 140_000_000n, 1000n, 68n * 1024n * 1024n, { podUid: "uid-api-alpha" }),
      makeSample("m-4", "2026-11-10T09:00:40Z", 150_000_000n, 1000n, 76n * 1024n * 1024n, { podUid: "uid-api-beta" }),
    ];
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 2, readyReplicas: 2 }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods }),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples }),
    });

    const podTable = await screen.findByRole("table", { name: "运行实例列表" });
    const podHeaders = Array.from(podTable.querySelectorAll("thead th"));
    expect(podHeaders.at(-1)?.textContent?.trim()).toBe("操作");
    expect(podHeaders.at(-1)?.className).toContain("whitespace-nowrap");
    const row = within(podTable).getByText("api-alpha").closest("tr") as HTMLElement;
    const actionGroup = within(row).getByRole("button", { name: "监控" }).parentElement!;
    expect(actionGroup.className).toContain("flex-nowrap");
    expect(actionGroup.className).toContain("whitespace-nowrap");
    await user.click(within(row).getByRole("button", { name: "监控" }));
    const section = await screen.findByRole("region", { name: "基础监控" });
    expect(section.textContent).toContain("已选中 1 / 2 个实例进行对比");
    await user.click(within(section).getByRole("button", { name: "对比全部实例" }));
    expect(section.textContent).toContain("同图对比 2 个实例差异");
  });

  it("日志与终端共享 PodContextBar 目标实例，切到终端自动沿用该 Pod", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const pods = [makePod("api-alpha", { podIp: "10.42.0.11" }), makePod("api-beta", { podIp: "10.42.0.12" })];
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
            capabilities: ["application:read", "deployment:read", "runtime:read", "runtime:write", "logs:read"],
          },
        }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods }),
      GetRuntimeLogs: (message) =>
        makeLogsResponse({
          content: encoder.encode(`2026-12-25T12:00:01Z log for ${message.podName || "api-alpha"}\n`),
          podName: String(message.podName || "api-alpha"),
          pods,
        }),
    });

    const podTable = await screen.findByRole("table", { name: "运行实例列表" });
    const betaRow = within(podTable).getByText("api-beta").closest("tr") as HTMLElement;
    await user.click(within(betaRow).getByRole("button", { name: "日志" }));
    expect(await screen.findByText("log for api-beta")).toBeTruthy();
    expect(within(betaRow).getByText("正在查看日志")).toBeTruthy();
    expect(calls.GetRuntimeLogs?.at(-1)?.podName).toBe("api-beta");

    // Cross-switch directly via PodContextBar to Terminal; target pod stays api-beta.
    const ctxBar = screen.getByRole("region", { name: "当前实例上下文" });
    await user.click(within(ctxBar).getByRole("button", { name: "进入终端" }));
    const termSelect = await screen.findByRole("combobox", { name: "目标副本" });
    expect(termSelect.textContent).toContain("api-beta");
    expect(within(betaRow).getByText("终端目标")).toBeTruthy();
  });

  it("终端已连接时点其他 Pod 的终端需确认切换，确认后断开且不自动重连", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    vi.stubGlobal("WebSocket", MockWebSocket);
    const pods = [makePod("api-alpha", { podIp: "10.42.0.11" }), makePod("api-beta", { podIp: "10.42.0.12" })];
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 2, readyReplicas: 2 }),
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
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods }),
    });

    const podTable = await screen.findByRole("table", { name: "运行实例列表" });
    const alphaRow = within(podTable).getByText("api-alpha").closest("tr") as HTMLElement;
    const betaRow = within(podTable).getByText("api-beta").closest("tr") as HTMLElement;

    await user.click(within(alphaRow).getByRole("button", { name: "终端" }));
    await user.click(await screen.findByRole("button", { name: "连接终端" }));
    expect(MockWebSocket.instances).toHaveLength(1);
    const ws = MockWebSocket.instances[0]!;
    ws.serverOpen();
    ws.serverFrame(JSON.stringify({ type: "ready", sessionId: "s1" }));
    expect(await screen.findByText("已连接")).toBeTruthy();

    // Clicking another pod's Terminal button prompts confirmation instead of abruptly disconnecting.
    await user.click(within(betaRow).getByRole("button", { name: "终端" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("切换终端目标实例？");
    expect(ws.readyState).toBe(MockWebSocket.OPEN);

    await user.click(within(dialog).getByRole("button", { name: "断开并切换" }));
    await waitFor(() => expect(ws.readyState).toBe(MockWebSocket.CLOSED));
    expect(await screen.findByRole("combobox", { name: "目标副本" })).toBeTruthy();
    expect(screen.getByRole("combobox", { name: "目标副本" }).textContent).toContain("api-beta");
    // Must stay disconnected until user manually clicks the connect button.
    expect(MockWebSocket.instances).toHaveLength(1);
    expect(await screen.findByText("未连接")).toBeTruthy();
  });

  it("无 logs:read 时运行日志 Tab 隐藏，且仍可通过 ListRuntimePods 发现终端副本", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const calls = mount(
      {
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
      },
      "/w/w1/apps/a1/deployments?tab=logs",
    );
    expect(await screen.findByRole("tab", { name: "基础监控" }).then((tab) => tab.getAttribute("aria-selected"))).toBe("true");
    expect(screen.queryByRole("tab", { name: /运行日志/ })).toBeNull();
    await user.click(screen.getByRole("tab", { name: /容器终端/ }));
    const podSelect = await screen.findByRole("combobox", { name: "目标副本" });
    await user.click(podSelect);
    const listbox = await screen.findByRole("listbox");
    expect(within(listbox).getByRole("option", { name: /svc-pod-0/ })).toBeTruthy();
    expect(within(listbox).getByRole("option", { name: /svc-pod-1/ })).toBeTruthy();
    expect(calls.GetRuntimeLogs).toBeUndefined();
    expect(calls.ListRuntimePods?.length).toBeGreaterThan(0);
  });

  it("切换至 canary 部署后默认展开并保留目标 deployment 与 podName", async () => {
    const user = userEvent.setup();
    const defaultDep = create(ApplicationDeploymentSchema, {
      id: "dep-1",
      workspaceId: "w1",
      applicationId: "a1",
      environmentId: "env-1",
      environmentSlug: "prod",
      clusterId: "c1",
      clusterName: "prod-k3s",
      slug: "default",
      name: "默认部署",
      observedState: "RUNNING",
      desiredReplicas: 3,
      readyReplicas: 3,
      servingReleaseId: "rel-1",
    });
    const canaryDep = create(ApplicationDeploymentSchema, {
      id: "dep-2",
      workspaceId: "w1",
      applicationId: "a1",
      environmentId: "env-1",
      environmentSlug: "prod",
      clusterId: "c2",
      clusterName: "canary-k3s",
      slug: "canary",
      name: "金丝雀",
      observedState: "RUNNING",
      desiredReplicas: 1,
      readyReplicas: 1,
      servingReleaseId: "rel-2",
    });
    const defaultPods = [makePod("default-pod-0"), makePod("default-pod-1"), makePod("default-pod-2")];
    const canaryPods = [makePod("canary-pod-0", { podIp: "10.42.9.10" }), makePod("canary-pod-1", { podIp: "10.42.9.11" })];
    const calls = mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 3, readyReplicas: 3 }),
      GetApplication: () =>
        create(GetApplicationResponseSchema, {
          application: {
            id: "a1",
            workspaceId: "w1",
            name: "a1",
            status: "ACTIVE",
            revision: 3n,
            capabilities: ["application:read", "deployment:read", "deployment:write", "runtime:read", "logs:read"],
          },
        }),
      ListApplicationEnvironments: () =>
        create(ListApplicationEnvironmentsResponseSchema, {
          environments: [{ environmentId: "env-1", environmentSlug: "prod", environmentName: "生产环境", status: "ACTIVE", isDefault: true }],
        }),
      ListApplicationDeployments: () => create(ListApplicationDeploymentsResponseSchema, { deployments: [defaultDep, canaryDep] }),
      GetRuntimeStatus: (message) =>
        create(GetRuntimeStatusResponseSchema, {
          status: {
            workspaceId: "w1",
            applicationId: "a1",
            generation: 2n,
            desiredState: "RUN",
            observedState: "RUNNING",
            servingReleaseId: message.deploymentName === "canary" ? "rel-2" : "rel-1",
            observedGeneration: 2n,
            desiredReplicas: message.deploymentName === "canary" ? 1 : 3,
            readyReplicas: message.deploymentName === "canary" ? 1 : 3,
          },
        }),
      ListRuntimePods: (message) =>
        create(ListRuntimePodsResponseSchema, {
          pods: message.deploymentName === "canary" ? canaryPods : defaultPods,
        }),
      GetRuntimeLogs: (message) =>
        makeLogsResponse({
          content: encoder.encode(`2026-12-25T12:00:01Z log for ${message.podName}\n`),
          podName: String(message.podName),
          pods: message.deploymentName === "canary" ? canaryPods : defaultPods,
        }),
      RestartRuntimePod: (message) =>
        create(RestartRuntimePodResponseSchema, {
          podName: String(message.podName),
          podUid: String(message.podUid),
        }),
    });

    const switcher = await screen.findByRole("combobox", { name: "切换部署实例" });
    await user.click(switcher);
    await user.click(await screen.findByRole("option", { name: /金丝雀 \(canary\)/ }));
    const canaryPodRow = (await screen.findByText("canary-pod-1")).closest("tr") as HTMLElement;
    await user.click(within(canaryPodRow).getByRole("button", { name: "日志" }));

    expect(await screen.findByText("log for canary-pod-1")).toBeTruthy();
    expect(
      calls.GetRuntimeLogs?.some((m) => m.deploymentName === "canary" && m.podName === "canary-pod-1"),
    ).toBe(true);

    // Per-deployment singleReplicaRisk: canary has 1 replica even though default has 3.
    const canaryPod0Row = (await screen.findByText("canary-pod-0")).closest("tr") as HTMLElement;
    await user.click(within(canaryPod0Row).getByRole("button", { name: "更多操作：canary-pod-0" }));
    await user.click(await screen.findByRole("menuitem", { name: "重建实例" }));
    const dialog = await screen.findByRole("dialog");
    expect(dialog.textContent).toContain("短暂中断");
    await user.click(within(dialog).getByRole("button", { name: "确认重建" }));
    await waitFor(() =>
      expect(calls.RestartRuntimePod?.[0]).toMatchObject({ deploymentName: "canary", podName: "canary-pod-0" }),
    );
  });

  it("三实例场景聚焦单个 Pod 后再勾选第二个 Pod，稳定保持 2/3 对比集合", async () => {
    const user = userEvent.setup();
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    const pods = [
      makePod("api-alpha", { podIp: "10.42.0.11" }),
      makePod("api-beta", { podIp: "10.42.0.12" }),
      makePod("api-gamma", { podIp: "10.42.0.13" }),
    ];
    const samples = [
      makeSample("a1", "2026-11-10T09:00:10Z", 100_000_000n, 1000n, 64n * 1024n * 1024n, { podUid: "uid-api-alpha" }),
      makeSample("b1", "2026-11-10T09:00:10Z", 120_000_000n, 1000n, 72n * 1024n * 1024n, { podUid: "uid-api-beta" }),
      makeSample("g1", "2026-11-10T09:00:10Z", 150_000_000n, 1000n, 80n * 1024n * 1024n, { podUid: "uid-api-gamma" }),
      makeSample("a2", "2026-11-10T09:00:40Z", 140_000_000n, 1000n, 68n * 1024n * 1024n, { podUid: "uid-api-alpha" }),
      makeSample("b2", "2026-11-10T09:00:40Z", 160_000_000n, 1000n, 76n * 1024n * 1024n, { podUid: "uid-api-beta" }),
      makeSample("g2", "2026-11-10T09:00:40Z", 190_000_000n, 1000n, 88n * 1024n * 1024n, { podUid: "uid-api-gamma" }),
    ];
    mount({
      ...baseHandlers("RUNNING", { desiredReplicas: 3, readyReplicas: 3 }),
      ListRuntimePods: () => create(ListRuntimePodsResponseSchema, { pods }),
      GetRuntimeMetrics: () => create(GetRuntimeMetricsResponseSchema, { samples }),
    });

    const podTable = await screen.findByRole("table", { name: "运行实例列表" });
    const alphaRow = within(podTable).getByText("api-alpha").closest("tr") as HTMLElement;
    await user.click(within(alphaRow).getByRole("button", { name: "监控" }));
    const section = await screen.findByRole("region", { name: "基础监控" });
    expect(section.textContent).toContain("已选中 1 / 3 个实例进行对比");

    const filterGroup = within(section).getByRole("group", { name: "对比实例筛选" });
    await user.click(within(filterGroup).getByRole("button", { name: "api-beta" }));
    expect(section.textContent).toContain("已选中 2 / 3 个实例进行对比");
    const cpuTable = within(section).getByRole("table", { name: "CPU 使用量实例统计" });
    expect(cpuTable.textContent).toContain("api-alpha");
    expect(cpuTable.textContent).toContain("api-beta");
    expect(cpuTable.textContent).not.toContain("api-gamma");
  });
});

describe("多副本状态与 buildTerminalUrl", () => {
  it("期望 3 副本全部就绪时展示副本 3 / 3，部分就绪降级警告色，停止展示 0 / 0", async () => {
    mount({ ...baseHandlers("RUNNING", { desiredReplicas: 3, readyReplicas: 3 }) });
    const badge = await screen.findByText("副本 3 / 3");
    expect(badge.parentElement?.className).toContain("text-success");

    cleanup();
    mount({ ...baseHandlers("RUNNING", { desiredReplicas: 3, readyReplicas: 2 }) });
    const warnBadge = await screen.findByText("副本 2 / 3");
    expect(warnBadge.parentElement?.className).toContain("text-warning");

    cleanup();
    mount({ ...baseHandlers("STOPPED") });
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
});
