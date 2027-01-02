import { useEffect, useMemo, useState } from "react";
import { Link } from "@tanstack/react-router";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Activity, Copy, RefreshCw, Rocket, ScrollText, Search } from "lucide-react";
import { toast } from "sonner";
import { InventoryService, type SystemComponent } from "../gen/platform/v1/inventory_pb";
import { WorkspaceService } from "../gen/platform/v1/resources_pb";
import { sessionOptions } from "../session";
import { PlatformSetup } from "./platform-setup";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Switch } from "../components/ui/switch";
import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "../components/ui/tooltip";
import { DataTable, Empty, Notice, QueryState } from "../components/console-kit";
import { RelativeTime, WorkerObservedAt } from "../components/relative-time";
import { formatBytesPerSec } from "../components/runtime-metrics";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge } from "../components/status-badge";
import { formatBytes } from "../lib/format";
import type { StatusTone } from "../lib/status";
import { errorMessage, formatTime, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";

// Target versions must be a plain semver release or an rc prerelease; the
// server enforces the same shape, this only guards against typos early.
const TARGET_VERSION_PATTERN = /^v\d+\.\d+\.\d+(-rc\.\d+)?$/;

const COMPONENT_ROLES: Record<string, string> = {
  "yumme-server": "控制面与 Web 控制台",
  "yumme-worker": "集群级执行内核（0 PVC）",
  "yumme-postgres": "PostgreSQL 业务数据库",
  "yumme-redis": "Redis 会话与频控缓存",
  "yumme-rustfs": "RustFS 对象存储（S3）",
  "yumme-registry": "内置轻量私有镜像仓库",
  "yumme-buildkit": "无状态 rootless BuildKit",
  traefik: "Traefik 入口与 ACME HTTPS 网关",
  "yumme-server-bootstrap": "数据库迁移与管理员初始化任务",
  "yumme-rustfs-init": "对象存储桶初始化任务",
};

function shortImageTag(image: string): string {
  if (!image) return "—";
  const withoutDigest = image.split("@")[0] ?? image;
  const lastSlash = withoutDigest.lastIndexOf("/");
  return lastSlash >= 0 ? withoutDigest.slice(lastSlash + 1) : withoutDigest;
}

const NORMAL_INIT_PHASE_RE = /^Init:\d+\/\d+$/;

function isTerminalPhase(phase: string): boolean {
  return phase === "Succeeded" || phase === "Failed";
}

function isInitializingPhase(phase: string): boolean {
  return (
    phase === "Pending" ||
    phase === "ContainerCreating" ||
    phase === "PodInitializing" ||
    phase === "Init:ContainerCreating" ||
    phase === "Init:PodInitializing" ||
    NORMAL_INIT_PHASE_RE.test(phase)
  );
}

function isInitFailurePhase(phase: string): boolean {
  return phase.startsWith("Init:") && !isInitializingPhase(phase);
}

function componentStatusMeta(item: SystemComponent): { label: string; tone: StatusTone } {
  if (item.phase === "Succeeded") return { label: "已完成", tone: "neutral" };
  if (item.ready && item.phase === "Running") return { label: "就绪", tone: "success" };
  if (isInitFailurePhase(item.phase)) return { label: item.phase || "异常", tone: "danger" };
  if (isInitializingPhase(item.phase)) return { label: "启动中", tone: "warning" };
  if (item.phase === "Running") return { label: "未就绪", tone: "warning" };
  return { label: item.phase || "异常", tone: "danger" };
}

const KIB = 1024;
const MIB = 1024 * KIB;
const GIB = 1024 * MIB;

export function formatCompactCpuMilli(value: bigint | undefined): string {
  if (value === undefined) return "—";
  const n = Number(value);
  if (!Number.isFinite(n) || n < 0) return "—";
  if (n < 1000) return `${Math.round(n)}m`;
  return `${(n / 1000).toFixed(2)} 核`;
}

export function formatCompactMemoryBytes(value: bigint | undefined): string {
  if (value === undefined) return "—";
  const b = Number(value);
  if (!Number.isFinite(b) || b < 0) return "—";
  if (b < KIB) return `${Math.round(b)} B`;
  if (b < MIB) return `${Math.round(b / KIB)} KiB`;
  if (b < GIB) return `${(b / MIB).toFixed(b >= 100 * MIB ? 0 : 1)} MiB`;
  return `${(b / GIB).toFixed(2)} GiB`;
}

export function formatCompactRate(value: bigint | undefined): string {
  if (value === undefined) return "—";
  const b = Number(value);
  if (!Number.isFinite(b) || b < 0) return "—";
  if (b < KIB) return `${Math.round(b)}B`;
  if (b < MIB) return `${(b / KIB).toFixed(b >= 100 * KIB ? 0 : 1)}K`;
  if (b < GIB) return `${(b / MIB).toFixed(b >= 100 * MIB ? 0 : 1)}M`;
  return `${(b / GIB).toFixed(1)}G`;
}

export type SystemComponentGroup = {
  key: string;
  namespace: string;
  name: string;
  workloadKind: string;
  workloadName: string;
  image: string;
  pods: SystemComponent[];
  representativePod: SystemComponent;
  status: { label: string; tone: StatusTone };
  allSucceeded: boolean;
  restarts: number;
  readyReplicas?: number;
  desiredReplicas?: number;
  cpuUsageMilli?: bigint;
  cpuSampledCount: number;
  memoryWorkingSetBytes?: bigint;
  memorySampledCount: number;
  networkRxBytesPerSec?: bigint;
  networkTxBytesPerSec?: bigint;
  networkRxSampledCount: number;
  networkTxSampledCount: number;
  diskReadBytesPerSec?: bigint;
  diskWriteBytesPerSec?: bigint;
  diskReadSampledCount: number;
  diskWriteSampledCount: number;
  runningPodCount: number;
  metricsCollectedAt: string;
  uniqueNodes: string[];
};

function sumOptionalBigInt(values: Array<bigint | undefined>): { sum?: bigint; count: number } {
  let total = 0n;
  let count = 0;
  for (const val of values) {
    if (val === undefined) continue;
    total += val;
    count += 1;
  }
  return count > 0 ? { sum: total, count } : { count: 0 };
}

function latestTimestamp(values: string[]): string {
  let best = "";
  let bestMs = -Infinity;
  for (const raw of values) {
    if (!raw) continue;
    const ms = Date.parse(raw);
    if (Number.isFinite(ms) && ms > bestMs) {
      bestMs = ms;
      best = raw;
    }
  }
  return best;
}

export function groupSystemComponents(components: readonly SystemComponent[]): SystemComponentGroup[] {
  const verifiedWorkloadKeys = new Set<string>();
  for (const comp of components) {
    if (!comp.workloadName) continue;
    if (comp.desiredReplicas !== undefined || comp.readyReplicas !== undefined) {
      verifiedWorkloadKeys.add(`${comp.namespace}/${comp.workloadKind || "Pod"}/${comp.workloadName}`);
    }
  }

  const buckets = new Map<string, SystemComponent[]>();
  const order: string[] = [];
  for (const comp of components) {
    let key: string;
    if (!comp.workloadName) {
      // Keep unverified/orphan pods isolated per pod so shared labels never merge into a healthy workload.
      key = `${comp.namespace}/Pod/${comp.podName}`;
    } else {
      const baseKey = `${comp.namespace}/${comp.workloadKind || "Pod"}/${comp.workloadName}`;
      if (comp.desiredReplicas === undefined && comp.readyReplicas === undefined && verifiedWorkloadKeys.has(baseKey)) {
        // Isolate UID-mismatched old DS/STS pods from a verified same-name workload while keeping
        // legacy/403-degraded workloads (where every pod lacks replica counts) grouped normally.
        key = `${baseKey}:unverified`;
      } else {
        key = baseKey;
      }
    }
    let list = buckets.get(key);
    if (!list) {
      list = [];
      buckets.set(key, list);
      order.push(key);
    }
    list.push(comp);
  }

  return order.map((key) => {
    const pods = [...(buckets.get(key) ?? [])].sort((a, b) => a.podName.localeCompare(b.podName));
    const rep = pods[0]!;
    const allSucceeded = pods.every((p) => p.phase === "Succeeded");
    const restarts = pods.reduce((acc, p) => acc + p.restarts, 0);
    const readyReplicas = pods.find((p) => p.readyReplicas !== undefined)?.readyReplicas;
    const desiredReplicas = pods.find((p) => p.desiredReplicas !== undefined)?.desiredReplicas;
    const workloadKind = pods.find((p) => p.workloadKind)?.workloadKind ?? "";
    const workloadName = pods.find((p) => p.workloadName)?.workloadName ?? "";

    const hasUnreadyLivePod = pods.some(
      (p) => !isTerminalPhase(p.phase) && (!p.ready || p.phase !== "Running"),
    );
    const hasInitializingPod = pods.some((p) => isInitializingPhase(p.phase));
    const hasInitFailurePod = pods.some((p) => isInitFailurePhase(p.phase));
    let status: { label: string; tone: StatusTone };
    if (allSucceeded) {
      status = { label: "已完成", tone: "neutral" };
    } else if (desiredReplicas !== undefined && readyReplicas !== undefined) {
      if (readyReplicas >= desiredReplicas && desiredReplicas > 0 && !hasUnreadyLivePod) {
        status = { label: "就绪", tone: "success" };
      } else if (readyReplicas > 0 && (readyReplicas < desiredReplicas || hasUnreadyLivePod)) {
        status = { label: "部分就绪", tone: "warning" };
      } else if (readyReplicas === 0 && hasInitializingPod && !hasInitFailurePod) {
        status = { label: "启动中", tone: "warning" };
      } else {
        status = { label: "异常", tone: "danger" };
      }
    } else {
      if (pods.every((p) => p.ready && p.phase === "Running")) {
        status = { label: "就绪", tone: "success" };
      } else if (hasInitializingPod && !hasInitFailurePod) {
        status = { label: "启动中", tone: "warning" };
      } else if (pods.some((p) => p.phase === "Running")) {
        status = { label: "未就绪", tone: "warning" };
      } else {
        status = { label: rep.phase || "异常", tone: "danger" };
      }
    }

    const activePods = pods.filter((p) => !isTerminalPhase(p.phase));
    const cpuAgg = sumOptionalBigInt(activePods.map((p) => p.cpuUsageMilli));
    const memAgg = sumOptionalBigInt(activePods.map((p) => p.memoryWorkingSetBytes));
    const rxAgg = sumOptionalBigInt(activePods.map((p) => p.networkRxBytesPerSec));
    const txAgg = sumOptionalBigInt(activePods.map((p) => p.networkTxBytesPerSec));
    const diskReadAgg = sumOptionalBigInt(activePods.map((p) => p.diskReadBytesPerSec));
    const diskWriteAgg = sumOptionalBigInt(activePods.map((p) => p.diskWriteBytesPerSec));

    const uniqueNodes: string[] = [];
    for (const p of pods) {
      if (p.nodeName && !uniqueNodes.includes(p.nodeName)) {
        uniqueNodes.push(p.nodeName);
      }
    }

    return {
      key,
      namespace: rep.namespace,
      name: rep.name,
      workloadKind,
      workloadName,
      image: rep.image,
      pods,
      representativePod: rep,
      status,
      allSucceeded,
      restarts,
      readyReplicas,
      desiredReplicas,
      cpuUsageMilli: cpuAgg.sum,
      cpuSampledCount: cpuAgg.count,
      memoryWorkingSetBytes: memAgg.sum,
      memorySampledCount: memAgg.count,
      networkRxBytesPerSec: rxAgg.sum,
      networkTxBytesPerSec: txAgg.sum,
      networkRxSampledCount: rxAgg.count,
      networkTxSampledCount: txAgg.count,
      diskReadBytesPerSec: diskReadAgg.sum,
      diskWriteBytesPerSec: diskWriteAgg.sum,
      diskReadSampledCount: diskReadAgg.count,
      diskWriteSampledCount: diskWriteAgg.count,
      runningPodCount: activePods.length,
      metricsCollectedAt: latestTimestamp(activePods.map((p) => p.metricsCollectedAt)),
      uniqueNodes,
    };
  });
}

type LogTarget = { namespace: string; podName: string; uid: string };

function podMatchesLogTarget(pod: SystemComponent, target: LogTarget): boolean {
  return (
    pod.namespace === target.namespace &&
    pod.podName === target.podName &&
    (target.uid === "" || (pod.uid ?? "") === "" || pod.uid === target.uid)
  );
}

function defaultLogPod(group: SystemComponentGroup): SystemComponent {
  const abnormal = group.pods.find((p) => !isTerminalPhase(p.phase) && (!p.ready || p.phase !== "Running"));
  if (abnormal) return abnormal;
  const byNewest = [...group.pods].sort((a, b) => {
    const ta = a.startedAt ? Date.parse(a.startedAt) : 0;
    const tb = b.startedAt ? Date.parse(b.startedAt) : 0;
    if (ta !== tb) return tb - ta;
    return a.podName.localeCompare(b.podName);
  });
  return byNewest[0] ?? group.representativePod;
}

function nodeLabel(group: SystemComponentGroup): string {
  if (group.uniqueNodes.length === 0) return "—";
  if (group.uniqueNodes.length === 1) return group.uniqueNodes[0]!;
  return `${group.uniqueNodes[0]} +${group.uniqueNodes.length - 1}`;
}

function formatCompactNetworkLine(group: SystemComponentGroup): string {
  if (group.networkRxBytesPerSec === undefined && group.networkTxBytesPerSec === undefined) return "—";
  const rx = group.networkRxBytesPerSec === undefined ? "—" : formatCompactRate(group.networkRxBytesPerSec);
  const tx = group.networkTxBytesPerSec === undefined ? "—" : formatCompactRate(group.networkTxBytesPerSec);
  return `↓${rx} ↑${tx}/s`;
}

function formatCompactDiskLine(group: SystemComponentGroup): string {
  if (group.diskReadBytesPerSec === undefined && group.diskWriteBytesPerSec === undefined) return "—";
  const r = group.diskReadBytesPerSec === undefined ? "—" : formatCompactRate(group.diskReadBytesPerSec);
  const w = group.diskWriteBytesPerSec === undefined ? "—" : formatCompactRate(group.diskWriteBytesPerSec);
  return `R ${r} W ${w}/s`;
}

// Normalize legacy control-plane "platform runtime node" wording to the current "cluster" term.
function normalizeClusterReason(reason: string): string {
  return reason.replace(/平台运行节点/g, "集群").replace("请先配置集群。", "请先接入集群并完成注册。");
}
function shortCommit(commit: string): string {
  return commit.slice(0, 7);
}

export function SystemStatusPage() {
  const session = useQuery(sessionOptions);
  const disabled = session.data?.systemStatusDisabled === true;
  const client = useQueryClient();
  const query = useRPC(
    InventoryService.method.listSystemComponents,
    {},
    { enabled: !disabled, refetchInterval: 15000 },
  );
  const upgradeQuery = useRPC(
    InventoryService.method.checkPlatformUpgrade,
    { forceRefresh: false },
    { enabled: !disabled },
  );
  const workspacesQuery = useRPC(
    WorkspaceService.method.listWorkspaces,
    { limit: 24, cursor: "" },
    { enabled: !disabled },
  );
  const upgrade = upgradeQuery.data;
  const [logTarget, setLogTarget] = useState<LogTarget | null>(null);
  // Upgrade dialog draft: undefined = closed; targetVersion prefilled from the
  // latest known release when available so a normal upgrade is one click.
  const [upgradeDraft, setUpgradeDraft] = useState<{ targetVersion: string; error: string }>();
  const [upgradeSubmitting, setUpgradeSubmitting] = useState(false);
  const [checkingUpdate, setCheckingUpdate] = useState(false);
  const trimmedTarget = upgradeDraft?.targetVersion.trim() ?? "";
  const versionInvalid = trimmedTarget !== "" && !TARGET_VERSION_PATTERN.test(trimmedTarget);

  // Forces a fresh upstream release check, then refreshes the cached banner
  // query; a plain forceRefresh=false read now returns the just-refreshed entry.
  async function refreshUpgradeInfo() {
    setCheckingUpdate(true);
    try {
      await platform.inventory.checkPlatformUpgrade({ forceRefresh: true });
      await invalidateMethods(client, ["CheckPlatformUpgrade"]);
    } catch (reason) {
      toast.error(errorMessage(reason));
    } finally {
      setCheckingUpdate(false);
    }
  }

  function openUpgradeDialog() {
    setUpgradeDraft({ targetVersion: upgrade?.latestVersion ?? "", error: "" });
  }

  // Triggers the controlled self-upgrade; on success the component list and the
  // upgrade check are both refetched so the banner reflects the rollout.
  async function submitUpgrade() {
    if (!upgradeDraft || upgradeSubmitting) return;
    const targetVersion = upgradeDraft.targetVersion.trim();
    if (!TARGET_VERSION_PATTERN.test(targetVersion)) {
      const message = "目标版本格式应为 vX.Y.Z 或 vX.Y.Z-rc.N，例如 v0.3.0、v0.3.0-rc.1。";
      setUpgradeDraft({ ...upgradeDraft, error: message });
      toast.error(message);
      return;
    }
    setUpgradeSubmitting(true);
    try {
      const response = await platform.inventory.triggerPlatformUpgrade({ targetVersion });
      toast.success(
        `已开始升级到 ${response.targetVersion || targetVersion}（迁移任务 ${response.migrateJobName}），可在组件列表观察滚动进度。`,
      );
      setUpgradeDraft(undefined);
      await invalidateMethods(client, ["ListSystemComponents", "CheckPlatformUpgrade"]);
    } catch (reason) {
      const message = errorMessage(reason);
      setUpgradeDraft((current) => (current ? { ...current, error: message } : current));
      toast.error(message);
    } finally {
      setUpgradeSubmitting(false);
    }
  }

  const components = query.data?.components ?? [];
  const groups = useMemo(() => groupSystemComponents(components), [components]);
  const resolvedLogSelection = useMemo<{ group: SystemComponentGroup; pod: SystemComponent } | null>(() => {
    if (!logTarget) return null;
    for (const group of groups) {
      const pod = group.pods.find((p) => podMatchesLogTarget(p, logTarget));
      if (pod) return { group, pod };
    }
    return null;
  }, [groups, logTarget]);

  useEffect(() => {
    if (!logTarget || !query.data || resolvedLogSelection) return;
    // Clear the target immediately once the anchored pod disappears or its UID changes
    // so subsequent polls never auto-reopen the dialog or switch to another instance.
    setLogTarget(null);
    toast.info("目标实例已退出或重建，已关闭日志窗口。");
  }, [logTarget, query.data, resolvedLogSelection]);
  const summary = useMemo(() => {
    const runningGroups = groups.filter((g) => !g.allSucceeded);
    const readyCount = runningGroups.filter((g) => g.status.tone === "success").length;
    const totalRestarts = groups.reduce((acc, g) => acc + g.restarts, 0);
    const runningPodCount = runningGroups.reduce((acc, g) => acc + g.runningPodCount, 0);
    const hasMultiReplica = groups.some((g) => g.pods.length > 1);
    return {
      totalGroups: groups.length,
      totalPods: components.length,
      runningTotal: runningGroups.length,
      runningPodCount,
      readyCount,
      totalRestarts,
      hasMultiReplica,
    };
  }, [components.length, groups]);

  if (disabled) {
    return (
      <section className="section space-y-4">
        <Notice>当前实例已通过控制面启动参数关闭系统组件只读观测（托管控制面模式）。</Notice>
      </section>
    );
  }

  return (
    <div className="space-y-6">
      <section className="section space-y-4">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div>
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="section-title">系统组件状态</h2>
              <Badge variant="outline">yumme-system</Badge>
              <Badge variant="secondary">只读观测</Badge>
            </div>
            <p className="mt-1 text-sm text-muted-foreground">
              预设展示当前集群中 Yumme 控制面、执行内核、数据面与 Traefik 网关的运行状态与容器日志，并提供受控的平台一键自升级。
            </p>
            {query.data?.observedAt && (
              <WorkerObservedAt value={query.data.observedAt} className="mt-1 text-xs text-muted-foreground" />
            )}
          </div>
          <Button size="sm" variant="outline" disabled={query.isFetching} onClick={() => void query.refetch()}>
            <RefreshCw className={query.isFetching ? "animate-spin" : ""} />
            刷新状态
          </Button>
        </div>

        <div className="rounded-lg border border-border bg-card p-4">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="min-w-0 space-y-1.5">
              <div className="flex flex-wrap items-center gap-2">
                <h3 className="text-[15px] font-semibold">平台版本与升级</h3>
                {upgrade && (
                  <>
                    <Badge variant="outline">{upgrade.currentVersion || "未知版本"}</Badge>
                    {upgrade.currentCommit && <code className="inline-code">{shortCommit(upgrade.currentCommit)}</code>}
                  </>
                )}
              </div>
              <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                {upgrade?.checkDisabled ? (
                  <span>已关闭自动版本检查（可手动输入版本号升级）</span>
                ) : upgrade?.checkError ? (
                  <span className="text-warning">版本检查失败：{upgrade.checkError}</span>
                ) : upgrade?.upgradeAvailable ? (
                  <>
                    <StatusBadge label={`有新版本可用：${upgrade.latestVersion}`} tone="warning" />
                    {upgrade.releaseUrl && (
                      <a
                        href={upgrade.releaseUrl}
                        target="_blank"
                        rel="noreferrer"
                        className="text-info underline-offset-2 hover:underline"
                      >
                        查看发布说明
                      </a>
                    )}
                  </>
                ) : upgrade?.latestVersion ? (
                  <StatusBadge label={`已是最新版本（${upgrade.latestVersion}）`} tone="success" />
                ) : upgradeQuery.error ? (
                  <span className="text-warning">版本检查失败：{errorMessage(upgradeQuery.error)}</span>
                ) : upgradeQuery.isPending ? (
                  <span>正在获取版本信息…</span>
                ) : (
                  <span>暂无版本检查结果</span>
                )}
                {upgrade && !upgrade.workerReady && (
                  <span className="inline-flex flex-wrap items-center gap-1.5">
                    <span>
                      升级通道未就绪：{normalizeClusterReason(upgrade.workerReason || "集群 worker 尚未接入，暂无法执行自升级")}
                    </span>
                    <Link className="text-link font-medium" to="/platform/clusters">
                      前往集群管理 →
                    </Link>
                  </span>
                )}
              </div>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Button
                size="sm"
                variant="outline"
                disabled={checkingUpdate || upgradeQuery.isFetching}
                onClick={() => void refreshUpgradeInfo()}
              >
                <RefreshCw className={checkingUpdate ? "animate-spin" : ""} />
                检查更新
              </Button>
              <Button
                size="sm"
                disabled={checkingUpdate || (upgrade !== undefined && !upgrade.workerReady)}
                onClick={openUpgradeDialog}
              >
                <Rocket />
                一键升级
              </Button>
            </div>
          </div>
        </div>

        <PlatformSetup
          workspaces={workspacesQuery.data?.workspaces ?? []}
          workspaceQuery={workspacesQuery}
        />

        <div className="grid grid-cols-2 gap-3 sm:grid-cols-4">
          <div className="rounded-lg border border-border bg-card p-3">
            <div className="text-xs text-muted-foreground">常驻组件就绪</div>
            <div className="mt-1 text-lg font-semibold tabular-nums text-foreground">
              {summary.readyCount} / {summary.runningTotal}
            </div>
            {summary.hasMultiReplica && (
              <div className="mt-0.5 text-[11px] tabular-nums text-muted-foreground">共 {summary.runningPodCount} 个实例</div>
            )}
          </div>
          <div className="rounded-lg border border-border bg-card p-3">
            <div className="text-xs text-muted-foreground">全部观测对象</div>
            <div className="mt-1 text-lg font-semibold tabular-nums text-foreground">{summary.totalGroups}</div>
            {summary.totalPods > summary.totalGroups && (
              <div className="mt-0.5 text-[11px] tabular-nums text-muted-foreground">{summary.totalPods} 个 Pod</div>
            )}
          </div>
          <div className="rounded-lg border border-border bg-card p-3">
            <div className="text-xs text-muted-foreground">累计重启次数</div>
            <div className="mt-1 text-lg font-semibold tabular-nums text-foreground">{summary.totalRestarts}</div>
          </div>
          <div className="rounded-lg border border-border bg-card p-3">
            <div className="text-xs text-muted-foreground">观测范围</div>
            <div className="mt-1 flex items-center gap-1.5 text-xs font-medium text-foreground sm:text-sm">
              <Activity className="size-4 shrink-0 text-muted-foreground" />
              <span>只读 · 零密钥</span>
            </div>
          </div>
        </div>

        <QueryState query={query} fallback={<TableSkeleton rows={6} cols={8} />}>
          {query.data?.reason ? (
            <div className="space-y-3">
              <Notice>{normalizeClusterReason(query.data.reason)}</Notice>
              <div>
                <Button variant="outline" size="sm" asChild>
                  <Link to="/platform/clusters">前往集群管理 →</Link>
                </Button>
              </div>
            </div>
          ) : groups.length === 0 && query.data?.truncated ? (
            <Notice tone="warning">系统组件 Pod 列表已被截断，本页未返回完整结果。</Notice>
          ) : groups.length === 0 ? (
            <Empty
              title="未发现平台系统组件"
              description="当前执行集群的 yumme-system 命名空间暂无运行中的 Pod（控制面外迁或尚未容器化部署时属正常情况）。"
            >
              <Button variant="outline" size="sm" asChild>
                <Link to="/platform/clusters">前往集群管理 →</Link>
              </Button>
            </Empty>
          ) : (
            <TooltipProvider delayDuration={150}>
              {query.data?.truncated && (
                <Notice tone="warning">系统组件 Pod 列表已被截断，仅展示部分结果。</Notice>
              )}
              <DataTable
                rows={groups}
                label="系统组件运行状态列表"
                columns={[
                  {
                    id: "component",
                    title: "组件",
                    headerClassName: "pl-3.5 pr-2",
                    className: "pl-3.5 pr-2 py-2.5 max-w-[172px] overflow-hidden",
                    cell: (group) => (
                      <div className="min-w-0 overflow-hidden">
                        <div className="flex min-w-0 items-center gap-1.5">
                          <span className="min-w-0 truncate font-medium text-foreground" title={group.name}>
                            {group.name}
                          </span>
                          {group.namespace !== "yumme-system" && (
                            <Badge variant="outline" className="shrink-0 px-1.5 py-0 text-[10px]">
                              {group.namespace}
                            </Badge>
                          )}
                        </div>
                        <div
                          className="mt-0.5 truncate text-[11px] text-muted-foreground"
                          title={COMPONENT_ROLES[group.name] ?? group.representativePod.podName}
                        >
                          {COMPONENT_ROLES[group.name] ?? group.representativePod.podName}
                        </div>
                      </div>
                    ),
                  },
                  {
                    id: "image",
                    title: "镜像",
                    headerClassName: "px-2",
                    className: "px-2 py-2.5 max-w-[122px] overflow-hidden",
                    cell: (group) => (
                      <div className="min-w-0 overflow-hidden">
                        <code className="inline-code block max-w-full truncate text-[11.5px]" title={group.image}>
                          {shortImageTag(group.image)}
                        </code>
                        <div
                          className="mt-0.5 truncate text-[11px] text-muted-foreground"
                          title={group.pods.map((p) => p.podName).join("\n")}
                        >
                          {group.pods.length > 1 ? `共 ${group.pods.length} 个实例` : group.representativePod.podName}
                        </div>
                      </div>
                    ),
                  },
                  {
                    id: "status",
                    title: "状态",
                    headerClassName: "px-2 whitespace-nowrap",
                    className: "px-2 py-2.5 whitespace-nowrap",
                    cell: (group) => (
                      <div className="space-y-0.5">
                        <StatusBadge label={group.status.label} tone={group.status.tone} />
                        <div>
                          {group.restarts > 0 ? (
                            <span className="text-[11px] font-medium text-warning">重启 {group.restarts} 次</span>
                          ) : (
                            <span className="text-[11px] tabular-nums text-muted-foreground">0 次重启</span>
                          )}
                        </div>
                      </div>
                    ),
                  },
                  {
                    id: "replicas",
                    title: "副本",
                    headerClassName: "px-2 text-center whitespace-nowrap",
                    className: "px-2 py-2.5 text-center whitespace-nowrap",
                    cell: (group) => {
                      const hasReplicas = group.readyReplicas !== undefined && group.desiredReplicas !== undefined;
                      const degraded = hasReplicas && group.readyReplicas! < group.desiredReplicas!;
                      const text = hasReplicas ? `${group.readyReplicas}/${group.desiredReplicas}` : "—";
                      return (
                        <Tooltip>
                          <TooltipTrigger asChild>
                            <span
                              className={
                                degraded
                                  ? "font-mono text-xs font-semibold tabular-nums text-warning"
                                  : "font-mono text-xs tabular-nums text-foreground"
                              }
                            >
                              {text}
                            </span>
                          </TooltipTrigger>
                          <TooltipContent>
                            <div className="space-y-1">
                              <div>
                                {group.workloadKind || "Pod"}
                                {group.workloadName ? ` · ${group.workloadName}` : ""}
                              </div>
                              {hasReplicas ? (
                                <div className="text-muted-foreground">
                                  就绪 {group.readyReplicas} / 期望 {group.desiredReplicas}
                                  {group.pods.length !== group.desiredReplicas
                                    ? `（当前 ${group.pods.length} 个实例，期望 ${group.desiredReplicas} 个）`
                                    : ""}
                                </div>
                              ) : (
                                <div className="text-muted-foreground">
                                  {group.workloadKind === "Job"
                                    ? "一次性任务，无常驻副本语义"
                                    : "当前无副本元数据（可能尚未上报或缺乏只读权限）"}
                                </div>
                              )}
                            </div>
                          </TooltipContent>
                        </Tooltip>
                      );
                    },
                  },
                  {
                    id: "compute",
                    title: "CPU / 内存",
                    headerClassName: "px-2 whitespace-nowrap",
                    className: "px-2 py-2.5 whitespace-nowrap font-mono text-[11.5px] tabular-nums",
                    cell: (group) => {
                      const cpuText = formatCompactCpuMilli(group.cpuUsageMilli);
                      const memText = formatCompactMemoryBytes(group.memoryWorkingSetBytes);
                      const partialCPU = group.runningPodCount > 1 && group.cpuSampledCount > 0 && group.cpuSampledCount < group.runningPodCount;
                      const partialMem = group.runningPodCount > 1 && group.memorySampledCount > 0 && group.memorySampledCount < group.runningPodCount;
                      return (
                        <Tooltip>
                          <TooltipTrigger asChild>
                            <div className="cursor-default space-y-0.5">
                              <div>
                                <span className="font-sans text-muted-foreground">CPU </span>
                                <span className="text-foreground">{cpuText}</span>
                              </div>
                              <div>
                                <span className="font-sans text-muted-foreground">内存 </span>
                                <span className="text-foreground">{memText}</span>
                              </div>
                            </div>
                          </TooltipTrigger>
                          <TooltipContent className="max-w-sm">
                            <div className="space-y-1 font-sans">
                              <div>
                                CPU：{group.cpuUsageMilli !== undefined ? `${group.cpuUsageMilli.toString()} m` : "暂未采样"}
                                {partialCPU ? `（已采样 ${group.cpuSampledCount}/${group.runningPodCount} 实例）` : ""}
                              </div>
                              <div>
                                内存：{group.memoryWorkingSetBytes !== undefined ? formatBytes(group.memoryWorkingSetBytes) : "暂未采样"}
                                {partialMem ? `（已采样 ${group.memorySampledCount}/${group.runningPodCount} 实例）` : ""}
                              </div>
                              {group.metricsCollectedAt && (
                                <div className="text-muted-foreground tabular-nums">采样时间：{formatTime(group.metricsCollectedAt)}</div>
                              )}
                              {group.pods.length > 1 && (
                                <div className="mt-1 space-y-0.5 border-t border-border pt-1 font-mono text-[11px]">
                                  {group.pods.map((p) => (
                                    <div key={`${p.namespace}/${p.podName}`} className="flex justify-between gap-3">
                                      <span className="truncate">{p.podName}</span>
                                      <span className="shrink-0 text-muted-foreground">
                                        {formatCompactCpuMilli(p.cpuUsageMilli)} / {formatCompactMemoryBytes(p.memoryWorkingSetBytes)}
                                      </span>
                                    </div>
                                  ))}
                                </div>
                              )}
                              {group.cpuUsageMilli === undefined && group.memoryWorkingSetBytes === undefined && (
                                <div className="text-muted-foreground">
                                  {group.allSucceeded
                                    ? "已完成任务不采集实时负载"
                                    : "尚在首次采样、未启用指标或 kubelet 暂不可达"}
                                </div>
                              )}
                            </div>
                          </TooltipContent>
                        </Tooltip>
                      );
                    },
                  },
                  {
                    id: "io",
                    title: "网络 / 磁盘 IO",
                    headerClassName: "px-2 whitespace-nowrap",
                    className: "px-2 py-2.5 whitespace-nowrap font-mono text-[11.5px] tabular-nums",
                    cell: (group) => {
                      const netLine = formatCompactNetworkLine(group);
                      const diskLine = formatCompactDiskLine(group);
                      const missingDisk = group.diskReadBytesPerSec === undefined || group.diskWriteBytesPerSec === undefined;
                      const missingNet = group.networkRxBytesPerSec === undefined || group.networkTxBytesPerSec === undefined;
                      const hasPartialNet =
                        group.runningPodCount > 1 &&
                        (group.networkRxSampledCount > 0 || group.networkTxSampledCount > 0) &&
                        (group.networkRxSampledCount < group.runningPodCount || group.networkTxSampledCount < group.runningPodCount);
                      const hasPartialDisk =
                        group.runningPodCount > 1 &&
                        (group.diskReadSampledCount > 0 || group.diskWriteSampledCount > 0) &&
                        (group.diskReadSampledCount < group.runningPodCount || group.diskWriteSampledCount < group.runningPodCount);
                      return (
                        <Tooltip>
                          <TooltipTrigger asChild>
                            <div className="cursor-default space-y-0.5">
                              <div>
                                <span className="font-sans text-muted-foreground">网 </span>
                                <span className="text-foreground">{netLine}</span>
                              </div>
                              {hasPartialNet && (
                                <div className="font-sans text-[10.5px] text-warning">
                                  RX {group.networkRxSampledCount}/{group.runningPodCount} · TX {group.networkTxSampledCount}/{group.runningPodCount}
                                </div>
                              )}
                              <div>
                                <span className="font-sans text-muted-foreground">盘 </span>
                                <span className="text-foreground">{diskLine}</span>
                              </div>
                              {hasPartialDisk && (
                                <div className="font-sans text-[10.5px] text-warning">
                                  读 {group.diskReadSampledCount}/{group.runningPodCount} · 写 {group.diskWriteSampledCount}/{group.runningPodCount}
                                </div>
                              )}
                            </div>
                          </TooltipTrigger>
                          <TooltipContent className="max-w-sm">
                            <div className="space-y-1 font-sans">
                              <div>
                                网络入站 RX：
                                {group.networkRxBytesPerSec !== undefined ? formatBytesPerSec(Number(group.networkRxBytesPerSec)) : "—"}
                                {" · 出站 TX："}
                                {group.networkTxBytesPerSec !== undefined ? formatBytesPerSec(Number(group.networkTxBytesPerSec)) : "—"}
                              </div>
                              <div>
                                磁盘读：
                                {group.diskReadBytesPerSec !== undefined ? formatBytesPerSec(Number(group.diskReadBytesPerSec)) : "—"}
                                {" · 写："}
                                {group.diskWriteBytesPerSec !== undefined ? formatBytesPerSec(Number(group.diskWriteBytesPerSec)) : "—"}
                              </div>
                              {group.runningPodCount > 1 && (hasPartialNet || hasPartialDisk) && (
                                <div className="text-muted-foreground">
                                  已采样实例：RX {group.networkRxSampledCount}/{group.runningPodCount} · TX {group.networkTxSampledCount}/{group.runningPodCount} · 读 {group.diskReadSampledCount}/{group.runningPodCount} · 写 {group.diskWriteSampledCount}/{group.runningPodCount}
                                </div>
                              )}
                              {!group.allSucceeded && (missingDisk || missingNet) && (
                                <div className="text-muted-foreground">
                                  当前节点 cAdvisor/cgroup 未上报块设备 IO 或尚在首次采样（缺失项不伪造为 0）
                                </div>
                              )}
                              {group.pods.length > 1 && (
                                <div className="mt-1 space-y-0.5 border-t border-border pt-1 font-mono text-[11px]">
                                  {group.pods.map((p) => (
                                    <div key={`${p.namespace}/${p.podName}`} className="flex justify-between gap-3">
                                      <span className="truncate">{p.podName}</span>
                                      <span className="shrink-0 text-muted-foreground">
                                        ↓{formatCompactRate(p.networkRxBytesPerSec)} ↑{formatCompactRate(p.networkTxBytesPerSec)}
                                      </span>
                                    </div>
                                  ))}
                                </div>
                              )}
                            </div>
                          </TooltipContent>
                        </Tooltip>
                      );
                    },
                  },
                  {
                    id: "node",
                    title: "节点与启动",
                    headerClassName: "px-2 whitespace-nowrap",
                    className: "px-2 py-2.5 whitespace-nowrap text-xs",
                    cell: (group) => {
                      const label = nodeLabel(group);
                      const startedAt = group.representativePod.startedAt;
                      const content = (
                        <div className="min-w-0 max-w-[132px] overflow-hidden text-xs">
                          <div className="truncate whitespace-nowrap font-medium text-foreground" title={label}>
                            {label}
                          </div>
                          <div className="text-[11px] text-muted-foreground">
                            {startedAt ? <RelativeTime value={startedAt} clampFuture /> : "—"}
                          </div>
                        </div>
                      );
                      if (group.pods.length <= 1) return content;
                      return (
                        <Tooltip>
                          <TooltipTrigger asChild>{content}</TooltipTrigger>
                          <TooltipContent className="max-w-sm">
                            <div className="space-y-0.5 font-mono text-[11px]">
                              {group.pods.map((p) => (
                                <div key={`${p.namespace}/${p.podName}`}>
                                  {p.podName} → {p.nodeName || "—"}
                                </div>
                              ))}
                            </div>
                          </TooltipContent>
                        </Tooltip>
                      );
                    },
                  },
                  {
                    id: "actions",
                    title: "操作",
                    headerClassName: "pl-2 pr-3.5 text-right whitespace-nowrap",
                    className: "pl-2 pr-3.5 py-2.5 text-right whitespace-nowrap",
                    cell: (group) => (
                      <Button
                        size="sm"
                        variant="outline"
                        className="h-7 whitespace-nowrap px-2.5 text-xs"
                        onClick={() => {
                          const initialPod = defaultLogPod(group);
                          setLogTarget({
                            namespace: initialPod.namespace,
                            podName: initialPod.podName,
                            uid: initialPod.uid ?? "",
                          });
                        }}
                      >
                        <ScrollText className="size-3.5" />
                        查看日志
                      </Button>
                    ),
                  },
                ]}
              />
            </TooltipProvider>
          )}
        </QueryState>
      </section>

      <SystemLogDialog
        group={resolvedLogSelection?.group ?? null}
        selectedPod={resolvedLogSelection?.pod ?? null}
        onSelectPod={(pod) =>
          setLogTarget({
            namespace: pod.namespace,
            podName: pod.podName,
            uid: pod.uid ?? "",
          })
        }
        onOpenChange={(open) => {
          if (!open) setLogTarget(null);
        }}
      />

      <Dialog open={upgradeDraft !== undefined} onOpenChange={(open) => !open && setUpgradeDraft(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>平台一键自升级</DialogTitle>
            <DialogDescription>升级按以下安全步骤自动执行；任一步骤失败会自动中止，不影响现网服务。</DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <ol className="space-y-1 text-xs leading-relaxed text-muted-foreground">
              <li>① 使用新镜像运行一次性数据库迁移 Job（失败则自动中止，现网服务零影响）</li>
              <li>② 滚动更新 yumme-server（/readyz 探针保障平滑切换）</li>
              <li>③ 更新 yumme-worker</li>
            </ol>
            <div className="grid gap-2 rounded-md border border-border bg-muted/40 p-3 text-xs sm:grid-cols-3">
              <div>
                <div className="text-muted-foreground">当前版本</div>
                <div className="mt-0.5 font-medium">{upgrade?.currentVersion || "未知"}</div>
              </div>
              <div>
                <div className="text-muted-foreground">目标版本</div>
                <div className="mt-0.5 font-medium tabular-nums">{trimmedTarget || "—"}</div>
              </div>
              <div className="min-w-0">
                <div className="text-muted-foreground">镜像前缀（仅信任该来源）</div>
                <code className="mt-0.5 block truncate font-medium" title={upgrade?.imagePrefix}>
                  {upgrade?.imagePrefix || "—"}
                </code>
              </div>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="upgrade-target-version">目标版本</Label>
              <Input
                id="upgrade-target-version"
                value={upgradeDraft?.targetVersion ?? ""}
                placeholder="v0.3.0"
                aria-invalid={versionInvalid}
                autoComplete="off"
                onChange={(event) =>
                  setUpgradeDraft((current) =>
                    current ? { ...current, targetVersion: event.target.value, error: "" } : current,
                  )
                }
              />
              <p className="text-xs text-muted-foreground">支持 vX.Y.Z 与 vX.Y.Z-rc.N（预发布），例如 v0.3.0、v0.3.0-rc.1。</p>
              {versionInvalid && (
                <p className="text-xs text-destructive">目标版本格式不正确，应为 vX.Y.Z 或 vX.Y.Z-rc.N（如 v0.3.0、v0.3.0-rc.1）。</p>
              )}
              {upgradeDraft?.error && <Notice tone="error">{upgradeDraft.error}</Notice>}
            </div>
            <DialogFooter className="gap-2">
              <Button variant="outline" disabled={upgradeSubmitting} onClick={() => setUpgradeDraft(undefined)}>
                取消
              </Button>
              <Button
                disabled={upgradeSubmitting || versionInvalid || trimmedTarget === ""}
                onClick={() => void submitUpgrade()}
              >
                {upgradeSubmitting ? "正在提交升级…" : "确认并开始升级"}
              </Button>
            </DialogFooter>
          </div>
        </DialogContent>
      </Dialog>
    </div>
  );
}

function SystemLogDialog({
  group,
  selectedPod,
  onSelectPod,
  onOpenChange,
}: {
  group: SystemComponentGroup | null;
  selectedPod: SystemComponent | null;
  onSelectPod: (pod: SystemComponent) => void;
  onOpenChange: (open: boolean) => void;
}) {
  const [tailLines, setTailLines] = useState("200");
  const [previous, setPrevious] = useState(false);
  const [filter, setFilter] = useState("");

  // Strictly bind to the parent-anchored pod; never fall back to defaultLogPod(group).
  const activePod = useMemo(() => {
    if (!group || !selectedPod) return null;
    const target: LogTarget = {
      namespace: selectedPod.namespace,
      podName: selectedPod.podName,
      uid: selectedPod.uid ?? "",
    };
    return group.pods.find((p) => podMatchesLogTarget(p, target)) ?? null;
  }, [group, selectedPod]);

  const isOpen = activePod !== null;
  useEffect(() => {
    if (!isOpen) {
      setPrevious(false);
      setFilter("");
    }
  }, [isOpen]);

  const activePodKey = activePod ? `${activePod.namespace}/${activePod.podName}` : "";

  const logQuery = useRPC(
    InventoryService.method.readSystemComponentLogs,
    {
      namespace: activePod?.namespace ?? "",
      podName: activePod?.podName ?? "",
      container: activePod?.container ?? "",
      tailLines: Number(tailLines) || 200,
      previous,
    },
    { enabled: activePod !== null },
  );

  const rawText = logQuery.data?.content ?? "";
  const displayedText = useMemo(() => {
    const term = filter.trim().toLocaleLowerCase();
    if (!term || !rawText) return rawText;
    return rawText
      .split("\n")
      .filter((line) => line.toLocaleLowerCase().includes(term))
      .join("\n");
  }, [rawText, filter]);

  async function copyLogs() {
    if (!displayedText) return;
    try {
      await navigator.clipboard.writeText(displayedText);
      toast.success("日志已复制到剪贴板");
    } catch {
      toast.error("复制失败，请手动选中复制");
    }
  }

  return (
    <Dialog
      open={isOpen}
      onOpenChange={(open) => {
        if (!open) {
          setPrevious(false);
          setFilter("");
        }
        onOpenChange(open);
      }}
    >
      <DialogContent className="max-w-4xl">
        <DialogHeader>
          <DialogTitle>组件容器日志 · {group?.name ?? ""}</DialogTitle>
          <DialogDescription>
            {activePod
              ? `${activePod.namespace} / ${activePod.podName}${activePod.container ? ` (${activePod.container})` : ""}`
              : ""}
          </DialogDescription>
        </DialogHeader>

        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            {group && group.pods.length > 1 && (
              <Select
                value={activePodKey}
                onValueChange={(nextKey) => {
                  const matched = group.pods.find((pod) => `${pod.namespace}/${pod.podName}` === nextKey);
                  if (matched) onSelectPod(matched);
                }}
              >
                <SelectTrigger className="w-56" aria-label="选择实例">
                  <SelectValue placeholder="选择副本实例" />
                </SelectTrigger>
                <SelectContent>
                  {group.pods.map((pod) => {
                    const key = `${pod.namespace}/${pod.podName}`;
                    const meta = componentStatusMeta(pod);
                    return (
                      <SelectItem key={key} value={key}>
                        {pod.podName} · {pod.nodeName || "未知节点"} · {meta.label}
                      </SelectItem>
                    );
                  })}
                </SelectContent>
              </Select>
            )}

            <Select value={tailLines} onValueChange={setTailLines}>
              <SelectTrigger className="w-36" aria-label="拉取行数">
                <SelectValue placeholder="尾部行数" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="100">最近 100 行</SelectItem>
                <SelectItem value="200">最近 200 行</SelectItem>
                <SelectItem value="500">最近 500 行</SelectItem>
                <SelectItem value="1000">最近 1000 行</SelectItem>
              </SelectContent>
            </Select>

            <label className="flex shrink-0 cursor-pointer items-center gap-2 whitespace-nowrap rounded-md border border-border px-2.5 py-1.5 text-xs text-foreground">
              <Switch checked={previous} onCheckedChange={setPrevious} aria-label="查看上次退出容器日志" />
              <span>上次退出日志</span>
            </label>

            <div className="relative w-40">
              <Search className="pointer-events-none absolute left-2.5 top-2.5 size-3.5 text-muted-foreground" />
              <Input
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                placeholder="筛选关键字..."
                className="h-8 pl-8 text-xs"
                aria-label="筛选日志关键字"
              />
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-2">
            <Button size="sm" variant="outline" disabled={!displayedText} onClick={() => void copyLogs()}>
              <Copy />
              复制
            </Button>
            <Button size="sm" variant="outline" disabled={logQuery.isFetching} onClick={() => void logQuery.refetch()}>
              <RefreshCw className={logQuery.isFetching ? "animate-spin" : ""} />
              刷新
            </Button>
          </div>
        </div>

        <QueryState query={logQuery} fallback={<TableSkeleton rows={5} cols={1} />}>
          {logQuery.data?.reason ? (
            <Notice>{logQuery.data.reason}</Notice>
          ) : (
            <div className="space-y-2">
              {logQuery.data?.truncated && (
                <Notice tone="warning">单次日志已达到 128 KiB 上限并截断，可减少行数或结合关键字查看。</Notice>
              )}
              {displayedText ? (
                <pre className="max-h-[55vh] overflow-auto rounded-md border border-border bg-muted/40 p-3 font-mono text-xs leading-relaxed whitespace-pre-wrap break-all text-foreground">
                  {displayedText}
                </pre>
              ) : (
                <Empty
                  title={filter.trim() ? "没有匹配的日志行" : "暂无日志输出"}
                  description={filter.trim() ? "尝试清空或调整筛选关键字。" : "该容器当前窗口内尚未输出标准日志。"}
                />
              )}
            </div>
          )}
        </QueryState>
      </DialogContent>
    </Dialog>
  );
}
