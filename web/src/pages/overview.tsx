import { useRef, useState } from "react";
import { toast } from "sonner";
import { Link, useParams } from "@tanstack/react-router";
import { Activity, ArrowRight, Eye, Hammer, LoaderCircle, Rocket, SlidersHorizontal, Terminal, UploadCloud } from "lucide-react";
import type { Application, ApplicationDeployment, ApplicationEnvironment } from "../gen/platform/v1/resources_pb";
import { CatalogService, type ApplicationConnection } from "../gen/platform/v1/catalog_pb";
import { BuildService } from "../gen/platform/v1/build_pb";
import { DeploymentService } from "../gen/platform/v1/deployment_pb";
import { useRPC } from "../lib/queries";
import { can, errorMessage, platform } from "../lib/platform";
import {
  activeStatusMeta,
  buildQueueReasonLabel,
  buildStateMeta,
  deploymentActionLabel,
  deploymentStateMeta,
  runtimeStateMeta,
  runtimeTypeLabel,
} from "../lib/status";
import { contextSearchParams, needsFirstConfig, useApplication, useApplicationDeployment, useApplicationEnvironment } from "./workspaces";
import { buildMethodName, buildMethodOf, buildStage } from "./builds";
import { Notice, QueryState } from "../components/console-kit";
import { CopyButton, CopyableValue } from "../components/copyable-value";
import { CliInstallCommandBlock, cliLoginCommand } from "../components/cli-install-hint";
import { RelativeTime } from "../components/relative-time";
import { HelpTip, StatusFromMeta } from "../components/status-badge";
import { Button } from "../components/ui/button";
import { Badge } from "../components/ui/badge";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "../components/ui/dialog";

// Adds a semantic label prefix only for bare numeric IDs so users do not see isolated digits.
function prefixedIdDisplay(prefix: string, id: string): string | undefined {
  if (!id) return undefined;
  return /^\d+$/.test(id) ? `${prefix} #${id}` : undefined;
}

export function ApplicationOverview() {
  const app = useApplication();
  const [triggeringCron, setTriggeringCron] = useState(false);
  const { activeEnvironment, activeEnvironmentId, loading: envLoading } = useApplicationEnvironment();
  const { activeDeployment, activeDeploymentName, deployments, loading: deployLoading } = useApplicationDeployment();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const params = { workspaceSlug, applicationSlug: app.name };
  const showBuildCard = app.deployMode !== "IMAGE" && app.deployMode !== "TEMPLATE";
  const showConnection = can(app, "runtime:read") && can(app, "config:read");
  const builds = useRPC(
    BuildService.method.listBuilds,
    { workspaceId: app.workspaceId, applicationId: app.id, limit: 1 },
    { enabled: showBuildCard && can(app, "build:read"), refetchInterval: 5000 },
  );
  const releases = useRPC(
    DeploymentService.method.listDeployments,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      limit: 100,
    },
    { enabled: can(app, "deployment:read"), refetchInterval: 5000 },
  );
  const runtime = useRPC(
    DeploymentService.method.getRuntimeStatus,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: can(app, "runtime:read"), refetchInterval: 5000 },
  );

  const latestBuild = builds.data?.builds[0];
  const latestRelease = releases.data?.deployments[0];
  const status = runtime.data?.status;
  const servingRelease = releases.data?.deployments.find((item) => item.release?.id === status?.servingReleaseId)?.release;
  const summary = app.summary;
  const servingConfigRev =
    activeDeployment || activeEnvironment
      ? (status?.servingConfigRevision ?? 0n)
      : (summary?.servingConfigRevision ?? 0n);
  const latestConfigRev = activeDeployment
    ? activeDeployment.latestConfigRevision
    : activeEnvironment
      ? activeEnvironment.latestConfigRevision
      : (summary?.latestConfigRevision ?? 0n);
  const latestConfigConfirmed = activeDeployment
    ? activeDeployment.latestConfigConfirmed
    : activeEnvironment
      ? activeEnvironment.latestConfigConfirmed
      : (summary?.latestConfigConfirmed ?? true);
  const hasPendingConfig = servingConfigRev > 0n && latestConfigRev > servingConfigRev;
  const envBadgeLabel = activeEnvironment
    ? `${activeEnvironment.environmentName} (${activeEnvironment.environmentSlug})`
    : "";
  const contextSearch = contextSearchParams(activeEnvironment, activeDeploymentName);
  const isDeployed = !!status?.servingReleaseId || (status?.observedState && status.observedState !== "NOT_DEPLOYED");
  const isImageApp = app.deployMode === "IMAGE";
  const isTemplateApp = app.deployMode === "TEMPLATE";
  const needsConfirmation = !isTemplateApp && needsFirstConfig(activeDeployment);
  const cliOrigin = typeof window !== "undefined" ? window.location.origin : "";
  const cliLogin = cliLoginCommand(cliOrigin);
  const cliUse = `yumme use ${workspaceSlug}/${app.name}`;
  const deployCommand = [
    "yumme deploy",
    contextSearch.env && `--env ${contextSearch.env}`,
    contextSearch.deployment && `--deployment ${contextSearch.deployment}`,
  ].filter(Boolean).join(" ");
  const cliDeploy = `${deployCommand} --dry-run && ${deployCommand}`;

  return (
    <div className="stack">
      {servingRelease?.placement?.runtimeType === "CRONJOB" && status?.servingReleaseId && can(app, "deployment:write") && (
        <Button disabled={triggeringCron} onClick={async () => {
          setTriggeringCron(true);
          try {
            await platform.deployments.triggerCronJob({ workspaceId: app.workspaceId, applicationId: app.id, environmentId: activeEnvironmentId, deploymentName: activeDeploymentName, idempotencyKey: crypto.randomUUID() });
            toast.success("已触发定时任务执行。");
            await runtime.refetch();
          } catch (reason) { toast.error(errorMessage(reason)); } finally { setTriggeringCron(false); }
        }}>立即触发</Button>
      )}
      {needsConfirmation && (
        <Notice tone="warning">
          <div className="flex flex-wrap items-center justify-between gap-3">
            <div className="min-w-0">
              <p className="font-semibold">首次部署前，请确认运行配置</p>
              <p>
                {can(app, "config:write")
                  ? "核对服务类型和监听端口。配置合适时，直接点击「保存并确认配置」即可。保存不会自动部署。"
                  : "请联系有运行配置编辑权限的成员保存并确认配置，然后再部署。"}
              </p>
            </div>
            {can(app, "config:write") && (
              <Button size="sm" asChild>
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                  params={params}
                  search={contextSearch as never}
                >
                  <SlidersHorizontal className="size-3.5" />
                  确认运行配置
                </Link>
              </Button>
            )}
          </div>
        </Notice>
      )}
      {hasPendingConfig && (
        <Notice tone="warning">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span>
              {latestConfigConfirmed
                ? `存在已确认但尚未部署的运行配置更改（当前生效 v${servingConfigRev.toString()} → 最新确认 v${latestConfigRev.toString()}）。`
                : `存在未确认的运行配置草稿（当前生效 v${servingConfigRev.toString()} → 最新草稿 v${latestConfigRev.toString()}），确认后即可应用到线上。`}
            </span>
            <div className="flex flex-wrap gap-2">
              {latestConfigConfirmed ? (
                <>
                  <Button variant="outline" size="sm" asChild>
                    <Link
                      to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                      params={params}
                      search={contextSearch as never}
                    >
                      查看差异
                    </Link>
                  </Button>
                  {can(app, "deployment:write") && (
                    <Button size="sm" asChild>
                      <Link
                        to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                        params={params}
                        search={{ deploy: "config", ...contextSearch } as never}
                      >
                        应用最新配置
                      </Link>
                    </Button>
                  )}
                </>
              ) : (
                <Button size="sm" asChild>
                  <Link
                    to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                    params={params}
                    search={contextSearch as never}
                  >
                    前往确认配置
                  </Link>
                </Button>
              )}
            </div>
          </div>
        </Notice>
      )}

      {/* Independent evidence cards: the build card only applies to source apps, so image/template apps use two columns. */}
      <div className={`grid items-stretch gap-4 ${showBuildCard ? "lg:grid-cols-3" : "lg:grid-cols-2"}`}>
        {showBuildCard && (
        <section className="section flex flex-col justify-between gap-4">
          <div className="space-y-3">
            <div className="flex items-center justify-between gap-2">
              <h2 className="section-title">最近构建</h2>
              <HelpTip content="构建成功仅代表镜像产物完成独立校验，不代表已发布或线上健康。" />
            </div>
            {can(app, "build:read") ? (
              <QueryState query={builds}>
                {latestBuild ? (
                  <div className="space-y-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <StatusFromMeta meta={buildStateMeta(latestBuild.state)} />
                      <Badge variant="outline">{buildMethodName(buildMethodOf(latestBuild.config))}</Badge>
                    </div>
                    <p className="text-xs text-muted-foreground">
                      {latestBuild.errorCode ||
                        buildStage(latestBuild.stage) ||
                        buildQueueReasonLabel(latestBuild.queueReason) ||
                        "已记录构建结果"}{" "}
                      · <RelativeTime value={latestBuild.createdAt} clampFuture />
                    </p>
                    <CopyableValue
                      value={latestBuild.id}
                      display={prefixedIdDisplay("构建", latestBuild.id)}
                      label="构建 ID"
                      head={10}
                      tail={4}
                    />
                  </div>
                ) : (
                  <p className="text-sm text-muted-foreground">尚无构建记录。</p>
                )}
              </QueryState>
            ) : (
              <p className="text-sm text-muted-foreground">无构建查看权限。</p>
            )}
          </div>
          {can(app, "build:read") && (
            <div className="border-t pt-3">
              <Link
                className="text-link inline-flex items-center gap-1 text-xs font-medium"
                to={
                  latestBuild
                    ? "/w/$workspaceSlug/apps/$applicationSlug/builds/$buildId"
                    : "/w/$workspaceSlug/apps/$applicationSlug/builds"
                }
                params={latestBuild ? { ...params, buildId: latestBuild.id } : (params as never)}
              >
                {latestBuild ? "查看构建详情" : "前往构建"}
                <ArrowRight className="size-3.5" />
              </Link>
            </div>
          )}
        </section>
        )}

        <section className="section flex flex-col justify-between gap-4">
          <div className="space-y-3">
            <div className="flex items-center justify-between gap-2">
              <h2 className="section-title">最近发布</h2>
              <HelpTip content="发布操作描述一次部署、回滚或启停变更的执行结果，旧版本在新发布失败时可继续提供服务。" />
            </div>
            {can(app, "deployment:read") ? (
              <QueryState query={releases}>
                {latestRelease ? (
                  <div className="space-y-2">
                    <div className="flex flex-wrap items-center gap-2">
                      <StatusFromMeta meta={deploymentStateMeta(latestRelease.operation?.state)} />
                      <Badge variant="outline">{deploymentActionLabel(latestRelease.operation?.action)}</Badge>
                    </div>
                    <p className="text-xs text-muted-foreground tabular-nums">
                      运行配置 v{latestRelease.release?.runtimeConfigRevision?.toString() ?? "—"} ·{" "}
                      <RelativeTime value={latestRelease.operation?.createdAt} clampFuture />
                    </p>
                    {latestRelease.release?.id && (
                      <CopyableValue
                        value={latestRelease.release.id}
                        display={prefixedIdDisplay("发布", latestRelease.release.id)}
                        label="发布 ID"
                        head={10}
                        tail={4}
                      />
                    )}
                  </div>
                ) : (
                  <p className="text-sm text-muted-foreground">尚无发布操作。</p>
                )}
              </QueryState>
            ) : (
              <p className="text-sm text-muted-foreground">无发布查看权限。</p>
            )}
          </div>
          {can(app, "deployment:read") && (
            <div className="border-t pt-3">
              <Link
                className="text-link inline-flex items-center gap-1 text-xs font-medium"
                to="/w/$workspaceSlug/apps/$applicationSlug/deployments/releases"
                params={params}
                search={contextSearch as never}
              >
                查看发布记录
                <ArrowRight className="size-3.5" />
              </Link>
            </div>
          )}
        </section>

        <section className="section flex flex-col justify-between gap-4">
          <div className="space-y-3">
            <div className="flex items-center justify-between gap-2">
              <div className="flex flex-wrap items-center gap-2">
                <h2 className="section-title">运行观察</h2>
                {envBadgeLabel && (
                  <Badge variant="outline" className="font-mono text-xs">
                    {envBadgeLabel}
                  </Badge>
                )}
                {(activeDeployment || deployments.length > 0) && (
                  <Badge variant="outline" className="font-mono text-xs">
                    {activeDeployment?.name || activeDeploymentName}
                  </Badge>
                )}
                {deployments.length > 1 && (
                  <Link
                    to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                    params={params}
                    search={contextSearch as never}
                    className="inline-flex"
                    aria-label={`查看全部 ${deployments.length} 个部署实例`}
                  >
                    <Badge variant="secondary">共 {deployments.length} 个部署</Badge>
                  </Link>
                )}
              </div>
              <HelpTip content="来自 worker 上报的实时运行事实；状态未知或失联不等于停止或健康。" />
            </div>
            {can(app, "runtime:read") ? (
              <QueryState query={runtime}>
                {status ? (
                  <div className="space-y-2">
                    <StatusFromMeta meta={runtimeStateMeta(status.observedState)} />
                    <p className="text-xs text-muted-foreground">
                      采集于 <RelativeTime value={status.lastObservedAt} fallback="尚无样本" clampFuture />
                    </p>
                    <p className="text-xs text-muted-foreground">
                      服务版本：
                      {status.servingReleaseId ? (
                        <CopyableValue
                          value={status.servingReleaseId}
                          display={prefixedIdDisplay("发布", status.servingReleaseId)}
                          label="服务版本 ID"
                          head={10}
                          tail={4}
                        />
                      ) : (
                        <span>无已确认版本</span>
                      )}
                    </p>
                    {status.generation !== status.observedGeneration && (
                      <p className="text-xs text-warning">观察代次尚未追上最新意图。</p>
                    )}
                  </div>
                ) : (
                  <p className="text-sm text-muted-foreground">服务端未返回运行观察。</p>
                )}
              </QueryState>
            ) : (
              <p className="text-sm text-muted-foreground">无运行查看权限。</p>
            )}
          </div>
          {can(app, "runtime:read") && (
            <div className="border-t pt-3">
              <Link
                className="text-link inline-flex items-center gap-1 text-xs font-medium"
                to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                params={params}
                search={contextSearch as never}
              >
                查看日志与监控
                <ArrowRight className="size-3.5" />
              </Link>
            </div>
          )}
        </section>
      </div>

      {showConnection && (
        <ConnectionCard
          key={`${app.id}:${activeEnvironmentId}:${activeDeploymentName}`}
          app={app}
          activeEnvironment={activeEnvironment}
          activeEnvironmentId={activeEnvironmentId}
          activeDeployment={activeDeployment}
          activeDeploymentName={activeDeploymentName}
          envLoading={envLoading}
          deployLoading={deployLoading}
          params={params}
          contextSearch={contextSearch}
        />
      )}

      {/* 底部双栏：左 2/3 快速交付/观测引导，右 1/3 应用元信息 */}
      <div className="grid items-start gap-4 lg:grid-cols-3">
        <section className="section space-y-4 lg:col-span-2">
          <div className="flex items-center justify-between gap-2">
            <h2 className="section-title">
              {isDeployed
                ? "快速操作与运行观测"
                : isImageApp
                  ? "快速上手：部署 OCI 镜像到此应用"
                  : isTemplateApp
                    ? "快速上手：管理模板应用"
                    : "快速上手：把源码部署到此应用"}
            </h2>
            {!isDeployed && <Badge variant="secondary">冷启动引导</Badge>}
          </div>

          {!isDeployed ? (
            isImageApp ? (
              <div className="space-y-4">
                <p className="text-sm text-muted-foreground">
                  先在运行配置中确认监听端口、持久卷与环境变量，再直接填写 OCI 镜像地址或选择私有仓库拉取上线，无需源码构建。
                </p>
                <div className="flex flex-wrap gap-2">
                  {can(app, "config:read") && (
                    <Button variant="outline" size="sm" asChild>
                      <Link
                        to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                        params={params}
                        search={contextSearch as never}
                      >
                        <SlidersHorizontal className="size-3.5" />
                        检查运行配置
                      </Link>
                    </Button>
                  )}
                  {!needsConfirmation && can(app, "deployment:write") && (
                    <Button size="sm" asChild>
                      <Link
                        to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                        params={params}
                        search={{ deploy: "open", ...contextSearch } as never}
                      >
                        <Rocket className="size-3.5" />
                        部署镜像
                      </Link>
                    </Button>
                  )}
                </div>
              </div>
            ) : isTemplateApp ? (
              status?.observedState === "NOT_DEPLOYED" && !latestRelease ? (
                latestConfigRev === 0n || !latestConfigConfirmed ? (
                  <div className="space-y-4">
                    <p className="text-sm text-muted-foreground">
                      当前部署实例尚未发布且运行配置尚未确认。请先保存并确认运行配置，再点击「部署新版本」选择模板版本完成首次部署。
                    </p>
                    <div className="flex flex-wrap gap-2">
                      {can(app, "config:read") && (
                        <Button size="sm" asChild>
                          <Link
                            to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                            params={params}
                            search={contextSearch as never}
                          >
                            <SlidersHorizontal className="size-3.5" />
                            前往确认运行配置
                          </Link>
                        </Button>
                      )}
                      {(can(app, "deployment:read") || can(app, "runtime:read")) && (
                        <Button variant="outline" size="sm" asChild>
                          <Link
                            to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                            params={params}
                            search={contextSearch as never}
                          >
                            <Activity className="size-3.5" />
                            查看部署与运行
                          </Link>
                        </Button>
                      )}
                    </div>
                  </div>
                ) : (
                  <div className="space-y-4">
                    <p className="text-sm text-muted-foreground">
                      当前部署实例已确认运行配置（v{latestConfigRev.toString()}），尚未发布。点击「部署新版本」可直接选择模板版本完成首次部署。
                    </p>
                    <div className="flex flex-wrap gap-2">
                      {can(app, "config:read") && (
                        <Button variant="outline" size="sm" asChild>
                          <Link
                            to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                            params={params}
                            search={contextSearch as never}
                          >
                            <SlidersHorizontal className="size-3.5" />
                            查看运行配置
                          </Link>
                        </Button>
                      )}
                      {can(app, "deployment:write") && (
                        <Button size="sm" asChild>
                          <Link
                            to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                            params={params}
                            search={{ deploy: "open", ...contextSearch } as never}
                          >
                            <Rocket className="size-3.5" />
                            部署新版本
                          </Link>
                        </Button>
                      )}
                    </div>
                  </div>
                )
              ) : (
                <div className="space-y-4">
                  <p className="text-sm text-muted-foreground">
                    模板已生成运行配置并提交部署。可在「部署与运行」中跟踪启动状态、日志与健康检查，并在上方连接信息卡查看访问凭据。
                  </p>
                  <div className="flex flex-wrap gap-2">
                    {can(app, "config:read") && (
                      <Button variant="outline" size="sm" asChild>
                        <Link
                          to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                          params={params}
                          search={contextSearch as never}
                        >
                          <SlidersHorizontal className="size-3.5" />
                          查看运行配置
                        </Link>
                      </Button>
                    )}
                    {(can(app, "deployment:read") || can(app, "runtime:read")) && (
                      <Button size="sm" asChild>
                        <Link
                          to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                          params={params}
                          search={contextSearch as never}
                        >
                          <Activity className="size-3.5" />
                          查看部署与日志
                        </Link>
                      </Button>
                    )}
                  </div>
                </div>
              )
            ) : (
              <div className="space-y-4">
                <p className="text-sm text-muted-foreground">
                  {needsConfirmation
                    ? "确认运行配置后，再执行下方部署命令。仅构建镜像可使用 yumme deploy --build-only。"
                    : "推荐使用 CLI 从本地代码目录一键打包构建并部署，也可以直接在控制台上传源码压缩包。"}
                </p>
                <div className="space-y-3 rounded-lg border bg-surface-subtle/60 p-3.5">
                  <div className="flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
                    <Terminal className="size-3.5" aria-hidden="true" />
                    命令行快速部署
                  </div>
                  <CliInstallCommandBlock />
                  <div className="space-y-1.5">
                    <div className="text-xs text-muted-foreground">
                      登录时请选择「读写」才能部署。使用个人令牌请查看「个人账户 → 令牌与授权 → 接入指南」。
                    </div>
                    <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-card px-3 py-2">
                      <code className="min-w-0 flex-1 break-all text-xs">{cliLogin}</code>
                      <CopyButton value={cliLogin} label="CLI 登录命令" />
                    </div>
                  </div>
                  <div className="space-y-1.5">
                    <div className="text-xs text-muted-foreground">绑定并部署当前目录</div>
                    <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-card px-3 py-2">
                      <code className="min-w-0 flex-1 break-all text-xs">{cliUse}</code>
                      <CopyButton value={cliUse} label="CLI 绑定命令" />
                    </div>
                    <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-card px-3 py-2">
                      <code className="min-w-0 flex-1 break-all text-xs">{cliDeploy}</code>
                      <CopyButton value={cliDeploy} label="CLI 部署命令" />
                    </div>
                  </div>
                </div>
                <div className="flex flex-wrap gap-2">
                  {can(app, "config:read") && (
                    <Button variant="outline" size="sm" asChild>
                      <Link
                        to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                        params={params}
                        search={contextSearch as never}
                      >
                        <SlidersHorizontal className="size-3.5" />
                        检查运行配置
                      </Link>
                    </Button>
                  )}
                  {can(app, "source:upload") && (
                    <Button variant="outline" size="sm" asChild>
                      <Link to="/w/$workspaceSlug/apps/$applicationSlug/builds/source" params={params}>
                        <UploadCloud className="size-3.5" />
                        网页上传源码
                      </Link>
                    </Button>
                  )}
                  {can(app, "build:write") && (
                    <Button size="sm" asChild>
                      <Link to="/w/$workspaceSlug/apps/$applicationSlug/builds/new" params={params}>
                        <Hammer className="size-3.5" />
                        创建构建
                      </Link>
                    </Button>
                  )}
                </div>
              </div>
            )
          ) : (
            <div className="grid gap-3 sm:grid-cols-3">
              <Link
                to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                params={params}
                search={contextSearch as never}
                className="group rounded-lg border bg-surface-subtle/40 p-4 transition-colors hover:border-border-strong hover:bg-surface-subtle/80"
              >
                <Activity className="size-4 text-muted-foreground group-hover:text-foreground" />
                <p className="mt-2.5 text-sm font-medium">实时日志与监控</p>
                <p className="mt-1 text-xs text-muted-foreground">查看容器输出、CPU/内存趋势与启停控制</p>
              </Link>
              <Link
                to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                params={params}
                search={contextSearch as never}
                className="group rounded-lg border bg-surface-subtle/40 p-4 transition-colors hover:border-border-strong hover:bg-surface-subtle/80"
              >
                <SlidersHorizontal className="size-4 text-muted-foreground group-hover:text-foreground" />
                <p className="mt-2.5 text-sm font-medium">调整运行配置</p>
                <p className="mt-1 text-xs text-muted-foreground">维护端口、环境变量、域名、探针与资源限额</p>
              </Link>
              <Link
                to="/w/$workspaceSlug/apps/$applicationSlug/deployments/releases"
                params={params}
                search={contextSearch as never}
                className="group rounded-lg border bg-surface-subtle/40 p-4 transition-colors hover:border-border-strong hover:bg-surface-subtle/80"
              >
                <Rocket className="size-4 text-muted-foreground group-hover:text-foreground" />
                <p className="mt-2.5 text-sm font-medium">发布与历史回滚</p>
                <p className="mt-1 text-xs text-muted-foreground">核对冻结版本、镜像摘要或一键回滚历史版本</p>
              </Link>
            </div>
          )}
        </section>

        <section className="section space-y-4">
          <h2 className="section-title">应用资料</h2>
          <dl className="space-y-3 text-sm">
            <div className="flex items-center justify-between gap-3">
              <dt className="text-xs text-muted-foreground">应用 ID</dt>
              <dd>
                <CopyableValue value={app.id} label="应用 ID" truncate={false} />
              </dd>
            </div>
            <div className="flex items-center justify-between gap-3">
              <dt className="text-xs text-muted-foreground">资源状态</dt>
              <dd>
                <StatusFromMeta meta={activeStatusMeta(app.status)} />
              </dd>
            </div>
            <div className="flex items-center justify-between gap-3">
              <dt className="text-xs text-muted-foreground">服务方式</dt>
              <dd className="text-xs font-medium">{runtimeTypeLabel(summary?.runtimeType)}</dd>
            </div>
            <div className="flex items-center justify-between gap-3">
              <dt className="text-xs text-muted-foreground">创建时间</dt>
              <dd className="text-xs text-muted-foreground">
                <RelativeTime value={app.createdAt} clampFuture />
              </dd>
            </div>
            <div className="flex items-center justify-between gap-3">
              <dt className="text-xs text-muted-foreground">资料版本</dt>
              <dd className="font-mono text-xs tabular-nums">v{app.revision.toString()}</dd>
            </div>
          </dl>
        </section>
      </div>
    </div>
  );
}

// Audited credential reveal dialog: fetches plaintext on open and clears secrets from state on close or slot change.
function RevealCredentialsDialog({
  app,
  environmentId,
  deploymentName,
  slotLabel,
}: {
  app: Application;
  environmentId: string;
  deploymentName: string;
  slotLabel: string;
}) {
  const [open, setOpen] = useState(false);
  const [revealed, setRevealed] = useState<ApplicationConnection>();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");

  const revealSeq = useRef(0);

  async function reveal() {
    const seq = ++revealSeq.current;
    setPending(true);
    setError("");
    try {
      const response = await platform.catalog.revealApplicationConnection({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId,
        deploymentName,
      });
      if (seq === revealSeq.current) setRevealed(response.connection);
    } catch (reason) {
      if (seq === revealSeq.current) setError(errorMessage(reason));
    } finally {
      if (seq === revealSeq.current) setPending(false);
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) void reveal();
        // Clear revealed secrets from state as soon as the dialog closes.
        else {
          revealSeq.current++;
          setRevealed(undefined);
          setError("");
          setPending(false);
        }
      }}
    >
      <DialogTrigger asChild>
        <Button variant="outline" size="sm">
          <Eye />
          查看连接凭据
        </Button>
      </DialogTrigger>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>「{app.name}」的连接凭据</DialogTitle>
          <DialogDescription>
            目标部署：{slotLabel}。以下为明文凭据，请勿外泄；本次查看已记录到空间审计日志。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          {error && <Notice tone="error">{error}</Notice>}
          {revealed ? (
            <>
              {revealed.connectionUrl && (
                <div className="space-y-1">
                  <p className="text-xs text-muted-foreground">完整连接串</p>
                  <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3 py-2">
                    <code className="min-w-0 break-all text-xs">{revealed.connectionUrl}</code>
                    <CopyButton value={revealed.connectionUrl} label="完整连接串" />
                  </div>
                </div>
              )}
              <dl className="space-y-2">
                {revealed.fields
                  .filter((field) => field.sensitive)
                  .map((field) => (
                    <div
                      key={field.name}
                      className="flex items-center justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3 py-2"
                    >
                      <div className="min-w-0">
                        <dt className="text-xs text-muted-foreground">{field.label || field.name}</dt>
                        <dd className="mt-0.5 min-w-0 break-all font-mono text-xs">{field.value}</dd>
                      </div>
                      {field.value && <CopyButton value={field.value} label={field.label || field.name} />}
                    </div>
                  ))}
              </dl>
            </>
          ) : (
            <div className="flex items-center gap-2 text-sm text-muted-foreground">
              {pending && <LoaderCircle className="size-4 animate-spin" aria-hidden="true" />}
              {pending ? "正在获取明文凭据…" : "正在加载…"}
            </div>
          )}
        </div>
      </DialogContent>
    </Dialog>
  );
}

// Connection & access info scoped to the active environment and deployment; unpublished slots show planned addresses only.
function ConnectionCard({
  app,
  activeEnvironment,
  activeEnvironmentId,
  activeDeployment,
  activeDeploymentName,
  envLoading,
  deployLoading,
  params,
  contextSearch,
}: {
  app: Application;
  activeEnvironment?: ApplicationEnvironment;
  activeEnvironmentId: string;
  activeDeployment?: ApplicationDeployment;
  activeDeploymentName: string;
  envLoading: boolean;
  deployLoading: boolean;
  params: { workspaceSlug: string; applicationSlug: string };
  contextSearch: { env?: string; deployment?: string };
}) {
  const connection = useRPC(
    CatalogService.method.getApplicationConnection,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: can(app, "runtime:read") && !envLoading && !deployLoading },
  );
  const conn = connection.data?.connection;
  if (envLoading || deployLoading || !conn) return null;
  if (app.deployMode !== "TEMPLATE" && conn.runtimeType !== "TCP" && !conn.extraPorts.length) return null;

  const isHttpRuntime = conn.runtimeType === "HTTP";
  const slotBadge = activeDeployment?.name || conn.deploymentName || activeDeploymentName;
  const slotLabel = activeDeployment
    ? `${activeDeployment.name} (${activeDeployment.slug})`
    : conn.deploymentName || activeDeploymentName;
  const envBadgeLabel = activeEnvironment
    ? `${activeEnvironment.environmentName} (${activeEnvironment.environmentSlug})`
    : "";
  const isNotDeployed = !conn.deployed;
  const canReveal = !isNotDeployed && can(app, "config:write") && conn.fields.some((field) => field.sensitive);
  const internal = conn.internalHost ? ((conn.servicePort ?? 0) > 0 ? `${conn.internalHost}:${conn.servicePort}` : conn.internalHost) : "";
  const short = conn.shortHost ? ((conn.servicePort ?? 0) > 0 ? `${conn.shortHost}:${conn.servicePort}` : conn.shortHost) : "";
  const needsConfigConfirm = conn.configRevision === 0n || !conn.configConfirmed;

  return (
    <section className="section space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-2">
          <h2 className="section-title">连接与访问信息</h2>
          {envBadgeLabel && (
            <Badge variant="outline" className="font-mono text-xs">
              {envBadgeLabel}
            </Badge>
          )}
          <Badge variant="outline" className="font-mono text-xs">
            {slotBadge}
          </Badge>
          {isNotDeployed && <Badge variant="secondary">尚未部署</Badge>}
        </div>
        <HelpTip content="集群内地址仅本空间内应用可访问；凭据默认脱敏展示，查看明文会记录到审计日志。" />
      </div>
      {isNotDeployed ? (
        <div className="space-y-3 rounded-lg border border-dashed bg-surface-subtle/40 p-4">
          <p className="text-sm text-muted-foreground">
            {conn.configRevision === 0n
              ? `当前部署实例「${slotLabel}」尚未保存运行配置且尚未发布，暂未生成可用的连接地址与凭据。`
              : !conn.configConfirmed
                ? `当前部署实例「${slotLabel}」尚未发布（当前运行配置 v${conn.configRevision.toString()} 为未确认草稿），首次发布后将生成可用的连接地址、连接串与凭据。`
                : `当前部署实例「${slotLabel}」已完成运行配置（v${conn.configRevision.toString()}）但尚未发布，首次发布后将生成可用的连接地址、连接串与凭据。`}
          </p>
          {(internal || short || (isHttpRuntime && conn.defaultDomain)) && (
            <dl className="grid gap-3 text-sm sm:grid-cols-2">
              {internal && (
                <div className="space-y-1">
                  <dt className="text-xs text-muted-foreground">预计集群内网地址</dt>
                  <dd className="break-all font-mono text-xs text-muted-foreground">{internal}</dd>
                </div>
              )}
              {short && (
                <div className="space-y-1">
                  <dt className="text-xs text-muted-foreground">预计同空间短域名</dt>
                  <dd className="break-all font-mono text-xs text-muted-foreground">{short}</dd>
                </div>
              )}
              {isHttpRuntime && conn.defaultDomain && (
                <div className="space-y-1">
                  <dt className="text-xs text-muted-foreground">预计默认访问地址</dt>
                  <dd className="break-all font-mono text-xs text-muted-foreground">{conn.defaultDomain}</dd>
                </div>
              )}
            </dl>
          )}
          <div className="flex flex-wrap gap-2">
            {needsConfigConfirm && can(app, "config:read") && (
              <Button size="sm" asChild>
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                  params={params}
                  search={contextSearch as never}
                >
                  <SlidersHorizontal className="size-3.5" />
                  前往确认运行配置
                </Link>
              </Button>
            )}
            {!needsConfigConfirm && can(app, "deployment:write") && (
              <Button size="sm" asChild>
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                  params={params}
                  search={{ deploy: "open", ...contextSearch } as never}
                >
                  <Rocket className="size-3.5" />
                  前往部署此实例
                </Link>
              </Button>
            )}
          </div>
        </div>
      ) : (
        <>
          <dl className="grid gap-3 text-sm sm:grid-cols-2">
            {internal && (conn.servicePort ?? 0) > 0 && (
              <div className="space-y-1">
                <dt className="text-xs text-muted-foreground">集群内网地址</dt>
                <dd className="flex items-center gap-1">
                  <code className="inline-code">{internal}</code>
                  <CopyButton value={internal} label="集群内网地址" />
                </dd>
              </div>
            )}
            {short && (conn.servicePort ?? 0) > 0 && (
              <div className="space-y-1">
                <dt className="text-xs text-muted-foreground">同空间短域名</dt>
                <dd className="flex items-center gap-1">
                  <code className="inline-code">{short}</code>
                  <CopyButton value={short} label="同空间短域名" />
                </dd>
              </div>
            )}
            {isHttpRuntime && conn.defaultDomain && (
              <div className="space-y-1">
                <dt className="text-xs text-muted-foreground">默认访问地址</dt>
                <dd className="flex items-center gap-1">
                  <code className="inline-code">{conn.defaultDomain}</code>
                  <CopyButton value={`https://${conn.defaultDomain}`} label="默认访问地址" />
                </dd>
              </div>
            )}
            {conn.extraPorts.length > 0 && (
              <div className="space-y-1">
                <dt className="text-xs text-muted-foreground">附加内网端口</dt>
                <dd className="flex flex-wrap gap-1.5">
                  {conn.extraPorts.map((port) => (
                    <Badge key={port.name} variant="outline" className="font-mono">
                      {port.name}: {port.port}
                    </Badge>
                  ))}
                </dd>
              </div>
            )}
          </dl>
          {conn.connectionUrl && (
            <div className="space-y-1.5">
              <p className="text-xs text-muted-foreground">
                {canReveal ? "连接串（凭据已脱敏，查看并复制明文请点击右侧按钮）" : "连接串（凭据已脱敏）"}
              </p>
              <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3 py-2">
                <code className="min-w-0 break-all text-xs">{conn.connectionUrl}</code>
                {canReveal && (
                  <RevealCredentialsDialog
                    app={app}
                    environmentId={activeEnvironmentId}
                    deploymentName={activeDeploymentName}
                    slotLabel={slotLabel}
                  />
                )}
              </div>
            </div>
          )}
          {conn.fields.filter((field) => !field.sensitive).length > 0 && (
            <dl className="grid gap-2 sm:grid-cols-2">
              {conn.fields
                .filter((field) => !field.sensitive)
                .map((field) => (
                  <div
                    key={field.name}
                    className="flex items-center justify-between gap-2 rounded-md border bg-surface-subtle/60 px-3 py-2"
                  >
                    <div className="min-w-0">
                      <dt className="text-xs text-muted-foreground">{field.label || field.name}</dt>
                      <dd className="mt-0.5 min-w-0 break-all font-mono text-xs">{field.value}</dd>
                    </div>
                    {field.value && <CopyButton value={field.value} label={field.label || field.name} />}
                  </div>
                ))}
            </dl>
          )}
          {canReveal && (
            <div className="flex flex-wrap items-center justify-between gap-2 border-t pt-3">
              <p className="text-xs text-muted-foreground">
                密码等敏感凭据已脱敏；查看并复制明文连接串会记录到空间审计日志。
              </p>
              {!conn.connectionUrl && (
                <RevealCredentialsDialog
                  app={app}
                  environmentId={activeEnvironmentId}
                  deploymentName={activeDeploymentName}
                  slotLabel={slotLabel}
                />
              )}
            </div>
          )}
        </>
      )}
    </section>
  );
}
