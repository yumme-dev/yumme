import { useEffect, useMemo, useState, type ReactNode } from "react";
import { Link, useParams } from "@tanstack/react-router";
import {
  Boxes,
  ChevronDown,
  ChevronRight,
  FileText,
  History,
  LoaderCircle,
  MoreHorizontal,
  Play,
  RefreshCw,
  RotateCcw,
  ScrollText,
  Search,
  SlidersHorizontal,
  Square,
  SquareTerminal,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { useQueryClient } from "@tanstack/react-query";
import type { RuntimePod, RuntimeStatus } from "../gen/platform/v1/deployment_pb";
import { DeploymentService } from "../gen/platform/v1/deployment_pb";
import type { ApplicationDeployment } from "../gen/platform/v1/resources_pb";
import { RuntimeConfigService } from "../gen/platform/v1/runtime_config_pb";
import {
  contextSearchParams,
  useApplication,
  useApplicationDeployment,
  useApplicationEnvironment,
} from "../pages/workspaces";
import { can, errorMessage, formatTime, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import {
  filterRuntimePods,
  formatMib,
  formatMilliCores,
  isRuntimeActive,
  runtimeStateLabel,
  type RuntimePodStatusFilter,
} from "../lib/runtime";
import { runtimePodStatusMeta, runtimeStateMeta } from "../lib/status";
import { Empty, Loading, Notice } from "./console-kit";
import { CopyableValue } from "./copyable-value";
import { RelativeTime } from "./relative-time";
import { StatusBadge, StatusFromMeta } from "./status-badge";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "./ui/dialog";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "./ui/dropdown-menu";
import { Input } from "./ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "./ui/table";
import { Tooltip, TooltipContent, TooltipTrigger } from "./ui/tooltip";

// Minimal shape of the runtime pods query result so pages can pass a useRPC result directly.
export type RuntimePodsQueryState = {
  isPending?: boolean;
  error?: unknown;
  isFetching?: boolean;
  refetch: () => unknown;
};

export type WorkbenchTab = "metrics" | "logs" | "terminal";

// Shared inactive/starting placeholder for the pods, logs, and metrics sections: while the status
// is still loading, the app is stopped/stopping, or not running yet, render a clean notice
// instead of live content so no runtime RPC fires unexpectedly.
export function RuntimeInactiveState({
  status,
  statusPending,
  label = "实例",
}: {
  status?: RuntimeStatus;
  statusPending?: boolean;
  label?: string;
}) {
  if (statusPending && !status) {
    return (
      <section className="section space-y-4" aria-label={label}>
        <Loading label="正在读取运行状态…" />
      </section>
    );
  }
  if (status?.observedState === "STOPPED" || status?.observedState === "STOPPING") {
    return (
      <section className="section space-y-4" aria-label={label}>
        <Notice tone="info">应用当前{runtimeStateLabel(status)}，无运行中的容器，启动后可在此查看与操作实例。</Notice>
      </section>
    );
  }
  if (!isRuntimeActive(status)) {
    return (
      <section className="section space-y-4" aria-label={label}>
        <p className="text-sm text-muted-foreground">
          应用当前状态为「{runtimeStateLabel(status)}」，尚无运行中的实例。完成部署上线后，此处将实时呈现实例列表与观测数据。
        </p>
      </section>
    );
  }
  return null;
}

function releaseBadge(pod: RuntimePod, servingReleaseId?: string, desiredReleaseId?: string): ReactNode {
  if (servingReleaseId && desiredReleaseId && desiredReleaseId !== servingReleaseId && pod.releaseId === desiredReleaseId) {
    return <Badge variant="secondary">新版本</Badge>;
  }
  if (pod.isCurrentRelease) return <Badge variant="secondary">当前版本</Badge>;
  if (pod.releaseId) return <Badge variant="outline">旧版本</Badge>;
  return null;
}

// Persistent 1-to-1 pod context bar rendered inside the Logs and Terminal tabs so the
// active target pod stays visible and switchable even when the upper pod table is collapsed.
export function PodContextBar({
  mode,
  pods,
  selectedPodName,
  podColorMap,
  canReadLogs,
  canExec,
  selectorLabel,
  onSelectPod,
  onOpenEvents,
  onOpenDetail,
  onCrossSwitch,
}: {
  mode: "logs" | "terminal";
  pods: readonly RuntimePod[];
  selectedPodName: string;
  podColorMap?: ReadonlyMap<string, string>;
  canReadLogs: boolean;
  canExec: boolean;
  selectorLabel: string;
  onSelectPod: (podName: string) => void;
  onOpenEvents?: (pod: RuntimePod) => void;
  onOpenDetail?: (pod: RuntimePod) => void;
  onCrossSwitch?: (podName: string) => void;
}) {
  const activePod = pods.find((pod) => pod.name === selectedPodName) ?? pods[0];
  if (!activePod) return null;
  const color = podColorMap?.get(activePod.uid);
  const canSwitchToOther = mode === "logs" ? canExec && !activePod.deleting : canReadLogs;

  return (
    <div
      role="region"
      aria-label="当前实例上下文"
      className="flex flex-wrap items-center gap-x-3 gap-y-2 rounded-lg border bg-surface-subtle/50 px-3 py-2 text-xs"
    >
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <span className="inline-flex shrink-0 items-center gap-1.5 font-medium text-muted-foreground">
          {color && (
            <span
              className="size-2 shrink-0 rounded-full"
              style={{ backgroundColor: color }}
              aria-hidden="true"
            />
          )}
          当前实例
        </span>
        <Select value={activePod.name} onValueChange={onSelectPod}>
          <SelectTrigger
            aria-label={selectorLabel}
            className="h-7 w-auto min-w-[12rem] max-w-[24rem] bg-card text-xs"
          >
            <SelectValue placeholder="选择实例" />
          </SelectTrigger>
          <SelectContent>
            {pods.map((pod) => {
              const statusText = pod.ready ? "就绪" : pod.deleting ? "终止中" : pod.phase || "未就绪";
              const restartHint = pod.restartCount > 0 ? ` · 重启 ${pod.restartCount} 次` : "";
              const ipHint = pod.podIp ? ` · ${pod.podIp}` : "";
              return (
                <SelectItem
                  key={pod.name}
                  value={pod.name}
                  disabled={mode === "terminal" && pod.deleting}
                >
                  {`${pod.name} (${statusText}${restartHint}${ipHint})`}
                </SelectItem>
              );
            })}
          </SelectContent>
        </Select>
      </div>

      <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-muted-foreground tabular-nums">
        <StatusFromMeta meta={runtimePodStatusMeta(activePod)} />
        {activePod.podIp && (
          <CopyableValue value={activePod.podIp} label="Pod IP" head={14} tail={4} />
        )}
        {activePod.nodeName && (
          <span className="max-w-[14rem] truncate font-mono" title={activePod.nodeName}>
            {activePod.nodeName}
          </span>
        )}
        {activePod.restartCount > 0 && (
          <Badge variant="outline" className="px-1.5 py-0 text-[10px] leading-4">
            重启 {activePod.restartCount} 次
          </Badge>
        )}
      </div>

      <div className="ml-auto flex flex-wrap items-center gap-1">
        {onOpenEvents && (
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-7 gap-1 px-2 text-xs"
            onClick={() => onOpenEvents(activePod)}
          >
            <ScrollText className="size-3.5" aria-hidden="true" />
            事件
          </Button>
        )}
        {onOpenDetail && (
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-7 px-2 text-xs"
            onClick={() => onOpenDetail(activePod)}
          >
            详情
          </Button>
        )}
        {onCrossSwitch && canSwitchToOther && (
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-7 gap-1 px-2 text-xs"
            onClick={() => onCrossSwitch(activePod.name)}
          >
            {mode === "logs" ? (
              <>
                <SquareTerminal className="size-3.5" aria-hidden="true" />
                进入终端
              </>
            ) : (
              <>
                <FileText className="size-3.5" aria-hidden="true" />
                查看日志
              </>
            )}
          </Button>
        )}
      </div>
    </div>
  );
}

type DeploymentTableRowModel = {
  slug: string;
  name: string;
  clusterName: string;
  observedState: string;
  desiredState: string;
  servingReleaseId: string;
  desiredReplicas: number;
  readyReplicas: number;
  configRevision: bigint;
  servingConfigRevision: bigint;
  lastObservedAt: string;
  updatedAt: string;
  generation: bigint;
  observedGeneration: bigint;
  isVirtual: boolean;
};

// Expandable deployments table with nested per-deployment pod sub-tables.
// Single deployments auto-expand; additional deployments fetch pod lists lazily only when expanded.
export function DeploymentsPodTable({
  deployments,
  activeDeploymentName,
  activeRuntimeType,
  onSelectDeployment,
  activeStatus,
  activeStatusPending,
  activePods,
  activePodsQuery,
  activeClusterName,
  servingReleaseId,
  desiredReleaseId,
  podColorMap,
  focusedPodName,
  activeWorkbenchTab,
  onOpenLogs,
  onOpenMetrics,
  onOpenTerminal,
  onOpenEvents,
  onOpenDetail,
  onOpenRestartPod,
  onDeploymentAction,
  expandActiveSignal,
}: {
  deployments: readonly ApplicationDeployment[];
  activeDeploymentName: string;
  activeRuntimeType?: string;
  onSelectDeployment: (slug: string) => void;
  activeStatus?: RuntimeStatus;
  activeStatusPending?: boolean;
  activePods: readonly RuntimePod[];
  activePodsQuery: RuntimePodsQueryState;
  activeClusterName?: string;
  servingReleaseId?: string;
  desiredReleaseId?: string;
  podColorMap: ReadonlyMap<string, string>;
  focusedPodName: string;
  activeWorkbenchTab: WorkbenchTab;
  onOpenLogs: (deploymentSlug: string, podName: string) => void;
  onOpenMetrics: (deploymentSlug: string, podUid: string) => void;
  onOpenTerminal: (deploymentSlug: string, podName: string) => void;
  onOpenEvents: (deploymentSlug: string, pod: RuntimePod) => void;
  onOpenDetail: (deploymentSlug: string, pod: RuntimePod) => void;
  onOpenRestartPod: (deploymentSlug: string, pod: RuntimePod, singleReplicaRisk: boolean) => void;
  onDeploymentAction: (deploymentSlug: string, action: "START" | "STOP" | "RESTART") => void;
  expandActiveSignal?: number;
}) {
  const app = useApplication();
  const { activeEnvironment } = useApplicationEnvironment();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const resolvedActiveSlug = activeDeploymentName || "default";
  const [search, setSearch] = useState("");
  // Keep explicit user toggles so changing active deployment only expands slots not manually collapsed.
  const [expandedSlugs, setExpandedSlugs] = useState<Record<string, boolean>>(() => ({
    [resolvedActiveSlug]: true,
  }));
  const [manuallyCollapsed, setManuallyCollapsed] = useState<Record<string, boolean>>({});

  useEffect(() => {
    if (manuallyCollapsed[resolvedActiveSlug]) return;
    setExpandedSlugs((prev) => (prev[resolvedActiveSlug] ? prev : { ...prev, [resolvedActiveSlug]: true }));
  }, [resolvedActiveSlug, manuallyCollapsed]);

  useEffect(() => {
    if (!expandActiveSignal) return;
    setManuallyCollapsed((prev) => {
      if (!prev[resolvedActiveSlug]) return prev;
      const next = { ...prev };
      delete next[resolvedActiveSlug];
      return next;
    });
    setExpandedSlugs((prev) => (prev[resolvedActiveSlug] ? prev : { ...prev, [resolvedActiveSlug]: true }));
  }, [expandActiveSignal, resolvedActiveSlug]);

  function toggleRow(slug: string) {
    setExpandedSlugs((prev) => {
      const nextExpanded = !prev[slug];
      setManuallyCollapsed((collapsed) => {
        if (nextExpanded) {
          if (!collapsed[slug]) return collapsed;
          const copy = { ...collapsed };
          delete copy[slug];
          return copy;
        }
        return { ...collapsed, [slug]: true };
      });
      return { ...prev, [slug]: nextExpanded };
    });
  }

  const rows = useMemo<DeploymentTableRowModel[]>(() => {
    if (deployments.length === 0) {
      return [
        {
          slug: resolvedActiveSlug,
          name: resolvedActiveSlug === "default" ? "默认部署" : resolvedActiveSlug,
          clusterName: activeClusterName || "",
          observedState: activeStatus?.observedState ?? "",
          desiredState: activeStatus?.desiredState ?? "",
          servingReleaseId: servingReleaseId || activeStatus?.servingReleaseId || "",
          desiredReplicas: activeStatus?.desiredReplicas ?? 0,
          readyReplicas: activeStatus?.readyReplicas ?? 0,
          configRevision: activeStatus?.servingConfigRevision ?? 0n,
          servingConfigRevision: activeStatus?.servingConfigRevision ?? 0n,
          lastObservedAt: activeStatus?.lastObservedAt ?? "",
          updatedAt: "",
          generation: activeStatus?.generation ?? 0n,
          observedGeneration: activeStatus?.observedGeneration ?? 0n,
          isVirtual: true,
        },
      ];
    }
    return deployments.map((item) => {
      const isActive = item.slug === resolvedActiveSlug;
      return {
        slug: item.slug,
        name: item.name || item.slug,
        clusterName: (isActive && activeClusterName) || item.clusterName || "",
        observedState: (isActive && activeStatus?.observedState) || item.observedState || "",
        desiredState: isActive ? (activeStatus?.desiredState ?? "") : "",
        servingReleaseId: (isActive && (servingReleaseId || activeStatus?.servingReleaseId)) || item.servingReleaseId || "",
        desiredReplicas: isActive && activeStatus ? activeStatus.desiredReplicas : item.desiredReplicas,
        readyReplicas: isActive && activeStatus ? activeStatus.readyReplicas : item.readyReplicas,
        configRevision: item.latestConfigRevision,
        servingConfigRevision: isActive && activeStatus ? activeStatus.servingConfigRevision : 0n,
        lastObservedAt: isActive ? (activeStatus?.lastObservedAt ?? "") : "",
        updatedAt: item.updatedAt,
        generation: isActive ? (activeStatus?.generation ?? 0n) : 0n,
        observedGeneration: isActive ? (activeStatus?.observedGeneration ?? 0n) : 0n,
        isVirtual: false,
      };
    });
  }, [deployments, resolvedActiveSlug, activeClusterName, activeStatus, servingReleaseId]);

  const term = search.trim().toLocaleLowerCase();
  const visibleRows = useMemo(() => {
    if (!term) return rows;
    return rows.filter(
      (row) =>
        row.name.toLocaleLowerCase().includes(term) ||
        row.slug.toLocaleLowerCase().includes(term) ||
        row.clusterName.toLocaleLowerCase().includes(term),
    );
  }, [rows, term]);

  return (
    <section className="section space-y-3" aria-label="部署与运行实例">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="section-title">部署与运行实例</h2>
            {rows.length > 1 && (
              <Badge variant="outline" className="tabular-nums">
                {rows.length} 个部署
              </Badge>
            )}
          </div>
          <p className="mt-0.5 text-xs text-muted-foreground">
            展开部署查看运行实例；点击实例操作直接联动下方监控、日志与终端。
          </p>
        </div>
        {rows.length > 1 && (
          <div className="relative min-w-0 w-full sm:w-56">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
            <Input
              type="search"
              aria-label="筛选部署名称或集群"
              placeholder="搜索部署名或集群"
              value={search}
              onChange={(event) => setSearch(event.target.value)}
              className="h-8 pl-8 pr-8 text-xs [&::-webkit-search-cancel-button]:hidden"
            />
            {search && (
              <button
                type="button"
                aria-label="清空部署筛选"
                onClick={() => setSearch("")}
                className="absolute right-2 top-1/2 flex size-5 -translate-y-1/2 items-center justify-center rounded-sm text-muted-foreground hover:bg-accent hover:text-foreground"
              >
                <X className="size-3.5" />
              </button>
            )}
          </div>
        )}
      </div>

      {visibleRows.length === 0 ? (
        <Empty title="没有匹配的部署" description="调整搜索关键词后再试。">
          <Button type="button" variant="outline" size="sm" onClick={() => setSearch("")}>
            重置
          </Button>
        </Empty>
      ) : (
        <div className="min-w-0 overflow-hidden rounded-lg border">
          <Table aria-label="部署列表">
            <TableHeader>
              <TableRow>
                <TableHead className="w-10" aria-label="展开状态" />
                <TableHead className="whitespace-nowrap">部署名称</TableHead>
                <TableHead className="whitespace-nowrap">部署集群</TableHead>
                <TableHead className="whitespace-nowrap">实例数</TableHead>
                <TableHead className="whitespace-nowrap">状态</TableHead>
                <TableHead className="whitespace-nowrap">服务版本 / 配置</TableHead>
                <TableHead className="whitespace-nowrap">最后观测</TableHead>
                <TableHead className="whitespace-nowrap text-right">操作</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {visibleRows.map((row) => {
                const isActive = row.slug === resolvedActiveSlug;
                const expanded = Boolean(expandedSlugs[row.slug]);
                const hasServing = Boolean(row.servingReleaseId) || (row.observedState !== "" && row.observedState !== "NOT_DEPLOYED");
                const canStart = can(app, "runtime:write") && hasServing && row.observedState === "STOPPED";
                const canStop =
                  can(app, "runtime:write") &&
                  hasServing &&
                  row.observedState !== "STOPPED" &&
                  row.observedState !== "NOT_DEPLOYED";
                const canRestart =
                  can(app, "deployment:write") &&
                  hasServing &&
                  row.observedState !== "STOPPED" &&
                  row.observedState !== "NOT_DEPLOYED";
                const startReason = !hasServing
                  ? "尚未部署，请先部署新版本"
                  : row.observedState !== "STOPPED"
                    ? "应用未处于停止状态，无需启动"
                    : undefined;
                const restartReason = !hasServing
                  ? "尚未部署，请先部署新版本"
                  : row.observedState === "STOPPED"
                    ? "应用已停止，请先启动"
                    : undefined;
                const stopReason = !hasServing
                  ? "尚未部署，无运行中的实例可停止"
                  : row.observedState === "STOPPED"
                    ? "应用已处于停止状态"
                    : undefined;
                const linkSearch = contextSearchParams(activeEnvironment, row.slug) as never;
                const outOfSync = isActive && row.observedGeneration !== row.generation && row.generation > 0n;

                return (
                  <DeploymentRowGroup
                    key={row.slug}
                    row={row}
                    isActive={isActive}
                    showActiveBadge={rows.length > 1}
                    expanded={expanded}
                    outOfSync={outOfSync}
                    onToggle={() => toggleRow(row.slug)}
                    onSelect={() => {
                      if (!isActive) onSelectDeployment(row.slug);
                    }}
                    canStart={canStart}
                    canStop={canStop}
                    canRestart={canRestart}
                    startReason={startReason}
                    stopReason={stopReason}
                    restartReason={restartReason}
                    canWriteRuntime={can(app, "runtime:write")}
                    canWriteDeploy={can(app, "deployment:write") && !(isActive && activeRuntimeType === "CRONJOB")}
                    canReadConfig={can(app, "config:read")}
                    canReadDeploy={can(app, "deployment:read")}
                    workspaceSlug={workspaceSlug}
                    applicationSlug={app.name}
                    linkSearch={linkSearch}
                    onDeploymentAction={onDeploymentAction}
                  >
                    {isActive ? (
                      <DeploymentPodsSubPanel
                        deploymentSlug={row.slug}
                        isActiveDeployment
                        status={activeStatus}
                        statusPending={activeStatusPending}
                        pods={activePods}
                        podsQuery={activePodsQuery}
                        clusterName={row.clusterName}
                        servingReleaseId={servingReleaseId || activeStatus?.servingReleaseId}
                        desiredReleaseId={desiredReleaseId}
                        podColorMap={podColorMap}
                        focusedPodName={focusedPodName}
                        activeWorkbenchTab={activeWorkbenchTab}
                        onOpenLogs={onOpenLogs}
                        onOpenMetrics={onOpenMetrics}
                        onOpenTerminal={onOpenTerminal}
                        onOpenEvents={onOpenEvents}
                        onOpenDetail={onOpenDetail}
                        onOpenRestartPod={onOpenRestartPod}
                      />
                    ) : (
                      <LazyDeploymentPodsSubPanel
                        deploymentSlug={row.slug}
                        fallbackClusterName={row.clusterName}
                        activeWorkbenchTab={activeWorkbenchTab}
                        onOpenLogs={onOpenLogs}
                        onOpenMetrics={onOpenMetrics}
                        onOpenTerminal={onOpenTerminal}
                        onOpenEvents={onOpenEvents}
                        onOpenDetail={onOpenDetail}
                        onOpenRestartPod={onOpenRestartPod}
                      />
                    )}
                  </DeploymentRowGroup>
                );
              })}
            </TableBody>
          </Table>
        </div>
      )}
    </section>
  );
}

function DeploymentRowGroup({
  row,
  isActive,
  showActiveBadge,
  expanded,
  outOfSync,
  onToggle,
  onSelect,
  canStart,
  canStop,
  canRestart,
  startReason,
  stopReason,
  restartReason,
  canWriteRuntime,
  canWriteDeploy,
  canReadConfig,
  canReadDeploy,
  workspaceSlug,
  applicationSlug,
  linkSearch,
  onDeploymentAction,
  children,
}: {
  row: DeploymentTableRowModel;
  isActive: boolean;
  showActiveBadge: boolean;
  expanded: boolean;
  outOfSync: boolean;
  onToggle: () => void;
  onSelect: () => void;
  canStart: boolean;
  canStop: boolean;
  canRestart: boolean;
  startReason?: string;
  stopReason?: string;
  restartReason?: string;
  canWriteRuntime: boolean;
  canWriteDeploy: boolean;
  canReadConfig: boolean;
  canReadDeploy: boolean;
  workspaceSlug: string;
  applicationSlug: string;
  linkSearch: never;
  onDeploymentAction: (deploymentSlug: string, action: "START" | "STOP" | "RESTART") => void;
  children: ReactNode;
}) {
  return (
    <>
      <TableRow
        data-state={isActive && showActiveBadge ? "selected" : undefined}
        className={isActive && showActiveBadge ? "bg-brand-soft/25" : undefined}
      >
        <TableCell className="w-10 pr-0">
          <Tooltip>
            <TooltipTrigger asChild>
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="size-7 px-0"
                aria-expanded={expanded}
                aria-label={expanded ? "收起 Pod 实例" : "展开 Pod 实例"}
                onClick={onToggle}
              >
                {expanded ? (
                  <ChevronDown className="size-4" aria-hidden="true" />
                ) : (
                  <ChevronRight className="size-4" aria-hidden="true" />
                )}
              </Button>
            </TooltipTrigger>
            <TooltipContent>{expanded ? "收起 Pod 实例" : "展开 Pod 实例"}</TooltipContent>
          </Tooltip>
        </TableCell>
        <TableCell className="min-w-[8.5rem] whitespace-nowrap">
          <div className="flex flex-wrap items-center gap-1.5">
            {showActiveBadge && !isActive ? (
              <button
                type="button"
                onClick={onSelect}
                className="text-left font-medium text-foreground underline-offset-2 hover:text-primary hover:underline"
              >
                {row.name}
              </button>
            ) : (
              <span className="font-medium text-foreground">{row.name}</span>
            )}
            <Badge variant="outline" className="font-mono text-[10px]">
              {row.slug}
            </Badge>
            {showActiveBadge && isActive && (
              <Badge variant="secondary" className="text-[10px]">
                当前观测
              </Badge>
            )}
          </div>
        </TableCell>
        <TableCell className="whitespace-nowrap font-mono text-xs text-muted-foreground">
          {row.clusterName || "—"}
        </TableCell>
        <TableCell className="whitespace-nowrap">
          {row.desiredReplicas > 0 || row.observedState === "STOPPED" ? (
            <StatusBadge
              label={`副本 ${row.readyReplicas} / ${row.desiredReplicas}`}
              tone={
                row.desiredReplicas > 0
                  ? row.readyReplicas === row.desiredReplicas
                    ? "success"
                    : "warning"
                  : "neutral"
              }
            />
          ) : (
            <span className="text-xs text-muted-foreground">—</span>
          )}
        </TableCell>
        <TableCell className="whitespace-nowrap">
          <div className="flex flex-wrap items-center gap-1.5">
            <StatusFromMeta meta={runtimeStateMeta(row.observedState)} />
            {outOfSync && (
              <span
                className="text-[11px] text-warning"
                title={`观测代次 ${row.observedGeneration.toString()} / 期望代次 ${row.generation.toString()}`}
              >
                同步中
              </span>
            )}
          </div>
        </TableCell>
        <TableCell className="text-xs tabular-nums">
          <div className="space-y-0.5">
            <div>
              {row.servingReleaseId ? (
                <CopyableValue value={row.servingReleaseId} label="服务版本 ID" head={10} tail={4} />
              ) : (
                <span className="text-muted-foreground">尚无服务版本</span>
              )}
            </div>
            {(row.servingConfigRevision > 0n || row.configRevision > 0n) && (
              <p className="text-[11px] text-muted-foreground">
                {row.servingConfigRevision > 0n
                  ? `生效配置 v${row.servingConfigRevision.toString()}`
                  : `配置 v${row.configRevision.toString()}`}
              </p>
            )}
          </div>
        </TableCell>
        <TableCell className="whitespace-nowrap text-xs text-muted-foreground">
          <RelativeTime value={row.lastObservedAt || row.updatedAt} fallback="尚无样本" />
        </TableCell>
        <TableCell className="whitespace-nowrap text-right">
          <div className="flex flex-nowrap items-center justify-end gap-1 whitespace-nowrap">
            {canWriteRuntime && (
              canStart ? (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-7 gap-1 px-2 text-xs"
                  onClick={() => onDeploymentAction(row.slug, "START")}
                >
                  <Play className="size-3" />
                  启动
                </Button>
              ) : (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <span tabIndex={0}>
                      <Button type="button" variant="outline" size="sm" className="h-7 gap-1 px-2 text-xs" disabled>
                        <Play className="size-3" />
                        启动
                      </Button>
                    </span>
                  </TooltipTrigger>
                  <TooltipContent>{startReason}</TooltipContent>
                </Tooltip>
              )
            )}
            {canWriteDeploy && (
              canRestart ? (
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-7 gap-1 px-2 text-xs"
                  onClick={() => onDeploymentAction(row.slug, "RESTART")}
                >
                  <RotateCcw className="size-3" />
                  重启
                </Button>
              ) : (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <span tabIndex={0}>
                      <Button type="button" variant="outline" size="sm" className="h-7 gap-1 px-2 text-xs" disabled>
                        <RotateCcw className="size-3" />
                        重启
                      </Button>
                    </span>
                  </TooltipTrigger>
                  <TooltipContent>{restartReason}</TooltipContent>
                </Tooltip>
              )
            )}
            {canWriteRuntime && (
              canStop ? (
                <Button
                  type="button"
                  variant="destructive"
                  size="sm"
                  className="h-7 gap-1 px-2 text-xs"
                  onClick={() => onDeploymentAction(row.slug, "STOP")}
                >
                  <Square className="size-3" />
                  停止
                </Button>
              ) : (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <span tabIndex={0}>
                      <Button type="button" variant="outline" size="sm" className="h-7 gap-1 px-2 text-xs" disabled>
                        <Square className="size-3" />
                        停止
                      </Button>
                    </span>
                  </TooltipTrigger>
                  <TooltipContent>{stopReason}</TooltipContent>
                </Tooltip>
              )
            )}
            {canReadConfig && (
              <Button variant="ghost" size="sm" className="h-7 gap-1 px-2 text-xs" asChild>
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                  params={{ workspaceSlug, applicationSlug }}
                  search={linkSearch}
                >
                  <SlidersHorizontal className="size-3" aria-hidden="true" />
                  配置
                </Link>
              </Button>
            )}
            {canReadDeploy && (
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="size-7 px-0"
                    aria-label={`部署更多操作：${row.slug}`}
                  >
                    <MoreHorizontal className="size-3.5" aria-hidden="true" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  <DropdownMenuItem asChild>
                    <Link
                      to="/w/$workspaceSlug/apps/$applicationSlug/deployments/releases"
                      params={{ workspaceSlug, applicationSlug }}
                      search={linkSearch}
                    >
                      <History className="size-3.5" />
                      发布记录
                    </Link>
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            )}
          </div>
        </TableCell>
      </TableRow>
      {expanded && (
        <TableRow className="hover:bg-transparent">
          <TableCell colSpan={8} className="min-w-0 bg-surface-subtle/30 p-0">
            <div className="w-0 min-w-full border-l-2 border-l-primary/70 p-3 sm:p-4">
              {children}
            </div>
          </TableCell>
        </TableRow>
      )}
    </>
  );
}

// Lazily loads pod and status data only while a non-active deployment row is expanded.
function LazyDeploymentPodsSubPanel({
  deploymentSlug,
  fallbackClusterName,
  activeWorkbenchTab,
  onOpenLogs,
  onOpenMetrics,
  onOpenTerminal,
  onOpenEvents,
  onOpenDetail,
  onOpenRestartPod,
}: {
  deploymentSlug: string;
  fallbackClusterName: string;
  activeWorkbenchTab: WorkbenchTab;
  onOpenLogs: (deploymentSlug: string, podName: string) => void;
  onOpenMetrics: (deploymentSlug: string, podUid: string) => void;
  onOpenTerminal: (deploymentSlug: string, podName: string) => void;
  onOpenEvents: (deploymentSlug: string, pod: RuntimePod) => void;
  onOpenDetail: (deploymentSlug: string, pod: RuntimePod) => void;
  onOpenRestartPod: (deploymentSlug: string, pod: RuntimePod, singleReplicaRisk: boolean) => void;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const statusQuery = useRPC(
    DeploymentService.method.getRuntimeStatus,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: deploymentSlug,
    },
    { enabled: can(app, "runtime:read") },
  );
  const statusData = statusQuery.data?.status;
  const podsQuery = useRPC(
    DeploymentService.method.listRuntimePods,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: deploymentSlug,
    },
    { enabled: can(app, "runtime:read") && isRuntimeActive(statusData) },
  );

  return (
    <DeploymentPodsSubPanel
      deploymentSlug={deploymentSlug}
      isActiveDeployment={false}
      status={statusData}
      statusPending={statusQuery.isPending}
      pods={podsQuery.data?.pods ?? []}
      podsQuery={podsQuery}
      clusterName={podsQuery.data?.clusterName || fallbackClusterName}
      servingReleaseId={podsQuery.data?.servingReleaseId || statusData?.servingReleaseId}
      desiredReleaseId={podsQuery.data?.desiredReleaseId}
      podColorMap={new Map()}
      focusedPodName=""
      activeWorkbenchTab={activeWorkbenchTab}
      onOpenLogs={onOpenLogs}
      onOpenMetrics={onOpenMetrics}
      onOpenTerminal={onOpenTerminal}
      onOpenEvents={onOpenEvents}
      onOpenDetail={onOpenDetail}
      onOpenRestartPod={onOpenRestartPod}
    />
  );
}

function DeploymentPodsSubPanel({
  deploymentSlug,
  isActiveDeployment,
  status,
  statusPending,
  pods,
  podsQuery,
  clusterName,
  servingReleaseId,
  desiredReleaseId,
  podColorMap,
  focusedPodName,
  activeWorkbenchTab,
  onOpenLogs,
  onOpenMetrics,
  onOpenTerminal,
  onOpenEvents,
  onOpenDetail,
  onOpenRestartPod,
}: {
  deploymentSlug: string;
  isActiveDeployment: boolean;
  status?: RuntimeStatus;
  statusPending?: boolean;
  pods: readonly RuntimePod[];
  podsQuery: RuntimePodsQueryState;
  clusterName?: string;
  servingReleaseId?: string;
  desiredReleaseId?: string;
  podColorMap: ReadonlyMap<string, string>;
  focusedPodName: string;
  activeWorkbenchTab: WorkbenchTab;
  onOpenLogs: (deploymentSlug: string, podName: string) => void;
  onOpenMetrics: (deploymentSlug: string, podUid: string) => void;
  onOpenTerminal: (deploymentSlug: string, podName: string) => void;
  onOpenEvents: (deploymentSlug: string, pod: RuntimePod) => void;
  onOpenDetail: (deploymentSlug: string, pod: RuntimePod) => void;
  onOpenRestartPod: (deploymentSlug: string, pod: RuntimePod, singleReplicaRisk: boolean) => void;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const [query, setQuery] = useState("");
  const [statusFilter, setStatusFilter] = useState<RuntimePodStatusFilter>("ALL");
  const [zoneFilter, setZoneFilter] = useState("ALL");

  const configQuery = useRPC(
    RuntimeConfigService.method.getRuntimeConfig,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: deploymentSlug,
    },
    { enabled: can(app, "config:read") },
  );
  const resources = configQuery.data?.config?.resources;

  const zones = useMemo(
    () => [...new Set(pods.map((pod) => pod.zone).filter(Boolean))].sort(),
    [pods],
  );
  const filtered = useMemo(
    () => filterRuntimePods(pods, query, statusFilter, zoneFilter),
    [pods, query, statusFilter, zoneFilter],
  );
  const filterActive = query.trim() !== "" || statusFilter !== "ALL" || zoneFilter !== "ALL";
  const readyCount = pods.filter((pod) => pod.ready && !pod.deleting).length;
  const singleReplicaRisk = (status?.desiredReplicas ?? 0) <= 1 || readyCount <= 1;

  if (
    (statusPending && !status) ||
    status?.observedState === "STOPPED" ||
    status?.observedState === "STOPPING" ||
    !isRuntimeActive(status)
  ) {
    return <RuntimeInactiveState status={status} statusPending={statusPending} label="实例" />;
  }

  return (
    <div className="min-w-0 space-y-3" role="region" aria-label="实例">
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground tabular-nums">
          {clusterName && (
            <span>
              集群：<span className="font-mono text-foreground">{clusterName}</span>
            </span>
          )}
          {resources && (
            <span>
              配额：CPU {Number(resources.cpuRequestMilli) > 0 ? formatMilliCores(Number(resources.cpuRequestMilli)) : "—"}
              {" / "}
              {Number(resources.cpuLimitMilli) > 0 ? formatMilliCores(Number(resources.cpuLimitMilli)) : "—"}
              {" · 内存 "}
              {Number(resources.memoryRequestMib) > 0 ? formatMib(Number(resources.memoryRequestMib)) : "—"}
              {" / "}
              {Number(resources.memoryLimitMib) > 0 ? formatMib(Number(resources.memoryLimitMib)) : "—"}
            </span>
          )}
        </div>
        <div className="ml-auto flex min-w-0 flex-wrap items-center justify-end gap-2">
          <div className="relative min-w-0 w-full sm:w-48">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
            <Input
              type="search"
              aria-label="筛选 Pod 名称或 IP"
              placeholder="输入 Pod 名称或 IP 进行筛选"
              value={query}
              onChange={(event) => setQuery(event.target.value)}
              className="h-8 bg-card pl-8 pr-8 text-xs [&::-webkit-search-cancel-button]:hidden"
            />
            {query && (
              <button
                type="button"
                aria-label="清空实例筛选关键词"
                onClick={() => setQuery("")}
                className="absolute right-2 top-1/2 flex size-5 -translate-y-1/2 items-center justify-center rounded-sm text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
              >
                <X className="size-3.5" />
              </button>
            )}
          </div>
          <Select value={statusFilter} onValueChange={(value) => setStatusFilter(value as RuntimePodStatusFilter)}>
            <SelectTrigger aria-label="筛选实例状态" className="h-8 w-auto min-w-[8.5rem] bg-card text-xs">
              <SelectValue placeholder="全部状态" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="ALL">全部状态</SelectItem>
              <SelectItem value="READY">运行中（就绪）</SelectItem>
              <SelectItem value="ABNORMAL">未就绪 / 异常</SelectItem>
              <SelectItem value="TERMINATING">终止中</SelectItem>
            </SelectContent>
          </Select>
          {zones.length > 0 && (
            <Select value={zoneFilter} onValueChange={setZoneFilter}>
              <SelectTrigger aria-label="筛选可用区" className="h-8 w-auto min-w-[7.5rem] bg-card text-xs">
                <SelectValue placeholder="可用区" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="ALL">全部可用区</SelectItem>
                {zones.map((zone) => (
                  <SelectItem key={zone} value={zone}>
                    {zone}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          )}
          {filterActive && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-8 text-xs"
              onClick={() => {
                setQuery("");
                setStatusFilter("ALL");
                setZoneFilter("ALL");
              }}
            >
              重置
            </Button>
          )}
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-8 gap-1 bg-card text-xs"
            disabled={podsQuery.isFetching}
            onClick={() => void podsQuery.refetch()}
          >
            <RefreshCw className={`size-3.5 ${podsQuery.isFetching && !podsQuery.isPending ? "motion-safe:animate-spin" : ""}`} />
            刷新
          </Button>
          <span className="shrink-0 whitespace-nowrap text-xs text-muted-foreground tabular-nums">
            {filterActive ? `显示 ${filtered.length} / ${pods.length} 个实例` : `共 ${pods.length} 个实例`}
          </span>
        </div>
      </div>

      {podsQuery.isPending ? (
        <Loading label="正在加载实例列表…" />
      ) : podsQuery.error ? (
        <div className="space-y-3">
          <Notice tone="error">
            <span className="flex items-start gap-2">
              读取实例列表失败：{errorMessage(podsQuery.error)}
            </span>
          </Notice>
          <Button type="button" variant="outline" size="sm" onClick={() => void podsQuery.refetch()}>
            重新加载
          </Button>
        </div>
      ) : pods.length === 0 ? (
        <Empty
          icon={<Boxes className="size-5" />}
          title="暂无运行实例"
          description="应用正在运行但 worker 尚未上报实例列表；可点击「刷新」重试，或检查 worker 连接状态。"
        />
      ) : filtered.length === 0 ? (
        <Empty
          title="没有符合筛选条件的实例"
          description="当前筛选关键词、状态或可用区下没有匹配的实例；调整筛选条件后重试。"
        >
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => {
              setQuery("");
              setStatusFilter("ALL");
              setZoneFilter("ALL");
            }}
          >
            重置
          </Button>
        </Empty>
      ) : (
        <div className="min-w-0 overflow-hidden rounded-md border bg-card">
          <Table aria-label="运行实例列表">
            <TableHeader>
              <TableRow>
                <TableHead className="whitespace-nowrap px-2">实例名称</TableHead>
                <TableHead className="whitespace-nowrap px-1.5">状态</TableHead>
                <TableHead className="whitespace-nowrap px-1.5">运行信息</TableHead>
                <TableHead className="whitespace-nowrap px-1.5">节点 / 可用区</TableHead>
                <TableHead className="whitespace-nowrap px-1.5">Pod IP</TableHead>
                <TableHead className="whitespace-nowrap px-1.5">镜像</TableHead>
                <TableHead className="whitespace-nowrap px-1.5">启动时间</TableHead>
                <TableHead className="whitespace-nowrap px-1.5 text-right">操作</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {filtered.map((pod) => {
                const color = podColorMap.get(pod.uid);
                const isFocused =
                  isActiveDeployment &&
                  pod.name === focusedPodName &&
                  (activeWorkbenchTab === "logs" || activeWorkbenchTab === "terminal");
                const hasUsage = pod.cpuUsageMilli !== undefined || pod.memoryWorkingSetBytes !== undefined;
                const quotas: string[] = [];
                if (pod.cpuLimitMilli > 0n) quotas.push(`CPU 上限 ${formatMilliCores(Number(pod.cpuLimitMilli))}`);
                if (pod.memoryLimitMib > 0n) quotas.push(`内存上限 ${formatMib(Number(pod.memoryLimitMib))}`);
                return (
                  <TableRow
                    key={pod.uid || pod.name}
                    className={isFocused ? "bg-brand-soft/50 hover:bg-brand-soft/60" : undefined}
                  >
                    <TableCell className="max-w-[11rem] px-2">
                      <div className="min-w-0 space-y-0.5" title={pod.name}>
                        <div className="flex min-w-0 items-center gap-1">
                          {color && (
                            <span
                              className="size-2 shrink-0 rounded-full"
                              style={{ backgroundColor: color }}
                              aria-hidden="true"
                            />
                          )}
                          <CopyableValue value={pod.name} label="实例名称" head={10} tail={4} className="min-w-0" />
                        </div>
                        <div className="flex flex-wrap items-center gap-1">
                          {releaseBadge(pod, servingReleaseId, desiredReleaseId)}
                          {isFocused && (
                            <Badge variant="outline" className="border-brand-border bg-brand-soft text-[10px] text-foreground">
                              {activeWorkbenchTab === "logs" ? "正在查看日志" : "终端目标"}
                            </Badge>
                          )}
                        </div>
                        {!pod.ready && !pod.deleting && pod.statusReason && (
                          <p className="truncate text-[11px] text-destructive" title={pod.statusMessage || pod.statusReason}>
                            {pod.statusReason}
                          </p>
                        )}
                      </div>
                    </TableCell>
                    <TableCell className="max-w-[6.5rem] px-1.5">
                      <div className="flex flex-col items-start gap-1">
                        <StatusFromMeta meta={runtimePodStatusMeta(pod)} />
                        {pod.servingTraffic && <Badge variant="secondary" className="px-1.5 py-0 text-[10px]">流量已接入</Badge>}
                        {pod.restartCount > 0 && (
                          <Tooltip>
                            <TooltipTrigger asChild>
                              <span
                                tabIndex={0}
                                className="cursor-default whitespace-nowrap text-[11px] tabular-nums text-muted-foreground underline decoration-dotted underline-offset-2"
                              >
                                重启 {pod.restartCount} 次
                              </span>
                            </TooltipTrigger>
                            <TooltipContent className="text-[11px]">
                              {pod.lastTerminationReason
                                ? `上次终止原因：${pod.lastTerminationReason}`
                                : "上次终止原因未知"}
                              {pod.lastTerminationExitCode !== 0 ? ` · 退出码 ${pod.lastTerminationExitCode}` : ""}
                            </TooltipContent>
                          </Tooltip>
                        )}
                      </div>
                    </TableCell>
                    <TableCell className="whitespace-nowrap px-1.5">
                      <div className="min-w-0 text-[11px] leading-4 tabular-nums">
                        {hasUsage ? (
                          <>
                            <p>CPU {pod.cpuUsageMilli !== undefined ? formatMilliCores(Number(pod.cpuUsageMilli)) : "—"}</p>
                            <p>
                              内存{" "}
                              {pod.memoryWorkingSetBytes !== undefined
                                ? formatMib(Number(pod.memoryWorkingSetBytes) / (1024 * 1024))
                                : "—"}
                            </p>
                          </>
                        ) : (
                          <p className="text-muted-foreground">—</p>
                        )}
                        {quotas.length > 0 && (
                          <p className="whitespace-normal text-[10px] text-muted-foreground" title={quotas.join(" · ")}>
                            {quotas.join(" · ")}
                          </p>
                        )}
                      </div>
                    </TableCell>
                    <TableCell className="max-w-[7.5rem] px-1.5">
                      <div className="min-w-0 text-xs">
                        <p className="truncate font-mono" title={pod.nodeName || undefined}>{pod.nodeName || "—"}</p>
                        {pod.zone && <p className="truncate text-[11px] text-muted-foreground" title={pod.zone}>{pod.zone}</p>}
                      </div>
                    </TableCell>
                    <TableCell className="whitespace-nowrap px-1.5">
                      <CopyableValue value={pod.podIp} label="Pod IP" head={11} tail={4} />
                    </TableCell>
                    <TableCell className="max-w-[9.5rem] px-1.5">
                      <div className="min-w-0" title={pod.image || undefined}>
                        <CopyableValue value={pod.image} label="镜像" head={10} tail={5} className="min-w-0" />
                      </div>
                    </TableCell>
                    <TableCell className="whitespace-nowrap px-1.5">
                      <RelativeTime value={pod.startedAt || pod.createdAt} className="text-xs text-muted-foreground" />
                    </TableCell>
                    <TableCell className="whitespace-nowrap px-1.5 text-right">
                      <div className="flex flex-nowrap items-center justify-end gap-1 whitespace-nowrap">
                        {can(app, "logs:read") && (
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            className="h-7 px-1.5 text-xs"
                            onClick={() => onOpenLogs(deploymentSlug, pod.name)}
                          >
                            日志
                          </Button>
                        )}
                        <Button
                          type="button"
                          variant="outline"
                          size="sm"
                          className="h-7 px-1.5 text-xs"
                          onClick={() => onOpenMetrics(deploymentSlug, pod.uid)}
                        >
                          监控
                        </Button>
                        {can(app, "runtime:write") && !pod.deleting && (
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            className="h-7 px-1.5 text-xs"
                            onClick={() => onOpenTerminal(deploymentSlug, pod.name)}
                          >
                            终端
                          </Button>
                        )}
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="h-7 px-1.5 text-xs"
                          onClick={() => onOpenEvents(deploymentSlug, pod)}
                        >
                          事件
                        </Button>
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <Button
                              type="button"
                              variant="ghost"
                              size="sm"
                              className="size-6 px-0"
                              aria-label={`更多操作：${pod.name}`}
                            >
                              <MoreHorizontal className="size-3.5" aria-hidden="true" />
                            </Button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end">
                            <DropdownMenuItem onSelect={() => onOpenDetail(deploymentSlug, pod)}>
                              查看详情
                            </DropdownMenuItem>
                            {can(app, "deployment:write") && (
                              <DropdownMenuItem
                                className="text-destructive focus:text-destructive"
                                onSelect={() => onOpenRestartPod(deploymentSlug, pod, singleReplicaRisk)}
                              >
                                重建实例
                              </DropdownMenuItem>
                            )}
                          </DropdownMenuContent>
                        </DropdownMenu>
                      </div>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        </div>
      )}
    </div>
  );
}

// Kubernetes events for one pod; fetched on demand only while the dialog is open (limit=100).
export function PodEventsDialog({
  pod,
  deploymentName,
  onClose,
}: {
  pod: RuntimePod | null;
  deploymentName?: string;
  onClose: () => void;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const targetDeployment = deploymentName || activeDeploymentName;
  const query = useRPC(
    DeploymentService.method.listRuntimePodEvents,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: targetDeployment,
      podName: pod?.name ?? "",
      limit: 100,
    },
    { enabled: Boolean(pod) },
  );
  const events = query.data?.events ?? [];

  return (
    <Dialog open={Boolean(pod)} onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="w-[calc(100%-2rem)] sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>实例事件：{pod?.name}</DialogTitle>
          <DialogDescription>Kubernetes 事件帮助定位调度失败、镜像拉取异常与探针失败等问题。</DialogDescription>
        </DialogHeader>
        {query.data?.truncated && (
          <Notice tone="warning">事件数量超过 100 条上限，仅展示最近的 100 条。</Notice>
        )}
        <div className="max-h-[380px] min-h-[120px] space-y-2 overflow-y-auto pr-1">
          {query.isPending ? (
            <Loading label="正在读取实例事件…" />
          ) : query.error ? (
            <Notice tone="error">读取实例事件失败：{errorMessage(query.error)}</Notice>
          ) : events.length === 0 ? (
            <Empty title="暂无实例事件" description="该实例当前没有 Kubernetes 事件记录，通常表示运行正常。" />
          ) : (
            events.map((event, index) => (
              <div
                key={`${event.lastTimestamp || event.firstTimestamp}-${event.reason}-${index}`}
                className="rounded-lg border p-2.5 text-xs"
              >
                <div className="flex flex-wrap items-center gap-1.5">
                  <Badge variant={event.type === "Warning" ? "destructive" : "outline"}>
                    {event.type === "Warning" ? "Warning" : "Normal"}
                  </Badge>
                  <span className="font-mono font-medium">{event.reason || "未知原因"}</span>
                  {event.count > 1 && (
                    <span className="tabular-nums text-muted-foreground">×{event.count} 次</span>
                  )}
                  <span className="ml-auto text-muted-foreground">
                    <RelativeTime value={event.lastTimestamp || event.firstTimestamp} fallback="—" />
                  </span>
                </div>
                {event.message && <p className="mt-1 break-words text-muted-foreground">{event.message}</p>}
                {event.sourceComponent && (
                  <p className="mt-0.5 text-[11px] text-muted-foreground">
                    来源：{event.sourceComponent}
                    {event.involvedFieldPath ? ` · ${event.involvedFieldPath}` : ""}
                  </p>
                )}
              </div>
            ))
          )}
        </div>
        <DialogFooter>
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={query.isFetching}
            onClick={() => void query.refetch()}
          >
            <RefreshCw className={`size-3.5 ${query.isFetching ? "motion-safe:animate-spin" : ""}`} />
            刷新
          </Button>
          <Button type="button" variant="outline" size="sm" onClick={onClose}>
            关闭
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function DetailField({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-0.5 py-1.5 sm:flex-row sm:items-baseline sm:gap-3">
      <dt className="w-28 shrink-0 text-xs text-muted-foreground">{label}</dt>
      <dd className="min-w-0 flex-1 text-xs">{children}</dd>
    </div>
  );
}

// One pod's detail: identity, scheduling, image, resources, and the full container/condition snapshot (no namespace).
export function PodDetailDialog({ pod, onClose }: { pod: RuntimePod | null; onClose: () => void }) {
  const containers = pod?.containers ?? [];
  const initContainers = containers.filter((container) => container.init);
  const appContainers = containers.filter((container) => !container.init);

  return (
    <Dialog open={Boolean(pod)} onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="w-[calc(100%-2rem)] sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>实例详情：{pod?.name}</DialogTitle>
          <DialogDescription>只读展示该实例的调度、镜像、资源配额与容器状态快照。</DialogDescription>
        </DialogHeader>
        {pod && (
          <div className="max-h-[420px] space-y-4 overflow-y-auto pr-1">
            <dl className="divide-y rounded-lg border px-3 py-1">
              <DetailField label="实例名称">
                <CopyableValue value={pod.name} label="实例名称" head={20} tail={4} />
              </DetailField>
              <DetailField label="UID">
                <CopyableValue value={pod.uid} label="实例 UID" head={12} tail={6} />
              </DetailField>
              <DetailField label="状态">
                <div className="flex flex-wrap items-center gap-1.5">
                  <StatusFromMeta meta={runtimePodStatusMeta(pod)} />
                  {pod.servingTraffic && <Badge variant="secondary">流量已接入</Badge>}
                </div>
                {pod.statusMessage && <p className="mt-1 break-words text-[11px] text-muted-foreground">{pod.statusMessage}</p>}
              </DetailField>
              <DetailField label="节点">
                <span className="font-mono">{pod.nodeName || "—"}</span>
                {pod.zone && <span className="ml-2 text-muted-foreground">{pod.zone}</span>}
              </DetailField>
              <DetailField label="Pod IP">
                <CopyableValue value={pod.podIp} label="Pod IP" head={14} tail={4} />
              </DetailField>
              <DetailField label="宿主机 IP">
                <CopyableValue value={pod.hostIp} label="宿主机 IP" head={14} tail={4} />
              </DetailField>
              <DetailField label="镜像">
                <CopyableValue value={pod.image} label="镜像" head={26} tail={10} />
              </DetailField>
              <DetailField label="镜像 ID">
                <CopyableValue value={pod.imageId} label="镜像 ID" head={20} tail={8} />
              </DetailField>
              <DetailField label="版本 ID">
                <CopyableValue value={pod.releaseId} label="版本 ID" head={10} tail={4} />
              </DetailField>
              <DetailField label="代次">
                <span className="tabular-nums">{pod.generation ? `#${pod.generation}` : "—"}</span>
              </DetailField>
              <DetailField label="资源与用量">
                <div className="space-y-0.5 tabular-nums text-muted-foreground">
                  <p>
                    CPU 请求 {pod.cpuRequestMilli > 0n ? formatMilliCores(Number(pod.cpuRequestMilli)) : "—"} · 上限{" "}
                    {pod.cpuLimitMilli > 0n ? formatMilliCores(Number(pod.cpuLimitMilli)) : "—"} · 实时{" "}
                    {pod.cpuUsageMilli !== undefined ? formatMilliCores(Number(pod.cpuUsageMilli)) : "未采样"}
                  </p>
                  <p>
                    内存请求 {pod.memoryRequestMib > 0n ? formatMib(Number(pod.memoryRequestMib)) : "—"} · 上限{" "}
                    {pod.memoryLimitMib > 0n ? formatMib(Number(pod.memoryLimitMib)) : "—"} · 实时{" "}
                    {pod.memoryWorkingSetBytes !== undefined
                      ? formatMib(Number(pod.memoryWorkingSetBytes) / (1024 * 1024))
                      : "未采样"}
                  </p>
                </div>
              </DetailField>
            </dl>

            <div className="space-y-2">
              <h4 className="text-sm font-semibold">容器（{appContainers.length}）</h4>
              {appContainers.length === 0 ? (
                <p className="text-xs text-muted-foreground">暂无主容器上报信息。</p>
              ) : (
                <div className="space-y-2">
                  {appContainers.map((container) => (
                    <ContainerSummary key={container.name} container={container} />
                  ))}
                </div>
              )}
            </div>

            {initContainers.length > 0 && (
              <div className="space-y-2">
                <h4 className="text-sm font-semibold">Init 容器（{initContainers.length}）</h4>
                <div className="space-y-2">
                  {initContainers.map((container) => (
                    <ContainerSummary key={container.name} container={container} />
                  ))}
                </div>
              </div>
            )}

            <div className="space-y-2">
              <h4 className="text-sm font-semibold">Condition（{pod.conditions.length}）</h4>
              {pod.conditions.length === 0 ? (
                <p className="text-xs text-muted-foreground">暂无 Condition 上报。</p>
              ) : (
                <div className="space-y-1.5">
                  {pod.conditions.map((condition, index) => (
                    <div key={`${condition.type}-${index}`} className="flex flex-wrap items-center gap-1.5 text-xs">
                      <Badge variant={condition.status === "True" ? "secondary" : condition.status === "False" ? "destructive" : "outline"}>
                        {condition.type}
                      </Badge>
                      <span className="tabular-nums text-muted-foreground">{condition.status}</span>
                      {condition.reason && <span className="text-muted-foreground">{condition.reason}</span>}
                      {condition.lastTransitionTime && (
                        <span className="text-muted-foreground">
                          <RelativeTime value={condition.lastTransitionTime} className="text-[11px]" />
                        </span>
                      )}
                      {condition.message && <span className="w-full break-words text-[11px] text-muted-foreground">{condition.message}</span>}
                    </div>
                  ))}
                </div>
              )}
            </div>
          </div>
        )}
        <DialogFooter>
          <Button type="button" variant="outline" size="sm" onClick={onClose}>
            关闭
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function ContainerSummary({ container }: { container: RuntimePod["containers"][number] }) {
  return (
    <div className="space-y-1 rounded-md border p-2 text-xs">
      <div className="flex flex-wrap items-center gap-1.5">
        <span className="font-mono font-medium">{container.name}</span>
        <Badge variant={container.ready ? "secondary" : "destructive"}>{container.ready ? "就绪" : "未就绪"}</Badge>
        <span className="text-muted-foreground">
          {container.state || "状态未知"}
          {container.stateReason ? `（${container.stateReason}）` : ""}
        </span>
        <span className="tabular-nums text-muted-foreground">重启 {container.restartCount} 次</span>
      </div>
      {container.image && (
        <p className="break-all font-mono text-[11px] text-muted-foreground">{container.image}</p>
      )}
      {(container.lastTerminationReason || container.lastTerminationExitCode !== 0) && (
        <p className="text-[11px] text-muted-foreground">
          上次终止：{container.lastTerminationReason || "未知原因"}
          {container.lastTerminationExitCode !== 0 ? `，退出码 ${container.lastTerminationExitCode}` : ""}
          {container.lastTerminatedAt && Number.isFinite(Date.parse(container.lastTerminatedAt))
            ? `（${formatTime(container.lastTerminatedAt)}）`
            : ""}
        </p>
      )}
      {container.stateMessage && <p className="break-words text-[11px] text-muted-foreground">{container.stateMessage}</p>}
    </div>
  );
}

// Single-pod restart confirmation: UID precondition + single-replica interruption warning;
// invalidates the pod list and runtime status caches once accepted.
export function RestartPodDialog({
  pod,
  deploymentName,
  onClose,
  singleReplicaRisk,
}: {
  pod: RuntimePod | null;
  deploymentName?: string;
  onClose: () => void;
  singleReplicaRisk: boolean;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const targetDeployment = deploymentName || activeDeploymentName;
  const client = useQueryClient();
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");

  // Each dialog open targets a fresh pod; never inherit a previous pod's failure message.
  useEffect(() => {
    setError("");
  }, [pod?.uid, pod?.name, targetDeployment]);

  async function confirm() {
    if (!pod || submitting) return;
    setSubmitting(true);
    setError("");
    try {
      await platform.deployments.restartRuntimePod({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: targetDeployment,
        podName: pod.name,
        podUid: pod.uid,
      });
      await invalidateMethods(client, ["ListRuntimePods", "GetRuntimeStatus"]);
      toast.success(`已受理重建实例「${pod.name}」，ReplicaSet 将创建替换实例`);
      onClose();
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={Boolean(pod)} onOpenChange={(open) => { if (!open && !submitting) onClose(); }}>
      <DialogContent className="w-[calc(100%-2rem)]">
        <DialogHeader>
          <DialogTitle>重建实例「{pod?.name}」？</DialogTitle>
          <DialogDescription>
            将删除该 Pod 并由 ReplicaSet 重新创建替换实例；服务版本与运行配置保持不变，操作会记入审计日志。
          </DialogDescription>
        </DialogHeader>
        {singleReplicaRisk && (
          <Notice tone="warning">该部署当前仅 1 个就绪实例，重建期间服务可能出现短暂中断；多副本部署不受影响。</Notice>
        )}
        {error && <Notice tone="error">{error}</Notice>}
        <DialogFooter>
          <Button type="button" variant="outline" disabled={submitting} onClick={onClose}>
            取消
          </Button>
          <Button type="button" variant="destructive" disabled={submitting} onClick={() => void confirm()}>
            {submitting ? (
              <>
                <LoaderCircle className="animate-spin" />
                正在提交…
              </>
            ) : (
              "确认重建"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
