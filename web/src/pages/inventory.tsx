import { useState } from "react";
import { useBlocker } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import { Container, KeyRound, Plus, Server } from "lucide-react";
import { toast } from "sonner";
import { z } from "zod";
import {
  InventoryService,
  type Cluster,
  type RegistryConnection,
  type VerifyRegistryResponse,
  type RuntimeSetting,
} from "../gen/platform/v1/inventory_pb";
import { OAuthAdminService, type OIDCProvider } from "../gen/platform/v1/oauth_admin_pb";
import { errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import { publicOIDCProvidersOptions } from "../session";
import { activeStatusMeta, nodeStatusMeta } from "../lib/status";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Switch } from "../components/ui/switch";
import { Tooltip, TooltipContent, TooltipTrigger } from "../components/ui/tooltip";
import {
  ConfirmAction,
  DataForm,
  DataTable,
  Empty,
  Notice,
  Pager,
  QueryState,
  SecretOnce,
  required,
  type FieldDefinition,
} from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { DangerSection } from "../components/danger-section";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusBadge, StatusFromMeta } from "../components/status-badge";
import { useCursor } from "./workspaces";
import { ClusterMachines } from "./cluster-machines";

const integer = (min = 1, max = 1_000_000) =>
  z
    .string()
    .regex(/^\d+$/, "请输入整数")
    .refine((value) => Number(value) >= min && Number(value) <= max, `请输入 ${min}～${max} 的整数`);
const registryURL = required.refine((value) => {
  try {
    const url = new URL(value);
    return (
      url.protocol === "https:" &&
      !url.username &&
      !url.password &&
      !url.search &&
      !url.hash &&
      (url.pathname === "/" || !url.pathname)
    );
  } catch {
    return false;
  }
}, "使用 HTTPS 根地址，不包含账号、路径、查询或片段");
const registryFields = (registry?: RegistryConnection): FieldDefinition[] => [
  { name: "name", label: "仓库连接名称", value: registry?.name, required: true, schema: required.max(100) },
  {
    name: "url",
    label: "Registry HTTPS 地址",
    value: registry?.url,
    required: true,
    placeholder: "https://registry.example.com",
    schema: registryURL,
    hint: "不包含 repository 路径。",
  },
  {
    name: "repositoryPrefix",
    label: "仓库命名空间 / 前缀",
    value: registry?.repositoryPrefix,
    schema: z.string().max(200),
    hint: "小写 repository 路径；每个应用的镜像路径按不可变 ID 自动生成。",
  },
];

const JOIN_MODES = [
  { value: "auto", label: "自动识别 (auto)" },
  { value: "fresh-k3s", label: "全新安装 k3s (fresh-k3s)" },
  { value: "existing-k3s", label: "接入已有 k3s (existing-k3s)" },
  { value: "existing-k8s", label: "接入已有 Kubernetes (existing-k8s)" },
] as const;

const REGISTRY_PROVIDERS = [
  { value: "BUILTIN", label: "内置仓库 (registry:2)" },
  { value: "DOCKERHUB", label: "Docker Hub" },
  { value: "GHCR", label: "GitHub Container Registry (GHCR)" },
  { value: "HARBOR", label: "Harbor" },
  { value: "ACR", label: "阿里云 ACR" },
  { value: "CUSTOM", label: "自定义 OCI 仓库" },
] as const;

const REGISTRY_PROVIDER_HINTS: Record<string, string> = {
  BUILTIN: "内置 registry:2 由平台托管，用于默认镜像推送与拉取。",
  DOCKERHUB: "Docker Hub 示例：地址 https://registry-1.docker.io，前缀填写命名空间（如 your-org）。",
  GHCR: "GHCR 示例：地址 https://ghcr.io，前缀填写 GitHub 组织或用户名（如 your-org）。",
  HARBOR: "Harbor 示例：地址 https://harbor.example.com，前缀填写项目名（如 yumme-apps）。",
  ACR: "ACR 示例：地址 https://registry.cn-hangzhou.aliyuncs.com，前缀填写命名空间。",
  CUSTOM: "填写兼容 OCI Distribution 规范的 HTTPS 根地址与仓库前缀。",
};

const CACHE_MODES = [
  { value: "off", label: "关闭 (off)" },
  { value: "min", label: "精简缓存 (min)" },
  { value: "max", label: "全量缓存 (max)" },
] as const;

function cacheModeLabel(mode: string): string {
  return CACHE_MODES.find((item) => item.value === mode)?.label ?? (mode || "—");
}

function registryProviderLabel(provider: string, isBuiltin: boolean): string {
  if (isBuiltin || provider === "BUILTIN") return "内置仓库";
  return REGISTRY_PROVIDERS.find((item) => item.value === provider)?.label ?? (provider || "CUSTOM");
}

export function ClustersPage() {
  const { cursor, onPage } = useCursor();
  const query = useRPC(InventoryService.method.listClusters, { limit: 24, cursor });
  const [editing, setEditing] = useState<Cluster | "new">();
  const client = useQueryClient();
  const [registration, setRegistration] = useState("");
  const [joinMode, setJoinMode] = useState<string>("auto");
  const serverOrigin = typeof window !== "undefined" ? window.location.origin : "https://<console-host>";
  const joinCommand = `curl -fsSL ${serverOrigin}/join-cluster.sh | sudo bash -s -- --mode ${joinMode} --server ${serverOrigin} --token ${registration || "<TOKEN>"}`;

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h2 className="text-lg font-semibold">集群管理</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            登记资产与通过资格检查是分开的步骤；构建、运行、入口与采集能力按 worker 实测分别呈现。
          </p>
        </div>
        {!(query.data && query.data.clusters.length === 0) && (
          <Button size="sm" onClick={() => setEditing("new")}>
            <Plus />
            登记集群
          </Button>
        )}
      </div>

      {registration && (
        <div className="space-y-3">
          <SecretOnce title="集群注册令牌（仅一次展示）" value={registration} onDismiss={() => setRegistration("")} />
          <div className="space-y-3 rounded-lg border bg-surface-subtle/60 p-4">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div>
                <p className="text-sm font-medium">接入命令向导（join-cluster.sh）</p>
                <p className="text-xs text-muted-foreground">选择目标节点环境模式，生成对应的集群接入命令。</p>
              </div>
              <div className="w-full sm:w-64">
                <Select value={joinMode} onValueChange={setJoinMode}>
                  <SelectTrigger aria-label="集群接入模式">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    {JOIN_MODES.map((mode) => (
                      <SelectItem key={mode.value} value={mode.value}>
                        {mode.label}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
            </div>
            <CopyableValue value={joinCommand} label="集群接入命令" truncate={false} />
            <p className="text-xs leading-relaxed text-muted-foreground">
              请确保控制面 <code>:8443</code> 端口可达；接入已有 Kubernetes 集群（<code>--mode existing-k8s</code>）时，可附加{" "}
              <code>--ingress-namespace</code> 与 <code>--ingress-pod-selector</code> 指定入口控制器位置。
            </p>
          </div>
        </div>
      )}

      <Dialog open={!!editing} onOpenChange={(open) => !open && setEditing(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{editing === "new" ? "登记集群" : `编辑集群 · ${editing?.name}`}</DialogTitle>
            <DialogDescription>
              {editing === "new"
                ? "使用与实际 worker 一致的稳定身份标识；登记本身不自动安装 worker。"
                : "停用与重新启用需通过集群注册管理操作执行。"}
            </DialogDescription>
          </DialogHeader>
          {editing && (
            <div className="space-y-4">
              <DataForm
                key={editing === "new" ? "new" : `${editing.id}:${editing.revision}`}
                disabled={editing !== "new" && editing.status === "DISABLED"}
                toastSuccess={editing === "new" ? "已登记集群" : "已保存集群设置"}
                fields={[
                  { name: "name", label: "集群名称", value: editing === "new" ? "" : editing.name, required: true, schema: required.max(100) },
                  ...(editing === "new"
                    ? [{ name: "workerId", label: "Worker 身份标识", required: true, schema: required }]
                    : [
                        {
                          name: "status",
                          label: "调度状态",
                          value: editing.status,
                          required: true,
                          options: [
                            { value: "ACTIVE", label: "接收任务" },
                            { value: "DRAINING", label: "排空（不接新任务）" },
                          ],
                          schema: required,
                        },
                      ]),
                  {
                    name: "concurrencyMode",
                    label: "并发模式",
                    value: editing === "new" ? "AUTO" : editing.concurrencyMode || "AUTO",
                    required: true,
                    options: [
                      { value: "AUTO", label: "自动（按集群与构建池规格推算）" },
                      { value: "MANUAL", label: "手动（按下方容量上限固定）" },
                    ],
                    schema: required,
                  },
                  {
                    name: "capacity",
                    label: "任务容量",
                    type: "number",
                    required: true,
                    value: editing === "new" ? "1" : String(editing.capacity),
                    schema: integer(1, 1000),
                  },
                ]}
                submitLabel={editing === "new" ? "登记集群" : "保存集群设置"}
                onCancel={() => setEditing(undefined)}
                onSubmit={async (value) => {
                  if (editing === "new") {
                    await platform.inventory.createCluster({
                      name: value.name,
                      workerId: value.workerId,
                      concurrencyMode: value.concurrencyMode,
                      capacity: Number(value.capacity),
                    });
                  } else {
                    await platform.inventory.updateCluster({
                      clusterId: editing.id,
                      name: value.name,
                      status: value.status,
                      concurrencyMode: value.concurrencyMode,
                      capacity: Number(value.capacity),
                      expectedRevision: editing.revision,
                    });
                  }
                  setEditing(undefined);
                  await invalidateMethods(client, ["ListClusters", "ListRegistries", "GetCluster", "GetRegistry", "ResolveExecution"]);
                }}
              />
              {editing !== "new" && (
                <p className="text-xs text-muted-foreground">
                  Worker ID：<CopyableValue value={editing.workerId} label="Worker ID" truncate={false} />
                </p>
              )}
            </div>
          )}
        </DialogContent>
      </Dialog>

      <QueryState query={query} fallback={<TableSkeleton rows={3} cols={4} />}>
        {query.data?.clusters.length ? (
          <>
            <DataTable
              label="实例集群列表"
              rows={query.data.clusters}
              columns={[
                {
                  id: "cluster",
                  title: "集群 / 架构",
                  cell: (cluster) => (
                    <div className="space-y-1">
                      <p className="font-medium">{cluster.name}</p>
                      <CopyableValue value={cluster.workerId} label="Worker ID" head={12} tail={4} />
                      <p className="text-xs text-muted-foreground">
                        {cluster.os && cluster.arch ? `${cluster.os}/${cluster.arch}` : "尚未上报系统信息"} · 并发{" "}
                        {cluster.effectiveCapacity || cluster.capacity}
                        （{cluster.concurrencyMode === "MANUAL" ? "手动" : `自动 · 上报 ${cluster.autoCapacity || 1}`}）
                      </p>
                    </div>
                  ),
                },
                {
                  id: "status",
                  title: "状态 / 心跳",
                  cell: (cluster) => (
                    <div className="space-y-1.5">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <StatusFromMeta meta={nodeStatusMeta(cluster.status)} />
                        {cluster.hasActiveCertificate ? (
                          <StatusBadge label="已接入" tone="success" />
                        ) : cluster.certificateExpired ? (
                          <StatusBadge label="证书已过期" tone="warning" />
                        ) : cluster.certificateNotYetValid ? (
                          <StatusBadge label="证书未生效" tone="warning" />
                        ) : null}
                      </div>
                      <p className="text-xs text-muted-foreground">
                        最近心跳：<RelativeTime value={cluster.lastSeen} fallback="尚未连接" clampFuture />
                      </p>
                    </div>
                  ),
                },
                {
                  id: "ready",
                  title: "实测资格",
                  cell: (cluster) => (
                    <div className="max-w-sm space-y-1.5">
                      <div className="flex flex-wrap gap-1.5">
                        {(
                          [
                            ["构建", cluster.buildReady],
                            ["运行", cluster.runtimeReady],
                            ["入口", cluster.ingressReady],
                            ["采集", cluster.metricsReady],
                          ] as const
                        ).map(([label, ready]) => (
                          <StatusBadge key={label} label={label} tone={ready ? "success" : "neutral"} />
                        ))}
                      </div>
                      {cluster.readinessReason && (
                        <p className="text-xs text-muted-foreground">{cluster.readinessReason}</p>
                      )}
                    </div>
                  ),
                },
                {
                  id: "edit",
                  title: "管理",
                  cell: (cluster) => (
                    <div className="flex flex-wrap gap-2">
                      <Button variant="outline" size="sm" onClick={() => setEditing(cluster)}>
                        编辑
                      </Button>
                      {(() => {
                        const hasBlockingCert = cluster.hasUnrevokedCertificate || cluster.hasActiveCertificate;
                        const nonActive = cluster.status !== "ACTIVE";
                        if (hasBlockingCert || nonActive) {
                          const reason = nonActive
                            ? cluster.status === "DRAINING"
                              ? "该集群当前处于排空状态，仅接收任务（ACTIVE）状态的集群可创建注册令牌。"
                              : "该集群当前已停用，请先启用后再创建注册令牌。"
                            : cluster.certificateExpired && !cluster.hasActiveCertificate
                              ? "该集群仍持有已过期但未吊销的节点证书，如需重新签发请先吊销现有证书或停用后重新启用。"
                              : cluster.certificateNotYetValid && !cluster.hasActiveCertificate
                                ? "该集群仍持有尚未生效的节点证书，如需重新签发请先吊销现有证书或停用后重新启用。"
                                : "该集群已接入并持有有效节点证书，如需重新签发请先吊销现有证书或停用后重新启用。";
                          return (
                            <Tooltip>
                              <TooltipTrigger asChild>
                                <span tabIndex={0}>
                                  <Button variant="outline" size="sm" disabled>
                                    注册令牌
                                  </Button>
                                </span>
                              </TooltipTrigger>
                              <TooltipContent className="max-w-xs">{reason}</TooltipContent>
                            </Tooltip>
                          );
                        }
                        return (
                          <ConfirmAction
                            label="注册令牌"
                            title={`为 ${cluster.name} 创建注册令牌`}
                            description={`为 ${cluster.name} 创建短期一次性注册令牌。令牌仅用于注册该集群，不代表集群已通过资格检查。`}
                            onConfirm={async () => {
                              const result = await platform.enrollment.createClusterRegistration({ clusterId: cluster.id });
                              if (!result.token) throw new Error("服务端未返回注册令牌");
                              setRegistration(result.token);
                            }}
                          />
                        );
                      })()}
                      <ConfirmAction
                        label={cluster.status === "DISABLED" ? "启用" : "停用"}
                        destructive={cluster.status !== "DISABLED"}
                        successToast={cluster.status === "DISABLED" ? `已重新启用集群「${cluster.name}」` : `已停用集群「${cluster.name}」`}
                        description={
                          cluster.status === "DISABLED"
                            ? "重新启用后必须重新注册并通过资格检查，旧证书不会自动恢复。"
                            : "停用会收回此集群连接和执行能力，不冒称现有工作负载已停止。请确认业务影响。"
                        }
                        onConfirm={async () => {
                          if (cluster.status === "DISABLED") {
                            await platform.enrollment.enableCluster({ clusterId: cluster.id });
                          } else {
                            await platform.enrollment.disableCluster({ clusterId: cluster.id });
                          }
                          await invalidateMethods(client, ["ListClusters", "GetCluster", "ResolveExecution"]);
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
            icon={<Server className="size-5" />}
            title="尚未登记集群"
            description="登记实际 worker 的稳定身份，随后通过注册令牌连接并完成资格检查。"
          >
            <Button size="sm" onClick={() => setEditing("new")}>
              <Plus />
              登记集群
            </Button>
          </Empty>
        )}
      </QueryState>

      <ClusterMachines />

      <DangerSection
        title="撤销 Worker 证书"
        description="仅撤销指定证书序列号，不删除集群资产；此操作不可恢复，请核对序列号后提交。"
      >
        <div className="max-w-lg">
          <DataForm
            fields={[
              { name: "serial", label: "证书序列号", required: true, schema: required },
              { name: "confirmation", label: "再次输入证书序列号确认", required: true, schema: required },
            ]}
            submitLabel="撤销指定证书"
            toastSuccess="指定证书已撤销"
            successMessage="指定证书已撤销。"
            onSubmit={async (value) => {
              if (value.serial !== value.confirmation) throw new Error("两次输入的证书序列号不一致。");
              await platform.enrollment.revokeWorkerCertificate({ serial: value.serial });
              await invalidateMethods(client, ["ListClusters", "GetCluster", "ResolveExecution"]);
            }}
          />
        </div>
      </DangerSection>
    </div>
  );
}

export function RegistriesPage() {
  const { cursor, onPage } = useCursor();
  const query = useRPC(InventoryService.method.listRegistries, { limit: 24, cursor });
  const envQuery = useRPC(InventoryService.method.listEnvironments, {});
  const [editing, setEditing] = useState<RegistryConnection | "new">();
  const [replace, setReplace] = useState(false);
  const [provider, setProvider] = useState("CUSTOM");
  const [cacheMode, setCacheMode] = useState("off");
  const client = useQueryClient();
  const [verifying, setVerifying] = useState<RegistryConnection>();

  const envMap = new Map<string, string[]>();
  for (const env of envQuery.data?.environments ?? []) {
    if (!env.registryId) continue;
    const list = envMap.get(env.registryId) ?? [];
    list.push(env.name || env.slug);
    envMap.set(env.registryId, list);
  }

  function openNewRegistry() {
    setVerifying(undefined);
    setProvider("CUSTOM");
    setCacheMode("off");
    setReplace(true);
    setEditing("new");
  }

  function openEditRegistry(registry: RegistryConnection) {
    setVerifying(undefined);
    setProvider(registry.provider || (registry.isBuiltin ? "BUILTIN" : "CUSTOM"));
    setCacheMode(registry.cacheMode || "off");
    setReplace(false);
    setEditing(registry);
  }

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h2 className="text-lg font-semibold">输出镜像仓库</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            仓库连接、类型与凭据仅由全局管理员统一维护；新建或修改后需真实验证推送/读取连接。
          </p>
        </div>
        {!(query.data && query.data.registries.length === 0) && (
          <Button size="sm" onClick={openNewRegistry}>
            <Plus />
            添加仓库
          </Button>
        )}
      </div>

      <Dialog open={!!editing} onOpenChange={(open) => !open && setEditing(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{editing === "new" ? "添加输出仓库" : `编辑仓库 · ${editing?.name}`}</DialogTitle>
            <DialogDescription>连接凭据只写不回显；仓库类型创建后锁定不可变更，保存后请点击「验证连接」确认可用性。</DialogDescription>
          </DialogHeader>
          {editing && (
            <div className="space-y-4">
              <div className="grid gap-4 sm:grid-cols-2">
                <div className="space-y-1.5">
                  <Label htmlFor="registry-provider">仓库类型</Label>
                  <Select value={provider} onValueChange={setProvider} disabled={editing !== "new"}>
                    <SelectTrigger id="registry-provider" aria-label="仓库类型">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {REGISTRY_PROVIDERS.filter((item) => editing !== "new" || item.value !== "BUILTIN").map((item) => (
                        <SelectItem key={item.value} value={item.value}>
                          {item.label}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="registry-cache-mode">构建缓存模式</Label>
                  <Select value={cacheMode} onValueChange={setCacheMode}>
                    <SelectTrigger id="registry-cache-mode" aria-label="构建缓存模式">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {CACHE_MODES.map((item) => (
                        <SelectItem key={item.value} value={item.value}>
                          {item.label}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
              </div>
              <p className="text-xs text-muted-foreground">{REGISTRY_PROVIDER_HINTS[provider] ?? REGISTRY_PROVIDER_HINTS.CUSTOM}</p>
              {editing !== "new" && (
                <div className="flex items-center justify-between gap-3 rounded-md border bg-surface-subtle/60 px-3 py-2.5 text-sm">
                  <Label htmlFor="registry-replace-cred" className="cursor-pointer font-normal">
                    替换仓库凭据（未开启则保留原凭据）
                  </Label>
                  <Switch id="registry-replace-cred" checked={replace} onCheckedChange={setReplace} />
                </div>
              )}
              <DataForm
                key={`${editing === "new" ? "new" : `${editing.id}:${editing.revision}`}:${replace}`}
                toastSuccess={editing === "new" ? "已添加仓库连接" : "已保存仓库设置"}
                fields={[
                  ...registryFields(editing === "new" ? undefined : editing),
                  ...(editing === "new"
                    ? []
                    : [
                        {
                          name: "status",
                          label: "连接状态",
                          required: true,
                          value: editing.status,
                          options: [
                            { value: "ACTIVE", label: "启用" },
                            { value: "DISABLED", label: "停用" },
                          ],
                          schema: required,
                        },
                      ]),
                  ...(replace
                    ? [
                        { name: "username", label: "仓库用户名", schema: z.string().max(256) },
                        {
                          name: "password",
                          label: "仓库密码 / 访问令牌",
                          type: "password",
                          schema: z.string().max(65536),
                          hint: "只替换不回显。账号与密码同时提交，留空表示清空认证。",
                        },
                      ]
                    : []),
                ]}
                submitLabel={editing === "new" ? "添加仓库连接" : "保存仓库设置"}
                onCancel={() => setEditing(undefined)}
                onSubmit={async (value) => {
                  if (editing === "new") {
                    await platform.inventory.createRegistry({
                      name: value.name,
                      url: value.url,
                      repositoryPrefix: value.repositoryPrefix,
                      provider,
                      cacheMode,
                      username: value.username ?? "",
                      password: value.password ?? "",
                    });
                  } else {
                    await platform.inventory.updateRegistry({
                      registryId: editing.id,
                      name: value.name,
                      url: value.url,
                      repositoryPrefix: value.repositoryPrefix,
                      provider,
                      cacheMode,
                      status: value.status,
                      expectedRevision: editing.revision,
                      ...(replace ? { username: value.username, password: value.password } : {}),
                    });
                  }
                  setEditing(undefined);
                  await invalidateMethods(client, ["ListClusters", "ListRegistries", "GetCluster", "GetRegistry", "ResolveExecution"]);
                }}
              />
            </div>
          )}
        </DialogContent>
      </Dialog>

      <Dialog open={!!verifying} onOpenChange={(open) => !open && setVerifying(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>验证仓库连接 · {verifying?.name}</DialogTitle>
            <DialogDescription>检查当前配置对远端 Registry 的 HTTPS 连接与认证有效性。</DialogDescription>
          </DialogHeader>
          {verifying && <RegistryVerification key={`${verifying.id}:${verifying.revision}`} registry={verifying} onCancel={() => setVerifying(undefined)} />}
        </DialogContent>
      </Dialog>

      <QueryState query={query} fallback={<TableSkeleton rows={3} cols={6} />}>
        {query.data?.registries.length ? (
          <>
            <DataTable
              label="实例输出仓库"
              rows={query.data.registries}
              columns={[
                {
                  id: "name",
                  title: "仓库",
                  cell: (registry) => (
                    <div className="space-y-1">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <p className="font-medium">{registry.name}</p>
                        {registry.isBuiltin ? (
                          <Badge variant="secondary">内置仓库</Badge>
                        ) : (
                          <Badge variant="outline" className="font-normal">
                            {registryProviderLabel(registry.provider, false)}
                          </Badge>
                        )}
                      </div>
                      <code className="block text-xs text-muted-foreground">{registry.url}</code>
                      <p className="text-xs text-muted-foreground">前缀：{registry.repositoryPrefix || "（根）"}</p>
                    </div>
                  ),
                },
                {
                  id: "cacheMode",
                  title: "缓存模式",
                  cell: (registry) => <span className="text-xs">{cacheModeLabel(registry.cacheMode)}</span>,
                },
                {
                  id: "environments",
                  title: "关联环境",
                  cell: (registry) => {
                    const linked = envMap.get(registry.id) ?? [];
                    if (!linked.length) return <span className="text-xs text-muted-foreground">—</span>;
                    return (
                      <div className="flex flex-wrap gap-1">
                        {linked.map((name) => (
                          <Badge key={name} variant="outline" className="font-normal">
                            {name}
                          </Badge>
                        ))}
                      </div>
                    );
                  },
                },
                {
                  id: "status",
                  title: "状态",
                  cell: (registry) => <StatusFromMeta meta={activeStatusMeta(registry.status)} />,
                },
                {
                  id: "credential",
                  title: "凭据 / 验证",
                  cell: (registry) => (
                    <div className="space-y-1 text-xs">
                      <p>{registry.credentialConfigured ? "已配置认证凭据" : "未配置认证凭据"}</p>
                      {registry.verifiedAt ? (
                        <StatusBadge label="已验证" tone="success" />
                      ) : (
                        <StatusBadge label="待验证" tone="warning" />
                      )}
                    </div>
                  ),
                },
                {
                  id: "edit",
                  title: "管理",
                  cell: (registry) => (
                    <div className="flex flex-wrap gap-2">
                      <Button variant="outline" size="sm" onClick={() => openEditRegistry(registry)}>
                        编辑
                      </Button>
                      <Button
                        variant="outline"
                        size="sm"
                        disabled={registry.status !== "ACTIVE"}
                        onClick={() => {
                          setEditing(undefined);
                          setVerifying(registry);
                        }}
                      >
                        验证连接
                      </Button>
                      {!registry.isBuiltin && (
                        <ConfirmAction
                          label="删除"
                          destructive
                          title={`删除外部仓库 · ${registry.name}`}
                          description={`确认删除外部镜像仓库「${registry.name}」吗？若仍有环境引用该仓库，服务端将拒绝删除。`}
                          successToast={`已删除仓库「${registry.name}」`}
                          onConfirm={async () => {
                            await platform.inventory.deleteRegistry({
                              registryId: registry.id,
                              expectedRevision: registry.revision,
                            });
                            await invalidateMethods(client, ["ListRegistries", "GetRegistry", "ListEnvironments", "ResolveExecution"]);
                          }}
                        />
                      )}
                    </div>
                  ),
                },
              ]}
            />
            <Pager cursor={cursor} nextCursor={query.data.nextCursor} onPage={onPage} />
          </>
        ) : (
          <Empty
            icon={<Container className="size-5" />}
            title="尚未配置输出仓库"
            description="添加真实 Registry 连接并验证认证，作为应用构建镜像的统一输出位置。"
          >
            <Button size="sm" onClick={openNewRegistry}>
              <Plus />
              添加仓库
            </Button>
          </Empty>
        )}
      </QueryState>
    </div>
  );
}

function RegistryVerification({ registry, onCancel }: { registry: RegistryConnection; onCancel: () => void }) {
  const client = useQueryClient();
  const [result, setResult] = useState<VerifyRegistryResponse>();
  return (
    <div className="space-y-4">
      <DataForm
        fields={[
          {
            name: "reference",
            label: "读取验证引用（选填）",
            schema: z.string().trim().max(1024),
            hint: "可填写此仓库中的镜像引用以一并验证读取；留空时检查 HTTPS 连接和认证。",
          },
        ]}
        submitLabel="开始验证"
        onCancel={onCancel}
        onSubmit={async (values) => {
          setResult(undefined);
          const response = await platform.inventory.verifyRegistry({
            registryId: registry.id,
            expectedRevision: registry.revision,
            readReference: values.reference,
          });
          setResult(response);
          await invalidateMethods(client, ["ListRegistries", "GetRegistry", "ResolveExecution", "ListAuditEvents"]);
        }}
      />
      {result && (
        <Notice tone={result.ok ? "success" : "error"}>
          {result.ok
            ? result.readVerified
              ? "仓库连接、认证及镜像读取均已通过。"
              : "仓库连接和认证已通过。"
            : result.message || "仓库验证失败，请检查地址、认证凭据和镜像引用。"}
        </Notice>
      )}
    </div>
  );
}

const issuerURL = required.refine((value) => {
  try {
    const url = new URL(value);
    return (
      (url.protocol === "https:" || url.protocol === "http:") && !url.username && !url.password && !url.search && !url.hash
    );
  } catch {
    return false;
  }
}, "请填写可访问的 OIDC issuer 根地址（http/https，不含账号、查询或片段）");
const oidcScopes = (value: string) =>
  value
    .split(/[\s,]+/)
    .map((scope) => scope.trim())
    .filter(Boolean);
const splitScopes = (value: string) => oidcScopes(value).join(" ");
const providerFields = (provider?: OIDCProvider): FieldDefinition[] => [
  { name: "displayName", label: "显示名称", value: provider?.displayName, required: true, schema: required.max(100) },
  {
    name: "issuer",
    label: "Issuer 根地址",
    value: provider?.issuer,
    required: true,
    placeholder: "https://idp.example.com",
    schema: issuerURL.max(1024),
    hint: "发现端点按 {issuer}/.well-known/openid-configuration 访问。",
  },
  {
    name: "clientId",
    label: "客户端 ID（client_id）",
    value: provider?.clientId,
    required: true,
    schema: required.max(512),
  },
  {
    name: "scopes",
    label: "授权范围（空格或逗号分隔）",
    value: provider?.scopes.length ? provider.scopes.join(" ") : "openid profile email",
    schema: z.string().max(1024),
    hint: "至少包含 openid；常用组合：openid profile email。",
  },
];

// OIDC 身份源管理：提供商保存在数据库并热加载，登录页按启用状态展示对应按钮。
export function OIDCProvidersPage() {
  const client = useQueryClient();
  const query = useRPC(OAuthAdminService.method.listOIDCProviders, {});
  const [editing, setEditing] = useState<OIDCProvider | "new">();
  const [autoProvision, setAutoProvision] = useState(false);
  const [enabled, setEnabled] = useState(true);
  const openNew = () => {
    setAutoProvision(false);
    setEnabled(true);
    setEditing("new");
  };
  const openEdit = (provider: OIDCProvider) => {
    setAutoProvision(provider.autoProvision);
    setEnabled(provider.enabled);
    setEditing(provider);
  };
  const refresh = () =>
    Promise.all([
      invalidateMethods(client, ["ListOIDCProviders", "ListAuditEvents"]),
      client.invalidateQueries({ queryKey: publicOIDCProvidersOptions.queryKey }),
    ]);

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h2 className="text-lg font-semibold">OIDC 身份源</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            配置外部 OIDC 提供方供登录页与账户绑定使用；保存后立即生效，无需重启控制面。
          </p>
        </div>
        {!(query.data && query.data.providers.length === 0) && (
          <Button size="sm" onClick={openNew}>
            <Plus />
            添加身份源
          </Button>
        )}
      </div>

      <Dialog open={!!editing} onOpenChange={(open) => !open && setEditing(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{editing === "new" ? "添加 OIDC 身份源" : `编辑身份源 · ${editing?.name}`}</DialogTitle>
            <DialogDescription>
              {editing === "new"
                ? "客户端密钥只写不回显；名称是稳定标识，创建后不可修改。"
                : "客户端密钥留空表示保留原密钥；填写任意值（含清空）都会替换。"}
            </DialogDescription>
          </DialogHeader>
          {editing && (
            <div className="space-y-4">
              <DataForm
                key={editing === "new" ? "new" : `${editing.id}:${editing.updatedAt}`}
                toastSuccess={editing === "new" ? "已添加 OIDC 身份源" : "已保存 OIDC 身份源"}
                fields={[
                  ...(editing === "new"
                    ? [
                        {
                          name: "name",
                          label: "标识名称",
                          required: true,
                          value: "",
                          schema: required.regex(
                            /^[a-z][a-z0-9_-]{0,62}$/,
                            "使用小写字母开头的 1～63 位小写字母、数字、中划线或下划线",
                          ),
                          hint: "用于登录地址与身份绑定，创建后不可修改。",
                        },
                      ]
                    : []),
                  ...providerFields(editing === "new" ? undefined : editing),
                  ...(editing === "new"
                    ? [
                        {
                          name: "clientSecret",
                          label: "客户端密钥（client_secret）",
                          type: "password",
                          required: true,
                          schema: required.max(2048),
                          hint: "只写不回显；保存后不再展示。",
                        },
                      ]
                    : [
                        {
                          name: "clientSecret",
                          label: "替换客户端密钥（留空保留原密钥）",
                          type: "password",
                          schema: z.string().max(2048),
                          hint: "留空保留已存密钥；填写任意值（含空字符串）都会替换原密钥。",
                        },
                      ]),
                ]}
                submitLabel={editing === "new" ? "添加身份源" : "保存身份源"}
                onCancel={() => setEditing(undefined)}
                onSubmit={async (value) => {
                  if (editing === "new") {
                    await platform.oauthAdmin.createOIDCProvider({
                      name: value.name,
                      displayName: value.displayName,
                      issuer: value.issuer,
                      clientId: value.clientId,
                      clientSecret: value.clientSecret,
                      scopes: oidcScopes(value.scopes),
                      enabled,
                      autoProvision,
                    });
                  } else {
                    await platform.oauthAdmin.updateOIDCProvider({
                      id: editing.id,
                      displayName: value.displayName,
                      issuer: value.issuer,
                      clientId: value.clientId,
                      ...(value.clientSecret === "" ? {} : { clientSecret: value.clientSecret }),
                      scopes: oidcScopes(value.scopes),
                      enabled,
                      autoProvision,
                    });
                  }
                  setEditing(undefined);
                  await refresh();
                }}
              >
                <div className="flex items-start justify-between gap-4 rounded-lg border p-3.5">
                  <div className="space-y-1">
                    <Label htmlFor="oidc-enabled" className="font-medium">
                      启用该身份源
                    </Label>
                    <p className="text-xs leading-relaxed text-muted-foreground">
                      启用后登录页展示对应登录按钮；停用不影响已建立的身份绑定。
                    </p>
                  </div>
                  <Switch id="oidc-enabled" aria-label="启用该身份源" checked={enabled} onCheckedChange={setEnabled} />
                </div>
                <div className="flex items-start justify-between gap-4 rounded-lg border p-3.5">
                  <div className="space-y-1">
                    <Label htmlFor="oidc-auto-provision" className="font-medium">
                      首次登录自动建户
                    </Label>
                    <p className="text-xs leading-relaxed text-muted-foreground">
                      未绑定本地账户的外部身份首次登录时按 subject 自动创建普通用户；关闭则仅允许已绑定账户登录。
                    </p>
                  </div>
                  <Switch
                    id="oidc-auto-provision"
                    aria-label="首次登录自动建户"
                    checked={autoProvision}
                    onCheckedChange={setAutoProvision}
                  />
                </div>
              </DataForm>
            </div>
          )}
        </DialogContent>
      </Dialog>

      <QueryState query={query} fallback={<TableSkeleton rows={3} cols={5} />}>
        {query.data?.providers.length ? (
          <DataTable
            label="OIDC 身份源"
            rows={query.data.providers}
            columns={[
              {
                id: "provider",
                title: "身份源",
                cell: (provider) => (
                  <div className="space-y-0.5">
                    <p className="font-medium">{provider.displayName || provider.name}</p>
                    <code className="text-xs text-muted-foreground">{provider.name}</code>
                  </div>
                ),
              },
              {
                id: "issuer",
                title: "Issuer / 客户端",
                cell: (provider) => (
                  <div className="space-y-0.5 text-xs">
                    <code className="block max-w-xs truncate text-muted-foreground">{provider.issuer}</code>
                    <CopyableValue value={provider.clientId} label="客户端 ID" head={12} tail={4} />
                  </div>
                ),
              },
              {
                id: "scopes",
                title: "授权范围",
                cell: (provider) => (
                  <div className="flex flex-wrap gap-1">
                    {provider.scopes.length ? (
                      provider.scopes.map((scope) => (
                        <code key={scope} className="inline-code text-[11px]">
                          {scope}
                        </code>
                      ))
                    ) : (
                      <span className="text-xs text-muted-foreground">—</span>
                    )}
                  </div>
                ),
              },
              {
                id: "status",
                title: "状态",
                cell: (provider) => (
                  <div className="space-y-1 text-xs">
                    <StatusBadge label={provider.enabled ? "已启用" : "已停用"} tone={provider.enabled ? "success" : "neutral"} />
                    {provider.secretConfigured && <StatusBadge label="密钥已配置" tone="info" />}
                    {provider.autoProvision && <StatusBadge label="自动建户" tone="info" />}
                  </div>
                ),
              },
              {
                id: "updatedAt",
                title: "更新时间",
                cell: (provider) => <RelativeTime value={provider.updatedAt} clampFuture className="text-xs text-muted-foreground" />,
              },
              {
                id: "actions",
                title: "管理",
                cell: (provider) => (
                  <div className="flex flex-wrap gap-2">
                    <Button variant="outline" size="sm" onClick={() => openEdit(provider)}>
                      编辑
                    </Button>
                    <ConfirmAction
                      label="删除"
                      destructive
                      successToast={`已删除身份源「${provider.name}」`}
                      description={`删除「${provider.displayName || provider.name}」后登录页立即移除对应按钮，已绑定的外部身份保留但无法再经此身份源登录。`}
                      onConfirm={async () => {
                        await platform.oauthAdmin.deleteOIDCProvider({ id: provider.id });
                        await refresh();
                      }}
                    />
                  </div>
                ),
              },
            ]}
          />
        ) : (
          <Empty
            icon={<KeyRound className="size-5" />}
            title="尚未配置 OIDC 身份源"
            description="接入企业或团队 OIDC 提供方后，成员可在登录页使用对应身份一键登录。"
          >
            <Button size="sm" onClick={openNew}>
              <Plus />
              添加身份源
            </Button>
          </Empty>
        )}
      </QueryState>
    </div>
  );
}

function RuntimeSettingsEditor({ setting }: { setting: RuntimeSetting }) {
  const client = useQueryClient();
  const [days, setDays] = useState(String(setting.auditRetentionDays));
  const [enabled, setEnabled] = useState(setting.oauthEnabled);
  const [offlineDays, setOfflineDays] = useState(String(setting.oauthOfflineMaxDays));
  const [saving, setSaving] = useState(false);
  const [justSaved, setJustSaved] = useState(false);
  const [error, setError] = useState("");
  const auditValid = /^\d+$/.test(days) && Number(days) >= 1 && Number(days) <= 36500;
  const offlineValid = /^\d+$/.test(offlineDays) && Number(offlineDays) >= 1 && Number(offlineDays) <= 30;
  const dirty = !justSaved && (
    days !== String(setting.auditRetentionDays) ||
    enabled !== setting.oauthEnabled ||
    offlineDays !== String(setting.oauthOfflineMaxDays)
  );
  const navigation = useBlocker({ shouldBlockFn: () => dirty, enableBeforeUnload: dirty, withResolver: true });

  async function save() {
    if (!auditValid || !offlineValid || !dirty || saving) return;
    setSaving(true);
    setError("");
    try {
      await platform.inventory.updateRuntimeSetting({
        auditRetentionDays: Number(days),
        oauthEnabled: enabled,
        oauthOfflineMaxDays: Number(offlineDays),
        expectedRevision: setting.revision,
      });
      setJustSaved(true);
      toast.success("运行时设置已保存。");
      await Promise.all([
        invalidateMethods(client, ["GetRuntimeSetting", "ListAuditEvents"]),
        client.invalidateQueries({ queryKey: ["external-login-enabled"] }),
        client.invalidateQueries({ queryKey: publicOIDCProvidersOptions.queryKey }),
      ]);
    } catch (cause) {
      setError(errorMessage(cause));
    } finally {
      setSaving(false);
    }
  }

  return (
    <section aria-label="实例策略" className="stack rounded-lg border p-4">
      <Dialog open={navigation.status === "blocked"} onOpenChange={(open) => !open && navigation.reset?.()}>
        <DialogContent className="w-[calc(100%-2rem)]">
          <DialogHeader>
            <DialogTitle>离开运行时设置？</DialogTitle>
            <DialogDescription>当前仍有未保存的设置更改，离开后修改会丢失。</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => navigation.reset?.()}>
              继续编辑
            </Button>
            <Button variant="destructive" onClick={() => navigation.proceed?.()}>
              放弃改动并离开
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
      <form
        className="stack"
        noValidate
        onSubmit={(event) => {
          event.preventDefault();
          void save();
        }}
      >
        <div className="flex flex-wrap items-center justify-between gap-2">
          <h3 className="font-medium">登录与授权</h3>
          <span className="text-xs text-muted-foreground">修订 v{setting.revision.toString()}</span>
        </div>
        <div className="flex items-center justify-between gap-3">
          <Label htmlFor="oauth-enabled">允许 OAuth 授权与 OIDC 登录</Label>
          <Switch id="oauth-enabled" checked={enabled} disabled={saving}
            onCheckedChange={(value) => { setEnabled(value); setJustSaved(false); }} />
        </div>
        <p className="text-sm text-muted-foreground">
          关闭后暂停外部登录和 OAuth 令牌访问。本地账号和个人访问令牌（PAT）仍可使用。
        </p>
        {!enabled && setting.oauthEnabled && (
          <Notice tone="warning">保存前请确认有可用的本地管理员账号。重新开启后，未过期且未撤销的授权可继续使用。</Notice>
        )}
        <div className="space-y-2">
          <div className="flex items-center">
            <Label htmlFor="offline-limit">离线授权天数上限</Label>
            <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
          </div>
          <Input id="offline-limit" inputMode="numeric" className="max-w-xs" disabled={saving} value={offlineDays}
            aria-invalid={!offlineValid} aria-describedby={offlineValid ? "offline-hint" : "offline-error"}
            onChange={(event) => { setJustSaved(false); setOfflineDays(event.target.value); }} />
          {!offlineValid && <p className="text-sm text-destructive" role="alert" id="offline-error">离线授权天数上限请输入 1～30 的整数。</p>}
          <p id="offline-hint" className="text-sm text-muted-foreground">默认 30 天。新授权按保存后的上限执行，已有授权的到期时间保持不变。</p>
        </div>
        <div className="space-y-2 border-t pt-4">
          <h3 className="font-medium">审计</h3>
          <div className="flex items-center">
            <Label htmlFor="audit-days">审计事件保留天数</Label>
            <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
          </div>
          <Input id="audit-days" inputMode="numeric" className="max-w-xs" disabled={saving} value={days}
            aria-invalid={!auditValid} aria-describedby={auditValid ? "audit-hint" : "audit-error"}
            onChange={(event) => { setJustSaved(false); setDays(event.target.value); }} />
          {!auditValid && <p className="text-sm text-destructive" role="alert" id="audit-error">审计事件保留天数请输入 1～36500 的整数。</p>}
          <p id="audit-hint" className="text-sm text-muted-foreground">默认保留 90 天。缩短期限后，下次清理将永久删除超期事件。</p>
        </div>
        {error && <Notice tone="error">{error}</Notice>}
        <div><Button type="submit" disabled={!auditValid || !offlineValid || saving || !dirty}>保存设置</Button></div>
      </form>
    </section>
  );
}

export function RuntimeSettingsPage() {
  const query = useRPC(InventoryService.method.getRuntimeSetting, {});

  return (
    <div className="stack max-w-3xl">
      <div>
        <h2 className="text-lg font-semibold">运行时设置</h2>
        <p className="mt-1 text-sm text-muted-foreground">
          设置适用于整个实例，保存后无需重启。
        </p>
      </div>
      <QueryState query={query}>
        {query.data?.setting && <RuntimeSettingsEditor key={query.data.setting.revision.toString()} setting={query.data.setting} />}
      </QueryState>
    </div>
  );
}
