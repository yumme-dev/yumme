import { useEffect, useMemo, useRef, useState } from "react";
import { Link } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Layers, Pencil, Plus, Star } from "lucide-react";
import {
  InventoryService,
  type Cluster,
  type Environment,
  type ExecutionResources,
  type RegistryConnection,
} from "../gen/platform/v1/inventory_pb";
import { errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import { activeStatusMeta, nodeStatusMeta } from "../lib/status";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Switch } from "../components/ui/switch";
import { Textarea } from "../components/ui/textarea";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { ConfirmAction, DataTable, Empty, Notice, QueryState } from "../components/console-kit";
import { TableSkeleton } from "../components/skeletons";

// Sentinel value for the optional build cluster selector because Radix Select
// forbids empty-string SelectItem values.
const AUTO_BUILD_CLUSTER = "__auto__";

// Matches naming.ValidEnvironmentSlug on the server: lowercase alphanumeric
// segments separated by single hyphens, max 20 chars, excluding reserved words.
const ENV_SLUG_PATTERN = /^[a-z](-?[a-z0-9])*$/;
const ENV_SLUG_MAX_LEN = 20;
const RESERVED_ENV_SLUGS = new Set(["kube", "k3s", "yumme", "build", "traefik", "default", "system"]);
// Matches inventory.validatePrefix and inventory.normalizeDomain on the server.
const REPO_PREFIX_PATTERN = /^[a-z0-9]+(?:[._-][a-z0-9]+)*(?:\/[a-z0-9]+(?:[._-][a-z0-9]+)*)*$/;
const DOMAIN_LABEL_PATTERN = /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const IPV4_PATTERN = /^\d{1,3}(?:\.\d{1,3}){3}$/;

const INVALIDATE_ENV_POLICY_METHODS = ["ListEnvironments", "ResolveExecution"];

type EnvironmentField =
  | "slug"
  | "name"
  | "description"
  | "clusterIds"
  | "defaultClusterId"
  | "registryId"
  | "repositoryPrefix"
  | "baseDomain"
  | "sortOrder"
  | "defaultCpu"
  | "defaultMemory"
  | "limitCpu"
  | "limitMemory";

const ALL_ENV_FIELDS: EnvironmentField[] = [
  "slug",
  "name",
  "description",
  "clusterIds",
  "defaultClusterId",
  "registryId",
  "repositoryPrefix",
  "baseDomain",
  "sortOrder",
  "defaultCpu",
  "defaultMemory",
  "limitCpu",
  "limitMemory",
];

type EnvironmentFieldErrors = Partial<Record<EnvironmentField, string>>;
type EnvironmentTouched = Partial<Record<EnvironmentField, boolean>>;

function allFieldsTouched(): EnvironmentTouched {
  const touched: EnvironmentTouched = {};
  for (const field of ALL_ENV_FIELDS) touched[field] = true;
  return touched;
}

function RequiredMark() {
  return (
    <span className="ml-0.5 text-destructive" aria-hidden="true">
      *
    </span>
  );
}

function FieldError({ id, message }: { id: string; message?: string }) {
  if (!message) return null;
  return (
    <p id={id} role="alert" className="text-xs leading-relaxed text-destructive">
      {message}
    </p>
  );
}

type EnvironmentDraft = {
  slug: string;
  name: string;
  description: string;
  clusterIds: string[];
  defaultClusterId: string;
  buildClusterId: string;
  registryId: string;
  repositoryPrefix: string;
  baseDomain: string;
  defaultCpu: string;
  defaultMemory: string;
  limitCpu: string;
  limitMemory: string;
  autoRecoveryEnabled: boolean;
  sortOrder: string;
  isDefault: boolean;
};

function emptyDraft(): EnvironmentDraft {
  return {
    slug: "",
    name: "",
    description: "",
    clusterIds: [],
    defaultClusterId: "",
    buildClusterId: AUTO_BUILD_CLUSTER,
    registryId: "",
    repositoryPrefix: "",
    baseDomain: "",
    defaultCpu: "250",
    defaultMemory: "256",
    limitCpu: "2000",
    limitMemory: "2048",
    autoRecoveryEnabled: false,
    sortOrder: "100",
    isDefault: false,
  };
}

function draftFromEnvironment(env: Environment): EnvironmentDraft {
  return {
    slug: env.slug,
    name: env.name,
    description: env.description,
    clusterIds: env.clusters.map((binding) => binding.clusterId),
    defaultClusterId: env.defaultClusterId,
    buildClusterId: env.buildClusterId || AUTO_BUILD_CLUSTER,
    registryId: env.registryId,
    repositoryPrefix: env.repositoryPrefix,
    baseDomain: env.baseDomain,
    defaultCpu: env.resourceDefault ? env.resourceDefault.cpuMillis.toString() : "250",
    defaultMemory: env.resourceDefault ? env.resourceDefault.memoryMib.toString() : "256",
    limitCpu: env.resourceLimits ? env.resourceLimits.cpuMillis.toString() : "2000",
    limitMemory: env.resourceLimits ? env.resourceLimits.memoryMib.toString() : "2048",
    autoRecoveryEnabled: env.autoRecoveryEnabled,
    sortOrder: String(env.sortOrder),
    isDefault: env.isDefault,
  };
}

// Toggles one cluster in the draft selection. Unchecking the current default
// cluster promotes the first remaining checked cluster so a default always
// exists while any cluster stays selected; checking the first cluster makes it
// the default automatically.
function toggleClusterSelection(draft: EnvironmentDraft, clusterId: string, checked: boolean): Partial<EnvironmentDraft> {
  const clusterIds = checked ? [...draft.clusterIds, clusterId] : draft.clusterIds.filter((id) => id !== clusterId);
  const patch: Partial<EnvironmentDraft> = { clusterIds };
  if (!clusterIds.includes(draft.defaultClusterId)) {
    patch.defaultClusterId = clusterIds[0] ?? "";
  }
  return patch;
}

function parseInteger(value: string, min: number, max: number): number | null {
  const trimmed = value.trim();
  if (!/^\d+$/.test(trimmed)) return null;
  const num = Number(trimmed);
  if (!Number.isSafeInteger(num) || num < min || num > max) return null;
  return num;
}

function formatResources(resources?: ExecutionResources): string {
  if (!resources) return "—";
  return `${resources.cpuMillis.toString()}m / ${resources.memoryMib.toString()} MiB`;
}

function validateRepositoryPrefix(value: string): string | undefined {
  const trimmed = value.trim();
  if (!trimmed) return undefined;
  if (trimmed.length > 200 || value !== trimmed || !REPO_PREFIX_PATTERN.test(trimmed)) {
    return "镜像仓库前缀须为规范小写路径（仅含小写字母、数字、._- 与 /，不含首尾空格），且不超过 200 个字符。";
  }
  return undefined;
}

function validateBaseDomain(value: string): string | undefined {
  const raw = value.trim();
  if (!raw) return undefined;
  if (raw.includes("://") || raw.includes("/")) {
    return "默认根域名不能包含协议头（如 https://）或路径，请仅填写域名本身（例如 dev.apps.example.com）。";
  }
  const normalized = raw.toLowerCase().replace(/\.$/, "");
  if (normalized.length > 253 || IPV4_PATTERN.test(normalized) || normalized.includes(":") || !normalized.includes(".")) {
    return "默认根域名须为合法的 ASCII DNS 域名（至少包含一个点，如 apps.example.com），不能为 IP 地址。";
  }
  for (const label of normalized.split(".")) {
    if (!DOMAIN_LABEL_PATTERN.test(label)) {
      return "默认根域名须为 ASCII DNS 名称（仅含小写字母、数字与连字符，国际域名请先转 punycode）。";
    }
  }
  return undefined;
}

function validateEnvironmentDraft(draft: EnvironmentDraft, mode: "create" | "edit"): EnvironmentFieldErrors {
  const errors: EnvironmentFieldErrors = {};
  if (mode === "create") {
    const slug = draft.slug.trim();
    if (!slug) {
      errors.slug = "请填写环境标识（slug），例如 dev 或 staging。";
    } else if (slug.length > ENV_SLUG_MAX_LEN || !ENV_SLUG_PATTERN.test(slug)) {
      errors.slug = "环境标识须以小写字母开头，仅含小写字母、数字与单个连字符，且不超过 20 个字符。";
    } else if (RESERVED_ENV_SLUGS.has(slug)) {
      errors.slug = `环境标识「${slug}」为平台保留名称，请改用其他标识（如 dev-app）。`;
    }
  }

  const name = draft.name.trim();
  if (!name) {
    errors.name = "请填写环境名称（1～64 个字符，例如开发环境）。";
  } else if ([...name].length > 64) {
    errors.name = "环境名称不能超过 64 个字符，请精简后重试。";
  }

  if ([...draft.description.trim()].length > 2000) {
    errors.description = "环境说明不能超过 2000 个字符，请精简后重试。";
  }

  if (!draft.clusterIds.length) {
    errors.clusterIds = "请至少勾选一个关联集群，以便应用可部署到该环境。";
  }
  if (!draft.defaultClusterId || !draft.clusterIds.includes(draft.defaultClusterId)) {
    errors.defaultClusterId = draft.clusterIds.length
      ? "请在已关联集群中选择一个默认集群。"
      : "请先勾选关联集群，再选择默认集群。";
  }
  if (!draft.registryId) {
    errors.registryId = "请选择输出镜像仓库，用于推送和拉取构建产物镜像。";
  }

  const prefixError = validateRepositoryPrefix(draft.repositoryPrefix);
  if (prefixError) errors.repositoryPrefix = prefixError;

  const domainError = validateBaseDomain(draft.baseDomain);
  if (domainError) errors.baseDomain = domainError;

  if (parseInteger(draft.sortOrder, 0, 1_000_000) === null) {
    errors.sortOrder = "排序值须为 0～1000000 之间的整数（数字越小越靠前）。";
  }

  const defaultCpu = parseInteger(draft.defaultCpu, 1, 1_000_000);
  const defaultMemory = parseInteger(draft.defaultMemory, 1, 1_048_576);
  const limitCpu = parseInteger(draft.limitCpu, 1, 1_000_000);
  const limitMemory = parseInteger(draft.limitMemory, 1, 1_048_576);

  if (defaultCpu === null) {
    errors.defaultCpu = "默认 CPU 须为 1～1000000 之间的正整数（毫核，例如 250）。";
  }
  if (defaultMemory === null) {
    errors.defaultMemory = "默认内存须为 1～1048576 之间的正整数（MiB，例如 256）。";
  }
  if (limitCpu === null) {
    errors.limitCpu = "CPU 上限须为 1～1000000 之间的正整数（毫核，例如 2000）。";
  }
  if (limitMemory === null) {
    errors.limitMemory = "内存上限须为 1～1048576 之间的正整数（MiB，例如 2048）。";
  }

  if (defaultCpu !== null && limitCpu !== null && defaultCpu > limitCpu) {
    errors.defaultCpu = `默认 CPU 不能大于 CPU 上限（${limitCpu}m），请调小默认值或提高上限。`;
    errors.limitCpu = `CPU 上限不能小于默认 CPU（${defaultCpu}m），请提高上限或调小默认值。`;
  }
  if (defaultMemory !== null && limitMemory !== null && defaultMemory > limitMemory) {
    errors.defaultMemory = `默认内存不能大于内存上限（${limitMemory} MiB），请调小默认值或提高上限。`;
    errors.limitMemory = `内存上限不能小于默认内存（${defaultMemory} MiB），请提高上限或调小默认值。`;
  }

  return errors;
}

function firstErrorMessage(errors: EnvironmentFieldErrors): string | undefined {
  for (const field of ALL_ENV_FIELDS) {
    if (errors[field]) return errors[field];
  }
  return undefined;
}

export function EnvironmentsPage() {
  const client = useQueryClient();
  const environmentsQuery = useRPC(InventoryService.method.listEnvironments, {});
  const clustersQuery = useRPC(InventoryService.method.listClusters, { limit: 100 });
  const registriesQuery = useRPC(InventoryService.method.listRegistries, { limit: 100 });

  const [createOpen, setCreateOpen] = useState(false);
  const [editing, setEditing] = useState<Environment>();
  const [settingDefaultId, setSettingDefaultId] = useState<string>();

  const environments = environmentsQuery.data?.environments ?? [];
  const clusters = clustersQuery.data?.clusters ?? [];
  const registries = registriesQuery.data?.registries ?? [];

  const clusterById = useMemo(() => new Map(clusters.map((cluster) => [cluster.id, cluster])), [clusters]);
  const registryById = useMemo(() => new Map(registries.map((registry) => [registry.id, registry])), [registries]);

  async function handleSetDefault(env: Environment) {
    if (settingDefaultId) return;
    setSettingDefaultId(env.id);
    try {
      await platform.inventory.setDefaultEnvironment({ environmentId: env.id });
      toast.success(`已将环境「${env.name}」设为默认环境`);
      await invalidateMethods(client, INVALIDATE_ENV_POLICY_METHODS);
    } catch (reason) {
      toast.error(errorMessage(reason));
    } finally {
      setSettingDefaultId(undefined);
    }
  }

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 flex-1">
          <h2 className="text-lg font-semibold">环境与集群</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            管理部署环境与关联集群（支持多选，含一个默认集群）、构建集群、输出镜像仓库及默认根域名的绑定关系；默认环境作为应用初始部署目标，不可直接删除。
          </p>
        </div>
        {!(environmentsQuery.data && environments.length === 0) && (
          <Button size="sm" className="shrink-0" onClick={() => setCreateOpen(true)}>
            <Plus />
            新建环境
          </Button>
        )}
      </div>

      <QueryState query={environmentsQuery} fallback={<TableSkeleton rows={3} cols={6} />}>
        {environments.length ? (
          <div className="overflow-x-auto">
            <DataTable
              label="部署环境与集群列表"
              rows={environments}
              columns={[
                {
                  id: "environment",
                  title: "环境",
                  cell: (env) => (
                    <div className="min-w-0 space-y-0.5">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="font-medium">{env.name}</span>
                        {env.isDefault && <Badge variant="secondary">默认</Badge>}
                      </div>
                      <code className="inline-code text-[11px] text-muted-foreground">{env.slug}</code>
                      {env.description && (
                        <p className="max-w-xs break-words text-xs text-muted-foreground">{env.description}</p>
                      )}
                    </div>
                  ),
                },
                {
                  id: "clusters",
                  title: "关联集群",
                  cell: (env) => {
                    const buildClusterLabel = env.buildClusterId
                      ? clusterById.get(env.buildClusterId)?.name || env.buildClusterId
                      : "自动选择";
                    return (
                      <div className="min-w-0 space-y-1">
                        <div className="flex flex-wrap gap-1.5">
                          {env.clusters.length ? (
                            env.clusters.map((binding) => (
                              <Badge
                                key={binding.clusterId}
                                variant={binding.isDefault ? "secondary" : "outline"}
                                className="gap-1 font-normal"
                              >
                                <span>{binding.clusterName || clusterById.get(binding.clusterId)?.name || binding.clusterId}</span>
                                {binding.isDefault && <span className="font-medium">默认</span>}
                              </Badge>
                            ))
                          ) : (
                            <span className="text-sm text-muted-foreground">—</span>
                          )}
                        </div>
                        <p className="text-xs text-muted-foreground">构建集群：{buildClusterLabel}</p>
                      </div>
                    );
                  },
                },
                {
                  id: "baseDomain",
                  title: "默认域名",
                  cell: (env) =>
                    env.baseDomain ? (
                      <code className="text-xs">{env.baseDomain}</code>
                    ) : (
                      <span className="text-sm text-muted-foreground">—</span>
                    ),
                },
                {
                  id: "registry",
                  title: "镜像仓库前缀",
                  cell: (env) => {
                    const registryName = registryById.get(env.registryId)?.name || env.registryId || "—";
                    return (
                      <div className="min-w-0 space-y-0.5">
                        <p className="text-sm">{registryName}</p>
                        <code className="block text-xs text-muted-foreground">{env.repositoryPrefix || "（根）"}</code>
                      </div>
                    );
                  },
                },
                {
                  id: "resources",
                  title: "默认/上限资源",
                  cell: (env) => (
                    <div className="min-w-0 space-y-1 text-xs tabular-nums">
                      <p>默认：{formatResources(env.resourceDefault)}</p>
                      <p className="text-muted-foreground">上限：{formatResources(env.resourceLimits)}</p>
                      <Badge variant={env.autoRecoveryEnabled ? "secondary" : "outline"} className="font-normal">
                        {env.autoRecoveryEnabled ? "自动恢复已启用" : "自动恢复未启用"}
                      </Badge>
                    </div>
                  ),
                },
                {
                  id: "actions",
                  title: "操作",
                  cell: (env) => (
                    <div className="flex flex-wrap gap-2">
                      {!env.isDefault && (
                        <Button
                          variant="outline"
                          size="sm"
                          disabled={settingDefaultId === env.id}
                          onClick={() => void handleSetDefault(env)}
                        >
                          <Star className="size-3.5" aria-hidden="true" />
                          设为默认
                        </Button>
                      )}
                      <Button variant="outline" size="sm" onClick={() => setEditing(env)}>
                        <Pencil className="size-3.5" aria-hidden="true" />
                        编辑
                      </Button>
                      <ConfirmAction
                        label="删除"
                        destructive
                        disabled={env.isDefault}
                        title={`删除环境「${env.name}」`}
                        description={`将删除部署环境「${env.name}」（${env.slug}）。若仍有应用绑定此环境，删除将被服务端拒绝。`}
                        successToast={`已删除环境「${env.name}」`}
                        onConfirm={async () => {
                          await platform.inventory.deleteEnvironment({ environmentId: env.id });
                          await invalidateMethods(client, ["ListEnvironments", "ResolveExecution"]);
                        }}
                      />
                    </div>
                  ),
                },
              ]}
            />
          </div>
        ) : (
          <Empty
            icon={<Layers className="size-5" />}
            title="尚无部署环境"
            description="新建环境并关联集群、输出镜像仓库与默认根域名，应用即可按环境隔离部署与晋级。"
          >
            <Button size="sm" onClick={() => setCreateOpen(true)}>
              <Plus />
              新建环境
            </Button>
          </Empty>
        )}
      </QueryState>

      <CreateEnvironmentDialog open={createOpen} onOpenChange={setCreateOpen} clusters={clusters} registries={registries} />
      <EditEnvironmentDialog environment={editing} onClose={() => setEditing(undefined)} clusters={clusters} registries={registries} />
    </div>
  );
}

function EnvironmentFormFields({
  idPrefix,
  mode,
  draft,
  errors,
  onChange,
  onBlur,
  clusters,
  registries,
}: {
  idPrefix: string;
  mode: "create" | "edit";
  draft: EnvironmentDraft;
  errors: EnvironmentFieldErrors;
  onChange: (patch: Partial<EnvironmentDraft>) => void;
  onBlur: (field: EnvironmentField) => void;
  clusters: Cluster[];
  registries: RegistryConnection[];
}) {
  const selectedClusters = clusters.filter((cluster) => draft.clusterIds.includes(cluster.id));
  return (
    <div className="space-y-4">
      <div className="grid gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-slug`}>环境标识（slug）</Label>
            {mode === "create" && <RequiredMark />}
          </div>
          {mode === "create" ? (
            <>
              <Input
                id={`${idPrefix}-slug`}
                placeholder="例如 dev 或 staging"
                value={draft.slug}
                aria-required="true"
                aria-invalid={!!errors.slug}
                aria-describedby={errors.slug ? `${idPrefix}-slug-error` : undefined}
                onBlur={() => onBlur("slug")}
                onChange={(event) => onChange({ slug: event.target.value })}
              />
              <FieldError id={`${idPrefix}-slug-error`} message={errors.slug} />
              {!errors.slug && (
                <p className="text-xs text-muted-foreground">小写字母开头，支持数字与单个连字符，创建后不可修改。</p>
              )}
            </>
          ) : (
            <div className="flex h-9 items-center rounded-md border bg-surface-subtle/60 px-3">
              <code className="text-xs text-muted-foreground">{draft.slug}</code>
            </div>
          )}
        </div>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-name`}>环境名称</Label>
            <RequiredMark />
          </div>
          <Input
            id={`${idPrefix}-name`}
            placeholder="例如 开发环境"
            value={draft.name}
            aria-required="true"
            aria-invalid={!!errors.name}
            aria-describedby={errors.name ? `${idPrefix}-name-error` : undefined}
            onBlur={() => onBlur("name")}
            onChange={(event) => onChange({ name: event.target.value })}
          />
          <FieldError id={`${idPrefix}-name-error`} message={errors.name} />
        </div>
      </div>

      <div className="space-y-1.5">
        <Label htmlFor={`${idPrefix}-description`}>环境说明</Label>
        <Textarea
          id={`${idPrefix}-description`}
          rows={2}
          placeholder="说明该环境的用途、目标集群位置或发布约束（选填）"
          value={draft.description}
          aria-invalid={!!errors.description}
          aria-describedby={errors.description ? `${idPrefix}-description-error` : undefined}
          onBlur={() => onBlur("description")}
          onChange={(event) => onChange({ description: event.target.value })}
        />
        <FieldError id={`${idPrefix}-description-error`} message={errors.description} />
      </div>

      <div className="space-y-1.5">
        <div className="flex items-center">
          <Label>关联集群</Label>
          <RequiredMark />
        </div>
        {clusters.length === 0 ? (
          <p className="text-xs text-muted-foreground">
            暂无已登记集群，请先前往{" "}
            <Link to="/platform/clusters" className="text-link font-medium">
              集群管理
            </Link>{" "}
            登记并接入集群。
          </p>
        ) : (
          <div
            className={
              errors.clusterIds
                ? "grid gap-2 rounded-md border border-destructive p-3 sm:grid-cols-2"
                : "grid gap-2 rounded-md border p-3 sm:grid-cols-2"
            }
            aria-invalid={!!errors.clusterIds}
            aria-describedby={errors.clusterIds ? `${idPrefix}-clusters-error` : undefined}
          >
            {clusters.map((cluster) => (
              <label
                key={cluster.id}
                htmlFor={`${idPrefix}-cluster-${cluster.id}`}
                className="flex cursor-pointer items-center gap-2.5 text-sm"
              >
                <Checkbox
                  id={`${idPrefix}-cluster-${cluster.id}`}
                  checked={draft.clusterIds.includes(cluster.id)}
                  onBlur={() => onBlur("clusterIds")}
                  onChange={(event) => {
                    onChange(toggleClusterSelection(draft, cluster.id, event.target.checked));
                    onBlur("clusterIds");
                    onBlur("defaultClusterId");
                  }}
                />
                <span className="min-w-0 truncate">
                  {cluster.name}
                  <span className="ml-1.5 text-xs text-muted-foreground">（{nodeStatusMeta(cluster.status).label}）</span>
                </span>
              </label>
            ))}
          </div>
        )}
        <FieldError id={`${idPrefix}-clusters-error`} message={errors.clusterIds} />
        {!errors.clusterIds && (
          <p className="text-xs text-muted-foreground">可多选；环境可部署到全部已关联集群，默认集群为应用初始部署目标。</p>
        )}
      </div>

      <div className="grid gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-default-cluster`}>默认集群</Label>
            <RequiredMark />
          </div>
          <Select
            value={draft.defaultClusterId}
            onOpenChange={(open) => {
              if (!open) onBlur("defaultClusterId");
            }}
            onValueChange={(value) => {
              onChange({ defaultClusterId: value });
              onBlur("defaultClusterId");
            }}
            disabled={!selectedClusters.length}
          >
            <SelectTrigger
              id={`${idPrefix}-default-cluster`}
              aria-label="默认集群"
              aria-required="true"
              aria-invalid={!!errors.defaultClusterId}
              aria-describedby={errors.defaultClusterId ? `${idPrefix}-default-cluster-error` : undefined}
              onBlur={() => onBlur("defaultClusterId")}
            >
              <SelectValue placeholder={selectedClusters.length ? "选择默认集群" : "请先关联集群"} />
            </SelectTrigger>
            <SelectContent>
              {selectedClusters.map((cluster) => (
                <SelectItem key={cluster.id} value={cluster.id}>
                  {cluster.name}（{nodeStatusMeta(cluster.status).label}）
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <FieldError id={`${idPrefix}-default-cluster-error`} message={errors.defaultClusterId} />
          {!errors.defaultClusterId && (
            <p className="text-xs text-muted-foreground">仅在已关联集群中选择；取消勾选默认集群时自动改选剩余集群中的第一个。</p>
          )}
        </div>

        <div className="space-y-1.5">
          <Label htmlFor={`${idPrefix}-build-cluster`}>构建集群（选填）</Label>
          <Select value={draft.buildClusterId} onValueChange={(value) => onChange({ buildClusterId: value })}>
            <SelectTrigger id={`${idPrefix}-build-cluster`} aria-label="构建集群">
              <SelectValue placeholder="自动选择" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={AUTO_BUILD_CLUSTER}>自动选择</SelectItem>
              {clusters.map((cluster) => (
                <SelectItem key={cluster.id} value={cluster.id}>
                  {cluster.name}（{nodeStatusMeta(cluster.status).label}）
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        </div>
      </div>

      <div className="grid gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-registry`}>输出镜像仓库</Label>
            <RequiredMark />
          </div>
          <Select
            value={draft.registryId}
            onOpenChange={(open) => {
              if (!open) onBlur("registryId");
            }}
            onValueChange={(value) => {
              onChange({ registryId: value });
              onBlur("registryId");
            }}
          >
            <SelectTrigger
              id={`${idPrefix}-registry`}
              aria-label="输出镜像仓库"
              aria-required="true"
              aria-invalid={!!errors.registryId}
              aria-describedby={errors.registryId ? `${idPrefix}-registry-error` : undefined}
              onBlur={() => onBlur("registryId")}
            >
              <SelectValue placeholder="选择输出镜像仓库" />
            </SelectTrigger>
            <SelectContent>
              {registries.map((registry) => (
                <SelectItem key={registry.id} value={registry.id}>
                  {registry.name}（{activeStatusMeta(registry.status).label}）
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <FieldError id={`${idPrefix}-registry-error`} message={errors.registryId} />
        </div>

        <div className="space-y-1.5">
          <Label htmlFor={`${idPrefix}-repo-prefix`}>镜像仓库前缀</Label>
          <Input
            id={`${idPrefix}-repo-prefix`}
            placeholder="例如 yumme-apps（选填）"
            value={draft.repositoryPrefix}
            aria-invalid={!!errors.repositoryPrefix}
            aria-describedby={errors.repositoryPrefix ? `${idPrefix}-repo-prefix-error` : undefined}
            onBlur={() => onBlur("repositoryPrefix")}
            onChange={(event) => onChange({ repositoryPrefix: event.target.value })}
          />
          <FieldError id={`${idPrefix}-repo-prefix-error`} message={errors.repositoryPrefix} />
          {!errors.repositoryPrefix && (
            <p className="text-xs text-muted-foreground">选填；规范小写仓库路径，不含空格。</p>
          )}
        </div>
      </div>

      <div className="grid gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <Label htmlFor={`${idPrefix}-base-domain`}>默认根域名</Label>
          <Input
            id={`${idPrefix}-base-domain`}
            placeholder="例如 dev.apps.example.com（选填）"
            value={draft.baseDomain}
            aria-invalid={!!errors.baseDomain}
            aria-describedby={errors.baseDomain ? `${idPrefix}-base-domain-error` : undefined}
            onBlur={() => onBlur("baseDomain")}
            onChange={(event) => onChange({ baseDomain: event.target.value })}
          />
          <FieldError id={`${idPrefix}-base-domain-error`} message={errors.baseDomain} />
          {!errors.baseDomain && (
            <p className="text-xs text-muted-foreground">选填；仅 DNS 根域名，不含协议与路径。</p>
          )}
        </div>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-sort-order`}>排序值</Label>
            <RequiredMark />
          </div>
          <Input
            id={`${idPrefix}-sort-order`}
            type="number"
            min={0}
            value={draft.sortOrder}
            aria-required="true"
            aria-invalid={!!errors.sortOrder}
            aria-describedby={errors.sortOrder ? `${idPrefix}-sort-order-error` : undefined}
            onBlur={() => onBlur("sortOrder")}
            onChange={(event) => onChange({ sortOrder: event.target.value })}
          />
          <FieldError id={`${idPrefix}-sort-order-error`} message={errors.sortOrder} />
          {!errors.sortOrder && (
            <p className="text-xs text-muted-foreground">数字越小，在环境切换列表中越靠前。</p>
          )}
        </div>
      </div>

      <div className="grid gap-4 sm:grid-cols-2">
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-default-cpu`}>默认 CPU（毫核）</Label>
            <RequiredMark />
          </div>
          <Input
            id={`${idPrefix}-default-cpu`}
            type="number"
            min={1}
            value={draft.defaultCpu}
            aria-required="true"
            aria-invalid={!!errors.defaultCpu}
            aria-describedby={errors.defaultCpu ? `${idPrefix}-default-cpu-error` : undefined}
            onBlur={() => onBlur("defaultCpu")}
            onChange={(event) => onChange({ defaultCpu: event.target.value })}
          />
          <FieldError id={`${idPrefix}-default-cpu-error`} message={errors.defaultCpu} />
        </div>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-default-memory`}>默认内存（MiB）</Label>
            <RequiredMark />
          </div>
          <Input
            id={`${idPrefix}-default-memory`}
            type="number"
            min={1}
            value={draft.defaultMemory}
            aria-required="true"
            aria-invalid={!!errors.defaultMemory}
            aria-describedby={errors.defaultMemory ? `${idPrefix}-default-memory-error` : undefined}
            onBlur={() => onBlur("defaultMemory")}
            onChange={(event) => onChange({ defaultMemory: event.target.value })}
          />
          <FieldError id={`${idPrefix}-default-memory-error`} message={errors.defaultMemory} />
        </div>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-limit-cpu`}>CPU 上限（毫核）</Label>
            <RequiredMark />
          </div>
          <Input
            id={`${idPrefix}-limit-cpu`}
            type="number"
            min={1}
            value={draft.limitCpu}
            aria-required="true"
            aria-invalid={!!errors.limitCpu}
            aria-describedby={errors.limitCpu ? `${idPrefix}-limit-cpu-error` : undefined}
            onBlur={() => onBlur("limitCpu")}
            onChange={(event) => onChange({ limitCpu: event.target.value })}
          />
          <FieldError id={`${idPrefix}-limit-cpu-error`} message={errors.limitCpu} />
        </div>
        <div className="space-y-1.5">
          <div className="flex items-center">
            <Label htmlFor={`${idPrefix}-limit-memory`}>内存上限（MiB）</Label>
            <RequiredMark />
          </div>
          <Input
            id={`${idPrefix}-limit-memory`}
            type="number"
            min={1}
            value={draft.limitMemory}
            aria-required="true"
            aria-invalid={!!errors.limitMemory}
            aria-describedby={errors.limitMemory ? `${idPrefix}-limit-memory-error` : undefined}
            onBlur={() => onBlur("limitMemory")}
            onChange={(event) => onChange({ limitMemory: event.target.value })}
          />
          <FieldError id={`${idPrefix}-limit-memory-error`} message={errors.limitMemory} />
        </div>
      </div>

      <div className="grid gap-3 sm:grid-cols-2">
        <div className="flex items-start justify-between gap-4 rounded-lg border p-3.5">
          <div className="space-y-1">
            <Label htmlFor={`${idPrefix}-auto-recovery`} className="font-medium">
              启用自动恢复
            </Label>
            <p className="text-xs leading-relaxed text-muted-foreground">
              允许该环境中的异常工作负载按策略自动恢复。
            </p>
          </div>
          <Switch
            id={`${idPrefix}-auto-recovery`}
            aria-label="启用自动恢复"
            checked={draft.autoRecoveryEnabled}
            onCheckedChange={(checked) => onChange({ autoRecoveryEnabled: checked })}
          />
        </div>

        {mode === "create" && (
          <div className="flex items-start justify-between gap-4 rounded-lg border p-3.5">
            <div className="space-y-1">
              <Label htmlFor={`${idPrefix}-is-default`} className="font-medium">
                设为默认环境
              </Label>
              <p className="text-xs leading-relaxed text-muted-foreground">
                创建后立即作为新建应用的默认部署环境。
              </p>
            </div>
            <Switch
              id={`${idPrefix}-is-default`}
              aria-label="设为默认环境"
              checked={draft.isDefault}
              onCheckedChange={(checked) => onChange({ isDefault: checked })}
            />
          </div>
        )}
      </div>
    </div>
  );
}

function CreateEnvironmentDialog({
  open,
  onOpenChange,
  clusters,
  registries,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  clusters: Cluster[];
  registries: RegistryConnection[];
}) {
  const client = useQueryClient();
  const [draft, setDraft] = useState<EnvironmentDraft>(emptyDraft);
  const [touched, setTouched] = useState<EnvironmentTouched>({});
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);

  const allErrors = useMemo(() => validateEnvironmentDraft(draft, "create"), [draft]);
  const visibleErrors = useMemo(() => {
    const shown: EnvironmentFieldErrors = {};
    for (const field of ALL_ENV_FIELDS) {
      if (touched[field] && allErrors[field]) shown[field] = allErrors[field];
    }
    return shown;
  }, [allErrors, touched]);

  function close(next: boolean) {
    if (submitting) return;
    onOpenChange(next);
    if (!next) {
      setError("");
      setTouched({});
    }
  }

  async function submit() {
    if (submitting) return;
    setTouched(allFieldsTouched());
    const validationError = firstErrorMessage(allErrors);
    if (validationError) {
      setError("请先修正标红的字段后再创建环境。");
      toast.error(validationError);
      requestAnimationFrame(() => {
        document.querySelector<HTMLElement>('[id^="create-env-"][aria-invalid="true"]')?.focus();
      });
      return;
    }
    setSubmitting(true);
    setError("");
    try {
      await platform.inventory.createEnvironment({
        slug: draft.slug.trim(),
        name: draft.name.trim(),
        description: draft.description.trim(),
        defaultClusterId: draft.defaultClusterId,
        buildClusterId: draft.buildClusterId === AUTO_BUILD_CLUSTER ? "" : draft.buildClusterId,
        clusterIds: [...draft.clusterIds],
        registryId: draft.registryId,
        repositoryPrefix: draft.repositoryPrefix.trim(),
        baseDomain: draft.baseDomain.trim(),
        resourceDefault: {
          cpuMillis: BigInt(draft.defaultCpu.trim()),
          memoryMib: BigInt(draft.defaultMemory.trim()),
        },
        resourceLimits: {
          cpuMillis: BigInt(draft.limitCpu.trim()),
          memoryMib: BigInt(draft.limitMemory.trim()),
        },
        autoRecoveryEnabled: draft.autoRecoveryEnabled,
        sortOrder: Number(draft.sortOrder.trim()),
        isDefault: draft.isDefault,
      });
      toast.success(`已创建环境「${draft.name.trim()}」`);
      onOpenChange(false);
      setDraft(emptyDraft());
      setTouched({});
      await invalidateMethods(client, INVALIDATE_ENV_POLICY_METHODS);
    } catch (reason) {
      const message = errorMessage(reason);
      setError(message);
      toast.error(message);
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={close}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>新建环境</DialogTitle>
          <DialogDescription>
            配置新部署环境关联的集群、输出镜像仓库、默认域名与资源配额。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <EnvironmentFormFields
            idPrefix="create-env"
            mode="create"
            draft={draft}
            errors={visibleErrors}
            onChange={(patch) => {
              setDraft((prev) => ({ ...prev, ...patch }));
              if (error) setError("");
            }}
            onBlur={(field) => setTouched((prev) => (prev[field] ? prev : { ...prev, [field]: true }))}
            clusters={clusters}
            registries={registries}
          />
          {error && <Notice tone="error">{error}</Notice>}
          <DialogFooter className="gap-2">
            <Button type="button" variant="outline" disabled={submitting} onClick={() => close(false)}>
              取消
            </Button>
            <Button type="button" disabled={submitting} onClick={() => void submit()}>
              {submitting ? "正在创建…" : "创建环境"}
            </Button>
          </DialogFooter>
        </div>
      </DialogContent>
    </Dialog>
  );
}

function EditEnvironmentDialog({
  environment,
  onClose,
  clusters,
  registries,
}: {
  environment: Environment | undefined;
  onClose: () => void;
  clusters: Cluster[];
  registries: RegistryConnection[];
}) {
  const client = useQueryClient();
  const [draft, setDraft] = useState<EnvironmentDraft>(emptyDraft);
  const [touched, setTouched] = useState<EnvironmentTouched>({});
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);

  // Seed once per opened environment ID so background refetches do not clobber in-flight edits.
  const latest = useRef(environment);
  latest.current = environment;
  const environmentId = environment?.id;
  useEffect(() => {
    const current = latest.current;
    if (current) {
      setDraft(draftFromEnvironment(current));
      setTouched({});
      setError("");
    }
  }, [environmentId]);

  const allErrors = useMemo(() => validateEnvironmentDraft(draft, "edit"), [draft]);
  const visibleErrors = useMemo(() => {
    const shown: EnvironmentFieldErrors = {};
    for (const field of ALL_ENV_FIELDS) {
      if (touched[field] && allErrors[field]) shown[field] = allErrors[field];
    }
    return shown;
  }, [allErrors, touched]);

  async function submit() {
    const current = latest.current;
    if (!current || submitting) return;
    setTouched(allFieldsTouched());
    const validationError = firstErrorMessage(allErrors);
    if (validationError) {
      setError("请先修正标红的字段后再保存更改。");
      toast.error(validationError);
      requestAnimationFrame(() => {
        document.querySelector<HTMLElement>('[id^="edit-env-"][aria-invalid="true"]')?.focus();
      });
      return;
    }
    setSubmitting(true);
    setError("");
    try {
      await platform.inventory.updateEnvironment({
        environmentId: current.id,
        name: draft.name.trim(),
        description: draft.description.trim(),
        defaultClusterId: draft.defaultClusterId,
        buildClusterId: draft.buildClusterId === AUTO_BUILD_CLUSTER ? "" : draft.buildClusterId,
        clusterIds: [...draft.clusterIds],
        registryId: draft.registryId,
        repositoryPrefix: draft.repositoryPrefix.trim(),
        baseDomain: draft.baseDomain.trim(),
        resourceDefault: {
          cpuMillis: BigInt(draft.defaultCpu.trim()),
          memoryMib: BigInt(draft.defaultMemory.trim()),
        },
        resourceLimits: {
          cpuMillis: BigInt(draft.limitCpu.trim()),
          memoryMib: BigInt(draft.limitMemory.trim()),
        },
        autoRecoveryEnabled: draft.autoRecoveryEnabled,
        sortOrder: Number(draft.sortOrder.trim()),
        expectedRevision: current.revision,
      });
      toast.success(`已更新环境「${draft.name.trim()}」`);
      onClose();
      await invalidateMethods(client, INVALIDATE_ENV_POLICY_METHODS);
    } catch (reason) {
      const message = errorMessage(reason);
      setError(message);
      toast.error(message);
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog
      open={!!environment}
      onOpenChange={(open) => {
        if (!open && !submitting) onClose();
      }}
    >
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>编辑环境</DialogTitle>
          <DialogDescription>
            修改环境「{environment?.name}」的集群关联、仓库前缀、默认域名与资源配额；环境标识不可修改。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <EnvironmentFormFields
            idPrefix="edit-env"
            mode="edit"
            draft={draft}
            errors={visibleErrors}
            onChange={(patch) => {
              setDraft((prev) => ({ ...prev, ...patch }));
              if (error) setError("");
            }}
            onBlur={(field) => setTouched((prev) => (prev[field] ? prev : { ...prev, [field]: true }))}
            clusters={clusters}
            registries={registries}
          />
          {error && <Notice tone="error">{error}</Notice>}
          <DialogFooter className="gap-2">
            <Button type="button" variant="outline" disabled={submitting} onClick={onClose}>
              取消
            </Button>
            <Button type="button" disabled={submitting} onClick={() => void submit()}>
              {submitting ? "正在保存…" : "保存更改"}
            </Button>
          </DialogFooter>
        </div>
      </DialogContent>
    </Dialog>
  );
}
