import { useId, useMemo, useState } from "react";
import { AlertCircle, RefreshCw } from "lucide-react";
import { Area, AreaChart, CartesianGrid, ReferenceLine, XAxis, YAxis } from "recharts";
import type { RuntimeMetricSample, RuntimePod } from "../gen/platform/v1/deployment_pb";
import { RuntimeConfigService } from "../gen/platform/v1/runtime_config_pb";
import { useApplication, useApplicationDeployment, useApplicationEnvironment } from "../pages/workspaces";
import { can, errorMessage } from "../lib/platform";
import { shortValue } from "../lib/format";
import { useRPC } from "../lib/queries";
import {
  buildMetricSeries,
  formatMib,
  formatMetricClock,
  formatMilliCores,
  metricWindows,
  usePrefersReducedMotion,
  useRuntimeMetrics,
  type MetricPoint,
} from "../lib/runtime";
import { ChartContainer, ChartTooltip, ChartTooltipContent, type ChartConfig } from "./ui/chart";
import { Tabs, TabsList, TabsTrigger } from "./ui/tabs";
import { Button } from "./ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";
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

// Select sentinel for "sum up all replicas" (Radix items need non-empty values).
const ALL_REPLICAS_VALUE = "__all_replicas__";

// Basic monitoring: 2x2 grid for CPU, memory, network IO, and disk IO from real worker samples.
// Optional `pods`/`selectedPodUid`/`onSelectPodUid` enable cross-tab pod drilldown: when the
// page owns the selection, the card follows the prop; otherwise it keeps local-only state.
export function RuntimeMetricsCard({
  pods,
  selectedPodUid,
  onSelectPodUid,
}: {
  pods?: readonly RuntimePod[];
  selectedPodUid?: string;
  onSelectPodUid?: (uid: string) => void;
} = {}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const [windowMinutes, setWindowMinutes] = useState(60);
  const [localPodUid, setLocalPodUid] = useState("");
  const podUid = selectedPodUid !== undefined ? selectedPodUid : localPodUid;
  function choosePodUid(uid: string) {
    if (onSelectPodUid) onSelectPodUid(uid);
    else setLocalPodUid(uid);
  }
  const reduced = usePrefersReducedMotion();
  const gradId = useId().replace(/:/g, "");
  const query = useRuntimeMetrics(
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      podUid: podUid || undefined,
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

  const series = query.data ? buildMetricSeries(query.data.samples) : undefined;
  const ioSeries = query.data ? buildIoSeries(query.data.samples) : undefined;
  const points = series?.points ?? [];
  const ioPoints = ioSeries?.points ?? [];
  const latest = points.at(-1);
  const peakCpu = points.length ? Math.max(...points.map((p) => p.cpu)) : 0;
  const peakMem = points.length ? Math.max(...points.map((p) => p.memory)) : 0;

  // Pod drilldown selector: prefer the live pod list; fall back to real sample podUids
  // (shortened) when the list is unavailable, never fabricating entries.
  const livePods = useMemo(() => (pods ?? []).filter((pod) => pod.uid), [pods]);
  const samplePodUids = useMemo(
    () => [...new Set((query.data?.samples ?? []).map((sample) => sample.podUid).filter(Boolean))],
    [query.data?.samples],
  );
  const extraSampleUids = samplePodUids.filter((uid) => !livePods.some((pod) => pod.uid === uid));
  const showPodSelector = livePods.length > 0 || extraSampleUids.length > 0;
  const focusedPod = livePods.find((pod) => pod.uid === podUid);
  const podScopeNote = podUid
    ? `（当前仅统计实例「${focusedPod?.name ?? shortValue(podUid, 8, 4)}」）`
    : series && series.podCount > 1
      ? `（当前 ${series.podCount} 个 Pod 按秒对齐求和）`
      : "";

  return (
    <section className="section space-y-4" aria-label="基础监控">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h3 className="section-title">基础监控</h3>
          <p className="mt-0.5 text-xs text-muted-foreground">
            CPU、内存、网络 IO 与磁盘 IO 均来自 worker 真实采样
            {podScopeNote}，不补零造点。
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {showPodSelector && (
            <Select
              value={podUid || ALL_REPLICAS_VALUE}
              onValueChange={(value) => choosePodUid(value === ALL_REPLICAS_VALUE ? "" : value)}
            >
              <SelectTrigger aria-label="选择监控实例" className="h-8 w-auto min-w-[10rem] max-w-[16rem] text-xs">
                <SelectValue placeholder="全部副本汇总" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={ALL_REPLICAS_VALUE}>全部副本汇总</SelectItem>
                {livePods.map((pod) => (
                  <SelectItem key={pod.uid} value={pod.uid}>
                    {pod.name}
                  </SelectItem>
                ))}
                {extraSampleUids.map((uid) => (
                  <SelectItem key={uid} value={uid}>
                    {shortValue(uid, 8, 4)}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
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
        ) : points.length === 0 ? (
          <Empty
            title="暂无监控数据"
            description="应用在运行中，但该窗口内尚无采样点；worker 上报后将直接呈现真实曲线。"
          />
        ) : points.length === 1 ? (
          <SinglePointSummary point={points[0]} ioPoint={ioPoints[0]} />
        ) : (
          <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
            <div className="min-w-0 rounded-lg border bg-card p-4">
              <div className="mb-3 flex flex-wrap items-baseline justify-between gap-2">
                <div>
                  <h4 className="text-sm font-semibold">CPU</h4>
                  <p className="text-[11px] text-muted-foreground">
                    {cpuLimit > 0
                      ? `配额上限 ${formatMilliCores(cpuLimit)}${latest ? ` · 当前 ${Math.round((latest.cpu / cpuLimit) * 100)}%` : ""}`
                      : "窗口内纳秒消耗换算毫核"}
                  </p>
                </div>
                {latest && (
                  <div className="text-right tabular-nums">
                    <p className="text-base font-semibold tracking-tight">{formatMilliCores(latest.cpu)}</p>
                    <p className="text-[11px] text-muted-foreground">峰值 {formatMilliCores(peakCpu)}</p>
                  </div>
                )}
              </div>
              <ChartContainer config={cpuConfig} className="h-52 w-full sm:h-56">
                <AreaChart data={points} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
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
                    domain={[0, cpuLimit > 0 && peakCpu > cpuLimit * 0.5 ? Math.ceil(Math.max(cpuLimit, peakCpu) * 1.1) : "auto"]}
                    tickFormatter={(value) => axisMilliCores(Number(value))}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={4}
                  />
                  {cpuLimit > 0 && peakCpu > cpuLimit * 0.5 && (
                    <ReferenceLine
                      y={cpuLimit}
                      stroke="var(--chart-limit)"
                      strokeDasharray="4 4"
                      strokeOpacity={0.7}
                    />
                  )}
                  <ChartTooltip
                    cursor={{ stroke: "var(--border-strong)" }}
                    content={
                      <ChartTooltipContent
                        labelFormatter={(_, payload) =>
                          formatMetricClock(Number((payload?.[0]?.payload as MetricPoint | undefined)?.time), true)
                        }
                        formatter={(value) => (
                          <div className="flex min-w-0 flex-1 items-center justify-between gap-3">
                            <span className="text-muted-foreground">CPU 使用</span>
                            <span className="font-mono font-medium tabular-nums">{formatMilliCores(Number(value))}</span>
                          </div>
                        )}
                      />
                    }
                  />
                  <Area
                    dataKey="cpu"
                    name="cpu"
                    type="monotone"
                    stroke="var(--color-cpu)"
                    fill={`url(#cpu-fill-${gradId})`}
                    strokeWidth={1.75}
                    dot={points.length <= 24 ? { r: 2, strokeWidth: 0, fill: "var(--color-cpu)" } : false}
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
                    {memLimit > 0
                      ? `配额上限 ${formatMib(memLimit)}${latest ? ` · 当前 ${Math.round((latest.memory / memLimit) * 100)}%` : ""}`
                      : "工作集（MiB）"}
                  </p>
                </div>
                {latest && (
                  <div className="text-right tabular-nums">
                    <p className="text-base font-semibold tracking-tight">{formatMib(latest.memory)}</p>
                    <p className="text-[11px] text-muted-foreground">峰值 {formatMib(peakMem)}</p>
                  </div>
                )}
              </div>
              <ChartContainer config={memoryConfig} className="h-52 w-full sm:h-56">
                <AreaChart data={points} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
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
                    domain={[0, memLimit > 0 && peakMem > memLimit * 0.5 ? Math.ceil(Math.max(memLimit, peakMem) * 1.1) : "auto"]}
                    tickFormatter={(value) => axisMib(Number(value))}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={4}
                  />
                  {memLimit > 0 && peakMem > memLimit * 0.5 && (
                    <ReferenceLine
                      y={memLimit}
                      stroke="var(--chart-limit)"
                      strokeDasharray="4 4"
                      strokeOpacity={0.7}
                    />
                  )}
                  <ChartTooltip
                    cursor={{ stroke: "var(--border-strong)" }}
                    content={
                      <ChartTooltipContent
                        labelFormatter={(_, payload) =>
                          formatMetricClock(Number((payload?.[0]?.payload as MetricPoint | undefined)?.time), true)
                        }
                        formatter={(value) => (
                          <div className="flex min-w-0 flex-1 items-center justify-between gap-3">
                            <span className="text-muted-foreground">内存工作集</span>
                            <span className="font-mono font-medium tabular-nums">{formatMib(Number(value))}</span>
                          </div>
                        )}
                      />
                    }
                  />
                  <Area
                    dataKey="memory"
                    name="memory"
                    type="monotone"
                    stroke="var(--color-memory)"
                    fill={`url(#mem-fill-${gradId})`}
                    strokeWidth={1.75}
                    dot={points.length <= 24 ? { r: 2, strokeWidth: 0, fill: "var(--color-memory)" } : false}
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
                content={
                  <ChartTooltipContent
                    labelFormatter={(_, payload) =>
                      formatMetricClock(Number((payload?.[0]?.payload as IoMetricPoint | undefined)?.time), true)
                    }
                    formatter={(value, name) => {
                      const entry = name === first.key ? first : second;
                      const formatted =
                        value === null || value === undefined || Number.isNaN(Number(value))
                          ? "—"
                          : formatBytesPerSec(Number(value));
                      return (
                        <div className="flex min-w-0 flex-1 items-center justify-between gap-3">
                          <span className="inline-flex items-center gap-1.5 text-muted-foreground">
                            <span
                              className="size-2 shrink-0 rounded-[2px]"
                              style={{ backgroundColor: entry.color }}
                              aria-hidden="true"
                            />
                            {entry.label}
                          </span>
                          <span className="font-mono font-medium tabular-nums">{formatted}</span>
                        </div>
                      );
                    }}
                  />
                }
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
