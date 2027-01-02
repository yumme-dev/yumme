import { useEffect, useId, useMemo, useRef, useState } from "react";
import { AlertCircle, RefreshCw } from "lucide-react";
import { Area, AreaChart, CartesianGrid, Line, LineChart, ReferenceLine, XAxis, YAxis } from "recharts";
import type { RuntimeMetricSample, RuntimePod } from "../gen/platform/v1/deployment_pb";
import { RuntimeConfigService } from "../gen/platform/v1/runtime_config_pb";
import { useApplication, useApplicationDeployment, useApplicationEnvironment } from "../pages/workspaces";
import { can, errorMessage } from "../lib/platform";
import { useRPC } from "../lib/queries";
import {
  buildMetricSeries,
  buildMultiPodMetricSeries,
  formatMib,
  formatMetricClock,
  formatMilliCores,
  metricWindows,
  usePrefersReducedMotion,
  useRuntimeMetrics,
  type MetricPoint,
  type MultiPodMetricField,
  type MultiPodMetricRow,
  type PodMetricStats,
  type PodSeriesDescriptor,
} from "../lib/runtime";
import { ChartContainer, ChartTooltip, type ChartConfig } from "./ui/chart";
import { Tabs, TabsList, TabsTrigger } from "./ui/tabs";
import { Button } from "./ui/button";
import { Switch } from "./ui/switch";
import { Label } from "./ui/label";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "./ui/table";
import { Empty, Loading, Notice } from "./console-kit";

const cpuConfig = { cpu: { label: "CPU", color: "var(--chart-1)" } } satisfies ChartConfig;
const memoryConfig = { memory: { label: "内存", color: "var(--chart-2)" } } satisfies ChartConfig;
const networkIoConfig = {
  rx: { label: "入站 RX", color: "var(--chart-1)" },
  tx: { label: "出站 TX", color: "var(--chart-3)" },
} satisfies ChartConfig;
const diskIoConfig = {
  read: { label: "读取", color: "var(--chart-2)" },
  write: { label: "写入", color: "var(--chart-4)" },
} satisfies ChartConfig;

const KIB = 1024;
const MIB = 1024 * KIB;
const GIB = 1024 * MIB;

const axisMilliCores = (value: number) => (value >= 1000 ? `${(value / 1000).toFixed(1)}核` : `${Math.round(value)}m`);
const axisMib = (value: number) => (value >= 1024 ? `${(value / 1024).toFixed(1)}Gi` : `${Math.round(value)}Mi`);

/** Compact Y-axis tick formatter so byte rates stay single-line at 52px width. */
export function axisBytesPerSec(value: number): string {
  const abs = Math.abs(value);
  if (abs < KIB) return `${Math.round(value)}B/s`;
  if (abs < MIB) return `${Math.round(value / KIB)}K/s`;
  if (abs < GIB) return `${(value / MIB).toFixed(abs >= 100 * MIB ? 0 : 1)}M/s`;
  return `${(value / GIB).toFixed(1)}G/s`;
}

/** Formats a byte-per-second rate using binary IEC units without fabricating values. */
export function formatBytesPerSec(value: number): string {
  const abs = Math.abs(value);
  if (abs < KIB) return `${Math.round(value)} B/s`;
  if (abs < MIB) return `${(value / KIB).toFixed(1)} KiB/s`;
  if (abs < GIB) return `${(value / MIB).toFixed(1)} MiB/s`;
  return `${(value / GIB).toFixed(1)} GiB/s`;
}

export type IoMetricPoint = {
  time: number;
  networkRx: number | null;
  networkTx: number | null;
  diskRead: number | null;
  diskWrite: number | null;
};

type IoBucket = {
  time: number;
  rxSum: number;
  hasRx: boolean;
  txSum: number;
  hasTx: boolean;
  readSum: number;
  hasRead: boolean;
  writeSum: number;
  hasWrite: boolean;
};

/** Aggregates optional per-pod I/O rates per second-bucket, keeping absent metrics as null. */
export function buildIoSeries(samples: readonly RuntimeMetricSample[]): {
  points: IoMetricPoint[];
  hasNetworkSamples: boolean;
  hasDiskSamples: boolean;
} {
  const buckets = new Map<number, IoBucket>();
  for (const sample of samples) {
    const parsed = Date.parse(sample.collectedAt);
    if (Number.isNaN(parsed)) continue;
    const time = Math.floor(parsed / 1000) * 1000;
    let bucket = buckets.get(time);
    if (!bucket) {
      bucket = {
        time,
        rxSum: 0,
        hasRx: false,
        txSum: 0,
        hasTx: false,
        readSum: 0,
        hasRead: false,
        writeSum: 0,
        hasWrite: false,
      };
      buckets.set(time, bucket);
    }
    if (sample.networkRxBytesPerSec !== undefined) {
      bucket.rxSum += Number(sample.networkRxBytesPerSec);
      bucket.hasRx = true;
    }
    if (sample.networkTxBytesPerSec !== undefined) {
      bucket.txSum += Number(sample.networkTxBytesPerSec);
      bucket.hasTx = true;
    }
    if (sample.diskReadBytesPerSec !== undefined) {
      bucket.readSum += Number(sample.diskReadBytesPerSec);
      bucket.hasRead = true;
    }
    if (sample.diskWriteBytesPerSec !== undefined) {
      bucket.writeSum += Number(sample.diskWriteBytesPerSec);
      bucket.hasWrite = true;
    }
  }
  const points: IoMetricPoint[] = [...buckets.values()]
    .sort((a, b) => a.time - b.time)
    .map((bucket) => ({
      time: bucket.time,
      networkRx: bucket.hasRx ? bucket.rxSum : null,
      networkTx: bucket.hasTx ? bucket.txSum : null,
      diskRead: bucket.hasRead ? bucket.readSum : null,
      diskWrite: bucket.hasWrite ? bucket.writeSum : null,
    }));
  return {
    points,
    hasNetworkSamples: points.some((p) => p.networkRx !== null || p.networkTx !== null),
    hasDiskSamples: points.some((p) => p.diskRead !== null || p.diskWrite !== null),
  };
}

function summarizeSeries(values: ReadonlyArray<number | null>): { latest: number | null; peak: number | null } {
  let latest: number | null = null;
  let peak: number | null = null;
  for (const value of values) {
    if (value === null) continue;
    latest = value;
    peak = peak === null ? value : Math.max(peak, value);
  }
  return { latest, peak };
}

type MetricsViewMode = "pods" | "aggregate";

type MultiPodChartSpec = {
  field: MultiPodMetricField;
  title: string;
  subtitle: string;
  emptyText: string;
  axisFormatter: (value: number) => string;
  valueFormatter: (value: number) => string;
  limitValue?: number;
};

// Runtime monitoring workbench: defaults to 6 independent per-pod comparison LineCharts
// (CPU, memory, network RX, network TX, disk read, disk write) and offers a toggle to the
// deployment-wide 4-chart aggregate AreaChart view. Queries deployment-wide samples once
// so toggling pods or switching view modes never triggers extra RPC round-trips.
export function RuntimeMetricsCard({
  pods,
  podColorMap,
  focusedPodUid,
  onFocusedPodUidChange,
  onOpenLogs,
  onOpenTerminal,
  canReadLogs,
  canExec,
}: {
  pods?: readonly RuntimePod[];
  podColorMap?: ReadonlyMap<string, string>;
  focusedPodUid?: string;
  onFocusedPodUidChange?: (uid: string) => void;
  onOpenLogs?: (podName: string) => void;
  onOpenTerminal?: (podName: string) => void;
  canReadLogs?: boolean;
  canExec?: boolean;
} = {}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const [windowMinutes, setWindowMinutes] = useState(60);
  const [viewMode, setViewMode] = useState<MetricsViewMode>("pods");
  // null means all live pods are included; an explicit array keeps the chosen comparison subset.
  const [selectedUids, setSelectedUids] = useState<string[] | null>(() =>
    focusedPodUid ? [focusedPodUid] : null,
  );
  const [showExited, setShowExited] = useState(false);
  const [highlightedUid, setHighlightedUid] = useState<string | null>(null);
  const reduced = usePrefersReducedMotion();
  const gradId = useId().replace(/:/g, "");
  const exitedSwitchId = useId();
  const lastExternalFocusRef = useRef(focusedPodUid);

  // Keep external podUid focus (e.g., a pod row's Metrics button or URL deep-link) synchronized
  // without letting parent echoes overwrite a multi-pod comparison subset.
  useEffect(() => {
    if (focusedPodUid === undefined || focusedPodUid === lastExternalFocusRef.current) return;
    lastExternalFocusRef.current = focusedPodUid;
    if (focusedPodUid) {
      setSelectedUids([focusedPodUid]);
      setViewMode("pods");
    } else {
      setSelectedUids(null);
    }
  }, [focusedPodUid]);

  const query = useRuntimeMetrics(
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      podUid: "",
      windowMinutes,
    },
    { refetchInterval: 30_000 },
  );
  const configQuery = useRPC(
    RuntimeConfigService.method.getRuntimeConfig,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: can(app, "config:read") },
  );
  const limits = configQuery.data?.config?.resources;
  const cpuLimit = limits ? Number(limits.cpuLimitMilli) : 0;
  const memLimit = limits ? Number(limits.memoryLimitMib) : 0;

  const samples = query.data?.samples ?? [];
  const livePods = useMemo(() => (pods ?? []).filter((pod) => pod.uid), [pods]);
  const multi = useMemo(
    () => buildMultiPodMetricSeries(samples, livePods, podColorMap),
    [samples, livePods, podColorMap],
  );
  const liveDescriptors = useMemo(
    () => multi.descriptors.filter((desc) => desc.isLive),
    [multi.descriptors],
  );
  const exitedDescriptors = useMemo(
    () => multi.descriptors.filter((desc) => !desc.isLive),
    [multi.descriptors],
  );

  // If the user focused an exited pod via URL, reveal exited series so its data stays visible.
  const includeExited = showExited || Boolean(focusedPodUid && exitedDescriptors.some((d) => d.uid === focusedPodUid));
  const candidateDescriptors = useMemo(
    () => (includeExited ? [...liveDescriptors, ...exitedDescriptors] : liveDescriptors.length > 0 ? liveDescriptors : exitedDescriptors),
    [includeExited, liveDescriptors, exitedDescriptors],
  );

  // Resolve the plotted pod descriptors against selectedUids (falling back to all candidates when none match).
  const activeDescriptors = useMemo(() => {
    if (selectedUids === null) return candidateDescriptors;
    const filtered = candidateDescriptors.filter((desc) => selectedUids.includes(desc.uid));
    return filtered.length > 0 ? filtered : candidateDescriptors;
  }, [candidateDescriptors, selectedUids]);

  const activeUidSet = useMemo(() => new Set(activeDescriptors.map((d) => d.uid)), [activeDescriptors]);
  const isSubsetSelected =
    selectedUids !== null &&
    candidateDescriptors.length > 1 &&
    activeDescriptors.length < candidateDescriptors.length;

  const chartConfig = useMemo<ChartConfig>(() => {
    const cfg: ChartConfig = {};
    for (const desc of activeDescriptors) {
      cfg[desc.key] = { label: desc.label, color: desc.color };
    }
    return cfg;
  }, [activeDescriptors]);

  function togglePodChip(uid: string) {
    const base = selectedUids === null ? candidateDescriptors.map((d) => d.uid) : [...selectedUids];
    const has = base.includes(uid);
    let next: string[];
    if (has) {
      if (base.length <= 1) return;
      next = base.filter((id) => id !== uid);
    } else {
      next = [...base, uid];
    }
    const allSelected = candidateDescriptors.every((d) => next.includes(d.uid));
    if (allSelected) {
      setSelectedUids(null);
      lastExternalFocusRef.current = "";
      onFocusedPodUidChange?.("");
    } else {
      setSelectedUids(next);
      const nextFocus = next.length === 1 ? next[0]! : "";
      lastExternalFocusRef.current = nextFocus;
      onFocusedPodUidChange?.(nextFocus);
    }
  }

  function resetToAllPods() {
    setSelectedUids(null);
    setHighlightedUid(null);
    lastExternalFocusRef.current = "";
    onFocusedPodUidChange?.("");
  }

  function toggleHighlight(uid: string) {
    setHighlightedUid((prev) => (prev === uid ? null : uid));
  }

  // Aggregate series for the optional deployment-summary 4-chart view.
  const series = useMemo(() => (samples.length ? buildMetricSeries(samples) : undefined), [samples]);
  const ioSeries = useMemo(() => (samples.length ? buildIoSeries(samples) : undefined), [samples]);
  const aggPoints = series?.points ?? [];
  const ioPoints = ioSeries?.points ?? [];
  const latestAgg = aggPoints.at(-1);
  const peakCpu = aggPoints.length ? Math.max(...aggPoints.map((p) => p.cpu)) : 0;
  const peakMem = aggPoints.length ? Math.max(...aggPoints.map((p) => p.memory)) : 0;

  // Per-pod charts show single-pod limits; aggregate view scales by active pod count only when multiple pods sum together.
  const aggCpuLimit = cpuLimit > 0 && series && series.podCount > 1 ? cpuLimit * series.podCount : cpuLimit;
  const aggMemLimit = memLimit > 0 && series && series.podCount > 1 ? memLimit * series.podCount : memLimit;

  const multiChartSpecs = useMemo<MultiPodChartSpec[]>(
    () => [
      {
        field: "cpu",
        title: "CPU 使用量",
        subtitle: cpuLimit > 0 ? `单实例配额上限 ${formatMilliCores(cpuLimit)} · 毫核` : "窗口内纳秒消耗换算毫核",
        emptyText: "暂无 CPU 采样，等待 worker 下一轮采集",
        axisFormatter: axisMilliCores,
        valueFormatter: formatMilliCores,
        limitValue: cpuLimit > 0 ? cpuLimit : undefined,
      },
      {
        field: "memory",
        title: "内存使用量",
        subtitle: memLimit > 0 ? `单实例配额上限 ${formatMib(memLimit)} · 工作集` : "工作集（MiB）",
        emptyText: "暂无内存采样，等待 worker 下一轮采集",
        axisFormatter: axisMib,
        valueFormatter: formatMib,
        limitValue: memLimit > 0 ? memLimit : undefined,
      },
      {
        field: "networkRx",
        title: "网络入站 RX",
        subtitle: "入站速率（字节/秒）",
        emptyText: "暂无网络入站采样，等待 worker 下一轮采集",
        axisFormatter: axisBytesPerSec,
        valueFormatter: formatBytesPerSec,
      },
      {
        field: "networkTx",
        title: "网络出站 TX",
        subtitle: "出站速率（字节/秒）",
        emptyText: "暂无网络出站采样，等待 worker 下一轮采集",
        axisFormatter: axisBytesPerSec,
        valueFormatter: formatBytesPerSec,
      },
      {
        field: "diskRead",
        title: "磁盘读取",
        subtitle: "读取速率（字节/秒）",
        emptyText: "暂无磁盘读取采样，等待 worker 下一轮采集",
        axisFormatter: axisBytesPerSec,
        valueFormatter: formatBytesPerSec,
      },
      {
        field: "diskWrite",
        title: "磁盘写入",
        subtitle: "写入速率（字节/秒）",
        emptyText: "暂无磁盘写入采样，等待 worker 下一轮采集",
        axisFormatter: axisBytesPerSec,
        valueFormatter: formatBytesPerSec,
      },
    ],
    [cpuLimit, memLimit],
  );

  const scopeNote =
    viewMode === "aggregate"
      ? series && series.podCount > 1
        ? `（当前 ${series.podCount} 个 Pod 按秒对齐求和）`
        : ""
      : isSubsetSelected
        ? `（已选中 ${activeDescriptors.length} / ${candidateDescriptors.length} 个实例进行对比）`
        : activeDescriptors.length > 1
          ? `（同图对比 ${activeDescriptors.length} 个实例差异）`
          : "";

  const isSingleBucket = samples.length > 0 && multi.rows.cpu.length <= 1;

  return (
    <section className="section space-y-4" aria-label="基础监控">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h3 className="section-title">基础监控</h3>
          <p className="mt-0.5 text-xs text-muted-foreground">
            CPU、内存、网络 IO 与磁盘 IO 均来自 worker 真实采样
            {scopeNote}，不补零造点。
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <div
            role="group"
            aria-label="监控展示模式"
            className="inline-flex h-8 items-center gap-0.5 rounded-md border bg-muted p-0.5 text-xs"
          >
            <button
              type="button"
              aria-pressed={viewMode === "pods"}
              onClick={() => setViewMode("pods")}
              className={`h-full whitespace-nowrap rounded-[5px] px-2.5 font-medium transition-colors ${
                viewMode === "pods" ? "bg-card text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground"
              }`}
            >
              按 Pod 对比
            </button>
            <button
              type="button"
              aria-pressed={viewMode === "aggregate"}
              onClick={() => setViewMode("aggregate")}
              className={`h-full whitespace-nowrap rounded-[5px] px-2.5 font-medium transition-colors ${
                viewMode === "aggregate" ? "bg-card text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground"
              }`}
            >
              部署汇总
            </button>
          </div>

          <Tabs value={String(windowMinutes)} onValueChange={(value) => setWindowMinutes(Number(value))}>
            <TabsList aria-label="监控时间窗口" className="h-auto max-w-full flex-wrap">
              {metricWindows.map((option) => (
                <TabsTrigger
                  key={option.minutes}
                  value={String(option.minutes)}
                  className="whitespace-nowrap px-2.5 text-xs"
                >
                  {option.label}
                </TabsTrigger>
              ))}
            </TabsList>
          </Tabs>

          <Button
            type="button"
            variant="outline"
            size="sm"
            aria-label="刷新监控数据"
            className="h-8 gap-1.5"
            disabled={query.isFetching}
            onClick={() => void query.refetch()}
          >
            <RefreshCw className={`size-3.5 ${query.isFetching && !query.isPending ? "motion-safe:animate-spin" : ""}`} />
            刷新
          </Button>
        </div>
      </div>

      {viewMode === "pods" && samples.length > 0 && candidateDescriptors.length > 0 && (
        <div
          role="group"
          aria-label="对比实例筛选"
          className="flex flex-wrap items-center gap-2 rounded-lg border bg-surface-subtle/40 px-3 py-2"
        >
          <span className="shrink-0 text-xs font-medium text-muted-foreground">对比实例</span>
          <div className="flex flex-wrap items-center gap-1.5">
            {candidateDescriptors.map((desc) => {
              const pressed = activeUidSet.has(desc.uid);
              return (
                <Button
                  key={desc.uid}
                  type="button"
                  variant={pressed ? "secondary" : "outline"}
                  size="sm"
                  aria-pressed={pressed}
                  onClick={() => togglePodChip(desc.uid)}
                  className={`h-7 gap-1.5 px-2 text-xs ${pressed ? "" : "opacity-65"}`}
                >
                  <span
                    className="size-2 shrink-0 rounded-full"
                    style={{ backgroundColor: desc.color }}
                    aria-hidden="true"
                  />
                  <span className="max-w-[14rem] truncate font-mono">{desc.label}</span>
                </Button>
              );
            })}
          </div>
          {isSubsetSelected && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-7 px-2 text-xs"
              onClick={resetToAllPods}
            >
              对比全部实例
            </Button>
          )}
          {exitedDescriptors.length > 0 && liveDescriptors.length > 0 && (
            <div className="ml-auto flex items-center gap-2">
              <Switch
                id={exitedSwitchId}
                checked={includeExited}
                onCheckedChange={(checked) => setShowExited(Boolean(checked))}
              />
              <Label htmlFor={exitedSwitchId} className="cursor-pointer whitespace-nowrap text-xs font-normal text-muted-foreground">
                含已退出实例 ({exitedDescriptors.length})
              </Label>
            </div>
          )}
        </div>
      )}

      <div>
        {query.isPending ? (
          <Loading label="正在加载监控采样…" />
        ) : query.error ? (
          <div className="space-y-3">
            <Notice tone="error">
              <span className="flex items-start gap-2">
                <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
                读取监控数据失败：{errorMessage(query.error)}
              </span>
            </Notice>
            <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
              重新加载
            </Button>
          </div>
        ) : aggPoints.length === 0 ? (
          <Empty
            title="暂无监控数据"
            description="应用在运行中，但该窗口内尚无采样点；worker 上报后将直接呈现真实曲线。"
          />
        ) : isSingleBucket ? (
          <SinglePointSummary point={aggPoints[0]!} ioPoint={ioPoints[0]} />
        ) : viewMode === "pods" ? (
          <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
            {multiChartSpecs.map((spec) => (
              <MultiPodChartCard
                key={spec.field}
                spec={spec}
                descriptors={activeDescriptors}
                chartConfig={chartConfig}
                rows={multi.rows[spec.field]}
                stats={multi.stats[spec.field]}
                hasSamples={multi.hasSamples[spec.field]}
                highlightedUid={highlightedUid}
                onToggleHighlight={toggleHighlight}
                reduced={reduced}
                onOpenLogs={onOpenLogs}
                onOpenTerminal={onOpenTerminal}
                canReadLogs={canReadLogs}
                canExec={canExec}
              />
            ))}
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
            <div className="min-w-0 rounded-lg border bg-card p-4">
              <div className="mb-3 flex flex-wrap items-baseline justify-between gap-2">
                <div>
                  <h4 className="text-sm font-semibold">CPU</h4>
                  <p className="text-[11px] text-muted-foreground">
                    {aggCpuLimit > 0
                      ? `配额上限 ${formatMilliCores(aggCpuLimit)}${latestAgg ? ` · 当前 ${Math.round((latestAgg.cpu / aggCpuLimit) * 100)}%` : ""}`
                      : "窗口内纳秒消耗换算毫核"}
                  </p>
                </div>
                {latestAgg && (
                  <div className="text-right tabular-nums">
                    <p className="text-base font-semibold tracking-tight">{formatMilliCores(latestAgg.cpu)}</p>
                    <p className="text-[11px] text-muted-foreground">峰值 {formatMilliCores(peakCpu)}</p>
                  </div>
                )}
              </div>
              <ChartContainer config={cpuConfig} className="h-52 w-full sm:h-56">
                <AreaChart data={aggPoints} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
                  <defs>
                    <linearGradient id={`cpu-fill-${gradId}`} x1="0" y1="0" x2="0" y2="1">
                      <stop offset="5%" stopColor="var(--color-cpu)" stopOpacity={0.24} />
                      <stop offset="95%" stopColor="var(--color-cpu)" stopOpacity={0.01} />
                    </linearGradient>
                  </defs>
                  <CartesianGrid vertical={false} stroke="var(--border)" strokeDasharray="3 3" />
                  <XAxis
                    dataKey="time"
                    type="number"
                    domain={["dataMin", "dataMax"]}
                    tickFormatter={(value) => formatMetricClock(Number(value))}
                    minTickGap={40}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={6}
                  />
                  <YAxis
                    width={52}
                    domain={[0, aggCpuLimit > 0 && peakCpu > aggCpuLimit * 0.5 ? Math.ceil(Math.max(aggCpuLimit, peakCpu) * 1.1) : "auto"]}
                    tickFormatter={(value) => axisMilliCores(Number(value))}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={4}
                  />
                  {aggCpuLimit > 0 && peakCpu > aggCpuLimit * 0.5 && (
                    <ReferenceLine
                      y={aggCpuLimit}
                      stroke="var(--chart-limit)"
                      strokeDasharray="4 4"
                      strokeOpacity={0.7}
                    />
                  )}
                  <ChartTooltip
                    cursor={{ stroke: "var(--border-strong)" }}
                    content={({ active, payload }) => {
                      if (!active || !payload?.length) return null;
                      const pt = payload[0]?.payload as MetricPoint | undefined;
                      if (!pt) return null;
                      return (
                        <div data-slot="chart-tooltip-content" className="min-w-[10rem] rounded-lg border border-border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-lg">
                          <p className="mb-1.5 font-mono font-medium text-popover-foreground">
                            {formatMetricClock(pt.time, true)}
                          </p>
                          <div className="flex items-center justify-between gap-3">
                            <span className="text-muted-foreground">CPU 使用</span>
                            <span className="font-mono font-medium text-popover-foreground tabular-nums">{formatMilliCores(pt.cpu)}</span>
                          </div>
                        </div>
                      );
                    }}
                  />
                  <Area
                    dataKey="cpu"
                    name="cpu"
                    type="monotone"
                    stroke="var(--color-cpu)"
                    fill={`url(#cpu-fill-${gradId})`}
                    strokeWidth={1.75}
                    dot={aggPoints.length <= 24 ? { r: 2, strokeWidth: 0, fill: "var(--color-cpu)" } : false}
                    isAnimationActive={!reduced}
                  />
                </AreaChart>
              </ChartContainer>
            </div>

            <div className="min-w-0 rounded-lg border bg-card p-4">
              <div className="mb-3 flex flex-wrap items-baseline justify-between gap-2">
                <div>
                  <h4 className="text-sm font-semibold">内存</h4>
                  <p className="text-[11px] text-muted-foreground">
                    {aggMemLimit > 0
                      ? `配额上限 ${formatMib(aggMemLimit)}${latestAgg ? ` · 当前 ${Math.round((latestAgg.memory / aggMemLimit) * 100)}%` : ""}`
                      : "工作集（MiB）"}
                  </p>
                </div>
                {latestAgg && (
                  <div className="text-right tabular-nums">
                    <p className="text-base font-semibold tracking-tight">{formatMib(latestAgg.memory)}</p>
                    <p className="text-[11px] text-muted-foreground">峰值 {formatMib(peakMem)}</p>
                  </div>
                )}
              </div>
              <ChartContainer config={memoryConfig} className="h-52 w-full sm:h-56">
                <AreaChart data={aggPoints} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
                  <defs>
                    <linearGradient id={`mem-fill-${gradId}`} x1="0" y1="0" x2="0" y2="1">
                      <stop offset="5%" stopColor="var(--color-memory)" stopOpacity={0.24} />
                      <stop offset="95%" stopColor="var(--color-memory)" stopOpacity={0.01} />
                    </linearGradient>
                  </defs>
                  <CartesianGrid vertical={false} stroke="var(--border)" strokeDasharray="3 3" />
                  <XAxis
                    dataKey="time"
                    type="number"
                    domain={["dataMin", "dataMax"]}
                    tickFormatter={(value) => formatMetricClock(Number(value))}
                    minTickGap={40}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={6}
                  />
                  <YAxis
                    width={52}
                    domain={[0, aggMemLimit > 0 && peakMem > aggMemLimit * 0.5 ? Math.ceil(Math.max(aggMemLimit, peakMem) * 1.1) : "auto"]}
                    tickFormatter={(value) => axisMib(Number(value))}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={4}
                  />
                  {aggMemLimit > 0 && peakMem > aggMemLimit * 0.5 && (
                    <ReferenceLine
                      y={aggMemLimit}
                      stroke="var(--chart-limit)"
                      strokeDasharray="4 4"
                      strokeOpacity={0.7}
                    />
                  )}
                  <ChartTooltip
                    cursor={{ stroke: "var(--border-strong)" }}
                    content={({ active, payload }) => {
                      if (!active || !payload?.length) return null;
                      const pt = payload[0]?.payload as MetricPoint | undefined;
                      if (!pt) return null;
                      return (
                        <div data-slot="chart-tooltip-content" className="min-w-[10rem] rounded-lg border border-border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-lg">
                          <p className="mb-1.5 font-mono font-medium text-popover-foreground">
                            {formatMetricClock(pt.time, true)}
                          </p>
                          <div className="flex items-center justify-between gap-3">
                            <span className="text-muted-foreground">内存工作集</span>
                            <span className="font-mono font-medium text-popover-foreground tabular-nums">{formatMib(pt.memory)}</span>
                          </div>
                        </div>
                      );
                    }}
                  />
                  <Area
                    dataKey="memory"
                    name="memory"
                    type="monotone"
                    stroke="var(--color-memory)"
                    fill={`url(#mem-fill-${gradId})`}
                    strokeWidth={1.75}
                    dot={aggPoints.length <= 24 ? { r: 2, strokeWidth: 0, fill: "var(--color-memory)" } : false}
                    isAnimationActive={!reduced}
                  />
                </AreaChart>
              </ChartContainer>
            </div>

            <DualIoChartCard
              title="网络 IO"
              subtitle="入站 / 出站速率（字节/秒）"
              emptyText="暂无网络 IO 采样，等待 worker 下一轮采集"
              config={networkIoConfig}
              points={ioPoints}
              hasSamples={Boolean(ioSeries?.hasNetworkSamples)}
              first={{
                key: "rx",
                dataKey: "networkRx",
                label: "入站 RX",
                color: "var(--chart-1)",
                gradientId: `rx-fill-${gradId}`,
              }}
              second={{
                key: "tx",
                dataKey: "networkTx",
                label: "出站 TX",
                color: "var(--chart-3)",
                gradientId: `tx-fill-${gradId}`,
              }}
              reduced={reduced}
            />

            <DualIoChartCard
              title="磁盘 IO"
              subtitle="读取 / 写入速率（字节/秒）"
              emptyText="暂无磁盘 IO 采样，等待 worker 下一轮采集"
              config={diskIoConfig}
              points={ioPoints}
              hasSamples={Boolean(ioSeries?.hasDiskSamples)}
              first={{
                key: "read",
                dataKey: "diskRead",
                label: "读取",
                color: "var(--chart-2)",
                gradientId: `read-fill-${gradId}`,
              }}
              second={{
                key: "write",
                dataKey: "diskWrite",
                label: "写入",
                color: "var(--chart-4)",
                gradientId: `write-fill-${gradId}`,
              }}
              reduced={reduced}
            />
          </div>
        )}
      </div>
    </section>
  );
}

function MultiPodChartCard({
  spec,
  descriptors,
  chartConfig,
  rows,
  stats,
  hasSamples,
  highlightedUid,
  onToggleHighlight,
  reduced,
  onOpenLogs,
  onOpenTerminal,
  canReadLogs,
  canExec,
}: {
  spec: MultiPodChartSpec;
  descriptors: readonly PodSeriesDescriptor[];
  chartConfig: ChartConfig;
  rows: MultiPodMetricRow[];
  stats: Record<string, PodMetricStats>;
  hasSamples: boolean;
  highlightedUid: string | null;
  onToggleHighlight: (uid: string) => void;
  reduced: boolean;
  onOpenLogs?: (podName: string) => void;
  onOpenTerminal?: (podName: string) => void;
  canReadLogs?: boolean;
  canExec?: boolean;
}) {
  const hasRealPlot = hasSamples && descriptors.some((desc) => (stats[desc.uid]?.count ?? 0) > 0);
  const peakValue = useMemo(() => {
    let peak = 0;
    for (const desc of descriptors) {
      const m = stats[desc.uid]?.max;
      if (m !== null && m !== undefined && m > peak) peak = m;
    }
    return peak;
  }, [descriptors, stats]);
  const showLimit = Boolean(spec.limitValue && spec.limitValue > 0 && peakValue > spec.limitValue * 0.5);
  const hasHighlight = Boolean(highlightedUid && descriptors.some((d) => d.uid === highlightedUid));

  return (
    <div className="flex min-w-0 flex-col rounded-lg border bg-card p-4">
      <div className="mb-2 flex flex-wrap items-baseline justify-between gap-2">
        <div>
          <h4 className="text-sm font-semibold">{spec.title}</h4>
          <p className="text-[11px] text-muted-foreground">{spec.subtitle}</p>
        </div>
      </div>

      {hasRealPlot ? (
        <>
          <ChartContainer config={chartConfig} className="h-48 w-full sm:h-52">
            <LineChart data={rows} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
              <CartesianGrid vertical={false} stroke="var(--border)" strokeDasharray="3 3" />
              <XAxis
                dataKey="time"
                type="number"
                domain={["dataMin", "dataMax"]}
                tickFormatter={(value) => formatMetricClock(Number(value))}
                minTickGap={40}
                tickLine={false}
                axisLine={false}
                tickMargin={6}
              />
              <YAxis
                width={52}
                domain={[
                  0,
                  showLimit && spec.limitValue ? Math.ceil(Math.max(spec.limitValue, peakValue) * 1.1) : "auto",
                ]}
                tickFormatter={(value) => spec.axisFormatter(Number(value))}
                tickLine={false}
                axisLine={false}
                tickMargin={4}
              />
              {showLimit && spec.limitValue && (
                <ReferenceLine
                  y={spec.limitValue}
                  stroke="var(--chart-limit)"
                  strokeDasharray="4 4"
                  strokeOpacity={0.7}
                />
              )}
              <ChartTooltip
                cursor={{ stroke: "var(--border-strong)" }}
                content={({ active, payload }) => {
                  if (!active || !payload?.length) return null;
                  const row = payload[0]?.payload as MultiPodMetricRow | undefined;
                  if (!row) return null;
                  const ranked = descriptors
                    .map((desc) => ({ desc, value: row[desc.key] }))
                    .sort((a, b) => {
                      const av = a.value ?? -Infinity;
                      const bv = b.value ?? -Infinity;
                      return bv - av;
                    });
                  return (
                    <div data-slot="chart-tooltip-content" className="min-w-[14rem] max-w-[22rem] rounded-lg border border-border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-lg">
                      <p className="mb-1.5 font-mono font-medium text-popover-foreground">
                        {formatMetricClock(row.time, true)}
                      </p>
                      <div className="space-y-1">
                        {ranked.map(({ desc, value }) => (
                          <div key={desc.uid} className="flex items-center justify-between gap-3">
                            <span className="inline-flex min-w-0 items-center gap-1.5 text-muted-foreground">
                              <span
                                className="size-2 shrink-0 rounded-full"
                                style={{ backgroundColor: desc.color }}
                                aria-hidden="true"
                              />
                              <span className="truncate font-mono">{desc.label}</span>
                            </span>
                            <span className="shrink-0 font-mono font-medium tabular-nums text-popover-foreground">
                              {value === null || value === undefined ? "—" : spec.valueFormatter(value)}
                            </span>
                          </div>
                        ))}
                      </div>
                    </div>
                  );
                }}
              />
              {descriptors.map((desc) => {
                const isHighlighted = hasHighlight && highlightedUid === desc.uid;
                return (
                  <Line
                    key={desc.uid}
                    dataKey={desc.key}
                    name={desc.label}
                    type="monotone"
                    stroke={desc.color}
                    strokeWidth={isHighlighted ? 2.5 : 1.75}
                    strokeOpacity={hasHighlight && !isHighlighted ? 0.22 : 1}
                    strokeDasharray={desc.isLive ? undefined : "4 3"}
                    connectNulls={descriptors.length > 1}
                    dot={rows.length <= 24 ? { r: 2, strokeWidth: 0, fill: desc.color } : false}
                    activeDot={{ r: 4, strokeWidth: 0, fill: desc.color }}
                    isAnimationActive={!reduced}
                  />
                );
              })}
            </LineChart>
          </ChartContainer>

          <div className="mt-3 max-h-36 overflow-auto rounded-md border">
            <Table aria-label={`${spec.title}实例统计`}>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className="h-7 px-2 text-[11px]">实例</TableHead>
                  <TableHead className="h-7 px-2 text-right text-[11px]">当前</TableHead>
                  <TableHead className="h-7 px-2 text-right text-[11px]">最大值</TableHead>
                  <TableHead className="h-7 px-2 text-right text-[11px]">最小值</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {descriptors.map((desc) => {
                  const st = stats[desc.uid];
                  const isHighlighted = highlightedUid === desc.uid;
                  const dimmed = hasHighlight && !isHighlighted;
                  const showActions = desc.isLive && desc.pod && (canReadLogs || (canExec && !desc.pod.deleting));
                  return (
                    <TableRow
                      key={desc.uid}
                      onClick={() => onToggleHighlight(desc.uid)}
                      className={`cursor-pointer text-[11px] tabular-nums ${
                        isHighlighted ? "bg-brand-soft/45" : dimmed ? "opacity-50" : ""
                      }`}
                    >
                      <TableCell className="px-2 py-1.5">
                        <div className="flex min-w-0 items-center gap-1.5">
                          <span
                            className="size-2 shrink-0 rounded-full"
                            style={{ backgroundColor: desc.color }}
                            aria-hidden="true"
                          />
                          <span className="max-w-[13rem] truncate font-mono" title={desc.label}>
                            {desc.label}
                          </span>
                          {showActions && (
                            <span
                              className="ml-auto inline-flex shrink-0 items-center gap-1"
                              onClick={(event) => event.stopPropagation()}
                            >
                              {canReadLogs && onOpenLogs && desc.pod && (
                                <button
                                  type="button"
                                  className="text-[10px] text-link hover:underline"
                                  onClick={() => onOpenLogs(desc.pod!.name)}
                                >
                                  日志
                                </button>
                              )}
                              {canExec && onOpenTerminal && desc.pod && !desc.pod.deleting && (
                                <button
                                  type="button"
                                  className="text-[10px] text-link hover:underline"
                                  onClick={() => onOpenTerminal(desc.pod!.name)}
                                >
                                  终端
                                </button>
                              )}
                            </span>
                          )}
                        </div>
                      </TableCell>
                      <TableCell className="whitespace-nowrap px-2 py-1.5 text-right font-mono">
                        {st?.latest !== null && st?.latest !== undefined ? spec.valueFormatter(st.latest) : "—"}
                      </TableCell>
                      <TableCell className="whitespace-nowrap px-2 py-1.5 text-right font-mono text-muted-foreground">
                        {st?.max !== null && st?.max !== undefined ? spec.valueFormatter(st.max) : "—"}
                      </TableCell>
                      <TableCell className="whitespace-nowrap px-2 py-1.5 text-right font-mono text-muted-foreground">
                        {st?.min !== null && st?.min !== undefined ? spec.valueFormatter(st.min) : "—"}
                      </TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
          </div>
        </>
      ) : (
        <div className="flex h-48 items-center justify-center rounded-md border border-dashed bg-surface-subtle/40 px-4 text-center text-xs text-muted-foreground sm:h-52">
          {spec.emptyText}
        </div>
      )}
    </div>
  );
}

type IoSeriesDescriptor = {
  key: string;
  dataKey: "networkRx" | "networkTx" | "diskRead" | "diskWrite";
  label: string;
  color: string;
  gradientId: string;
};

function DualIoChartCard({
  title,
  subtitle,
  emptyText,
  config,
  points,
  hasSamples,
  first,
  second,
  reduced,
}: {
  title: string;
  subtitle: string;
  emptyText: string;
  config: ChartConfig;
  points: IoMetricPoint[];
  hasSamples: boolean;
  first: IoSeriesDescriptor;
  second: IoSeriesDescriptor;
  reduced: boolean;
}) {
  const firstStats = summarizeSeries(points.map((p) => p[first.dataKey]));
  const secondStats = summarizeSeries(points.map((p) => p[second.dataKey]));
  const firstLabel = (value: number | null) => (value === null ? "—" : formatBytesPerSec(value));

  return (
    <div className="min-w-0 rounded-lg border bg-card p-4">
      <div className="mb-3 flex flex-wrap items-start justify-between gap-2">
        <div>
          <h4 className="text-sm font-semibold">{title}</h4>
          <p className="text-[11px] text-muted-foreground">{subtitle}</p>
        </div>
        {hasSamples && (
          <div className="flex flex-wrap items-start justify-end gap-x-4 gap-y-1 text-right tabular-nums">
            <div>
              <p className="text-sm font-semibold tracking-tight">{firstLabel(firstStats.latest)}</p>
              <p className="text-[11px] text-muted-foreground">
                {first.label} · 峰值 {firstLabel(firstStats.peak)}
              </p>
            </div>
            <div>
              <p className="text-sm font-semibold tracking-tight">{firstLabel(secondStats.latest)}</p>
              <p className="text-[11px] text-muted-foreground">
                {second.label} · 峰值 {firstLabel(secondStats.peak)}
              </p>
            </div>
          </div>
        )}
      </div>

      {hasSamples ? (
        <>
          <div className="mb-2 flex flex-wrap items-center gap-3 text-[11px] text-muted-foreground">
            <span className="inline-flex items-center gap-1.5">
              <span className="size-2 shrink-0 rounded-[2px]" style={{ backgroundColor: first.color }} aria-hidden="true" />
              {first.label}
            </span>
            <span className="inline-flex items-center gap-1.5">
              <span className="size-2 shrink-0 rounded-[2px]" style={{ backgroundColor: second.color }} aria-hidden="true" />
              {second.label}
            </span>
          </div>
          <ChartContainer config={config} className="h-44 w-full sm:h-48">
            <AreaChart data={points} margin={{ top: 12, right: 8, left: 0, bottom: 0 }}>
              <defs>
                <linearGradient id={first.gradientId} x1="0" y1="0" x2="0" y2="1">
                  <stop offset="5%" stopColor={first.color} stopOpacity={0.22} />
                  <stop offset="95%" stopColor={first.color} stopOpacity={0.01} />
                </linearGradient>
                <linearGradient id={second.gradientId} x1="0" y1="0" x2="0" y2="1">
                  <stop offset="5%" stopColor={second.color} stopOpacity={0.18} />
                  <stop offset="95%" stopColor={second.color} stopOpacity={0.01} />
                </linearGradient>
              </defs>
              <CartesianGrid vertical={false} stroke="var(--border)" strokeDasharray="3 3" />
              <XAxis
                dataKey="time"
                type="number"
                domain={["dataMin", "dataMax"]}
                tickFormatter={(value) => formatMetricClock(Number(value))}
                minTickGap={40}
                tickLine={false}
                axisLine={false}
                tickMargin={6}
              />
              <YAxis
                width={52}
                domain={[0, "auto"]}
                tickFormatter={(value) => axisBytesPerSec(Number(value))}
                tickLine={false}
                axisLine={false}
                tickMargin={4}
              />
              <ChartTooltip
                cursor={{ stroke: "var(--border-strong)" }}
                content={({ active, payload }) => {
                  if (!active || !payload?.length) return null;
                  const pt = payload[0]?.payload as IoMetricPoint | undefined;
                  if (!pt) return null;
                  return (
                    <div data-slot="chart-tooltip-content" className="min-w-[11rem] rounded-lg border border-border bg-popover px-3 py-2 text-xs text-popover-foreground shadow-lg">
                      <p className="mb-1.5 font-mono font-medium text-popover-foreground">
                        {formatMetricClock(pt.time, true)}
                      </p>
                      {[first, second].map((entry) => {
                        const raw = pt[entry.dataKey];
                        return (
                          <div key={entry.key} className="flex items-center justify-between gap-3">
                            <span className="inline-flex items-center gap-1.5 text-muted-foreground">
                              <span
                                className="size-2 shrink-0 rounded-[2px]"
                                style={{ backgroundColor: entry.color }}
                                aria-hidden="true"
                              />
                              {entry.label}
                            </span>
                            <span className="font-mono font-medium text-popover-foreground tabular-nums">
                              {raw === null ? "—" : formatBytesPerSec(raw)}
                            </span>
                          </div>
                        );
                      })}
                    </div>
                  );
                }}
              />
              <Area
                dataKey={first.dataKey}
                name={first.key}
                type="monotone"
                stroke={first.color}
                fill={`url(#${first.gradientId})`}
                strokeWidth={1.75}
                connectNulls={false}
                dot={points.length <= 24 ? { r: 2, strokeWidth: 0, fill: first.color } : false}
                isAnimationActive={!reduced}
              />
              <Area
                dataKey={second.dataKey}
                name={second.key}
                type="monotone"
                stroke={second.color}
                fill={`url(#${second.gradientId})`}
                strokeWidth={1.75}
                connectNulls={false}
                dot={points.length <= 24 ? { r: 2, strokeWidth: 0, fill: second.color } : false}
                isAnimationActive={!reduced}
              />
            </AreaChart>
          </ChartContainer>
        </>
      ) : (
        <div className="flex h-52 items-center justify-center rounded-md border border-dashed bg-surface-subtle/40 px-4 text-center text-xs text-muted-foreground sm:h-56">
          {emptyText}
        </div>
      )}
    </div>
  );
}

function SinglePointSummary({ point, ioPoint }: { point: MetricPoint; ioPoint?: IoMetricPoint }) {
  const ioParts: string[] = [];
  if (ioPoint?.networkRx !== null && ioPoint?.networkRx !== undefined) {
    ioParts.push(`网络入站 ${formatBytesPerSec(ioPoint.networkRx)}`);
  }
  if (ioPoint?.networkTx !== null && ioPoint?.networkTx !== undefined) {
    ioParts.push(`网络出站 ${formatBytesPerSec(ioPoint.networkTx)}`);
  }
  if (ioPoint?.diskRead !== null && ioPoint?.diskRead !== undefined) {
    ioParts.push(`磁盘读取 ${formatBytesPerSec(ioPoint.diskRead)}`);
  }
  if (ioPoint?.diskWrite !== null && ioPoint?.diskWrite !== undefined) {
    ioParts.push(`磁盘写入 ${formatBytesPerSec(ioPoint.diskWrite)}`);
  }

  return (
    <div className="rounded-lg border bg-surface-subtle/50 p-4 text-sm tabular-nums">
      <p>
        窗口内只有 1 个采样点（{formatMetricClock(point.time, true)}）：CPU {formatMilliCores(point.cpu)}，内存{" "}
        {formatMib(point.memory)}
        {ioParts.length > 0 ? `，${ioParts.join("，")}` : ""}。
      </p>
      <p className="mt-1 text-xs text-muted-foreground">样本不足以绘制趋势图；展示真实读数，不补零造点。</p>
    </div>
  );
}
