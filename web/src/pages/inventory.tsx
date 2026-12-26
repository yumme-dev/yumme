import { useState } from "react";
import { useBlocker } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import { Container, KeyRound, Lock, Plus, Server, Trash2 } from "lucide-react";
import { z } from "zod";
import {
  InventoryService,
  type Cluster,
  type RegistryConnection,
  type VerifyRegistryResponse,
  type RuntimeSetting,
} from "../gen/platform/v1/inventory_pb";
import { OAuthAdminService, type OIDCProvider } from "../gen/platform/v1/oauth_admin_pb";
import { platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import { activeStatusMeta, nodeStatusMeta } from "../lib/status";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Textarea } from "../components/ui/textarea";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Switch } from "../components/ui/switch";
import {
  ConfirmAction,
  DataForm,
  DataTable,
  Empty,
  Loading,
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

export function ClustersPage() {
  const { cursor, onPage } = useCursor();
  const query = useRPC(InventoryService.method.listClusters, { limit: 24, cursor });
  const [editing, setEditing] = useState<Cluster | "new">();
  const client = useQueryClient();
  const [registration, setRegistration] = useState("");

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
        <SecretOnce title="集群注册令牌（仅一次展示）" value={registration} onDismiss={() => setRegistration("")} />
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
                      <StatusFromMeta meta={nodeStatusMeta(cluster.status)} />
                      <p className="text-xs text-muted-foreground">
                        最近心跳：<RelativeTime value={cluster.lastSeen} fallback="尚未连接" />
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
                      <ConfirmAction
                        label="注册令牌"
                        disabled={cluster.status === "DISABLED"}
                        title={`为 ${cluster.name} 创建注册令牌`}
                        description={`为 ${cluster.name} 创建短期一次性注册令牌。令牌仅用于注册该集群，不代表集群已通过资格检查。`}
                        onConfirm={async () => {
                          const result = await platform.enrollment.createClusterRegistration({ clusterId: cluster.id });
                          if (!result.token) throw new Error("服务端未返回注册令牌");
                          setRegistration(result.token);
                        }}
                      />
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
  const [editing, setEditing] = useState<RegistryConnection | "new">();
  const [replace, setReplace] = useState(false);
  const client = useQueryClient();
  const [verifying, setVerifying] = useState<RegistryConnection>();

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h2 className="text-lg font-semibold">输出镜像仓库</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            仓库连接与凭据仅由全局管理员维护；新建或修改后需真实验证推送/读取连接。
          </p>
        </div>
        {!(query.data && query.data.registries.length === 0) && (
          <Button
            size="sm"
            onClick={() => {
              setVerifying(undefined);
              setEditing("new");
              setReplace(true);
            }}
          >
            <Plus />
            添加仓库
          </Button>
        )}
      </div>

      <Dialog open={!!editing} onOpenChange={(open) => !open && setEditing(undefined)}>
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <DialogHeader>
            <DialogTitle>{editing === "new" ? "添加输出仓库" : `编辑仓库 · ${editing?.name}`}</DialogTitle>
            <DialogDescription>连接凭据只写不回显；保存后请点击「验证连接」确认可用性。</DialogDescription>
          </DialogHeader>
          {editing && (
            <div className="space-y-4">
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
                      username: value.username ?? "",
                      password: value.password ?? "",
                    });
                  } else {
                    await platform.inventory.updateRegistry({
                      registryId: editing.id,
                      name: value.name,
                      url: value.url,
                      repositoryPrefix: value.repositoryPrefix,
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

      <QueryState query={query} fallback={<TableSkeleton rows={3} cols={4} />}>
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
                    <div className="space-y-0.5">
                      <p className="font-medium">{registry.name}</p>
                      <code className="block text-xs text-muted-foreground">{registry.url}</code>
                      <p className="text-xs text-muted-foreground">前缀：{registry.repositoryPrefix || "（根）"}</p>
                    </div>
                  ),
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
                      <Button
                        variant="outline"
                        size="sm"
                        onClick={() => {
                          setVerifying(undefined);
                          setEditing(registry);
                          setReplace(false);
                        }}
                      >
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
            <Button
              size="sm"
              onClick={() => {
                setEditing("new");
                setReplace(true);
              }}
            >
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
  const refresh = () => invalidateMethods(client, ["ListOIDCProviders", "ListPublicOIDCProviders", "ListAuditEvents"]);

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
                cell: (provider) => <RelativeTime value={provider.updatedAt} className="text-xs text-muted-foreground" />,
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

// 防御式 JSON 解析：输入非法时返回原文，保证渲染与提交路径不会因格式异常抛错。
function safePrettyJson(raw: string | undefined): string {
  if (!raw) return "";
  try {
    return JSON.stringify(JSON.parse(raw), null, 2);
  } catch {
    return raw;
  }
}
function safeCompactJson(raw: string): string {
  try {
    return JSON.stringify(JSON.parse(raw));
  } catch {
    return raw;
  }
}

// Runtime setting groups: value_json stores a plain JSON object; security also supports write-only secrets.
const settingGroups: { key: string; title: string; description: string; supportsSecrets?: boolean }[] = [
  {
    key: "general",
    title: "常规设置",
    description: "实例级常规热配置开关，保存后立即生效。",
  },
  {
    key: "security",
    title: "安全设置",
    description: "实例级安全配置；敏感值请录入下方分组密钥（只写不回显）。",
    supportsSecrets: true,
  },
  {
    key: "retention",
    title: "保留策略",
    description: "审计、日志与快照等数据的保留时长（例如 days = 30）。",
  },
];

type SettingValueKind = "string" | "number" | "boolean";
type SettingKVRow = { id: string; key: string; kind: SettingValueKind; value: string };
type SettingSecretRow = { id: string; key: string; value: string };

function parseJsonObjectToRows(raw: string): SettingKVRow[] | null {
  if (!raw.trim()) return [];
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null;
    const rows: SettingKVRow[] = [];
    for (const [key, val] of Object.entries(parsed)) {
      if (typeof val === "boolean") {
        rows.push({ id: crypto.randomUUID(), key, kind: "boolean", value: String(val) });
      } else if (typeof val === "number") {
        rows.push({ id: crypto.randomUUID(), key, kind: "number", value: String(val) });
      } else if (typeof val === "string") {
        rows.push({ id: crypto.randomUUID(), key, kind: "string", value: val });
      } else {
        // Nested objects/arrays stay editable in the raw JSON view without silent coercion.
        return null;
      }
    }
    return rows;
  } catch {
    return null;
  }
}

function serializeRowsToJson(rows: SettingKVRow[]): { ok: true; json: string } | { ok: false; error: string } {
  const seen = new Set<string>();
  const out: Record<string, string | number | boolean> = {};
  for (const row of rows) {
    const trimmedKey = row.key.trim();
    if (!trimmedKey) return { ok: false, error: "配置键名不能为空。" };
    if (seen.has(trimmedKey)) return { ok: false, error: `配置键名「${trimmedKey}」重复。` };
    seen.add(trimmedKey);
    if (row.kind === "boolean") {
      out[trimmedKey] = row.value === "true";
    } else if (row.kind === "number") {
      const num = Number(row.value.trim());
      if (!row.value.trim() || !Number.isFinite(num)) {
        return { ok: false, error: `配置项「${trimmedKey}」的数值格式无效。` };
      }
      out[trimmedKey] = num;
    } else {
      out[trimmedKey] = row.value;
    }
  }
  return { ok: true, json: JSON.stringify(out, null, 2) };
}

function SettingEditor({
  group,
  setting,
  onDirtyChange,
}: {
  group: (typeof settingGroups)[number];
  setting?: RuntimeSetting;
  onDirtyChange?: (dirty: boolean) => void;
}) {
  const client = useQueryClient();
  const initialJson = safePrettyJson(setting?.valueJson);
  const initialRows = parseJsonObjectToRows(initialJson);
  const [mode, setMode] = useState<"kv" | "json">(initialRows === null ? "json" : "kv");
  const [rows, setRows] = useState<SettingKVRow[]>(initialRows ?? []);
  const [jsonText, setJsonText] = useState(initialJson);
  const [secretRows, setSecretRows] = useState<SettingSecretRow[]>([]);
  const [clearSecrets, setClearSecrets] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const [savedNotice, setSavedNotice] = useState("");
  const [dirty, setDirty] = useState(false);

  function markDirty(next: boolean) {
    setDirty(next);
    onDirtyChange?.(next);
    if (next) setSavedNotice("");
  }

  function switchMode(nextMode: "kv" | "json") {
    if (nextMode === mode) return;
    setError("");
    if (nextMode === "json") {
      const result = serializeRowsToJson(rows);
      if (!result.ok) {
        setError(result.error);
        return;
      }
      setJsonText(result.json);
      setMode("json");
    } else {
      const parsed = parseJsonObjectToRows(jsonText);
      if (parsed === null) {
        setError("当前 JSON 含嵌套结构或语法错误，请留在高级 JSON 视图编辑。");
        return;
      }
      setRows(parsed);
      setMode("kv");
    }
  }

  async function handleSave(event: React.FormEvent) {
    event.preventDefault();
    if (saving) return;
    setError("");
    setSavedNotice("");

    let valueJson = "";
    if (mode === "kv") {
      if (rows.length > 0) {
        const result = serializeRowsToJson(rows);
        if (!result.ok) {
          setError(result.error);
          return;
        }
        valueJson = safeCompactJson(result.json);
      } else if (setting) {
        valueJson = "{}";
      }
    } else {
      const trimmed = jsonText.trim();
      if (trimmed) {
        try {
          const parsed: unknown = JSON.parse(trimmed);
          if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
            setError("请填写合法的 JSON 对象，或留空保持现有值。");
            return;
          }
          valueJson = safeCompactJson(trimmed);
        } catch {
          setError("请填写合法的 JSON 对象，或留空保持现有值。");
          return;
        }
      }
    }

    const secrets: Record<string, string> = {};
    if (group.supportsSecrets) {
      const seenSecretKeys = new Set<string>();
      for (const secret of secretRows) {
        const key = secret.key.trim();
        if (!key && !secret.value) continue;
        if (!key) {
          setError("分组密钥名称不能为空。");
          return;
        }
        if (seenSecretKeys.has(key)) {
          setError(`分组密钥「${key}」重复。`);
          return;
        }
        seenSecretKeys.add(key);
        secrets[key] = secret.value;
      }
    }

    setSaving(true);
    try {
      await platform.inventory.updateRuntimeSetting({
        groupKey: group.key,
        valueJson,
        secrets,
        clearSecrets,
        expectedRevision: setting?.revision ?? 0n,
      });
      setClearSecrets(false);
      setSecretRows([]);
      markDirty(false);
      setSavedNotice(`${group.title}已保存。`);
      await invalidateMethods(client, ["GetRuntimeSetting", "ListAuditEvents"]);
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : "保存设置失败，请稍后重试。");
    } finally {
      setSaving(false);
    }
  }

  return (
    <section className="section space-y-4" aria-label={group.title}>
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h3 className="section-title">{group.title}</h3>
          <p className="mt-1 text-xs text-muted-foreground">{group.description}</p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {setting && <StatusBadge label={`修订 v${setting.revision.toString()}`} tone="neutral" />}
          {setting?.hasSecrets && <StatusBadge label="已存密钥" tone="info" />}
          {setting?.updatedAt && <RelativeTime value={setting.updatedAt} prefix="更新于 " className="text-xs text-muted-foreground" />}
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-7 text-xs"
            onClick={() => switchMode(mode === "kv" ? "json" : "kv")}
          >
            {mode === "kv" ? "高级 JSON 视图" : "切换键值视图"}
          </Button>
        </div>
      </div>

      <form className="space-y-4" noValidate onSubmit={(event) => void handleSave(event)}>
        {mode === "kv" ? (
          <div className="space-y-2.5">
            {rows.length === 0 ? (
              <p className="rounded-md border border-dashed bg-surface-subtle/40 px-3.5 py-4 text-center text-xs text-muted-foreground">
                暂无配置项。点击下方「添加配置项」新增键值对，或切换「高级 JSON 视图」粘贴完整 JSON 对象。
              </p>
            ) : (
              <div className="space-y-2">
                {rows.map((row, index) => (
                  <div
                    key={row.id}
                    className="grid gap-2 rounded-md border bg-surface-subtle/30 p-2.5 sm:grid-cols-[minmax(0,1fr)_100px_minmax(0,1.2fr)_auto] sm:items-center"
                  >
                    <Input
                      aria-label={`${group.title}第 ${index + 1} 项键名`}
                      value={row.key}
                      disabled={saving}
                      placeholder="键名（例如 days）"
                      className="h-8 font-mono text-xs"
                      onChange={(event) => {
                        setRows(rows.map((cur) => (cur.id === row.id ? { ...cur, key: event.target.value } : cur)));
                        markDirty(true);
                      }}
                    />
                    <Select
                      value={row.kind}
                      disabled={saving}
                      onValueChange={(nextKind) => {
                        const kind = nextKind as SettingValueKind;
                        setRows(
                          rows.map((cur) =>
                            cur.id === row.id
                              ? { ...cur, kind, value: kind === "boolean" ? "true" : cur.kind === "boolean" ? "" : cur.value }
                              : cur,
                          ),
                        );
                        markDirty(true);
                      }}
                    >
                      <SelectTrigger aria-label={`${group.title}第 ${index + 1} 项类型`} className="h-8 text-xs">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="string">字符串</SelectItem>
                        <SelectItem value="number">数字</SelectItem>
                        <SelectItem value="boolean">布尔</SelectItem>
                      </SelectContent>
                    </Select>
                    {row.kind === "boolean" ? (
                      <Select
                        value={row.value === "true" ? "true" : "false"}
                        disabled={saving}
                        onValueChange={(nextVal) => {
                          setRows(rows.map((cur) => (cur.id === row.id ? { ...cur, value: nextVal } : cur)));
                          markDirty(true);
                        }}
                      >
                        <SelectTrigger aria-label={`${group.title}第 ${index + 1} 项值`} className="h-8 text-xs">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          <SelectItem value="true">true</SelectItem>
                          <SelectItem value="false">false</SelectItem>
                        </SelectContent>
                      </Select>
                    ) : (
                      <Input
                        aria-label={`${group.title}第 ${index + 1} 项值`}
                        type={row.kind === "number" ? "number" : "text"}
                        value={row.value}
                        disabled={saving}
                        placeholder={row.kind === "number" ? "输入数字" : "输入值"}
                        className="h-8 font-mono text-xs"
                        onChange={(event) => {
                          setRows(rows.map((cur) => (cur.id === row.id ? { ...cur, value: event.target.value } : cur)));
                          markDirty(true);
                        }}
                      />
                    )}
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      className="size-8 justify-self-end text-muted-foreground hover:text-destructive"
                      aria-label={`移除${group.title}第 ${index + 1} 项`}
                      disabled={saving}
                      onClick={() => {
                        setRows(rows.filter((cur) => cur.id !== row.id));
                        markDirty(true);
                      }}
                    >
                      <Trash2 className="size-3.5" />
                    </Button>
                  </div>
                ))}
              </div>
            )}
            <Button
              type="button"
              variant="outline"
              size="sm"
              className="h-7 gap-1 text-xs"
              disabled={saving}
              onClick={() => {
                setRows([...rows, { id: crypto.randomUUID(), key: "", kind: "string", value: "" }]);
                markDirty(true);
              }}
            >
              <Plus className="size-3" />
              添加配置项
            </Button>
          </div>
        ) : (
          <div className="space-y-1.5">
            <Label htmlFor={`setting-json-${group.key}`}>设置内容（JSON 对象）</Label>
            <Textarea
              id={`setting-json-${group.key}`}
              rows={5}
              value={jsonText}
              disabled={saving}
              className="font-mono text-xs"
              onChange={(event) => {
                setJsonText(event.target.value);
                markDirty(true);
              }}
            />
            <p className="text-xs text-muted-foreground">
              {setting ? "留空表示保持现有值不变。" : "留空表示创建空对象配置。"}
            </p>
          </div>
        )}

        {group.supportsSecrets && (
          <div className="space-y-3 rounded-lg border bg-surface-subtle/30 p-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="space-y-0.5">
                <p className="flex items-center gap-1.5 text-sm font-medium">
                  <Lock className="size-3.5 text-muted-foreground" aria-hidden="true" />
                  分组密钥（只写不回显）
                </p>
                <p className="text-xs text-muted-foreground">
                  新增或替换敏感密钥值；保存后不再明文回显。留空不覆盖已有密钥。
                </p>
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                className="h-7 gap-1 text-xs"
                disabled={saving}
                onClick={() => {
                  setSecretRows([...secretRows, { id: crypto.randomUUID(), key: "", value: "" }]);
                  markDirty(true);
                }}
              >
                <Plus className="size-3" />
                添加密钥
              </Button>
            </div>
            {secretRows.length > 0 && (
              <div className="space-y-2">
                {secretRows.map((row, index) => (
                  <div key={row.id} className="grid gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1.2fr)_auto] sm:items-center">
                    <Input
                      aria-label={`分组密钥第 ${index + 1} 项名称`}
                      value={row.key}
                      disabled={saving}
                      placeholder="密钥名称（例如 signing_key）"
                      className="h-8 font-mono text-xs"
                      onChange={(event) => {
                        setSecretRows(secretRows.map((cur) => (cur.id === row.id ? { ...cur, key: event.target.value } : cur)));
                        markDirty(true);
                      }}
                    />
                    <Input
                      aria-label={`分组密钥第 ${index + 1} 项值`}
                      type="password"
                      autoComplete="new-password"
                      value={row.value}
                      disabled={saving}
                      placeholder="输入新密钥值"
                      className="h-8 font-mono text-xs"
                      onChange={(event) => {
                        setSecretRows(secretRows.map((cur) => (cur.id === row.id ? { ...cur, value: event.target.value } : cur)));
                        markDirty(true);
                      }}
                    />
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      className="size-8 justify-self-end text-muted-foreground hover:text-destructive"
                      aria-label={`移除分组密钥第 ${index + 1} 项`}
                      disabled={saving}
                      onClick={() => {
                        setSecretRows(secretRows.filter((cur) => cur.id !== row.id));
                        markDirty(true);
                      }}
                    >
                      <Trash2 className="size-3.5" />
                    </Button>
                  </div>
                ))}
              </div>
            )}
            {setting?.hasSecrets && (
              <div className="flex items-start justify-between gap-4 border-t pt-3">
                <div className="space-y-0.5">
                  <Label htmlFor={`clear-secrets-${group.key}`} className="text-xs font-medium">
                    同时清除已存密钥
                  </Label>
                  <p className="text-xs text-muted-foreground">
                    勾选后保存会一并清除全部已存密钥，内容不可恢复。
                  </p>
                </div>
                <Switch
                  id={`clear-secrets-${group.key}`}
                  aria-label="同时清除已存密钥"
                  checked={clearSecrets}
                  onCheckedChange={(checked) => {
                    setClearSecrets(checked);
                    markDirty(true);
                  }}
                />
              </div>
            )}
          </div>
        )}

        {error && <Notice tone="error">{error}</Notice>}
        {savedNotice && <Notice tone="success">{savedNotice}</Notice>}

        <div className="flex flex-wrap items-center justify-end gap-2">
          {dirty && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={saving}
              onClick={() => {
                const nextJson = safePrettyJson(setting?.valueJson);
                const nextRows = parseJsonObjectToRows(nextJson);
                setJsonText(nextJson);
                setRows(nextRows ?? []);
                setMode(nextRows === null ? "json" : "kv");
                setSecretRows([]);
                setClearSecrets(false);
                setError("");
                markDirty(false);
              }}
            >
              放弃修改
            </Button>
          )}
          <Button type="submit" size="sm" disabled={saving}>
            {saving ? "正在保存…" : `保存${group.title}`}
          </Button>
        </div>
      </form>
    </section>
  );
}

// Runtime settings editor: three independent CAS-protected groups with KV/JSON editing and write-only secrets.
export function RuntimeSettingsPage() {
  const general = useRPC(InventoryService.method.getRuntimeSetting, { groupKey: "general" });
  const security = useRPC(InventoryService.method.getRuntimeSetting, { groupKey: "security" });
  const retention = useRPC(InventoryService.method.getRuntimeSetting, { groupKey: "retention" });
  const queries = [general, security, retention];
  const [dirtyMap, setDirtyMap] = useState<Record<string, boolean>>({});
  const anyDirty = Object.values(dirtyMap).some(Boolean);
  const navigation = useBlocker({ shouldBlockFn: () => anyDirty, enableBeforeUnload: anyDirty, withResolver: true });

  return (
    <div className="stack max-w-3xl">
      <div>
        <h2 className="text-lg font-semibold">运行时设置</h2>
        <p className="mt-1 text-sm text-muted-foreground">
          按分组维护实例运行时热配置；保存立即生效，无需重启控制面。各分组以修订号做并发保护。
        </p>
      </div>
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
      {queries.map((query, index) => {
        const group = settingGroups[index];
        return query.isPending && !query.data ? (
          <Loading key={group.key} label={`正在读取${group.title}…`} />
        ) : query.error ? (
          <QueryState key={group.key} query={query}>
            {null}
          </QueryState>
        ) : (
          <SettingEditor
            key={`${group.key}:${query.data?.setting?.revision.toString() ?? "empty"}`}
            group={group}
            setting={query.data?.setting}
            onDirtyChange={(isDirty) => setDirtyMap((prev) => (prev[group.key] === isDirty ? prev : { ...prev, [group.key]: isDirty }))}
          />
        );
      })}
    </div>
  );
}
