import { useEffect, useMemo, useState, type ReactNode } from "react";
import { Boxes, LoaderCircle, MoreHorizontal, RefreshCw, ScrollText, Search, X } from "lucide-react";
import { toast } from "sonner";
import { useQueryClient } from "@tanstack/react-query";
import type { RuntimePod, RuntimeStatus } from "../gen/platform/v1/deployment_pb";
import { DeploymentService } from "../gen/platform/v1/deployment_pb";
import { useApplication, useApplicationDeployment, useApplicationEnvironment } from "../pages/workspaces";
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
import { runtimePodStatusMeta } from "../lib/status";
import { DataTable, Empty, Loading, Notice } from "./console-kit";
import { CopyableValue } from "./copyable-value";
import { RelativeTime } from "./relative-time";
import { StatusFromMeta } from "./status-badge";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "./ui/dialog";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from "./ui/dropdown-menu";
import { Input } from "./ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";
import { Tooltip, TooltipContent, TooltipTrigger } from "./ui/tooltip";

// Minimal shape of the runtime pods query result so pages can pass a useRPC result directly.
export type RuntimePodsQueryState = {
  isPending?: boolean;
  error?: unknown;
  isFetching?: boolean;
  refetch: () => unknown;
};

// Shared inactive/starting placeholder for the pods, logs, and metrics tabs: while the status
// is still loading, the app is stopped/stopping, or not running yet, render a clean notice
// instead of the tab content so no runtime RPC fires unexpectedly.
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

// Pod-level instances panel: pod table + unified filter (name/IP) + events, detail, and restart dialogs.
// Kubernetes namespace is never rendered; every field comes from the public ListRuntimePods contract.
export function RuntimePodsPanel({
  status,
  statusPending,
  pods,
  podsQuery,
  servingReleaseId,
  desiredReleaseId,
  onOpenLogs,
  onOpenMetrics,
  onOpenTerminal,
}: {
  status?: RuntimeStatus;
  statusPending?: boolean;
  pods: readonly RuntimePod[];
  podsQuery: RuntimePodsQueryState;
  servingReleaseId?: string;
  desiredReleaseId?: string;
  onOpenLogs: (podName: string) => void;
  onOpenMetrics: (podUid: string) => void;
  onOpenTerminal: (podName: string) => void;
}) {
  const app = useApplication();
  const [query, setQuery] = useState("");
  const [statusFilter, setStatusFilter] = useState<RuntimePodStatusFilter>("ALL");
  const [eventsPod, setEventsPod] = useState<RuntimePod | null>(null);
  const [detailPod, setDetailPod] = useState<RuntimePod | null>(null);
  const [restartPod, setRestartPod] = useState<RuntimePod | null>(null);

  const filtered = useMemo(() => filterRuntimePods(pods, query, statusFilter), [pods, query, statusFilter]);
  const filterActive = query.trim() !== "" || statusFilter !== "ALL";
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
    <section className="section space-y-4" aria-label="实例">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <h3 className="section-title">实例</h3>
          <p className="mt-0.5 text-xs text-muted-foreground">
            实时展示当前部署槽位的运行实例；支持按名称或 IP 筛选，并可跳转日志、监控与终端。
          </p>
        </div>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-0 flex-1 sm:max-w-xs">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
          <Input
            type="search"
            aria-label="筛选 Pod 名称或 IP"
            placeholder="输入 Pod 名称或 IP 进行筛选"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            className="h-8 pl-8 pr-8 text-xs [&::-webkit-search-cancel-button]:hidden"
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
          <SelectTrigger aria-label="筛选实例状态" className="h-8 w-auto min-w-[8.5rem] text-xs">
            <SelectValue placeholder="全部状态" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="ALL">全部状态</SelectItem>
            <SelectItem value="READY">运行中（就绪）</SelectItem>
            <SelectItem value="ABNORMAL">未就绪 / 异常</SelectItem>
            <SelectItem value="TERMINATING">终止中</SelectItem>
          </SelectContent>
        </Select>
        {filterActive && (
          <Button
            type="button"
            variant="ghost"
            size="sm"
            className="h-8 text-xs"
            onClick={() => {
              setQuery("");
              setStatusFilter("ALL");
            }}
          >
            重置
          </Button>
        )}
        <Button
          type="button"
          variant="outline"
          size="sm"
          className="h-8 gap-1 text-xs"
          disabled={podsQuery.isFetching}
          onClick={() => void podsQuery.refetch()}
        >
          <RefreshCw className={`size-3.5 ${podsQuery.isFetching && !podsQuery.isPending ? "motion-safe:animate-spin" : ""}`} />
          刷新
        </Button>
        <span className="ml-auto whitespace-nowrap text-xs text-muted-foreground tabular-nums">
          {filterActive ? `显示 ${filtered.length} / ${pods.length} 个实例` : `共 ${pods.length} 个实例`}
        </span>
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
          description="当前筛选关键词或状态下没有匹配的实例；调整筛选条件后重试。"
        >
          <Button
            type="button"
            variant="outline"
            size="sm"
            onClick={() => {
              setQuery("");
              setStatusFilter("ALL");
            }}
          >
            重置
          </Button>
        </Empty>
      ) : (
        <DataTable
          label="运行实例列表"
          rows={filtered}
          columns={[
            {
              id: "name",
              title: "实例名称",
              cell: (pod) => (
                <div className="min-w-0 space-y-1">
                  <div className="flex flex-wrap items-center gap-1.5">
                    <CopyableValue value={pod.name} label="实例名称" head={18} tail={4} />
                    {releaseBadge(pod, servingReleaseId, desiredReleaseId)}
                  </div>
                  {!pod.ready && !pod.deleting && pod.statusReason && (
                    <p className="truncate text-[11px] text-destructive" title={pod.statusMessage || pod.statusReason}>
                      {pod.statusReason}
                    </p>
                  )}
                </div>
              ),
            },
            {
              id: "status",
              title: "状态",
              cell: (pod) => (
                <div className="flex flex-wrap items-center gap-1.5">
                  <StatusFromMeta meta={runtimePodStatusMeta(pod)} />
                  {pod.servingTraffic && <Badge variant="secondary">流量已接入</Badge>}
                  {pod.restartCount > 0 && (
                    <Tooltip>
                      <TooltipTrigger asChild>
                        <span tabIndex={0} className="cursor-default whitespace-nowrap text-[11px] tabular-nums text-muted-foreground underline decoration-dotted underline-offset-2">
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
              ),
            },
            {
              id: "usage",
              title: "运行信息",
              cell: (pod) => {
                // Missing samples render an em dash per the contract; never fabricate zero metrics.
                const hasUsage = pod.cpuUsageMilli !== undefined || pod.memoryWorkingSetBytes !== undefined;
                const quotas: string[] = [];
                if (pod.cpuLimitMilli > 0n) quotas.push(`CPU 上限 ${formatMilliCores(Number(pod.cpuLimitMilli))}`);
                if (pod.memoryLimitMib > 0n) quotas.push(`内存上限 ${formatMib(Number(pod.memoryLimitMib))}`);
                return (
                  <div className="min-w-0 whitespace-nowrap text-xs tabular-nums">
                    <p>
                      {hasUsage ? (
                        <>
                          CPU {pod.cpuUsageMilli !== undefined ? formatMilliCores(Number(pod.cpuUsageMilli)) : "—"}
                          {" · 内存 "}
                          {pod.memoryWorkingSetBytes !== undefined
                            ? formatMib(Number(pod.memoryWorkingSetBytes) / (1024 * 1024))
                            : "—"}
                        </>
                      ) : (
                        <span className="text-muted-foreground">—</span>
                      )}
                    </p>
                    {quotas.length > 0 && <p className="whitespace-normal text-[11px] text-muted-foreground">{quotas.join(" · ")}</p>}
                  </div>
                );
              },
            },
            {
              id: "node",
              title: "节点 / 可用区",
              cell: (pod) => (
                <div className="min-w-0 text-xs">
                  <p className="truncate font-mono">{pod.nodeName || "—"}</p>
                  {pod.zone && <p className="text-[11px] text-muted-foreground">{pod.zone}</p>}
                </div>
              ),
            },
            {
              id: "podIp",
              title: "Pod IP",
              cell: (pod) => <CopyableValue value={pod.podIp} label="Pod IP" head={14} tail={4} />,
            },
            {
              id: "image",
              title: "镜像",
              cell: (pod) => <CopyableValue value={pod.image} label="镜像" head={22} tail={8} />,
            },
            {
              id: "startedAt",
              title: "启动时间",
              cell: (pod) => <RelativeTime value={pod.startedAt || pod.createdAt} className="text-xs text-muted-foreground" />,
            },
            {
              id: "actions",
              title: "操作",
              cell: (pod) => (
                <div className="flex flex-wrap items-center justify-end gap-1">
                  {can(app, "logs:read") && (
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="h-7 px-2 text-xs"
                      onClick={() => onOpenLogs(pod.name)}
                    >
                      日志
                    </Button>
                  )}
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    className="h-7 px-2 text-xs"
                    onClick={() => onOpenMetrics(pod.uid)}
                  >
                    监控
                  </Button>
                  {can(app, "runtime:write") && !pod.deleting && (
                    <Button
                      type="button"
                      variant="outline"
                      size="sm"
                      className="h-7 px-2 text-xs"
                      onClick={() => onOpenTerminal(pod.name)}
                    >
                      终端
                    </Button>
                  )}
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="h-7 gap-1 px-2 text-xs"
                    onClick={() => setEventsPod(pod)}
                  >
                    <ScrollText className="size-3.5" aria-hidden="true" />
                    事件
                  </Button>
                  <DropdownMenu>
                    <DropdownMenuTrigger asChild>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        className="h-7 w-7 px-0"
                        aria-label={`更多操作：${pod.name}`}
                      >
                        <MoreHorizontal className="size-3.5" aria-hidden="true" />
                      </Button>
                    </DropdownMenuTrigger>
                    <DropdownMenuContent align="end">
                      <DropdownMenuItem onSelect={() => setDetailPod(pod)}>查看详情</DropdownMenuItem>
                      {can(app, "deployment:write") && (
                        <DropdownMenuItem
                          className="text-destructive focus:text-destructive"
                          onSelect={() => setRestartPod(pod)}
                        >
                          重建实例
                        </DropdownMenuItem>
                      )}
                    </DropdownMenuContent>
                  </DropdownMenu>
                </div>
              ),
            },
          ]}
        />
      )}

      <PodEventsDialog pod={eventsPod} onClose={() => setEventsPod(null)} />
      <PodDetailDialog pod={detailPod} onClose={() => setDetailPod(null)} />
      <RestartPodDialog
        pod={restartPod}
        onClose={() => setRestartPod(null)}
        singleReplicaRisk={singleReplicaRisk}
      />
    </section>
  );
}

// Kubernetes events for one pod; fetched on demand only while the dialog is open (limit=100).
function PodEventsDialog({ pod, onClose }: { pod: RuntimePod | null; onClose: () => void }) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const query = useRPC(
    DeploymentService.method.listRuntimePodEvents,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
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
function PodDetailDialog({ pod, onClose }: { pod: RuntimePod | null; onClose: () => void }) {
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
function RestartPodDialog({
  pod,
  onClose,
  singleReplicaRisk,
}: {
  pod: RuntimePod | null;
  onClose: () => void;
  singleReplicaRisk: boolean;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const client = useQueryClient();
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");

  // Each dialog open targets a fresh pod; never inherit a previous pod's failure message.
  useEffect(() => {
    setError("");
  }, [pod?.uid, pod?.name]);

  async function confirm() {
    if (!pod || submitting) return;
    setSubmitting(true);
    setError("");
    try {
      await platform.deployments.restartRuntimePod({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: activeDeploymentName,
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
