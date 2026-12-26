import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { RefreshCw } from "lucide-react";
import { InventoryService, type ClusterMachine } from "../gen/platform/v1/inventory_pb";
import { errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import { clusterMachineBuildRoleMeta } from "../lib/status";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Switch } from "../components/ui/switch";
import { DataTable, Notice, QueryState } from "../components/console-kit";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge, StatusFromMeta } from "../components/status-badge";

// Manual concurrency ceiling mirrors the server-side buildconcurrency cap (1-32).
const MANUAL_CONCURRENCY_MAX = 32;

type BuildConfigDraft = {
  machine: ClusterMachine;
  role: string;
  mode: string;
  manual: string;
  error: string;
};

function formatNodeCapacity(cpuMillis: bigint, memoryMib: bigint): string {
  const parts: string[] = [];
  if (cpuMillis > 0n) {
    const cores = Number(cpuMillis) / 1000;
    parts.push(`${Number.isInteger(cores) ? cores : cores.toFixed(1)}C`);
  }
  if (memoryMib > 0n) {
    const gib = Number(memoryMib) / 1024;
    parts.push(gib >= 1 ? `${gib >= 10 ? gib.toFixed(0) : gib.toFixed(1)} GiB` : `${memoryMib.toString()} MiB`);
  }
  return parts.length > 0 ? parts.join(" / ") : "—";
}

// Formats a byte count for cache prune feedback, using binary units (1 KB = 1024 B).
function formatBytes(bytes: bigint): string {
  if (bytes <= 0n) return "0 B";
  const units = ["B", "KB", "MB", "GB", "TB"];
  let value = Number(bytes);
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit += 1;
  }
  // Trim the trailing ".0" so whole values read as "1 MB" instead of "1.0 MB".
  const text = unit === 0 ? String(value) : value.toFixed(1).replace(/\.0$/, "");
  return `${text} ${units[unit]}`;
}

// Returns the parsed manual concurrency, or -1 when the value is not an integer in [1, 32].
function parseManualConcurrency(value: string): number {
  if (!/^\d+$/.test(value.trim())) return -1;
  const parsed = Number(value.trim());
  return parsed >= 1 && parsed <= MANUAL_CONCURRENCY_MAX ? parsed : -1;
}

export function ClusterMachines() {
  const query = useRPC(InventoryService.method.listClusterMachines, {}, { refetchInterval: 15000 });
  const client = useQueryClient();
  const [draft, setDraft] = useState<BuildConfigDraft>();
  const [submitting, setSubmitting] = useState(false);
  // Target of the prune dialog: undefined = closed, "" = all ready BuildKit nodes,
  // otherwise the machine name from the per-row action.
  const [pruneTarget, setPruneTarget] = useState<string>();
  const [pruneAll, setPruneAll] = useState(false);
  const [pruneSubmitting, setPruneSubmitting] = useState(false);
  const anyBuildkitReady = (query.data?.machines ?? []).some((node) => node.buildkitReady);

  function openBuildConfig(node: ClusterMachine) {
    setDraft({
      machine: node,
      role: node.buildRole || "NONE",
      // Manual mode only when an override is actually stored; otherwise keep AUTO.
      mode: node.buildConcurrencyOverride > 0 ? "MANUAL" : "AUTO",
      manual: String(
        node.buildConcurrencyOverride > 0 ? node.buildConcurrencyOverride : node.recommendedBuildConcurrency || 1,
      ),
      error: "",
    });
  }

  async function submitBuildConfig() {
    if (!draft || submitting) return;
    const manual = draft.role !== "NONE" && draft.mode === "MANUAL";
    let manualConcurrency = 0;
    if (manual) {
      const parsed = parseManualConcurrency(draft.manual);
      if (parsed < 0) {
        const message = `并发度需为 1～${MANUAL_CONCURRENCY_MAX} 的整数。`;
        setDraft({ ...draft, error: message });
        toast.error(message);
        return;
      }
      manualConcurrency = parsed;
    }
    setSubmitting(true);
    try {
      await platform.inventory.configureClusterMachineBuild({
        machineName: draft.machine.name,
        buildRole: draft.role,
        // Role NONE ignores concurrency; the server only accepts AUTO there.
        concurrencyMode: manual ? "MANUAL" : "AUTO",
        manualConcurrency,
      });
      toast.success(`已保存「${draft.machine.name}」的构建配置`);
      setDraft(undefined);
      await invalidateMethods(client, ["ListClusterMachines", "ListClusters"]);
    } catch (reason) {
      const message = errorMessage(reason);
      setDraft((current) => (current ? { ...current, error: message } : current));
      toast.error(message);
    } finally {
      setSubmitting(false);
    }
  }

  // Opens the prune confirmation dialog; target "" means all ready BuildKit nodes.
  function openPrune(target: string) {
    setPruneAll(false);
    setPruneTarget(target);
  }

  // Runs the BuildKit cache prune for the dialog target and reports the
  // reclaimed space; partial failures stay visible without masking successes.
  async function submitPruneCache() {
    if (pruneTarget === undefined || pruneSubmitting) return;
    setPruneSubmitting(true);
    try {
      const response = await platform.inventory.pruneBuildCache({ machineName: pruneTarget, all: pruneAll });
      const succeeded = response.results.filter((target) => target.ok);
      const failed = response.results.filter((target) => !target.ok);
      toast.success(`缓存清理完成：${succeeded.length} 个构建节点成功，共释放 ${formatBytes(response.totalReclaimedBytes)}`);
      if (failed.length > 0) {
        toast.warning(
          `有 ${failed.length} 个构建节点清理失败：${failed
            .map((target) => `${target.machineName}（${target.message || "原因未知"}）`)
            .join("、")}`,
        );
      }
      setPruneTarget(undefined);
    } catch (reason) {
      toast.error(errorMessage(reason));
    } finally {
      setPruneSubmitting(false);
    }
  }

  return (
    <section className="section space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="section-title">集群节点</h3>
          {query.data?.observedAt && (
            <p className="mt-0.5 text-xs text-muted-foreground">
              worker 最近上报于 <RelativeTime value={query.data.observedAt} />
            </p>
          )}
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Button size="sm" variant="outline" disabled={!anyBuildkitReady} onClick={() => openPrune("")}>
            清理全部构建缓存
          </Button>
          <Button size="sm" variant="outline" disabled={query.isFetching} onClick={() => void query.refetch()}>
            <RefreshCw className={query.isFetching ? "animate-spin" : ""} />
            刷新机器清单
          </Button>
        </div>
      </div>
      <QueryState query={query} fallback={<TableSkeleton rows={2} cols={6} />}>
        {query.data?.reason ? (
          <Notice>
            {query.data.reason.replace(/平台运行节点/g, "集群").replace("请先配置集群。", "请先在上方登记集群并完成 worker 注册连接。")}
          </Notice>
        ) : (
          <>
            {query.data?.truncated && <Notice tone="warning">集群节点超过单次上报上限，当前显示前 256 台。</Notice>}
            <DataTable
              rows={query.data?.machines ?? []}
              label="集群节点清单"
              columns={[
                { id: "name", title: "机器", cell: (node) => <span className="break-all font-medium">{node.name}</span> },
                { id: "platform", title: "系统与架构", cell: (node) => <code className="inline-code">{node.os}/{node.arch}</code> },
                { id: "capacity", title: "规格", cell: (node) => <span className="tabular-nums text-xs">{formatNodeCapacity(node.cpuMillis, node.memoryMib)}</span> },
                { id: "kubelet", title: "Kubelet 版本", cell: (node) => <span className="tabular-nums text-xs">{node.kubeletVersion || "—"}</span> },
                {
                  id: "ready",
                  title: "就绪状态",
                  cell: (node) => <StatusBadge label={node.ready ? "就绪" : "未就绪"} tone={node.ready ? "success" : "warning"} />,
                },
                {
                  id: "schedule",
                  title: "调度状态",
                  cell: (node) => (
                    <StatusBadge
                      label={node.schedulable ? "可调度" : "已封锁"}
                      tone={node.schedulable ? "success" : "warning"}
                    />
                  ),
                },
                {
                  id: "buildRole",
                  title: "构建角色",
                  cell: (node) => {
                    const participates = node.buildRole !== "NONE";
                    return (
                      <div className="space-y-1.5">
                        <StatusFromMeta meta={clusterMachineBuildRoleMeta(node.buildRole)} />
                        {participates && (
                          <StatusBadge
                            label={node.buildkitReady ? "BuildKit 就绪" : "BuildKit 启动中"}
                            tone={node.buildkitReady ? "success" : "info"}
                            pulse={!node.buildkitReady}
                          />
                        )}
                      </div>
                    );
                  },
                },
                {
                  id: "buildConcurrency",
                  title: "构建并发",
                  cell: (node) => {
                    if (node.buildRole === "NONE") return <span className="text-xs text-muted-foreground">—</span>;
                    const manual = node.buildConcurrencyOverride > 0;
                    return (
                      <div className="space-y-1">
                        <div className="flex flex-wrap items-center gap-1.5 text-xs">
                          <span className="font-medium tabular-nums">{node.activeBuilds}/{node.effectiveBuildConcurrency}</span>
                          <Badge variant="outline" className="font-normal">{manual ? "手动" : "自动"}</Badge>
                        </div>
                        {manual && (
                          <p className="text-[11px] text-muted-foreground">平台建议并发 {node.recommendedBuildConcurrency}</p>
                        )}
                      </div>
                    );
                  },
                },
                {
                  id: "buildConfig",
                  title: "操作",
                  cell: (node) => (
                    <div className="flex flex-wrap gap-1.5">
                      <Button variant="outline" size="sm" onClick={() => openBuildConfig(node)}>
                        配置构建
                      </Button>
                      {node.buildkitReady && (
                        <Button variant="outline" size="sm" onClick={() => openPrune(node.name)}>
                          清理缓存
                        </Button>
                      )}
                    </div>
                  ),
                },
              ]}
            />
          </>
        )}
      </QueryState>

      <Dialog open={draft !== undefined} onOpenChange={(open) => !open && setDraft(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-md">
          <DialogHeader>
            <DialogTitle>配置构建节点 · {draft?.machine.name}</DialogTitle>
            <DialogDescription>
              构建角色决定该机器是否参与镜像构建；并发变更推送给 worker 后，在其下次心跳生效。
            </DialogDescription>
          </DialogHeader>
          {draft && (
            <BuildConfigFields
              draft={draft}
              submitting={submitting}
              onChange={setDraft}
              onCancel={() => setDraft(undefined)}
              onSubmit={() => void submitBuildConfig()}
            />
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={pruneTarget !== undefined} onOpenChange={(open) => !open && setPruneTarget(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-md">
          <DialogHeader>
            <DialogTitle>清理构建缓存 · {pruneTarget === "" ? "全部就绪构建节点" : pruneTarget}</DialogTitle>
            <DialogDescription>
              通过 buildctl prune 释放不再被引用的 BuildKit 层缓存，不会中断正在运行的应用。
            </DialogDescription>
          </DialogHeader>
          <div className="space-y-4">
            <label className="flex cursor-pointer items-start gap-2.5 text-sm">
              <Switch
                checked={pruneAll}
                onCheckedChange={setPruneAll}
                aria-label="彻底清理全部未使用缓存（--all）"
                className="mt-0.5"
              />
              <span className="min-w-0">
                <span className="font-medium">彻底清理全部未使用缓存（--all）</span>
                <span className="mt-0.5 block text-xs leading-relaxed text-muted-foreground">
                  默认关闭；开启后将清空所有未被当前构建占用的缓存层，下次构建会重新拉取基础层。
                </span>
              </span>
            </label>
            <DialogFooter className="gap-2">
              <Button variant="outline" disabled={pruneSubmitting} onClick={() => setPruneTarget(undefined)}>
                取消
              </Button>
              <Button disabled={pruneSubmitting} onClick={() => void submitPruneCache()}>
                {pruneSubmitting ? "正在清理…" : "确认清理"}
              </Button>
            </DialogFooter>
          </div>
        </DialogContent>
      </Dialog>
    </section>
  );
}

// Form body of the build configuration dialog; kept separate from the page
// component so state wiring stays readable.
function BuildConfigFields({
  draft,
  submitting,
  onChange,
  onCancel,
  onSubmit,
}: {
  draft: BuildConfigDraft;
  submitting: boolean;
  onChange: (next: BuildConfigDraft) => void;
  onCancel: () => void;
  onSubmit: () => void;
}) {
  const [manualTouched, setManualTouched] = useState(false);
  const manualInvalid = draft.role !== "NONE" && draft.mode === "MANUAL" && parseManualConcurrency(draft.manual) < 0;
  const showManualError = manualInvalid && manualTouched;
  return (
    <div className="space-y-4">
      <div className="space-y-1.5">
        <Label htmlFor="build-role">构建角色</Label>
        <Select value={draft.role} onValueChange={(role) => onChange({ ...draft, role, error: "" })}>
          <SelectTrigger id="build-role" aria-label="构建角色">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="NONE">仅运行应用（不参与构建）</SelectItem>
            <SelectItem value="SHARED">混合节点（运行应用并参与构建）</SelectItem>
            <SelectItem value="DEDICATED">专用构建节点（加污点隔离，仅跑构建）</SelectItem>
          </SelectContent>
        </Select>
      </div>
      {draft.role !== "NONE" && (
        <>
          <div className="space-y-1.5">
            <Label htmlFor="build-concurrency-mode">并发模式</Label>
            <Select value={draft.mode} onValueChange={(mode) => onChange({ ...draft, mode, error: "" })}>
              <SelectTrigger id="build-concurrency-mode" aria-label="并发模式">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="AUTO">
                  自动推算（推荐：{draft.machine.recommendedBuildConcurrency || 1} 并发）
                </SelectItem>
                <SelectItem value="MANUAL">手动指定并发度</SelectItem>
              </SelectContent>
            </Select>
          </div>
          {draft.mode === "MANUAL" && (
            <div className="space-y-1.5">
              <div className="flex items-center gap-0.5">
                <Label htmlFor="build-manual-concurrency">构建并发度</Label>
                <span className="text-sm leading-none text-destructive" aria-hidden="true">
                  *
                </span>
              </div>
              <Input
                id="build-manual-concurrency"
                type="number"
                min={1}
                max={MANUAL_CONCURRENCY_MAX}
                value={draft.manual}
                aria-required="true"
                aria-invalid={showManualError}
                aria-describedby="build-manual-concurrency-hint"
                onBlur={() => setManualTouched(true)}
                onChange={(event) =>
                  onChange({
                    ...draft,
                    manual: event.target.value,
                    error: "",
                  })
                }
              />
              {showManualError ? (
                <p id="build-manual-concurrency-hint" role="alert" className="text-xs text-destructive">
                  请输入 1～{MANUAL_CONCURRENCY_MAX} 的整数（留空或超出范围均无法保存）；如需自动推荐请切回「自动推算」。
                </p>
              ) : (
                <p id="build-manual-concurrency-hint" className="text-xs text-muted-foreground">
                  1～{MANUAL_CONCURRENCY_MAX} 的整数；手动并发会覆盖平台按机器规格推算的建议值。
                </p>
              )}
            </div>
          )}
        </>
      )}
      {draft.error && <Notice tone="error">{draft.error}</Notice>}
      <DialogFooter className="gap-2">
        <Button variant="outline" disabled={submitting} onClick={onCancel}>
          取消
        </Button>
        <Button disabled={submitting || manualInvalid} onClick={onSubmit}>
          {submitting ? "正在保存…" : "保存构建配置"}
        </Button>
      </DialogFooter>
    </div>
  );
}
