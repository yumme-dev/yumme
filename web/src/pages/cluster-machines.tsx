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
      await invalidateMethods(client, ["ListClusterMachines", "ListNodes"]);
    } catch (reason) {
      const message = errorMessage(reason);
      setDraft((current) => (current ? { ...current, error: message } : current));
      toast.error(message);
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <section className="section space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="section-title">集群机器</h3>
          {query.data?.observedAt && (
            <p className="mt-0.5 text-xs text-muted-foreground">
              worker 最近上报于 <RelativeTime value={query.data.observedAt} />
            </p>
          )}
        </div>
        <Button size="sm" variant="outline" disabled={query.isFetching} onClick={() => void query.refetch()}>
          <RefreshCw className={query.isFetching ? "animate-spin" : ""} />
          刷新机器清单
        </Button>
      </div>
      <QueryState query={query} fallback={<TableSkeleton rows={2} cols={6} />}>
        {query.data?.reason ? (
          <Notice>{query.data.reason}</Notice>
        ) : (
          <>
            {query.data?.truncated && <Notice tone="warning">集群机器超过单次上报上限，当前显示前 256 台。</Notice>}
            <DataTable
              rows={query.data?.machines ?? []}
              label="集群机器清单"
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
                    <Button variant="outline" size="sm" onClick={() => openBuildConfig(node)}>
                      配置构建
                    </Button>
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
  const manualInvalid = draft.role !== "NONE" && draft.mode === "MANUAL" && parseManualConcurrency(draft.manual) < 0;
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
              <Label htmlFor="build-manual-concurrency">构建并发度</Label>
              <Input
                id="build-manual-concurrency"
                type="number"
                min={1}
                max={MANUAL_CONCURRENCY_MAX}
                value={draft.manual}
                aria-invalid={manualInvalid}
                onChange={(event) =>
                  onChange({
                    ...draft,
                    manual: event.target.value,
                    error: "",
                  })
                }
              />
              <p className="text-xs text-muted-foreground">
                1～{MANUAL_CONCURRENCY_MAX} 的整数；手动并发会覆盖平台按机器规格推算的建议值。
              </p>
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
