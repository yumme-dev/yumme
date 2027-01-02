import { useMemo, useState } from "react";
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
import { DataTable, Empty, Notice, QueryState } from "../components/console-kit";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge } from "../components/status-badge";
import type { StatusTone } from "../lib/status";
import { errorMessage, platform } from "../lib/platform";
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

function componentStatusMeta(item: SystemComponent): { label: string; tone: StatusTone } {
  if (item.phase === "Succeeded") return { label: "已完成", tone: "neutral" };
  if (item.ready && item.phase === "Running") return { label: "就绪", tone: "success" };
  if (item.phase === "Running" || item.phase === "Pending") return { label: item.phase === "Pending" ? "启动中" : "未就绪", tone: "warning" };
  return { label: item.phase || "异常", tone: "danger" };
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
  const [selected, setSelected] = useState<SystemComponent | null>(null);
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
  const summary = useMemo(() => {
    const running = components.filter((c) => c.phase !== "Succeeded");
    const readyCount = running.filter((c) => c.ready).length;
    const totalRestarts = components.reduce((acc, c) => acc + c.restarts, 0);
    return { total: components.length, runningTotal: running.length, readyCount, totalRestarts };
  }, [components]);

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
              <p className="mt-1 text-xs text-muted-foreground">
                worker 最近上报于 <RelativeTime value={query.data.observedAt} clampFuture />
              </p>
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
          </div>
          <div className="rounded-lg border border-border bg-card p-3">
            <div className="text-xs text-muted-foreground">全部观测对象</div>
            <div className="mt-1 text-lg font-semibold tabular-nums text-foreground">{summary.total}</div>
          </div>
          <div className="rounded-lg border border-border bg-card p-3">
            <div className="text-xs text-muted-foreground">累计重启次数</div>
            <div className="mt-1 text-lg font-semibold tabular-nums text-foreground">{summary.totalRestarts}</div>
          </div>
          <div className="rounded-lg border border-border bg-card p-3">
            <div className="text-xs text-muted-foreground">观测范围</div>
            <div className="mt-1 flex items-center gap-1.5 text-sm font-medium text-foreground">
              <Activity className="size-4 text-muted-foreground" />
              只读 · 零密钥暴露
            </div>
          </div>
        </div>

        <QueryState query={query} fallback={<TableSkeleton rows={6} cols={6} />}>
          {query.data?.reason ? (
            <div className="space-y-3">
              <Notice>{normalizeClusterReason(query.data.reason)}</Notice>
              <div>
                <Button variant="outline" size="sm" asChild>
                  <Link to="/platform/clusters">前往集群管理 →</Link>
                </Button>
              </div>
            </div>
          ) : components.length === 0 ? (
            <Empty
              title="未发现平台系统组件"
              description="当前执行集群的 yumme-system 命名空间暂无运行中的 Pod（控制面外迁或尚未容器化部署时属正常情况）。"
            >
              <Button variant="outline" size="sm" asChild>
                <Link to="/platform/clusters">前往集群管理 →</Link>
              </Button>
            </Empty>
          ) : (
            <>
              {query.data?.truncated && (
                <Notice tone="warning">系统组件 Pod 超过单次上报上限，当前显示前 64 个。</Notice>
              )}
              <DataTable
                rows={components}
                label="系统组件运行状态列表"
                columns={[
                  {
                    id: "component",
                    title: "组件",
                    cell: (item) => (
                      <div className="min-w-0">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <span className="font-medium text-foreground">{item.name}</span>
                          <Badge variant="outline" className="text-[11px]">
                            {item.namespace}
                          </Badge>
                        </div>
                        <div className="mt-0.5 text-xs text-muted-foreground">
                          {COMPONENT_ROLES[item.name] ?? item.podName}
                        </div>
                      </div>
                    ),
                  },
                  {
                    id: "image",
                    title: "镜像版本",
                    cell: (item) => (
                      <div className="min-w-0">
                        <code className="inline-code" title={item.image}>
                          {shortImageTag(item.image)}
                        </code>
                        <div className="mt-0.5 truncate text-xs text-muted-foreground" title={item.podName}>
                          {item.podName}
                        </div>
                      </div>
                    ),
                  },
                  {
                    id: "status",
                    title: "状态",
                    cell: (item) => {
                      const meta = componentStatusMeta(item);
                      return <StatusBadge label={meta.label} tone={meta.tone} />;
                    },
                  },
                  {
                    id: "restarts",
                    title: "重启",
                    cell: (item) =>
                      item.restarts > 0 ? (
                        <StatusBadge label={`${item.restarts} 次`} tone="warning" />
                      ) : (
                        <span className="tabular-nums text-xs text-muted-foreground">0</span>
                      ),
                  },
                  {
                    id: "node",
                    title: "节点与启动时间",
                    cell: (item) => (
                      <div className="text-xs">
                        <div className="font-medium text-foreground">{item.nodeName || "—"}</div>
                        <div className="text-muted-foreground">
                          {item.startedAt ? <RelativeTime value={item.startedAt} /> : "—"}
                        </div>
                      </div>
                    ),
                  },
                  {
                    id: "actions",
                    title: "操作",
                    cell: (item) => (
                      <Button size="sm" variant="outline" onClick={() => setSelected(item)}>
                        <ScrollText />
                        查看日志
                      </Button>
                    ),
                  },
                ]}
              />
            </>
          )}
        </QueryState>
      </section>

      <SystemLogDialog component={selected} onOpenChange={(open) => !open && setSelected(null)} />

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
  component,
  onOpenChange,
}: {
  component: SystemComponent | null;
  onOpenChange: (open: boolean) => void;
}) {
  const [tailLines, setTailLines] = useState("200");
  const [previous, setPrevious] = useState(false);
  const [filter, setFilter] = useState("");

  const logQuery = useRPC(
    InventoryService.method.readSystemComponentLogs,
    {
      namespace: component?.namespace ?? "",
      podName: component?.podName ?? "",
      container: component?.container ?? "",
      tailLines: Number(tailLines) || 200,
      previous,
    },
    { enabled: component !== null },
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
      open={component !== null}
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
          <DialogTitle>组件容器日志 · {component?.name ?? ""}</DialogTitle>
          <DialogDescription>
            {component
              ? `${component.namespace} / ${component.podName}${component.container ? ` (${component.container})` : ""}`
              : ""}
          </DialogDescription>
        </DialogHeader>

        <div className="flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-2">
            <Select value={tailLines} onValueChange={setTailLines}>
              <SelectTrigger className="w-28" aria-label="拉取行数">
                <SelectValue placeholder="尾部行数" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="100">最近 100 行</SelectItem>
                <SelectItem value="200">最近 200 行</SelectItem>
                <SelectItem value="500">最近 500 行</SelectItem>
                <SelectItem value="1000">最近 1000 行</SelectItem>
              </SelectContent>
            </Select>

            <label className="flex cursor-pointer items-center gap-2 rounded-md border border-border px-2.5 py-1.5 text-xs text-foreground">
              <Switch checked={previous} onCheckedChange={setPrevious} aria-label="查看上次退出容器日志" />
              <span>上次退出日志</span>
            </label>

            <div className="relative w-48">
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

          <div className="flex items-center gap-2">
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
