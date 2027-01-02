import type { MessageInitShape } from "@bufbuild/protobuf";
import { Code, ConnectError, createClient } from "@connectrpc/connect";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Link, useBlocker, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import {
  ArrowLeft,
  Check,
  Copy,
  FileArchive,
  GitBranch,
  Hammer,
  KeyRound,
  LoaderCircle,
  Pause,
  Play,
  Plus,
  RefreshCw,
  Rocket,
  Search,
  Settings2,
  Trash2,
  UploadCloud,
  Webhook,
  XCircle,
} from "lucide-react";
import { toast } from "sonner";
import { z } from "zod";
import { BuildService, BuildInputSchema, type BuildPreview, type BuildLogChunk } from "../gen/platform/v1/build_pb";
import { BuildSecretService, type BuildSecret } from "../gen/platform/v1/build_secret_pb";
import { GitSourceService, type GitSource } from "../gen/platform/v1/gitsource_pb";
import { RuntimeConfigService } from "../gen/platform/v1/runtime_config_pb";
import { DeploymentService } from "../gen/platform/v1/deployment_pb";
import { InventoryService } from "../gen/platform/v1/inventory_pb";
import { SourceService } from "../gen/platform/v1/source_pb";
import { invalidateMethods, useRPC, useUser } from "../lib/queries";
import { can, errorMessage, platform } from "../lib/platform";
import { formatBytes, formatRelativeTime, shortCommit, shortValue } from "../lib/format";
import { artifactStateMeta, buildQueueReasonLabel, buildStateMeta, buildStopReasonLabel, secretStatusMeta } from "../lib/status";
import { useApplication, useApplicationEnvironment, useCursor } from "./workspaces";
import { Button } from "../components/ui/button";
import { Badge } from "../components/ui/badge";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Switch } from "../components/ui/switch";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../components/ui/tabs";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { ConfirmAction, DataForm, DataTable, Empty, Notice, Pager, QueryState, required } from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { KVEditor, type KVItem } from "../components/kv-editor";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusFromMeta } from "../components/status-badge";

export const buildState = (state: string) => buildStateMeta(state).label;
const terminal = new Set(["SUCCEEDED", "FAILED", "CANCELED", "TIMED_OUT", "LOST"]);
export const buildStage = (stage: string) =>
  ({
    PREPARING_SOURCE: "准备源码",
    PLANNING: "识别源码",
    BUILDING: "构建镜像",
    PUSHING: "推送镜像",
    VERIFYING_ARTIFACT: "校验产物",
  })[stage] ?? stage;

const pipelineStages = ["PREPARING_SOURCE", "PLANNING", "BUILDING", "PUSHING", "VERIFYING_ARTIFACT"] as const;
// Dockerfile builds skip the Railpack-only PLANNING stage.
const dockerfilePipelineStages = ["PREPARING_SOURCE", "BUILDING", "PUSHING", "VERIFYING_ARTIFACT"] as const;

export const buildMethodOf = (config?: { method: string; dockerfile: string }) =>
  config?.method || (config?.dockerfile ? "DOCKERFILE" : "");
export const buildMethodName = (method: string) => ({ DOCKERFILE: "Dockerfile", RAILPACK: "Railpack" })[method] ?? "自动选择";
export const buildMethodNote = (method: string) =>
  ({
    DOCKERFILE: "使用源码中的 Dockerfile，由 BuildKit 构建",
    RAILPACK: "源码未含 Dockerfile，由 Railpack 识别后交给 BuildKit 构建",
  })[method] ?? "";
export const buildErrorText = (code: string) =>
  ({
    BUILD_EXEC_FAILED: "镜像构建或推送失败（BUILD_EXEC_FAILED）：请查看下方构建日志定位具体报错步骤",
    BUILDKIT_DISCONNECTED:
      "BuildKit 构建服务连接中断（BUILDKIT_DISCONNECTED）：构建守护进程可能因内存不足（OOMKilled）或重启而中止，请查看下方构建日志并检查构建节点资源与 BuildKit 状态",
    ARTIFACT_METADATA_MISSING: "构建产物摘要缺失（ARTIFACT_METADATA_MISSING）：构建已结束但未生成可信镜像摘要，请查看构建日志后重试",
    ARTIFACT_VERIFICATION_FAILED:
      "镜像产物校验失败（ARTIFACT_VERIFICATION_FAILED）：推送后的镜像仓库、摘要或目标架构与预期不符，请检查仓库配置后重试",
    SOURCE_EXPIRED: "源码快照已过期（SOURCE_EXPIRED）：请重新上传源码后再创建构建",
    EXECUTION_FAILED: "构建执行异常中止（EXECUTION_FAILED）：请查看下方构建日志后重试",
    RAILPACK_PLAN_FAILED:
      "Railpack 无法识别源码（RAILPACK_PLAN_FAILED）：请查看构建日志中的原因，补充必要文件或在源码中加入 Dockerfile",
    RAILPACK_PLAN_TRANSIENT: "Railpack 识别时遇到暂时性网络故障（RAILPACK_PLAN_TRANSIENT）：可稍后重试",
    RAILPACK_UNAVAILABLE: "构建节点未配置 Railpack（RAILPACK_UNAVAILABLE）：请在源码中加入 Dockerfile，或联系全局管理员",
  })[code] ?? code;

export function buildSubNav(
  app: ReturnType<typeof useApplication>,
  workspaceSlug: string,
  active: "records" | "source" | "settings" | "new" | "detail",
) {
  const params = { workspaceSlug, applicationSlug: app.name };
  return (
    <div className="flex flex-wrap items-center justify-between gap-3">
      <nav className="segmented-nav" aria-label="构建导航">
        <Link
          to="/w/$workspaceSlug/apps/$applicationSlug/builds"
          params={params}
          activeOptions={{ exact: true }}
          aria-current={active === "records" || active === "detail" || active === "new" ? "page" : undefined}
        >
          <Hammer className="size-3.5" aria-hidden="true" />
          构建记录
        </Link>
        {(can(app, "source:read") || can(app, "source:upload")) && (
          <Link
            to="/w/$workspaceSlug/apps/$applicationSlug/builds/source"
            params={params}
            aria-current={active === "source" ? "page" : undefined}
          >
            <FileArchive className="size-3.5" aria-hidden="true" />
            源码快照
          </Link>
        )}
        {can(app, "config:read") && (
          <Link
            to="/w/$workspaceSlug/apps/$applicationSlug/builds/settings"
            params={params}
            aria-current={active === "settings" ? "page" : undefined}
          >
            <Settings2 className="size-3.5" aria-hidden="true" />
            构建设置
          </Link>
        )}
      </nav>
    </div>
  );
}

function isNonSourceApp(app: ReturnType<typeof useApplication>): boolean {
  return app.deployMode === "IMAGE" || app.deployMode === "TEMPLATE";
}

function NonSourceBuildNotice({
  app,
  workspaceSlug,
}: {
  app: ReturnType<typeof useApplication>;
  workspaceSlug: string;
}) {
  const modeLabel = app.deployMode === "IMAGE" ? "镜像直部署" : "模板部署";
  return (
    <Empty
      icon={<Hammer className="size-5" />}
      title={`当前${modeLabel}应用不使用源码构建`}
      description={
        app.deployMode === "IMAGE"
          ? "镜像直部署应用直接拉取指定 OCI 镜像上线，无需上传源码或执行构建。"
          : "模板部署应用使用平台内置镜像模板交付，无需上传源码或执行构建。"
      }
    >
      <Button size="sm" asChild>
        <Link
          to="/w/$workspaceSlug/apps/$applicationSlug"
          params={{ workspaceSlug, applicationSlug: app.name }}
        >
          返回应用概览
        </Link>
      </Button>
    </Empty>
  );
}

function buildIdDisplay(id: string): string | undefined {
  if (!id) return undefined;
  return /^\d+$/.test(id) ? `构建 #${id}` : undefined;
}

function snapshotIdDisplay(id: string): string | undefined {
  if (!id) return undefined;
  return /^\d+$/.test(id) ? `快照 #${id}` : undefined;
}

// Confirmation modal when leaving a dirty build/git settings form.
function UnsavedChangesDialog({
  navigation,
}: {
  navigation: ReturnType<typeof useBlocker>;
}) {
  if (navigation.status !== "blocked") return null;
  return (
    <Dialog open onOpenChange={(open) => !open && navigation.reset?.()}>
      <DialogContent className="w-[calc(100%-2rem)] sm:max-w-md">
        <DialogHeader>
          <DialogTitle>存在未保存的更改</DialogTitle>
          <DialogDescription>当前表单修改尚未保存，离开后这些更改将会丢失。</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={() => navigation.reset?.()}>
            继续编辑
          </Button>
          <Button type="button" variant="destructive" onClick={() => navigation.proceed?.()}>
            放弃改动并离开
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function BuildsPage() {
  const app = useApplication();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const { cursor, onPage } = useCursor();
  const blocked = isNonSourceApp(app);
  const [poll, setPoll] = useState(false);
  const query = useRPC(
    BuildService.method.listBuilds,
    { workspaceId: app.workspaceId, applicationId: app.id, limit: 24, cursor },
    { enabled: !blocked && can(app, "build:read"), refetchInterval: poll ? 5000 : false },
  );
  useEffect(() => {
    const list = query.data?.builds ?? [];
    setPoll(list.some((item) => !terminal.has(item.state)));
  }, [query.data?.builds]);
  if (blocked) return <NonSourceBuildNotice app={app} workspaceSlug={workspaceSlug} />;
  if (!can(app, "build:read")) return <Notice>没有读取构建记录的权限。</Notice>;

  return (
    <div className="stack">
      {buildSubNav(app, workspaceSlug, "records")}
      <div>
        <h2 className="text-lg font-semibold">构建记录</h2>
        <p className="mt-0.5 text-sm text-muted-foreground">
          当前应用的镜像构建历史与校验结果；构建成功不代表自动上线。
        </p>
      </div>
      <QueryState query={query} fallback={<TableSkeleton rows={4} cols={5} />}>
        {query.data?.builds.length ? (
          <>
            <DataTable
              label="应用构建记录"
              rows={query.data.builds}
              columns={[
                {
                  id: "id",
                  title: "构建",
                  cell: (build) => (
                    <Link
                      className="text-link font-mono text-xs font-medium"
                      to="/w/$workspaceSlug/apps/$applicationSlug/builds/$buildId"
                      params={{ workspaceSlug, applicationSlug: app.name, buildId: build.id }}
                    >
                      {buildIdDisplay(build.id) ?? shortValue(build.id, 14, 6)}
                    </Link>
                  ),
                },
                {
                  id: "state",
                  title: "构建状态",
                  cell: (build) => (
                    <div className="space-y-1">
                      <StatusFromMeta meta={buildStateMeta(build.state)} />
                      <p className="text-[11px] text-muted-foreground">
                        {buildStage(build.stage) || buildQueueReasonLabel(build.queueReason) || "等待阶段更新"}
                      </p>
                    </div>
                  ),
                },
                {
                  id: "source",
                  title: "构建方式 / 来源",
                  cell: (build) => (
                    <div className="space-y-1 text-xs">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <Badge variant="outline">{buildMethodName(buildMethodOf(build.config))}</Badge>
                        {build.sourceType === "GIT" && (
                          <Badge variant="secondary" className="gap-1">
                            <GitBranch className="size-3" aria-hidden="true" />
                            GIT
                          </Badge>
                        )}
                        <span className="tabular-nums text-muted-foreground">配置 v{build.configRevision.toString()}</span>
                      </div>
                      {build.sourceType === "GIT" ? (
                        <div className="flex flex-wrap items-center gap-1.5">
                          {build.gitBranch && <Badge variant="outline" className="font-normal">{build.gitBranch}</Badge>}
                          {build.gitCommitSha && (
                            <span className="font-mono tabular-nums text-muted-foreground">{shortCommit(build.gitCommitSha)}</span>
                          )}
                        </div>
                      ) : (
                        <div className="space-y-1">
                          <CopyableValue
                            value={build.sourceSnapshotId}
                            display={snapshotIdDisplay(build.sourceSnapshotId)}
                            label="快照 ID"
                            head={10}
                            tail={4}
                          />
                          {(build.gitBranch || build.gitCommitSha) && (
                            <div className="flex flex-wrap items-center gap-1.5">
                              {build.gitBranch && <Badge variant="outline" className="font-normal">{build.gitBranch}</Badge>}
                              {build.gitCommitSha && (
                                <span className="font-mono tabular-nums text-muted-foreground">{shortCommit(build.gitCommitSha)}</span>
                              )}
                            </div>
                          )}
                        </div>
                      )}
                    </div>
                  ),
                },
                {
                  id: "deploy",
                  title: "构建后行为",
                  cell: (build) => (
                    <span className="text-xs text-muted-foreground">
                      {build.autoDeploy
                        ? `成功后尝试部署配置 v${build.runtimeConfigRevision?.toString() ?? "—"}`
                        : "仅构建镜像"}
                    </span>
                  ),
                },
                {
                  id: "time",
                  title: "创建时间",
                  cell: (build) => <RelativeTime value={build.createdAt} clampFuture className="text-xs text-muted-foreground" />,
                },
              ]}
            />
            <Pager cursor={cursor} nextCursor={query.data.nextCursor} onPage={onPage} />
          </>
        ) : (
          <Empty
            icon={<Hammer className="size-5" />}
            title="尚无构建记录"
            description="先上传源码快照并确认构建配置，再预览执行资源并创建镜像构建。"
          >
            <div className="flex flex-wrap justify-center gap-2">
              {can(app, "source:upload") && (
                <Button variant="outline" size="sm" asChild>
                  <Link
                    to="/w/$workspaceSlug/apps/$applicationSlug/builds/source"
                    params={{ workspaceSlug, applicationSlug: app.name }}
                  >
                    <UploadCloud className="size-3.5" />
                    上传源码快照
                  </Link>
                </Button>
              )}
              {can(app, "build:write") && (
                <Button size="sm" asChild>
                  <Link
                    to="/w/$workspaceSlug/apps/$applicationSlug/builds/new"
                    params={{ workspaceSlug, applicationSlug: app.name }}
                  >
                    <Plus />
                    创建构建
                  </Link>
                </Button>
              )}
            </div>
          </Empty>
        )}
      </QueryState>
    </div>
  );
}

// 双栏所见即所得「创建构建」页：左侧选快照与覆盖项，右侧粘性预览卡并直接一步确认创建。
export function NewBuildPage() {
  const currentUser = useUser();
  const app = useApplication();
  const { activeEnvironment, activeEnvironmentId } = useApplicationEnvironment();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const navigate = useNavigate();
  const client = useQueryClient();
  const search = useSearch({ strict: false }) as { snapshotId?: string; retryOf?: string };

  const blocked = isNonSourceApp(app);
  const config = useRPC(
    BuildService.method.getBuildConfig,
    { workspaceId: app.workspaceId, applicationId: app.id },
    { enabled: !blocked && can(app, "build:write") && can(app, "config:read") },
  );
  const runtime = useRPC(
    RuntimeConfigService.method.getRuntimeConfig,
    { workspaceId: app.workspaceId, applicationId: app.id },
    { enabled: !blocked && can(app, "config:read") },
  );
  const policy = useRPC(
    InventoryService.method.resolveExecution,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      expectedPolicyRevision: 0n,
      runtime: false,
    },
    { enabled: !blocked && can(app, "build:write") },
  );
  const resolvedEnvId = activeEnvironmentId || policy.data?.summary?.environmentId || "";
  const environmentsQuery = useRPC(
    InventoryService.method.listEnvironments,
    {},
    { enabled: !blocked && can(app, "build:write") },
  );
  const targetEnv = useMemo(() => {
    const envs = environmentsQuery.data?.environments ?? [];
    if (resolvedEnvId) return envs.find((item) => item.id === resolvedEnvId);
    if (activeEnvironment?.environmentSlug) return envs.find((item) => item.slug === activeEnvironment.environmentSlug);
    return undefined;
  }, [environmentsQuery.data?.environments, resolvedEnvId, activeEnvironment?.environmentSlug]);
  const targetRegistryId = targetEnv?.registryId ?? "";
  const registryQuery = useRPC(
    InventoryService.method.getRegistry,
    { registryId: targetRegistryId },
    { enabled: !blocked && currentUser.instanceAdmin && Boolean(targetRegistryId) },
  );
  const targetRegistry = registryQuery.data?.registry;
  const snapshots = useRPC(
    SourceService.method.listSourceSnapshots,
    { workspaceId: app.workspaceId, applicationId: app.id, limit: 24, readyOnly: true },
    { enabled: !blocked && can(app, "source:read") },
  );

  const readySnapshots = snapshots.data?.snapshots ?? [];
  const [manualSnapshot, setManualSnapshot] = useState(false);
  const [snapshotId, setSnapshotId] = useState(search.snapshotId ?? "");
  const [dockerfile, setDockerfile] = useState("");
  const [contextDir, setContextDir] = useState("");
  const [target, setTarget] = useState("");
  const [disableCache, setDisableCache] = useState(false);
  const [autoDeploy, setAutoDeploy] = useState(can(app, "deployment:write"));
  const autoDeployTouched = useRef(false);
  const [previewing, setPreviewing] = useState(false);
  const [creating, setCreating] = useState(false);
  const [preview, setPreview] = useState<BuildPreview>();
  const [input, setInput] = useState<MessageInitShape<typeof BuildInputSchema>>();
  const [error, setError] = useState("");
  const requestKey = useRef({ fingerprint: "", key: "" });

  // Default auto-deploy off when runtime config has not been confirmed yet so first builds do not fail preview.
  useEffect(() => {
    if (autoDeployTouched.current || !runtime.isSuccess) return;
    const confirmed = Boolean(runtime.data?.config?.revision && runtime.data.config.confirmed);
    if (!confirmed) setAutoDeploy(false);
  }, [runtime.isSuccess, runtime.data?.config?.revision, runtime.data?.config?.confirmed]);

  useEffect(() => {
    if (search.snapshotId) {
      setSnapshotId(search.snapshotId);
    } else if (readySnapshots[0]?.id) {
      setSnapshotId((prev) => prev || readySnapshots[0].id);
    }
  }, [search.snapshotId, readySnapshots]);

  function clearPreview() {
    setPreview(undefined);
    setInput(undefined);
    setError("");
  }

  // Auto-preview when selecting a snapshot from the dropdown (debounced); manual ID entry still uses the button.
  const autoPreviewKey = useRef("");
  const runPreviewRef = useRef<(event?: React.FormEvent) => Promise<void>>(async () => {});

  async function runPreview(event?: React.FormEvent) {
    event?.preventDefault();
    if (!snapshotId.trim()) {
      setError("请选择或输入有效的 READY 源码快照 ID。");
      return;
    }
    setPreviewing(true);
    setError("");
    setPreview(undefined);
    try {
      let runtimeRevision = 0n;
      let servingRelease = "";
      let runtimeGeneration: bigint | undefined;
      if (autoDeploy) {
        const [freshRuntime, freshStatus] = await Promise.all([
          platform.runtime.getRuntimeConfig({ workspaceId: app.workspaceId, applicationId: app.id }),
          platform.deployments.getRuntimeStatus({ workspaceId: app.workspaceId, applicationId: app.id }),
        ]);
        if (!freshRuntime.config?.revision || !freshRuntime.config.confirmed || !freshStatus.status) {
          throw new Error("构建后自动发布需要已确认的运行配置，请先在「运行配置」中保存并确认，或取消勾选自动发布。");
        }
        runtimeRevision = freshRuntime.config.revision;
        servingRelease = freshStatus.status.servingReleaseId;
        runtimeGeneration = freshStatus.status.generation;
      }
      const execution = await platform.inventory.resolveExecution({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        expectedPolicyRevision: 0n,
        runtime: false,
      });
      if (!execution.summary?.ready) {
        throw new Error(execution.summary?.reason || "构建资源尚未就绪，请检查平台执行策略与节点状态。");
      }
      const candidate = {
        sourceSnapshotId: snapshotId.trim(),
        configRevision: config.data?.revision ?? 0n,
        expectedPolicyRevision: execution.summary.policyRevision,
        overrides: {
          ...(dockerfile.trim() ? { dockerfile: dockerfile.trim() } : {}),
          ...(contextDir.trim() ? { context: contextDir.trim() } : {}),
          ...(target.trim() ? { target: target.trim() } : {}),
          ...(disableCache ? { disableCache: true } : {}),
        },
        autoDeploy,
        runtimeConfigRevision: runtimeRevision,
        expectedServingRelease: servingRelease,
        expectedRuntimeGeneration: runtimeGeneration,
      };
      const fingerprint = JSON.stringify(candidate, (_, v) => (typeof v === "bigint" ? v.toString() : v));
      if (requestKey.current.fingerprint !== fingerprint) {
        requestKey.current = { fingerprint, key: crypto.randomUUID() };
      }
      const frozen = { ...candidate, idempotencyKey: requestKey.current.key };
      const response = await platform.builds.previewBuild({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        input: frozen,
      });
      if (!response.preview) throw new Error("服务端没有返回构建预览。");
      setInput(frozen);
      setPreview(response.preview);
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setPreviewing(false);
    }
  }

  async function confirmBuild() {
    if (!input || !preview?.execution?.ready || creating) return;
    setCreating(true);
    setError("");
    try {
      const args = { workspaceId: app.workspaceId, applicationId: app.id, input };
      const response = search.retryOf
        ? await platform.builds.retryBuild({ ...args, buildId: search.retryOf })
        : await platform.builds.createBuild(args);
      if (!response.build) throw new Error("未返回构建记录，请刷新记录确认。");
      await invalidateMethods(client, ["ListBuilds"]);
      toast.success("构建任务已受理");
      await navigate({
        to: "/w/$workspaceSlug/apps/$applicationSlug/builds/$buildId",
        params: { workspaceSlug, applicationSlug: app.name, buildId: response.build.id },
      });
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setCreating(false);
    }
  }

  useEffect(() => {
    runPreviewRef.current = runPreview;
  });

  useEffect(() => {
    if (blocked || manualSnapshot || !readySnapshots.length || !snapshotId.trim()) return;
    if (!config.isSuccess || !runtime.isSuccess || !policy.data?.summary?.ready) return;
    const confirmed = Boolean(runtime.data?.config?.revision && runtime.data.config.confirmed);
    if (autoDeploy && !confirmed) return;
    const fingerprint = `${snapshotId.trim()}|${dockerfile.trim()}|${contextDir.trim()}|${target.trim()}|${autoDeploy}|${disableCache}|${activeEnvironmentId}`;
    if (autoPreviewKey.current === fingerprint) return;
    const timer = window.setTimeout(() => {
      autoPreviewKey.current = fingerprint;
      void runPreviewRef.current();
    }, 450);
    return () => window.clearTimeout(timer);
  }, [
    blocked,
    manualSnapshot,
    readySnapshots.length,
    snapshotId,
    dockerfile,
    contextDir,
    target,
    autoDeploy,
    disableCache,
    activeEnvironmentId,
    config.isSuccess,
    runtime.isSuccess,
    runtime.data?.config?.revision,
    runtime.data?.config?.confirmed,
    policy.data?.summary?.ready,
  ]);

  if (blocked) return <NonSourceBuildNotice app={app} workspaceSlug={workspaceSlug} />;
  if (!can(app, "build:write") || !can(app, "source:read")) {
    return <Notice>没有创建构建或读取当前应用源码的权限。</Notice>;
  }

  const params = { workspaceSlug, applicationSlug: app.name };

  return (
    <div className="stack">
      {buildSubNav(app, workspaceSlug, "new")}

      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold">{search.retryOf ? "检查输入并重试构建" : "创建构建"}</h2>
          <p className="mt-0.5 text-sm text-muted-foreground">
            先预览并核对冻结输入，再直接在右侧确认创建；节点、架构与输出仓库由平台策略统一管理。
          </p>
        </div>
        <Link
          to="/w/$workspaceSlug/apps/$applicationSlug/builds"
          params={params}
          className="inline-flex items-center gap-1.5 text-sm text-muted-foreground hover:text-foreground"
        >
          <ArrowLeft className="size-4" />
          返回构建记录
        </Link>
      </div>

      <div className="grid items-start gap-6 lg:grid-cols-12">
        <section className="section space-y-5 lg:col-span-7">
          <form className="space-y-4" onSubmit={(event) => void runPreview(event)}>
            <div className="space-y-1.5">
              <div className="flex items-center justify-between gap-2">
                <div className="flex items-center gap-1">
                  <Label htmlFor="build-snapshot">源码快照</Label>
                  <span aria-hidden="true" className="text-sm leading-none text-destructive">
                    *
                  </span>
                </div>
                <div className="flex items-center gap-3 text-xs">
                  {readySnapshots.length > 0 && (
                    <button
                      type="button"
                      className="text-link"
                      onClick={() => {
                        setManualSnapshot((v) => !v);
                        clearPreview();
                      }}
                    >
                      {manualSnapshot ? "从列表选择" : "手动输入 ID"}
                    </button>
                  )}
                  <Link className="text-link" to="/w/$workspaceSlug/apps/$applicationSlug/builds/source" params={params}>
                    上传新源码
                  </Link>
                </div>
              </div>
              {!manualSnapshot && readySnapshots.length > 0 ? (
                <Select
                  value={snapshotId}
                  onValueChange={(nextValue) => {
                    setSnapshotId(nextValue);
                    clearPreview();
                  }}
                >
                  <SelectTrigger id="build-snapshot" aria-required="true">
                    <SelectValue placeholder="选择有效源码快照…" />
                  </SelectTrigger>
                  <SelectContent>
                    {readySnapshots.map((snap) => (
                      <SelectItem key={snap.id} value={snap.id}>
                        {snapshotIdDisplay(snap.id) ?? shortValue(snap.id, 8, 4)} · {formatRelativeTime(snap.createdAt, { clampFuture: true })} ·{" "}
                        {formatBytes(snap.compressedBytes)} · {snap.dockerfile || "自动识别"}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              ) : (
                <Input
                  id="build-snapshot"
                  aria-required="true"
                  value={snapshotId}
                  placeholder="输入有效的 READY 源码快照 ID"
                  className="font-mono text-xs"
                  onChange={(event) => {
                    setSnapshotId(event.target.value);
                    clearPreview();
                  }}
                />
              )}
              {readySnapshots.length === 0 && (
                <p className="text-xs text-muted-foreground">
                  暂无可用快照，请先前往「源码快照」上传或使用 CLI 上传。
                </p>
              )}
            </div>

            <div className="grid gap-4 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="build-df">Dockerfile 路径（本次覆盖）</Label>
                <Input
                  id="build-df"
                  value={dockerfile}
                  placeholder={config.data?.config?.dockerfile || "自动检测"}
                  className="font-mono text-xs"
                  onChange={(event) => {
                    setDockerfile(event.target.value);
                    clearPreview();
                  }}
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="build-ctx">构建上下文（本次覆盖）</Label>
                <Input
                  id="build-ctx"
                  value={contextDir}
                  placeholder={config.data?.config?.context || "."}
                  className="font-mono text-xs"
                  onChange={(event) => {
                    setContextDir(event.target.value);
                    clearPreview();
                  }}
                />
              </div>
              <div className="space-y-1.5 sm:col-span-2">
                <Label htmlFor="build-target">目标阶段（本次覆盖，仅 Dockerfile 适用）</Label>
                <Input
                  id="build-target"
                  value={target}
                  placeholder={config.data?.config?.target || "默认阶段"}
                  className="font-mono text-xs"
                  onChange={(event) => {
                    setTarget(event.target.value);
                    clearPreview();
                  }}
                />
              </div>
            </div>

            <div className="flex items-center justify-between gap-4 rounded-lg border bg-surface-subtle/60 p-3.5 text-sm">
              <div className="min-w-0">
                <Label htmlFor="build-disable-cache" className="cursor-pointer font-medium">
                  本次停用镜像仓库缓存
                </Label>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  仅停用本次构建的镜像仓库缓存导入与导出。
                </p>
              </div>
              <Switch
                id="build-disable-cache"
                checked={disableCache}
                onCheckedChange={(checked) => {
                  setDisableCache(checked);
                  clearPreview();
                }}
              />
            </div>

            <div className="flex items-center justify-between gap-4 rounded-lg border bg-surface-subtle/60 p-3.5 text-sm">
              <div className="min-w-0">
                <Label htmlFor="build-auto-deploy" className="cursor-pointer font-medium">
                  构建成功后尝试自动部署
                </Label>
                <p className="mt-0.5 text-xs text-muted-foreground">
                  {runtime.data?.config
                    ? `绑定运行配置 v${runtime.data.config.revision.toString()}（${runtime.data.config.confirmed ? "已确认" : "未确认草稿"}）`
                    : "正在读取运行配置…"}
                  {runtime.isSuccess && !(runtime.data?.config?.revision && runtime.data.config.confirmed) && (
                    <>
                      {" "}
                      <Link
                        className="text-link inline-flex items-center gap-0.5"
                        to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                        params={params}
                      >
                        前往运行配置确认 →
                      </Link>
                    </>
                  )}
                </p>
              </div>
              <Switch
                id="build-auto-deploy"
                disabled={!can(app, "deployment:write")}
                checked={autoDeploy}
                onCheckedChange={(checked) => {
                  autoDeployTouched.current = true;
                  setAutoDeploy(checked);
                  clearPreview();
                }}
              />
            </div>

            <div className="flex flex-wrap items-center justify-between gap-3 border-t pt-4">
              <Link className="text-link text-xs" to="/w/$workspaceSlug/apps/$applicationSlug/builds/settings" params={params}>
                修改应用默认构建设置 →
              </Link>
              <Button type="submit" variant={preview ? "outline" : "default"} disabled={previewing || !snapshotId.trim()}>
                {previewing ? (
                  <>
                    <LoaderCircle className="animate-spin" />
                    正在预览…
                  </>
                ) : preview ? (
                  "重新预检"
                ) : (
                  "预览冻结输入"
                )}
              </Button>
            </div>
          </form>
        </section>

        {/* 右侧粘性预览与确认卡 */}
        <aside className="section space-y-4 lg:sticky lg:top-28 lg:col-span-5">
          <h3 className="section-title">执行资源与冻结确认</h3>
          <div className="rounded-lg border bg-surface-subtle/50 px-3.5 py-2.5 text-xs" aria-label="目标镜像仓库">
            <div className="flex items-center justify-between gap-2">
              <span className="text-muted-foreground">目标镜像仓库（只读）</span>
              {activeEnvironment?.environmentName && (
                <Badge variant="outline" className="font-normal">
                  环境：{activeEnvironment.environmentName}
                </Badge>
              )}
            </div>
            <p className="mt-1 break-all font-mono font-medium">
              {targetRegistry
                ? `${targetRegistry.name}${targetRegistry.url ? ` · ${targetRegistry.url}` : ""}`
                : targetRegistryId || "由当前环境平台策略统一解析"}
            </p>
            <p className="mt-0.5 text-[11px] text-muted-foreground">
              镜像仓库由全局管理员按环境统一绑定，单次构建不可覆盖。
            </p>
          </div>
          <QueryState query={policy}>
            {policy.data?.summary && (
              <Notice tone={policy.data.summary.ready ? "info" : "warning"}>
                {[
                  `平台策略 v${policy.data.summary.policyRevision.toString()}`,
                  policy.data.summary.platform,
                  policy.data.summary.ready ? "当前构建资格通过" : policy.data.summary.reason || "尚未就绪",
                ]
                  .filter(Boolean)
                  .join(" · ")}
              </Notice>
            )}
          </QueryState>

          {error && <Notice tone="error">{error}</Notice>}

          {preview && input ? (
            <div className="space-y-4 border-t pt-4">
              <dl className="space-y-2.5 text-xs">
                <div className="space-y-1">
                  <div className="flex justify-between gap-2">
                    <dt className="text-muted-foreground">构建方式</dt>
                    <dd className="font-medium">{buildMethodName(buildMethodOf(preview.config))}</dd>
                  </div>
                  {buildMethodNote(buildMethodOf(preview.config)) && (
                    <p className="text-[11px] text-muted-foreground">
                      {buildMethodNote(buildMethodOf(preview.config))}
                    </p>
                  )}
                </div>
                <div className="flex justify-between gap-2">
                  <dt className="text-muted-foreground">Dockerfile / 上下文 / 阶段</dt>
                  <dd className="font-mono text-right">
                    {preview.config?.dockerfile || "无"} · {preview.config?.context || "."} ·{" "}
                    {buildMethodOf(preview.config) === "RAILPACK" ? "不适用" : preview.config?.target || "默认阶段"}
                  </dd>
                </div>
                <div className="flex justify-between gap-2">
                  <dt className="text-muted-foreground">执行集群 / 架构</dt>
                  <dd className="font-mono">
                    {preview.execution?.clusterName} · {preview.execution?.platform}
                  </dd>
                </div>
                <div>
                  <dt className="text-muted-foreground">镜像输出路径（只读）</dt>
                  <dd className="mt-1">
                    <code className="inline-code block break-all">{preview.execution?.imageRepository}</code>
                  </dd>
                </div>
                <div>
                  <dt className="text-muted-foreground">源码摘要</dt>
                  <dd className="mt-1">
                    <CopyableValue value={preview.sourceSha256} label="源码 SHA-256" head={12} tail={6} />
                  </dd>
                </div>
                <div className="flex justify-between gap-2">
                  <dt className="text-muted-foreground">构建后行为</dt>
                  <dd>
                    {preview.autoDeploy
                      ? `尝试部署配置 v${preview.runtimeConfigRevision?.toString() ?? "—"}`
                      : "仅构建镜像"}
                  </dd>
                </div>
              </dl>
              <Button
                className="w-full"
                disabled={!preview.execution?.ready || creating}
                onClick={() => void confirmBuild()}
              >
                {creating ? (
                  <>
                    <LoaderCircle className="animate-spin" />
                    正在提交构建…
                  </>
                ) : search.retryOf ? (
                  "确认重试构建"
                ) : (
                  "确认创建构建"
                )}
              </Button>
            </div>
          ) : (
            <p className="rounded-md border border-dashed bg-surface-subtle/40 px-4 py-6 text-center text-xs text-muted-foreground">
              填写左侧构建输入后点击「预览冻结输入」，此处将呈现服务端核验后的实际构建方式、节点与镜像路径。
            </p>
          )}
        </aside>
      </div>
    </div>
  );
}

// 构建详情页：修复遗漏子导航 + 5步水平流水线进度条 + 产物直通部署横幅 + 自动流式日志。
export function BuildDetailPage() {
  const app = useApplication();
  const { workspaceSlug, buildId } = useParams({ strict: false }) as { workspaceSlug: string; buildId: string };
  const client = useQueryClient();
  const blocked = isNonSourceApp(app);
  const [poll, setPoll] = useState(false);
  const query = useRPC(
    BuildService.method.getBuild,
    { workspaceId: app.workspaceId, applicationId: app.id, buildId },
    { enabled: !blocked && can(app, "build:read"), refetchInterval: poll ? 4000 : false },
  );
  const build = query.data?.build;
  useEffect(() => {
    setPoll(Boolean(build && !terminal.has(build.state)));
  }, [build]);
  if (blocked) return <NonSourceBuildNotice app={app} workspaceSlug={workspaceSlug} />;
  if (!can(app, "build:read")) return <Notice>没有读取此构建的权限。</Notice>;

  const params = { workspaceSlug, applicationSlug: app.name };
  const isTerminal = build ? terminal.has(build.state) : false;

  return (
    <div className="stack">
      {buildSubNav(app, workspaceSlug, "detail")}

      <div className="flex flex-wrap items-center justify-between gap-3">
        <Link
          to="/w/$workspaceSlug/apps/$applicationSlug/builds"
          params={params}
          className="inline-flex items-center gap-1.5 text-sm text-muted-foreground hover:text-foreground"
        >
          <ArrowLeft className="size-4" />
          返回构建记录
        </Link>
        {build && can(app, "build:write") && (
          <div className="flex flex-wrap gap-2">
            {!isTerminal && (
              <ConfirmAction
                label="取消构建"
                destructive
                successToast="已发送取消构建请求"
                description="请求取消后等待实际停止回执；断线或超时不代表已停止。"
                onConfirm={async () => {
                  await platform.builds.cancelBuild({ workspaceId: app.workspaceId, applicationId: app.id, buildId });
                  await invalidateMethods(client, ["GetBuild", "ListBuilds"]);
                }}
              />
            )}
            {isTerminal && (
              <Button asChild variant="outline" size="sm">
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug/builds/new"
                  params={params}
                  search={{ retryOf: build.id, snapshotId: build.sourceSnapshotId }}
                >
                  <RefreshCw className="size-3.5" />
                  检查输入后重试
                </Link>
              </Button>
            )}
          </div>
        )}
      </div>

      <QueryState query={query} empty={!build}>
        {build && (
          <div className="stack">
            <section className="section space-y-5">
              <div className="flex flex-wrap items-start justify-between gap-3">
                <div className="space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <h2 className="text-lg font-semibold">构建详情</h2>
                    <StatusFromMeta meta={buildStateMeta(build.state)} />
                    <Badge variant="outline">{buildMethodName(buildMethodOf(build.config))}</Badge>
                    {build.sourceType === "GIT" && (
                      <Badge variant="secondary" className="gap-1">
                        <GitBranch className="size-3" aria-hidden="true" />
                        GIT
                      </Badge>
                    )}
                  </div>
                  <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                    <CopyableValue
                      value={build.id}
                      display={buildIdDisplay(build.id)}
                      label="构建 ID"
                      head={14}
                      tail={6}
                    />
                    <span>·</span>
                    <RelativeTime value={build.createdAt} prefix="创建于 " clampFuture />
                  </div>
                </div>
              </div>

              {/* Horizontal pipeline: 4 stages for Dockerfile builds, 5 with PLANNING for Railpack. */}
              <BuildPipeline stage={build.stage} state={build.state} method={buildMethodOf(build.config)} />

              {build.errorCode && <Notice tone="error">{buildErrorText(build.errorCode)}</Notice>}

              {build.state === "SUCCEEDED" && build.artifact?.state === "VERIFIED" && (
                <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-success-border bg-success-surface/60 px-4 py-3">
                  <div className="min-w-0 space-y-1">
                    <p className="text-sm font-medium text-success">镜像产物已通过独立验证</p>
                    {build.artifact.tag && (
                      <CopyableValue
                        value={build.artifact.tag}
                        label="镜像版本"
                        truncate={false}
                      />
                    )}
                    <CopyableValue
                      value={`${build.artifact.repository}@${build.artifact.digest}`}
                      label="镜像 Digest"
                      head={26}
                      tail={10}
                    />
                  </div>
                  {can(app, "deployment:write") && (
                    <Button size="sm" asChild>
                      <Link
                        to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                        params={params}
                        search={{ artifactId: build.artifact.id } as never}
                      >
                        <Rocket className="size-3.5" />
                        使用此产物部署
                      </Link>
                    </Button>
                  )}
                </div>
              )}

              <dl className="metadata border-t pt-4">
                {build.sourceType === "GIT" ? (
                  <div className="sm:col-span-2">
                    <dt>Git 来源</dt>
                    <dd className="flex flex-wrap items-center gap-2">
                      {build.gitBranch && <Badge variant="outline" className="font-normal">{build.gitBranch}</Badge>}
                      {build.gitCommitSha && (
                        <span className="font-mono text-xs tabular-nums text-muted-foreground">{shortCommit(build.gitCommitSha)}</span>
                      )}
                      {build.gitRepoUrl && <CopyableValue value={build.gitRepoUrl} label="仓库地址" truncate={false} />}
                    </dd>
                  </div>
                ) : (
                  <>
                    <div>
                      <dt>源码快照</dt>
                      <dd>
                        <CopyableValue
                          value={build.sourceSnapshotId}
                          display={snapshotIdDisplay(build.sourceSnapshotId)}
                          label="快照 ID"
                          head={12}
                          tail={6}
                        />
                      </dd>
                    </div>
                    {(build.gitBranch || build.gitCommitSha) && (
                      <div>
                        <dt>Git 分支 / 提交</dt>
                        <dd className="flex flex-wrap items-center gap-2">
                          {build.gitBranch && <Badge variant="outline" className="font-normal">{build.gitBranch}</Badge>}
                          {build.gitCommitSha && (
                            <CopyableValue
                              value={build.gitCommitSha}
                              display={shortCommit(build.gitCommitSha)}
                              label="Git 提交"
                            />
                          )}
                        </dd>
                      </div>
                    )}
                  </>
                )}
                <div>
                  <dt>配置 / 平台策略</dt>
                  <dd className="tabular-nums">
                    v{build.configRevision.toString()} / v{build.policyRevision.toString()}
                  </dd>
                </div>
                <div>
                  <dt>构建方式</dt>
                  <dd>{buildMethodName(buildMethodOf(build.config))}</dd>
                </div>
                {(build.state === "QUEUED" || build.queueReason) && (
                  <div>
                    <dt>排队原因</dt>
                    <dd>{buildQueueReasonLabel(build.queueReason) || "—"}</dd>
                  </div>
                )}
                {build.stopReason && (
                  <div>
                    <dt>终止原因</dt>
                    <dd>{buildStopReasonLabel(build.stopReason)}</dd>
                  </div>
                )}
                <div>
                  <dt>Dockerfile / 上下文</dt>
                  <dd className="font-mono text-xs">
                    {build.config?.dockerfile || "无"} / {build.config?.context || "."}
                  </dd>
                </div>
                <div>
                  <dt>目标架构 / 自动发布</dt>
                  <dd>
                    {build.platform} ·{" "}
                    {build.autoDeploy ? (
                      <Link
                        className="text-link"
                        to="/w/$workspaceSlug/apps/$applicationSlug/deployments/releases"
                        params={params}
                      >
                        构建后尝试发布（查看记录）
                      </Link>
                    ) : (
                      "仅构建镜像"
                    )}
                  </dd>
                </div>
                {build.artifact && (
                  <div className="sm:col-span-2">
                    <dt>产物身份与状态</dt>
                    <dd className="flex flex-wrap items-center gap-2">
                      {build.artifact.tag && (
                        <CopyableValue value={build.artifact.tag} label="镜像版本" truncate={false} />
                      )}
                      <CopyableValue value={build.artifact.id} label="产物 ID" truncate={false} />
                      <StatusFromMeta meta={artifactStateMeta(build.artifact.state)} />
                    </dd>
                  </div>
                )}
              </dl>
            </section>

            {can(app, "logs:read") && <BuildLogs key={buildId} buildId={buildId} active={!isTerminal} />}
          </div>
        )}
      </QueryState>
    </div>
  );
}

function BuildPipeline({ stage, state, method }: { stage: string; state: string; method?: string }) {
  const useDockerfileStages = method === "DOCKERFILE" && stage !== "PLANNING";
  const stages: readonly string[] = useDockerfileStages ? dockerfilePipelineStages : pipelineStages;
  const currentIdx = stages.indexOf(stage);
  const succeeded = state === "SUCCEEDED";
  const failed = state === "FAILED" || state === "TIMED_OUT" || state === "LOST";
  const canceled = state === "CANCELED";

  return (
    <ol aria-label="构建流水线阶段" className={`grid gap-2 ${useDockerfileStages ? "sm:grid-cols-4" : "sm:grid-cols-5"}`}>
      {stages.map((step, index) => {
        const done = succeeded || (currentIdx > index && currentIdx >= 0);
        const isCurrent = !succeeded && currentIdx === index;
        const isFailed = failed && isCurrent;
        const isCanceled = canceled && isCurrent;
        const status = isFailed ? "failed" : isCanceled ? "canceled" : done ? "done" : isCurrent ? "running" : "pending";
        return (
          <li
            key={step}
            data-stage={step}
            data-status={status}
            className={`flex items-center gap-2 rounded-lg border px-3 py-2 text-xs ${
              isFailed
                ? "border-danger-border bg-danger-surface text-destructive"
                : isCanceled
                  ? "border-warning-border bg-warning-surface text-warning"
                  : done
                    ? "border-success-border bg-success-surface/60 text-success"
                    : isCurrent
                      ? "border-info-border bg-info-surface text-info"
                      : "bg-surface-subtle/40 text-muted-foreground"
            }`}
          >
            {isFailed || isCanceled ? (
              <XCircle className="size-3.5 shrink-0" />
            ) : done ? (
              <Check className="size-3.5 shrink-0" />
            ) : isCurrent ? (
              <LoaderCircle className="size-3.5 shrink-0 animate-spin" />
            ) : (
              <span className="size-2 shrink-0 rounded-full bg-border-strong" />
            )}
            <span className="truncate font-medium">{buildStage(step)}</span>
          </li>
        );
      })}
    </ol>
  );
}

// 自动加载 + 构建进行中自动轮询追尾的构建日志面板。
function BuildLogs({ buildId, active }: { buildId: string; active: boolean }) {
  const app = useApplication();
  const [chunks, setChunks] = useState<BuildLogChunk[]>([]);
  const [afterSeq, setAfterSeq] = useState(0n);
  const [error, setError] = useState("");
  const [complete, setComplete] = useState(false);
  const [truncated, setTruncated] = useState(false);
  const [loading, setLoading] = useState(false);
  const [autoFollow, setAutoFollow] = useState(true);
  const [search, setSearch] = useState("");
  const afterSeqRef = useRef(0n);
  const loadingRef = useRef(false);
  const preRef = useRef<HTMLPreElement>(null);

  const loadMore = useCallback(async () => {
    if (loadingRef.current) return;
    loadingRef.current = true;
    setLoading(true);
    setError("");
    try {
      const result = await platform.builds.readBuildLogs({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        buildId,
        afterSeq: afterSeqRef.current,
        limit: 100,
      });
      if (result.chunks.length > 0) {
        setChunks((prev) => {
          const next = [...prev, ...result.chunks];
          if (next.length > 500) setTruncated(true);
          return next.slice(-500);
        });
      }
      afterSeqRef.current = result.nextSeq;
      setAfterSeq(result.nextSeq);
      setComplete(result.complete);
      if (result.truncated) setTruncated(true);
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      loadingRef.current = false;
      setLoading(false);
    }
  }, [app.workspaceId, app.id, buildId]);

  useEffect(() => {
    void loadMore();
  }, [loadMore]);

  useEffect(() => {
    if (!active || complete || !autoFollow) return;
    const timer = window.setInterval(() => {
      void loadMore();
    }, 2500);
    return () => window.clearInterval(timer);
  }, [active, complete, autoFollow, loadMore]);

  const rawText = useMemo(() => chunks.map((chunk) => chunk.content).join(""), [chunks]);
  const lines = useMemo(() => (rawText ? rawText.split("\n") : []), [rawText]);
  const term = search.trim().toLocaleLowerCase();
  const visibleLines = useMemo(
    () => (term ? lines.filter((line) => line.toLocaleLowerCase().includes(term)) : lines),
    [lines, term],
  );

  useEffect(() => {
    if (autoFollow && preRef.current) preRef.current.scrollTop = preRef.current.scrollHeight;
  }, [autoFollow, chunks.length]);

  return (
    <section className="section space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 className="section-title">构建日志</h3>
          <p className="mt-0.5 text-xs text-muted-foreground tabular-nums">
            {complete ? "服务端报告日志已结束" : active ? "正在自动增量追尾" : `当前游标 #${afterSeq.toString()}`} · 共{" "}
            {lines.length} 行
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <div className="relative w-44">
            <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
            <Input
              value={search}
              onChange={(e) => setSearch(e.target.value)}
              placeholder="过滤日志行…"
              aria-label="过滤构建日志"
              className="h-8 pl-8 text-xs"
            />
          </div>
          {!complete && (
            <Button
              variant={autoFollow ? "secondary" : "outline"}
              size="sm"
              className="h-8"
              onClick={() => setAutoFollow((v) => !v)}
            >
              {autoFollow ? <Pause className="size-3.5" /> : <Play className="size-3.5" />}
              {autoFollow ? "暂停追尾" : "自动追尾"}
            </Button>
          )}
          <Button
            variant="outline"
            size="sm"
            className="h-8"
            disabled={loading || complete}
            onClick={() => void loadMore()}
          >
            {loading ? <LoaderCircle className="size-3.5 animate-spin" /> : <RefreshCw className="size-3.5" />}
            刷新
          </Button>
          <Button
            variant="outline"
            size="sm"
            className="h-8"
            disabled={!rawText}
            onClick={async () => {
              try {
                await navigator.clipboard.writeText(rawText);
                toast.success("已复制构建日志");
              } catch {
                toast.error("无法访问剪贴板");
              }
            }}
          >
            <Copy className="size-3.5" />
            复制
          </Button>
        </div>
      </div>

      {error && <Notice tone="error">{error}</Notice>}
      {truncated && <Notice tone="warning">日志已达到浏览器显示上限或已被截断，不代表完整输出。</Notice>}

      <pre
        ref={preRef}
        className="max-h-[32rem] min-h-48 overflow-auto whitespace-pre-wrap break-all rounded-lg border bg-log-surface p-4 font-mono text-xs leading-relaxed"
      >
        {visibleLines.length ? visibleLines.join("\n") : loading ? "正在拉取构建日志…" : "尚无构建日志输出。"}
      </pre>
    </section>
  );
}

// 构建设置页：KV 构建参数编辑器 + 可视化密钥引用选择，消灭手写 JSON。
export function BuildSettingsPage() {
  const app = useApplication();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const [activeTab, setActiveTab] = useState("config");
  const blocked = isNonSourceApp(app);
  const canManageSecrets = can(app, "secret:write");
  const query = useRPC(
    BuildService.method.getBuildConfig,
    { workspaceId: app.workspaceId, applicationId: app.id },
    { enabled: !blocked && can(app, "config:read") },
  );
  const secretsQuery = useRPC(
    BuildSecretService.method.listBuildSecrets,
    { workspaceId: app.workspaceId, applicationId: app.id, limit: 100 },
    { enabled: !blocked && can(app, "config:read") && canManageSecrets },
  );

  if (blocked) return <NonSourceBuildNotice app={app} workspaceSlug={workspaceSlug} />;
  if (!can(app, "config:read")) return <Notice>没有读取构建配置的权限。</Notice>;

  return (
    <div className="stack">
      {buildSubNav(app, workspaceSlug, "settings")}
      <Tabs value={activeTab} onValueChange={setActiveTab} className="space-y-4">
        <TabsList className="w-fit flex-wrap">
          <TabsTrigger value="config">构建配置</TabsTrigger>
          <TabsTrigger value="git">Git 仓库与自动部署</TabsTrigger>
          {canManageSecrets && <TabsTrigger value="secrets">本应用构建密钥</TabsTrigger>}
        </TabsList>
        <TabsContent value="config" className="mt-0">
          <QueryState query={query}>
            {query.data && (
              <BuildConfigEditor
                key={query.data.revision.toString()}
                revision={query.data.revision}
                config={query.data.config}
                availableSecrets={secretsQuery.data?.secrets ?? []}
                onManageSecrets={canManageSecrets ? () => setActiveTab("secrets") : undefined}
              />
            )}
          </QueryState>
        </TabsContent>
        <TabsContent value="git" className="mt-0">
          <GitSourcePanel />
        </TabsContent>
        {canManageSecrets && (
          <TabsContent value="secrets" className="mt-0">
            <BuildSecrets />
          </TabsContent>
        )}
      </Tabs>
    </div>
  );
}

// Git repository & webhook auto-deploy panel inside Build Settings.
// The read goes through useRPC (so standard invalidation works) while every
// mutation runs on a memoized GitSourceService client built from platform.transport,
// keeping platform.ts untouched. A NotFound error simply means "not configured yet".
function GitSourcePanel() {
  const app = useApplication();
  const [reveal, setReveal] = useState<{ secret: string; url: string }>();
  const query = useRPC(
    GitSourceService.method.getGitSource,
    { workspaceId: app.workspaceId, applicationId: app.id },
    { enabled: can(app, "config:read") },
  );
  const unconfigured = query.isError && query.error instanceof ConnectError && query.error.code === Code.NotFound;

  return (
    <section className="section space-y-5">
      <div>
        <h2 className="section-title">Git 仓库与自动部署</h2>
        <p className="mt-1 text-xs text-muted-foreground">
          连接 HTTPS Git 仓库后可从指定分支发起构建，并通过 Push 事件 Webhook 自动部署。
        </p>
      </div>
      {reveal && <WebhookSecretBanner secret={reveal.secret} url={reveal.url} onDismiss={() => setReveal(undefined)} />}
      {query.isPending ? (
        <p className="text-xs text-muted-foreground">正在读取 Git 仓库配置…</p>
      ) : query.isError && !unconfigured ? (
        <Notice tone="error">{errorMessage(query.error)}</Notice>
      ) : (
        <GitSourceEditor
          key={query.data?.source?.updatedAt || "unconfigured"}
          source={query.data?.source}
          onSecretRevealed={setReveal}
        />
      )}
    </section>
  );
}

// One-time banner for a freshly created or rotated webhook secret. Both the URL and
// the secret are copyable; the secret is never returned by the server again afterwards.
function WebhookSecretBanner({ secret, url, onDismiss }: { secret: string; url: string; onDismiss: () => void }) {
  return (
    <div className="space-y-3 rounded-lg border border-warning-border bg-warning-surface p-4" aria-label="Webhook 密钥仅显示一次">
      <div className="space-y-1">
        <p className="text-sm font-medium text-warning">Webhook 密钥已生成，仅本次显示，请立即保存</p>
        <p className="text-xs text-warning">离开或关闭后无法再次查看；如丢失请重新轮换密钥。</p>
      </div>
      <div className="space-y-2 text-xs">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-medium">Webhook URL</span>
          <CopyableValue value={url} label="Webhook URL" truncate={false} />
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-medium">Webhook Secret</span>
          <CopyableValue value={secret} label="Webhook Secret" truncate={false} />
        </div>
      </div>
      <ul className="space-y-1 text-[11px] text-muted-foreground">
        <li>
          GitHub / Gitea / Forgejo 的签名通过 <code className="inline-code">X-Hub-Signature-256</code> 头携带。
        </li>
        <li>
          GitLab 的令牌通过 <code className="inline-code">X-Gitlab-Token</code> 头携带。
        </li>
        <li>
          Gitee 及其他通用平台的签名通过 <code className="inline-code">X-Yumme-Signature-256</code> 头携带。
        </li>
      </ul>
      <Button variant="outline" size="sm" onClick={onDismiss}>
        已保存，关闭
      </Button>
    </div>
  );
}

// Editor form for the application's connected Git repository. All mutations use the
// memoized GitSourceService client; the token stays write-only (empty means "keep stored").
function GitSourceEditor({
  source,
  onSecretRevealed,
}: {
  source?: GitSource;
  onSecretRevealed: (reveal: { secret: string; url: string }) => void;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const client = useQueryClient();
  const navigate = useNavigate();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const gitSourceClient = useMemo(() => createClient(GitSourceService, platform.transport), [platform.transport]);

  const readOnly = !can(app, "config:write");
  const canTriggerBuild = can(app, "build:write");

  const [repoUrl, setRepoUrl] = useState(source?.repoUrl ?? "");
  const [branch, setBranch] = useState(source?.branch || "main");
  const [authType, setAuthType] = useState(source?.authType === "TOKEN" ? "TOKEN" : "NONE");
  const [username, setUsername] = useState(source?.username ?? "");
  const [token, setToken] = useState("");
  const [autoDeploy, setAutoDeploy] = useState(source?.autoDeploy ?? true);
  const [webhookEnabled, setWebhookEnabled] = useState(source?.webhookEnabled ?? true);
  const [disableCache, setDisableCache] = useState(false);
  const [saving, setSaving] = useState(false);
  const [rotating, setRotating] = useState(false);
  const [triggering, setTriggering] = useState(false);
  const [error, setError] = useState("");
  const [dirty, setDirty] = useState(false);
  const navigation = useBlocker({ shouldBlockFn: () => dirty, enableBeforeUnload: dirty, withResolver: true });

  function markDirty() {
    if (!readOnly && !dirty) setDirty(true);
  }
  const [fieldErrors, setFieldErrors] = useState<{ repoUrl?: string }>({});
  const validateRepoUrl = (raw: string) => {
    const trimmed = raw.trim();
    if (!trimmed) return "请填写仓库地址（例如 https://github.com/org/repo.git）。";
    if (!/^https:\/\/[^\s/]+\/[^\s]+/i.test(trimmed)) {
      return "仓库地址必须以 https:// 开头，目前仅支持 HTTPS Git 仓库。";
    }
    return "";
  };

  async function save(event?: React.FormEvent) {
    event?.preventDefault();
    if (readOnly || saving) return;
    const repo = repoUrl.trim();
    const branchName = branch.trim() || "main";
    if (!repo) {
      setError("请填写仓库地址，例如 https://github.com/org/repo.git");
      return;
    }
    if (!repo.startsWith("https://")) {
      setError("仓库地址必须以 https:// 开头，目前仅支持 HTTPS 仓库。");
      return;
    }
    if (authType === "TOKEN" && !token.trim() && !source?.hasToken) {
      setError("访问令牌认证需要填写令牌；若此前已保存令牌，留空即保持不变。");
      return;
    }
    setSaving(true);
    setError("");
    try {
      const response = await gitSourceClient.saveGitSource({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        repoUrl: repo,
        branch: branchName,
        authType,
        username: authType === "TOKEN" ? username.trim() : "",
        ...(authType === "TOKEN" && token.trim() ? { token: token.trim() } : {}),
        autoDeploy,
        webhookEnabled,
      });
      await invalidateMethods(client, ["GetGitSource"]);
      setDirty(false);
      if (response.webhookSecret) {
        onSecretRevealed({ secret: response.webhookSecret, url: response.source?.webhookUrl || source?.webhookUrl || "" });
      } else {
        toast.success("Git 仓库配置已保存");
      }
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSaving(false);
    }
  }

  async function rotateSecret() {
    if (readOnly || rotating) return;
    setRotating(true);
    setError("");
    try {
      const response = await gitSourceClient.rotateWebhookSecret({ workspaceId: app.workspaceId, applicationId: app.id });
      await invalidateMethods(client, ["GetGitSource"]);
      if (response.webhookSecret) {
        onSecretRevealed({ secret: response.webhookSecret, url: response.source?.webhookUrl || source?.webhookUrl || "" });
      } else {
        toast.success("Webhook 密钥已轮换");
      }
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setRotating(false);
    }
  }

  async function triggerBuild() {
    if (!source || triggering || !canTriggerBuild) return;
    setTriggering(true);
    setError("");
    try {
      let runtimeRevision = 0n;
      if (source.autoDeploy) {
        const [freshRuntime, freshStatus] = await Promise.all([
          platform.runtime.getRuntimeConfig({ workspaceId: app.workspaceId, applicationId: app.id }),
          platform.deployments.getRuntimeStatus({ workspaceId: app.workspaceId, applicationId: app.id }),
        ]);
        if (!freshRuntime.config?.revision || !freshRuntime.config.confirmed || !freshStatus.status) {
          throw new Error("自动发布需要已确认的运行配置；请先在「运行配置」中保存并确认，或关闭自动部署。");
        }
        runtimeRevision = freshRuntime.config.revision;
      }
      const execution = await platform.inventory.resolveExecution({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        expectedPolicyRevision: 0n,
        runtime: false,
      });
      if (!execution.summary?.ready) {
        throw new Error(execution.summary?.reason || "构建资源尚未就绪，请检查平台执行策略与节点状态。");
      }
      const response = await gitSourceClient.triggerGitBuild({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        branch: source.branch,
        commitSha: source.lastCommitSha,
        autoDeploy: source.autoDeploy,
        runtimeConfigRevision: runtimeRevision,
        expectedPolicyRevision: execution.summary.policyRevision,
        idempotencyKey: crypto.randomUUID(),
        ...(disableCache ? { disableCache: true } : {}),
      });
      if (!response.build) throw new Error("未返回构建记录，请刷新构建记录确认。");
      await invalidateMethods(client, ["ListBuilds", "GetGitSource"]);
      toast.success("已触发 Git 构建");
      await navigate({
        to: "/w/$workspaceSlug/apps/$applicationSlug/builds/$buildId",
        params: { workspaceSlug, applicationSlug: app.name, buildId: response.build.id },
      });
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setTriggering(false);
    }
  }

  return (
    <div className="space-y-5">
      <form id="git-source-form" className="space-y-5" onSubmit={(event) => void save(event)}>
        <div className="grid gap-4 sm:grid-cols-2">
          <div className="space-y-1.5 sm:col-span-2">
            <div className="flex items-center gap-1">
              <Label htmlFor="git-repo-url">仓库地址</Label>
              <span aria-hidden="true" className="text-sm leading-none text-destructive">
                *
              </span>
            </div>
            <Input
              id="git-repo-url"
              aria-required="true"
              aria-invalid={Boolean(fieldErrors.repoUrl)}
              value={repoUrl}
              disabled={readOnly}
              placeholder="https://github.com/org/repo.git"
              className="font-mono text-xs"
              onBlur={() => setFieldErrors((prev) => ({ ...prev, repoUrl: validateRepoUrl(repoUrl) }))}
              onChange={(event) => {
                const next = event.target.value;
                setRepoUrl(next);
                if (fieldErrors.repoUrl) setFieldErrors((prev) => ({ ...prev, repoUrl: validateRepoUrl(next) }));
                markDirty();
              }}
            />
            {fieldErrors.repoUrl ? (
              <p role="alert" className="text-xs text-destructive">
                {fieldErrors.repoUrl}
              </p>
            ) : (
              <p className="text-[11px] text-muted-foreground">仅支持 HTTPS 协议的 Git 仓库地址。</p>
            )}
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="git-branch">分支</Label>
            <Input
              id="git-branch"
              value={branch}
              disabled={readOnly}
              placeholder="main"
              className="font-mono text-xs"
              onChange={(event) => {
                setBranch(event.target.value);
                markDirty();
              }}
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="git-auth-type">认证方式</Label>
            <Select
              value={authType}
              onValueChange={(next) => {
                setAuthType(next);
                markDirty();
              }}
              disabled={readOnly}
            >
              <SelectTrigger id="git-auth-type">
                <SelectValue placeholder="选择认证方式…" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="NONE">公开仓库（匿名拉取）</SelectItem>
                <SelectItem value="TOKEN">访问令牌</SelectItem>
              </SelectContent>
            </Select>
          </div>
          {authType === "TOKEN" && (
            <>
              <div className="space-y-1.5">
                <Label htmlFor="git-username">用户名</Label>
                <Input
                  id="git-username"
                  value={username}
                  disabled={readOnly}
                  placeholder="例如 git 或平台用户名"
                  className="font-mono text-xs"
                  autoComplete="off"
                  onChange={(event) => {
                    setUsername(event.target.value);
                    markDirty();
                  }}
                />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="git-token">访问令牌（只写）</Label>
                <Input
                  id="git-token"
                  type="password"
                  value={token}
                  disabled={readOnly}
                  autoComplete="new-password"
                  placeholder={source?.hasToken ? "留空保持已保存令牌不变" : "输入仓库访问令牌"}
                  className="font-mono text-xs"
                  onChange={(event) => {
                    setToken(event.target.value);
                    markDirty();
                  }}
                />
                {source?.hasToken && <p className="text-[11px] text-muted-foreground">已保存令牌，留空保持不变。</p>}
              </div>
            </>
          )}
        </div>

        <div className="grid gap-3 sm:grid-cols-2">
          <div className="flex items-center justify-between gap-4 rounded-lg border bg-surface-subtle/60 p-3.5 text-sm">
            <div className="min-w-0">
              <Label htmlFor="git-auto-deploy" className="cursor-pointer font-medium">
                推送后自动部署
              </Label>
              <p className="mt-0.5 text-xs text-muted-foreground">Webhook 构建成功后自动发布到最新已确认运行配置。</p>
            </div>
            <Switch
              id="git-auto-deploy"
              disabled={readOnly}
              checked={autoDeploy}
              onCheckedChange={(checked) => {
                setAutoDeploy(checked);
                markDirty();
              }}
            />
          </div>
          <div className="flex items-center justify-between gap-4 rounded-lg border bg-surface-subtle/60 p-3.5 text-sm">
            <div className="min-w-0">
              <Label htmlFor="git-webhook-enabled" className="cursor-pointer font-medium">
                启用 Webhook
              </Label>
              <p className="mt-0.5 text-xs text-muted-foreground">接收 Push 事件触发构建；关闭后不再响应仓库推送。</p>
            </div>
            <Switch
              id="git-webhook-enabled"
              disabled={readOnly}
              checked={webhookEnabled}
              onCheckedChange={(checked) => {
                setWebhookEnabled(checked);
                markDirty();
              }}
            />
          </div>
        </div>

        {source && (
          <div className="space-y-2.5 rounded-lg border bg-surface-subtle/40 p-3.5 text-xs">
            <div className="flex flex-wrap items-center gap-2">
              <Webhook className="size-3.5 text-muted-foreground" aria-hidden="true" />
              <span className="font-medium">Webhook 回调地址</span>
              {source.webhookUrl ? <CopyableValue value={source.webhookUrl} label="Webhook URL" truncate={false} /> : "—"}
              <Badge variant="outline">{source.webhookEnabled ? "已启用" : "已停用"}</Badge>
            </div>
            <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-muted-foreground">
              <span>
                最近同步提交：
                <span className="font-mono tabular-nums">{source.lastCommitSha ? source.lastCommitSha.slice(0, 12) : "尚未触发"}</span>
              </span>
              <span>
                最近触发：<RelativeTime value={source.lastTriggeredAt} fallback="尚未触发" clampFuture />
              </span>
            </div>
            <p className="text-muted-foreground">
              在 Git 仓库设置中创建 Push 事件 Webhook 并粘贴上方地址；密钥仅在首次保存或轮换时展示一次。
            </p>
          </div>
        )}

        {error && <Notice tone="error">{error}</Notice>}
      </form>

      <div className="flex flex-wrap items-center justify-between gap-3 border-t pt-4">
        <div className="flex flex-wrap items-center gap-2">
          {source && !readOnly && (
            <Button type="button" variant="outline" disabled={rotating} onClick={() => void rotateSecret()}>
              {rotating ? (
                <>
                  <LoaderCircle className="animate-spin" />
                  轮换中…
                </>
              ) : (
                <>
                  <KeyRound className="size-4" />
                  轮换 Webhook 密钥
                </>
              )}
            </Button>
          )}
          {source && canTriggerBuild && (
            <div className="flex flex-wrap items-center gap-3">
              <div className="flex items-center gap-2 text-xs">
                <Switch
                  id="git-disable-cache"
                  checked={disableCache}
                  onCheckedChange={setDisableCache}
                />
                <Label htmlFor="git-disable-cache" className="cursor-pointer font-normal text-muted-foreground">
                  本次停用镜像仓库缓存
                </Label>
              </div>
              <Button type="button" variant="secondary" disabled={triggering} onClick={() => void triggerBuild()}>
                {triggering ? (
                  <>
                    <LoaderCircle className="animate-spin" />
                    正在发起构建…
                  </>
                ) : (
                  <>
                    <GitBranch className="size-4" />
                    从 Git 构建
                  </>
                )}
              </Button>
            </div>
          )}
          {source && !readOnly && (
            <ConfirmAction
              label="移除 Git 配置"
              destructive
              confirmationText={app.name}
              description={`移除后 Webhook 立即失效，自动部署停止；已产生的构建与发布记录会保留。需输入应用名「${app.name}」确认。`}
              successToast="已移除 Git 仓库配置"
              onConfirm={async () => {
                await gitSourceClient.deleteGitSource({ workspaceId: app.workspaceId, applicationId: app.id });
                await invalidateMethods(client, ["GetGitSource"]);
              }}
            />
          )}
        </div>
        {!readOnly && (
          <Button type="submit" form="git-source-form" disabled={saving}>
            {saving ? (
              <>
                <LoaderCircle className="animate-spin" />
                保存中…
              </>
            ) : (
              "保存 Git 配置"
            )}
          </Button>
        )}
      </div>
      <UnsavedChangesDialog navigation={navigation} />
    </div>
  );
}

type SecretRefItem = { key: string; secretId: string; name: string };

function BuildConfigEditor({
  revision,
  config,
  availableSecrets,
  onManageSecrets,
}: {
  revision: bigint;
  config?: { dockerfile: string; context: string; target: string; args: Record<string, string>; secretRefs: { secretId: string; name: string }[] };
  availableSecrets: BuildSecret[];
  onManageSecrets?: () => void;
}) {
  const app = useApplication();
  const client = useQueryClient();
  const readOnly = !can(app, "config:write");
  const [dockerfile, setDockerfile] = useState(config?.dockerfile ?? "");
  const [contextDir, setContextDir] = useState(config?.context || ".");
  const [target, setTarget] = useState(config?.target ?? "");
  const [args, setArgs] = useState<KVItem[]>(() =>
    Object.entries(config?.args ?? {}).map(([name, value]) => ({ key: crypto.randomUUID(), name, value })),
  );
  const [secretRefs, setSecretRefs] = useState<SecretRefItem[]>(() =>
    (config?.secretRefs ?? []).map((ref) => ({
      key: crypto.randomUUID(),
      secretId: ref.secretId,
      name: ref.name,
    })),
  );
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [dirty, setDirty] = useState(false);
  const navigation = useBlocker({ shouldBlockFn: () => dirty, enableBeforeUnload: dirty, withResolver: true });
  const activeSecrets = availableSecrets.filter((s) => s.status === "ACTIVE");

  function markDirty() {
    if (!readOnly && !dirty) setDirty(true);
  }

  const [bsErrors, setBsErrors] = useState<{ context?: string }>({});
  const validateContextDir = (raw: string) => {
    const trimmed = raw.trim();
    if (!trimmed) return "请填写构建上下文路径（例如 . 表示仓库根目录）。";
    if (trimmed.startsWith("/") || trimmed.includes("..")) {
      return "构建上下文需为仓库内相对路径（不能以 / 开头或包含 ..）。";
    }
    return "";
  };

  async function save(event: React.FormEvent) {
    event.preventDefault();
    if (readOnly || saving) return;
    setError("");
    try {
      if (!contextDir.trim()) throw new Error("请填写构建上下文路径，例如 .");
      const argMap: Record<string, string> = {};
      for (const item of args) {
        const key = item.name.trim();
        if (!key) throw new Error("构建参数名称不能为空。");
        if (key in argMap) throw new Error(`构建参数「${key}」重复。`);
        argMap[key] = item.value;
      }
      const parsedRefs = secretRefs.map((ref) => {
        if (!ref.secretId.trim() || !ref.name.trim()) {
          throw new Error("请完整填写每条构建密钥引用的密钥与挂载名称。");
        }
        return { secretId: ref.secretId.trim(), name: ref.name.trim() };
      });
      setSaving(true);
      await platform.builds.saveBuildConfig({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        expectedRevision: revision,
        config: {
          dockerfile: dockerfile.trim(),
          context: contextDir.trim(),
          target: target.trim(),
          args: argMap,
          secretRefs: parsedRefs,
        },
      });
      await invalidateMethods(client, ["GetBuildConfig"]);
      setDirty(false);
      toast.success("构建配置已保存（不会自动创建构建）");
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSaving(false);
    }
  }

  return (
    <section className="section space-y-5">
      <div>
        <h2 className="section-title">应用构建配置</h2>
        <p className="mt-1 text-xs text-muted-foreground">
          默认构建输入（当前 v{revision.toString()}）；节点、架构和输出仓库由平台策略固定。
        </p>
      </div>
      <form className="space-y-5" onSubmit={(event) => void save(event)}>
        <div className="grid gap-4 sm:grid-cols-3">
          <div className="space-y-1.5">
            <Label htmlFor="bs-dockerfile">Dockerfile 路径（可选）</Label>
            <Input
              id="bs-dockerfile"
              value={dockerfile}
              disabled={readOnly}
              placeholder="留空自动选择"
              className="font-mono text-xs"
              onChange={(e) => {
                setDockerfile(e.target.value);
                markDirty();
              }}
            />
            <p className="text-[11px] text-muted-foreground">
              留空时自动识别：含 Dockerfile 用 BuildKit 构建，没有则由 Railpack 识别源码构建。
            </p>
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center gap-1">
              <Label htmlFor="bs-context">构建上下文</Label>
              <span aria-hidden="true" className="text-sm leading-none text-destructive">
                *
              </span>
            </div>
            <Input
              id="bs-context"
              aria-required="true"
              aria-invalid={Boolean(bsErrors.context)}
              value={contextDir}
              disabled={readOnly}
              placeholder="."
              className="font-mono text-xs"
              onBlur={() => setBsErrors((prev) => ({ ...prev, context: validateContextDir(contextDir) }))}
              onChange={(e) => {
                const next = e.target.value;
                setContextDir(next);
                if (bsErrors.context) setBsErrors((prev) => ({ ...prev, context: validateContextDir(next) }));
                markDirty();
              }}
            />
            {bsErrors.context && (
              <p role="alert" className="text-xs text-destructive">
                {bsErrors.context}
              </p>
            )}
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="bs-target">目标阶段（可选）</Label>
            <Input
              id="bs-target"
              value={target}
              disabled={readOnly}
              placeholder="仅 Dockerfile 适用"
              className="font-mono text-xs"
              onChange={(e) => {
                setTarget(e.target.value);
                markDirty();
              }}
            />
          </div>
        </div>

        <div className="space-y-2 border-t pt-5">
          <div>
            <h3 className="text-sm font-semibold">构建参数（Build Args）</h3>
            <p className="mt-0.5 text-xs text-muted-foreground">
              仅用于非敏感参数（如 <code className="inline-code">NODE_ENV</code>、<code className="inline-code">RAILPACK_START_CMD</code>）；敏感值请通过下方构建密钥引用。
            </p>
          </div>
          <KVEditor
            items={args}
            onChange={(next) => {
              setArgs(next);
              markDirty();
            }}
            readOnly={readOnly}
            addLabel="添加构建参数"
            emptyText="尚未配置构建参数。"
            namePlaceholder="NODE_ENV"
            valuePlaceholder="production"
          />
        </div>

        <div className="space-y-3 border-t pt-5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div>
              <h3 className="text-sm font-semibold">构建密钥引用</h3>
              <p className="mt-0.5 text-xs text-muted-foreground">
                直接引用本应用已创建的构建密钥，构建期安全注入且不填明文。
              </p>
            </div>
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={readOnly || activeSecrets.length === 0}
              onClick={() => {
                const first = activeSecrets[0];
                if (!first) return;
                markDirty();
                setSecretRefs([
                  ...secretRefs,
                  {
                    key: crypto.randomUUID(),
                    secretId: first.id,
                    name: first.name,
                  },
                ]);
              }}
            >
              <Plus />
              添加密钥引用
            </Button>
          </div>

          {secretRefs.length === 0 ? (
            <div className="flex flex-col items-center gap-2 rounded-md border border-dashed bg-surface-subtle/40 px-4 py-5 text-center text-xs text-muted-foreground">
              <p>{activeSecrets.length === 0 ? "本应用尚无可用构建密钥，请先创建后再引用。" : "尚未引用构建密钥。"}</p>
              {activeSecrets.length === 0 && onManageSecrets && (
                <Button type="button" variant="outline" size="sm" onClick={onManageSecrets}>
                  <KeyRound className="size-3.5" />
                  前往创建构建密钥
                </Button>
              )}
            </div>
          ) : (
            <div className="space-y-2.5">
              {secretRefs.map((ref, index) => (
                <div
                  key={ref.key}
                  className="grid gap-2.5 rounded-lg border bg-surface-subtle/30 p-3 sm:grid-cols-[minmax(0,1.2fr)_minmax(0,1fr)_auto] sm:items-center"
                >
                  {activeSecrets.length > 0 ? (
                    <Select
                      disabled={readOnly}
                      value={ref.secretId}
                      onValueChange={(nextSecretID) => {
                        const found = activeSecrets.find((s) => s.id === nextSecretID);
                        markDirty();
                        setSecretRefs(
                          secretRefs.map((item) =>
                            item.key === ref.key
                              ? { ...item, secretId: nextSecretID, name: item.name || found?.name || "" }
                              : item,
                          ),
                        );
                      }}
                    >
                      <SelectTrigger aria-label={`密钥引用 ${index + 1}`}>
                        <SelectValue placeholder="选择本应用密钥…" />
                      </SelectTrigger>
                      <SelectContent>
                        {activeSecrets.map((s) => (
                          <SelectItem key={s.id} value={s.id}>
                            {s.name}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  ) : (
                    <div className="flex items-center gap-2 text-xs text-muted-foreground">
                      <Badge variant="outline" className="font-mono">
                        {ref.name || "未命名引用"}
                      </Badge>
                      <span>对应密钥已停用或不可用</span>
                    </div>
                  )}
                  <Input
                    aria-label={`挂载名 ${index + 1}`}
                    value={ref.name}
                    disabled={readOnly}
                    placeholder="挂载名（如 NPM_TOKEN）"
                    className="font-mono text-xs"
                    onChange={(e) => {
                      markDirty();
                      setSecretRefs(secretRefs.map((item) => (item.key === ref.key ? { ...item, name: e.target.value } : item)));
                    }}
                  />
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    className="size-8 text-muted-foreground hover:text-destructive"
                    aria-label={`移除引用 ${index + 1}`}
                    disabled={readOnly}
                    onClick={() => {
                      markDirty();
                      setSecretRefs(secretRefs.filter((item) => item.key !== ref.key));
                    }}
                  >
                    <Trash2 className="size-4" />
                  </Button>
                </div>
              ))}
            </div>
          )}
        </div>

        {error && <Notice tone="error">{error}</Notice>}
        {!readOnly && (
          <div className="flex justify-end border-t pt-4">
            <Button type="submit" disabled={saving}>
              {saving ? (
                <>
                  <LoaderCircle className="animate-spin" />
                  保存中…
                </>
              ) : (
                "保存构建配置"
              )}
            </Button>
          </div>
        )}
      </form>
      <UnsavedChangesDialog navigation={navigation} />
    </section>
  );
}

function BuildSecrets() {
  const app = useApplication();
  const { cursor, onPage } = useCursor();
  const query = useRPC(BuildSecretService.method.listBuildSecrets, {
    workspaceId: app.workspaceId,
    applicationId: app.id,
    limit: 24,
    cursor,
  });
  const client = useQueryClient();
  const [editing, setEditing] = useState<BuildSecret | "new">();

  return (
    <section className="stack max-w-4xl">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 className="text-lg font-semibold">本应用构建密钥</h3>
          <p className="mt-0.5 text-xs text-muted-foreground">
            加密保存且永不回显明文；默认归属当前应用，供上方构建配置引用。
          </p>
        </div>
        <Button variant="outline" size="sm" onClick={() => setEditing("new")}>
          <Plus />
          创建构建密钥
        </Button>
      </div>

      <Dialog open={!!editing} onOpenChange={(open) => !open && setEditing(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{editing === "new" ? "创建构建密钥" : `替换密钥「${editing?.name}」内容`}</DialogTitle>
            <DialogDescription>明文只用于此次提交并立即加密，保存成功后不会缓存或回显。</DialogDescription>
          </DialogHeader>
          {editing && (
            <DataForm
              key={editing === "new" ? "new" : editing.id}
              toastSuccess={editing === "new" ? "构建密钥已创建" : "构建密钥已更新为新版本"}
              fields={[
                ...(editing === "new"
                  ? [
                      {
                        name: "name",
                        label: "密钥名称",
                        required: true,
                        placeholder: "NPM_TOKEN",
                        schema: required.regex(
                          /^[A-Za-z_][A-Za-z0-9_.-]{0,62}$/,
                          "使用字母或下划线开头，最多 63 位字母数字、点、横线、下划线",
                        ),
                      },
                      { name: "purpose", label: "用途说明", schema: z.string().max(500, "用途最多 500 字符") },
                    ]
                  : []),
                {
                  name: "value",
                  label: "密钥明文（只写）",
                  type: "password",
                  required: true,
                  schema: z.string().refine((value) => {
                    const bytes = new TextEncoder().encode(value).length;
                    return bytes > 0 && bytes <= 65536;
                  }, "密钥需要 1～65536 字节 UTF-8 文本"),
                },
              ]}
              submitLabel={editing === "new" ? "创建密钥" : "替换密钥内容"}
              onSubmit={async (value) => {
                if (editing === "new") {
                  await platform.buildSecrets.createBuildSecret({
                    workspaceId: app.workspaceId,
                    applicationId: app.id,
                    name: value.name,
                    purpose: value.purpose,
                    value: value.value,
                  });
                } else {
                  await platform.buildSecrets.replaceBuildSecret({
                    workspaceId: app.workspaceId,
                    applicationId: app.id,
                    secretId: editing.id,
                    value: value.value,
                  });
                }
                setEditing(undefined);
                await invalidateMethods(client, ["ListBuildSecrets"]);
              }}
            />
          )}
        </DialogContent>
      </Dialog>

      <QueryState query={query} fallback={<TableSkeleton rows={2} cols={3} />}>
        {query.data?.secrets.length ? (
          <>
            <DataTable
              label="应用构建密钥元数据"
              rows={query.data.secrets}
              columns={[
                {
                  id: "name",
                  title: "密钥名称 / 用途",
                  cell: (secret) => (
                    <div className="space-y-0.5">
                      <p className="font-mono text-sm font-medium">{secret.name}</p>
                      {secret.purpose && <p className="text-xs text-muted-foreground">{secret.purpose}</p>}
                      <CopyableValue value={secret.id} label="密钥 ID" head={10} tail={4} />
                    </div>
                  ),
                },
                {
                  id: "status",
                  title: "状态",
                  cell: (secret) => <StatusFromMeta meta={secretStatusMeta(secret.status)} />,
                },
                {
                  id: "actions",
                  title: "操作",
                  cell: (secret) => (
                    <div className="flex flex-wrap gap-2">
                      <Button
                        variant="outline"
                        size="sm"
                        disabled={secret.status !== "ACTIVE"}
                        onClick={() => setEditing(secret)}
                      >
                        替换内容
                      </Button>
                      <ConfirmAction
                        label="停用"
                        disabled={secret.status !== "ACTIVE"}
                        destructive
                        successToast={`已停用密钥「${secret.name}」`}
                        description={`停用 ${secret.name} 后，新构建不可再引用；既有构建记录保持原样，不自动取消已受理的构建。`}
                        onConfirm={async () => {
                          await platform.buildSecrets.deactivateBuildSecret({
                            workspaceId: app.workspaceId,
                            applicationId: app.id,
                            secretId: secret.id,
                          });
                          await invalidateMethods(client, ["ListBuildSecrets"]);
                        }}
                      />
                    </div>
                  ),
                },
              ]}
            />
            <Pager cursor={cursor} nextCursor={query.data.nextCursor} onPage={onPage} />
          </>
        ) : (
          <Empty
            icon={<KeyRound className="size-5" />}
            title="尚无构建密钥"
            description="拉取私有依赖或执行私有认证时，可在此创建本应用专属的构建密钥。"
          >
            <Button variant="outline" size="sm" onClick={() => setEditing("new")}>
              <Plus />
              创建构建密钥
            </Button>
          </Empty>
        )}
      </QueryState>
    </section>
  );
}
