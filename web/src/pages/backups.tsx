import { useEffect, useState } from "react";
import { Link, useBlocker, useParams } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import { Download, LoaderCircle, Plus, RefreshCw } from "lucide-react";
import { toast } from "sonner";
import { BackupService, type BackupPolicy, type BackupRecord, type RestoreRecord } from "../gen/platform/v1/backup_pb";
import { StorageTargetService, type StorageTargetSummary } from "../gen/platform/v1/storage_target_pb";
import type { Application } from "../gen/platform/v1/resources_pb";
import { Button } from "../components/ui/button";
import { Badge } from "../components/ui/badge";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Switch } from "../components/ui/switch";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { ConfirmAction, DataTable, Empty, Heading, Loading, Notice, QueryState } from "../components/console-kit";
import { RelativeTime } from "../components/relative-time";
import { StatusBadge } from "../components/status-badge";
import { TableSkeleton } from "../components/skeletons";
import type { StatusTone } from "../lib/status";
import { formatBytes, shortValue } from "../lib/format";
import { can, errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import { useApplication, useApplicationDeployment, useApplicationEnvironment, useWorkspace } from "./workspaces";

// Backup engines are fixed by the template catalog (catalog.BackupSpec): POSTGRES / MYSQL / REDIS.
const engineLabels: Record<string, string> = { POSTGRES: "PostgreSQL", MYSQL: "MySQL", REDIS: "Redis" };
const engineLabel = (engine: string) => engineLabels[engine] ?? engine;

const triggerLabels: Record<string, string> = { SCHEDULED: "定时", MANUAL: "手动" };
const triggerLabel = (triggerType: string) => triggerLabels[triggerType] ?? triggerType;

type StateMeta = { label: string; tone: StatusTone; pulse?: boolean };
const backupStateMeta: Record<string, StateMeta> = {
  QUEUED: { label: "排队中", tone: "info", pulse: true },
  RUNNING: { label: "备份中", tone: "info", pulse: true },
  SUCCEEDED: { label: "成功", tone: "success" },
  FAILED: { label: "失败", tone: "danger" },
  DELETING: { label: "删除中", tone: "warning", pulse: true },
};
const restoreStateMeta: Record<string, StateMeta> = {
  QUEUED: { label: "排队中", tone: "info", pulse: true },
  RUNNING: { label: "恢复中", tone: "info", pulse: true },
  SUCCEEDED: { label: "成功", tone: "success" },
  FAILED: { label: "失败", tone: "danger" },
};
function stateMeta(meta: Record<string, StateMeta>, state: string): StateMeta {
  return meta[state] ?? { label: state || "未知", tone: "neutral" };
}
const isActive = (state: string) => state === "QUEUED" || state === "RUNNING";

const cronPresets = [
  { value: "0 2 * * *", label: "每天凌晨 02:00 UTC" },
  { value: "0 */6 * * *", label: "每 6 小时" },
  { value: "0 */12 * * *", label: "每 12 小时" },
  { value: "0 3 * * 0", label: "每周日凌晨 03:00 UTC" },
  { value: "custom", label: "自定义 5 段 Cron" },
];

const ACTIVE_POLL_MS = 10_000;

export function BackupsPage() {
  const workspace = useWorkspace();
  const app = useApplication();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const { activeEnvironment, loading: loadingEnv } = useApplicationEnvironment();
  const { activeDeployment, loading: loadingDeployment } = useApplicationDeployment();
  const activeDeploymentId = activeDeployment?.id ?? "";
  const policyQuery = useRPC(
    BackupService.method.getBackupPolicy,
    { workspaceId: app.workspaceId, applicationId: app.id, deploymentId: activeDeploymentId },
    { enabled: Boolean(activeDeploymentId) && can(app, "runtime:read") },
  );
  const targetsQuery = useRPC(
    StorageTargetService.method.listAvailableStorageTargets,
    {},
    { enabled: Boolean(activeDeploymentId) && can(app, "runtime:read") },
  );
  const availableTargets: StorageTargetSummary[] = targetsQuery.data?.targets ?? [];

  if (!can(app, "runtime:read")) return <Notice>没有查看备份与恢复的权限。</Notice>;

  // The record sections below mount only for supported applications, which
  // also gates their list queries.
  const policy = policyQuery.data?.policy;
  const supported = policyQuery.data?.supported === true;

  return (
    <div className="stack">
      <Heading
        title="备份与恢复"
        description={`管理应用 ${app.name}（空间 ${workspace.name}${activeEnvironment ? ` · 环境 ${activeEnvironment.environmentName}` : ""}${activeDeployment ? ` · 部署 ${activeDeployment.slug}` : ""}）的数据库定时备份、备份下载与数据恢复。`}
      />
      {loadingEnv || loadingDeployment ? (
        <Loading />
      ) : !activeDeploymentId ? (
        <Notice>请先启用环境并选择部署。</Notice>
      ) : (
      <QueryState query={policyQuery}>
        {policyQuery.data && !policyQuery.data.supported ? (
          <div className="space-y-3">
            <Notice>
              {(() => {
                const reason = policyQuery.data.unsupportedReason?.trim() ?? "";
                if (!reason) return "当前应用不支持自动备份与恢复，仅 PostgreSQL、MySQL、Redis 数据库模板支持。";
                if (/PostgreSQL|MySQL|Redis/i.test(reason)) return `当前应用不支持自动备份与恢复：${reason}`;
                return `当前应用不支持自动备份与恢复，仅 PostgreSQL、MySQL、Redis 数据库模板支持（${reason}）。`;
              })()}
            </Notice>
            <div>
              <Button variant="outline" size="sm" asChild>
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug"
                  params={{ workspaceSlug, applicationSlug: app.name }}
                >
                  返回应用概览
                </Link>
              </Button>
            </div>
          </div>
        ) : (
          supported && (
            <>
              <PolicyCard
                key={`${activeDeploymentId}:${policy?.revision.toString() ?? "new"}`}
                application={app}
                deploymentId={activeDeploymentId}
                policy={policy}
                engine={policyQuery.data?.engine ?? ""}
                storageTargets={availableTargets}
              />
              <BackupRecordsSection
                key={activeDeploymentId}
                application={app}
                deploymentId={activeDeploymentId}
                defaultStorageTargetId={policy?.storageTargetId || "builtin"}
                defaultEncryptBackups={Boolean(policy?.encryptBackups)}
                storageTargets={availableTargets}
              />
              <RestoreRecordsSection key={activeDeploymentId} application={app} deploymentId={activeDeploymentId} />
            </>
          )
        )}
      </QueryState>
      )}
    </div>
  );
}

function targetDisplayLabel(target: StorageTargetSummary): string {
  const kind = target.isBuiltin ? "内置" : target.provider || "外部";
  return `${target.name}（${kind}）`;
}

function resolveTarget(storageTargets: StorageTargetSummary[], targetId: string): StorageTargetSummary | undefined {
  if (!targetId) return storageTargets.find((t) => t.isBuiltin || t.id === "builtin");
  return storageTargets.find((t) => t.id === targetId);
}

// Draft form for the schedule policy. Keyed by deployment and server revision in the parent so
// switching deployments or refetching a changed policy resets local edits.
function PolicyCard({
  application,
  deploymentId,
  policy,
  engine,
  storageTargets,
}: {
  application: Application;
  deploymentId: string;
  policy?: BackupPolicy;
  engine: string;
  storageTargets: StorageTargetSummary[];
}) {
  const client = useQueryClient();
  const initialCron = policy?.cronExpr || cronPresets[0].value;
  const initialRetention = String((policy?.retentionCount ?? 0) > 0 ? policy?.retentionCount : 7);
  const initialStorageTargetId = policy?.storageTargetId || "builtin";
  const initialEncryptBackups = Boolean(policy?.encryptBackups);
  const [enabled, setEnabled] = useState((policy?.enabled ?? false));
  const [cron, setCron] = useState(initialCron);
  const [retention, setRetention] = useState(initialRetention);
  const [storageTargetId, setStorageTargetId] = useState(initialStorageTargetId);
  const [encryptBackups, setEncryptBackups] = useState(initialEncryptBackups);
  const [saving, setSaving] = useState(false);
  const [justSaved, setJustSaved] = useState(false);
  const [error, setError] = useState("");
  const [fieldErrors, setFieldErrors] = useState<{ cron?: string; retention?: string }>({});
  const selectedTarget = resolveTarget(storageTargets, storageTargetId);
  const encryptionRequired = selectedTarget?.encryptionMode === "REQUIRED";
  const effectiveEncryptBackups = encryptionRequired ? true : encryptBackups;
  const dirty =
    !justSaved &&
    (enabled !== (policy?.enabled ?? false) ||
      cron !== initialCron ||
      retention !== initialRetention ||
      storageTargetId !== initialStorageTargetId ||
      effectiveEncryptBackups !== initialEncryptBackups);
  const navigation = useBlocker({ shouldBlockFn: () => dirty, enableBeforeUnload: dirty, withResolver: true });

  function validateCron(value: string): string | undefined {
    const trimmed = value.trim();
    if (!trimmed) return "请填写 Cron 表达式，例如 0 2 * * *（每天凌晨 02:00 UTC）。";
    const fields = trimmed.split(/\s+/);
    if (fields.length !== 5 || fields.some((field) => field.length === 0)) {
      return "Cron 表达式必须为 5 段格式（分 时 日 月 周，UTC），例如 0 2 * * *。";
    }
    return undefined;
  }

  function validateRetention(value: string): string | undefined {
    const trimmed = value.trim();
    if (!trimmed) return "请填写保留份数，支持 1～90 之间的整数。";
    if (!/^\d+$/.test(trimmed)) return "保留份数必须是 1～90 之间的整数，不能包含小数或符号。";
    const count = Number.parseInt(trimmed, 10);
    if (!Number.isInteger(count) || count < 1 || count > 90) {
      return "保留份数须在 1～90 之间，请调整后再保存。";
    }
    return undefined;
  }

  const cronError = validateCron(cron);
  const retentionError = validateRetention(retention);
  const cronValid = !cronError;
  const retentionValid = !retentionError;
  const retentionCount = Number.parseInt(retention.trim(), 10);
  const preset = cronPresets.find((item) => item.value === cron)?.value ?? "custom";

  async function save() {
    const nextCronError = validateCron(cron);
    const nextRetentionError = validateRetention(retention);
    if (nextCronError || nextRetentionError) {
      setFieldErrors({ cron: nextCronError, retention: nextRetentionError });
      return;
    }
    setSaving(true);
    setError("");
    setFieldErrors({});
    try {
      await platform.backups.saveBackupPolicy({
        workspaceId: application.workspaceId,
        applicationId: application.id,
        deploymentId,
        enabled,
        cronExpr: cron.trim(),
        retentionCount,
        expectedRevision: policy?.revision ?? 0n,
        storageTargetId: storageTargetId || "builtin",
        encryptBackups: effectiveEncryptBackups,
      });
      setJustSaved(true);
      toast.success("备份策略已保存。");
      await invalidateMethods(client, ["GetBackupPolicy"]);
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSaving(false);
    }
  }

  return (
    <section className="space-y-4 rounded-lg border bg-card p-5" aria-label="定时备份策略">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="section-title">定时备份策略</h2>
        <Badge variant="secondary">{engineLabel(policy?.engine || engine)}</Badge>
      </div>
      <div className="flex flex-wrap items-center gap-3">
        <Switch
          id="backup-policy-enabled"
          checked={enabled}
          onCheckedChange={(checked) => {
            setJustSaved(false);
            setEnabled(checked);
          }}
          disabled={saving}
        />
        <Label htmlFor="backup-policy-enabled">启用定时备份</Label>
      </div>
      <div className="grid gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <Label htmlFor="backup-cron-preset">备份频率</Label>
          <Select
            value={preset}
            onValueChange={(next) => {
              if (next !== "custom") {
                setJustSaved(false);
                setCron(next);
              }
            }}
          >
            <SelectTrigger id="backup-cron-preset">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {cronPresets.map((item) => (
                <SelectItem key={item.value} value={item.value}>
                  {item.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor="backup-cron">Cron 表达式</Label>
            <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
          </div>
          <Input
            id="backup-cron"
            aria-required="true"
            aria-invalid={Boolean(fieldErrors.cron)}
            className={fieldErrors.cron ? "border-destructive focus-visible:ring-destructive" : undefined}
            value={cron}
            onChange={(event) => {
              const next = event.target.value;
              setJustSaved(false);
              setCron(next);
              if (fieldErrors.cron) {
                setFieldErrors((prev) => ({ ...prev, cron: validateCron(next) }));
              }
            }}
            onBlur={() => setFieldErrors((prev) => ({ ...prev, cron: validateCron(cron) }))}
            autoComplete="off"
          />
          {fieldErrors.cron ? (
            <p role="alert" className="text-xs text-destructive">
              {fieldErrors.cron}
            </p>
          ) : (
            <p className="text-xs text-muted-foreground">5 段格式：分 时 日 月 周（UTC）。</p>
          )}
        </div>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor="backup-retention">保留份数</Label>
            <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
          </div>
          <Input
            id="backup-retention"
            type="number"
            min={1}
            max={90}
            aria-required="true"
            aria-invalid={Boolean(fieldErrors.retention)}
            className={fieldErrors.retention ? "border-destructive focus-visible:ring-destructive" : undefined}
            value={retention}
            onChange={(event) => {
              const next = event.target.value;
              setJustSaved(false);
              setRetention(next);
              if (fieldErrors.retention) {
                setFieldErrors((prev) => ({ ...prev, retention: validateRetention(next) }));
              }
            }}
            onBlur={() => setFieldErrors((prev) => ({ ...prev, retention: validateRetention(retention) }))}
          />
          {fieldErrors.retention ? (
            <p role="alert" className="text-xs text-destructive">
              {fieldErrors.retention}
            </p>
          ) : (
            <p className="text-xs text-muted-foreground">保留最近 1～90 份备份，超出上限自动清理。</p>
          )}
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="backup-storage-target">存储目标</Label>
          <Select
            value={storageTargetId}
            disabled={saving}
            onValueChange={(next) => {
              setJustSaved(false);
              setStorageTargetId(next);
              const nextTarget = resolveTarget(storageTargets, next);
              if (nextTarget?.encryptionMode === "REQUIRED") {
                setEncryptBackups(true);
              }
            }}
          >
            <SelectTrigger id="backup-storage-target">
              <SelectValue placeholder="选择备份存储目标" />
            </SelectTrigger>
            <SelectContent>
              {storageTargets.length > 0 ? (
                storageTargets.map((target) => (
                  <SelectItem key={target.id} value={target.id}>
                    {targetDisplayLabel(target)}
                    {target.encryptionMode === "REQUIRED" ? " · 强制加密" : ""}
                  </SelectItem>
                ))
              ) : (
                <SelectItem value="builtin">内置默认存储（内置）</SelectItem>
              )}
            </SelectContent>
          </Select>
        </div>
        <div className="flex items-start justify-between gap-3 rounded-md border bg-surface-subtle/40 px-3 py-2.5 sm:col-span-2">
          <div className="space-y-0.5">
            <Label htmlFor="backup-encrypt-switch" className="cursor-pointer font-medium">
              加密备份文件
            </Label>
            <p className="text-xs text-muted-foreground">
              {encryptionRequired
                ? "该存储目标强制要求加密备份（REQUIRED），已自动开启且不可关闭。"
                : "开启后备份在上传前进行服务端加密，未加密的历史备份不受影响。"}
            </p>
          </div>
          <Switch
            id="backup-encrypt-switch"
            checked={effectiveEncryptBackups}
            disabled={saving || encryptionRequired}
            onCheckedChange={(checked) => {
              if (encryptionRequired) return;
              setJustSaved(false);
              setEncryptBackups(checked);
            }}
          />
        </div>
      </div>
      <div className="flex flex-wrap gap-x-6 gap-y-1 text-sm text-muted-foreground">
        <span>
          下次执行 <RelativeTime value={policy?.nextRunAt} />
        </span>
        <span>
          上次检查 <RelativeTime value={policy?.lastEvaluatedAt} clampFuture />
        </span>
      </div>
      {error && <Notice tone="error">{error}</Notice>}
      <div>
        <Button
          onClick={() => void save()}
          disabled={!can(application, "runtime:write") || saving || !cronValid || !retentionValid}
        >
          {saving && <LoaderCircle className="animate-spin" />}
          保存策略
        </Button>
      </div>
      {navigation.status === "blocked" && (
        <Dialog open onOpenChange={(open) => !open && navigation.reset?.()}>
          <DialogContent className="w-[calc(100%-2rem)] sm:max-w-md">
            <DialogHeader>
              <DialogTitle>存在未保存的更改</DialogTitle>
              <DialogDescription>当前定时备份策略修改尚未保存，离开后这些更改将会丢失。</DialogDescription>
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
      )}
    </section>
  );
}

function BackupRecordsSection({
  application,
  deploymentId,
  defaultStorageTargetId,
  defaultEncryptBackups,
  storageTargets,
}: {
  application: Application;
  deploymentId: string;
  defaultStorageTargetId: string;
  defaultEncryptBackups: boolean;
  storageTargets: StorageTargetSummary[];
}) {
  const client = useQueryClient();
  const [manualOpen, setManualOpen] = useState(false);
  const [manualTargetId, setManualTargetId] = useState(defaultStorageTargetId || "builtin");
  const [manualEncrypt, setManualEncrypt] = useState(defaultEncryptBackups);
  const [creating, setCreating] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const [restoreTarget, setRestoreTarget] = useState<BackupRecord | null>(null);
  // Mirror the busy flag into state: react-query picks up the changed
  // refetchInterval on the re-render after QUEUED/RUNNING records appear.
  const [polling, setPolling] = useState(false);
  const query = useRPC(
    BackupService.method.listBackups,
    { workspaceId: application.workspaceId, applicationId: application.id, deploymentId, limit: 20 },
    { refetchInterval: polling ? ACTIVE_POLL_MS : false },
  );
  const backups = query.data?.backups ?? [];
  const anyActive = backups.some((backup) => isActive(backup.state));
  useEffect(() => {
    setPolling(anyActive);
  }, [anyActive]);

  const canWrite = can(application, "runtime:write");
  const selectedManualTarget = resolveTarget(storageTargets, manualTargetId);
  const manualEncryptionRequired = selectedManualTarget?.encryptionMode === "REQUIRED";
  const effectiveManualEncrypt = manualEncryptionRequired ? true : manualEncrypt;

  function openManualDialog() {
    const initialTarget = defaultStorageTargetId || "builtin";
    const resolved = resolveTarget(storageTargets, initialTarget);
    setManualTargetId(initialTarget);
    setManualEncrypt(resolved?.encryptionMode === "REQUIRED" ? true : defaultEncryptBackups);
    setManualOpen(true);
  }

  async function createBackup(targetId = defaultStorageTargetId || "builtin", encrypt?: boolean) {
    const resolved = resolveTarget(storageTargets, targetId);
    const shouldEncrypt = resolved?.encryptionMode === "REQUIRED" ? true : (encrypt ?? defaultEncryptBackups);
    setCreating(true);
    try {
      await platform.backups.createBackup({
        workspaceId: application.workspaceId,
        applicationId: application.id,
        deploymentId,
        storageTargetId: targetId,
        encryptBackups: shouldEncrypt,
      });
      toast.success("已创建备份任务，请稍候查看执行结果。");
      setManualOpen(false);
      await invalidateMethods(client, ["ListBackups"]);
    } catch (reason) {
      toast.error(errorMessage(reason));
    } finally {
      setCreating(false);
    }
  }

  async function deleteBackup(backup: BackupRecord) {
    await platform.backups.deleteBackup({
      workspaceId: application.workspaceId,
      applicationId: application.id,
      deploymentId,
      backupId: backup.id,
    });
    toast.success("备份已删除。");
    await invalidateMethods(client, ["ListBackups"]);
  }

  return (
    <section className="space-y-4" aria-label="备份记录">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <h2 className="section-title">备份记录</h2>
        <div className="flex flex-wrap items-center gap-2">
          <Button size="sm" disabled={!canWrite || creating} onClick={() => void createBackup()}>
            {creating ? <LoaderCircle className="animate-spin" /> : <Plus />}
            立即备份
          </Button>
          <Button variant="outline" size="sm" disabled={!canWrite || creating} onClick={openManualDialog}>
            指定目标备份
          </Button>
          <Button
            variant="outline"
            size="sm"
            disabled={refreshing}
            onClick={() => {
              setRefreshing(true);
              void query.refetch().finally(() => setRefreshing(false));
            }}
          >
            <RefreshCw className={refreshing ? "animate-spin" : undefined} />
            刷新
          </Button>
        </div>
      </div>
      <QueryState query={query} fallback={<TableSkeleton rows={3} cols={6} />}>
        {backups.length ? (
          <DataTable
            label="备份记录"
            rows={backups}
            columns={[
              {
                id: "id",
                title: "备份 ID / 触发方式",
                cell: (backup) => (
                  <div className="min-w-0 space-y-0.5">
                    <span className="block break-all font-mono text-xs">{backup.id}</span>
                    <span className="text-xs text-muted-foreground">{triggerLabel(backup.triggerType)}</span>
                  </div>
                ),
              },
              {
                id: "state",
                title: "状态",
                cell: (backup) => {
                  const meta = stateMeta(backupStateMeta, backup.state);
                  return <StatusBadge label={meta.label} tone={meta.tone} pulse={meta.pulse} />;
                },
              },
              {
                id: "storage",
                title: "存储目标 / 加密",
                cell: (backup) => (
                  <div className="min-w-0 space-y-1 text-xs">
                    <span className="block break-all font-medium">
                      {backup.storageTargetName || backup.storageTargetId || "内置默认存储"}
                    </span>
                    <Badge variant={backup.isEncrypted ? "success" : "outline"}>
                      {backup.isEncrypted ? "已加密" : "未加密"}
                    </Badge>
                  </div>
                ),
              },
              {
                id: "size",
                title: "大小 / 校验",
                cell: (backup) => (
                  <div className="min-w-0 space-y-0.5">
                    <span className="block whitespace-nowrap tabular-nums">{formatBytes(backup.sizeBytes)}</span>
                    {backup.sha256 && (
                      <span className="block break-all font-mono text-xs text-muted-foreground" title={backup.sha256}>
                        {shortValue(backup.sha256)}
                      </span>
                    )}
                  </div>
                ),
              },
              {
                id: "time",
                title: "时间",
                cell: (backup) => (
                  <div className="space-y-0.5 text-sm">
                    <div className="whitespace-nowrap">
                      创建 <RelativeTime value={backup.createdAt} clampFuture />
                    </div>
                    <div className="whitespace-nowrap">
                      完成 <RelativeTime value={backup.finishedAt} clampFuture />
                    </div>
                  </div>
                ),
              },
              {
                id: "actions",
                title: "操作",
                className: "min-w-44",
                cell: (backup) => (
                  <div className="flex flex-wrap gap-1.5">
                    {backup.state === "SUCCEEDED" && backup.downloadPath && (
                      <Button asChild variant="outline" size="sm">
                        <a href={backup.downloadPath} download>
                          <Download />
                          下载
                        </a>
                      </Button>
                    )}
                    {backup.state === "SUCCEEDED" && canWrite && (
                      <Button variant="outline" size="sm" onClick={() => setRestoreTarget(backup)}>
                        恢复
                      </Button>
                    )}
                    {!isActive(backup.state) && canWrite && (
                      <ConfirmAction
                        label="删除"
                        destructive
                        title={`删除备份 ${backup.id}`}
                        description={`将删除这份 ${engineLabel(backup.engine)} 备份文件；已完成的数据恢复不受影响。`}
                        onConfirm={() => deleteBackup(backup)}
                      />
                    )}
                  </div>
                ),
              },
            ]}
          />
        ) : (
          <Empty
            title="还没有备份记录"
            description="开启定时备份或点击「立即备份」，为数据库创建第一份备份。"
            icon={<Download className="size-5" aria-hidden="true" />}
          />
        )}
      </QueryState>
      {manualOpen && (
        <Dialog
          open
          onOpenChange={(open) => {
            if (!open && !creating) setManualOpen(false);
          }}
        >
          <DialogContent className="w-[calc(100%-2rem)] sm:max-w-md">
            <DialogHeader>
              <DialogTitle>立即创建手动备份</DialogTitle>
              <DialogDescription>选择本次手动备份使用的存储目标与是否启用加密。</DialogDescription>
            </DialogHeader>
            <div className="space-y-4">
              <div className="space-y-1.5">
                <Label htmlFor="manual-backup-storage-target">存储目标</Label>
                <Select
                  value={manualTargetId}
                  disabled={creating}
                  onValueChange={(next) => {
                    setManualTargetId(next);
                    const nextTarget = resolveTarget(storageTargets, next);
                    if (nextTarget?.encryptionMode === "REQUIRED") {
                      setManualEncrypt(true);
                    }
                  }}
                >
                  <SelectTrigger id="manual-backup-storage-target">
                    <SelectValue placeholder="选择备份存储目标" />
                  </SelectTrigger>
                  <SelectContent>
                    {storageTargets.length > 0 ? (
                      storageTargets.map((target) => (
                        <SelectItem key={target.id} value={target.id}>
                          {targetDisplayLabel(target)}
                          {target.encryptionMode === "REQUIRED" ? " · 强制加密" : ""}
                        </SelectItem>
                      ))
                    ) : (
                      <SelectItem value="builtin">内置默认存储（内置）</SelectItem>
                    )}
                  </SelectContent>
                </Select>
              </div>
              <div className="flex items-start justify-between gap-3 rounded-md border bg-surface-subtle/40 px-3 py-2.5">
                <div className="space-y-0.5">
                  <Label htmlFor="manual-backup-encrypt-switch" className="cursor-pointer font-medium">
                    加密备份文件
                  </Label>
                  <p className="text-xs text-muted-foreground">
                    {manualEncryptionRequired
                      ? "该存储目标强制要求加密备份（REQUIRED），已自动开启且不可关闭。"
                      : "开启后本次备份文件在上传前加密。"}
                  </p>
                </div>
                <Switch
                  id="manual-backup-encrypt-switch"
                  checked={effectiveManualEncrypt}
                  disabled={creating || manualEncryptionRequired}
                  onCheckedChange={(checked) => {
                    if (manualEncryptionRequired) return;
                    setManualEncrypt(checked);
                  }}
                />
              </div>
            </div>
            <DialogFooter>
              <Button type="button" variant="outline" disabled={creating} onClick={() => setManualOpen(false)}>
                取消
              </Button>
              <Button
                type="button"
                disabled={creating}
                onClick={() => void createBackup(manualTargetId || "builtin", effectiveManualEncrypt)}
              >
                {creating ? (
                  <>
                    <LoaderCircle className="animate-spin" />
                    正在提交…
                  </>
                ) : (
                  "确认备份"
                )}
              </Button>
            </DialogFooter>
          </DialogContent>
        </Dialog>
      )}
      {restoreTarget && (
        <RestoreDialog
          application={application}
          deploymentId={deploymentId}
          backup={restoreTarget}
          onClose={() => setRestoreTarget(null)}
        />
      )}
    </section>
  );
}

function RestoreRecordsSection({ application, deploymentId }: { application: Application; deploymentId: string }) {
  const [polling, setPolling] = useState(false);
  const query = useRPC(
    BackupService.method.listRestores,
    { workspaceId: application.workspaceId, applicationId: application.id, deploymentId, limit: 20 },
    { refetchInterval: polling ? ACTIVE_POLL_MS : false },
  );
  const restores = query.data?.restores ?? [];
  const anyActive = restores.some((restore) => isActive(restore.state));
  useEffect(() => {
    setPolling(anyActive);
  }, [anyActive]);

  return (
    <section className="space-y-4" aria-label="恢复记录">
      <h2 className="section-title">恢复记录</h2>
      <QueryState query={query} fallback={<TableSkeleton rows={2} cols={5} />}>
        {restores.length ? (
          <DataTable
            label="恢复记录"
            rows={restores}
            columns={[
              {
                id: "id",
                title: "恢复 ID",
                cell: (restore) => <span className="block break-all font-mono text-xs">{restore.id}</span>,
              },
              {
                id: "backup",
                title: "备份 ID",
                cell: (restore) => <span className="block break-all font-mono text-xs">{restore.backupId}</span>,
              },
              {
                id: "state",
                title: "状态",
                cell: (restore) => {
                  const meta = stateMeta(restoreStateMeta, restore.state);
                  return <StatusBadge label={meta.label} tone={meta.tone} pulse={meta.pulse} />;
                },
              },
              {
                id: "error",
                title: "错误信息",
                cell: (restore) =>
                  restore.state === "FAILED" && restore.errorMessage ? (
                    <span className="block break-all text-xs text-destructive">{restore.errorMessage}</span>
                  ) : (
                    <span className="text-muted-foreground">—</span>
                  ),
              },
              {
                id: "time",
                title: "开始 / 结束",
                cell: (restore) => (
                  <div className="space-y-0.5 text-sm">
                    <div className="whitespace-nowrap">
                      开始 <RelativeTime value={restore.startedAt} clampFuture />
                    </div>
                    <div className="whitespace-nowrap">
                      结束 <RelativeTime value={restore.finishedAt} clampFuture />
                    </div>
                  </div>
                ),
              },
            ]}
          />
        ) : (
          <Empty title="还没有恢复记录" description="执行过数据恢复后，这里会保留每次恢复的状态与结果，便于追溯。" />
        )}
      </QueryState>
    </section>
  );
}

// High-risk restore confirmation: requires typing the exact application name.
function RestoreDialog({
  application,
  deploymentId,
  backup,
  onClose,
}: {
  application: Application;
  deploymentId: string;
  backup: BackupRecord;
  onClose: () => void;
}) {
  const client = useQueryClient();
  const { activeEnvironment } = useApplicationEnvironment();
  const { activeDeployment } = useApplicationDeployment();
  const [confirmation, setConfirmation] = useState("");
  const [confirmationError, setConfirmationError] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const canSubmit = !pending && confirmation.trim() === application.name;

  function validateConfirmation(value: string): string {
    const trimmed = value.trim();
    if (!trimmed) return `请输入完整应用名称「${application.name}」以确认恢复。`;
    if (trimmed !== application.name) return `输入与当前应用名称「${application.name}」不一致，请核对后重新输入。`;
    return "";
  }

  async function submit() {
    setPending(true);
    setError("");
    try {
      await platform.backups.createRestore({
        workspaceId: application.workspaceId,
        applicationId: application.id,
        deploymentId,
        backupId: backup.id,
        confirmation: confirmation.trim(),
      });
      toast.success("已提交恢复任务，可在恢复记录中查看进度。");
      await invalidateMethods(client, ["ListRestores"]);
      onClose();
    } catch (reason) {
      setError(errorMessage(reason));
      setPending(false);
    }
  }

  return (
    <Dialog
      open
      onOpenChange={(open) => {
        if (!open && !pending) onClose();
      }}
    >
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>恢复数据库</DialogTitle>
          <DialogDescription>将备份写回环境「{activeEnvironment?.environmentName}」的部署「{activeDeployment?.slug}」，覆盖现有数据。</DialogDescription>
        </DialogHeader>
        <Notice tone="warning">恢复操作将清空并覆盖当前数据库中的数据，且不可撤销。请先确认已完成必要备份。</Notice>
        <div className="space-y-1.5 rounded-lg border bg-surface-subtle/50 p-3 text-sm">
          <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-0.5">
            <span className="text-muted-foreground">备份 ID</span>
            <span className="break-all font-mono text-xs">{backup.id}</span>
          </div>
          <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-0.5">
            <span className="text-muted-foreground">大小</span>
            <span className="tabular-nums">{formatBytes(backup.sizeBytes)}</span>
          </div>
          <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-0.5">
            <span className="text-muted-foreground">创建时间</span>
            <RelativeTime value={backup.createdAt} clampFuture />
          </div>
        </div>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor="restore-confirmation">输入应用名称「{application.name}」以确认恢复</Label>
            <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
          </div>
          <Input
            id="restore-confirmation"
            aria-required="true"
            aria-invalid={Boolean(confirmationError)}
            className={confirmationError ? "border-destructive focus-visible:ring-destructive" : undefined}
            value={confirmation}
            onChange={(event) => {
              const next = event.target.value;
              setConfirmation(next);
              if (confirmationError) setConfirmationError(validateConfirmation(next));
            }}
            onBlur={() => setConfirmationError(validateConfirmation(confirmation))}
            autoComplete="off"
            disabled={pending}
          />
          {confirmationError && (
            <p role="alert" className="text-xs text-destructive">
              {confirmationError}
            </p>
          )}
        </div>
        {error && <Notice tone="error">{error}</Notice>}
        <DialogFooter>
          <Button variant="outline" disabled={pending} onClick={onClose}>
            取消
          </Button>
          <Button variant="destructive" disabled={!canSubmit} onClick={() => void submit()}>
            {pending ? (
              <>
                <LoaderCircle className="animate-spin" />
                正在提交…
              </>
            ) : (
              "确认恢复"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
