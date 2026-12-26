import { useId, useState, type ReactNode } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { CheckCircle2, ChevronDown, ChevronRight, RefreshCw } from "lucide-react";
import { DeploymentService } from "../gen/platform/v1/deployment_pb";
import { InventoryService, type Cluster } from "../gen/platform/v1/inventory_pb";
import { ApplicationService, type Workspace } from "../gen/platform/v1/resources_pb";
import { RuntimeConfigService } from "../gen/platform/v1/runtime_config_pb";
import { Button } from "../components/ui/button";
import { Label } from "../components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { StatusBadge } from "../components/status-badge";
import { errorMessage } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import type { StatusTone } from "../lib/status";

const refreshMethods = [
  "ListEnvironments",
  "GetCluster",
  "GetRegistry",
  "ListWorkspaces",
  "ListApplications",
  "GetRuntimeStatus",
  "GetRuntimeConfig",
];
type Check = { state: "通过" | "待处理" | "检查失败" | "检查中"; detail: string };
type QueryCheck = { isPending: boolean; error: unknown };

function checkQuery(queries: QueryCheck[], next: () => Check): Check {
  const failure = queries.find((query) => query.error);
  if (failure) return { state: "检查失败", detail: errorMessage(failure.error) };
  if (queries.some((query) => query.isPending)) return { state: "检查中", detail: "正在读取平台状态…" };
  return next();
}

function checkTone(state: Check["state"]): StatusTone {
  if (state === "通过") return "success";
  if (state === "检查失败") return "danger";
  if (state === "检查中") return "info";
  return "warning";
}

function clusterProblem(cluster: Cluster | undefined, build: boolean) {
  if (!cluster) return "没有找到默认环境指定的执行集群。";
  if (cluster.status !== "ACTIVE") return `「${cluster.name}」未启用或正在排空。`;
  const age = Date.now() - Date.parse(cluster.lastSeen);
  if (!Number.isFinite(age) || age > 90_000 || age < -30_000) return `「${cluster.name}」的 worker 心跳缺失或已过期。`;
  if (cluster.os !== "linux" || (cluster.arch !== "amd64" && cluster.arch !== "arm64") || !cluster.clusterUid) {
    return `「${cluster.name}」尚未通过 Linux(amd64/arm64) 集群身份检查。`;
  }
  if (build ? !cluster.buildReady : !cluster.runtimeReady || !cluster.metricsReady) {
    return cluster.readinessReason || `「${cluster.name}」尚未通过${build ? "构建" : "运行与监控"}资格检查。`;
  }
  return "";
}

function Step({ index, title, check, children }: { index: number; title: string; check: Check; children?: ReactNode }) {
  return (
    <li className="flex flex-wrap items-start justify-between gap-3 py-3.5 first:pt-2 last:pb-0">
      <div className="min-w-0 flex-1 space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="flex size-5 shrink-0 items-center justify-center rounded-full border bg-surface-subtle text-[11px] font-medium tabular-nums text-muted-foreground">
            {index}
          </span>
          <h3 className="text-sm font-medium">{title}</h3>
          <StatusBadge label={check.state} tone={checkTone(check.state)} pulse={check.state === "检查中"} />
        </div>
        <p className="pl-7 break-words text-xs leading-relaxed text-muted-foreground">{check.detail}</p>
        {children && <div className="pl-7 pt-1">{children}</div>}
      </div>
    </li>
  );
}

// Compact collapsible readiness check banner placed on the system status page.
export function PlatformSetup({
  workspaces,
  workspaceQuery,
  onCreateWorkspace,
}: {
  workspaces: Workspace[];
  workspaceQuery: QueryCheck;
  onCreateWorkspace?: () => void;
}) {
  const [open, setOpen] = useState(false);
  const controls = useId();
  return (
    <section className="rounded-lg border bg-card shadow-[0_1px_2px_rgba(0,0,0,0.025)]">
      <div className="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5 sm:px-5">
        <div className="flex min-w-0 items-center gap-3">
          <span className="flex size-8 shrink-0 items-center justify-center rounded-md border bg-surface-subtle text-muted-foreground">
            <CheckCircle2 className="size-4" aria-hidden="true" />
          </span>
          <div className="min-w-0">
            <p className="text-sm font-semibold">实例接入与就绪检查</p>
            <p className="text-xs text-muted-foreground">
              核对执行集群、输出仓库、根域名入口与应用实际运行状态。
            </p>
          </div>
        </div>
        <Button
          size="sm"
          variant="outline"
          aria-expanded={open}
          aria-controls={controls}
          onClick={() => setOpen(!open)}
        >
          {open ? <ChevronDown className="size-4" /> : <ChevronRight className="size-4" />}
          {open ? "收起检查" : "接入检查"}
        </Button>
      </div>
      <div id={controls} hidden={!open} className="border-t px-4 py-4 sm:px-5">
        {open && (
          <SetupChecks
            workspaces={workspaces}
            workspaceQuery={workspaceQuery}
            onCreateWorkspace={onCreateWorkspace}
          />
        )}
      </div>
    </section>
  );
}

function SetupChecks({
  workspaces,
  workspaceQuery,
  onCreateWorkspace,
}: {
  workspaces: Workspace[];
  workspaceQuery: QueryCheck;
  onCreateWorkspace?: () => void;
}) {
  const client = useQueryClient();
  const [refreshing, setRefreshing] = useState(false);
  const [workspaceID, setWorkspaceID] = useState("");
  const workspace = workspaces.find((item) => item.id === workspaceID) ?? workspaces[0];
  const selectedWorkspaceID = workspace?.id ?? "";
  const envQuery = useRPC(InventoryService.method.listEnvironments, {});
  const defaultEnv = envQuery.data?.environments.find((e) => e.isDefault) ?? envQuery.data?.environments[0];
  const buildClusterId = defaultEnv?.buildClusterId || defaultEnv?.defaultClusterId || "";
  const runtimeClusterId = defaultEnv?.defaultClusterId || "";
  const registryId = defaultEnv?.registryId || "";
  const baseDomain = defaultEnv?.baseDomain || "";
  const buildCluster = useRPC(InventoryService.method.getCluster, { clusterId: buildClusterId }, { enabled: buildClusterId !== "" });
  const runtimeCluster = useRPC(InventoryService.method.getCluster, { clusterId: runtimeClusterId }, { enabled: runtimeClusterId !== "" });
  const registry = useRPC(InventoryService.method.getRegistry, { registryId }, { enabled: registryId !== "" });
  const apps = useRPC(ApplicationService.method.listApplications, { workspaceId: selectedWorkspaceID, limit: 24 }, { enabled: workspace !== undefined });
  const [applicationID, setApplicationID] = useState("");
  const app = apps.data?.applications.find((item) => item.id === applicationID) ?? apps.data?.applications[0];
  const runtime = useRPC(DeploymentService.method.getRuntimeStatus, { workspaceId: selectedWorkspaceID, applicationId: app?.id ?? "" }, { enabled: app !== undefined });
  const status = runtime.data?.status;
  const servingRevision = status?.servingConfigRevision ?? 0n;
  const running =
    !!status?.servingReleaseId &&
    status.observedState === "RUNNING" &&
    status.observedGeneration === status.servingGeneration;
  const servingConfig = useRPC(
    RuntimeConfigService.method.getRuntimeConfig,
    { workspaceId: selectedWorkspaceID, applicationId: app?.id ?? "", revision: servingRevision },
    { enabled: running && servingRevision > 0n },
  );

  const clusterCheck = checkQuery([envQuery, ...(buildClusterId && runtimeClusterId ? [buildCluster, runtimeCluster] : [])], () => {
    if (!buildClusterId || !runtimeClusterId) {
      return { state: "待处理", detail: "在部署环境中选择构建和运行集群。请先登记并启动 worker。" };
    }
    const problem = clusterProblem(buildCluster.data?.cluster, true) || clusterProblem(runtimeCluster.data?.cluster, false);
    return problem ? { state: "待处理", detail: problem } : { state: "通过", detail: "默认环境中的构建和运行集群均已有在线资格。" };
  });
  const registryCheck = checkQuery([envQuery, ...(registryId ? [registry] : [])], () => {
    if (!registryId) return { state: "待处理", detail: "请添加输出仓库并在默认部署环境中选用。" };
    return registry.data?.registry?.status === "ACTIVE" && registry.data.registry.verifiedAt
      ? { state: "通过", detail: `「${registry.data.registry.name}」当前配置已验证。` }
      : { state: "待处理", detail: "输出仓库尚未验证，请先验证连接。" };
  });
  const ingressCheck = checkQuery(
    [
      envQuery,
      ...(runtimeClusterId ? [runtimeCluster] : []),
      ...(app ? [runtime] : []),
      ...(running && servingRevision > 0n ? [servingConfig] : []),
    ],
    () => {
      if (!baseDomain) return { state: "待处理", detail: "请设置应用根域名并配置 DNS 与 HTTPS 入口。" };
      if (!runtimeCluster.data?.cluster?.ingressReady || clusterProblem(runtimeCluster.data.cluster, false)) {
        return { state: "待处理", detail: `${baseDomain} 已配置，运行集群尚未通过入口资格检查。` };
      }
      return running && servingConfig.data?.config?.type === "HTTP"
        ? { state: "通过", detail: `「${app?.name}」的当前发布已通过入口探测。` }
        : { state: "待处理", detail: `${baseDomain} 已配置，等待 HTTP 应用的实际入口探测。` };
    },
  );
  const workspaceCheck = checkQuery([workspaceQuery], () => {
    if (!workspace) return { state: "待处理", detail: "请先创建工作空间。" };
    return { state: "通过", detail: `「${workspace.name}」已创建，可继续抽查其应用与运行状态。` };
  });
  const appCheck = checkQuery([workspaceQuery, ...(workspace ? [apps] : []), ...(app ? [runtime] : [])], () => {
    if (!app) return { state: "待处理", detail: "请在选定工作空间创建应用。" };
    return running
      ? { state: "通过", detail: `「${app.name}」的当前发布正在运行。` }
      : { state: "待处理", detail: `「${app.name}」当前没有可验证的运行版本，请查看部署状态。` };
  });

  const checks = [clusterCheck, registryCheck, ingressCheck, workspaceCheck, appCheck];
  const passed = checks.filter((c) => c.state === "通过").length;

  return (
    <div className="space-y-4" aria-label="实例接入与就绪检查">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-3">
          <span className="text-xs font-medium tabular-nums text-foreground">
            准备进度：{passed} / {checks.length} 项通过
          </span>
          <div className="h-1.5 w-32 overflow-hidden rounded-full bg-surface-subtle">
            <div
              className="h-full rounded-full bg-success transition-all"
              style={{ width: `${(passed / checks.length) * 100}%` }}
            />
          </div>
        </div>
        <Button
          variant="outline"
          size="sm"
          disabled={refreshing}
          onClick={async () => {
            setRefreshing(true);
            try {
              await invalidateMethods(client, refreshMethods);
            } finally {
              setRefreshing(false);
            }
          }}
        >
          <RefreshCw className={refreshing ? "animate-spin" : ""} />
          {refreshing ? "正在检查…" : "重新检查"}
        </Button>
      </div>

      <ol className="divide-y">
        <Step index={1} title="执行集群" check={clusterCheck}>
          <div className="flex flex-wrap gap-3 text-xs">
            <Link className="text-link" to="/platform/clusters">
              管理集群
            </Link>
            <Link className="text-link" to="/platform/environments">
              配置部署环境
            </Link>
          </div>
        </Step>
        <Step index={2} title="输出仓库" check={registryCheck}>
          <Link className="text-link text-xs" to="/platform/registries">
            管理仓库与验证连接
          </Link>
        </Step>
        <Step index={3} title="运行入口" check={ingressCheck}>
          <Link className="text-link text-xs" to="/platform/environments">
            配置应用根域名
          </Link>
        </Step>
        <Step index={4} title="工作空间" check={workspaceCheck}>
          {workspace ? (
            <div className="flex flex-wrap items-center gap-2.5 text-xs">
              <Label htmlFor="setup-workspace" className="text-xs text-muted-foreground">
                抽查空间
              </Label>
              <Select
                value={selectedWorkspaceID}
                onValueChange={(nextValue) => {
                  setWorkspaceID(nextValue);
                  setApplicationID("");
                }}
              >
                <SelectTrigger id="setup-workspace" className="h-8 w-auto min-w-[9rem] max-w-52 text-xs">
                  <SelectValue placeholder="选择工作空间" />
                </SelectTrigger>
                <SelectContent>
                  {workspaces.map((item) => (
                    <SelectItem value={item.id} key={item.id}>
                      {item.name}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
          ) : (
            !workspaceQuery.isPending && (
              onCreateWorkspace ? (
                <Button variant="outline" size="sm" onClick={onCreateWorkspace}>
                  开始创建工作空间
                </Button>
              ) : (
                <Button variant="outline" size="sm" asChild>
                  <Link to="/platform/workspaces">前往创建工作空间</Link>
                </Button>
              )
            )
          )}
        </Step>
        <Step index={5} title="应用" check={appCheck}>
          {workspace &&
            (app ? (
              <div className="flex flex-wrap items-center gap-2.5 text-xs">
                <Label htmlFor="setup-app" className="text-xs text-muted-foreground">
                  抽查应用
                </Label>
                <Select value={app.id} onValueChange={setApplicationID}>
                  <SelectTrigger id="setup-app" className="h-8 w-auto min-w-[9rem] max-w-52 text-xs">
                    <SelectValue placeholder="选择应用" />
                  </SelectTrigger>
                  <SelectContent>
                    {apps.data?.applications.map((item) => (
                      <SelectItem value={item.id} key={item.id}>
                        {item.name}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                <Link
                  className="text-link"
                  to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                  params={{ workspaceSlug: workspace.slug, applicationSlug: app.name }}
                >
                  前往运行观测
                </Link>
                <Link className="text-link" to="/w/$workspaceSlug/apps" params={{ workspaceSlug: workspace.slug }}>
                  全部应用
                </Link>
              </div>
            ) : (
              <Link
                className="text-link text-xs"
                to="/w/$workspaceSlug/apps"
                params={{ workspaceSlug: workspace.slug }}
              >
                前往创建应用
              </Link>
            ))}
        </Step>
      </ol>
    </div>
  );
}
