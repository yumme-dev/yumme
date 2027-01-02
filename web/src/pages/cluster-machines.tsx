import { useEffect, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { RefreshCw } from "lucide-react";
import {
  CartesianGrid,
  Line,
  LineChart,
  XAxis,
  YAxis,
} from "recharts";
import type { TooltipValueType } from "recharts";
import { InventoryService, type ClusterMachine, type ClusterMachineUsage } from "../gen/platform/v1/inventory_pb";
import { formatRelativeTime } from "../lib/format";
import { errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import { clusterMachineBuildRoleMeta } from "../lib/status";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import {
  ChartContainer,
  ChartLegend,
  ChartLegendContent,
  ChartTooltip,
  ChartTooltipContent,
  type ChartConfig,
} from "../components/ui/chart";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Switch } from "../components/ui/switch";
import { DataTable, Notice, QueryState } from "../components/console-kit";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge, StatusFromMeta } from "../components/status-badge";

// Manual concurrency ceiling mirrors the server-side buildconcurrency cap (1-32).
const MANUAL_CONCURRENCY_MAX = 32;

type BuildConfigDraft = {
  machine: ClusterMachine;
  role: string;
  mode: string;
  manual: string;
  error: string;
};

function formatNodeCapacity(cpuMillis: bigint, memoryMib: bigint): string {
  const parts: string[] = [];
  if (cpuMillis > 0n) {
    const cores = Number(cpuMillis) / 1000;
    parts.push(`${Number.isInteger(cores) ? cores : cores.toFixed(1)}C`);
  }
  if (memoryMib > 0n) {
    const gib = Number(memoryMib) / 1024;
    parts.push(gib >= 1 ? `${gib >= 10 ? gib.toFixed(0) : gib.toFixed(1)} GiB` : `${memoryMib.toString()} MiB`);
  }
  return parts.length > 0 ? parts.join(" / ") : "—";
}

// Formats a byte count for cache prune feedback, using binary units (1 KB = 1024 B).
function formatBytes(bytes: bigint): string {
  if (bytes <= 0n) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let value = Number(bytes);
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit += 1;
  }
  // Trim the trailing ".0" so whole values read as "1 MB" instead of "1.0 MB".
  const text = unit === 0 ? String(value) : value.toFixed(1).replace(/\.0$/, "");
  return `${text} ${units[unit]}`;
}

// Returns the parsed manual concurrency, or -1 when the value is not an integer in [1, 32].
function parseManualConcurrency(value: string): number {
  if (!/^\d+$/.test(value.trim())) return -1;
  const parsed = Number(value.trim());
  return parsed >= 1 && parsed <= MANUAL_CONCURRENCY_MAX ? parsed : -1;
}

const METRICS_WINDOWS = ["1h", "6h", "24h", "7d"] as const;
type MetricsWindow = (typeof METRICS_WINDOWS)[number];

const UTILIZATION_CHART_CONFIG = {
  cpu: { label: "CPU", color: "var(--chart-1)" },
  memory: { label: "内存", color: "var(--chart-2)" },
  disk: { label: "磁盘", color: "var(--chart-3)" },
} satisfies ChartConfig;

const NETWORK_CHART_CONFIG = {
  rxKB: { label: "RX (KB/s)", color: "var(--chart-6)" },
  txKB: { label: "TX (KB/s)", color: "var(--chart-4)" },
} satisfies ChartConfig;

function formatChartMetricValue(value: TooltipValueType | undefined, unit: string): string {
  const numeric = typeof value === "number" ? value : Number(value);
  if (Number.isFinite(numeric)) {
    return `${numeric.toFixed(1)}${unit}`;
  }
  return value === undefined ? "—" : String(value);
}

function renderMetricTooltipRow(
  value: TooltipValueType | undefined,
  color: string | undefined,
  label: string,
  unit: string,
) {
  return (
    <>
      <span
        className="h-2.5 w-2.5 shrink-0 rounded-[2px]"
        style={color ? { backgroundColor: color } : undefined}
        aria-hidden="true"
      />
      <div className="flex flex-1 items-center justify-between gap-4 leading-none">
        <span className="text-muted-foreground">{label}</span>
        <span className="font-mono font-medium tabular-nums text-popover-foreground">
          {formatChartMetricValue(value, unit)}
        </span>
      </div>
    </>
  );
}

function WorkerObservedAt({ value }: { value: string }) {
  const rel = formatRelativeTime(value, { clampFuture: true });
  return (
    <p className="mt-0.5 text-xs text-muted-foreground">
      {rel === "刚刚" ? (
        <>
          worker <RelativeTime value={value} clampFuture />上报
        </>
      ) : (
        <>
          worker 最近上报于 <RelativeTime value={value} clampFuture />
        </>
      )}
    </p>
  );
}

function percentOrNull(used: bigint, capacity: bigint): number | null {
  if (capacity <= 0n) return null;
  return Math.max(0, Math.min(100, (Number(used) / Number(capacity)) * 100));
}

function formatPercent(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) return "—";
  return `${value.toFixed(1)}%`;
}

function formatRate(bytesPerSec: bigint): string {
  return `${formatBytes(bytesPerSec)}/s`;
}

function formatSampleTime(iso: string, window: MetricsWindow): string {
  if (!iso) return "";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  if (window === "7d") {
    return `${String(date.getMonth() + 1).padStart(2, "0")}-${String(date.getDate()).padStart(2, "0")} ${String(date.getHours()).padStart(2, "0")}:00`;
  }
  return `${String(date.getHours()).padStart(2, "0")}:${String(date.getMinutes()).padStart(2, "0")}`;
}

function NodeUtilizationCell({ usage }: { usage?: ClusterMachineUsage }) {
  if (!usage) return <span className="text-xs text-muted-foreground">—</span>;
  const memPct = percentOrNull(usage.memoryUsedBytes, usage.memoryCapacityBytes);
  const diskPct = percentOrNull(usage.diskUsedBytes, usage.diskCapacityBytes);
  return (
    <div className="space-y-0.5 whitespace-nowrap text-xs tabular-nums">
      <p>
        CPU {formatPercent(usage.cpuUtilization)} · 内存 {formatPercent(memPct)}
      </p>
      <p className="text-muted-foreground">
        磁盘 {formatPercent(diskPct)} · RX {formatRate(usage.networkRxBytesPerSec)} / TX {formatRate(usage.networkTxBytesPerSec)}
      </p>
    </div>
  );
}

export function ClusterMachines() {
  const clustersQuery = useRPC(InventoryService.method.listClusters, { limit: 100 });
  const clusters = clustersQuery.data?.clusters ?? [];
  const [selectedClusterId, setSelectedClusterId] = useState<string>("");
  const activeClusterId =
    selectedClusterId && clusters.some((cluster) => cluster.id === selectedClusterId)
      ? selectedClusterId
      : (clusters[0]?.id ?? "");

  const query = useRPC(
    InventoryService.method.listClusterMachines,
    { clusterId: activeClusterId },
    { refetchInterval: 15000 },
  );
  const client = useQueryClient();
  const [draft, setDraft] = useState<BuildConfigDraft>();
  const [submitting, setSubmitting] = useState(false);
  // Capture the cluster and node identity when opening the confirmation.
  const [pruneTarget, setPruneTarget] = useState<{ clusterId: string; machineName: string; nodeUid: string }>();
  const [pruneInvalidated, setPruneInvalidated] = useState(false);
  const [pruneAll, setPruneAll] = useState(false);
  const [pruneSubmitting, setPruneSubmitting] = useState(false);
  const [metricsWindow, setMetricsWindow] = useState<MetricsWindow>("1h");
  const [metricsNodeName, setMetricsNodeName] = useState<string>("");

  const machines = query.data?.machines ?? [];
  const pruneChanged = !!pruneTarget && (pruneTarget.clusterId !== activeClusterId || (!!pruneTarget.machineName && (!pruneTarget.nodeUid || !machines.some((node) => node.name === pruneTarget.machineName && node.uid === pruneTarget.nodeUid))));
  const pruneStale = pruneChanged || pruneInvalidated;
  useEffect(() => {
    if (pruneChanged) setPruneInvalidated(true);
  }, [pruneChanged]);
  const anyBuildkitReady = machines.some((node) => node.buildkitReady);
  const activeMetricsNodeName =
    metricsNodeName && machines.some((node) => node.name === metricsNodeName)
      ? metricsNodeName
      : (machines[0]?.name ?? "");

  const metricsQuery = useRPC(
    InventoryService.method.getClusterNodeMetrics,
    {
      clusterId: activeClusterId,
      machineName: activeMetricsNodeName,
      window: metricsWindow,
    },
    { enabled: Boolean(activeMetricsNodeName) },
  );

  const chartData = (metricsQuery.data?.points ?? []).map((point) => ({
    time: formatSampleTime(point.sampledAt, metricsWindow),
    cpu: Number(point.cpuUtilization.toFixed(1)),
    memory: Number((percentOrNull(point.memoryUsedBytes, point.memoryCapacityBytes) ?? 0).toFixed(1)),
    disk: Number((percentOrNull(point.diskUsedBytes, point.diskCapacityBytes) ?? 0).toFixed(1)),
    rxKB: Number((Number(point.networkRxBytesPerSec) / 1024).toFixed(1)),
    txKB: Number((Number(point.networkTxBytesPerSec) / 1024).toFixed(1)),
  }));

  function openBuildConfig(node: ClusterMachine) {
    setDraft({
      machine: node,
      role: node.buildRole || "NONE",
      // Manual mode only when an override is actually stored; otherwise keep AUTO.
      mode: node.buildConcurrencyOverride > 0 ? "MANUAL" : "AUTO",
      manual: String(
        node.buildConcurrencyOverride > 0 ? node.buildConcurrencyOverride : node.recommendedBuildConcurrency || 1,
      ),
      error: "",
    });
  }

  async function submitBuildConfig() {
    if (!draft || submitting) return;
    const manual = draft.role !== "NONE" && draft.mode === "MANUAL";
    let manualConcurrency = 0;
    if (manual) {
      const parsed = parseManualConcurrency(draft.manual);
      if (parsed < 0) {
        const message = `并发度需为 1～${MANUAL_CONCURRENCY_MAX} 的整数。`;
        setDraft({ ...draft, error: message });
        toast.error(message);
        return;
      }
      manualConcurrency = parsed;
    }
    setSubmitting(true);
    try {
      await platform.inventory.configureClusterMachineBuild({
        clusterId: activeClusterId,
        machineName: draft.machine.name,
        expectedNodeUid: draft.machine.uid,
        buildRole: draft.role,
        // Role NONE ignores concurrency; the server only accepts AUTO there.
        concurrencyMode: manual ? "MANUAL" : "AUTO",
        manualConcurrency,
      });
      toast.success(`已保存「${draft.machine.name}」的构建配置`);
      setDraft(undefined);
      await invalidateMethods(client, ["ListClusterMachines", "ListClusters"]);
    } catch (reason) {
      const message = errorMessage(reason);
      setDraft((current) => (current ? { ...current, error: message } : current));
      toast.error(message);
    } finally {
      setSubmitting(false);
    }
  }

  // Opens the prune confirmation dialog; target "" means all ready BuildKit nodes.
  function openPrune(target: string) {
    setPruneAll(false);
    setPruneInvalidated(false);
    setPruneTarget({ clusterId: activeClusterId, machineName: target, nodeUid: target ? (machines.find((node) => node.name === target)?.uid ?? "") : "" });
  }

  // Runs the BuildKit cache prune for the dialog target and reports the
  // reclaimed space; partial failures stay visible without masking successes.
  async function submitPruneCache() {
    if (pruneTarget === undefined || pruneSubmitting || pruneStale) return;
    setPruneSubmitting(true);
    try {
      const response = await platform.inventory.pruneBuildCache({
        clusterId: pruneTarget.clusterId,
        machineName: pruneTarget.machineName,
        expectedNodeUid: pruneTarget.nodeUid,
        all: pruneAll,
      });
      const succeeded = response.results.filter((target) => target.ok);
      const failed = response.results.filter((target) => !target.ok);
      toast.success(`缓存清理完成：${succeeded.length} 个构建节点成功，共释放 ${formatBytes(response.totalReclaimedBytes)}`);
      if (failed.length > 0) {
        toast.warning(
          `有 ${failed.length} 个构建节点清理失败：${failed
            .map((target) => `${target.machineName}（${target.message || "原因未知"}）`)
            .join("、")}`,
        );
      }
      setPruneTarget(undefined);
    } catch (reason) {
      toast.error(errorMessage(reason));
    } finally {
      setPruneSubmitting(false);
    }
  }

  return (
    <section className="section space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="section-title">集群节点</h3>
          {query.data?.observedAt && <WorkerObservedAt value={query.data.observedAt} />}
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {clusters.length > 0 && (
            <div className="w-48">
              <Select value={activeClusterId} onValueChange={setSelectedClusterId}>
                <SelectTrigger aria-label="选择集群">
                  <SelectValue placeholder="选择集群" />
                </SelectTrigger>
                <SelectContent>
                  {clusters.map((cluster) => (
                    <SelectItem key={cluster.id} value={cluster.id}>
                      {cluster.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          )}
          <Button size="sm" variant="outline" disabled={!anyBuildkitReady} onClick={() => openPrune("")}>
            清理全部构建缓存
          </Button>
          <Button size="sm" variant="outline" disabled={query.isFetching} onClick={() => void query.refetch()}>
            <RefreshCw className={query.isFetching ? "animate-spin" : ""} />
            刷新机器清单
          </Button>
        </div>
      </div>
      <QueryState query={query} fallback={<TableSkeleton rows={2} cols={6} />}>
        {query.data?.reason ? (
          <Notice>
            {query.data.reason.replace(/平台运行节点/g, "集群").replace("请先配置集群。", "请先在上方登记集群并完成 worker 注册连接。")}
          </Notice>
        ) : (
          <>
            {query.data?.truncated && <Notice tone="warning">集群节点超过单次上报上限，当前显示前 256 台。</Notice>}
            <DataTable
              rows={machines}
              label="集群节点清单"
              columns={[
                {
                  id: "name",
                  title: "机器",
                  headerClassName: "px-3",
                  className: "min-w-[11rem] whitespace-nowrap px-3",
                  cell: (node) => <span className="whitespace-nowrap font-medium">{node.name}</span>,
                },
                {
                  id: "platform",
                  title: "系统与架构",
                  headerClassName: "px-3",
                  className: "whitespace-nowrap px-3",
                  cell: (node) => <code className="inline-code whitespace-nowrap">{node.os}/{node.arch}</code>,
                },
                {
                  id: "capacity",
                  title: "规格",
                  headerClassName: "px-3",
                  className: "whitespace-nowrap px-3",
                  cell: (node) => <span className="whitespace-nowrap text-xs tabular-nums">{formatNodeCapacity(node.cpuMillis, node.memoryMib)}</span>,
                },
                {
                  id: "usage",
                  title: "实时占用",
                  headerClassName: "px-3",
                  className: "whitespace-nowrap px-3",
                  cell: (node) => <NodeUtilizationCell usage={node.usage} />,
                },
                {
                  id: "kubelet",
                  title: "Kubelet 版本",
                  headerClassName: "px-3",
                  className: "whitespace-nowrap px-3",
                  cell: (node) => <span className="whitespace-nowrap text-xs tabular-nums">{node.kubeletVersion || "—"}</span>,
                },
                {
                  id: "ready",
                  title: "就绪状态",
                  headerClassName: "px-3",
                  className: "whitespace-nowrap px-3",
                  cell: (node) => <StatusBadge label={node.ready ? "就绪" : "未就绪"} tone={node.ready ? "success" : "warning"} />,
                },
                {
                  id: "schedule",
                  title: "调度状态",
                  headerClassName: "px-3",
                  className: "whitespace-nowrap px-3",
                  cell: (node) => (
                    <StatusBadge
                      label={node.schedulable ? "可调度" : "已封锁"}
                      tone={node.schedulable ? "success" : "warning"}
                    />
                  ),
                },
                {
                  id: "buildRole",
                  title: "构建角色",
                  headerClassName: "px-3",
                  className: "whitespace-nowrap px-3",
                  cell: (node) => {
                    const participates = node.buildRole !== "NONE";
                    return (
                      <div className="flex flex-col items-start gap-1 whitespace-nowrap">
                        <StatusFromMeta meta={clusterMachineBuildRoleMeta(node.buildRole)} />
                        {participates && (
                          <StatusBadge
                            label={node.buildkitReady ? "BuildKit 就绪" : "BuildKit 启动中"}
                            tone={node.buildkitReady ? "success" : "info"}
                            pulse={!node.buildkitReady}
                          />
                        )}
                      </div>
                    );
                  },
                },
                {
                  id: "buildConcurrency",
                  title: "构建并发",
                  headerClassName: "px-3",
                  className: "whitespace-nowrap px-3",
                  cell: (node) => {
                    if (node.buildRole === "NONE") return <span className="text-xs text-muted-foreground">—</span>;
                    const manual = node.buildConcurrencyOverride > 0;
                    return (
                      <div className="space-y-1 whitespace-nowrap">
                        <div className="flex flex-nowrap items-center gap-1.5 text-xs">
                          <span className="font-medium tabular-nums">{node.activeBuilds}/{node.effectiveBuildConcurrency}</span>
                          <Badge variant="outline" className="font-normal">{manual ? "手动" : "自动"}</Badge>
                        </div>
                        {manual && (
                          <p className="text-[11px] text-muted-foreground">平台建议并发 {node.recommendedBuildConcurrency}</p>
                        )}
                      </div>
                    );
                  },
                },
                {
                  id: "buildConfig",
                  title: "操作",
                  headerClassName: "px-3 text-right",
                  className: "whitespace-nowrap px-3 text-right",
                  cell: (node) => (
                    <div className="flex flex-nowrap items-center justify-end gap-1.5 whitespace-nowrap">
                      <Button variant="outline" size="sm" onClick={() => openBuildConfig(node)}>
                        配置构建
                      </Button>
                      {node.buildkitReady && (
                        <Button variant="outline" size="sm" onClick={() => openPrune(node.name)}>
                          清理缓存
                        </Button>
                      )}
                    </div>
                  ),
                },
              ]}
            />
            <div className="space-y-3 rounded-lg border bg-card p-4">
              <div className="flex flex-wrap items-center justify-between gap-3">
                <div>
                  <h4 className="text-sm font-medium">节点监控趋势</h4>
                  <p className="text-xs text-muted-foreground">展示 CPU、内存、磁盘利用率与网络吞吐变化曲线。</p>
                </div>
                <div className="flex flex-wrap items-center gap-2">
                  {machines.length > 0 && (
                    <div className="w-44">
                      <Select value={activeMetricsNodeName} onValueChange={setMetricsNodeName}>
                        <SelectTrigger aria-label="监控节点">
                          <SelectValue placeholder="选择节点" />
                        </SelectTrigger>
                        <SelectContent>
                          {machines.map((node) => (
                            <SelectItem key={node.uid || node.name} value={node.name}>
                              {node.name}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                  )}
                  <div className="flex items-center gap-1" role="group" aria-label="监控时间范围">
                    {METRICS_WINDOWS.map((window) => (
                      <Button
                        key={window}
                        size="sm"
                        variant={metricsWindow === window ? "default" : "outline"}
                        onClick={() => setMetricsWindow(window)}
                      >
                        {window}
                      </Button>
                    ))}
                  </div>
                </div>
              </div>
              {!activeMetricsNodeName ? (
                <p className="py-6 text-center text-xs text-muted-foreground">暂无可用节点。</p>
              ) : metricsQuery.isLoading ? (
                <p className="py-6 text-center text-xs text-muted-foreground">正在加载监控趋势…</p>
              ) : chartData.length === 0 ? (
                <p className="py-6 text-center text-xs text-muted-foreground">当前时间范围暂无监控采样数据。</p>
              ) : (
                <div className="grid gap-4 lg:grid-cols-2">
                  <div className="space-y-2" data-chart-panel="utilization">
                    <p className="text-xs font-medium text-muted-foreground">CPU / 内存 / 磁盘利用率（%）</p>
                    <ChartContainer config={UTILIZATION_CHART_CONFIG} className="aspect-auto h-56 w-full">
                      <LineChart data={chartData} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
                        <CartesianGrid vertical={false} stroke="var(--border)" strokeDasharray="3 3" />
                        <XAxis
                          dataKey="time"
                          tickLine={false}
                          axisLine={false}
                          tickMargin={6}
                          tick={{ fontSize: 11 }}
                        />
                        <YAxis
                          domain={[0, 100]}
                          tickLine={false}
                          axisLine={false}
                          tickMargin={4}
                          tick={{ fontSize: 11 }}
                          unit="%"
                        />
                        <ChartTooltip
                          cursor={{ stroke: "var(--border-strong)" }}
                          content={
                            <ChartTooltipContent
                              className="min-w-[9.5rem]"
                              labelClassName="font-mono tabular-nums"
                              formatter={(value, name, item) =>
                                renderMetricTooltipRow(
                                  value,
                                  item.color,
                                  UTILIZATION_CHART_CONFIG[name as keyof typeof UTILIZATION_CHART_CONFIG]?.label ?? String(name),
                                  "%",
                                )
                              }
                            />
                          }
                        />
                        <ChartLegend content={<ChartLegendContent />} />
                        <Line type="monotone" dataKey="cpu" name="cpu" stroke="var(--color-cpu)" strokeWidth={2} dot={false} />
                        <Line type="monotone" dataKey="memory" name="memory" stroke="var(--color-memory)" strokeWidth={2} dot={false} />
                        <Line type="monotone" dataKey="disk" name="disk" stroke="var(--color-disk)" strokeWidth={2} dot={false} />
                      </LineChart>
                    </ChartContainer>
                  </div>
                  <div className="space-y-2" data-chart-panel="network">
                    <p className="text-xs font-medium text-muted-foreground">网络吞吐（KB/s）</p>
                    <ChartContainer config={NETWORK_CHART_CONFIG} className="aspect-auto h-56 w-full">
                      <LineChart data={chartData} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
                        <CartesianGrid vertical={false} stroke="var(--border)" strokeDasharray="3 3" />
                        <XAxis
                          dataKey="time"
                          tickLine={false}
                          axisLine={false}
                          tickMargin={6}
                          tick={{ fontSize: 11 }}
                        />
                        <YAxis
                          tickLine={false}
                          axisLine={false}
                          tickMargin={4}
                          tick={{ fontSize: 11 }}
                        />
                        <ChartTooltip
                          cursor={{ stroke: "var(--border-strong)" }}
                          content={
                            <ChartTooltipContent
                              className="min-w-[10.5rem]"
                              labelClassName="font-mono tabular-nums"
                              formatter={(value, name, item) =>
                                renderMetricTooltipRow(
                                  value,
                                  item.color,
                                  NETWORK_CHART_CONFIG[name as keyof typeof NETWORK_CHART_CONFIG]?.label ?? String(name),
                                  " KB/s",
                                )
                              }
                            />
                          }
                        />
                        <ChartLegend content={<ChartLegendContent />} />
                        <Line type="monotone" dataKey="rxKB" name="rxKB" stroke="var(--color-rxKB)" strokeWidth={2} dot={false} />
                        <Line type="monotone" dataKey="txKB" name="txKB" stroke="var(--color-txKB)" strokeWidth={2} dot={false} />
                      </LineChart>
                    </ChartContainer>
                  </div>
                </div>
              )}
            </div>
          </>
        )}
      </QueryState>

      <Dialog open={draft !== undefined} onOpenChange={(open) => !open && setDraft(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-md">
          <DialogHeader>
            <DialogTitle>配置构建节点 · {draft?.machine.name}</DialogTitle>
            <DialogDescription>
              构建角色决定该机器是否参与镜像构建；并发变更推送给 worker 后，在其下次心跳生效。
            </DialogDescription>
          </DialogHeader>
          {draft && (
            <BuildConfigFields
              draft={draft}
              submitting={submitting}
              onChange={setDraft}
              onCancel={() => setDraft(undefined)}
              onSubmit={() => void submitBuildConfig()}
            />
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={pruneTarget !== undefined} onOpenChange={(open) => !open && setPruneTarget(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-md">
          <DialogHeader>
            <DialogTitle>清理构建缓存 · {pruneTarget?.machineName === "" ? "全部就绪构建节点" : pruneTarget?.machineName}</DialogTitle>
            <DialogDescription>
              通过 buildctl prune 释放不再被引用的 BuildKit 层缓存，不会中断正在运行的应用。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <label className="flex cursor-pointer items-start gap-2.5 text-sm">
              <Switch
                checked={pruneAll}
                onCheckedChange={setPruneAll}
                aria-label="彻底清理全部未使用缓存（--all）"
                className="mt-0.5"
              />
              <span className="min-w-0">
                <span className="font-medium">彻底清理全部未使用缓存（--all）</span>
                <span className="mt-0.5 block text-xs leading-relaxed text-muted-foreground">
                  默认关闭；开启后将清空所有未被当前构建占用的缓存层，下次构建会重新拉取基础层。
                </span>
              </span>
            </label>
            <DialogFooter className="gap-2">
              <Button variant="outline" disabled={pruneSubmitting} onClick={() => setPruneTarget(undefined)}>
                取消
              </Button>
              {pruneStale && <p role="alert">目标节点或集群已变化，请关闭后重新确认。</p>}
              <Button disabled={pruneSubmitting || pruneStale} onClick={() => void submitPruneCache()}>
                {pruneSubmitting ? "正在清理…" : "确认清理"}
              </Button>
            </DialogFooter>
          </div>
        </DialogContent>
      </Dialog>
    </section>
  );
}

// Form body of the build configuration dialog; kept separate from the page
// component so state wiring stays readable.
function BuildConfigFields({
  draft,
  submitting,
  onChange,
  onCancel,
  onSubmit,
}: {
  draft: BuildConfigDraft;
  submitting: boolean;
  onChange: (next: BuildConfigDraft) => void;
  onCancel: () => void;
  onSubmit: () => void;
}) {
  const [manualTouched, setManualTouched] = useState(false);
  const manualInvalid = draft.role !== "NONE" && draft.mode === "MANUAL" && parseManualConcurrency(draft.manual) < 0;
  const showManualError = manualInvalid && manualTouched;
  return (
    <div className="space-y-4">
      <div className="space-y-1.5">
        <Label htmlFor="build-role">构建角色</Label>
        <Select value={draft.role} onValueChange={(role) => onChange({ ...draft, role, error: "" })}>
          <SelectTrigger id="build-role" aria-label="构建角色">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="NONE">仅运行应用（不参与构建）</SelectItem>
            <SelectItem value="SHARED">混合节点（运行应用并参与构建）</SelectItem>
            <SelectItem value="DEDICATED">专用构建节点（加污点隔离，仅跑构建）</SelectItem>
          </SelectContent>
        </Select>
      </div>
      {draft.role !== "NONE" && (
        <>
          <div className="space-y-1.5">
            <Label htmlFor="build-concurrency-mode">并发模式</Label>
            <Select value={draft.mode} onValueChange={(mode) => onChange({ ...draft, mode, error: "" })}>
              <SelectTrigger id="build-concurrency-mode" aria-label="并发模式">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="AUTO">
                  自动推算（推荐：{draft.machine.recommendedBuildConcurrency || 1} 并发）
                </SelectItem>
                <SelectItem value="MANUAL">手动指定并发度</SelectItem>
              </SelectContent>
            </Select>
          </div>
          {draft.mode === "MANUAL" && (
            <div className="space-y-1.5">
              <div className="flex items-center gap-0.5">
                <Label htmlFor="build-manual-concurrency">构建并发度</Label>
                <span className="text-sm leading-none text-destructive" aria-hidden="true">
                  *
                </span>
              </div>
              <Input
                id="build-manual-concurrency"
                type="number"
                min={1}
                max={MANUAL_CONCURRENCY_MAX}
                value={draft.manual}
                aria-required="true"
                aria-invalid={showManualError}
                aria-describedby="build-manual-concurrency-hint"
                onBlur={() => setManualTouched(true)}
                onChange={(event) =>
                  onChange({
                    ...draft,
                    manual: event.target.value,
                    error: "",
                  })
                }
              />
              {showManualError ? (
                <p id="build-manual-concurrency-hint" role="alert" className="text-xs text-destructive">
                  请输入 1～{MANUAL_CONCURRENCY_MAX} 的整数（留空或超出范围均无法保存）；如需自动推荐请切回「自动推算」。
                </p>
              ) : (
                <p id="build-manual-concurrency-hint" className="text-xs text-muted-foreground">
                  1～{MANUAL_CONCURRENCY_MAX} 的整数；手动并发会覆盖平台按机器规格推算的建议值。
                </p>
              )}
            </div>
          )}
        </>
      )}
      {draft.error && <Notice tone="error">{draft.error}</Notice>}
      <DialogFooter className="gap-2">
        <Button variant="outline" disabled={submitting} onClick={onCancel}>
          取消
        </Button>
        <Button disabled={submitting || manualInvalid} onClick={onSubmit}>
          {submitting ? "正在保存…" : "保存构建配置"}
        </Button>
      </DialogFooter>
    </div>
  );
}
