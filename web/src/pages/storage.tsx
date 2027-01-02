import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { DatabaseBackup, HardDrive, Plus, PlugZap } from "lucide-react";
import { toast } from "sonner";
import { ConfirmAction, DataTable, Empty, Heading, Notice, QueryState, type DisplayColumn } from "../components/console-kit";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge } from "../components/status-badge";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Switch } from "../components/ui/switch";
import { StorageTargetService, type StorageTarget } from "../gen/platform/v1/storage_target_pb";
import { errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";

const PROVIDER_OPTIONS = [
  { value: "S3", label: "Amazon S3" },
  { value: "R2", label: "Cloudflare R2" },
  { value: "B2", label: "Backblaze B2" },
  { value: "RUSTFS", label: "RustFS" },
  { value: "MINIO", label: "MinIO" },
  { value: "CUSTOM_S3", label: "自定义 S3 兼容" },
];

const PROVIDER_LABELS = new Map(PROVIDER_OPTIONS.map((option) => [option.value, option.label]));

function statusBadge(status: string) {
  return status === "ACTIVE"
    ? <Badge variant="success">启用</Badge>
    : <Badge variant="secondary">停用</Badge>;
}

function encryptionLabel(mode: string) {
  return mode === "REQUIRED" ? "强制加密" : "可选加密";
}

function validateField(
  id: string,
  value: string,
  editing: boolean,
  values?: Record<string, string>,
): string {
  const trimmed = value.trim();
  if (id === "name") {
    if (!trimmed) return "请输入存储目标名称（1～64 个字符）。";
    if (trimmed.length > 64) return "存储目标名称最长 64 个字符，请缩短后重试。";
    return "";
  }
  if (id === "provider") {
    return trimmed ? "" : "请选择对象存储提供商。";
  }
  if (id === "endpoint") {
    if (!trimmed) return "请填写 Endpoint，例如 https://s3.example.com 或 http://rustfs.internal:9000。";
    try {
      const parsed = new URL(trimmed);
      if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
        return "Endpoint 必须以 http:// 或 https:// 开头，请填写不含路径的服务地址。";
      }
      if (!parsed.host || parsed.username || parsed.password || parsed.search || parsed.hash || (parsed.pathname && parsed.pathname !== "/")) {
        return "Endpoint 必须是形如 https://主机:端口 的根地址，不含路径、凭据、查询参数或片段。";
      }
    } catch {
      return "Endpoint 必须以 http:// 或 https:// 开头，请填写不含路径的服务地址。";
    }
    return "";
  }
  if (id === "region") {
    return ""; // 选填
  }
  if (id === "bucket") {
    if (!trimmed) return "请填写 Bucket 名称。";
    if (!/^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/.test(trimmed)) {
      return "Bucket 名称须为 3～63 位小写字母、数字、点或中划线，且以字母或数字开头和结尾。";
    }
    return "";
  }
  if (id === "prefix") {
    if (trimmed.startsWith("/") || trimmed.endsWith("/")) return "路径前缀不要以 / 开头或结尾，例如 backups/prod。";
    return "";
  }
  if (id === "accessKey") {
    if (!trimmed) {
      if (!editing) return "请填写 Access Key。";
      if ((values?.secretKey ?? "").trim()) return "轮换凭据时必须同时填写 Access Key 与 Secret Key。";
    }
    return "";
  }
  if (id === "secretKey") {
    if (!trimmed) {
      if (!editing) return "请填写 Secret Key。";
      if ((values?.accessKey ?? "").trim()) return "轮换凭据时必须同时填写 Access Key 与 Secret Key。";
    }
    return "";
  }
  return "";
}

function StorageTargetFormDialog({
  open,
  onOpenChange,
  target,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  target?: StorageTarget | undefined;
}) {
  const client = useQueryClient();
  const formRef = useRef<HTMLFormElement>(null);
  const editing = !!target;
  const [values, setValues] = useState<Record<string, string>>({});
  const [touched, setTouched] = useState<Record<string, boolean>>({});
  const [pathStyle, setPathStyle] = useState(false);
  const [encryptionMode, setEncryptionMode] = useState("OPTIONAL");
  const [status, setStatus] = useState("ACTIVE");
  const [pending, setPending] = useState(false);
  const [formError, setFormError] = useState("");
  const [testResult, setTestResult] = useState<{ ok: boolean; message: string; verifiedRevision: bigint } | null>(null);

  useEffect(() => {
    if (open) {
      setValues({
        name: target?.name ?? "",
        provider: target?.provider ?? "S3",
        endpoint: target?.endpoint ?? "",
        region: target?.region ?? "",
        bucket: target?.bucket ?? "",
        prefix: target?.prefix ?? "",
        accessKey: "",
        secretKey: "",
      });
      setTouched({});
      setPathStyle(target?.pathStyle ?? false);
      setEncryptionMode(target?.encryptionMode ?? "OPTIONAL");
      setStatus(target?.status ?? "ACTIVE");
      setFormError("");
      setTestResult(null);
    }
  }, [open, target]);

  const setValue = (id: string, value: string) => {
    setValues((prev) => ({ ...prev, [id]: value }));
    if (touched[id]) setTouched((prev) => ({ ...prev, [id]: true }));
  };
  const markTouched = (id: string) => setTouched((prev) => ({ ...prev, [id]: true }));
  const fieldError = (id: string) => (touched[id] ? validateField(id, values[id] ?? "", editing, values) : undefined);

  const FIELD_IDS = ["name", "provider", "endpoint", "region", "bucket", "prefix", "accessKey", "secretKey"] as const;

  const validateAll = () => {
    const nextTouched: Record<string, boolean> = { ...touched };
    for (const id of FIELD_IDS) nextTouched[id] = true;
    setTouched(nextTouched);
    const errors: string[] = [];
    for (const id of FIELD_IDS) {
      const message = validateField(id, values[id] ?? "", editing, values);
      if (message) errors.push(message);
    }
    return errors;
  };

  const buildDraftPayload = () => ({
    provider: values.provider ?? "S3",
    endpoint: (values.endpoint ?? "").trim(),
    region: (values.region ?? "").trim(),
    bucket: (values.bucket ?? "").trim(),
    prefix: (values.prefix ?? "").trim(),
    pathStyle,
    accessKey: (values.accessKey ?? "").trim(),
    secretKey: (values.secretKey ?? "").trim(),
  });

  const handleSubmit = async () => {
    setFormError("");
    const errors = validateAll();
    if (errors.length > 0) {
      formRef.current?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
      return;
    }
    setPending(true);
    try {
      const accessKey = (values.accessKey ?? "").trim();
      const secretKey = (values.secretKey ?? "").trim();
      if (editing && target) {
        await platform.storageTargets.updateStorageTarget({
          storageTargetId: target.id,
          name: (values.name ?? "").trim(),
          endpoint: (values.endpoint ?? "").trim(),
          region: (values.region ?? "").trim(),
          bucket: (values.bucket ?? "").trim(),
          prefix: (values.prefix ?? "").trim(),
          pathStyle,
          // 未填写则保持 undefined，保留已存凭据；填写即轮换。
          accessKey: accessKey || undefined,
          secretKey: secretKey || undefined,
          encryptionMode,
          status,
          expectedRevision: target.revision,
        });
      } else {
        await platform.storageTargets.createStorageTarget({
          name: (values.name ?? "").trim(),
          provider: values.provider ?? "S3",
          endpoint: (values.endpoint ?? "").trim(),
          region: (values.region ?? "").trim(),
          bucket: (values.bucket ?? "").trim(),
          prefix: (values.prefix ?? "").trim(),
          pathStyle,
          accessKey,
          secretKey,
          encryptionMode,
        });
      }
      await invalidateMethods(client, ["ListStorageTargets"]);
      toast.success(editing ? "存储目标已更新。" : "存储目标已创建。");
      onOpenChange(false);
    } catch (reason) {
      setFormError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  };

  const handleTest = async () => {
    setTestResult(null);
    setFormError("");
    const errors = validateAll();
    if (errors.length > 0) {
      formRef.current?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
      return;
    }
    setPending(true);
    try {
      const response = editing && target
        ? await platform.storageTargets.testStorageTarget({ storageTargetId: target.id, expectedRevision: target.revision })
        : await platform.storageTargets.testStorageTarget({ storageTargetId: "", expectedRevision: 0n, ...buildDraftPayload() });
      setTestResult({ ok: response.ok, message: response.message, verifiedRevision: response.verifiedRevision });
      if (response.ok) toast.success(`连接成功：${response.message || "目标可写。"}`);
      else toast.error(`连接失败：${response.message || "请检查配置与凭据。"}`);
    } catch (reason) {
      setFormError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  };

  return (
    <Dialog open={open} onOpenChange={(next) => { if (!pending) onOpenChange(next); }}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{editing ? "编辑存储目标" : "新建存储目标"}</DialogTitle>
          <DialogDescription>
            Access Key 与 Secret Key 为只写保存，读取时仅返回掩码提示。
            {editing ? "凭据留空表示保留已保存的值；填写即轮换。" : ""}
          </DialogDescription>
        </DialogHeader>
        <form ref={formRef} className="space-y-5" noValidate onSubmit={(event) => { event.preventDefault(); void handleSubmit(); }}>
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="storage-name">名称</Label>
              <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
            </div>
            <Input
              id="storage-name"
              value={values.name ?? ""}
              placeholder="例如 异地备份仓库"
              autoComplete="off"
              aria-invalid={fieldError("name") ? true : undefined}
              aria-describedby={fieldError("name") ? "storage-name-error" : undefined}
              onChange={(event) => setValue("name", event.target.value)}
              onBlur={() => markTouched("name")}
            />
            {fieldError("name") && (
              <div id="storage-name-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("name")}</div>
            )}
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="storage-provider">提供商</Label>
              <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
            </div>
            <Select
              value={values.provider ?? "S3"}
              disabled={editing}
              onValueChange={(next) => setValue("provider", next)}
            >
              <SelectTrigger id="storage-provider" aria-required="true">
                <SelectValue placeholder="请选择提供商" />
              </SelectTrigger>
              <SelectContent>
                {PROVIDER_OPTIONS.map((option) => (
                  <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>
                ))}
              </SelectContent>
            </Select>
            {editing && <p className="text-xs text-muted-foreground">创建后不可更改提供商。</p>}
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <div className="flex items-center">
                <Label htmlFor="storage-endpoint">Endpoint</Label>
                <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
              </div>
              <Input
                id="storage-endpoint"
                value={values.endpoint ?? ""}
                placeholder="https://s3.example.com"
                autoComplete="off"
                aria-invalid={fieldError("endpoint") ? true : undefined}
                aria-describedby={fieldError("endpoint") ? "storage-endpoint-error" : undefined}
                onChange={(event) => setValue("endpoint", event.target.value)}
                onBlur={() => markTouched("endpoint")}
              />
              {fieldError("endpoint") && (
                <div id="storage-endpoint-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("endpoint")}</div>
              )}
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="storage-region">区域</Label>
              <Input
                id="storage-region"
                value={values.region ?? ""}
                placeholder="选填，例如 us-east-1"
                autoComplete="off"
                aria-invalid={fieldError("region") ? true : undefined}
                aria-describedby={fieldError("region") ? "storage-region-error" : undefined}
                onChange={(event) => setValue("region", event.target.value)}
                onBlur={() => markTouched("region")}
              />
              {fieldError("region") && (
                <div id="storage-region-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("region")}</div>
              )}
            </div>
            <div className="space-y-1.5">
              <div className="flex items-center">
                <Label htmlFor="storage-bucket">Bucket</Label>
                <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
              </div>
              <Input
                id="storage-bucket"
                value={values.bucket ?? ""}
                placeholder="例如 yumme-backups"
                autoComplete="off"
                aria-invalid={fieldError("bucket") ? true : undefined}
                aria-describedby={fieldError("bucket") ? "storage-bucket-error" : undefined}
                onChange={(event) => setValue("bucket", event.target.value)}
                onBlur={() => markTouched("bucket")}
              />
              {fieldError("bucket") && (
                <div id="storage-bucket-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("bucket")}</div>
              )}
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="storage-prefix">路径前缀</Label>
              <Input
                id="storage-prefix"
                value={values.prefix ?? ""}
                placeholder="选填，例如 backups/prod"
                autoComplete="off"
                aria-invalid={fieldError("prefix") ? true : undefined}
                aria-describedby={fieldError("prefix") ? "storage-prefix-error" : undefined}
                onChange={(event) => setValue("prefix", event.target.value)}
                onBlur={() => markTouched("prefix")}
              />
              {fieldError("prefix") && (
                <div id="storage-prefix-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("prefix")}</div>
              )}
            </div>
            <div className="space-y-1.5">
              <div className="flex items-center">
                <Label htmlFor="storage-access-key">Access Key</Label>
                {!editing && <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>}
              </div>
              <Input
                id="storage-access-key"
                type="password"
                value={values.accessKey ?? ""}
                placeholder={editing ? `留空保留当前值${target?.accessKeyHint ? `（${target.accessKeyHint}）` : ""}` : "必填"}
                autoComplete="off"
                aria-invalid={fieldError("accessKey") ? true : undefined}
                aria-describedby={
                  fieldError("accessKey")
                    ? "storage-access-key-error"
                    : editing && target?.accessKeyHint
                      ? "storage-access-key-hint"
                      : undefined
                }
                onChange={(event) => setValue("accessKey", event.target.value)}
                onBlur={() => markTouched("accessKey")}
              />
              {editing && target?.accessKeyHint && !fieldError("accessKey") && (
                <div id="storage-access-key-hint" className="text-xs leading-relaxed text-muted-foreground">当前凭据提示：{target.accessKeyHint}</div>
              )}
              {fieldError("accessKey") && (
                <div id="storage-access-key-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("accessKey")}</div>
              )}
            </div>
            <div className="space-y-1.5">
              <div className="flex items-center">
                <Label htmlFor="storage-secret-key">Secret Key</Label>
                {!editing && <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>}
              </div>
              <Input
                id="storage-secret-key"
                type="password"
                value={values.secretKey ?? ""}
                placeholder={editing ? "留空保留当前值" : "必填"}
                autoComplete="off"
                aria-invalid={fieldError("secretKey") ? true : undefined}
                aria-describedby={fieldError("secretKey") ? "storage-secret-key-error" : undefined}
                onChange={(event) => setValue("secretKey", event.target.value)}
                onBlur={() => markTouched("secretKey")}
              />
              {fieldError("secretKey") && (
                <div id="storage-secret-key-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("secretKey")}</div>
              )}
            </div>
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <Label htmlFor="storage-encryption">备份加密要求</Label>
              <Select value={encryptionMode} onValueChange={setEncryptionMode}>
                <SelectTrigger id="storage-encryption">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value="OPTIONAL">可选加密</SelectItem>
                  <SelectItem value="REQUIRED">强制加密</SelectItem>
                </SelectContent>
              </Select>
              <p className="text-xs text-muted-foreground">强制加密后，使用该目标的备份必须启用加密。</p>
            </div>
            {editing && (
              <div className="space-y-1.5">
                <Label htmlFor="storage-status">状态</Label>
                <Select value={status} onValueChange={setStatus}>
                  <SelectTrigger id="storage-status">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="ACTIVE">启用</SelectItem>
                    <SelectItem value="DISABLED">停用</SelectItem>
                  </SelectContent>
                </Select>
                <p className="text-xs text-muted-foreground">停用后新备份无法写入，但保留历史记录。</p>
              </div>
            )}
          </div>
          <label className="flex cursor-pointer items-center gap-2 text-sm">
            <Switch id="storage-path-style" checked={pathStyle} onCheckedChange={(checked) => setPathStyle(checked === true)} />
            使用 Path-Style 寻址（自建 S3 兼容存储通常开启）
          </label>

          {testResult && (
            <Notice tone={testResult.ok ? "success" : "error"}>
              {testResult.ok ? "连接成功" : "连接失败"}：{testResult.message || "目标可写。"}
              {testResult.ok && testResult.verifiedRevision > 0n ? `（已验证修订版本 #${testResult.verifiedRevision}）` : ""}
            </Notice>
          )}
          {formError && <Notice tone="error">{formError}</Notice>}

          <DialogFooter className="flex-wrap gap-2">
            <Button type="button" variant="outline" disabled={pending} onClick={() => void handleTest()}>
              <PlugZap aria-hidden="true" />
              测试连接
            </Button>
            <Button type="button" variant="ghost" disabled={pending} onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={pending}>{editing ? "保存更改" : "创建存储目标"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

export function StorageTargetsPage() {
  const client = useQueryClient();
  const [dialogOpen, setDialogOpen] = useState(false);
  const [editing, setEditing] = useState<StorageTarget | undefined>(undefined);
  const query = useRPC(StorageTargetService.method.listStorageTargets, {});

  const builtin = query.data?.targets.find((target) => target.isBuiltin === true);
  const external = query.data?.targets.filter((target) => target.isBuiltin !== true) ?? [];

  const removeTarget = async (target: StorageTarget) => {
    await platform.storageTargets.deleteStorageTarget({ storageTargetId: target.id, expectedRevision: target.revision });
    await invalidateMethods(client, ["ListStorageTargets"]);
    toast.success("存储目标已删除。");
  };

  const columns: DisplayColumn<StorageTarget>[] = [
    {
      id: "name",
      title: "名称",
      cell: (target) => (
        <div className="space-y-0.5">
          <p className="text-sm font-medium">{target.name}</p>
          <code className="text-[11px] text-muted-foreground">{target.id}</code>
        </div>
      ),
    },
    {
      id: "provider",
      title: "提供商",
      cell: (target) => <Badge variant="outline">{PROVIDER_LABELS.get(target.provider) ?? target.provider}</Badge>,
    },
    {
      id: "location",
      title: "位置",
      cell: (target) => (
        <div className="space-y-0.5 text-xs text-muted-foreground">
          <code className="inline-code">{target.bucket}</code>
          {target.prefix && <p>{target.prefix}</p>}
        </div>
      ),
    },
    {
      id: "encryption",
      title: "加密",
      cell: (target) => <Badge variant={target.encryptionMode === "REQUIRED" ? "info" : "secondary"}>{encryptionLabel(target.encryptionMode)}</Badge>,
    },
    {
      id: "status",
      title: "状态",
      cell: (target) => statusBadge(target.status),
    },
    {
      id: "verified",
      title: "验证",
      cell: (target) =>
        target.verifiedRevision > 0n ? (
          <div className="space-y-0.5 text-xs text-muted-foreground">
            <p>修订 #{target.verifiedRevision}</p>
            <RelativeTime value={target.verifiedAt} clampFuture />
          </div>
        ) : (
          <span className="text-muted-foreground">未验证</span>
        ),
    },
    {
      id: "updated",
      title: "更新时间",
      cell: (target) => <RelativeTime value={target.updatedAt} clampFuture className="text-xs text-muted-foreground" />,
    },
    {
      id: "actions",
      title: "操作",
      className: "w-48",
      cell: (target) => (
        <div className="flex flex-wrap items-center gap-1.5">
          <Button type="button" variant="outline" size="sm" onClick={() => { setEditing(target); setDialogOpen(true); }}>
            编辑
          </Button>
          <ConfirmAction
            label="删除"
            title="删除存储目标"
            description={`删除后「${target.name}」不能再作为备份目的地，已有备份记录不受影响，此操作不可撤销。`}
            destructive
            successToast="存储目标已删除。"
            onConfirm={() => removeTarget(target)}
          />
        </div>
      ),
    },
  ];

  return (
    <div className="stack">
      <Heading
        title="对象存储"
        description="管理平台内置与外部 S3 兼容对象存储目标：内置存储只读展示并默认承载源码归档与数据库备份，外部目标支持新建、编辑与连通性验证，用于数据库备份与异地保留。"
        action={
          <Button type="button" onClick={() => { setEditing(undefined); setDialogOpen(true); }}>
            <Plus aria-hidden="true" />
            新建存储目标
          </Button>
        }
      />
      <QueryState query={query} fallback={<TableSkeleton rows={4} cols={6} />}>
        {builtin && (
          <section aria-label="系统内置存储" className="rounded-lg border bg-card p-5">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="flex items-start gap-3">
                <div className="flex size-10 items-center justify-center rounded-lg border bg-surface-subtle text-muted-foreground">
                  <HardDrive className="size-5" aria-hidden="true" />
                </div>
                <div className="space-y-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <h2 className="text-base font-semibold">{builtin.name || "系统内置存储"}</h2>
                    <Badge variant="secondary">系统内置（只读）</Badge>
                    {statusBadge(builtin.status)}
                  </div>
                  <p className="text-sm text-muted-foreground">
                    控制面主存储，作为默认备份目的地由平台维护，只能查看，不能编辑或删除。
                  </p>
                  <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
                    <Badge variant="outline">{PROVIDER_LABELS.get(builtin.provider) ?? builtin.provider}</Badge>
                    <span>{encryptionLabel(builtin.encryptionMode)}</span>
                    {builtin.accessKeyHint && <span>凭据提示：{builtin.accessKeyHint}</span>}
                  </div>
                </div>
              </div>
              <div className="text-xs text-muted-foreground">
                {builtin.verifiedRevision > 0n ? (
                  <div className="space-y-0.5 text-right">
                    <p>已验证修订 #{builtin.verifiedRevision}</p>
                    <RelativeTime value={builtin.verifiedAt} clampFuture />
                  </div>
                ) : (
                  <StatusBadge label="平台维护" tone="neutral" />
                )}
              </div>
            </div>
          </section>
        )}
        {external.length ? (
          <>
            <section aria-label="外部存储目标" className="flex items-center gap-2 text-sm text-muted-foreground">
              <DatabaseBackup className="size-4" aria-hidden="true" />
              共 {external.length} 个外部存储目标
            </section>
            <DataTable label="外部存储目标" rows={external} columns={columns} />
          </>
        ) : (
          <Empty
            icon={<DatabaseBackup className="size-5" />}
            title="还没有外部存储目标"
            description="新建一个 S3 兼容的外部存储目标，把备份异地容灾。"
          >
            <Button type="button" onClick={() => { setEditing(undefined); setDialogOpen(true); }}>
              <Plus aria-hidden="true" />
              新建存储目标
            </Button>
          </Empty>
        )}
      </QueryState>
      <StorageTargetFormDialog open={dialogOpen} onOpenChange={setDialogOpen} target={editing} />
    </div>
  );
}
