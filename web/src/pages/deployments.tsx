import type { MessageInitShape } from "@bufbuild/protobuf";
import { lazy, Suspense, useEffect, useMemo, useRef, useState } from "react";
import { Link, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import {
  Activity,
  ArrowLeft,
  ArrowUpRight,
  FileText,
  Hammer,
  History,
  LoaderCircle,
  RefreshCw,
  Rocket,
  RotateCcw,
  SlidersHorizontal,
  SquareTerminal,
} from "lucide-react";
import { toast } from "sonner";
import { BuildService } from "../gen/platform/v1/build_pb";
import { CatalogService } from "../gen/platform/v1/catalog_pb";
import {
  DeploymentService,
  type ExpectedRuntime,
  type Release,
  type RuntimePod,
  type PreviewDeploymentResponse,
  CreateDeploymentRequestSchema,
} from "../gen/platform/v1/deployment_pb";
import { InventoryService } from "../gen/platform/v1/inventory_pb";
import { RuntimeConfigService, type RuntimeConfigChange } from "../gen/platform/v1/runtime_config_pb";
import { ApplicationService } from "../gen/platform/v1/resources_pb";
import { invalidateMethods, useRPC, useUser } from "../lib/queries";
import { can, errorMessage, platform } from "../lib/platform";
import { formatGitRef, formatRelativeTime, shortCommit, shortValue } from "../lib/format";
import {
  deploymentActionLabel,
  deploymentStateMeta,
  hookErrorLabel,
  hookStateMeta,
} from "../lib/status";
import {
  useApplication,
  useApplicationDeployment,
  useApplicationEnvironment,
  useCursor,
  contextSearchParams,
} from "./workspaces";
import { Button } from "../components/ui/button";
import { Badge } from "../components/ui/badge";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../components/ui/tabs";
import { DataTable, Empty, Notice, Pager, QueryState } from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusFromMeta } from "../components/status-badge";
import { RuntimeChanges } from "../components/runtime-changes";
import {
  DeploymentsPodTable,
  PodDetailDialog,
  PodEventsDialog,
  RestartPodDialog,
  RuntimeInactiveState,
  type WorkbenchTab,
} from "../components/runtime-pods";
import { RuntimeLogsCard } from "../components/runtime-logs";
import { RuntimeMetricsCard } from "../components/runtime-metrics";
import type { TerminalStatus } from "../components/runtime-terminal";
import { buildPodColorMap, isRuntimeActive } from "../lib/runtime";

// Legacy "pods" stays accepted in URL search and normalizes to the default "metrics" workbench tab.
type RuntimeObservationTab = WorkbenchTab | "pods";

// Lazy-load xterm.js container terminal so the default observation bundle stays lean.
const LazyRuntimeTerminal = lazy(() =>
  import("../components/runtime-terminal").then((mod) => ({ default: mod.RuntimeTerminal })),
);

export const deploymentState = (state: string) => deploymentStateMeta(state).label;

export function deploySubNav(
  app: ReturnType<typeof useApplication>,
  workspaceSlug: string,
  active: "observation" | "releases" | "config",
  context?: { env?: string; deployment?: string },
) {
  const params = { workspaceSlug, applicationSlug: app.name };
  const search = context as never;
  return (
    <div className="flex flex-wrap items-center justify-between gap-3">
      <nav className="segmented-nav" aria-label="部署与运行导航">
        {can(app, "runtime:read") && (
          <Link
            to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
            params={params}
            search={search}
            activeOptions={{ exact: true }}
            aria-current={active === "observation" ? "page" : undefined}
          >
            <Activity className="size-3.5" aria-hidden="true" />
            运行观测
          </Link>
        )}
        {can(app, "deployment:read") && (
          <Link
            to="/w/$workspaceSlug/apps/$applicationSlug/deployments/releases"
            params={params}
            search={search}
            aria-current={active === "releases" ? "page" : undefined}
          >
            <History className="size-3.5" aria-hidden="true" />
            发布记录
          </Link>
        )}
        {can(app, "config:read") && (
          <Link
            to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
            params={params}
            search={search}
            aria-current={active === "config" ? "page" : undefined}
          >
            <SlidersHorizontal className="size-3.5" aria-hidden="true" />
            运行配置
          </Link>
        )}
      </nav>
    </div>
  );
}

const TERMINAL_OP_STATES = new Set(["SUCCEEDED", "FAILED", "CANCELLED"]);
const isOpActive = (state?: string) => Boolean(state && !TERMINAL_OP_STATES.has(state));

// Upper-lower linked runtime observation workbench: persistent expandable deployments+pods table
// above a 3-tab observation panel (metrics / logs / terminal) with shared single-pod context.
export function DeploymentsPage() {
  const app = useApplication();
  const { activeEnvironment, activeEnvironmentId, activeEnvironmentSlug } = useApplicationEnvironment();
  const { activeDeployment, activeDeploymentName, deployments, setDeploymentName } = useApplicationDeployment();
  const { workspaceSlug, applicationSlug } = useParams({ strict: false }) as {
    workspaceSlug: string;
    applicationSlug?: string;
  };
  const search = useSearch({ strict: false }) as {
    artifactId?: string;
    deploy?: string;
    env?: string;
    deployment?: string;
    tab?: RuntimeObservationTab;
    pod?: string;
    podUid?: string;
  };
  const navigate = useNavigate();
  const workbenchRef = useRef<HTMLDivElement | null>(null);
  const [deployOpen, setDeployOpen] = useState(Boolean(search.artifactId || search.deploy));
  // Mount the lazy xterm.js terminal only after first activation, then keep it alive across tab switches.
  const [terminalVisited, setTerminalVisited] = useState(() => search.tab === "terminal");
  const [pollingStatus, setPollingStatus] = useState(false);
  const [triggeringCron, setTriggeringCron] = useState(false);
  const [expandActiveSignal, setExpandActiveSignal] = useState(0);
  // Shared single-pod context for Logs and Terminal; seeded from URL and reset on scope switch.
  const [focusedPodName, setFocusedPodName] = useState(() => search.pod ?? "");
  const [focusedMetricPodUid, setFocusedMetricPodUid] = useState(() => search.podUid ?? "");
  const [terminalStatus, setTerminalStatus] = useState<TerminalStatus>("idle");
  const [disconnectNonce, setDisconnectNonce] = useState(0);
  const [pendingTerminalSwitch, setPendingTerminalSwitch] = useState<{ deploymentSlug: string; podName: string } | null>(null);
  // Hoisted dialogs triggered from either the upper table or the lower PodContextBar.
  const [eventsDialog, setEventsDialog] = useState<{ pod: RuntimePod; deploymentSlug: string } | null>(null);
  const [detailPod, setDetailPod] = useState<RuntimePod | null>(null);
  const [restartDialog, setRestartDialog] = useState<{
    pod: RuntimePod;
    deploymentSlug: string;
    singleReplicaRisk: boolean;
  } | null>(null);
  const [pendingRuntimeAction, setPendingRuntimeAction] = useState<{
    deploymentSlug: string;
    action: "START" | "STOP" | "RESTART";
  } | null>(null);

  const logsAllowed = can(app, "logs:read");
  const execAllowed = can(app, "runtime:write");
  // Normalize legacy "pods" and unauthorized "logs" URL values to the default "metrics" tab.
  const activeTab: WorkbenchTab =
    search.tab === "terminal"
      ? "terminal"
      : search.tab === "logs" && logsAllowed
        ? "logs"
        : "metrics";

  const status = useRPC(
    DeploymentService.method.getRuntimeStatus,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: can(app, "runtime:read"), refetchInterval: pollingStatus ? 5000 : false },
  );
  const statusData = status.data?.status;
  const releasesForRuntime = useRPC(DeploymentService.method.listDeployments, { workspaceId: app.workspaceId, applicationId: app.id, environmentId: activeEnvironmentId, deploymentName: activeDeploymentName, limit: 100 }, { enabled: can(app, "deployment:read") && Boolean(statusData?.servingReleaseId) });
  const servingRuntimeType = releasesForRuntime.data?.deployments.find((item) => item.release?.id === statusData?.servingReleaseId)?.release?.placement?.runtimeType;
  const shouldPollStatus = Boolean(
    statusData &&
      (statusData.observedGeneration !== statusData.generation ||
        (statusData.observedState !== "NOT_DEPLOYED" && statusData.observedState !== "STOPPED")),
  );
  useEffect(() => {
    setPollingStatus(shouldPollStatus);
  }, [shouldPollStatus]);
  // Fetch active deployment pods independently of logs:read while running; poll at 5s while syncing.
  const runtimePods = useRPC(
    DeploymentService.method.listRuntimePods,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    {
      enabled: can(app, "runtime:read") && isRuntimeActive(statusData),
      refetchInterval: statusData && statusData.observedGeneration !== statusData.generation ? 5000 : false,
    },
  );
  const livePods = useMemo(() => runtimePods.data?.pods ?? [], [runtimePods.data]);
  const discoveredPods = useMemo(() => livePods.map((pod) => pod.name).filter(Boolean), [livePods]);
  const podColorMap = useMemo(() => buildPodColorMap(livePods), [livePods]);
  // While the status is loading or the app is not running, logs/metrics tabs render the
  // shared inactive placeholder instead of their cards so no runtime RPC fires unexpectedly.
  const runtimeInactive = (status.isPending && !statusData) || !isRuntimeActive(statusData);
  const resolvedActiveSlug = activeDeploymentName || "default";

  // Reset cross-tab pod selections when the scope switches unless a cross-deployment
  // pod action explicitly queued a target pod to carry across the switch.
  const scopeKey = `${activeEnvironmentId}:${activeDeploymentName}`;
  const scopeRef = useRef(scopeKey);
  const pendingCrossDeployRef = useRef<{ slug: string; podName?: string; podUid?: string } | null>(null);
  useEffect(() => {
    if (scopeRef.current === scopeKey) return;
    scopeRef.current = scopeKey;
    const pending = pendingCrossDeployRef.current;
    if (pending && pending.slug === resolvedActiveSlug) {
      pendingCrossDeployRef.current = null;
      setFocusedPodName(pending.podName ?? "");
      setFocusedMetricPodUid(pending.podUid ?? "");
      setPendingTerminalSwitch(null);
      return;
    }
    setFocusedPodName("");
    setFocusedMetricPodUid("");
    setPendingTerminalSwitch(null);
  }, [scopeKey, resolvedActiveSlug]);

  // Seed shared focusedPodName with the first ready pod (or first pod) when unset or disappeared.
  useEffect(() => {
    if (livePods.length === 0) return;
    if (focusedPodName && livePods.some((pod) => pod.name === focusedPodName)) return;
    const fallback = livePods.find((pod) => pod.ready && !pod.deleting) ?? livePods[0];
    if (fallback?.name) setFocusedPodName(fallback.name);
  }, [livePods, focusedPodName]);

  useEffect(() => {
    if (search.tab === "pods") setExpandActiveSignal((n) => n + 1);
  }, [search.tab]);

  useEffect(() => {
    if (search.artifactId || search.deploy) setDeployOpen(true);
  }, [search.artifactId, search.deploy]);

  // Patch only the given search params, preserving env/deployment and the rest of the context.
  function patchSearch(patch: Record<string, string | undefined>) {
    void navigate({
      to: "/w/$workspaceSlug/apps/$applicationSlug/deployments",
      params: { workspaceSlug, applicationSlug: applicationSlug ?? app.name },
      search: ((prev: Record<string, unknown>) => ({ ...prev, ...patch })) as never,
      replace: true,
    });
  }

  function scrollToWorkbench() {
    const el = workbenchRef.current;
    if (el && typeof el.scrollIntoView === "function") {
      el.scrollIntoView({ behavior: "smooth", block: "nearest" });
    }
  }

  function switchTab(tab: string) {
    if (tab === "terminal") setTerminalVisited(true);
    if (tab === "metrics") patchSearch({ tab, podUid: focusedMetricPodUid || undefined });
    else patchSearch({ tab, pod: focusedPodName || undefined });
  }

  function openLogsForPod(deploymentSlug: string, podName: string) {
    if (deploymentSlug !== resolvedActiveSlug) {
      pendingCrossDeployRef.current = { slug: deploymentSlug, podName };
      setDeploymentName(deploymentSlug);
    }
    setFocusedPodName(podName);
    patchSearch({
      tab: "logs",
      pod: podName,
      ...(deploymentSlug !== resolvedActiveSlug
        ? { deployment: deploymentSlug === "default" ? undefined : deploymentSlug }
        : {}),
    });
    scrollToWorkbench();
  }

  function openMetricsForPod(deploymentSlug: string, podUid: string) {
    if (deploymentSlug !== resolvedActiveSlug) {
      pendingCrossDeployRef.current = { slug: deploymentSlug, podUid };
      setDeploymentName(deploymentSlug);
    }
    setFocusedMetricPodUid(podUid);
    patchSearch({
      tab: "metrics",
      podUid,
      ...(deploymentSlug !== resolvedActiveSlug
        ? { deployment: deploymentSlug === "default" ? undefined : deploymentSlug }
        : {}),
    });
    scrollToWorkbench();
  }

  function requestTerminalForPod(deploymentSlug: string, podName: string) {
    setTerminalVisited(true);
    const activeSession = terminalStatus === "connected" || terminalStatus === "connecting";
    const changingTarget =
      deploymentSlug !== resolvedActiveSlug || (Boolean(focusedPodName) && podName !== focusedPodName);
    if (activeSession && changingTarget) {
      setPendingTerminalSwitch({ deploymentSlug, podName });
      return;
    }
    if (deploymentSlug !== resolvedActiveSlug) {
      pendingCrossDeployRef.current = { slug: deploymentSlug, podName };
      setDeploymentName(deploymentSlug);
    }
    setFocusedPodName(podName);
    patchSearch({
      tab: "terminal",
      pod: podName,
      ...(deploymentSlug !== resolvedActiveSlug
        ? { deployment: deploymentSlug === "default" ? undefined : deploymentSlug }
        : {}),
    });
    scrollToWorkbench();
  }

  function confirmTerminalSwitch() {
    if (!pendingTerminalSwitch) return;
    const target = pendingTerminalSwitch;
    setPendingTerminalSwitch(null);
    setDisconnectNonce((n) => n + 1);
    if (target.deploymentSlug !== resolvedActiveSlug) {
      pendingCrossDeployRef.current = { slug: target.deploymentSlug, podName: target.podName };
      setDeploymentName(target.deploymentSlug);
    }
    setFocusedPodName(target.podName);
    patchSearch({
      tab: "terminal",
      pod: target.podName,
      ...(target.deploymentSlug !== resolvedActiveSlug
        ? { deployment: target.deploymentSlug === "default" ? undefined : target.deploymentSlug }
        : {}),
    });
    scrollToWorkbench();
  }

  function handleDeployOpenChange(next: boolean) {
    setDeployOpen(next);
    if (!next && (search.artifactId || search.deploy)) {
      // Functional update keeps env & deployment context while clearing the deploy-modal params.
      void navigate({
        to: "/w/$workspaceSlug/apps/$applicationSlug/deployments",
        params: { workspaceSlug, applicationSlug: applicationSlug ?? app.name },
        search: ((prev: Record<string, unknown>) => ({ ...prev, deploy: undefined, artifactId: undefined })) as never,
        replace: true,
      });
    }
  }

  if (!can(app, "runtime:read") && !can(app, "deployment:read")) {
    return <Notice>没有读取运行状态或发布记录的权限。</Notice>;
  }

  return (
    <div className="stack">
      {deploySubNav(app, workspaceSlug, "observation", contextSearchParams(activeEnvironment, activeDeploymentName))}
      {servingRuntimeType === "CRONJOB" && statusData?.servingReleaseId && can(app, "deployment:write") && (
        <Button disabled={triggeringCron} onClick={async () => {
          setTriggeringCron(true);
          try {
            await platform.deployments.triggerCronJob({ workspaceId: app.workspaceId, applicationId: app.id, environmentId: activeEnvironmentId, deploymentName: activeDeploymentName, idempotencyKey: crypto.randomUUID() });
            toast.success("已触发定时任务执行。");
            await status.refetch();
          } catch (reason) { toast.error(errorMessage(reason)); } finally { setTriggeringCron(false); }
        }}>立即触发</Button>
      )}

      {can(app, "runtime:read") ? (
        <>
          <DeploymentsPodTable
            deployments={deployments}
            activeRuntimeType={servingRuntimeType}
            activeDeploymentName={activeDeploymentName}
            onSelectDeployment={setDeploymentName}
            activeStatus={statusData}
            activeStatusPending={status.isPending}
            activePods={livePods}
            activePodsQuery={runtimePods}
            activeClusterName={runtimePods.data?.clusterName || activeDeployment?.clusterName}
            servingReleaseId={runtimePods.data?.servingReleaseId || statusData?.servingReleaseId}
            desiredReleaseId={runtimePods.data?.desiredReleaseId}
            podColorMap={podColorMap}
            focusedPodName={focusedPodName}
            activeWorkbenchTab={activeTab}
            onOpenLogs={openLogsForPod}
            onOpenMetrics={openMetricsForPod}
            onOpenTerminal={requestTerminalForPod}
            onOpenEvents={(deploymentSlug, pod) => setEventsDialog({ pod, deploymentSlug })}
            onOpenDetail={(_deploymentSlug, pod) => setDetailPod(pod)}
            onOpenRestartPod={(deploymentSlug, pod, singleReplicaRisk) =>
              setRestartDialog({ pod, deploymentSlug, singleReplicaRisk })
            }
            onDeploymentAction={(deploymentSlug, action) => setPendingRuntimeAction({ deploymentSlug, action })}
            expandActiveSignal={expandActiveSignal}
          />

          <div ref={workbenchRef}>
            <Tabs value={activeTab} onValueChange={switchTab} className="space-y-4">
              <TabsList className="h-auto max-w-full flex-wrap">
                <TabsTrigger value="metrics">
                  <Activity className="size-3.5" aria-hidden="true" />
                  基础监控
                </TabsTrigger>
                {logsAllowed && (
                  <TabsTrigger value="logs">
                    <FileText className="size-3.5" aria-hidden="true" />
                    运行日志
                  </TabsTrigger>
                )}
                <TabsTrigger value="terminal">
                  <SquareTerminal className="size-3.5" aria-hidden="true" />
                  容器终端
                </TabsTrigger>
              </TabsList>
              <TabsContent value="metrics" className="mt-0">
                {runtimeInactive ? (
                  <RuntimeInactiveState status={statusData} statusPending={status.isPending} label="基础监控" />
                ) : (
                  <RuntimeMetricsCard
                    key={scopeKey}
                    pods={livePods}
                    podColorMap={podColorMap}
                    focusedPodUid={focusedMetricPodUid}
                    onFocusedPodUidChange={(uid) => {
                      setFocusedMetricPodUid(uid);
                      patchSearch({ podUid: uid || undefined });
                    }}
                    canReadLogs={logsAllowed}
                    canExec={execAllowed}
                    onOpenLogs={(podName) => openLogsForPod(activeDeploymentName, podName)}
                    onOpenTerminal={(podName) => requestTerminalForPod(activeDeploymentName, podName)}
                  />
                )}
              </TabsContent>
              {logsAllowed && (
                <TabsContent value="logs" className="mt-0">
                  {runtimeInactive ? (
                    <RuntimeInactiveState status={statusData} statusPending={status.isPending} label="运行日志" />
                  ) : (
                    <RuntimeLogsCard
                      key={scopeKey}
                      allowFollow
                      selectedPod={focusedPodName}
                      livePods={livePods}
                      podColorMap={podColorMap}
                      onSelectPod={(name) => {
                        setFocusedPodName(name);
                        patchSearch({ pod: name || undefined });
                      }}
                      onOpenEvents={(pod) => setEventsDialog({ pod, deploymentSlug: activeDeploymentName })}
                      onOpenDetail={(pod) => setDetailPod(pod)}
                      onSwitchToTerminal={(podName) => requestTerminalForPod(activeDeploymentName, podName)}
                    />
                  )}
                </TabsContent>
              )}
              <TabsContent value="terminal" forceMount className="mt-0 data-[state=inactive]:hidden">
                {terminalVisited && (
                  <Suspense fallback={<Notice tone="info">正在加载容器终端…</Notice>}>
                    <LazyRuntimeTerminal
                      key={scopeKey}
                      workspaceId={app.workspaceId}
                      applicationId={app.id}
                      environmentId={activeEnvironmentId}
                      environmentSlug={activeEnvironmentSlug}
                      deploymentName={activeDeploymentName}
                      canExec={execAllowed}
                      running={isRuntimeActive(statusData)}
                      desiredReplicas={statusData?.desiredReplicas}
                      pods={discoveredPods}
                      podItems={livePods}
                      podColorMap={podColorMap}
                      selectedPod={focusedPodName}
                      onSelectPod={(name) => {
                        setFocusedPodName(name);
                        patchSearch({ pod: name || undefined });
                      }}
                      onRequestPodChange={(name) => requestTerminalForPod(activeDeploymentName, name)}
                      onStatusChange={setTerminalStatus}
                      disconnectNonce={disconnectNonce}
                      canReadLogs={logsAllowed}
                      onOpenEvents={(pod) => setEventsDialog({ pod, deploymentSlug: activeDeploymentName })}
                      onOpenDetail={(pod) => setDetailPod(pod)}
                      onSwitchToLogs={(podName) => openLogsForPod(activeDeploymentName, podName)}
                    />
                  </Suspense>
                )}
              </TabsContent>
            </Tabs>
          </div>
        </>
      ) : (
        <Notice>当前账户无运行观察权限，可切换上方「发布记录」查看历史发布。</Notice>
      )}

      <PodEventsDialog
        pod={eventsDialog?.pod ?? null}
        deploymentName={eventsDialog?.deploymentSlug}
        onClose={() => setEventsDialog(null)}
      />
      <PodDetailDialog pod={detailPod} onClose={() => setDetailPod(null)} />
      <RestartPodDialog
        pod={restartDialog?.pod ?? null}
        deploymentName={restartDialog?.deploymentSlug}
        onClose={() => setRestartDialog(null)}
        singleReplicaRisk={restartDialog?.singleReplicaRisk ?? false}
      />

      {pendingRuntimeAction && (
        <RuntimeActionModal
          action={pendingRuntimeAction.action}
          deploymentName={pendingRuntimeAction.deploymentSlug}
          onClose={() => setPendingRuntimeAction(null)}
        />
      )}

      <Dialog open={Boolean(pendingTerminalSwitch)} onOpenChange={(open) => { if (!open) setPendingTerminalSwitch(null); }}>
        <DialogContent className="w-[calc(100%-2rem)]">
          <DialogHeader>
            <DialogTitle>切换终端目标实例？</DialogTitle>
            <DialogDescription>
              当前终端会话仍处于活动状态；切换到实例「{pendingTerminalSwitch?.podName}」将断开现有会话，并需手动点击「连接终端」重新建立连接。
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={() => setPendingTerminalSwitch(null)}>
              取消
            </Button>
            <Button type="button" variant="default" onClick={confirmTerminalSwitch}>
              断开并切换
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {can(app, "deployment:write") && (
        <DeployModal
          open={deployOpen}
          onOpenChange={handleDeployOpenChange}
          initialArtifactId={search.artifactId}
          deployIntent={search.deploy}
          workspaceSlug={workspaceSlug}
        />
      )}
    </div>
  );
}

export function DeploymentReleasesPage() {
  const app = useApplication();
  const { activeEnvironment, environments, activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName, deployments } = useApplicationDeployment();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const navigate = useNavigate();
  const { cursor, onPage } = useCursor();
  const search = useSearch({ strict: false }) as { artifactId?: string; deploy?: string };
  const [deployOpen, setDeployOpen] = useState(Boolean(search.artifactId || search.deploy));

  function handleDeployOpenChange(next: boolean) {
    setDeployOpen(next);
    if (!next && (search.artifactId || search.deploy)) {
      void navigate({
        to: "/w/$workspaceSlug/apps/$applicationSlug/deployments/releases",
        params: { workspaceSlug, applicationSlug: app.name },
        search: ((prev: Record<string, unknown>) => ({ ...prev, deploy: undefined, artifactId: undefined })) as never,
        replace: true,
      });
    }
  }
  const [promoteTarget, setPromoteTarget] = useState<Release | null>(null);
  // Promote across environments or across deployment slots within the same environment.
  const canPromote = (environments.length > 1 || deployments.length > 1) && can(app, "deployment:write");
  const [pollingReleases, setPollingReleases] = useState(false);
  const query = useRPC(
    DeploymentService.method.listDeployments,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      limit: 24,
      cursor,
    },
    { enabled: can(app, "deployment:read"), refetchInterval: pollingReleases ? 5000 : false },
  );
  const hasActiveReleaseOp = Boolean(query.data?.deployments.some((item) => isOpActive(item.operation?.state)));
  useEffect(() => {
    setPollingReleases(hasActiveReleaseOp);
  }, [hasActiveReleaseOp]);

  if (!can(app, "deployment:read")) return <Notice>没有读取发布记录的权限。</Notice>;

  return (
    <div className="stack">
      {deploySubNav(app, workspaceSlug, "releases", contextSearchParams(activeEnvironment, activeDeploymentName))}

      <div>
        <h2 className="text-lg font-semibold">发布记录</h2>
        <p className="mt-0.5 text-sm text-muted-foreground">
          每次部署、回滚与启停操作都记录为独立冻结快照；新发布失败时旧版本继续提供服务。
        </p>
      </div>

      <QueryState query={query} fallback={<TableSkeleton rows={4} cols={4} />}>
        {query.data?.deployments.length ? (
          <>
            <DataTable
              label="应用发布记录"
              rows={query.data.deployments}
              columns={[
                {
                  id: "id",
                  title: "操作 / Release",
                  cell: (deployment) => (
                    <div className="space-y-1">
                      <Link
                        className="text-link inline-flex items-center font-mono text-xs font-medium"
                        to="/w/$workspaceSlug/apps/$applicationSlug/deployments/$operationId"
                        params={{
                          workspaceSlug,
                          applicationSlug: app.name,
                          operationId: deployment.operation?.id ?? "",
                        }}
                      >
                        {shortValue(deployment.operation?.id ?? "", 14, 6)
                          ? `操作 #${shortValue(deployment.operation?.id ?? "", 14, 6)}`
                          : "—"}
                      </Link>
                      {deployment.release?.id && (
                        <div className="text-[11px] text-muted-foreground">
                          <CopyableValue value={deployment.release.id} label="发布 ID" head={10} tail={4} />
                        </div>
                      )}
                    </div>
                  ),
                },
                {
                  id: "state",
                  title: "动作与结果",
                  cell: (deployment) => (
                    <div className="space-y-1">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <StatusFromMeta meta={deploymentStateMeta(deployment.operation?.state)} />
                        <Badge variant="outline">{deploymentActionLabel(deployment.operation?.action)}</Badge>
                        {deployment.release?.source === "PROMOTE" && <Badge variant="secondary">晋级</Badge>}
                      </div>
                      <p className="font-mono text-[11px] tabular-nums text-muted-foreground">
                        代次 #{deployment.operation?.generation?.toString() ?? "0"}
                        {deployment.operation?.errorCode ? ` · ${deployment.operation.errorCode}` : ""}
                      </p>
                    </div>
                  ),
                },
                {
                  id: "config",
                  title: "冻结配置与镜像",
                  cell: (deployment) => (
                    <div className="space-y-1 text-xs">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <p className="tabular-nums font-medium">
                          运行配置 v{deployment.release?.runtimeConfigRevision?.toString() ?? "—"}
                        </p>
                        {(deployment.release?.replicas ?? 0) > 1 && (
                          <Badge variant="secondary">副本 ×{deployment.release?.replicas}</Badge>
                        )}
                      </div>
                      {deployment.release?.artifact?.imageRef ? (
                        <div className="flex flex-wrap items-center gap-1.5">
                          <Badge variant="secondary">直接镜像</Badge>
                          <CopyableValue value={deployment.release.artifact.imageRef} label="镜像引用" head={22} tail={8} />
                        </div>
                      ) : deployment.release?.artifact?.digest ? (
                        <div className="space-y-1">
                          {(deployment.release.artifact.tag || deployment.release.artifact.gitBranch || deployment.release.artifact.gitCommitSha) && (
                            <div className="flex flex-wrap items-center gap-1.5">
                              {deployment.release.artifact.tag && (
                                <CopyableValue
                                  value={deployment.release.artifact.tag}
                                  label="镜像版本"
                                  head={24}
                                  tail={10}
                                />
                              )}
                              {deployment.release.artifact.gitBranch && (
                                <Badge variant="outline" className="max-w-full truncate font-normal">
                                  {deployment.release.artifact.gitBranch}
                                </Badge>
                              )}
                              {deployment.release.artifact.gitCommitSha && (
                                <span className="font-mono text-[11px] tabular-nums text-muted-foreground">
                                  {shortCommit(deployment.release.artifact.gitCommitSha)}
                                </span>
                              )}
                            </div>
                          )}
                          <CopyableValue
                            value={deployment.release.artifact.digest}
                            label="镜像 Digest"
                            head={14}
                            tail={6}
                          />
                        </div>
                      ) : (
                        <span className="text-muted-foreground">无镜像摘要</span>
                      )}
                    </div>
                  ),
                },
                {
                  id: "time",
                  title: "创建时间",
                  cell: (deployment) => (
                    <RelativeTime value={deployment.operation?.createdAt} className="text-xs text-muted-foreground" />
                  ),
                },
                ...(canPromote
                  ? [
                      {
                        id: "actions",
                        title: "操作",
                        cell: (deployment: NonNullable<typeof query.data>["deployments"][number]) =>
                          deployment.release?.id ? (
                            <Button
                              type="button"
                              variant="outline"
                              size="sm"
                              onClick={() => setPromoteTarget(deployment.release!)}
                            >
                              <ArrowUpRight className="size-3.5" aria-hidden="true" />
                              晋级
                            </Button>
                          ) : (
                            <span className="text-xs text-muted-foreground">—</span>
                          ),
                      },
                    ]
                  : []),
              ]}
            />
            <Pager cursor={cursor} nextCursor={query.data.nextCursor} onPage={onPage} />
          </>
        ) : (
          <Empty
            icon={<History className="size-5" />}
            title="尚无发布记录"
            description={
              app.deployMode === "IMAGE"
                ? "填写外部 OCI 镜像引用并绑定已确认的运行配置，即可部署上线。"
                : app.deployMode === "TEMPLATE"
                  ? "确认运行配置后即可发起部署，系统将记录每次发布快照。"
                  : "完成镜像构建与产物校验后，即可绑定已确认的运行配置部署新版本。"
            }
          >
            <div className="flex flex-wrap justify-center gap-2">
              {app.deployMode !== "IMAGE" && app.deployMode !== "TEMPLATE" && can(app, "build:read") && (
                <Button variant="outline" size="sm" asChild>
                  <Link
                    to="/w/$workspaceSlug/apps/$applicationSlug/builds"
                    params={{ workspaceSlug, applicationSlug: app.name }}
                  >
                    <Hammer className="size-3.5" />
                    前往构建
                  </Link>
                </Button>
              )}
              {can(app, "deployment:write") && (
                <Button size="sm" onClick={() => setDeployOpen(true)}>
                  <Rocket className="size-3.5" />
                  部署新版本
                </Button>
              )}
            </div>
          </Empty>
        )}
      </QueryState>

      {promoteTarget && <PromoteDialog release={promoteTarget} onClose={() => setPromoteTarget(null)} />}

      {can(app, "deployment:write") && (
        <DeployModal
          open={deployOpen}
          onOpenChange={handleDeployOpenChange}
          initialArtifactId={search.artifactId}
          deployIntent={search.deploy}
          workspaceSlug={workspaceSlug}
        />
      )}
    </div>
  );
}

function RuntimeActionModal({
  action,
  deploymentName,
  onClose,
}: {
  action: "START" | "STOP" | "RESTART";
  deploymentName?: string;
  onClose: () => void;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const targetDeployment = deploymentName || activeDeploymentName;
  const client = useQueryClient();
  const [loading, setLoading] = useState(true);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const [expected, setExpected] = useState<Omit<ExpectedRuntime, "$typeName">>();
  const key = useRef(crypto.randomUUID());
  const label = action === "START" ? "启动" : action === "STOP" ? "停止" : "重启";

  useEffect(() => {
    let active = true;
    setLoading(true);
    setError("");
    void Promise.all([
      platform.deployments.getRuntimeStatus({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: targetDeployment,
      }),
      platform.runtime.getRuntimeConfig({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: targetDeployment,
      }),
    ])
      .then(([fresh, config]) => {
        if (!active) return;
        if (!fresh.status || !config.config) throw new Error("服务端未返回完整的运行状态或配置版本。");
        setExpected({
          generation: fresh.status.generation,
          servingReleaseId: fresh.status.servingReleaseId,
          configRevision: config.config.revision,
        });
      })
      .catch((reason) => {
        if (active) setError(errorMessage(reason));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [app.workspaceId, app.id, activeEnvironmentId, targetDeployment, action]);

  async function confirm() {
    if (!expected || submitting) return;
    setSubmitting(true);
    setError("");
    try {
      await platform.deployments.changeRuntime({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: targetDeployment,
        action,
        expected,
        idempotencyKey: `${key.current}-${action}`,
      });
      await invalidateMethods(client, [
        "GetRuntimeStatus",
        "ListDeployments",
        "GetApplication",
        "ListApplicationEnvironments",
        "ListApplicationDeployments",
        "ListRuntimePods",
      ]);
      toast.success(`已受理「${label}${app.name}」操作，请结合运行观察确认生效`);
      onClose();
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !submitting && onClose()}>
      <DialogContent className="w-[calc(100%-2rem)]">
        <DialogHeader>
          <DialogTitle>确认{label}「{app.name}」？</DialogTitle>
          <DialogDescription>
            {action === "STOP"
              ? "停止应用工作负载，已挂载的持久卷数据会继续保留。"
              : action === "RESTART"
                ? "按当前服务版本重新启动容器实例，不会切换运行配置草稿。"
                : "按最近适用的运行版本恢复启动应用实例。"}
          </DialogDescription>
        </DialogHeader>
        {loading ? (
          <div className="flex items-center gap-2 py-4 text-sm text-muted-foreground">
            <LoaderCircle className="size-4 animate-spin" />
            正在核对最新运行代次与配置版本…
          </div>
        ) : expected ? (
          <div className="rounded-lg border bg-surface-subtle/60 p-3.5 text-xs text-muted-foreground tabular-nums">
            已锁定当前代次 #{expected.generation.toString()} · 服务版本 {expected.servingReleaseId || "无"} · 最新配置 v
            {expected.configRevision.toString()}
          </div>
        ) : null}
        {error && <Notice tone="error">{error}</Notice>}
        <DialogFooter>
          <Button variant="outline" disabled={submitting} onClick={onClose}>
            取消
          </Button>
          <Button
            variant={action === "STOP" ? "destructive" : "default"}
            disabled={loading || !expected || submitting}
            onClick={() => void confirm()}
          >
            {submitting ? (
              <>
                <LoaderCircle className="animate-spin" />
                正在提交…
              </>
            ) : (
              `确认${label}`
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// Sentinel for selecting public images without attaching a private registry credential.
const PUBLIC_REGISTRY_VALUE = "__public__";

// Mirrors the backend ociTagPattern for template version tags.
const templateVersionPattern = /^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/;

function renderTemplateImage(imageTemplate: string, version: string): string {
  if (!imageTemplate) return "";
  if (!imageTemplate.includes("{{version}}")) return imageTemplate;
  const trimmed = version.trim();
  if (!trimmed) return "";
  return imageTemplate.replaceAll("{{version}}", trimmed);
}

function extractTemplateVersion(imageTemplate: string, imageRef: string): string {
  if (!imageTemplate || !imageRef || !imageTemplate.includes("{{version}}")) return "";
  const [prefix, suffix = ""] = imageTemplate.split("{{version}}", 2);
  if (!imageRef.startsWith(prefix) || (suffix && !imageRef.endsWith(suffix))) return "";
  const end = suffix ? imageRef.length - suffix.length : imageRef.length;
  if (end <= prefix.length) return "";
  return imageRef.slice(prefix.length, end);
}

type DeploySourceMode = "reuse" | "artifact" | "template" | "image";

// Focused deploy modal with current-image reuse, template version picker, artifact/registry selectors, debounced auto-preflight, and config diff.
function DeployModal({
  open,
  onOpenChange,
  initialArtifactId,
  deployIntent,
  workspaceSlug,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  initialArtifactId?: string;
  deployIntent?: string;
  workspaceSlug: string;
}) {
  const user = useUser();
  const app = useApplication();
  const { activeEnvironment, activeEnvironmentId, loading: envLoading } = useApplicationEnvironment();
  const { activeDeployment, activeDeploymentName, loading: deployLoading } = useApplicationDeployment();
  const client = useQueryClient();
  const navigate = useNavigate();
  const isTemplateApp = app.deployMode === "TEMPLATE";
  const hideArtifactTab = app.deployMode === "IMAGE" || isTemplateApp;
  const builds = useRPC(
    BuildService.method.listBuilds,
    { workspaceId: app.workspaceId, applicationId: app.id, limit: 50 },
    { enabled: open && !hideArtifactTab && can(app, "build:read") },
  );
  const connectionQuery = useRPC(
    CatalogService.method.getApplicationConnection,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: open && isTemplateApp && Boolean(app.templateId) && can(app, "runtime:read") && !envLoading && !deployLoading },
  );
  const runtime = useRPC(
    RuntimeConfigService.method.getRuntimeConfig,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: open },
  );
  const statusQuery = useRPC(
    DeploymentService.method.getRuntimeStatus,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: open && can(app, "runtime:read") },
  );
  const releasesQuery = useRPC(
    DeploymentService.method.listDeployments,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      limit: 24,
      cursor: "",
    },
    { enabled: open && can(app, "deployment:read") },
  );
  const policy = useRPC(
    InventoryService.method.resolveExecution,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      expectedPolicyRevision: 0n,
      runtime: true,
    },
    { enabled: open },
  );

  const verifiedBuilds = useMemo(
    () => (builds.data?.builds ?? []).filter((b) => b.state === "SUCCEEDED" && b.artifact?.state === "VERIFIED" && b.artifact.id),
    [builds.data],
  );
  const initialBuildQuery = useRPC(
    BuildService.method.getBuild,
    { workspaceId: app.workspaceId, applicationId: app.id, buildId: initialArtifactId ?? "" },
    {
      enabled:
        open &&
        !hideArtifactTab &&
        Boolean(initialArtifactId) &&
        !verifiedBuilds.some((b) => b.artifact?.id === initialArtifactId) &&
        can(app, "build:read"),
    },
  );
  const selectableBuilds = useMemo(() => {
    const extra = initialBuildQuery.data?.build;
    if (
      initialArtifactId &&
      extra &&
      extra.state === "SUCCEEDED" &&
      extra.artifact?.state === "VERIFIED" &&
      extra.artifact.id === initialArtifactId &&
      !verifiedBuilds.some((b) => b.artifact?.id === initialArtifactId)
    ) {
      return [extra, ...verifiedBuilds];
    }
    return verifiedBuilds;
  }, [initialArtifactId, initialBuildQuery.data, verifiedBuilds]);

  const servingRelease = useMemo(() => {
    const items = releasesQuery.data?.deployments ?? [];
    const servingId = statusQuery.data?.status?.servingReleaseId ?? "";
    if (servingId) {
      const exact = items.find((item) => item.release?.id === servingId)?.release;
      if (exact?.artifact && (exact.artifact.id || exact.artifact.imageRef)) return exact;
    }
    return items.find(
      (item) => item.operation?.state === "SUCCEEDED" && item.release?.artifact && (item.release.artifact.id || item.release.artifact.imageRef),
    )?.release;
  }, [releasesQuery.data, statusQuery.data]);
  const reusableArtifact = servingRelease?.artifact;
  const canReuse = Boolean(reusableArtifact && (reusableArtifact.id || reusableArtifact.imageRef));

  const templateConn = connectionQuery.data?.connection;
  const templateImageTemplate = templateConn?.templateImageTemplate ?? "";
  const templateDefaultVersion = templateConn?.templateDefaultVersion ?? "";
  const templateVersions = useMemo(() => templateConn?.templateVersions ?? [], [templateConn?.templateVersions]);
  const templateName = templateConn?.templateName || app.templateId;
  const hasTemplateMode = isTemplateApp && Boolean(templateImageTemplate);
  const templateNeedsVersion = templateImageTemplate.includes("{{version}}");

  const config = runtime.data?.config;
  const servingConfigRev = statusQuery.data?.status?.servingConfigRevision ?? 0n;
  const hasPendingConfigUpdate = Boolean(
    config && config.confirmed && servingConfigRev > 0n && config.revision > servingConfigRev,
  );
  const preferReuse = canReuse && (deployIntent === "config" || hasPendingConfigUpdate || isTemplateApp);
  const computeDefaultMode = (): DeploySourceMode => {
    if (initialArtifactId && !hideArtifactTab) return "artifact";
    if (preferReuse) return "reuse";
    if (hasTemplateMode) return "template";
    if (hideArtifactTab) return canReuse && isTemplateApp ? "reuse" : "image";
    return "artifact";
  };

  const [manualRegistryMode, setManualRegistryMode] = useState(false);
  const [manualTemplateVersion, setManualTemplateVersion] = useState(false);
  const [artifactId, setArtifactId] = useState(initialArtifactId ?? "");
  const [selectedVersion, setTemplateVersion] = useState<string>();
  const [sourceMode, setSourceMode] = useState<DeploySourceMode>(computeDefaultMode);
  const [imageRef, setImageRef] = useState("");
  const [registryId, setRegistryId] = useState("");
  const [fieldErrors, setFieldErrors] = useState<{ templateVersion?: string; imageRef?: string }>({});
  const [touched, setTouched] = useState<{ templateVersion?: boolean; imageRef?: boolean }>({});
  const [checking, setChecking] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const [request, setRequest] = useState<MessageInitShape<typeof CreateDeploymentRequestSchema>>();
  const [preflight, setPreflight] = useState<PreviewDeploymentResponse>();
  const [comparison, setComparison] = useState<{ revision: bigint; changes: RuntimeConfigChange[] }>();
  const idempotency = useRef({ fingerprint: "", key: "" });
  const preflightSeq = useRef(0);
  const autoTimer = useRef<number | undefined>(undefined);
  const userPickedMode = useRef(false);
  const wasOpen = useRef(false);
  const lastSlotKey = useRef("");

  // Only global admins can list platform registry connections; other roles fall back to manual ID input.
  const registries = useRPC(
    InventoryService.method.listRegistries,
    { limit: 50, cursor: "" },
    { enabled: open && sourceMode === "image" && user.instanceAdmin },
  );
  const availableRegistries = registries.data?.registries ?? [];

  const validateTemplateVersion = (value: string): string | undefined => {
    if (!templateNeedsVersion) return undefined;
    const trimmed = value.trim();
    if (!trimmed) return "请选择或填写模板版本标签（例如 8.4）。";
    if (!templateVersionPattern.test(trimmed)) {
      return "版本标签需以字母或数字开头，仅含字母、数字、点、下划线和中划线（1～64 位）。";
    }
    return undefined;
  };
  const validateImageRef = (value: string): string | undefined => {
    const trimmed = value.trim();
    if (!trimmed) return "请填写要部署的镜像引用，例如 nginx:alpine 或 ghcr.io/org/app:v1.2.3。";
    if (/\s/.test(trimmed)) return "镜像引用不能包含空格，请填写合法的 OCI 镜像地址。";
    return undefined;
  };

  const currentVersion = extractTemplateVersion(templateImageTemplate, reusableArtifact?.imageRef ?? "");
  const recommendedVersion = templateVersions.includes(templateDefaultVersion) ? templateDefaultVersion : templateVersions[0];
  const templateVersion = selectedVersion ?? (currentVersion || recommendedVersion || templateDefaultVersion);
  const renderedTemplateImage = renderTemplateImage(templateImageTemplate, templateVersion);

  // Ignore a late preview for a different deployment, source or image.
  useEffect(() => {
    preflightSeq.current++;
    setChecking(false);
    setRequest(undefined);
    setPreflight(undefined);
    setComparison(undefined);
    setError("");
  }, [open, app.id, activeEnvironmentId, activeDeploymentName, sourceMode, renderedTemplateImage, artifactId, imageRef, registryId]);

  useEffect(() => {
    const slotKey = `${activeEnvironmentId}:${activeDeploymentName}`;
    if (!open) {
      wasOpen.current = false;
      userPickedMode.current = false;
      lastSlotKey.current = "";
      return;
    }
    if (!wasOpen.current || lastSlotKey.current !== slotKey) {
      wasOpen.current = true;
      lastSlotKey.current = slotKey;
      userPickedMode.current = false;
      setError("");
      setFieldErrors({});
      setTouched({});
      setRequest(undefined);
      setPreflight(undefined);
      setComparison(undefined);
      setImageRef("");
      setRegistryId("");
      setTemplateVersion(undefined);
      setManualTemplateVersion(false);
      setManualRegistryMode(false);
      setSourceMode(computeDefaultMode());
      setArtifactId(initialArtifactId || verifiedBuilds[0]?.artifact?.id || "");
    } else if (!artifactId && verifiedBuilds[0]?.artifact?.id) {
      setArtifactId(verifiedBuilds[0].artifact!.id);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, activeEnvironmentId, activeDeploymentName, initialArtifactId, verifiedBuilds]);

  // Switch default source mode automatically once async status/releases/template arrive, unless the user picked a tab manually.
  useEffect(() => {
    if (!open || userPickedMode.current) return;
    if (initialArtifactId && !hideArtifactTab) return;
    let nextMode: DeploySourceMode | undefined;
    if (preferReuse && sourceMode !== "reuse") {
      nextMode = "reuse";
    } else if (!canReuse && hasTemplateMode && sourceMode !== "template") {
      nextMode = "template";
    } else if (!canReuse && !hasTemplateMode && sourceMode === "reuse") {
      nextMode = hideArtifactTab ? "image" : "artifact";
    } else if (!hasTemplateMode && sourceMode === "template") {
      nextMode = canReuse ? "reuse" : hideArtifactTab ? "image" : "artifact";
    }
    if (nextMode) {
      setSourceMode(nextMode);
      setRequest(undefined);
      setPreflight(undefined);
      setComparison(undefined);
      setError("");
      setFieldErrors({});
      setTouched({});
    }
  }, [open, initialArtifactId, hideArtifactTab, preferReuse, canReuse, hasTemplateMode, sourceMode]);

  // Prefetch pending config diff in reuse mode so operators see what changes before deploying.
  const previewBaseRevision = sourceMode === "reuse" && servingConfigRev > 0n && config && config.revision > servingConfigRev
    ? servingConfigRev
    : 0n;
  const reuseDiffQuery = useRPC(
    RuntimeConfigService.method.compareRuntimeConfigs,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      baseRevision: previewBaseRevision,
      targetRevision: config?.revision ?? 0n,
    },
    { enabled: open && previewBaseRevision > 0n && Boolean(config?.revision) },
  );

  async function runPreflight() {
    if (autoTimer.current !== undefined) {
      window.clearTimeout(autoTimer.current);
      autoTimer.current = undefined;
    }
    const seq = ++preflightSeq.current;
    const trimmedArtifact = artifactId.trim();
    const trimmedImage = imageRef.trim();
    const trimmedRegistry = registryId.trim();
    if (sourceMode === "reuse" && !canReuse) {
      setError("当前部署槽位尚无可供沿用的生效镜像，请先切换为指定镜像或构建产物。");
      return;
    }
    if (sourceMode === "artifact" && !trimmedArtifact) {
      setError("请先从最近已验证构建中选择镜像产物。");
      return;
    }
    if (sourceMode === "template") {
      const nextErr = validateTemplateVersion(templateVersion);
      if (nextErr) {
        setFieldErrors((prev) => ({ ...prev, templateVersion: nextErr }));
        setError("请修正标红的模板版本字段后重试。");
        return;
      }
      if (!renderedTemplateImage) {
        setError("当前模板缺少可用的镜像模板，请切换到自定义镜像部署。");
        return;
      }
    }
    if (sourceMode === "image") {
      const nextErr = validateImageRef(imageRef);
      if (nextErr) {
        setFieldErrors((prev) => ({ ...prev, imageRef: nextErr }));
        setError("请修正标红的镜像引用字段后重试。");
        return;
      }
    }
    setChecking(true);
    setError("");
    setFieldErrors({});
    setRequest(undefined);
    setPreflight(undefined);
    setComparison(undefined);
    try {
      const [status, freshConfig, execution] = await Promise.all([
        platform.deployments.getRuntimeStatus({
          workspaceId: app.workspaceId,
          applicationId: app.id,
          environmentId: activeEnvironmentId,
          deploymentName: activeDeploymentName,
        }),
        platform.runtime.getRuntimeConfig({
          workspaceId: app.workspaceId,
          applicationId: app.id,
          environmentId: activeEnvironmentId,
          deploymentName: activeDeploymentName,
        }),
        platform.inventory.resolveExecution({
          workspaceId: app.workspaceId,
          applicationId: app.id,
          environmentId: activeEnvironmentId,
          deploymentName: activeDeploymentName,
          expectedPolicyRevision: 0n,
          runtime: true,
        }),
      ]);
      if (seq !== preflightSeq.current) return;
      if (!status.status || !freshConfig.config || !execution.summary) {
        throw new Error("缺少最新运行状态、配置或平台策略，无法安全提交。");
      }
      const viewedRevision = runtime.data?.config?.revision;
      if (viewedRevision !== undefined && viewedRevision > 0n && freshConfig.config.revision !== viewedRevision) {
        await invalidateMethods(client, ["GetRuntimeConfig"]);
        throw new Error(
          `运行配置已更新（v${viewedRevision.toString()} → v${freshConfig.config.revision.toString()}），请核对最新配置后再重新预检。`,
        );
      }
      if (!freshConfig.config.confirmed || freshConfig.config.revision <= 0n) {
        throw new Error("当前最新运行配置尚未确认，请先到「运行配置」保存并确认后再部署。");
      }
      if (!execution.summary.ready) {
        throw new Error(execution.summary.reason || "平台运行资源尚未就绪。");
      }
      const reuseImageRef = reusableArtifact?.imageRef ?? "";
      const payload = {
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: activeDeploymentName,
        // Reuse mode mirrors the serving release's image/artifact tuple directly.
        artifactId:
          sourceMode === "reuse"
            ? reuseImageRef
              ? ""
              : (reusableArtifact?.id ?? "")
            : sourceMode === "artifact"
              ? trimmedArtifact
              : "",
        imageRef:
          sourceMode === "reuse"
            ? reuseImageRef
            : sourceMode === "template"
              ? renderedTemplateImage
              : sourceMode === "image"
                ? trimmedImage
                : "",
        registryId:
          sourceMode === "reuse"
            ? reuseImageRef
              ? (reusableArtifact?.registryId ?? "")
              : ""
            : sourceMode === "image"
              ? trimmedRegistry
              : "",
        runtimeConfigRevision: freshConfig.config.revision,
        expectedPolicyRevision: execution.summary.policyRevision,
        expected: {
          generation: status.status.generation,
          servingReleaseId: status.status.servingReleaseId,
          configRevision: freshConfig.config.revision,
        },
      };
      const fingerprint = JSON.stringify(payload, (_, v) => (typeof v === "bigint" ? v.toString() : v));
      if (idempotency.current.fingerprint !== fingerprint) {
        idempotency.current = { fingerprint, key: crypto.randomUUID() };
      }
      const baseRevision = status.status.servingConfigRevision;
      const [checked, compared] = await Promise.all([
        platform.deployments.previewDeployment(payload),
        baseRevision > 0n
          ? platform.runtime.compareRuntimeConfigs({
              workspaceId: app.workspaceId,
              applicationId: app.id,
              environmentId: activeEnvironmentId,
              deploymentName: activeDeploymentName,
              baseRevision,
              targetRevision: freshConfig.config.revision,
            })
          : undefined,
      ]);
      if (seq !== preflightSeq.current) return;
      setPreflight(checked);
      setComparison(compared && { revision: baseRevision, changes: compared.changes });
      setRequest({ ...payload, idempotencyKey: idempotency.current.key });
    } catch (reason) {
      if (seq === preflightSeq.current) setError(errorMessage(reason));
    } finally {
      if (seq === preflightSeq.current) setChecking(false);
    }
  }

  // Debounced auto-preflight once inputs, confirmed config, and execution policy are all ready.
  useEffect(() => {
    if (!open || request || checking || error) return;
    const readyConfig = Boolean(runtime.data?.config?.confirmed && (runtime.data.config.revision ?? 0n) > 0n);
    const readyPolicy = Boolean(policy.data?.summary?.ready);
    const hasTarget =
      sourceMode === "reuse"
        ? canReuse
        : sourceMode === "template"
          ? Boolean(renderedTemplateImage) && !validateTemplateVersion(templateVersion)
          : sourceMode === "artifact"
            ? Boolean(artifactId.trim())
            : Boolean(imageRef.trim()) && !validateImageRef(imageRef);
    if (!readyConfig || !readyPolicy || !hasTarget) return;
    const delay = sourceMode === "reuse" || (sourceMode === "template" && !manualTemplateVersion) ? 150 : 600;
    autoTimer.current = window.setTimeout(() => {
      autoTimer.current = undefined;
      void runPreflight();
    }, delay);
    return () => {
      if (autoTimer.current !== undefined) {
        window.clearTimeout(autoTimer.current);
        autoTimer.current = undefined;
      }
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, sourceMode, canReuse, artifactId, renderedTemplateImage, templateVersion, manualTemplateVersion, imageRef, registryId, runtime.data?.config?.confirmed, runtime.data?.config?.revision, policy.data?.summary?.ready, request, checking, error]);

  async function submitDeploy() {
    if (!request || submitting) return;
    setSubmitting(true);
    setError("");
    try {
      const response = await platform.deployments.createDeployment(request);
      if (!response.deployment?.operation?.id) {
        throw new Error("未返回发布操作，请刷新发布记录确认后再重试。");
      }
      await invalidateMethods(client, [
        "GetRuntimeStatus",
        "ListDeployments",
        "GetApplication",
        "GetApplicationConnection",
        "ListApplicationEnvironments",
        "ListApplicationDeployments",
      ]);
      toast.success(sourceMode === "reuse" ? "已受理新配置发布，正在等待实例就绪" : "发布操作已受理，正在等待实例就绪");
      onOpenChange(false);
      await navigate({
        to: "/w/$workspaceSlug/apps/$applicationSlug/deployments/$operationId",
        params: {
          workspaceSlug,
          applicationSlug: app.name,
          operationId: response.deployment.operation.id,
        },
        search: contextSearchParams(activeEnvironment, activeDeploymentName) as never,
      });
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  const runtimeType = config?.type || app.summary?.runtimeType || "HTTP";
  const isReuseMode = sourceMode === "reuse";
  const effectiveChanges = comparison?.changes ?? reuseDiffQuery.data?.changes;
  const effectiveBaseRev = comparison?.revision ?? previewBaseRevision;

  function handleModeChange(value: string) {
    const nextMode = value as DeploySourceMode;
    userPickedMode.current = true;
    setSourceMode(nextMode);
    if (nextMode === "image" && !imageRef) {
      if (reusableArtifact?.imageRef) {
        setImageRef(reusableArtifact.imageRef);
        setRegistryId(reusableArtifact.registryId ?? "");
      } else if (renderedTemplateImage) {
        setImageRef(renderedTemplateImage);
      }
    }
    setRequest(undefined);
    setPreflight(undefined);
    setComparison(undefined);
    setError("");
    setFieldErrors({});
    setTouched({});
  }

  return (
    <Dialog open={open} onOpenChange={(next) => !submitting && onOpenChange(next)}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] max-w-2xl overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{isReuseMode ? `应用最新配置 · ${app.name}` : `部署新版本 · ${app.name}`}</DialogTitle>
          <DialogDescription>
            {isReuseMode
              ? `沿用当前正在运行的镜像，仅应用最新已确认运行配置（v${config?.revision?.toString() ?? "0"}），无需重新构建或重新选择构建产物。`
              : sourceMode === "template"
                ? `选择「${templateName}」模板版本，并绑定最新已确认运行配置（v${config?.revision?.toString() ?? "0"}）执行发布预检。`
                : hideArtifactTab
                  ? `填写或调整 OCI 镜像引用，并绑定最新已确认运行配置（v${config?.revision?.toString() ?? "0"}）执行发布预检。`
                  : `选择本应用已验证的镜像产物，或直接填写外部镜像引用，并绑定最新已确认运行配置（v${config?.revision?.toString() ?? "0"}）执行发布预检。`}
          </DialogDescription>
        </DialogHeader>

        <div className="space-y-4">
          {policy.data?.summary && (
            <Notice tone={policy.data.summary.ready ? "info" : "warning"}>
              {[
                `策略 v${policy.data.summary.policyRevision.toString()}`,
                policy.data.summary.platform,
                policy.data.summary.ready ? "平台运行资格已通过" : policy.data.summary.reason || "运行资源未就绪",
              ]
                .filter(Boolean)
                .join(" · ")}
              {runtimeType === "HTTP" && policy.data.summary.defaultDomain && (
                <span className="mt-0.5 block font-mono text-xs">默认地址：{policy.data.summary.defaultDomain}</span>
              )}
              {runtimeType === "TCP" && (
                <span className="mt-0.5 block font-mono text-xs">
                  内网地址：{activeDeployment?.internalHost || (activeDeploymentName === "default" && activeEnvironment?.internalHost) || "仅集群内访问（无公网域名）"}
                </span>
              )}
              {!policy.data.summary.ready && user.instanceAdmin && (
                <Link
                  className="text-link mt-1 inline-block text-xs font-medium"
                  to="/platform/environments"
                  onClick={() => onOpenChange(false)}
                >
                  前往全局环境与集群配置 →
                </Link>
              )}
            </Notice>
          )}

          {config && !config.confirmed && (
            <Notice tone="warning">
              当前运行配置（v{config.revision.toString()}）为未确认草稿。
              <Link
                className="text-link ml-1 font-medium"
                to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                params={{ workspaceSlug, applicationSlug: app.name }}
                search={contextSearchParams(activeEnvironment, activeDeploymentName) as never}
                onClick={() => onOpenChange(false)}
              >
                前往确认配置 →
              </Link>
            </Notice>
          )}

          <Tabs value={sourceMode} onValueChange={handleModeChange}>
            <TabsList aria-label="部署来源">
              {canReuse && <TabsTrigger value="reuse">沿用当前镜像</TabsTrigger>}
              {hasTemplateMode && <TabsTrigger value="template">模板版本</TabsTrigger>}
              {!hideArtifactTab && <TabsTrigger value="artifact">构建产物</TabsTrigger>}
              <TabsTrigger value="image">
                {hasTemplateMode ? "自定义镜像" : hideArtifactTab && canReuse ? "更换镜像" : "直接部署镜像"}
              </TabsTrigger>
            </TabsList>

            {hasTemplateMode && (
              <TabsContent value="template" className="space-y-3">
                <div className="flex flex-wrap items-center gap-2 rounded-lg border bg-surface-subtle/50 px-3.5 py-2.5 text-xs">
                  <span className="text-muted-foreground">模板</span>
                  <span className="font-medium text-foreground">{templateName}</span>
                  {app.templateId && app.templateId !== templateName && (
                    <Badge variant="secondary" className="font-mono">
                      {app.templateId}
                    </Badge>
                  )}
                </div>
                {templateNeedsVersion && (
                  <div className="space-y-1.5">
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center">
                        <Label htmlFor="deploy-template-version">模板版本</Label>
                        <span aria-hidden="true" className="ml-0.5 text-destructive">
                          *
                        </span>
                      </div>
                      {templateVersions.length > 0 && (
                        <button
                          type="button"
                          className="text-link text-xs"
                          onClick={() => {
                            if (manualTemplateVersion && !templateVersions.includes(templateVersion)) {
                              setTemplateVersion(recommendedVersion);
                            }
                            setManualTemplateVersion((prev) => !prev);
                            setRequest(undefined);
                            setPreflight(undefined);
                            setFieldErrors((prev) => ({ ...prev, templateVersion: undefined }));
                          }}
                        >
                          {manualTemplateVersion ? "从推荐版本选择" : "手动输入版本标签"}
                        </button>
                      )}
                    </div>
                    {!manualTemplateVersion && templateVersions.length > 0 ? (
                      <Select
                        value={templateVersion}
                        onValueChange={(nextValue) => {
                          setTemplateVersion(nextValue);
                          setRequest(undefined);
                          setPreflight(undefined);
                          setFieldErrors((prev) => ({ ...prev, templateVersion: undefined }));
                        }}
                      >
                        <SelectTrigger
                          id="deploy-template-version"
                          aria-label="模板版本"
                          aria-invalid={Boolean(fieldErrors.templateVersion)}
                          aria-describedby={fieldErrors.templateVersion ? "deploy-template-version-error" : undefined}
                        >
                          <SelectValue placeholder="请选择模板版本…" />
                        </SelectTrigger>
                        <SelectContent>
                          {templateVersion && !templateVersions.includes(templateVersion) && (
                            <SelectItem value={templateVersion}>{templateVersion}</SelectItem>
                          )}
                          {templateVersions.map((item) => (
                            <SelectItem key={item} value={item}>
                              {item === templateDefaultVersion ? `${item}（默认）` : item}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    ) : (
                      <Input
                        id="deploy-template-version"
                        aria-required="true"
                        aria-invalid={Boolean(fieldErrors.templateVersion)}
                        aria-describedby={fieldErrors.templateVersion ? "deploy-template-version-error" : undefined}
                        value={templateVersion}
                        placeholder={templateDefaultVersion ? `例如：${templateDefaultVersion}` : "输入镜像版本标签"}
                        className={`font-mono text-xs ${fieldErrors.templateVersion ? "border-destructive focus-visible:ring-destructive" : ""}`}
                        onChange={(event) => {
                          const next = event.target.value;
                          setTemplateVersion(next);
                          setRequest(undefined);
                          setPreflight(undefined);
                          if (touched.templateVersion || fieldErrors.templateVersion) {
                            setFieldErrors((prev) => ({ ...prev, templateVersion: validateTemplateVersion(next) }));
                          }
                        }}
                        onBlur={() => {
                          setTouched((prev) => ({ ...prev, templateVersion: true }));
                          setFieldErrors((prev) => ({
                            ...prev,
                            templateVersion: validateTemplateVersion(templateVersion),
                          }));
                        }}
                      />
                    )}
                    {fieldErrors.templateVersion && (
                      <p id="deploy-template-version-error" role="alert" className="text-xs text-destructive">
                        {fieldErrors.templateVersion}
                      </p>
                    )}
                  </div>
                )}
                <div className="space-y-1 rounded-lg border bg-surface-subtle/50 p-3.5 text-xs">
                  <p className="text-muted-foreground">目标镜像</p>
                  <code className="block break-all font-mono text-foreground">{renderedTemplateImage || "—"}</code>
                </div>
              </TabsContent>
            )}

            {canReuse && reusableArtifact && (
              <TabsContent value="reuse" className="space-y-3">
                <div className="space-y-2 rounded-lg border bg-surface-subtle/50 p-3.5 text-xs">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <span className="text-muted-foreground">当前运行镜像</span>
                    <div className="flex flex-wrap items-center gap-1.5">
                      {reusableArtifact.imageRef ? (
                        <>
                          <Badge variant="secondary">直接镜像</Badge>
                          <CopyableValue value={reusableArtifact.imageRef} label="当前镜像引用" truncate={false} />
                        </>
                      ) : (
                        <>
                          <Badge variant="secondary">构建产物</Badge>
                          <CopyableValue
                            value={reusableArtifact.tag || reusableArtifact.id}
                            display={reusableArtifact.tag || `构建 #${shortValue(reusableArtifact.id, 10, 4)}`}
                            label={reusableArtifact.tag ? "镜像版本" : "构建 ID"}
                          />
                          {reusableArtifact.gitBranch && (
                            <Badge variant="outline" className="max-w-full truncate font-normal">
                              {reusableArtifact.gitBranch}
                            </Badge>
                          )}
                          {reusableArtifact.gitCommitSha && (
                            <span className="font-mono text-xs tabular-nums text-muted-foreground">
                              {shortCommit(reusableArtifact.gitCommitSha)}
                            </span>
                          )}
                        </>
                      )}
                    </div>
                  </div>
                  {reusableArtifact.digest && (
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <span className="text-muted-foreground">镜像摘要</span>
                      <CopyableValue value={reusableArtifact.digest} label="镜像摘要" head={14} tail={6} />
                    </div>
                  )}
                  <div className="flex flex-wrap items-center justify-between gap-2 tabular-nums">
                    <span className="text-muted-foreground">运行配置版本</span>
                    <span className="font-medium">
                      {servingConfigRev > 0n
                        ? `v${servingConfigRev.toString()} → v${config?.revision?.toString() ?? "0"}`
                        : `v${config?.revision?.toString() ?? "0"}`}
                    </span>
                  </div>
                </div>
                {effectiveBaseRev > 0n && effectiveChanges && (
                  <div className="space-y-2">
                    <h4 className="text-xs font-semibold text-muted-foreground">
                      待应用配置变更（v{effectiveBaseRev.toString()} → v{config?.revision?.toString() ?? "0"}）
                    </h4>
                    <RuntimeChanges changes={effectiveChanges} />
                  </div>
                )}
              </TabsContent>
            )}

            {!hideArtifactTab && (
              <TabsContent value="artifact" className="space-y-2">
                <div className="flex items-center">
                  <Label htmlFor="deploy-artifact">镜像版本（已验证构建产物）</Label>
                  <span className="ml-0.5 text-destructive" aria-hidden="true">
                    *
                  </span>
                </div>

                {selectableBuilds.length > 0 || initialArtifactId ? (
                  <>
                    <Select
                      value={artifactId}
                      onValueChange={(nextValue) => {
                        setArtifactId(nextValue);
                        setRequest(undefined);
                        setPreflight(undefined);
                      }}
                    >
                      <SelectTrigger id="deploy-artifact">
                        <SelectValue placeholder="请选择已验证构建产物…" />
                      </SelectTrigger>
                      <SelectContent>
                        {initialArtifactId && !selectableBuilds.some((b) => b.artifact?.id === initialArtifactId) && (
                          <SelectItem value={initialArtifactId}>
                            构建 #{initialArtifactId}（已指定构建产物）
                          </SelectItem>
                        )}
                        {selectableBuilds.map((b) => {
                          const gitRef = formatGitRef(b.gitBranch, b.gitCommitSha);
                          const digestShort = shortValue(b.artifact!.digest, 12, 6);
                          const parts = [
                            `构建 #${b.id}`,
                            gitRef,
                            formatRelativeTime(b.createdAt),
                            digestShort,
                          ].filter(Boolean);
                          return (
                            <SelectItem key={b.artifact!.id} value={b.artifact!.id}>
                              {parts.join(" · ")}
                            </SelectItem>
                          );
                        })}
                      </SelectContent>
                    </Select>
                    <p className="text-xs text-muted-foreground">
                      仅展示本应用构建并通过平台校验的镜像版本；配置、变量、文件与卷将在本次发布中一并生效。如需部署更早的构建，请从对应构建详情页点击「使用此产物部署」。
                    </p>
                  </>
                ) : builds.isLoading ? (
                  <p className="flex items-center gap-2 rounded-lg border bg-surface-subtle/40 px-3.5 py-2.5 text-xs text-muted-foreground">
                    <LoaderCircle className="size-3.5 animate-spin" aria-hidden="true" />
                    正在加载已验证构建产物…
                  </p>
                ) : (
                  <Notice tone="info">
                    当前应用暂无通过校验的构建产物。请先
                    <Link
                      className="text-link mx-1 font-medium"
                      to={
                        can(app, "build:write")
                          ? "/w/$workspaceSlug/apps/$applicationSlug/builds/new"
                          : "/w/$workspaceSlug/apps/$applicationSlug/builds"
                      }
                      params={{ workspaceSlug, applicationSlug: app.name }}
                      onClick={() => onOpenChange(false)}
                    >
                      前往构建源码 →
                    </Link>
                    ，或切换到上方的「直接部署镜像」页签。
                  </Notice>
                )}
              </TabsContent>
            )}

            <TabsContent value="image" className="space-y-3">
              <div className="space-y-1.5">
                <div className="flex items-center">
                  <Label htmlFor="deploy-image-ref">镜像引用</Label>
                  <span aria-hidden="true" className="ml-0.5 text-destructive">
                    *
                  </span>
                </div>
                <Input
                  id="deploy-image-ref"
                  aria-required="true"
                  aria-invalid={Boolean(fieldErrors.imageRef)}
                  value={imageRef}
                  placeholder="例如：nginx:alpine 或 ghcr.io/org/app:v1.2.3"
                  className={`font-mono text-xs ${fieldErrors.imageRef ? "border-destructive focus-visible:ring-destructive" : ""}`}
                  onChange={(event) => {
                    const next = event.target.value;
                    setImageRef(next);
                    setRequest(undefined);
                    setPreflight(undefined);
                    if (touched.imageRef || fieldErrors.imageRef) {
                      setFieldErrors((prev) => ({ ...prev, imageRef: validateImageRef(next) }));
                    }
                  }}
                  onBlur={() => {
                    setTouched((prev) => ({ ...prev, imageRef: true }));
                    setFieldErrors((prev) => ({ ...prev, imageRef: validateImageRef(imageRef) }));
                  }}
                />
                {fieldErrors.imageRef ? (
                  <p role="alert" className="text-xs text-destructive">
                    {fieldErrors.imageRef}
                  </p>
                ) : (
                  <p className="text-xs text-muted-foreground">
                    直接部署外部 OCI/Docker 镜像，无需本平台构建；本次发布按已确认运行配置启动该镜像。
                  </p>
                )}
              </div>
              <div className="space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <Label htmlFor="deploy-registry-id">
                    {!manualRegistryMode && availableRegistries.length > 0 ? "私有镜像仓库（可选）" : "私有镜像仓库 ID（可选）"}
                  </Label>
                  {availableRegistries.length > 0 && (
                    <button
                      type="button"
                      className="text-link text-xs"
                      onClick={() => {
                        setManualRegistryMode((prev) => !prev);
                        setRequest(undefined);
                        setPreflight(undefined);
                      }}
                    >
                      {manualRegistryMode ? "从已配置仓库选择" : "手动输入仓库 ID"}
                    </button>
                  )}
                </div>
                {!manualRegistryMode && availableRegistries.length > 0 ? (
                  <Select
                    value={registryId || PUBLIC_REGISTRY_VALUE}
                    onValueChange={(nextValue) => {
                      setRegistryId(nextValue === PUBLIC_REGISTRY_VALUE ? "" : nextValue);
                      setRequest(undefined);
                      setPreflight(undefined);
                    }}
                  >
                    <SelectTrigger id="deploy-registry-id">
                      <SelectValue placeholder="公共镜像（不使用私有仓库）" />
                    </SelectTrigger>
                    <SelectContent>
                      <SelectItem value={PUBLIC_REGISTRY_VALUE}>公共镜像（不使用私有仓库）</SelectItem>
                      {availableRegistries.map((reg) => (
                        <SelectItem key={reg.id} value={reg.id}>
                          {reg.name} ({reg.url})
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                ) : (
                  <Input
                    id="deploy-registry-id"
                    value={registryId}
                    placeholder="留空使用公共镜像"
                    className="font-mono text-xs"
                    onChange={(event) => {
                      setRegistryId(event.target.value);
                      setRequest(undefined);
                      setPreflight(undefined);
                    }}
                  />
                )}
                <p className="text-xs text-muted-foreground">公共镜像留空即可；私有镜像请选择或填写已配置仓库。</p>
              </div>
            </TabsContent>
          </Tabs>

          <div className="flex items-center gap-2">
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={
                checking ||
                (sourceMode === "reuse"
                  ? !canReuse
                  : sourceMode === "template"
                    ? !renderedTemplateImage || Boolean(validateTemplateVersion(templateVersion))
                    : sourceMode === "artifact"
                      ? !artifactId.trim()
                      : !imageRef.trim())
              }
              onClick={() => void runPreflight()}
            >
              {checking ? (
                <>
                  <LoaderCircle className="animate-spin" />
                  正在执行发布预检…
                </>
              ) : request ? (
                "重新预检"
              ) : (
                "检查部署更改"
              )}
            </Button>
          </div>

          {error && <Notice tone="error">{error}</Notice>}

          {request && preflight && (
            <div className="space-y-4 rounded-lg border bg-surface-subtle/40 p-4">
              <DeploymentPreflight preview={preflight} />
              {!isReuseMode &&
                (comparison ? (
                  <div className="space-y-2">
                    <h4 className="text-xs font-semibold text-muted-foreground">
                      运行配置变更（v{comparison.revision.toString()} → v{request.runtimeConfigRevision?.toString()}）
                    </h4>
                    <RuntimeChanges changes={comparison.changes} />
                  </div>
                ) : (
                  <p className="text-xs text-muted-foreground">首次部署，无历史生效配置可对比。</p>
                ))}
            </div>
          )}
        </div>

        <DialogFooter>
          <Button variant="outline" disabled={submitting} onClick={() => onOpenChange(false)}>
            取消
          </Button>
          <Button disabled={!request || submitting} onClick={() => void submitDeploy()}>
            {submitting ? (
              <>
                <LoaderCircle className="animate-spin" />
                正在提交部署…
              </>
            ) : isReuseMode ? (
              "应用配置并重新部署"
            ) : (
              "确认部署此版本"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function PreDeployHookSection({
  operationId,
  hookState,
  hookJobName,
  hookJobUid,
  errorCode,
}: {
  operationId: string;
  hookState: string;
  hookJobName: string;
  hookJobUid: string;
  errorCode: string;
}) {
  const app = useApplication();
  const canReadLogs = can(app, "logs:read");
  const hasJobIdentity = Boolean(hookJobUid || hookJobName);
  const isHookRunning = hookState === "ARMED" || hookState === "RUNNING";
  const isHookTerminal = hookState === "SUCCEEDED" || hookState === "FAILED";
  const logsQuery = useRPC(
    DeploymentService.method.getDeploymentHookLogs,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      operationId,
      tailLines: 200,
    },
    {
      enabled: canReadLogs && hasJobIdentity,
      refetchInterval: isHookRunning ? 4000 : false,
    },
  );
  const prevHookStateRef = useRef(hookState);
  useEffect(() => {
    const prev = prevHookStateRef.current;
    prevHookStateRef.current = hookState;
    const wasNonTerminal = prev === "ARMED" || prev === "RUNNING" || prev === "";
    if (canReadLogs && hasJobIdentity && wasNonTerminal && isHookTerminal) {
      // Force one final read when the hook transitions to a terminal state so
      // trailing output emitted right before exit is never missed.
      void logsQuery.refetch();
    }
  }, [canReadLogs, hasJobIdentity, hookState, isHookTerminal, logsQuery.refetch]);
  const logText = useMemo(() => {
    const raw = logsQuery.data?.content;
    if (!raw || raw.length === 0) return "";
    return new TextDecoder("utf-8", { fatal: false }).decode(raw);
  }, [logsQuery.data?.content]);

  const hookError = errorCode.startsWith("PRE_DEPLOY_HOOK_") ? errorCode : "";

  return (
    <section className="section space-y-4" aria-label="Pre-deploy Hook">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <h3 className="section-title">Pre-deploy Hook</h3>
            <StatusFromMeta meta={hookStateMeta(hookState || (hookError ? "FAILED" : ""))} />
          </div>
          <p className="text-xs text-muted-foreground">
            发布前一次性钩子任务执行状态与按需读取的容器日志。
          </p>
        </div>
        {canReadLogs && hasJobIdentity && (
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={logsQuery.isFetching}
            onClick={() => void logsQuery.refetch()}
          >
            <RefreshCw className={`size-3.5 ${logsQuery.isFetching ? "motion-safe:animate-spin" : ""}`} aria-hidden="true" />
            刷新日志
          </Button>
        )}
      </div>

      {hookError && (
        <Notice tone="error">
          {hookErrorLabel(hookError)}
          <span className="ml-2 font-mono text-xs opacity-80">({hookError})</span>
        </Notice>
      )}

      <dl className="metadata border-t pt-4">
        <div>
          <dt>Hook Job 名称</dt>
          <dd>
            {hookJobName ? (
              <CopyableValue value={hookJobName} label="Hook Job 名称" head={18} tail={6} />
            ) : (
              "—"
            )}
          </dd>
        </div>
        <div>
          <dt>Hook Job UID</dt>
          <dd>
            {hookJobUid ? (
              <CopyableValue value={hookJobUid} label="Hook Job UID" head={14} tail={6} />
            ) : (
              "—"
            )}
          </dd>
        </div>
      </dl>

      <div className="space-y-2 border-t pt-4">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <span className="text-xs font-medium text-muted-foreground">Hook 执行日志</span>
          <div className="flex flex-wrap items-center gap-2">
            {logsQuery.data?.podName && (
              <CopyableValue value={logsQuery.data.podName} label="Hook Pod" head={16} tail={4} />
            )}
            {logsQuery.data?.truncated && <Badge variant="warning">仅展示末尾片段</Badge>}
          </div>
        </div>
        {!canReadLogs ? (
          <p className="text-xs text-muted-foreground">当前账户没有日志读取权限（logs:read），无法查看 Hook 日志。</p>
        ) : !hasJobIdentity ? (
          <p className="rounded-md border bg-surface-subtle/50 p-3 text-xs text-muted-foreground">
            暂无可读的 Hook Job 标识与日志。
          </p>
        ) : logsQuery.isPending ? (
          <p className="rounded-md border bg-surface-subtle/50 p-3 text-xs text-muted-foreground">正在读取 Hook 日志…</p>
        ) : logsQuery.error ? (
          <Notice tone="error">读取 Hook 日志失败：{errorMessage(logsQuery.error)}</Notice>
        ) : !logsQuery.data?.available ? (
          <p className="rounded-md border bg-surface-subtle/50 p-3 text-xs text-muted-foreground">
            {logsQuery.data?.unavailableReason || "Hook Job 或对应 Pod 暂无可用日志。"}
          </p>
        ) : logText ? (
          <pre
            aria-label="Pre-deploy Hook 日志内容"
            className="max-h-96 overflow-auto whitespace-pre-wrap break-words rounded-md border bg-surface-subtle/60 p-3 font-mono text-xs leading-relaxed"
          >
            {logText}
          </pre>
        ) : (
          <p className="rounded-md border bg-surface-subtle/50 p-3 text-xs text-muted-foreground">Hook Pod 暂未输出日志内容。</p>
        )}
      </div>
    </section>
  );
}

export function DeploymentDetailPage() {
  const app = useApplication();
  const { activeEnvironment, environments } = useApplicationEnvironment();
  const { activeDeploymentName, deployments } = useApplicationDeployment();
  const { workspaceSlug, operationId } = useParams({ strict: false }) as { workspaceSlug: string; operationId: string };
  const [pollingDetail, setPollingDetail] = useState(false);
  const query = useRPC(
    DeploymentService.method.getDeployment,
    { workspaceId: app.workspaceId, applicationId: app.id, operationId },
    { enabled: can(app, "deployment:read"), refetchInterval: pollingDetail ? 4000 : false },
  );
  const detailOpState = query.data?.deployment?.operation?.state;
  useEffect(() => {
    setPollingDetail(isOpActive(detailOpState));
  }, [detailOpState]);
  const [rollbackOpen, setRollbackOpen] = useState(false);
  const [promoteOpen, setPromoteOpen] = useState(false);
  const deployment = query.data?.deployment;

  if (!can(app, "deployment:read")) return <Notice>没有读取此发布的权限。</Notice>;

  return (
    <div className="stack">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <Link
          to="/w/$workspaceSlug/apps/$applicationSlug/deployments/releases"
          params={{ workspaceSlug, applicationSlug: app.name }}
          search={contextSearchParams(activeEnvironment, activeDeploymentName) as never}
          className="inline-flex items-center gap-1.5 text-sm text-muted-foreground transition-colors hover:text-foreground"
        >
          <ArrowLeft className="size-4" />
          返回发布记录
        </Link>
        {deployment?.release && can(app, "deployment:write") && (
          <div className="flex flex-wrap items-center gap-2">
            {(environments.length > 1 || deployments.length > 1) && (
              <Button variant="outline" size="sm" onClick={() => setPromoteOpen(true)}>
                <ArrowUpRight className="size-3.5" aria-hidden="true" />
                晋级
              </Button>
            )}
            <Button variant="outline" size="sm" onClick={() => setRollbackOpen(true)}>
              <RotateCcw className="size-3.5" />
              回滚到此版本
            </Button>
          </div>
        )}
      </div>

      <QueryState query={query} empty={!deployment}>
        {deployment && (
          <div className="stack">
            <section className="section space-y-5">
              <div className="flex flex-wrap items-start justify-between gap-3">
                <div className="space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <h2 className="text-lg font-semibold">
                      {deploymentActionLabel(deployment.operation?.action)}
                    </h2>
                    <StatusFromMeta meta={deploymentStateMeta(deployment.operation?.state)} />
                    {deployment.release?.source === "PROMOTE" && <Badge variant="secondary">晋级</Badge>}
                  </div>
                  <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                    <CopyableValue value={operationId} label="操作 ID" head={14} tail={6} />
                    <span>·</span>
                    <RelativeTime value={deployment.operation?.createdAt} prefix="创建于 " />
                  </div>
                </div>
              </div>

              <dl className="metadata border-t pt-4">
                <div>
                  <dt>Release / 代次</dt>
                  <dd className="flex flex-wrap items-center gap-2">
                    {deployment.release?.id ? (
                      <CopyableValue value={deployment.release.id} label="Release ID" head={12} tail={6} />
                    ) : (
                      "—"
                    )}
                    <span className="text-xs text-muted-foreground">
                      代次 #{deployment.operation?.generation?.toString() ?? "0"}
                    </span>
                  </dd>
                </div>
                <div>
                  <dt>运行配置 / 平台策略</dt>
                  <dd className="tabular-nums">
                    v{deployment.release?.runtimeConfigRevision?.toString() ?? "—"} / v
                    {deployment.release?.placement?.policyRevision?.toString() ?? "—"}
                  </dd>
                </div>
                {(deployment.release?.replicas ?? 0) > 1 && (
                  <div>
                    <dt>副本数</dt>
                    <dd className="tabular-nums">副本 ×{deployment.release?.replicas}</dd>
                  </div>
                )}
                <div>
                  <dt>运行集群 / 目标架构</dt>
                  <dd>
                    <code className="inline-code">{deployment.release?.placement?.clusterId || "—"}</code> ·{" "}
                    {deployment.release?.artifact?.platform || "—"}
                  </dd>
                </div>
                <div>
                  <dt>操作错误码</dt>
                  <dd>{deployment.operation?.errorCode || "无错误"}</dd>
                </div>
                <div className="sm:col-span-2">
                  <dt>镜像来源</dt>
                  <dd className="flex flex-wrap items-center gap-2">
                    {deployment.release?.artifact?.imageRef ? (
                      <>
                        <Badge variant="secondary">直接镜像</Badge>
                        <CopyableValue value={deployment.release.artifact.imageRef} label="镜像引用" truncate={false} />
                      </>
                    ) : deployment.release?.artifact ? (
                      <>
                        {deployment.release.artifact.tag && (
                          <CopyableValue
                            value={deployment.release.artifact.tag}
                            label="镜像版本"
                            truncate={false}
                          />
                        )}
                        {deployment.release.artifact.gitBranch && (
                          <Badge variant="outline" className="font-normal">
                            {deployment.release.artifact.gitBranch}
                          </Badge>
                        )}
                        {deployment.release.artifact.gitCommitSha && (
                          <CopyableValue
                            value={deployment.release.artifact.gitCommitSha}
                            display={shortCommit(deployment.release.artifact.gitCommitSha)}
                            label="Git 提交"
                          />
                        )}
                        <CopyableValue
                          value={`${deployment.release.artifact.repository}@${deployment.release.artifact.digest}`}
                          label="镜像 Digest"
                          truncate={false}
                        />
                      </>
                    ) : (
                      "—"
                    )}
                  </dd>
                </div>
                <div className="sm:col-span-2">
                  <dt>绑定域名</dt>
                  <dd>{deployment.release?.domains.length ? deployment.release.domains.join("、") : "尚无域名"}</dd>
                </div>
              </dl>
            </section>

            {Boolean(
              deployment.operation?.hookState ||
                deployment.operation?.hookJobUid ||
                deployment.operation?.hookJobName ||
                deployment.operation?.errorCode?.startsWith("PRE_DEPLOY_HOOK_"),
            ) && (
              <PreDeployHookSection
                operationId={operationId}
                hookState={deployment.operation?.hookState ?? ""}
                hookJobName={deployment.operation?.hookJobName ?? ""}
                hookJobUid={deployment.operation?.hookJobUid ?? ""}
                errorCode={deployment.operation?.errorCode ?? ""}
              />
            )}

            {promoteOpen && deployment.release && (
              <PromoteDialog release={deployment.release} onClose={() => setPromoteOpen(false)} />
            )}

            {rollbackOpen && deployment.release && (
              <RollbackModal
                releaseId={deployment.release.id}
                targetRevision={deployment.release.runtimeConfigRevision}
                onClose={() => setRollbackOpen(false)}
              />
            )}
          </div>
        )}
      </QueryState>
    </div>
  );
}

function PromoteDialog({ release, onClose }: { release: Release; onClose: () => void }) {
  const app = useApplication();
  const { activeEnvironment, environments, activeEnvironmentId, activeEnvironmentSlug, setEnvironmentSlug } =
    useApplicationEnvironment();
  const { activeDeploymentName, setDeploymentName } = useApplicationDeployment();
  const client = useQueryClient();
  // Default to the first other environment when multiple environments exist;
  // fall back to the active environment for single-environment cross-slot promotion.
  const [targetEnvironmentId, setTargetEnvironmentId] = useState(
    () => environments.find((env) => env.environmentId !== activeEnvironmentId)?.environmentId ?? activeEnvironmentId,
  );
  const [targetDeploymentName, setTargetDeploymentName] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const idempotency = useRef({ fingerprint: "", key: "" });

  useEffect(() => {
    if (!environments.some((env) => env.environmentId === targetEnvironmentId)) {
      setTargetEnvironmentId(activeEnvironmentId || environments[0]?.environmentId || "");
    }
  }, [environments, targetEnvironmentId, activeEnvironmentId]);

  const targetEnv = environments.find((env) => env.environmentId === targetEnvironmentId);
  const targetDeploymentsQuery = useRPC(
    ApplicationService.method.listApplicationDeployments,
    { workspaceId: app.workspaceId, applicationId: app.id, environmentId: targetEnvironmentId },
    { enabled: Boolean(targetEnvironmentId) },
  );
  const targetDeployments = targetDeploymentsQuery.data?.deployments ?? [];
  // Cannot promote a slot onto itself: filter out the exact (environment, deployment) pair.
  const promotableTargets = useMemo(
    () =>
      targetDeployments.filter(
        (deployment) => !(deployment.environmentId === activeEnvironmentId && deployment.slug === activeDeploymentName),
      ),
    [targetDeployments, activeEnvironmentId, activeDeploymentName],
  );

  // Re-pick the default target slot only when the environment or slot list changes,
  // so a manual selection survives background refetches.
  const autoSelectKey = `${targetEnvironmentId}:${promotableTargets.map((deployment) => deployment.slug).join(",")}`;
  const autoSelectedRef = useRef("");
  useEffect(() => {
    if (autoSelectedRef.current === autoSelectKey) return;
    autoSelectedRef.current = autoSelectKey;
    const sameEnv = targetEnvironmentId === activeEnvironmentId;
    const preferred = sameEnv
      ? (promotableTargets[0]?.slug ?? "")
      : (promotableTargets.find((deployment) => deployment.slug === activeDeploymentName)?.slug ?? promotableTargets[0]?.slug ?? "");
    setTargetDeploymentName(preferred);
  }, [autoSelectKey, targetEnvironmentId, activeEnvironmentId, activeDeploymentName, promotableTargets]);

  const targetStatusQuery = useRPC(
    DeploymentService.method.getRuntimeStatus,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: targetEnvironmentId,
      deploymentName: targetDeploymentName,
    },
    { enabled: Boolean(targetEnvironmentId) && Boolean(targetDeploymentName) && can(app, "runtime:read") },
  );

  const imageSummary = release.artifact?.digest || release.artifact?.imageRef || "—";

  async function confirmPromote() {
    if (!targetEnvironmentId || submitting) return;
    setSubmitting(true);
    setError("");
    try {
      const fingerprint = `${activeEnvironmentId}:${activeDeploymentName}:${targetEnvironmentId}:${targetDeploymentName}:${release.id}`;
      if (idempotency.current.fingerprint !== fingerprint) {
        idempotency.current = { fingerprint, key: crypto.randomUUID() };
      }
      const targetStatus = targetStatusQuery.data?.status;
      await platform.deployments.promoteDeployment({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        sourceEnvironmentId: activeEnvironmentId,
        targetEnvironmentId,
        sourceReleaseId: release.id,
        sourceDeploymentName: activeDeploymentName,
        targetDeploymentName,
        ...(targetStatus
          ? {
              expected: {
                generation: targetStatus.generation,
                servingReleaseId: targetStatus.servingReleaseId,
                configRevision: 0n,
              },
            }
          : {}),
        idempotencyKey: idempotency.current.key,
      });
      await invalidateMethods(client, ["ListDeployments", "GetRuntimeStatus", "ListApplicationEnvironments", "ListApplicationDeployments"]);
      const targetLabel = targetEnv?.environmentName ?? targetEnvironmentId;
      const targetSlot = targetDeploymentName || "default";
      toast.success(
        targetEnvironmentId === activeEnvironmentId
          ? `已将发布版本晋级至本环境的部署实例「${targetSlot}」`
          : `已将发布版本晋级至「${targetLabel}」的部署实例「${targetSlot}」`,
      );
      if (targetEnv?.environmentSlug && targetEnvironmentId !== activeEnvironmentId) {
        setEnvironmentSlug(targetEnv.environmentSlug);
      }
      setDeploymentName(targetSlot);
      onClose();
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !submitting && onClose()}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] max-w-xl overflow-y-auto">
        <DialogHeader>
          <DialogTitle>晋级发布版本到其他环境</DialogTitle>
          <DialogDescription>
            从当前环境将已验证的发布版本晋级到目标环境，零重构建复用不可变镜像。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <dl className="space-y-2 rounded-lg border bg-surface-subtle/50 p-3.5 text-xs">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <dt className="text-muted-foreground">源环境</dt>
              <dd className="font-mono font-medium">
                {activeEnvironment
                  ? `${activeEnvironment.environmentName} (${activeEnvironment.environmentSlug})`
                  : activeEnvironmentSlug}
              </dd>
            </div>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <dt className="text-muted-foreground">源发布版本</dt>
              <dd className="font-mono">{shortValue(release.id, 12, 6)}</dd>
            </div>
            {release.artifact?.tag && (
              <div className="flex flex-wrap items-center justify-between gap-2">
                <dt className="text-muted-foreground">镜像版本</dt>
                <dd className="min-w-0 break-all font-mono">{release.artifact.tag}</dd>
              </div>
            )}
            {(release.artifact?.gitBranch || release.artifact?.gitCommitSha) && (
              <div className="flex flex-wrap items-center justify-between gap-2">
                <dt className="text-muted-foreground">Git 分支 / 提交</dt>
                <dd className="flex flex-wrap items-center gap-1.5">
                  {release.artifact.gitBranch && (
                    <Badge variant="outline" className="font-normal">
                      {release.artifact.gitBranch}
                    </Badge>
                  )}
                  {release.artifact.gitCommitSha && (
                    <span className="font-mono tabular-nums">{shortCommit(release.artifact.gitCommitSha)}</span>
                  )}
                </dd>
              </div>
            )}
            <div className="flex flex-wrap items-center justify-between gap-2">
              <dt className="text-muted-foreground">不可变镜像摘要</dt>
              <dd className="min-w-0 break-all font-mono">{imageSummary}</dd>
            </div>
          </dl>

          <div className="grid gap-3 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="promote-target-env">目标环境</Label>
              <Select
                value={targetEnvironmentId}
                disabled={submitting || environments.length === 0}
                onValueChange={setTargetEnvironmentId}
              >
                <SelectTrigger id="promote-target-env" aria-label="目标环境">
                  <SelectValue placeholder="请选择目标环境" />
                </SelectTrigger>
                <SelectContent>
                  {environments.map((env) => (
                    <SelectItem key={env.environmentId} value={env.environmentId}>
                      {env.environmentName} ({env.environmentSlug})
                      {env.environmentId === activeEnvironmentId ? " · 当前" : env.clusterName ? ` · ${env.clusterName}` : ""}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="promote-target-deployment">目标部署</Label>
              <Select
                value={targetDeploymentName}
                disabled={submitting || promotableTargets.length === 0}
                onValueChange={setTargetDeploymentName}
              >
                <SelectTrigger id="promote-target-deployment" aria-label="目标部署">
                  <SelectValue placeholder="请选择目标部署" />
                </SelectTrigger>
                <SelectContent>
                  {promotableTargets.map((deployment) => (
                    <SelectItem key={deployment.id} value={deployment.slug}>
                      {deployment.name} ({deployment.slug})
                      {deployment.clusterName ? ` · ${deployment.clusterName}` : ""}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          </div>

          <Notice tone="info">
            零重构建：直接复用当前已校验的不可变镜像摘要，使用目标环境的运行配置与域名独立发布。
          </Notice>

          {targetEnv && !targetEnv.latestConfigConfirmed && (
            <Notice tone="warning">
              目标环境「{targetEnv.environmentName}」尚未确认运行配置；如尚未完成配置，晋级可能被控制面拒绝。
            </Notice>
          )}

          {error && <Notice tone="error">{error}</Notice>}
        </div>

        <DialogFooter>
          <Button type="button" variant="outline" disabled={submitting} onClick={onClose}>
            取消
          </Button>
          <Button
            type="button"
            disabled={!targetEnvironmentId || (targetEnvironmentId === activeEnvironmentId && !targetDeploymentName) || submitting}
            onClick={() => void confirmPromote()}
          >
            {submitting ? (
              <>
                <LoaderCircle className="animate-spin" />
                正在提交晋级…
              </>
            ) : (
              "确认晋级"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function RollbackModal({
  releaseId,
  targetRevision,
  onClose,
}: {
  releaseId: string;
  targetRevision: bigint;
  onClose: () => void;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const client = useQueryClient();
  const [loading, setLoading] = useState(true);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const [data, setData] = useState<{
    expected: Omit<ExpectedRuntime, "$typeName">;
    policyRevision: bigint;
    key: string;
    baseRevision: bigint;
    preflight: PreviewDeploymentResponse;
    changes?: RuntimeConfigChange[];
  }>();

  useEffect(() => {
    let active = true;
    setLoading(true);
    setError("");
    void (async () => {
      try {
        const [status, config, policy] = await Promise.all([
          platform.deployments.getRuntimeStatus({
            workspaceId: app.workspaceId,
            applicationId: app.id,
            environmentId: activeEnvironmentId,
            deploymentName: activeDeploymentName,
          }),
          platform.runtime.getRuntimeConfig({
            workspaceId: app.workspaceId,
            applicationId: app.id,
            environmentId: activeEnvironmentId,
            deploymentName: activeDeploymentName,
          }),
          platform.inventory.resolveExecution({
            workspaceId: app.workspaceId,
            applicationId: app.id,
            environmentId: activeEnvironmentId,
            deploymentName: activeDeploymentName,
            expectedPolicyRevision: 0n,
            runtime: true,
          }),
        ]);
        if (!status.status || !config.config || !policy.summary) {
          throw new Error("没有返回完整运行状态、配置或平台策略。");
        }
        const baseRevision = status.status.servingConfigRevision;
        const expected = {
          generation: status.status.generation,
          servingReleaseId: status.status.servingReleaseId,
          configRevision: config.config.revision,
        };
        const [preflight, comparison] = await Promise.all([
          platform.deployments.previewDeployment({
            workspaceId: app.workspaceId,
            applicationId: app.id,
            environmentId: activeEnvironmentId,
            deploymentName: activeDeploymentName,
            targetReleaseId: releaseId,
            expectedPolicyRevision: policy.summary.policyRevision,
            expected,
          }),
          baseRevision > 0n
            ? platform.runtime.compareRuntimeConfigs({
                workspaceId: app.workspaceId,
                applicationId: app.id,
                environmentId: activeEnvironmentId,
                deploymentName: activeDeploymentName,
                baseRevision,
                targetRevision,
              })
            : undefined,
        ]);
        if (active) {
          setData({
            expected,
            policyRevision: policy.summary.policyRevision,
            key: crypto.randomUUID(),
            baseRevision,
            preflight,
            changes: comparison?.changes,
          });
        }
      } catch (reason) {
        if (active) setError(errorMessage(reason));
      } finally {
        if (active) setLoading(false);
      }
    })();
    return () => {
      active = false;
    };
  }, [app.workspaceId, app.id, activeEnvironmentId, activeDeploymentName, releaseId, targetRevision]);

  async function confirmRollback() {
    if (!data || submitting) return;
    setSubmitting(true);
    setError("");
    try {
      await platform.deployments.rollbackDeployment({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: activeDeploymentName,
        targetReleaseId: releaseId,
        expectedPolicyRevision: data.policyRevision,
        expected: data.expected,
        idempotencyKey: data.key,
      });
      await invalidateMethods(client, [
        "GetRuntimeStatus",
        "ListDeployments",
        "GetApplication",
        "ListApplicationEnvironments",
        "ListApplicationDeployments",
        "ListRuntimePods",
      ]);
      toast.success("回滚操作已受理，正在恢复目标版本");
      onClose();
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !submitting && onClose()}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] max-w-xl overflow-y-auto">
        <DialogHeader>
          <DialogTitle>回滚到 Release {shortValue(releaseId, 12, 6)}</DialogTitle>
          <DialogDescription>
            恢复该历史版本的镜像与运行配置（v{targetRevision.toString()}），保留最新配置草稿；不会回退外部数据库或持久卷数据。
          </DialogDescription>
        </DialogHeader>
        {loading ? (
          <div className="flex items-center gap-2 py-4 text-sm text-muted-foreground">
            <LoaderCircle className="size-4 animate-spin" />
            正在核对当前状态并计算配置差异…
          </div>
        ) : data ? (
          <div className="space-y-4">
            <DeploymentPreflight preview={data.preflight} />
            {data.changes && (
              <div className="space-y-2">
                <h4 className="text-xs font-semibold text-muted-foreground">
                  运行配置差异（当前生效 v{data.baseRevision.toString()} → 目标 v{targetRevision.toString()}）
                </h4>
                <RuntimeChanges changes={data.changes} />
              </div>
            )}
          </div>
        ) : null}
        {error && <Notice tone="error">{error}</Notice>}
        <DialogFooter>
          <Button variant="outline" disabled={submitting} onClick={onClose}>
            取消
          </Button>
          <Button variant="destructive" disabled={loading || !data || submitting} onClick={() => void confirmRollback()}>
            {submitting ? (
              <>
                <LoaderCircle className="animate-spin" />
                正在提交回滚…
              </>
            ) : (
              "确认回滚"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function DeploymentPreflight({ preview }: { preview: PreviewDeploymentResponse }) {
  return (
    <section aria-label="发布预检" className="space-y-3">
      <dl className="metadata">
        {preview.imageRef && (
          <div className="sm:col-span-2">
            <dt>镜像引用</dt>
            <dd className="flex flex-wrap items-center gap-2">
              <Badge variant="secondary">直接镜像</Badge>
              <CopyableValue value={preview.imageRef} label="镜像引用" truncate={false} />
            </dd>
          </div>
        )}
        {preview.artifactTag && (
          <div className="sm:col-span-2">
            <dt>镜像版本</dt>
            <dd>
              <CopyableValue value={preview.artifactTag} label="镜像版本" truncate={false} />
            </dd>
          </div>
        )}
        {(preview.gitBranch || preview.gitCommitSha) && (
          <div className="sm:col-span-2">
            <dt>Git 分支 / 提交</dt>
            <dd className="flex flex-wrap items-center gap-2">
              {preview.gitBranch && <Badge variant="outline" className="font-normal">{preview.gitBranch}</Badge>}
              {preview.gitCommitSha && (
                <CopyableValue
                  value={preview.gitCommitSha}
                  display={shortCommit(preview.gitCommitSha)}
                  label="Git 提交"
                />
              )}
            </dd>
          </div>
        )}
        {preview.artifactDigest && (
          <div>
            <dt>已验证镜像摘要</dt>
            <dd>
              <CopyableValue value={preview.artifactDigest} label="镜像摘要" head={14} tail={6} />
            </dd>
          </div>
        )}
        <div>
          <dt>目标架构</dt>
          <dd>{preview.platform}</dd>
        </div>
        {!!preview.domains.length && (
          <div className="sm:col-span-2">
            <dt>发布域名</dt>
            <dd>{preview.domains.join("、")}</dd>
          </div>
        )}
      </dl>
      {preview.tlsStatus === "PENDING" && (
        <Notice tone="warning">入口证书绑定待处理；域名与 HTTPS 连通性将在发布后检查。</Notice>
      )}
      {preview.tlsStatus === "BOUND" && (
        <Notice tone="info">已登记入口证书绑定；域名与 HTTPS 连通性将在发布后检查。</Notice>
      )}
    </section>
  );
}
