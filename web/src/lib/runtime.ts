import { createQueryOptions } from "@connectrpc/connect-query";
import { useQuery } from "@tanstack/react-query";
import { useContext, useEffect, useState } from "react";
import { DeploymentService, type RuntimeMetricSample, type RuntimePod, type RuntimeStatus } from "../gen/platform/v1/deployment_pb";
import { platform } from "./platform";
import { ScopeContext, useUser } from "./queries";
import { runtimeStateMeta } from "./status";

// Default tail line count and selectable presets for on-demand K8s pods/log reads.
export const runtimeLogDefaultTailLines = 200;
export const runtimeLogTailLineOptions = [100, 200, 500, 1000] as const;

// 监控窗口选项（分钟）；since 在每次取数时计算，until 留空由服务端截到现在。
export const metricWindows = [
  { minutes: 30, label: "30 分钟" },
  { minutes: 60, label: "1 小时" },
  { minutes: 360, label: "6 小时" },
  { minutes: 1440, label: "24 小时" },
] as const;

export type UseRuntimeLogsInput = {
  workspaceId: string;
  applicationId: string;
  environmentId?: string;
  deploymentName?: string;
  podName?: string;
  container?: string;
  tailLines?: number;
  sinceSeconds?: number;
  previous?: boolean;
};

// Fetch container logs on demand from the cluster worker (K8s pods/log).
// When follow is enabled, polls every 2s with staleTime=0.
export function useRuntimeLogs(
  input: UseRuntimeLogsInput,
  options?: { enabled?: boolean; follow?: boolean },
) {
  const user = useUser();
  const scope = useContext(ScopeContext);
  const request = {
    workspaceId: input.workspaceId,
    applicationId: input.applicationId,
    environmentId: input.environmentId ?? "",
    deploymentName: input.deploymentName ?? "",
    podName: input.podName ?? "",
    container: input.container ?? "",
    tailLines: input.tailLines ?? runtimeLogDefaultTailLines,
    sinceSeconds: BigInt(input.sinceSeconds ?? 0),
    sinceTime: "",
    previous: input.previous ?? false,
  };
  const descriptor = createQueryOptions(
    DeploymentService.method.getRuntimeLogs,
    request,
    { transport: platform.transport },
  );
  const following = options?.follow === true;
  return useQuery({
    queryKey: ["scope", user.id, user.authVersion.toString(), scope, ...descriptor.queryKey],
    queryFn: ({ signal }) => platform.deployments.getRuntimeLogs(request, { signal }),
    enabled: options?.enabled,
    refetchInterval: following ? 2000 : false,
    staleTime: following ? 0 : undefined,
    retry: false,
  });
}

// GetRuntimeMetrics：since 在取数时按窗口计算 RFC3339，查询键只含窗口档位与环境/部署作用域，
// 避免毫秒级时间戳进入键导致每次渲染都视为新查询。
export function useRuntimeMetrics(
  input: {
    workspaceId: string;
    applicationId: string;
    environmentId?: string;
    deploymentName?: string;
    podUid?: string;
    windowMinutes: number;
  },
  options?: { enabled?: boolean; refetchInterval?: number | false },
) {
  const user = useUser();
  const scope = useContext(ScopeContext);
  const podUid = input.podUid ?? "";
  const descriptor = createQueryOptions(
    DeploymentService.method.getRuntimeMetrics,
    {
      workspaceId: input.workspaceId,
      applicationId: input.applicationId,
      environmentId: input.environmentId ?? "",
      deploymentName: input.deploymentName ?? "",
      podUid,
      since: "",
      until: "",
    },
    { transport: platform.transport },
  );
  return useQuery({
    queryKey: ["scope", user.id, user.authVersion.toString(), scope, ...descriptor.queryKey, { window: input.windowMinutes, podUid }],
    queryFn: ({ signal }) => {
      const since = new Date(Date.now() - input.windowMinutes * 60_000).toISOString();
      return platform.deployments.getRuntimeMetrics(
        {
          workspaceId: input.workspaceId,
          applicationId: input.applicationId,
          environmentId: input.environmentId ?? "",
          deploymentName: input.deploymentName ?? "",
          podUid,
          since,
          until: "",
        },
        { signal },
      );
    },
    enabled: options?.enabled,
    refetchInterval: options?.refetchInterval,
    retry: false,
  });
}

export type ParsedRuntimeLogLine = {
  timestamp: string;
  text: string;
};

const rfc3339PrefixPattern = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})) (.*)$/;

// Decode kubelet pods/log UTF-8 output into individual lines and split off any leading RFC3339 timestamp.
export function parseRuntimeLogLines(content: Uint8Array): ParsedRuntimeLogLine[] {
  if (content.byteLength === 0) return [];
  const decoded = new TextDecoder("utf-8").decode(content);
  if (!decoded) return [];
  const rawLines = decoded.split("\n");
  if (rawLines.length > 0 && rawLines[rawLines.length - 1] === "") rawLines.pop();
  return rawLines.map((raw) => {
    const line = raw.endsWith("\r") ? raw.slice(0, -1) : raw;
    const match = rfc3339PrefixPattern.exec(line);
    if (match) return { timestamp: match[1], text: match[2] };
    return { timestamp: "", text: line };
  });
}

// worker.proto：cpu_nano_cores 是自上次采样窗口（cpu_window_millis）内的 CPU 纳秒消耗，
// 换算毫核 = 纳秒 / (窗口毫秒 × 1000)；内存直接按字节转 MiB。
export function cpuMilliCores(sample: Pick<RuntimeMetricSample, "cpuNanoCores" | "cpuWindowMillis">): number {
  const window = Number(sample.cpuWindowMillis);
  return window > 0 ? Number(sample.cpuNanoCores) / (window * 1000) : 0;
}
export function memoryMib(sample: Pick<RuntimeMetricSample, "memoryWorkingSetBytes">): number {
  return Number(sample.memoryWorkingSetBytes) / (1024 * 1024);
}

export function formatMilliCores(value: number): string {
  return value >= 1000 ? `${(value / 1000).toFixed(2)} 核` : `${Math.round(value)} 毫核`;
}
export function formatMib(value: number): string {
  return value >= 1024 ? `${(value / 1024).toFixed(2)} GiB` : `${Math.round(value * 10) / 10} MiB`;
}

export type MetricPoint = { time: number; cpu: number; memory: number };

// 汇总为两条时间序列（CPU / 内存）。多 Pod 时按秒对齐后求和，只做真实聚合，不补零。
export function buildMetricSeries(samples: readonly RuntimeMetricSample[]): { points: MetricPoint[]; podCount: number } {
  const buckets = new Map<number, MetricPoint>();
  const pods = new Set<string>();
  for (const sample of samples) {
    if (sample.podUid) pods.add(sample.podUid);
    const parsed = Date.parse(sample.collectedAt);
    if (!Number.isFinite(parsed)) continue;
    const time = Math.floor(parsed / 1000) * 1000;
    const bucket = buckets.get(time) ?? { time, cpu: 0, memory: 0 };
    bucket.cpu += cpuMilliCores(sample);
    bucket.memory += memoryMib(sample);
    buckets.set(time, bucket);
  }
  const points = [...buckets.values()].sort((a, b) => a.time - b.time);
  return { points, podCount: pods.size };
}

// 运行状态判定：NOT_DEPLOYED、空值视为未部署；STOPPED / STOPPING 视为未在运行。
// 仅这两种情况展示“应用未运行”空态，其余状态（含 UNKNOWN / UNHEALTHY / PENDING）照常请求真实数据。
export function isRuntimeActive(status: RuntimeStatus | undefined): boolean {
  const state = status?.observedState ?? "";
  return state !== "" && state !== "NOT_DEPLOYED" && state !== "STOPPED" && state !== "STOPPING";
}

export function runtimeStateLabel(status: RuntimeStatus | undefined): string {
  return runtimeStateMeta(status?.observedState).label;
}

export type RuntimePodStatusFilter = "ALL" | "READY" | "ABNORMAL" | "TERMINATING";

// Unified pod-table filter: podName and podIp are matched identically (trimmed,
// case-insensitive substring); the status filter relies only on the ready/deleting facts,
// never on phase wording. Optional zoneFilter matches pod.zone exactly when not "ALL".
export function filterRuntimePods(
  pods: readonly RuntimePod[],
  query: string,
  statusFilter: RuntimePodStatusFilter = "ALL",
  zoneFilter = "ALL",
): RuntimePod[] {
  const term = query.trim().toLocaleLowerCase();
  return pods.filter((pod) => {
    if (statusFilter === "READY" && (!pod.ready || pod.deleting)) return false;
    if (statusFilter === "TERMINATING" && !pod.deleting) return false;
    if (statusFilter === "ABNORMAL" && (pod.ready || pod.deleting)) return false;
    if (zoneFilter !== "ALL" && pod.zone !== zoneFilter) return false;
    if (!term) return true;
    return (
      pod.name.toLocaleLowerCase().includes(term) ||
      pod.podIp.toLocaleLowerCase().includes(term)
    );
  });
}

// Theme-aware semantic chart tokens used consistently across pod dots, tables, and multi-pod curves.
export const POD_SERIES_COLORS = [
  "var(--chart-1)",
  "var(--chart-2)",
  "var(--chart-3)",
  "var(--chart-4)",
  "var(--chart-5)",
  "var(--chart-6)",
  "var(--chart-7)",
  "var(--chart-8)",
] as const;

export function podSeriesColor(index: number): string {
  const safeIndex = Math.abs(index) % POD_SERIES_COLORS.length;
  return POD_SERIES_COLORS[safeIndex]!;
}

// Recharts interprets dots and hyphens in dataKeys carefully; normalize every pod UID to a safe key.
export function podSeriesKey(uid: string): string {
  return `p_${uid.replace(/[^a-zA-Z0-9_]/g, "_")}`;
}

export function buildPodColorMap(
  pods: readonly RuntimePod[],
  extraUids: readonly string[] = [],
): Map<string, string> {
  const map = new Map<string, string>();
  let index = 0;
  for (const pod of pods) {
    if (!pod.uid || map.has(pod.uid)) continue;
    map.set(pod.uid, podSeriesColor(index));
    index += 1;
  }
  for (const uid of extraUids) {
    if (!uid || map.has(uid)) continue;
    map.set(uid, podSeriesColor(index));
    index += 1;
  }
  return map;
}

export type MultiPodMetricField = "cpu" | "memory" | "networkRx" | "networkTx" | "diskRead" | "diskWrite";

export const MULTI_POD_METRIC_FIELDS: readonly MultiPodMetricField[] = [
  "cpu",
  "memory",
  "networkRx",
  "networkTx",
  "diskRead",
  "diskWrite",
];

export type PodSeriesDescriptor = {
  uid: string;
  key: string;
  label: string;
  color: string;
  isLive: boolean;
  pod?: RuntimePod;
};

export type PodMetricStats = {
  uid: string;
  latest: number | null;
  max: number | null;
  min: number | null;
  count: number;
};

export type MultiPodMetricRow = {
  time: number;
  [seriesKey: string]: number | null;
};

export type MultiPodMetricSeries = {
  descriptors: PodSeriesDescriptor[];
  rows: Record<MultiPodMetricField, MultiPodMetricRow[]>;
  stats: Record<MultiPodMetricField, Record<string, PodMetricStats>>;
  hasSamples: Record<MultiPodMetricField, boolean>;
  bucketMs: number;
};

// Choose an alignment bucket derived from real per-pod sampling intervals so staggered
// multi-node timestamps share one tooltip without inventing zero values.
function chooseAlignmentBucketMs(samples: readonly RuntimeMetricSample[]): number {
  const timesByPod = new Map<string, number[]>();
  const allTimes: number[] = [];
  for (const sample of samples) {
    const parsed = Date.parse(sample.collectedAt);
    if (!Number.isFinite(parsed)) continue;
    allTimes.push(parsed);
    const key = sample.podUid || "__unknown__";
    const list = timesByPod.get(key) ?? [];
    list.push(parsed);
    timesByPod.set(key, list);
  }
  let minPerPodGapMs = Infinity;
  for (const list of timesByPod.values()) {
    if (list.length < 2) continue;
    list.sort((a, b) => a - b);
    for (let i = 1; i < list.length; i += 1) {
      const gap = list[i]! - list[i - 1]!;
      if (gap > 0 && gap < minPerPodGapMs) minPerPodGapMs = gap;
    }
  }
  if (Number.isFinite(minPerPodGapMs)) {
    // Absorb minor worker scrape jitter (e.g. 25s..35s gaps on a 30s cadence) so staggered pods align.
    if (minPerPodGapMs >= 25_000) return 30_000;
    if (minPerPodGapMs >= 8_000) return 10_000;
    return 1_000;
  }
  if (timesByPod.size > 1 && allTimes.length > 1) {
    const span = Math.max(...allTimes) - Math.min(...allTimes);
    if (span > 0 && span <= 30_000) return 30_000;
  }
  return 1_000;
}

// Build per-pod time series for all 6 independent charts (CPU, memory, RX, TX, read, write).
// Absent I/O metrics stay null and missing pods keep honest short-UID exited labels.
export function buildMultiPodMetricSeries(
  samples: readonly RuntimeMetricSample[],
  livePods: readonly RuntimePod[],
  colorMap?: ReadonlyMap<string, string>,
): MultiPodMetricSeries {
  const liveByUid = new Map<string, RuntimePod>();
  for (const pod of livePods) {
    if (pod.uid) liveByUid.set(pod.uid, pod);
  }
  const sampleUids: string[] = [];
  const sampleUidSet = new Set<string>();
  for (const sample of samples) {
    if (!sample.podUid || sampleUidSet.has(sample.podUid)) continue;
    sampleUidSet.add(sample.podUid);
    sampleUids.push(sample.podUid);
  }
  const extraUids = sampleUids.filter((uid) => !liveByUid.has(uid));
  const resolvedColors = new Map<string, string>(colorMap ?? []);
  let nextColorIndex = resolvedColors.size;
  for (const pod of livePods) {
    if (!pod.uid || resolvedColors.has(pod.uid)) continue;
    resolvedColors.set(pod.uid, podSeriesColor(nextColorIndex));
    nextColorIndex += 1;
  }
  for (const uid of extraUids) {
    if (resolvedColors.has(uid)) continue;
    resolvedColors.set(uid, podSeriesColor(nextColorIndex));
    nextColorIndex += 1;
  }

  const descriptors: PodSeriesDescriptor[] = [];
  const descriptorByUid = new Map<string, PodSeriesDescriptor>();
  for (const pod of livePods) {
    if (!pod.uid || descriptorByUid.has(pod.uid)) continue;
    const desc: PodSeriesDescriptor = {
      uid: pod.uid,
      key: podSeriesKey(pod.uid),
      label: pod.name,
      color: resolvedColors.get(pod.uid) ?? podSeriesColor(0),
      isLive: true,
      pod,
    };
    descriptors.push(desc);
    descriptorByUid.set(pod.uid, desc);
  }
  for (const uid of extraUids) {
    const desc: PodSeriesDescriptor = {
      uid,
      key: podSeriesKey(uid),
      label: `已退出 (${uid.slice(0, 8)})`,
      color: resolvedColors.get(uid) ?? podSeriesColor(0),
      isLive: false,
    };
    descriptors.push(desc);
    descriptorByUid.set(uid, desc);
  }

  const bucketMs = chooseAlignmentBucketMs(samples);
  const bucketsByField: Record<MultiPodMetricField, Map<number, MultiPodMetricRow>> = {
    cpu: new Map(),
    memory: new Map(),
    networkRx: new Map(),
    networkTx: new Map(),
    diskRead: new Map(),
    diskWrite: new Map(),
  };
  // Track raw sample timestamps per (field, bucket, uid) so the latest measurement in each bucket wins.
  const latestSampleTimeByField: Record<MultiPodMetricField, Map<string, number>> = {
    cpu: new Map(),
    memory: new Map(),
    networkRx: new Map(),
    networkTx: new Map(),
    diskRead: new Map(),
    diskWrite: new Map(),
  };

  function recordPoint(field: MultiPodMetricField, bucketTime: number, sampleTime: number, desc: PodSeriesDescriptor, value: number) {
    const map = bucketsByField[field];
    const row = map.get(bucketTime) ?? { time: bucketTime };
    const slotKey = `${bucketTime}:${desc.uid}`;
    const prevTime = latestSampleTimeByField[field].get(slotKey);
    if (prevTime !== undefined && sampleTime < prevTime) return;
    latestSampleTimeByField[field].set(slotKey, sampleTime);
    row[desc.key] = value;
    map.set(bucketTime, row);
  }

  for (const sample of samples) {
    const desc = descriptorByUid.get(sample.podUid);
    if (!desc) continue;
    const parsed = Date.parse(sample.collectedAt);
    if (!Number.isFinite(parsed)) continue;
    const bucketTime = Math.floor(parsed / bucketMs) * bucketMs;
    recordPoint("cpu", bucketTime, parsed, desc, cpuMilliCores(sample));
    recordPoint("memory", bucketTime, parsed, desc, memoryMib(sample));
    if (sample.networkRxBytesPerSec !== undefined) {
      recordPoint("networkRx", bucketTime, parsed, desc, Number(sample.networkRxBytesPerSec));
    }
    if (sample.networkTxBytesPerSec !== undefined) {
      recordPoint("networkTx", bucketTime, parsed, desc, Number(sample.networkTxBytesPerSec));
    }
    if (sample.diskReadBytesPerSec !== undefined) {
      recordPoint("diskRead", bucketTime, parsed, desc, Number(sample.diskReadBytesPerSec));
    }
    if (sample.diskWriteBytesPerSec !== undefined) {
      recordPoint("diskWrite", bucketTime, parsed, desc, Number(sample.diskWriteBytesPerSec));
    }
  }

  const rows = {} as Record<MultiPodMetricField, MultiPodMetricRow[]>;
  const stats = {} as Record<MultiPodMetricField, Record<string, PodMetricStats>>;
  const hasSamples = {} as Record<MultiPodMetricField, boolean>;

  for (const field of MULTI_POD_METRIC_FIELDS) {
    const sortedRows = [...bucketsByField[field].values()].sort((a, b) => a.time - b.time);
    for (const row of sortedRows) {
      for (const desc of descriptors) {
        if (!(desc.key in row)) row[desc.key] = null;
      }
    }
    const fieldStats: Record<string, PodMetricStats> = {};
    for (const desc of descriptors) {
      let latest: number | null = null;
      let max: number | null = null;
      let min: number | null = null;
      let count = 0;
      for (const row of sortedRows) {
        const val = row[desc.key];
        if (val === null || val === undefined) continue;
        latest = val;
        max = max === null ? val : Math.max(max, val);
        min = min === null ? val : Math.min(min, val);
        count += 1;
      }
      fieldStats[desc.uid] = { uid: desc.uid, latest, max, min, count };
    }
    rows[field] = sortedRows;
    stats[field] = fieldStats;
    hasSamples[field] = sortedRows.length > 0;
  }

  return { descriptors, rows, stats, hasSamples, bucketMs };
}

export function formatLogClock(value: string): string {
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) return "—";
  return new Intl.DateTimeFormat("zh-CN", { hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false }).format(parsed);
}

export function formatMetricClock(time: number, withSeconds = false): string {
  return new Intl.DateTimeFormat("zh-CN", withSeconds ? { month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false } : { hour: "2-digit", minute: "2-digit", hour12: false }).format(time);
}

// 图表动画尊重系统的“减弱动态效果”设置；环境不支持 matchMedia 时按未开启处理。
export function usePrefersReducedMotion(): boolean {
  const [reduced, setReduced] = useState(() => typeof window !== "undefined" && typeof window.matchMedia === "function" && window.matchMedia("(prefers-reduced-motion: reduce)").matches);
  useEffect(() => {
    if (typeof window.matchMedia !== "function") return;
    const media = window.matchMedia("(prefers-reduced-motion: reduce)");
    const onChange = () => setReduced(media.matches);
    media.addEventListener("change", onChange);
    return () => media.removeEventListener("change", onChange);
  }, []);
  return reduced;
}
