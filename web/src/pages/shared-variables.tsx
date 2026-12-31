import { useEffect, useMemo, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { EyeOff, Plus, Variable } from "lucide-react";
import { toast } from "sonner";
import { ConfirmAction, DataTable, Empty, Heading, Notice, QueryState, type DisplayColumn } from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Checkbox } from "../components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Switch } from "../components/ui/switch";
import { Textarea } from "../components/ui/textarea";
import { InventoryService, type Environment } from "../gen/platform/v1/inventory_pb";
import { ApplicationService, WorkspaceService, type Application, type Workspace } from "../gen/platform/v1/resources_pb";
import { SharedVariableService, type SharedVariable } from "../gen/platform/v1/shared_variable_pb";
import { errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";

const ALL_ENVIRONMENTS_VALUE = "0";
const VARIABLE_NAME_PATTERN = /^[A-Za-z_][A-Za-z0-9_]{0,127}$/;

const SCOPE_MODE_OPTIONS = [
  { value: "ALL", label: "全部应用" },
  { value: "SELECTED_WORKSPACES", label: "指定空间" },
  { value: "SELECTED_APPS", label: "指定应用" },
];

function consumerScopeSummary(variable: SharedVariable): string {
  if (variable.consumerScopeMode === "ALL") return "全部应用";
  if (variable.consumerScopeMode === "SELECTED_WORKSPACES") return `指定空间（${variable.allowedTargetIds.length}）`;
  if (variable.consumerScopeMode === "SELECTED_APPS") return `指定应用（${variable.allowedTargetIds.length}）`;
  return variable.consumerScopeMode;
}

function validateVariableField(id: string, value: string): string {
  const trimmed = value.trim();
  if (id === "name") {
    if (!trimmed) return "请输入变量名（字母或下划线开头，仅含字母、数字与下划线，最长 128 位）。";
    if (!VARIABLE_NAME_PATTERN.test(trimmed)) {
      return "变量名必须以字母或下划线开头，只能包含字母、数字与下划线（最长 128 位），例如 DATABASE_URL。";
    }
    return "";
  }
  if (id === "value") {
    if (!value) return "请输入变量值。";
    return "";
  }
  return "";
}

function VariableFormDialog({
  open,
  onOpenChange,
  scopeType,
  scopeId,
  variable,
  environments,
  workspaceId,
  workspaceSlug,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  scopeType: "INSTANCE" | "WORKSPACE";
  scopeId: string;
  variable?: SharedVariable | undefined;
  environments: Environment[];
  workspaceId: string;
  workspaceSlug: string;
}) {
  const client = useQueryClient();
  const formRef = useRef<HTMLFormElement>(null);
  const editing = !!variable;
  const [values, setValues] = useState<Record<string, string>>({});
  const [touched, setTouched] = useState<Record<string, boolean>>({});
  const [environmentId, setEnvironmentId] = useState(ALL_ENVIRONMENTS_VALUE);
  const [sensitive, setSensitive] = useState(false);
  const [consumerScopeMode, setConsumerScopeMode] = useState("ALL");
  const [allowedTargetIds, setAllowedTargetIds] = useState<string[]>([]);
  const [targetsTouched, setTargetsTouched] = useState(false);
  const [valueTouched, setValueTouched] = useState(false);
  const [pending, setPending] = useState(false);
  const [formError, setFormError] = useState("");

  const targetKindLabel = consumerScopeMode === "SELECTED_WORKSPACES" ? "空间" : "应用";

  useEffect(() => {
    if (open) {
      setValues({ name: variable?.name ?? "", value: variable && !variable.sensitive ? variable.value : "", description: variable?.description ?? "" });
      setTouched({});
      setValueTouched(false);
      setEnvironmentId(variable?.environmentId || ALL_ENVIRONMENTS_VALUE);
      const editingSensitive = variable?.sensitive === true;
      setSensitive(editingSensitive);
      setConsumerScopeMode(
        variable
          ? variable.consumerScopeMode || (editingSensitive ? (scopeType === "INSTANCE" ? "SELECTED_WORKSPACES" : "SELECTED_APPS") : "ALL")
          : "ALL",
      );
      setAllowedTargetIds(variable?.allowedTargetIds ?? []);
      setTargetsTouched(false);
      setFormError("");
    }
  }, [open, variable, scopeType]);

  // 工作空间场景下列出可选应用；实例场景下列出可选空间。
  const applicationsQuery = useRPC(
    ApplicationService.method.listApplications,
    { workspaceId, limit: 100, cursor: "" },
    { enabled: open && consumerScopeMode === "SELECTED_APPS" && scopeType === "WORKSPACE" && !!workspaceId },
  );
  const workspacesQuery = useRPC(
    WorkspaceService.method.listWorkspaces,
    { limit: 100, cursor: "" },
    { enabled: open && consumerScopeMode === "SELECTED_WORKSPACES" && scopeType === "INSTANCE" },
  );
  const targetOptions: { id: string; label: string }[] = useMemo(() => {
    if (consumerScopeMode === "SELECTED_WORKSPACES") {
      return (workspacesQuery.data?.workspaces ?? []).map((workspace: Workspace) => ({ id: workspace.id, label: workspace.name }));
    }
    if (consumerScopeMode === "SELECTED_APPS") {
      return (applicationsQuery.data?.applications ?? []).map((application: Application) => ({ id: application.id, label: application.name }));
    }
    return [];
  }, [consumerScopeMode, workspacesQuery.data, applicationsQuery.data]);

  const setValue = (id: string, value: string) => {
    setValues((prev) => ({ ...prev, [id]: value }));
    if (id === "value") setValueTouched(true);
    if (touched[id]) setTouched((prev) => ({ ...prev, [id]: true }));
  };
  const markTouched = (id: string) => setTouched((prev) => ({ ...prev, [id]: true }));
  const fieldError = (id: string) => {
    if (id === "value" && !valueRequired) return undefined;
    return touched[id] ? validateVariableField(id, values[id] ?? "") : undefined;
  };

  // 敏感变量默认空白名单：选择目标后才能保存，避免误将机密暴露给全部消费者。
  const targetsRequired = consumerScopeMode === "SELECTED_WORKSPACES" || consumerScopeMode === "SELECTED_APPS";
  const targetsError = targetsRequired && targetsTouched && allowedTargetIds.length === 0
    ? `已选择按${targetKindLabel}授权，请至少勾选一个${targetKindLabel}。`
    : "";

  // 新建时值必填；编辑敏感变量时留空表示保留已存值。
  const valueRequired = !editing || !sensitive;

  const validateAll = () => {
    const nextTouched: Record<string, boolean> = { ...touched, name: true };
    if (valueRequired) nextTouched.value = true;
    setTouched(nextTouched);
    if (targetsRequired) setTargetsTouched(true);
    const errors: string[] = [];
    const nameError = validateVariableField("name", values.name ?? "");
    if (nameError) errors.push(nameError);
    if (valueRequired) {
      const valueError = validateVariableField("value", values.value ?? "");
      if (valueError) errors.push(valueError);
    }
    if (targetsRequired && allowedTargetIds.length === 0) errors.push(targetsError || `已选择按${targetKindLabel}授权，请至少勾选一个${targetKindLabel}。`);
    return errors;
  };

  const handleSubmit = async () => {
    setFormError("");
    const errors = validateAll();
    if (errors.length > 0) {
      formRef.current?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
      return;
    }
    setPending(true);
    try {
      const rawValue = values.value ?? "";
      // 敏感值 write-only：编辑时留空（value 未设置）保留已存值；填写即替换。
      const value = valueRequired || valueTouched ? rawValue : undefined;
      await platform.sharedVariables.upsertSharedVariable({
        variableId: variable?.id ?? "",
        scopeType,
        scopeId,
        environmentId: environmentId === ALL_ENVIRONMENTS_VALUE ? "" : environmentId,
        name: (values.name ?? "").trim(),
        sensitive,
        value,
        consumerScopeMode,
        allowedTargetIds: targetsRequired ? allowedTargetIds : [],
        description: (values.description ?? "").trim(),
        expectedRevision: variable?.revision ?? 0n,
      });
      await invalidateMethods(client, ["ListSharedVariables"]);
      toast.success(editing ? "共享变量已更新。" : "共享变量已创建。");
      onOpenChange(false);
    } catch (reason) {
      setFormError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  };

  const handleSensitiveChange = (checked: boolean) => {
    setSensitive(checked);
    // 切换敏感属性时重置为安全默认：敏感 → 空白授权名单；非敏感 → 全部应用。
    setConsumerScopeMode(checked ? (scopeType === "INSTANCE" ? "SELECTED_WORKSPACES" : "SELECTED_APPS") : "ALL");
    setAllowedTargetIds([]);
    setTargetsTouched(false);
  };

  const handleScopeModeChange = (next: string) => {
    if (next === consumerScopeMode) return;
    setConsumerScopeMode(next);
    setAllowedTargetIds([]);
    setTargetsTouched(true);
  };

  return (
    <Dialog open={open} onOpenChange={(next) => { if (!pending) onOpenChange(next); }}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{editing ? "编辑共享变量" : "新建共享变量"}</DialogTitle>
          <DialogDescription>
            {scopeType === "INSTANCE"
              ? "实例级共享变量对所有空间的授权消费者可见；敏感变量的值只写保存，读取时永远不返回明文。"
              : `空间「${workspaceSlug || workspaceId}」的共享变量对本空间授权消费者可见；敏感变量的值只写保存，读取时永远不返回明文。`}
          </DialogDescription>
        </DialogHeader>
        <form ref={formRef} className="space-y-5" noValidate onSubmit={(event) => { event.preventDefault(); void handleSubmit(); }}>
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="variable-name">变量名</Label>
              <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
            </div>
            <Input
              id="variable-name"
              value={values.name ?? ""}
              placeholder="例如 DATABASE_URL"
              autoComplete="off"
              className="font-mono"
              aria-invalid={fieldError("name") ? true : undefined}
              aria-describedby={fieldError("name") ? "variable-name-error" : undefined}
              onChange={(event) => setValue("name", event.target.value)}
              onBlur={() => markTouched("name")}
            />
            {fieldError("name") && (
              <div id="variable-name-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("name")}</div>
            )}
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="variable-environment">环境</Label>
            </div>
            <Select value={environmentId} onValueChange={setEnvironmentId}>
              <SelectTrigger id="variable-environment">
                <SelectValue placeholder="全部环境（通用）" />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={ALL_ENVIRONMENTS_VALUE}>全部环境（通用）</SelectItem>
                {environments.map((environment) => (
                  <SelectItem key={environment.id} value={environment.id}>{environment.name}</SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">选择具体环境后，该变量只在对应环境生效并覆盖通用值。</p>
          </div>
          <label className="flex cursor-pointer items-center gap-2 text-sm">
            <Switch id="variable-sensitive" checked={sensitive} onCheckedChange={handleSensitiveChange} />
            敏感变量（值加密存储，永不回显）
          </label>
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="variable-value">变量值</Label>
              {valueRequired && <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>}
            </div>
            <Input
              id="variable-value"
              type={sensitive ? "password" : "text"}
              value={values.value ?? ""}
              placeholder={
                editing && sensitive
                  ? "留空保留已保存的值"
                  : sensitive
                    ? "加密保存，保存后不可查看"
                    : "变量明文值"
              }
              autoComplete="off"
              aria-invalid={fieldError("value") ? true : undefined}
              aria-describedby={fieldError("value") ? "variable-value-error" : undefined}
              onChange={(event) => setValue("value", event.target.value)}
              onBlur={() => markTouched("value")}
            />
            {fieldError("value") && (
              <div id="variable-value-error" role="alert" className="text-xs leading-relaxed text-destructive">{fieldError("value")}</div>
            )}
            {editing && sensitive && (
              <p className="text-xs leading-relaxed text-muted-foreground">已保存的敏感值不可回显；留空表示保留原值，填写新值将替换。</p>
            )}
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="variable-scope-mode">消费者范围</Label>
              <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
            </div>
            <Select value={consumerScopeMode} onValueChange={handleScopeModeChange}>
              <SelectTrigger id="variable-scope-mode" aria-required="true">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {SCOPE_MODE_OPTIONS.filter((option) => option.value !== (scopeType === "INSTANCE" ? "SELECTED_APPS" : "SELECTED_WORKSPACES")).map((option) => (
                  <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-xs leading-relaxed text-muted-foreground">
              {consumerScopeMode === "ALL"
                ? "所有满足作用域的应用都能读取该变量。"
                : `仅授权名单内的${targetKindLabel}能读取该变量。`}
            </p>
          </div>
          {targetsRequired && (
            <div className="space-y-2">
              <div className="flex items-center">
                <Label>授权名单</Label>
                <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
              </div>
              <div
                role="group"
                aria-label={`授权${targetKindLabel}`}
                tabIndex={-1}
                aria-invalid={targetsError ? true : undefined}
                aria-describedby={targetsError ? "variable-targets-error" : undefined}
                className="grid max-h-44 gap-2 overflow-y-auto rounded-lg border p-3"
              >
                {targetOptions.length === 0 && (
                  <p className="text-xs text-muted-foreground">
                    {consumerScopeMode === "SELECTED_APPS"
                      ? applicationsQuery.isPending
                        ? "正在加载应用列表…"
                        : "暂无可选应用。"
                      : workspacesQuery.isPending
                        ? "正在加载空间列表…"
                        : "暂无可选空间。"}
                  </p>
                )}
                {targetOptions.map((option) => (
                  <label key={option.id} className="flex cursor-pointer items-center gap-2 text-sm">
                    <Checkbox
                      id={`variable-target-${option.id}`}
                      checked={allowedTargetIds.includes(option.id)}
                      onChange={(event) => {
                        const checked = event.target.checked;
                        setAllowedTargetIds((prev) => (checked ? [...prev, option.id] : prev.filter((item) => item !== option.id)));
                        setTargetsTouched(true);
                      }}
                    />
                    {option.label}
                    <code className="text-[11px] text-muted-foreground">{option.id}</code>
                  </label>
                ))}
              </div>
              {targetsError && (
                <div id="variable-targets-error" role="alert" className="text-xs leading-relaxed text-destructive">{targetsError}</div>
              )}
            </div>
          )}
          <div className="space-y-1.5">
            <Label htmlFor="variable-description">描述</Label>
            <Textarea
              id="variable-description"
              value={values.description ?? ""}
              placeholder="选填，说明用途与取值来源"
              rows={3}
              onChange={(event) => setValue("description", event.target.value)}
            />
          </div>
          {formError && <Notice tone="error">{formError}</Notice>}
          <DialogFooter>
            <Button type="button" variant="ghost" disabled={pending} onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={pending}>{editing ? "保存更改" : "创建变量"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

export function SharedVariablesPage({
  scopeType,
  workspaceId = "",
  workspaceSlug = "",
}: {
  scopeType: "INSTANCE" | "WORKSPACE";
  workspaceId?: string;
  workspaceSlug?: string;
}) {
  const client = useQueryClient();
  const scopeId = scopeType === "WORKSPACE" ? workspaceId : "";
  const [environmentFilter, setEnvironmentFilter] = useState(ALL_ENVIRONMENTS_VALUE);
  const [dialogOpen, setDialogOpen] = useState(false);
  const [editing, setEditing] = useState<SharedVariable | undefined>(undefined);
  const environmentsQuery = useRPC(InventoryService.method.listEnvironments, {});
  const variablesQuery = useRPC(SharedVariableService.method.listSharedVariables, {
    scopeType,
    scopeId,
    environmentId: environmentFilter === ALL_ENVIRONMENTS_VALUE ? "" : environmentFilter,
  });

  const environments = environmentsQuery.data?.environments ?? [];
  const environmentNameById = useMemo(
    () => new Map(environments.map((environment) => [environment.id, environment.name])),
    [environments],
  );

  const removeVariable = async (variable: SharedVariable) => {
    await platform.sharedVariables.deleteSharedVariable({
      variableId: variable.id,
      scopeType,
      scopeId,
      expectedRevision: variable.revision,
    });
    await invalidateMethods(client, ["ListSharedVariables"]);
    toast.success("共享变量已删除。");
  };

  const columns: DisplayColumn<SharedVariable>[] = [
    {
      id: "name",
      title: "变量名",
      cell: (variable) => (
        <div className="space-y-0.5">
          <p className="font-mono text-sm font-medium">{variable.name}</p>
          {variable.description && <p className="max-w-64 truncate text-xs text-muted-foreground">{variable.description}</p>}
        </div>
      ),
    },
    {
      id: "environment",
      title: "环境",
      cell: (variable) =>
        variable.environmentId ? (
          <Badge variant="info">{environmentNameById.get(variable.environmentId) ?? variable.environmentId}</Badge>
        ) : (
          <Badge variant="secondary">通用</Badge>
        ),
    },
    {
      id: "value",
      title: "值",
      cell: (variable) =>
        variable.sensitive ? (
          <span className="inline-flex items-center gap-1.5 text-sm text-muted-foreground">
            <EyeOff className="size-3.5" aria-hidden="true" />
            已隐藏
          </span>
        ) : variable.hasValue ? (
          <CopyableValue value={variable.value} label="变量值" truncate={false} className="max-w-60" />
        ) : (
          <span className="text-muted-foreground">未设置</span>
        ),
    },
    {
      id: "sensitive",
      title: "敏感",
      cell: (variable) => (variable.sensitive ? <Badge variant="warning">敏感</Badge> : <Badge variant="secondary">普通</Badge>),
    },
    {
      id: "consumers",
      title: "消费者",
      cell: (variable) => <span className="text-sm text-muted-foreground">{consumerScopeSummary(variable)}</span>,
    },
    {
      id: "revision",
      title: "修订",
      cell: (variable) => <code className="text-xs text-muted-foreground">#{variable.revision}</code>,
    },
    {
      id: "updated",
      title: "更新时间",
      cell: (variable) => <RelativeTime value={variable.updatedAt} className="text-xs text-muted-foreground" />,
    },
    {
      id: "actions",
      title: "操作",
      className: "w-40",
      cell: (variable) => (
        <div className="flex flex-wrap items-center gap-1.5">
          <Button type="button" variant="outline" size="sm" onClick={() => { setEditing(variable); setDialogOpen(true); }}>
            编辑
          </Button>
          <ConfirmAction
            label="删除"
            title="删除共享变量"
            description={`删除后消费者将无法再读取「${variable.name}」，引用它的应用可能启动失败，此操作不可撤销。`}
            destructive
            successToast="共享变量已删除。"
            onConfirm={() => removeVariable(variable)}
          />
        </div>
      ),
    },
  ];

  const variables = variablesQuery.data?.variables ?? [];

  return (
    <div className="stack">
      <Heading
        title={scopeType === "INSTANCE" ? "实例共享变量" : `空间共享变量（${workspaceSlug || workspaceId}）`}
        description="为部署配置注入共享的配置项；敏感变量加密存储、只写不回显，并按名单控制可读取的应用。"
        action={
          <Button
            type="button"
            onClick={() => {
              setEditing(undefined);
              setDialogOpen(true);
            }}
          >
            <Plus aria-hidden="true" />
            新建共享变量
          </Button>
        }
      />
      <div className="flex flex-wrap items-center gap-3">
        <Select
          value={environmentFilter}
          onValueChange={setEnvironmentFilter}
        >
          <SelectTrigger aria-label="按环境筛选变量" className="h-9 w-56">
            <SelectValue placeholder="全部环境（通用）" />
          </SelectTrigger>
          <SelectContent className="max-h-72">
            <SelectItem value={ALL_ENVIRONMENTS_VALUE}>全部环境（通用）</SelectItem>
            {environments.map((environment) => (
              <SelectItem key={environment.id} value={environment.id}>{environment.name}</SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      <QueryState query={variablesQuery} fallback={<TableSkeleton rows={4} cols={6} />}>
        {variables.length ? (
          <DataTable label="共享变量" rows={variables} columns={columns} />
        ) : (
          <Empty
            icon={<Variable className="size-5" />}
            title="还没有共享变量"
            description="创建共享变量后，可在应用部署配置中引用，避免在多个应用里重复维护同样的配置。"
          >
            <Button
              type="button"
              onClick={() => {
                setEditing(undefined);
                setDialogOpen(true);
              }}
            >
              <Plus aria-hidden="true" />
              新建共享变量
            </Button>
          </Empty>
        )}
      </QueryState>
      <VariableFormDialog
        open={dialogOpen}
        onOpenChange={setDialogOpen}
        scopeType={scopeType}
        scopeId={scopeId}
        variable={editing}
        environments={environments}
        workspaceId={workspaceId}
        workspaceSlug={workspaceSlug}
      />
    </div>
  );
}
