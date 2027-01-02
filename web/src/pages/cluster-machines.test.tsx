import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { toast } from "sonner";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { router } from "../router";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";

// Radix Select opens a focus-trapped portal that deadlocks jsdom 29's focus
// event adjustment (infinite focus ping-pong). Unit tests therefore render a
// plain non-portal stand-in for the shadcn Select so page logic (which values
// flow into the RPC) is exercised deterministically; real popup behavior is
// covered by Playwright E2E.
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

vi.mock("recharts", async () => {
  const React = await import("react");
  type SeriesMeta = { dataKey: string; name?: string; stroke?: string };
  type MockChartState = { data: Record<string, unknown>[]; series: SeriesMeta[] };
  const ChartMockContext = React.createContext<MockChartState>({ data: [], series: [] });
  const passthrough = (name: string) => ({ children }: { children?: ReactNode }) =>
    React.createElement("div", { "data-chart": name }, children);
  const LineChart = ({
    data = [],
    children,
  }: {
    data?: Record<string, unknown>[];
    children?: ReactNode;
  }) => {
    const series: SeriesMeta[] = [];
    React.Children.forEach(children, (child) => {
      if (!React.isValidElement(child)) return;
      const props = child.props as Record<string, unknown>;
      if (typeof props.dataKey === "string" && typeof props.stroke === "string") {
        series.push({
          dataKey: props.dataKey,
          name: typeof props.name === "string" ? props.name : props.dataKey,
          stroke: props.stroke,
        });
      }
    });
    return React.createElement(
      ChartMockContext.Provider,
      { value: { data, series } },
      React.createElement("div", { "data-chart": "LineChart" }, children),
    );
  };
  const Line = ({ dataKey, stroke }: { dataKey?: string; stroke?: string }) =>
    React.createElement("div", { "data-series-key": dataKey, "data-series-stroke": stroke });
  const Tooltip = ({ content }: { content?: ReactNode }) => {
    const state = React.useContext(ChartMockContext);
    if (!content || state.data.length === 0) return null;
    const row = state.data[0]!;
    const payload = state.series.map((item) => ({
      dataKey: item.dataKey,
      name: item.name ?? item.dataKey,
      color: item.stroke,
      value: row[item.dataKey],
      payload: row,
    }));
    const tooltipProps = {
      active: true,
      label: typeof row.time === "string" ? row.time : "",
      payload,
    };
    if (React.isValidElement(content)) {
      return React.cloneElement(content as React.ReactElement<Record<string, unknown>>, tooltipProps);
    }
    return null;
  };
  const Legend = ({ content }: { content?: ReactNode }) => {
    const state = React.useContext(ChartMockContext);
    if (!content || !React.isValidElement(content)) return null;
    const payload = state.series.map((item) => ({
      dataKey: item.dataKey,
      value: item.name ?? item.dataKey,
      color: item.stroke,
    }));
    return React.cloneElement(content as React.ReactElement<Record<string, unknown>>, { payload });
  };
  return {
    ResponsiveContainer: passthrough("ResponsiveContainer"),
    LineChart,
    Line,
    XAxis: () => null,
    YAxis: () => null,
    CartesianGrid: () => null,
    Tooltip,
    Legend,
  };
});

type Message = Record<string, unknown>;
type Handler = (message: Message) => unknown;

// Three machines covering every build role: auto-managed shared slots,
// manually overridden dedicated slots, and a machine that only runs apps.
const machines = [
  {
    uid: "m1",
    name: "shared-node",
    os: "linux",
    arch: "amd64",
    kubeletVersion: "1.30.1",
    ready: true,
    schedulable: true,
    cpuMillis: 4000n,
    memoryMib: 8192n,
    allocatableCpuMillis: 3500n,
    allocatableMemoryMib: 7000n,
    buildRole: "SHARED",
    recommendedBuildConcurrency: 2,
    buildConcurrencyOverride: 0,
    effectiveBuildConcurrency: 2,
    activeBuilds: 1,
    buildkitReady: true,
  },
  {
    uid: "m2",
    name: "dedicated-node",
    os: "linux",
    arch: "arm64",
    kubeletVersion: "1.30.1",
    ready: true,
    schedulable: true,
    cpuMillis: 8000n,
    memoryMib: 16384n,
    allocatableCpuMillis: 7800n,
    allocatableMemoryMib: 15000n,
    buildRole: "DEDICATED",
    recommendedBuildConcurrency: 3,
    buildConcurrencyOverride: 4,
    effectiveBuildConcurrency: 4,
    activeBuilds: 2,
    buildkitReady: true,
  },
  {
    uid: "m3",
    name: "app-node",
    os: "linux",
    arch: "amd64",
    kubeletVersion: "1.30.1",
    ready: true,
    schedulable: true,
    cpuMillis: 2000n,
    memoryMib: 4096n,
    allocatableCpuMillis: 1800n,
    allocatableMemoryMib: 3500n,
    buildRole: "NONE",
    recommendedBuildConcurrency: 0,
    buildConcurrencyOverride: 0,
    effectiveBuildConcurrency: 0,
    activeBuilds: 0,
    buildkitReady: false,
  },
];

function mountClustersPage(handlers: Record<string, Handler> = {}, onClient?: (client: QueryClient) => void) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const calls: Record<string, Message[]> = {};
  const mergedHandlers: Record<string, Handler> = {
    GetClusterNodeMetrics: () => ({ points: [] }),
    ...handlers,
  };
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, message) => {
    const handler = mergedHandlers[method.name];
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
  onClient?.(client);
  client.setQueryData(
    sessionOptions.queryKey,
    create(GetSessionResponseSchema, {
      csrfToken: "csrf",
      user: { id: "1", username: "admin", status: "ACTIVE", instanceAdmin: true, authVersion: 1n },
    }),
  );
  const instance = createRouter({
    routeTree: router.options.routeTree,
    history: createMemoryHistory({ initialEntries: ["/platform/clusters"] }),
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={instance} />
    </QueryClientProvider>,
  );
  return calls;
}

function machineRow(name: string) {
  const table = screen.getByRole("table", { name: "集群节点清单" });
  const cell = within(table).getByText(name);
  return cell.closest("tr")!;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("全局管理 · 集群节点构建角色与并发", () => {
  it("按构建角色展示徽章、BuildKit 就绪与自动/手动并发计数", async () => {
    mountClustersPage({
      ListClusters: () => ({ clusters: [], nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-12T16:00:00Z", machines }),
    });

    await waitFor(() => expect(machineRow("shared-node")).toBeTruthy());

    const sharedRow = machineRow("shared-node");
    expect(within(sharedRow).getByText("混合构建节点")).toBeTruthy();
    expect(within(sharedRow).getByText("BuildKit 就绪")).toBeTruthy();
    expect(within(sharedRow).getByText("1/2")).toBeTruthy();
    expect(within(sharedRow).getByText("自动")).toBeTruthy();
    expect(within(sharedRow).queryByText(/平台建议并发/)).toBeNull();

    const dedicatedRow = machineRow("dedicated-node");
    expect(within(dedicatedRow).getByText("专用构建节点")).toBeTruthy();
    expect(within(dedicatedRow).getByText("BuildKit 就绪")).toBeTruthy();
    expect(within(dedicatedRow).getByText("2/4")).toBeTruthy();
    expect(within(dedicatedRow).getByText("手动")).toBeTruthy();
    expect(within(dedicatedRow).getByText("平台建议并发 3")).toBeTruthy();

    const appRow = machineRow("app-node");
    expect(within(appRow).getByText("仅运行应用")).toBeTruthy();
    expect(within(appRow).queryByText(/BuildKit/)).toBeNull();
    expect(within(appRow).getAllByText("—").length).toBeGreaterThanOrEqual(1);
    expect(within(appRow).queryByRole("button", { name: "配置构建" })).toBeTruthy();
  });

  it("配置构建弹窗支持切换专用角色与手动并发，提交精确载荷并刷新清单", async () => {
    const user = userEvent.setup();
    const calls = mountClustersPage({
      ListClusters: () => ({ clusters: [], nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-12T16:00:00Z", machines }),
      ConfigureClusterMachineBuild: () => ({ machine: machines[0] }),
    });

    await waitFor(() => expect(machineRow("shared-node")).toBeTruthy());
    await user.click(within(machineRow("shared-node")).getByRole("button", { name: "配置构建" }));

    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("配置构建节点 · shared-node")).toBeTruthy();

    // Switch the shared machine to a dedicated build node.
    await user.click(within(dialog).getByRole("combobox", { name: "构建角色" }));
    await user.click(screen.getByRole("option", { name: "专用构建节点（加污点隔离，仅跑构建）" }));

    // Pick manual concurrency and type 4.
    await user.click(within(dialog).getByRole("combobox", { name: "并发模式" }));
    await user.click(screen.getByRole("option", { name: "手动指定并发度" }));
    const manualInput = within(dialog).getByLabelText("构建并发度") as HTMLInputElement;
    expect(manualInput.value).toBe("2");
    await user.clear(manualInput);
    await user.type(manualInput, "4");
    expect((within(dialog).getByRole("button", { name: "保存构建配置" }) as HTMLButtonElement).disabled).toBe(false);

    await user.click(within(dialog).getByRole("button", { name: "保存构建配置" }));

    await waitFor(() => expect(calls.ConfigureClusterMachineBuild).toHaveLength(1));
    expect(calls.ConfigureClusterMachineBuild![0]).toMatchObject({
      machineName: "shared-node",
      buildRole: "DEDICATED",
      concurrencyMode: "MANUAL",
      manualConcurrency: 4,
    });

    // Dialog closes and both machine/node scopes are invalidated (refetch).
    await waitFor(() => expect(screen.queryByText("配置构建节点 · shared-node")).toBeNull());
    await waitFor(() => expect(calls.ListClusterMachines!.length).toBeGreaterThan(1));
  });

  it("超出 1～32 范围的手动并发被禁止提交", async () => {
    const user = userEvent.setup();
    const calls = mountClustersPage({
      ListClusters: () => ({ clusters: [], nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-12T16:00:00Z", machines }),
    });

    await waitFor(() => expect(machineRow("dedicated-node")).toBeTruthy());
    await user.click(within(machineRow("dedicated-node")).getByRole("button", { name: "配置构建" }));
    const dialog = await screen.findByRole("dialog");

    // The dedicated machine opens in manual mode with its stored override.
    const manualInput = within(dialog).getByLabelText("构建并发度") as HTMLInputElement;
    expect(manualInput.value).toBe("4");
    await user.clear(manualInput);
    await user.type(manualInput, "40");
    expect((within(dialog).getByRole("button", { name: "保存构建配置" }) as HTMLButtonElement).disabled).toBe(true);

    await user.clear(manualInput);
    await user.type(manualInput, "0");
    expect((within(dialog).getByRole("button", { name: "保存构建配置" }) as HTMLButtonElement).disabled).toBe(true);
    expect(calls.ConfigureClusterMachineBuild).toBeUndefined();

    // Switching role to NONE must unlock submission even if manual input was invalid.
    await user.click(within(dialog).getByRole("combobox", { name: "构建角色" }));
    await user.click(screen.getByRole("option", { name: "仅运行应用（不参与构建）" }));
    expect((within(dialog).getByRole("button", { name: "保存构建配置" }) as HTMLButtonElement).disabled).toBe(false);

    // Clicking Cancel closes the dialog without invoking the RPC.
    await user.click(within(dialog).getByRole("button", { name: "取消" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(calls.ConfigureClusterMachineBuild).toBeUndefined();
  });

  it("切换回仅运行应用时不展示并发设置且提交 AUTO 模式", async () => {
    const user = userEvent.setup();
    const calls = mountClustersPage({
      ListClusters: () => ({ clusters: [], nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-12T16:00:00Z", machines }),
      ConfigureClusterMachineBuild: () => ({ machine: machines[1] }),
    });

    await waitFor(() => expect(machineRow("dedicated-node")).toBeTruthy());
    await user.click(within(machineRow("dedicated-node")).getByRole("button", { name: "配置构建" }));
    const dialog = await screen.findByRole("dialog");

    await user.click(within(dialog).getByRole("combobox", { name: "构建角色" }));
    await user.click(screen.getByRole("option", { name: "仅运行应用（不参与构建）" }));

    // Concurrency controls disappear once the role is NONE.
    expect(within(dialog).queryByRole("combobox", { name: "并发模式" })).toBeNull();
    expect(within(dialog).queryByLabelText("构建并发度")).toBeNull();

    await user.click(within(dialog).getByRole("button", { name: "保存构建配置" }));
    await waitFor(() => expect(calls.ConfigureClusterMachineBuild).toHaveLength(1));
    expect(calls.ConfigureClusterMachineBuild![0]).toMatchObject({
      machineName: "dedicated-node",
      buildRole: "NONE",
      concurrencyMode: "AUTO",
      manualConcurrency: 0,
    });
  });
});

describe("全局管理 · BuildKit 构建缓存清理", () => {
  it("单机「清理缓存」发送精确载荷并反馈释放空间", async () => {
    const successSpy = vi.spyOn(toast, "success");
    const user = userEvent.setup();
    const calls = mountClustersPage({
      ListClusters: () => ({ clusters: [], nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-12T16:00:00Z", machines }),
      PruneBuildCache: () => ({
        results: [
          { machineName: "shared-node", endpoint: "http://shared-node:9889", ok: true, reclaimedBytes: 1572864n, message: "" },
        ],
        totalReclaimedBytes: 1572864n,
      }),
    });

    await waitFor(() => expect(machineRow("shared-node")).toBeTruthy());
    // Rows without a ready BuildKit expose no prune entry.
    expect(within(machineRow("app-node")).queryByRole("button", { name: "清理缓存" })).toBeNull();

    await user.click(within(machineRow("shared-node")).getByRole("button", { name: "清理缓存" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("清理构建缓存 · shared-node")).toBeTruthy();

    // The --all switch defaults to off.
    const allSwitch = within(dialog).getByRole("switch", { name: "彻底清理全部未使用缓存（--all）" });
    expect(allSwitch.getAttribute("aria-checked")).toBe("false");

    await user.click(within(dialog).getByRole("button", { name: "确认清理" }));
    await waitFor(() => expect(calls.PruneBuildCache).toHaveLength(1));
    expect(calls.PruneBuildCache![0]).toMatchObject({ machineName: "shared-node", all: false });

    // Reclaimed-size feedback mentions the formatted byte total.
    await waitFor(() => expect(successSpy).toHaveBeenCalledWith(expect.stringContaining("1.5 MB")));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("「清理全部构建缓存」支持 --all 开关并广播到全部就绪构建节点", async () => {
    const user = userEvent.setup();
    const calls = mountClustersPage({
      ListClusters: () => ({ clusters: [], nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-12T16:00:00Z", machines }),
      PruneBuildCache: () => ({
        results: [
          { machineName: "shared-node", endpoint: "", ok: true, reclaimedBytes: 0n, message: "" },
          { machineName: "dedicated-node", endpoint: "", ok: true, reclaimedBytes: 0n, message: "" },
        ],
        totalReclaimedBytes: 0n,
      }),
    });

    await waitFor(() => expect(machineRow("shared-node")).toBeTruthy());
    await user.click(screen.getByRole("button", { name: "清理全部构建缓存" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("清理构建缓存 · 全部就绪构建节点")).toBeTruthy();

    await user.click(within(dialog).getByRole("switch", { name: "彻底清理全部未使用缓存（--all）" }));
    expect(
      within(dialog).getByRole("switch", { name: "彻底清理全部未使用缓存（--all）" }).getAttribute("aria-checked"),
    ).toBe("true");

    await user.click(within(dialog).getByRole("button", { name: "确认清理" }));
    await waitFor(() => expect(calls.PruneBuildCache).toHaveLength(1));
    expect(calls.PruneBuildCache![0]).toMatchObject({ machineName: "", all: true });
  });
});

describe("构建缓存清理目标快照", () => {
  it.each(["replacement", "disappeared", "cluster"]) ("刷新后拒绝陈旧目标：%s", async (change) => {
    let currentMachines = machines;
    let clusters = [{ id: "c1", name: "alpha", status: "ACTIVE" }, { id: "c2", name: "beta", status: "ACTIVE" }];
    let client!: QueryClient;
    const calls = mountClustersPage({
      ListClusters: () => ({ clusters }),
      ListClusterMachines: () => ({ machines: currentMachines }),
      PruneBuildCache: () => ({ results: [] }),
    }, (value) => { client = value; });
    const user = userEvent.setup();
    await waitFor(() => expect(machineRow("shared-node")).toBeTruthy());
    await user.click(within(machineRow("shared-node")).getByRole("button", { name: "清理缓存" }));
    if (change === "replacement") currentMachines = machines.map((node) => node.name === "shared-node" ? { ...node, uid: "replacement" } : node);
    if (change === "disappeared") currentMachines = machines.filter((node) => node.name !== "shared-node");
    if (change === "cluster") clusters = clusters.slice(1);
    await client.invalidateQueries();
    const dialog = screen.getByRole("dialog");
    await waitFor(() => expect(within(dialog).getByRole("alert").textContent).toContain("重新确认"));
    expect((within(dialog).getByRole("button", { name: "确认清理" }) as HTMLButtonElement).disabled).toBe(true);
    expect(calls.PruneBuildCache ?? []).toHaveLength(0);
    currentMachines = machines;
    clusters = [{ id: "c1", name: "alpha", status: "ACTIVE" }, { id: "c2", name: "beta", status: "ACTIVE" }];
    await client.invalidateQueries();
    expect((within(dialog).getByRole("button", { name: "确认清理" }) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe("全局管理 · 多集群切换与节点监控趋势", () => {
  const clusters = [
    { id: "c1", name: "alpha-cluster", workerId: "w1", status: "ACTIVE", capacity: 2, revision: 1n },
    { id: "c2", name: "beta-cluster", workerId: "w2", status: "ACTIVE", capacity: 4, revision: 1n },
  ];
  const usageSample = {
    cpuUtilization: 42.5,
    memoryUsedBytes: 4294967296n,
    memoryCapacityBytes: 8589934592n,
    diskUsedBytes: 21474836480n,
    diskCapacityBytes: 107374182400n,
    networkRxBytesPerSec: 2048n,
    networkTxBytesPerSec: 1024n,
    sampledAt: "2026-12-30T11:00:00Z",
  };

  it("默认选中首个集群，切换集群后将 clusterId 与 expectedNodeUid 透传给各 RPC", async () => {
    const user = userEvent.setup();
    const calls = mountClustersPage({
      ListClusters: () => ({ clusters, nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-30T11:00:00Z", machines }),
      ConfigureClusterMachineBuild: () => ({ machine: machines[0] }),
      PruneBuildCache: () => ({
        results: [{ machineName: "shared-node", endpoint: "", ok: true, reclaimedBytes: 0n, message: "" }],
        totalReclaimedBytes: 0n,
      }),
    });

    await waitFor(() => expect(machineRow("shared-node")).toBeTruthy());
    await user.click(screen.getByRole("combobox", { name: "选择集群" }));
    await user.click(screen.getByRole("option", { name: "beta-cluster" }));

    await waitFor(() =>
      expect(calls.ListClusterMachines?.some((req) => req.clusterId === "c2")).toBe(true),
    );

    await user.click(within(machineRow("shared-node")).getByRole("button", { name: "配置构建" }));
    const configDialog = await screen.findByRole("dialog");
    await user.click(within(configDialog).getByRole("button", { name: "保存构建配置" }));
    await waitFor(() => expect(calls.ConfigureClusterMachineBuild).toHaveLength(1));
    expect(calls.ConfigureClusterMachineBuild![0]).toMatchObject({
      clusterId: "c2",
      machineName: "shared-node",
      expectedNodeUid: "m1",
    });

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await user.click(within(machineRow("shared-node")).getByRole("button", { name: "清理缓存" }));
    const pruneDialog = await screen.findByRole("dialog");
    await user.click(within(pruneDialog).getByRole("button", { name: "确认清理" }));
    await waitFor(() => expect(calls.PruneBuildCache).toHaveLength(1));
    expect(calls.PruneBuildCache![0]).toMatchObject({
      clusterId: "c2",
      machineName: "shared-node",
      expectedNodeUid: "m1",
    });
  });

  it("展示节点实时占用并支持切换 1h/6h/24h/7d 监控时间范围", async () => {
    const user = userEvent.setup();
    const withUsage = machines.map((m, idx) => (idx === 0 ? { ...m, usage: usageSample } : m));
    const calls = mountClustersPage({
      ListClusters: () => ({ clusters, nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-30T11:00:00Z", machines: withUsage }),
      GetClusterNodeMetrics: () => ({ points: [usageSample] }),
    });

    await waitFor(() => expect(machineRow("shared-node")).toBeTruthy());
    const row = machineRow("shared-node");
    expect(within(row).getByText(/CPU 42\.5%/)).toBeTruthy();
    expect(within(row).getByText(/内存 50\.0%/)).toBeTruthy();
    expect(within(row).getByText(/磁盘 20\.0%/)).toBeTruthy();

    expect(await screen.findByText("节点监控趋势")).toBeTruthy();
    expect(screen.getByText("CPU / 内存 / 磁盘利用率（%）")).toBeTruthy();
    expect(screen.getByText("网络吞吐（KB/s）")).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "24h" }));
    await waitFor(() =>
      expect(calls.GetClusterNodeMetrics?.some((req) => req.window === "24h" && req.clusterId === "c1")).toBe(true),
    );
    await user.click(screen.getByRole("button", { name: "7d" }));
    await waitFor(() =>
      expect(calls.GetClusterNodeMetrics?.some((req) => req.window === "7d" && req.clusterId === "c1")).toBe(true),
    );
  });

  it("长连字符主机名、系统架构与实时占用单元格使用防折行样式", async () => {
    const longHost = "k3s-prod-worker-region-01";
    const longMachines = [{ ...machines[0]!, name: longHost, usage: usageSample }];
    mountClustersPage({
      ListClusters: () => ({ clusters, nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: "2026-12-30T11:00:00Z", machines: longMachines }),
      GetClusterNodeMetrics: () => ({ points: [] }),
    });

    await waitFor(() => expect(machineRow(longHost)).toBeTruthy());
    const row = machineRow(longHost);
    const hostEl = within(row).getByText(longHost);
    expect(hostEl.className).toContain("whitespace-nowrap");
    expect(hostEl.className).not.toContain("break-all");
    const platformEl = within(row).getByText("linux/amd64");
    expect(platformEl.className).toContain("whitespace-nowrap");
    const usageCell = within(row).getByText(/CPU 42\.5%/).closest("div")!;
    expect(usageCell.className).toContain("whitespace-nowrap");
  });

  it("节点监控图表 Tooltip 使用语义 popover 样式、无硬编码白底，并展示时间与单位", async () => {
    const withUsage = machines.map((m, idx) => (idx === 0 ? { ...m, usage: usageSample } : m));
    const sampledAt = "2026-12-30T13:04:00Z";
    const sampleDate = new Date(sampledAt);
    const expectedTime = `${String(sampleDate.getHours()).padStart(2, "0")}:${String(sampleDate.getMinutes()).padStart(2, "0")}`;

    mountClustersPage({
      ListClusters: () => ({ clusters, nextCursor: "" }),
      ListClusterMachines: () => ({ observedAt: sampledAt, machines: withUsage }),
      GetClusterNodeMetrics: () => ({ points: [{ ...usageSample, sampledAt }] }),
    });

    await waitFor(() => expect(document.querySelectorAll('[data-slot="chart-tooltip-content"]').length).toBe(2));

    const tooltips = Array.from(document.querySelectorAll('[data-slot="chart-tooltip-content"]')) as HTMLElement[];
    for (const tip of tooltips) {
      expect(tip.className).toContain("bg-popover");
      expect(tip.className).toContain("text-popover-foreground");
      expect(tip.className).toContain("border-border");
      expect(tip.className).not.toContain("bg-white");
      expect(tip.getAttribute("style") ?? "").not.toMatch(/#fff|rgb\(255,\s*255,\s*255\)/i);
      expect(within(tip).getByText(expectedTime)).toBeTruthy();
    }

    const utilTip = tooltips[0]!;
    expect(within(utilTip).getByText("CPU")).toBeTruthy();
    expect(within(utilTip).getByText("42.5%")).toBeTruthy();
    expect(within(utilTip).getByText("内存")).toBeTruthy();
    expect(within(utilTip).getByText("50.0%")).toBeTruthy();
    expect(within(utilTip).getByText("磁盘")).toBeTruthy();
    expect(within(utilTip).getByText("20.0%")).toBeTruthy();

    const netTip = tooltips[1]!;
    expect(within(netTip).getByText("RX (KB/s)")).toBeTruthy();
    expect(within(netTip).getByText("2.0 KB/s")).toBeTruthy();
    expect(within(netTip).getByText("TX (KB/s)")).toBeTruthy();
    expect(within(netTip).getByText("1.0 KB/s")).toBeTruthy();

    // Ensure no chart series line uses hardcoded hex stroke values.
    const seriesEls = Array.from(document.querySelectorAll("[data-series-stroke]"));
    expect(seriesEls.length).toBe(5);
    for (const el of seriesEls) {
      expect(el.getAttribute("data-series-stroke")).toMatch(/^var\(--color-/);
    }
  });

  it("worker 上报时间略超前于本地时钟时显示「worker 刚刚上报」，正常过去时间不受影响", async () => {
    const base = Date.parse("2026-12-30T13:04:00Z");
    vi.spyOn(Date, "now").mockReturnValue(base);

    const cases: Array<{ offsetMs: number; expected: string }> = [
      { offsetMs: 3_000, expected: "worker 刚刚上报" },
      { offsetMs: -30_000, expected: "worker 最近上报于 30 秒前" },
      { offsetMs: -5 * 60_000, expected: "worker 最近上报于 5 分钟前" },
    ];

    for (const tc of cases) {
      const observedAt = new Date(base + tc.offsetMs).toISOString();
      mountClustersPage({
        ListClusters: () => ({ clusters, nextCursor: "" }),
        ListClusterMachines: () => ({ observedAt, machines }),
      });
      await waitFor(() => expect(screen.getByText((_, node) => node?.tagName === "P" && node.textContent === tc.expected)).toBeTruthy());
      expect(screen.queryByText(/秒后/)).toBeNull();
      cleanup();
    }
  });
});
