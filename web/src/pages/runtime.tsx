import { useId, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Check, ChevronRight, LoaderCircle, Lock, Plus, Trash2, Wand2 } from "lucide-react";
import { toast } from "sonner";
import { z } from "zod";
import { DeploymentService } from "../gen/platform/v1/deployment_pb";
import { InventoryService } from "../gen/platform/v1/inventory_pb";
import { RuntimeConfigService, type RuntimeConfig, type RuntimeProbeOverride } from "../gen/platform/v1/runtime_config_pb";
import { SharedVariableService } from "../gen/platform/v1/shared_variable_pb";
import { invalidateMethods, useRPC } from "../lib/queries";
import { Link, useBlocker, useNavigate, useParams } from "@tanstack/react-router";
import { can, errorMessage, platform } from "../lib/platform";
import {
  contextSearchParams,
  useApplication,
  useApplicationDeployment,
  useApplicationEnvironment,
} from "./workspaces";
import { deploySubNav } from "./deployments";
import { ConfirmAction, Notice, QueryState } from "../components/console-kit";
import { KVEditor, type KVItem } from "../components/kv-editor";
import { StickySaveBar } from "../components/sticky-save-bar";
import { StatusBadge } from "../components/status-badge";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Checkbox } from "../components/ui/checkbox";
import { Switch } from "../components/ui/switch";
import { EnvImport } from "../components/env-import";
import { RuntimeChanges } from "../components/runtime-changes";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Input } from "../components/ui/input";
import { Textarea } from "../components/ui/textarea";
import { Label } from "../components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";

type ConfigFile = { path: string; content: string; sensitive: boolean; keepExisting: boolean; key: string };
type Volume = { name: string; mountPath: string; sizeGiB: string; key: string };
type ProbeRole = "startup" | "readiness" | "liveness";
type ProbeOverrideDraft = {
  disabled: boolean;
  path: string;
  initialDelay: string;
  period: string;
  timeout: string;
  failureThreshold: string;
};

const emptyProbeOverride = (): ProbeOverrideDraft => ({
  disabled: false,
  path: "",
  initialDelay: "",
  period: "",
  timeout: "",
  failureThreshold: "",
});

const toOverrideDraft = (ov?: RuntimeProbeOverride): ProbeOverrideDraft => ({
  disabled: Boolean(ov?.disabled),
  path: ov?.path ?? "",
  initialDelay: ov?.initialDelaySeconds ? String(ov.initialDelaySeconds) : "",
  period: ov?.periodSeconds ? String(ov.periodSeconds) : "",
  timeout: ov?.timeoutSeconds ? String(ov.timeoutSeconds) : "",
  failureThreshold: ov?.failureThreshold ? String(ov.failureThreshold) : "",
});

const hasOverrideConfig = (ov?: RuntimeProbeOverride) =>
  Boolean(
    ov &&
      (ov.disabled ||
        ov.path ||
        ov.initialDelaySeconds ||
        ov.periodSeconds ||
        ov.timeoutSeconds ||
        ov.failureThreshold),
  );

const serializeOverride = (draft: ProbeOverrideDraft, isHttp: boolean) => {
  if (draft.disabled) {
    return {
      disabled: true,
      path: "",
      initialDelaySeconds: 0,
      periodSeconds: 0,
      timeoutSeconds: 0,
      failureThreshold: 0,
    };
  }
  const path = isHttp ? draft.path.trim() : "";
  const initialDelaySeconds = draft.initialDelay.trim() ? Number(draft.initialDelay.trim()) : 0;
  const periodSeconds = draft.period.trim() ? Number(draft.period.trim()) : 0;
  const timeoutSeconds = draft.timeout.trim() ? Number(draft.timeout.trim()) : 0;
  const failureThreshold = draft.failureThreshold.trim() ? Number(draft.failureThreshold.trim()) : 0;
  if (!path && initialDelaySeconds === 0 && periodSeconds === 0 && timeoutSeconds === 0 && failureThreshold === 0) {
    return undefined;
  }
  return {
    disabled: false,
    path,
    initialDelaySeconds,
    periodSeconds,
    timeoutSeconds,
    failureThreshold,
  };
};

const probeRoleMeta: { role: ProbeRole; title: string; description: string }[] = [
  { role: "startup", title: "启动探针（Startup）", description: "保护慢启动容器，通过前暂不触发就绪与存活重启（默认失败阈值 30）。" },
  { role: "readiness", title: "就绪探针（Readiness）", description: "决定实例何时接入流量；失败时临时摘除流量但不重启容器。" },
  { role: "liveness", title: "存活探针（Liveness）", description: "检测进程死锁或假死；连续失败后由集群自动重启容器。" },
];

const integer = (min: number, max: number) =>
  z
    .string()
    .regex(/^\d+$/, "请输入整数")
    .refine((value) => Number(value) >= min && Number(value) <= max, `请输入 ${min}～${max} 的整数`);

// 修复原探针校验 bug：留空（""）明确允许，代表关闭 HTTP 健康探测；非空须以 "/" 开头且不含查询参数或换行。
const probePathSchema = z
  .string()
  .trim()
  .refine((value) => value === "" || value.startsWith("/"), "留空表示关闭探测，或输入以 / 开头的路径")
  .refine((value) => value.length <= 1024, "路径最长 1024 字符")
  .refine((value) => !/[?#\r\n]/.test(value), "不能包含查询参数、片段或换行");

const stringListSchema = z.string().refine((value) => {
  try {
    const data = JSON.parse(value || "[]");
    return Array.isArray(data) && data.every((item) => typeof item === "string");
  } catch {
    return false;
  }
}, '请输入字符串 JSON 数组，例如 ["/app/server"]');

const parseList = (value: string): string[] => JSON.parse(value || "[]") as string[];

const templates = [
  { id: "go-http", name: "Go HTTP 服务", summary: "端口 8080 · /health", type: "HTTP", port: "8080", probePath: "/health" },
  { id: "node-http", name: "Node.js 服务", summary: "端口 3000 · /healthz", type: "HTTP", port: "3000", probePath: "/healthz" },
  { id: "static", name: "静态站点", summary: "端口 8080 · /", type: "HTTP", port: "8080", probePath: "/" },
  { id: "tcp-internal", name: "内网 TCP 服务", summary: "端口 5432 · 仅集群内访问", type: "TCP", port: "5432", probePath: "" },
  { id: "worker", name: "后台进程", summary: "无端口与 HTTP 入口", type: "WORKER", port: "", probePath: "" },
] as const;

export function validCronStartingDeadline(value: string): boolean {
  const raw = value.trim();
  if (!raw) return true;
  if (!/^\d+$/.test(raw)) return false;
  const number = Number(raw);
  return number === 0 || (number >= 10 && number <= 86400);
}

export function validCronHistoryLimit(value: string): boolean {
  const raw = value.trim();
  return !raw || (/^\d+$/.test(raw) && Number(raw) <= 20);
}

export function RuntimePage() {
  const app = useApplication();
  const { activeEnvironment, activeEnvironmentId, loading: loadingEnv } = useApplicationEnvironment();
  const { activeDeployment, activeDeploymentName, loading: loadingDeployment } = useApplicationDeployment();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const query = useRPC(
    RuntimeConfigService.method.getRuntimeConfig,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: can(app, "config:read") && Boolean(activeDeployment) },
  );
  if (!can(app, "config:read")) return <Notice>当前账户没有查看此应用配置的权限。</Notice>;
  return (
    <div className="stack">
      {deploySubNav(app, workspaceSlug, "config", contextSearchParams(activeEnvironment, activeDeploymentName))}
      {!activeDeployment && !loadingEnv && !loadingDeployment ? (
        <section className="stack">
          <h2 className="text-lg font-semibold">运行配置</h2>
          <Notice>请先在「管理部署与环境」中启用部署环境。若暂无可选环境，请联系全局管理员配置环境与集群。</Notice>
        </section>
      ) : <QueryState query={query} empty={!query.data?.config}>
        {query.data?.config && (
          <RuntimeEditor
            key={`${app.id}:${activeDeployment?.id}:${query.data.config.revision}`}
            config={query.data.config}
            workspaceSlug={workspaceSlug}
          />
        )}
      </QueryState>}
    </div>
  );
}

function RuntimeEditor({ config, workspaceSlug }: { config: RuntimeConfig; workspaceSlug: string }) {
  const app = useApplication();
  const { activeEnvironment, activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeployment, activeDeploymentName } = useApplicationDeployment();
  const client = useQueryClient();
  const navigate = useNavigate();
  const readOnly = !can(app, "config:write");
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState("");
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const navigation = useBlocker({ shouldBlockFn: () => dirty, enableBeforeUnload: dirty, withResolver: true });

  function clearFieldError(fieldId: string) {
    setFieldErrors((prev) => {
      if (!(fieldId in prev)) return prev;
      const next = { ...prev };
      delete next[fieldId];
      return next;
    });
  }

  function setFieldError(fieldId: string, message?: string) {
    if (!message) {
      clearFieldError(fieldId);
      return;
    }
    setFieldErrors((prev) => (prev[fieldId] === message ? prev : { ...prev, [fieldId]: message }));
  }

  const validatePortValue = (value: string): string | undefined => {
    const trimmed = value.trim();
    if (!trimmed) return "请填写容器监听端口（1～65535 的整数）。";
    const result = integer(1, 65535).safeParse(trimmed);
    return result.success ? undefined : `监听端口须为 1～65535 的整数。`;
  };

  const validateDomainsValue = (value: string): string | undefined => {
    const badDomain = value
      .split("\n")
      .map((item) => item.trim())
      .find((item) => item && (/\s/.test(item) || item.includes("://") || item.includes("/")));
    if (badDomain) {
      return `自定义域名「${badDomain}」格式无效，请填写不含协议、路径或空格的裸域名。`;
    }
    return undefined;
  };

  const validateProbePathValue = (value: string, label = "健康探针路径"): string | undefined => {
    const result = probePathSchema.safeParse(value);
    return result.success ? undefined : `${label}：${result.error.issues[0]?.message}`;
  };

  const validateTimingValue = (
    label: string,
    value: string,
    min: number,
    max: number,
    allowEmptyOrZero = false,
  ): string | undefined => {
    const trimmed = value.trim();
    if (allowEmptyOrZero && (trimmed === "" || trimmed === "0")) return undefined;
    if (!trimmed) return `请填写${label}（${min}～${max} 的整数）。`;
    const result = integer(min, max).safeParse(trimmed);
    return result.success ? undefined : `${label}须为 ${min}～${max} 的整数。`;
  };

  const validateResourceField = (
    fieldId: "cpuRequest" | "cpuLimit" | "memoryRequest" | "memoryLimit",
    nextResource = resource,
  ): string | undefined => {
    const raw = nextResource[fieldId].trim();
    const meta = {
      cpuRequest: { label: "CPU 请求", min: 10, max: 16000 },
      cpuLimit: { label: "CPU 限制", min: 10, max: 16000 },
      memoryRequest: { label: "内存请求", min: 32, max: 32768 },
      memoryLimit: { label: "内存限制", min: 32, max: 32768 },
    }[fieldId];
    if (!raw) return `请填写${meta.label}（${meta.min}～${meta.max} 的整数）。`;
    const result = integer(meta.min, meta.max).safeParse(raw);
    if (!result.success) return `${meta.label}须为 ${meta.min}～${meta.max} 的整数。`;
    if (fieldId === "cpuRequest" || fieldId === "cpuLimit") {
      if (
        /^\d+$/.test(nextResource.cpuRequest.trim()) &&
        /^\d+$/.test(nextResource.cpuLimit.trim()) &&
        Number(nextResource.cpuRequest) > Number(nextResource.cpuLimit)
      ) {
        return "CPU 请求不能超过 CPU 限制，请调低请求或提高限制。";
      }
    }
    if (fieldId === "memoryRequest" || fieldId === "memoryLimit") {
      if (
        /^\d+$/.test(nextResource.memoryRequest.trim()) &&
        /^\d+$/.test(nextResource.memoryLimit.trim()) &&
        Number(nextResource.memoryRequest) > Number(nextResource.memoryLimit)
      ) {
        return "内存请求不能超过内存限制，请调低请求或提高限制。";
      }
    }
    return undefined;
  };

  const validateReplicasValue = (value: string): string | undefined => {
    if (hasVolumes) return undefined;
    const trimmed = value.trim();
    if (!trimmed) return "请填写副本数（1～16 的整数）。";
    const parsed = Number(trimmed);
    if (!/^\d+$/.test(trimmed) || !Number.isInteger(parsed) || parsed < 1 || parsed > 16) {
      return "副本数必须为 1～16 的整数";
    }
    return undefined;
  };

  const validateExtraPortRow = (item: { name: string; port: string; key: string }, primary = port) => {
    const name = item.name.trim();
    let nameErr: string | undefined;
    if (!name) {
      nameErr = "请填写附加端口名称（小写字母开头，最长 15 位）。";
    } else if (!/^[a-z][a-z0-9-]{0,14}$/.test(name)) {
      nameErr = `附加端口「${name}」名称无效：须以小写字母开头，仅含小写字母、数字与中划线，最长 15 位。`;
    } else if (name === "http" || name === "tcp") {
      nameErr = `附加端口名称不能使用保留名「${name}」。`;
    } else if (extraPorts.filter((row) => row.key !== item.key && row.name.trim() === name).length > 0) {
      nameErr = `附加端口名称「${name}」重复，请修改后重试。`;
    }

    const portTrimmed = item.port.trim();
    let portErr: string | undefined;
    if (!portTrimmed) {
      portErr = "请填写端口号（1～65535 的整数）。";
    } else if (!integer(1, 65535).safeParse(portTrimmed).success) {
      portErr = "端口号须为 1～65535 的整数。";
    } else if (Number(portTrimmed) === Number(primary)) {
      portErr = `附加端口「${name || "（未命名）"}」的端口不能与主监听端口相同。`;
    } else if (extraPorts.filter((row) => row.key !== item.key && row.port.trim() === portTrimmed).length > 0) {
      portErr = "附加端口号与其他附加端口重复。";
    }
    return { nameErr, portErr };
  };

  const validateMountPath = (value: string, label: string): string | undefined => {
    const trimmed = value.trim();
    if (!trimmed) return `请填写${label}，例如 /app/config/settings.json。`;
    if (!trimmed.startsWith("/")) return `${label}必须是以 / 开头的绝对路径。`;
    return undefined;
  };

  const validateVolumeNameValue = (value: string, key: string): string | undefined => {
    const trimmed = value.trim();
    if (!trimmed) return "请填写卷名称（小写字母开头，仅含小写字母、数字与中划线）。";
    if (!/^[a-z][a-z0-9-]{0,31}$/.test(trimmed) || trimmed.endsWith("-")) {
      return "卷名称须以小写字母开头，仅含小写字母、数字与中划线，不能以中划线结尾，最长 32 位。";
    }
    if (volumes.some((v) => v.key !== key && v.name.trim() === trimmed)) {
      return `卷名称「${trimmed}」重复，请更换名称。`;
    }
    return undefined;
  };

  const validateVolumeSizeValue = (value: string): string | undefined => {
    const trimmed = value.trim();
    if (!trimmed) return "请填写持久卷容量（1～100 GiB 的整数）。";
    if (!/^\d+$/.test(trimmed) || Number(trimmed) < 1 || Number(trimmed) > 100) {
      return "持久卷容量必须为 1～100 GiB 的整数。";
    }
    return undefined;
  };

  const [type, setType] = useState(config.type || "HTTP");
  const [port, setPort] = useState(String(config.port || 8080));
  const [domains, setDomains] = useState(config.domains.join("\n"));
  const [probePath, setProbePath] = useState(config.probe?.path ?? (config.revision === 0n ? "/health" : ""));
  const [command, setCommand] = useState(JSON.stringify(config.command));
  const [args, setArgs] = useState(JSON.stringify(config.args));
  const [activeTemplate, setActiveTemplate] = useState("");

  const [probe, setProbe] = useState({
    initialDelay: String(config.probe?.initialDelaySeconds ?? 0),
    period: String(config.probe?.periodSeconds || 10),
    timeout: String(config.probe?.timeoutSeconds || 2),
    failureThreshold: String(config.probe?.failureThreshold || 3),
  });
  const [probeOverrides, setProbeOverrides] = useState<Record<ProbeRole, ProbeOverrideDraft>>(() => ({
    startup: toOverrideDraft(config.probe?.startup),
    readiness: toOverrideDraft(config.probe?.readiness),
    liveness: toOverrideDraft(config.probe?.liveness),
  }));
  const resources = config.resources;
  const [resource, setResource] = useState({
    cpuRequest: String(resources?.cpuRequestMilli ?? 100n),
    cpuLimit: String(resources?.cpuLimitMilli ?? 500n),
    memoryRequest: String(resources?.memoryRequestMib ?? 128n),
    memoryLimit: String(resources?.memoryLimitMib ?? 512n),
  });
  const [variables, setVariables] = useState<KVItem[]>(() =>
    config.variables.map((v) => ({
      key: crypto.randomUUID(),
      name: v.name,
      value: v.value,
      sensitive: v.sensitive,
      keepExisting: v.sensitive && v.configured,
    })),
  );
  const [files, setFiles] = useState<ConfigFile[]>(() =>
    config.files.map((f) => ({ ...f, key: crypto.randomUUID(), keepExisting: f.sensitive && f.configured })),
  );
  const [volumes, setVolumes] = useState<Volume[]>(() =>
    config.volumes.map((v) => ({ ...v, key: crypto.randomUUID(), sizeGiB: v.sizeGib.toString() })),
  );
  // RWO persistent volumes force a single replica; stateless apps may scale 1..16.
  const hasVolumes = volumes.length > 0;
  const [replicas, setReplicas] = useState(String(config.replicas > 0 ? config.replicas : 1));
  const [extraPorts, setExtraPorts] = useState<{ name: string; port: string; key: string }[]>(() =>
    config.extraPorts.map((port) => ({ name: port.name, port: String(port.port), key: crypto.randomUUID() })),
  );
  const [cron, setCron] = useState(() => ({
    schedule: config.cron?.schedule ?? "",
    timeZone: config.cron?.timeZone ?? "",
    concurrencyPolicy: config.cron?.concurrencyPolicy || "Forbid",
    suspended: Boolean(config.cron?.suspended),
    activeDeadlineSeconds:
      config.cron?.activeDeadlineSeconds && config.cron.activeDeadlineSeconds > 0n
        ? config.cron.activeDeadlineSeconds.toString()
        : "",
    startingDeadlineSeconds:
      config.cron?.startingDeadlineSeconds && config.cron.startingDeadlineSeconds > 0n
        ? config.cron.startingDeadlineSeconds.toString()
        : "",
    successfulJobsHistoryLimit:
      config.cron?.successfulJobsHistoryLimit && config.cron.successfulJobsHistoryLimit > 0
        ? String(config.cron.successfulJobsHistoryLimit)
        : "",
    failedJobsHistoryLimit:
      config.cron?.failedJobsHistoryLimit && config.cron.failedJobsHistoryLimit > 0
        ? String(config.cron.failedJobsHistoryLimit)
        : "",
  }));
  const [preDeployHook, setPreDeployHook] = useState(() => ({
    command: JSON.stringify(config.preDeployHook?.command ?? []),
    args: JSON.stringify(config.preDeployHook?.args ?? []),
    timeoutSeconds: String(
      config.preDeployHook?.timeoutSeconds && config.preDeployHook.timeoutSeconds > 0
        ? config.preDeployHook.timeoutSeconds
        : 300,
    ),
    workingDir: config.preDeployHook?.workingDir ?? "",
  }));
  const [triggeringCron, setTriggeringCron] = useState(false);
  const [probeAdvancedOpen, setProbeAdvancedOpen] = useState(
    () =>
      hasOverrideConfig(config.probe?.startup) ||
      hasOverrideConfig(config.probe?.readiness) ||
      hasOverrideConfig(config.probe?.liveness),
  );

  const idempotency = useRef({ fingerprint: "", key: "" });
  const execution = useRPC(InventoryService.method.resolveExecution, {
    workspaceId: app.workspaceId,
    applicationId: app.id,
    environmentId: activeEnvironmentId,
    deploymentName: activeDeploymentName,
    expectedPolicyRevision: 0n,
    runtime: true,
  });

  function applyTemplate(item: (typeof templates)[number]) {
    setDirty(true);
    setActiveTemplate(item.id);
    setType(item.type);
    if (item.type === "HTTP") {
      setPort(item.port);
      setProbePath(item.probePath);
      setProbe({ initialDelay: "0", period: "10", timeout: "2", failureThreshold: "3" });
      setProbeOverrides({ startup: emptyProbeOverride(), readiness: emptyProbeOverride(), liveness: emptyProbeOverride() });
    } else if (item.type === "TCP") {
      setPort(item.port);
      setProbePath("");
      setProbe({ initialDelay: "0", period: "10", timeout: "2", failureThreshold: "3" });
      setProbeOverrides({ startup: emptyProbeOverride(), readiness: emptyProbeOverride(), liveness: emptyProbeOverride() });
    }
    toast.info(`已套用「${item.name}」预设值`);
  }

  function resetDraft() {
    setType(config.type || "HTTP");
    setPort(String(config.port || 8080));
    setDomains(config.domains.join("\n"));
    setProbePath(config.probe?.path ?? (config.revision === 0n ? "/health" : ""));
    setCommand(JSON.stringify(config.command));
    setArgs(JSON.stringify(config.args));
    setProbe({
      initialDelay: String(config.probe?.initialDelaySeconds ?? 0),
      period: String(config.probe?.periodSeconds || 10),
      timeout: String(config.probe?.timeoutSeconds || 2),
      failureThreshold: String(config.probe?.failureThreshold || 3),
    });
    setProbeOverrides({
      startup: toOverrideDraft(config.probe?.startup),
      readiness: toOverrideDraft(config.probe?.readiness),
      liveness: toOverrideDraft(config.probe?.liveness),
    });
    setResource({
      cpuRequest: String(resources?.cpuRequestMilli ?? 100n),
      cpuLimit: String(resources?.cpuLimitMilli ?? 500n),
      memoryRequest: String(resources?.memoryRequestMib ?? 128n),
      memoryLimit: String(resources?.memoryLimitMib ?? 512n),
    });
    setReplicas(String(config.replicas > 0 ? config.replicas : 1));
    setVariables(
      config.variables.map((v) => ({
        key: crypto.randomUUID(),
        name: v.name,
        value: v.value,
        sensitive: v.sensitive,
        keepExisting: v.sensitive && v.configured,
      })),
    );
    setFiles(config.files.map((f) => ({ ...f, key: crypto.randomUUID(), keepExisting: f.sensitive && f.configured })));
    setVolumes(config.volumes.map((v) => ({ ...v, key: crypto.randomUUID(), sizeGiB: v.sizeGib.toString() })));
    setExtraPorts(config.extraPorts.map((port) => ({ name: port.name, port: String(port.port), key: crypto.randomUUID() })));
    setCron({
      schedule: config.cron?.schedule ?? "",
      timeZone: config.cron?.timeZone ?? "",
      concurrencyPolicy: config.cron?.concurrencyPolicy || "Forbid",
      suspended: Boolean(config.cron?.suspended),
      activeDeadlineSeconds:
        config.cron?.activeDeadlineSeconds && config.cron.activeDeadlineSeconds > 0n
          ? config.cron.activeDeadlineSeconds.toString()
          : "",
      startingDeadlineSeconds:
        config.cron?.startingDeadlineSeconds && config.cron.startingDeadlineSeconds > 0n
          ? config.cron.startingDeadlineSeconds.toString()
          : "",
      successfulJobsHistoryLimit:
        config.cron?.successfulJobsHistoryLimit && config.cron.successfulJobsHistoryLimit > 0
          ? String(config.cron.successfulJobsHistoryLimit)
          : "",
      failedJobsHistoryLimit:
        config.cron?.failedJobsHistoryLimit && config.cron.failedJobsHistoryLimit > 0
          ? String(config.cron.failedJobsHistoryLimit)
          : "",
    });
    setPreDeployHook({
      command: JSON.stringify(config.preDeployHook?.command ?? []),
      args: JSON.stringify(config.preDeployHook?.args ?? []),
      timeoutSeconds: String(
        config.preDeployHook?.timeoutSeconds && config.preDeployHook.timeoutSeconds > 0
          ? config.preDeployHook.timeoutSeconds
          : 300,
      ),
      workingDir: config.preDeployHook?.workingDir ?? "",
    });
    setActiveTemplate("");
    setFormError("");
    setFieldErrors({});
    setDirty(false);
  }

  async function triggerCronNow() {
    if (triggeringCron || !can(app, "deployment:write")) return;
    setTriggeringCron(true);
    try {
      await platform.deployments.triggerCronJob({
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: activeDeploymentName,
        idempotencyKey: crypto.randomUUID(),
      });
      toast.success("已触发定时任务执行，请在部署页查看运行状态。");
      await invalidateMethods(client, ["GetRuntimeStatus", "ListDeployments", "ListAuditEvents"]);
    } catch (reason) {
      toast.error(errorMessage(reason));
    } finally {
      setTriggeringCron(false);
    }
  }

  async function save(confirmConfig: boolean) {
    if (readOnly || saving) return;
    setFormError("");
    setFieldErrors({});
    try {
      const errors: Record<string, string> = {};
      if (type === "HTTP" || type === "TCP") {
        const portErr = validatePortValue(port);
        if (portErr) errors["runtime-port"] = portErr;
      }
      if (type === "HTTP") {
        const domainErr = validateDomainsValue(domains);
        if (domainErr) errors["runtime-domains"] = domainErr;
        const probeErr = validateProbePathValue(probePath);
        if (probeErr) errors["runtime-probe-path"] = probeErr;
      }
      if (type === "HTTP" || type === "TCP") {
        const timings: [string, string, string, number, number][] = [
          ["probe-initialDelay", "初始延迟", probe.initialDelay, 0, 600],
          ["probe-period", "探测间隔", probe.period, 1, 300],
          ["probe-timeout", "单次超时", probe.timeout, 1, 30],
          ["probe-failureThreshold", "失败阈值", probe.failureThreshold, 1, 30],
        ];
        for (const [fieldId, label, value, min, max] of timings) {
          const msg = validateTimingValue(label, value, min, max, false);
          if (msg) errors[fieldId] = msg;
        }
        for (const { role, title } of probeRoleMeta) {
          const ov = probeOverrides[role];
          if (ov.disabled) continue;
          if (type === "HTTP" && ov.path.trim()) {
            const pathErr = validateProbePathValue(ov.path, `${title}路径`);
            if (pathErr) errors[`probe-${role}-path`] = pathErr;
          }
          const ovTimings: [string, string, string, number, number][] = [
            [`probe-${role}-initialDelay`, `${title}初始延迟`, ov.initialDelay, 0, 600],
            [`probe-${role}-period`, `${title}探测间隔`, ov.period, 1, 300],
            [`probe-${role}-timeout`, `${title}单次超时`, ov.timeout, 1, 30],
            [`probe-${role}-failureThreshold`, `${title}失败阈值`, ov.failureThreshold, 1, 30],
          ];
          for (const [fieldId, label, value, min, max] of ovTimings) {
            const msg = validateTimingValue(label, value, min, max, true);
            if (msg) errors[fieldId] = msg;
          }
        }
      }
      if (type === "HTTP" || type === "TCP") {
        // Mirrors the server contract: unique lowercase names (excluding reserved ones), ports in range and distinct from the primary port.
        if (extraPorts.length > 8) {
          errors["sec-extra-ports"] = "附加内网端口最多 8 个。";
        } else {
          for (const item of extraPorts) {
            const { nameErr, portErr } = validateExtraPortRow(item);
            if (nameErr) errors[`extra-port-name-${item.key}`] = nameErr;
            if (portErr) errors[`extra-port-num-${item.key}`] = portErr;
          }
        }
      }
      const cmdResult = stringListSchema.safeParse(command);
      if (!cmdResult.success) errors["runtime-command"] = `启动命令：${cmdResult.error.issues[0]?.message}`;
      const argsResult = stringListSchema.safeParse(args);
      if (!argsResult.success) errors["runtime-args"] = `启动参数：${argsResult.error.issues[0]?.message}`;
      if (type === "CRONJOB") {
        const trimmedSchedule = cron.schedule.trim();
        if (!trimmedSchedule) {
          errors["cron-schedule"] = "请填写 5 段 Cron 表达式（例如 0 */6 * * *）。";
        } else if (trimmedSchedule.split(/\s+/).length !== 5) {
          errors["cron-schedule"] = "Cron 表达式必须为 5 段格式（分 时 日 月 周），例如 0 */6 * * *。";
        }
        if (cron.activeDeadlineSeconds.trim() && (!/^\d+$/.test(cron.activeDeadlineSeconds.trim()) || Number(cron.activeDeadlineSeconds.trim()) < 1)) {
          errors["cron-active-deadline"] = "单次运行超时须为正整数秒，或留空表示不限制。";
        }
        if (!validCronStartingDeadline(cron.startingDeadlineSeconds)) {
          errors["cron-starting-deadline"] = "启动宽限时间须为 0 或 10～86400 秒，留空表示不限制。";
        }
        if (!validCronHistoryLimit(cron.successfulJobsHistoryLimit)) {
          errors["cron-success-history"] = "成功历史保留数须为 0～20 的整数。";
        }
        if (!validCronHistoryLimit(cron.failedJobsHistoryLimit)) {
          errors["cron-failed-history"] = "失败历史保留数须为 0～20 的整数。";
        }
      } else {
        const hookCmdRes = stringListSchema.safeParse(preDeployHook.command);
        if (!hookCmdRes.success) errors["hook-command"] = `部署前钩子命令：${hookCmdRes.error.issues[0]?.message}`;
        const hookArgsRes = stringListSchema.safeParse(preDeployHook.args);
        if (!hookArgsRes.success) errors["hook-args"] = `部署前钩子参数：${hookArgsRes.error.issues[0]?.message}`;
        const hookCmdList = hookCmdRes.success ? parseList(preDeployHook.command) : [];
        if (hookCmdList.length > 0) {
          const timeoutTrimmed = preDeployHook.timeoutSeconds.trim();
          const timeoutVal = Number(timeoutTrimmed);
          if (!/^\d+$/.test(timeoutTrimmed) || !Number.isInteger(timeoutVal) || timeoutVal < 10 || timeoutVal > 1800) {
            errors["hook-timeout"] = "钩子超时时间须为 10～1800 秒的整数。";
          }
        }
      }
      const cpuReqErr = validateResourceField("cpuRequest");
      if (cpuReqErr) errors["runtime-cpu-request"] = cpuReqErr;
      const cpuLimErr = validateResourceField("cpuLimit");
      if (cpuLimErr && cpuLimErr !== cpuReqErr) errors["runtime-cpu-limit"] = cpuLimErr;
      const memReqErr = validateResourceField("memoryRequest");
      if (memReqErr) errors["runtime-memory-request"] = memReqErr;
      const memLimErr = validateResourceField("memoryLimit");
      if (memLimErr && memLimErr !== memReqErr) errors["runtime-memory-limit"] = memLimErr;
      // Volume-backed apps always submit 1 replica (RWO guard); otherwise enforce the 1..16 integer range.
      const parsedReplicas = hasVolumes ? 1 : Number(replicas);
      const replicasErr = validateReplicasValue(replicas);
      if (replicasErr) errors["runtime-replicas"] = replicasErr;
      const variableNames = new Set<string>();
      for (const item of variables) {
        if (!/^[A-Za-z_][A-Za-z0-9_]{0,127}$/.test(item.name) || variableNames.has(item.name)) {
          errors["sec-env"] = "环境变量名称格式错误或存在重复，请检查变量列表。";
          break;
        }
        variableNames.add(item.name);
      }
      for (const file of files) {
        if (!file.keepExisting) {
          const pathErr = validateMountPath(file.path, "配置文件挂载路径");
          if (pathErr) errors[`file-path-${file.key}`] = pathErr;
        }
      }
      for (const volume of volumes) {
        const nameErr = validateVolumeNameValue(volume.name, volume.key);
        if (nameErr) errors[`volume-name-${volume.key}`] = nameErr;
        const pathErr = validateMountPath(volume.mountPath, "持久卷挂载路径");
        if (pathErr) errors[`volume-path-${volume.key}`] = pathErr;
        const sizeErr = validateVolumeSizeValue(volume.sizeGiB);
        if (sizeErr) {
          errors[`volume-size-${volume.key}`] = sizeErr;
        }
      }

      const errorEntries = Object.entries(errors);
      if (errorEntries.length > 0) {
        setFieldErrors(errors);
        setFormError(
          errorEntries.length === 1
            ? "请修正表单中标红的配置项后重试。"
            : `共 ${errorEntries.length} 项配置需要修正，请查看各字段下方提示。`,
        );
        // Scroll and focus the first invalid field so operators do not have to hunt through the long form.
        const firstId = errorEntries[0]![0];
        const target = document.getElementById(firstId);
        if (target) {
          if (typeof target.scrollIntoView === "function") {
            target.scrollIntoView({ behavior: "smooth", block: "center" });
          }
          if (target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement) {
            target.focus();
          }
        }
        return;
      }

      const trimmedProbe = probePath.trim();
      const readinessOv = serializeOverride(probeOverrides.readiness, type === "HTTP");
      const livenessOv = serializeOverride(probeOverrides.liveness, type === "HTTP");
      const startupOv = serializeOverride(probeOverrides.startup, type === "HTTP");
      // TCP probe is a port-dial with empty path; HTTP probe carries path and optional per-probe overrides.
      let probeSpec:
        | {
            path: string;
            initialDelaySeconds: number;
            periodSeconds: number;
            timeoutSeconds: number;
            failureThreshold: number;
            readiness?: ReturnType<typeof serializeOverride>;
            liveness?: ReturnType<typeof serializeOverride>;
            startup?: ReturnType<typeof serializeOverride>;
          }
        | undefined;
      if (type === "TCP") {
        probeSpec = {
          path: "",
          initialDelaySeconds: Number(probe.initialDelay),
          periodSeconds: Number(probe.period),
          timeoutSeconds: Number(probe.timeout),
          failureThreshold: Number(probe.failureThreshold),
          ...(readinessOv ? { readiness: readinessOv } : {}),
          ...(livenessOv ? { liveness: livenessOv } : {}),
          ...(startupOv ? { startup: startupOv } : {}),
        };
      } else if (type === "HTTP" && (trimmedProbe || readinessOv || livenessOv || startupOv)) {
        probeSpec = {
          path: trimmedProbe,
          initialDelaySeconds: Number(probe.initialDelay),
          periodSeconds: Number(probe.period),
          timeoutSeconds: Number(probe.timeout),
          failureThreshold: Number(probe.failureThreshold),
          ...(readinessOv ? { readiness: readinessOv } : {}),
          ...(livenessOv ? { liveness: livenessOv } : {}),
          ...(startupOv ? { startup: startupOv } : {}),
        };
      }
      const payload = {
        workspaceId: app.workspaceId,
        applicationId: app.id,
        environmentId: activeEnvironmentId,
        deploymentName: activeDeploymentName,
        expectedRevision: config.revision,
        confirmed: confirmConfig,
        type,
        port: type === "HTTP" || type === "TCP" ? Number(port) : 0,
        probe: probeSpec ?? {},
        domains:
          type === "HTTP"
            ? domains
                .split("\n")
                .map((item) => item.trim())
                .filter(Boolean)
            : [],
        // Worker apps never carry extra ports; HTTP/TCP submit the trimmed rows.
        extraPorts:
          type === "HTTP" || type === "TCP"
            ? extraPorts.map((item) => ({ name: item.name.trim(), port: Number(item.port) }))
            : [],
        command: parseList(command),
        args: parseList(args),
        ...(type === "CRONJOB"
          ? {
              cron: {
                schedule: cron.schedule.trim(),
                timeZone: cron.timeZone.trim(),
                concurrencyPolicy: cron.concurrencyPolicy || "Forbid",
                suspended: cron.suspended,
                activeDeadlineSeconds: cron.activeDeadlineSeconds.trim() ? BigInt(cron.activeDeadlineSeconds.trim()) : 0n,
                startingDeadlineSeconds: cron.startingDeadlineSeconds.trim() ? BigInt(cron.startingDeadlineSeconds.trim()) : 0n,
                successfulJobsHistoryLimit: cron.successfulJobsHistoryLimit.trim() ? Number(cron.successfulJobsHistoryLimit.trim()) : 0,
                failedJobsHistoryLimit: cron.failedJobsHistoryLimit.trim() ? Number(cron.failedJobsHistoryLimit.trim()) : 0,
              },
            }
          : (() => {
              const hookCommand = parseList(preDeployHook.command);
              if (hookCommand.length === 0) return {};
              return {
                preDeployHook: {
                  command: hookCommand,
                  args: parseList(preDeployHook.args),
                  timeoutSeconds: Number(preDeployHook.timeoutSeconds.trim() || 300),
                  workingDir: preDeployHook.workingDir.trim(),
                },
              };
            })()),
        resources: {
          cpuRequestMilli: BigInt(resource.cpuRequest),
          cpuLimitMilli: BigInt(resource.cpuLimit),
          memoryRequestMib: BigInt(resource.memoryRequest),
          memoryLimitMib: BigInt(resource.memoryLimit),
        },
        replicas: parsedReplicas,
        variables: variables.map((item) => ({
          name: item.name,
          sensitive: !!item.sensitive,
          keepExisting: !!item.keepExisting,
          value: item.keepExisting ? "" : item.value,
        })),
        files: files.map((item) => ({
          path: item.path,
          sensitive: item.sensitive,
          keepExisting: item.keepExisting,
          content: item.keepExisting ? "" : item.content,
        })),
        volumes: volumes.map((item) => ({
          name: item.name,
          mountPath: item.mountPath,
          sizeGib: BigInt(item.sizeGiB),
        })),
      };
      const fingerprint = JSON.stringify(payload, (_, v) => (typeof v === "bigint" ? v.toString() : v));
      if (fingerprint !== idempotency.current.fingerprint) {
        idempotency.current = { fingerprint, key: crypto.randomUUID() };
      }

      setSaving(true);
      const response = await platform.runtime.saveRuntimeConfig({
        ...payload,
        idempotencyKey: idempotency.current.key,
      });
      if (!response.config) {
        throw new Error("服务端未返回保存结果，请重新加载以确认版本，不要直接重复提交。");
      }
      setDirty(false);
      setFieldErrors({});
      setVariables((items) => items.map((item) => (item.sensitive ? { ...item, value: "", keepExisting: true } : item)));
      setFiles((items) => items.map((item) => (item.sensitive ? { ...item, content: "", keepExisting: true } : item)));
      if (confirmConfig) {
        toast.success(`已保存并确认运行配置 v${response.config.revision.toString()}（部署后生效）`, {
          action: {
            label: "前往部署",
            onClick: () => {
              void navigate({
                to: "/w/$workspaceSlug/apps/$applicationSlug/deployments",
                params: { workspaceSlug, applicationSlug: app.name },
                search: { deploy: "config", ...contextSearchParams(activeEnvironment, activeDeploymentName) } as never,
              });
            },
          },
        });
      } else {
        toast.success(`已保存为未确认草稿 v${response.config.revision.toString()}`);
      }
      await invalidateMethods(client, [
        "GetRuntimeConfig",
        "GetApplication",
        "GetApplicationConnection",
        "ListApplications",
        "ListApplicationEnvironments",
        "ListApplicationDeployments",
        "GetRuntimeStatus",
        "ListDeployments",
      ]);
    } catch (reason) {
      setFormError(errorMessage(reason));
    } finally {
      setSaving(false);
    }
  }

  const anchors = [
    { id: "sec-entry", label: "服务与访问入口" },
    ...(type === "CRONJOB" ? [{ id: "sec-cron", label: "定时调度（Cron）" }] : []),
    ...(type === "HTTP" || type === "TCP"
      ? [{ id: "sec-health", label: type === "TCP" ? "健康检查（TCP）" : "健康检查" }]
      : []),
    ...(type === "HTTP" || type === "TCP" ? [{ id: "sec-extra-ports", label: `附加内网端口 (${extraPorts.length})` }] : []),
    { id: "sec-startup", label: "启动方式" },
    ...(type !== "CRONJOB" ? [{ id: "sec-hook", label: "部署前钩子" }] : []),
    { id: "sec-resources", label: "资源限额" },
    { id: "sec-env", label: `环境变量 (${variables.length})` },
    { id: "sec-shared-vars", label: "变量继承预览" },
    { id: "sec-files", label: `配置文件 (${files.length})` },
    { id: "sec-volumes", label: `持久卷 (${volumes.length})` },
  ];

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="text-lg font-semibold">运行配置</h2>
            {activeEnvironment && (
              <Badge variant="outline" className="font-mono text-xs">
                {activeEnvironment.environmentName} ({activeEnvironment.environmentSlug})
              </Badge>
            )}
            <StatusBadge
              label={config.revision === 0n ? "待确认建议" : config.confirmed ? `v${config.revision} 已确认` : `v${config.revision} 草稿`}
              tone={config.revision === 0n ? "warning" : config.confirmed ? "success" : "warning"}
            />
          </div>
          <p className="mt-1 text-sm text-muted-foreground">
            {config.revision === 0n
              ? "首次部署前需确认运行配置。核对系统建议值后，点击「保存并确认配置」。保存不会自动构建或部署。"
              : `最新已保存配置 v${config.revision}。保存配置与部署生效相互独立，修改后需在部署页发布生效。`}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {config.type === "CRONJOB" && config.revision > 0n && can(app, "deployment:write") && (
            <Button
              type="button"
              variant="secondary"
              size="sm"
              disabled={triggeringCron}
              onClick={() => void triggerCronNow()}
            >
              {triggeringCron ? (
                <>
                  <LoaderCircle className="animate-spin" />
                  正在触发…
                </>
              ) : (
                "立即触发"
              )}
            </Button>
          )}
          {config.revision > 0n &&
            (app.deployMode !== "IMAGE" && app.deployMode !== "TEMPLATE" && can(app, "build:read") ? (
              <Button variant="outline" size="sm" asChild>
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug/builds/source"
                  params={{ workspaceSlug, applicationSlug: app.name }}
                >
                  前往上传源码 →
                </Link>
              </Button>
            ) : can(app, "deployment:read") ? (
              <Button variant="outline" size="sm" asChild>
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                  params={{ workspaceSlug, applicationSlug: app.name }}
                  search={contextSearchParams(activeEnvironment, activeDeploymentName) as never}
                >
                  前往部署运行 →
                </Link>
              </Button>
            ) : null)}
        </div>
      </div>

      {readOnly && <Notice>当前账户仅有查看权限，敏感内容不回显。</Notice>}

      <Dialog open={navigation.status === "blocked"} onOpenChange={(open) => !open && navigation.reset?.()}>
        <DialogContent className="w-[calc(100%-2rem)]">
          <DialogHeader>
            <DialogTitle>离开运行配置？</DialogTitle>
            <DialogDescription>当前表单仍有未保存的改动，离开后会丢失。</DialogDescription>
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

      {config.revision > 0n && can(app, "runtime:read") && <SavedChanges config={config} canRestore={!readOnly && !dirty} />}

      {/* 预设模板条：首次配置时常驻可切换对比，选完不再消失 */}
      {config.revision === 0n && !readOnly && (
        <section className="rounded-lg border bg-card p-4">
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
              <Wand2 className="size-4 shrink-0 text-muted-foreground" />
              <span className="shrink-0 whitespace-nowrap text-sm font-semibold">快速套用预设</span>
              <span className="text-xs text-muted-foreground">点击即可预填端口与探针，可随时切换对比</span>
            </div>
          </div>
          <div className="grid gap-2.5 sm:grid-cols-2 lg:grid-cols-5">
            {templates.map((item) => {
              const selected = activeTemplate === item.id;
              return (
                <button
                  key={item.id}
                  type="button"
                  onClick={() => applyTemplate(item)}
                  className={`rounded-lg border px-3.5 py-2.5 text-left transition-all ${
                    selected
                      ? "border-primary bg-accent/70 ring-1 ring-primary/20"
                      : "bg-card hover:border-border-strong hover:bg-surface-subtle/50"
                  }`}
                >
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-sm font-medium">{item.name}</span>
                    {selected && <Check className="size-3.5 text-primary" />}
                  </div>
                  <span className="mt-0.5 block text-xs text-muted-foreground">{item.summary}</span>
                </button>
              );
            })}
          </div>
        </section>
      )}

      <div className="grid items-start gap-6 lg:grid-cols-[190px_minmax(0,1fr)] lg:gap-8">
        <aside className="hidden lg:sticky lg:top-28 lg:block">
          <nav aria-label="配置章节跳转" className="space-y-1">
            <p className="px-2.5 pb-1 text-[11px] font-semibold tracking-wider text-muted-foreground">配置章节</p>
            {anchors.map((a) => (
              <a
                key={a.id}
                href={`#${a.id}`}
                className="block rounded-md px-2.5 py-1.5 text-sm text-muted-foreground transition-colors hover:bg-accent/60 hover:text-foreground"
              >
                {a.label}
              </a>
            ))}
          </nav>
        </aside>

        <div
          className={`stack ${readOnly ? "" : "pb-24"}`}
          onChangeCapture={(event) => {
            if (event.currentTarget.contains(event.target as Node)) setDirty(true);
          }}
          onClickCapture={(event) => {
            if (event.target instanceof Element && event.target.closest("[data-config-edit]")) setDirty(true);
          }}
        >
          {/* 紧凑平台托管摘要条 */}
          <QueryState query={execution}>
            {execution.data?.summary && (
              <section className="rounded-lg border bg-surface-subtle/50 px-4 py-3.5">
                <dl className="grid gap-3 text-xs sm:grid-cols-4">
                  <div>
                    <dt className="text-muted-foreground">
                      {type === "TCP" ? "内网地址" : type === "WORKER" || type === "CRONJOB" ? "访问入口" : "默认地址"}
                    </dt>
                    <dd className="mt-0.5 break-all font-mono font-medium">
                      {type === "TCP"
                        ? activeDeployment?.internalHost || (activeDeploymentName === "default" && activeEnvironment?.internalHost) || "仅集群内访问"
                        : type === "WORKER"
                          ? "无（后台进程）"
                          : type === "CRONJOB"
                            ? "无（定时任务）"
                            : execution.data.summary.defaultDomain || "尚未配置"}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">目标架构</dt>
                    <dd className="mt-0.5 font-mono">{execution.data.summary.platform || "尚未确定"}</dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">平台策略</dt>
                    <dd className="mt-0.5 tabular-nums">v{execution.data.summary.policyRevision.toString()}</dd>
                  </div>
                  <div>
                    <dt className="text-muted-foreground">执行资格</dt>
                    <dd className="mt-0.5">
                      {execution.data.summary.ready ? (
                        <span className="font-medium text-success">当前检查通过</span>
                      ) : (
                        <span className="text-warning">{execution.data.summary.reason || "未就绪"}</span>
                      )}
                    </dd>
                  </div>
                </dl>
              </section>
            )}
          </QueryState>

          {/* 1. 服务与访问入口（正确归位：服务方式 + 监听端口 + 自定义域名） */}
          <section id="sec-entry" className="section scroll-mt-28 space-y-4">
            <div>
              <h3 className="section-title">服务与访问入口</h3>
              <p className="mt-1 text-xs text-muted-foreground">
                选择应用运行形态。HTTP 服务需要容器监听端口，自定义域名选填（默认使用平台自动分配地址）；内网 TCP 服务仅集群内可达，不分配公网域名。
              </p>
            </div>
            <div className="grid gap-4 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="runtime-type">服务方式</Label>
                <Select
                  value={type}
                  disabled={readOnly}
                  onValueChange={(next) => {
                    setType(next);
                    setActiveTemplate("");
                    setDirty(true);
                  }}
                >
                  <SelectTrigger id="runtime-type">
                    <SelectValue />
                  </SelectTrigger>
                  <SelectContent>
                    <SelectItem value="HTTP">HTTP 服务（对外网页 / API）</SelectItem>
                    <SelectItem value="TCP">内网服务（TCP，仅集群内访问）</SelectItem>
                    <SelectItem value="WORKER">后台进程（消费者 / 定时任务）</SelectItem>
                    <SelectItem value="CRONJOB">定时任务（CronJob，按计划执行）</SelectItem>
                  </SelectContent>
                </Select>
              </div>
              {(type === "HTTP" || type === "TCP") && (
                <div className="space-y-1.5">
                  <div className="flex items-center gap-1">
                    <Label htmlFor="runtime-port">容器监听端口</Label>
                    <span aria-hidden="true" className="text-sm leading-none text-destructive">
                      *
                    </span>
                  </div>
                  <Input
                    id="runtime-port"
                    type="number"
                    aria-required="true"
                    aria-invalid={Boolean(fieldErrors["runtime-port"])}
                    className={fieldErrors["runtime-port"] ? "border-destructive focus-visible:ring-destructive" : undefined}
                    value={port}
                    disabled={readOnly}
                    onChange={(event) => {
                      const next = event.target.value;
                      setPort(next);
                      if (fieldErrors["runtime-port"]) setFieldError("runtime-port", validatePortValue(next));
                    }}
                    onBlur={() => setFieldError("runtime-port", validatePortValue(port))}
                  />
                  {fieldErrors["runtime-port"] && (
                    <p role="alert" className="text-xs text-destructive">
                      {fieldErrors["runtime-port"]}
                    </p>
                  )}
                </div>
              )}
            </div>
            {type === "HTTP" && (
              <div className="space-y-1.5">
                <Label htmlFor="runtime-domains">自定义域名（选填）</Label>
                <Textarea
                  id="runtime-domains"
                  rows={2}
                  aria-invalid={Boolean(fieldErrors["runtime-domains"])}
                  className={fieldErrors["runtime-domains"] ? "border-destructive focus-visible:ring-destructive" : undefined}
                  value={domains}
                  disabled={readOnly}
                  placeholder="每行一个完整域名，例如 api.example.com（不含协议或路径）"
                  onChange={(event) => {
                    const next = event.target.value;
                    setDomains(next);
                    if (fieldErrors["runtime-domains"]) setFieldError("runtime-domains", validateDomainsValue(next));
                  }}
                  onBlur={() => setFieldError("runtime-domains", validateDomainsValue(domains))}
                />
                {fieldErrors["runtime-domains"] && (
                  <p role="alert" className="text-xs text-destructive">
                    {fieldErrors["runtime-domains"]}
                  </p>
                )}
                <p className="text-xs text-muted-foreground">
                  仅保存域名声明，不自动创建 DNS 或证书；需由安装方配置 DNS 与入口 TLS。
                </p>
              </div>
            )}
            {type === "CRONJOB" && (
              <div id="sec-cron" className="scroll-mt-28 space-y-4 rounded-lg border bg-surface-subtle/40 p-4">
                <div>
                  <h4 className="text-sm font-semibold">定时调度配置（CronJob）</h4>
                  <p className="mt-0.5 text-xs text-muted-foreground">
                    定时任务不分配公网域名或监听端口，按计划拉起容器执行完毕后退出。
                  </p>
                </div>
                <div className="grid gap-4 sm:grid-cols-2">
                  <EditorInput
                    id="cron-schedule"
                    label="Cron 表达式"
                    required
                    value={cron.schedule}
                    disabled={readOnly}
                    placeholder="0 */6 * * *"
                    error={fieldErrors["cron-schedule"]}
                    onChange={(schedule) => {
                      setCron((prev) => ({ ...prev, schedule }));
                      setDirty(true);
                      if (fieldErrors["cron-schedule"]) clearFieldError("cron-schedule");
                    }}
                    onBlur={() => {
                      const trimmed = cron.schedule.trim();
                      setFieldError(
                        "cron-schedule",
                        !trimmed
                          ? "请填写 5 段 Cron 表达式（例如 0 */6 * * *）。"
                          : trimmed.split(/\s+/).length !== 5
                            ? "Cron 表达式必须为 5 段格式（分 时 日 月 周），例如 0 */6 * * *。"
                            : undefined,
                      );
                    }}
                  />
                  <EditorInput
                    id="cron-timezone"
                    label="时区（选填）"
                    value={cron.timeZone}
                    disabled={readOnly}
                    placeholder="例如 Asia/Shanghai 或 UTC"
                    onChange={(timeZone) => {
                      setCron((prev) => ({ ...prev, timeZone }));
                      setDirty(true);
                    }}
                  />
                  <div className="space-y-1.5">
                    <Label htmlFor="cron-concurrency-policy">并发策略</Label>
                    <Select
                      value={cron.concurrencyPolicy}
                      disabled={readOnly}
                      onValueChange={(concurrencyPolicy) => {
                        setCron((prev) => ({ ...prev, concurrencyPolicy }));
                        setDirty(true);
                      }}
                    >
                      <SelectTrigger id="cron-concurrency-policy">
                        <SelectValue />
                      </SelectTrigger>
                      <SelectContent>
                        <SelectItem value="Forbid">Forbid（禁止并发，跳过本次）</SelectItem>
                        <SelectItem value="Allow">Allow（允许并发执行）</SelectItem>
                        <SelectItem value="Replace">Replace（替换未完成的旧任务）</SelectItem>
                      </SelectContent>
                    </Select>
                  </div>
                  <div className="flex items-center justify-between gap-3 rounded-md border bg-card px-3 py-2">
                    <div className="space-y-0.5">
                      <Label htmlFor="cron-suspended" className="cursor-pointer text-sm font-medium">
                        暂停调度
                      </Label>
                      <p className="text-xs text-muted-foreground">开启后不会自动按计划创建任务，仍可手动触发。</p>
                    </div>
                    <Switch
                      id="cron-suspended"
                      checked={cron.suspended}
                      disabled={readOnly}
                      data-config-edit=""
                      onCheckedChange={(suspended) => {
                        setCron((prev) => ({ ...prev, suspended }));
                        setDirty(true);
                      }}
                    />
                  </div>
                </div>
                <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
                  <EditorInput
                    id="cron-active-deadline"
                    label="单次运行超时（秒，选填）"
                    type="number"
                    value={cron.activeDeadlineSeconds}
                    disabled={readOnly}
                    placeholder="不限制"
                    error={fieldErrors["cron-active-deadline"]}
                    onChange={(activeDeadlineSeconds) => {
                      setCron((prev) => ({ ...prev, activeDeadlineSeconds }));
                      setDirty(true);
                      clearFieldError("cron-active-deadline");
                    }}
                  />
                  <EditorInput
                    id="cron-starting-deadline"
                    label="启动宽限时间（秒，0 或 10～86400）"
                    type="number"
                    value={cron.startingDeadlineSeconds}
                    disabled={readOnly}
                    placeholder="不限制"
                    error={fieldErrors["cron-starting-deadline"]}
                    onChange={(startingDeadlineSeconds) => {
                      setCron((prev) => ({ ...prev, startingDeadlineSeconds }));
                      setDirty(true);
                      clearFieldError("cron-starting-deadline");
                    }}
                  />
                  <EditorInput
                    id="cron-success-history"
                    label="成功历史保留数（0～20）"
                    type="number"
                    value={cron.successfulJobsHistoryLimit}
                    disabled={readOnly}
                    placeholder="默认 3"
                    error={fieldErrors["cron-success-history"]}
                    onChange={(successfulJobsHistoryLimit) => {
                      setCron((prev) => ({ ...prev, successfulJobsHistoryLimit }));
                      setDirty(true);
                      clearFieldError("cron-success-history");
                    }}
                  />
                  <EditorInput
                    id="cron-failed-history"
                    label="失败历史保留数（0～20）"
                    type="number"
                    value={cron.failedJobsHistoryLimit}
                    disabled={readOnly}
                    placeholder="默认 1"
                    error={fieldErrors["cron-failed-history"]}
                    onChange={(failedJobsHistoryLimit) => {
                      setCron((prev) => ({ ...prev, failedJobsHistoryLimit }));
                      setDirty(true);
                      clearFieldError("cron-failed-history");
                    }}
                  />
                </div>
              </div>
            )}
          </section>

          {/* 2. Health checks with shared timing and optional per-probe overrides */}
          {(type === "HTTP" || type === "TCP") && (
            <section id="sec-health" className="section scroll-mt-28 space-y-4">
              <div>
                <h3 className="section-title">{type === "TCP" ? "健康检查（TCP 拨测）" : "健康检查"}</h3>
                <p className="mt-1 text-xs text-muted-foreground">
                  {type === "TCP"
                    ? "默认对容器监听端口执行 TCP 拨测，并同时应用于启动（默认失败阈值 30）、就绪与存活探针；展开高级配置可分别覆盖或关闭。"
                    : "默认将同一 HTTP 路径与节奏应用于启动（默认失败阈值 30）、就绪与存活探针；展开高级配置可分别启用、关闭或独立覆盖路径与节奏。"}
                </p>
              </div>
              {type === "HTTP" && (
                <div className="max-w-md space-y-1.5">
                  <Label htmlFor="runtime-probe-path">健康探针路径（选填）</Label>
                  <Input
                    id="runtime-probe-path"
                    value={probePath}
                    disabled={readOnly}
                    aria-invalid={Boolean(fieldErrors["runtime-probe-path"])}
                    placeholder="/health"
                    className={`font-mono text-sm ${fieldErrors["runtime-probe-path"] ? "border-destructive focus-visible:ring-destructive" : ""}`}
                    onChange={(event) => {
                      const next = event.target.value;
                      setProbePath(next);
                      if (fieldErrors["runtime-probe-path"]) {
                        setFieldError("runtime-probe-path", validateProbePathValue(next));
                      }
                    }}
                    onBlur={() => setFieldError("runtime-probe-path", validateProbePathValue(probePath))}
                  />
                  {fieldErrors["runtime-probe-path"] && (
                    <p role="alert" className="text-xs text-destructive">
                      {fieldErrors["runtime-probe-path"]}
                    </p>
                  )}
                </div>
              )}
              {type === "TCP" && (
                <div className="grid gap-3 rounded-lg border bg-surface-subtle/40 px-3.5 pb-3.5 pt-3 sm:grid-cols-2 lg:grid-cols-4">
                  <EditorInput
                    id="probe-initialDelay"
                    label="初始延迟（秒）"
                    type="number"
                    required
                    value={probe.initialDelay}
                    disabled={readOnly}
                    error={fieldErrors["probe-initialDelay"]}
                    onChange={(initialDelay) => {
                      setProbe({ ...probe, initialDelay });
                      if (fieldErrors["probe-initialDelay"]) {
                        setFieldError("probe-initialDelay", validateTimingValue("初始延迟", initialDelay, 0, 600));
                      }
                    }}
                    onBlur={() => setFieldError("probe-initialDelay", validateTimingValue("初始延迟", probe.initialDelay, 0, 600))}
                  />
                  <EditorInput
                    id="probe-period"
                    label="探测间隔（秒）"
                    type="number"
                    required
                    value={probe.period}
                    disabled={readOnly}
                    error={fieldErrors["probe-period"]}
                    onChange={(period) => {
                      setProbe({ ...probe, period });
                      if (fieldErrors["probe-period"]) {
                        setFieldError("probe-period", validateTimingValue("探测间隔", period, 1, 300));
                      }
                    }}
                    onBlur={() => setFieldError("probe-period", validateTimingValue("探测间隔", probe.period, 1, 300))}
                  />
                  <EditorInput
                    id="probe-timeout"
                    label="单次超时（秒）"
                    type="number"
                    required
                    value={probe.timeout}
                    disabled={readOnly}
                    error={fieldErrors["probe-timeout"]}
                    onChange={(timeout) => {
                      setProbe({ ...probe, timeout });
                      if (fieldErrors["probe-timeout"]) {
                        setFieldError("probe-timeout", validateTimingValue("单次超时", timeout, 1, 30));
                      }
                    }}
                    onBlur={() => setFieldError("probe-timeout", validateTimingValue("单次超时", probe.timeout, 1, 30))}
                  />
                  <EditorInput
                    id="probe-failureThreshold"
                    label="连续失败阈值"
                    type="number"
                    required
                    value={probe.failureThreshold}
                    disabled={readOnly}
                    error={fieldErrors["probe-failureThreshold"]}
                    onChange={(failureThreshold) => {
                      setProbe({ ...probe, failureThreshold });
                      if (fieldErrors["probe-failureThreshold"]) {
                        setFieldError("probe-failureThreshold", validateTimingValue("失败阈值", failureThreshold, 1, 30));
                      }
                    }}
                    onBlur={() => setFieldError("probe-failureThreshold", validateTimingValue("失败阈值", probe.failureThreshold, 1, 30))}
                  />
                </div>
              )}

              <div className="rounded-lg border bg-surface-subtle/40">
                <button
                  type="button"
                  aria-expanded={probeAdvancedOpen}
                  onClick={() => setProbeAdvancedOpen((open) => !open)}
                  className="flex w-full items-center gap-2 px-3.5 py-2.5 text-left text-xs font-medium text-muted-foreground transition-colors hover:text-foreground"
                >
                  <ChevronRight
                    className={`size-3.5 shrink-0 transition-transform duration-150 ${probeAdvancedOpen ? "rotate-90" : ""}`}
                    aria-hidden="true"
                  />
                  <span>
                    {type === "TCP"
                      ? "高级配置：分别覆盖启动 / 就绪 / 存活探针"
                      : `探针高级参数与独立配置（默认：延迟 ${probe.initialDelay || "0"}s · 间隔 ${probe.period || "10"}s · 超时 ${probe.timeout || "2"}s · 失败阈值 ${probe.failureThreshold || "3"}）`}
                  </span>
                </button>
                {probeAdvancedOpen && (
                  <div className="space-y-4 border-t px-3.5 pb-4 pt-3">
                    {type === "HTTP" && (
                      <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
                        <EditorInput
                          id="probe-initialDelay"
                          label="初始延迟（秒）"
                          type="number"
                          required
                          value={probe.initialDelay}
                          disabled={readOnly}
                          error={fieldErrors["probe-initialDelay"]}
                          onChange={(initialDelay) => {
                            setProbe({ ...probe, initialDelay });
                            if (fieldErrors["probe-initialDelay"]) {
                              setFieldError("probe-initialDelay", validateTimingValue("初始延迟", initialDelay, 0, 600));
                            }
                          }}
                          onBlur={() => setFieldError("probe-initialDelay", validateTimingValue("初始延迟", probe.initialDelay, 0, 600))}
                        />
                        <EditorInput
                          id="probe-period"
                          label="探测间隔（秒）"
                          type="number"
                          required
                          value={probe.period}
                          disabled={readOnly}
                          error={fieldErrors["probe-period"]}
                          onChange={(period) => {
                            setProbe({ ...probe, period });
                            if (fieldErrors["probe-period"]) {
                              setFieldError("probe-period", validateTimingValue("探测间隔", period, 1, 300));
                            }
                          }}
                          onBlur={() => setFieldError("probe-period", validateTimingValue("探测间隔", probe.period, 1, 300))}
                        />
                        <EditorInput
                          id="probe-timeout"
                          label="单次超时（秒）"
                          type="number"
                          required
                          value={probe.timeout}
                          disabled={readOnly}
                          error={fieldErrors["probe-timeout"]}
                          onChange={(timeout) => {
                            setProbe({ ...probe, timeout });
                            if (fieldErrors["probe-timeout"]) {
                              setFieldError("probe-timeout", validateTimingValue("单次超时", timeout, 1, 30));
                            }
                          }}
                          onBlur={() => setFieldError("probe-timeout", validateTimingValue("单次超时", probe.timeout, 1, 30))}
                        />
                        <EditorInput
                          id="probe-failureThreshold"
                          label="连续失败阈值"
                          type="number"
                          required
                          value={probe.failureThreshold}
                          disabled={readOnly}
                          error={fieldErrors["probe-failureThreshold"]}
                          onChange={(failureThreshold) => {
                            setProbe({ ...probe, failureThreshold });
                            if (fieldErrors["probe-failureThreshold"]) {
                              setFieldError("probe-failureThreshold", validateTimingValue("失败阈值", failureThreshold, 1, 30));
                            }
                          }}
                          onBlur={() => setFieldError("probe-failureThreshold", validateTimingValue("失败阈值", probe.failureThreshold, 1, 30))}
                        />
                      </div>
                    )}

                    <div className="space-y-3 border-t pt-3 first:border-t-0 first:pt-0">
                      <div>
                        <h4 className="text-xs font-semibold text-foreground">分别配置就绪 / 存活 / 启动探针</h4>
                        <p className="mt-0.5 text-[11px] text-muted-foreground">
                          留空或 0 表示沿用上方基础参数（启动探针默认失败阈值为 30）；关闭后部署时不会向容器挂载对应探针。
                        </p>
                      </div>
                      <div className="space-y-3">
                        {probeRoleMeta.map(({ role, title, description }) => {
                          const ov = probeOverrides[role];
                          const updateOv = (patch: Partial<ProbeOverrideDraft>) => {
                            setProbeOverrides((prev) => ({ ...prev, [role]: { ...prev[role], ...patch } }));
                            setDirty(true);
                          };
                          return (
                            <div key={role} className="space-y-3 rounded-md border bg-card p-3.5">
                              <div className="flex flex-wrap items-start justify-between gap-2">
                                <div className="min-w-0 space-y-0.5">
                                  <div className="flex flex-wrap items-center gap-2">
                                    <span className="text-xs font-semibold">{title}</span>
                                    {ov.disabled && <Badge variant="secondary">已关闭</Badge>}
                                  </div>
                                  <p className="text-[11px] text-muted-foreground">{description}</p>
                                </div>
                                <div className="flex shrink-0 items-center gap-2">
                                  <Label htmlFor={`probe-${role}-enabled`} className="text-xs text-muted-foreground">
                                    {ov.disabled ? "已关闭" : "启用"}
                                  </Label>
                                  <Switch
                                    id={`probe-${role}-enabled`}
                                    aria-label={`启用${title}`}
                                    checked={!ov.disabled}
                                    disabled={readOnly}
                                    data-config-edit=""
                                    onCheckedChange={(checked) => {
                                      updateOv({ disabled: !checked });
                                      if (!checked) {
                                        clearFieldError(`probe-${role}-path`);
                                        clearFieldError(`probe-${role}-initialDelay`);
                                        clearFieldError(`probe-${role}-period`);
                                        clearFieldError(`probe-${role}-timeout`);
                                        clearFieldError(`probe-${role}-failureThreshold`);
                                      }
                                    }}
                                  />
                                </div>
                              </div>

                              {ov.disabled ? (
                                <p className="text-xs text-muted-foreground">
                                  已关闭此探针，部署时不会向容器挂载该探针。
                                </p>
                              ) : (
                                <div className="space-y-3">
                                  {type === "HTTP" && (
                                    <EditorInput
                                      id={`probe-${role}-path`}
                                      label={`${title}路径（选填）`}
                                      value={ov.path}
                                      disabled={readOnly}
                                      placeholder={`留空沿用主路径 ${probePath.trim() || "/health"}`}
                                      error={fieldErrors[`probe-${role}-path`]}
                                      onChange={(nextPath) => {
                                        updateOv({ path: nextPath });
                                        if (fieldErrors[`probe-${role}-path`]) {
                                          setFieldError(
                                            `probe-${role}-path`,
                                            nextPath.trim() ? validateProbePathValue(nextPath, `${title}路径`) : undefined,
                                          );
                                        }
                                      }}
                                      onBlur={() =>
                                        setFieldError(
                                          `probe-${role}-path`,
                                          ov.path.trim() ? validateProbePathValue(ov.path, `${title}路径`) : undefined,
                                        )
                                      }
                                    />
                                  )}
                                  <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-4">
                                    <EditorInput
                                      id={`probe-${role}-initialDelay`}
                                      label="初始延迟（秒）"
                                      type="number"
                                      value={ov.initialDelay}
                                      disabled={readOnly}
                                      placeholder={`沿用 ${probe.initialDelay || "0"}s`}
                                      error={fieldErrors[`probe-${role}-initialDelay`]}
                                      onChange={(initialDelay) => {
                                        updateOv({ initialDelay });
                                        if (fieldErrors[`probe-${role}-initialDelay`]) {
                                          setFieldError(
                                            `probe-${role}-initialDelay`,
                                            validateTimingValue(`${title}初始延迟`, initialDelay, 0, 600, true),
                                          );
                                        }
                                      }}
                                      onBlur={() =>
                                        setFieldError(
                                          `probe-${role}-initialDelay`,
                                          validateTimingValue(`${title}初始延迟`, ov.initialDelay, 0, 600, true),
                                        )
                                      }
                                    />
                                    <EditorInput
                                      id={`probe-${role}-period`}
                                      label="探测间隔（秒）"
                                      type="number"
                                      value={ov.period}
                                      disabled={readOnly}
                                      placeholder={`沿用 ${probe.period || "10"}s`}
                                      error={fieldErrors[`probe-${role}-period`]}
                                      onChange={(period) => {
                                        updateOv({ period });
                                        if (fieldErrors[`probe-${role}-period`]) {
                                          setFieldError(
                                            `probe-${role}-period`,
                                            validateTimingValue(`${title}探测间隔`, period, 1, 300, true),
                                          );
                                        }
                                      }}
                                      onBlur={() =>
                                        setFieldError(
                                          `probe-${role}-period`,
                                          validateTimingValue(`${title}探测间隔`, ov.period, 1, 300, true),
                                        )
                                      }
                                    />
                                    <EditorInput
                                      id={`probe-${role}-timeout`}
                                      label="单次超时（秒）"
                                      type="number"
                                      value={ov.timeout}
                                      disabled={readOnly}
                                      placeholder={`沿用 ${probe.timeout || "2"}s`}
                                      error={fieldErrors[`probe-${role}-timeout`]}
                                      onChange={(timeout) => {
                                        updateOv({ timeout });
                                        if (fieldErrors[`probe-${role}-timeout`]) {
                                          setFieldError(
                                            `probe-${role}-timeout`,
                                            validateTimingValue(`${title}单次超时`, timeout, 1, 30, true),
                                          );
                                        }
                                      }}
                                      onBlur={() =>
                                        setFieldError(
                                          `probe-${role}-timeout`,
                                          validateTimingValue(`${title}单次超时`, ov.timeout, 1, 30, true),
                                        )
                                      }
                                    />
                                    <EditorInput
                                      id={`probe-${role}-failureThreshold`}
                                      label="失败阈值"
                                      type="number"
                                      value={ov.failureThreshold}
                                      disabled={readOnly}
                                      placeholder={role === "startup" ? "默认 30" : `沿用 ${probe.failureThreshold || "3"}`}
                                      error={fieldErrors[`probe-${role}-failureThreshold`]}
                                      onChange={(failureThreshold) => {
                                        updateOv({ failureThreshold });
                                        if (fieldErrors[`probe-${role}-failureThreshold`]) {
                                          setFieldError(
                                            `probe-${role}-failureThreshold`,
                                            validateTimingValue(`${title}失败阈值`, failureThreshold, 1, 30, true),
                                          );
                                        }
                                      }}
                                      onBlur={() =>
                                        setFieldError(
                                          `probe-${role}-failureThreshold`,
                                          validateTimingValue(`${title}失败阈值`, ov.failureThreshold, 1, 30, true),
                                        )
                                      }
                                    />
                                  </div>
                                </div>
                              )}
                            </div>
                          );
                        })}
                      </div>
                    </div>
                  </div>
                )}
              </div>
            </section>
          )}

          {/* 2b. 附加内网端口（HTTP / TCP 服务可选） */}
          {(type === "HTTP" || type === "TCP") && (
            <section id="sec-extra-ports" className="section scroll-mt-28 space-y-4">
              <div className="flex flex-wrap items-center justify-between gap-3">
                <div>
                  <h3 className="section-title">附加内网端口（可选）</h3>
                  <p className="mt-1 text-xs text-muted-foreground">
                    在同一服务的集群内地址上暴露更多 TCP 端口（例如中间件管理端口），最多 8 个；仅集群内可访问。
                  </p>
                </div>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={readOnly || extraPorts.length >= 8}
                  data-config-edit=""
                  onClick={() => setExtraPorts([...extraPorts, { key: crypto.randomUUID(), name: "", port: "" }])}
                >
                  <Plus />
                  添加端口
                </Button>
              </div>
              {extraPorts.length === 0 ? (
                <div className="rounded-md border border-dashed bg-surface-subtle/40 px-4 py-6 text-center text-sm text-muted-foreground">
                  尚未添加附加内网端口。
                </div>
              ) : (
                <div className="space-y-3">
                  {extraPorts.map((item, index) => (
                    <div key={item.key} className="space-y-3 rounded-lg border bg-surface-subtle/30 p-4">
                      <div className="grid gap-3 sm:grid-cols-2">
                        <EditorInput
                          id={`extra-port-name-${item.key}`}
                          label={`端口 ${index + 1} 名称`}
                          required
                          value={item.name}
                          disabled={readOnly}
                          placeholder="metrics"
                          error={fieldErrors[`extra-port-name-${item.key}`]}
                          onChange={(name) => {
                            const updated = { ...item, name };
                            setExtraPorts(extraPorts.map((p) => (p.key === item.key ? updated : p)));
                            if (fieldErrors[`extra-port-name-${item.key}`]) {
                              setFieldError(`extra-port-name-${item.key}`, validateExtraPortRow(updated).nameErr);
                            }
                            clearFieldError("sec-extra-ports");
                          }}
                          onBlur={() => setFieldError(`extra-port-name-${item.key}`, validateExtraPortRow(item).nameErr)}
                        />
                        <EditorInput
                          id={`extra-port-num-${item.key}`}
                          label={`端口 ${index + 1} 号`}
                          type="number"
                          required
                          value={item.port}
                          disabled={readOnly}
                          placeholder="9101"
                          error={fieldErrors[`extra-port-num-${item.key}`]}
                          onChange={(nextPort) => {
                            const updated = { ...item, port: nextPort };
                            setExtraPorts(extraPorts.map((p) => (p.key === item.key ? updated : p)));
                            if (fieldErrors[`extra-port-num-${item.key}`]) {
                              setFieldError(`extra-port-num-${item.key}`, validateExtraPortRow(updated).portErr);
                            }
                            clearFieldError("sec-extra-ports");
                          }}
                          onBlur={() => setFieldError(`extra-port-num-${item.key}`, validateExtraPortRow(item).portErr)}
                        />
                      </div>
                      <div className="flex justify-end">
                        <Button
                          type="button"
                          variant="ghost"
                          size="sm"
                          className="text-muted-foreground hover:text-destructive"
                          disabled={readOnly}
                          data-config-edit=""
                          onClick={() => setExtraPorts(extraPorts.filter((p) => p.key !== item.key))}
                        >
                          <Trash2 />
                          移除
                        </Button>
                      </div>
                    </div>
                  ))}
                </div>
              )}
              {fieldErrors["sec-extra-ports"] && <Notice tone="error">{fieldErrors["sec-extra-ports"]}</Notice>}
            </section>
          )}

          {/* 3. Startup command / args visual list editor with optional JSON paste mode */}
          <section id="sec-startup" className="section scroll-mt-28 space-y-4">
            <div>
              <h3 className="section-title">启动方式（选填）</h3>
              <p className="mt-1 text-xs text-muted-foreground">
                两项留空则完全继承镜像默认 ENTRYPOINT / CMD；逐项执行，不经过 Shell 解析。
              </p>
            </div>
            <div className="grid gap-4 sm:grid-cols-2">
              <StringListEditor
                id="runtime-command"
                label="启动命令"
                value={command}
                disabled={readOnly}
                placeholder="/app/server"
                jsonPlaceholder='["/app/server"]'
                emptyHint="留空以继承镜像默认 ENTRYPOINT"
                addLabel="添加命令项"
                error={fieldErrors["runtime-command"]}
                onChange={(next) => {
                  setCommand(next);
                  setDirty(true);
                  if (fieldErrors["runtime-command"]) {
                    const res = stringListSchema.safeParse(next);
                    setFieldError("runtime-command", res.success ? undefined : `启动命令：${res.error.issues[0]?.message}`);
                  }
                }}
                onBlur={() => {
                  const res = stringListSchema.safeParse(command);
                  setFieldError("runtime-command", res.success ? undefined : `启动命令：${res.error.issues[0]?.message}`);
                }}
              />
              <StringListEditor
                id="runtime-args"
                label="启动参数"
                value={args}
                disabled={readOnly}
                placeholder="--port"
                jsonPlaceholder='["--port", "8080"]'
                emptyHint="留空以继承镜像默认 CMD"
                addLabel="添加参数项"
                error={fieldErrors["runtime-args"]}
                onChange={(next) => {
                  setArgs(next);
                  setDirty(true);
                  if (fieldErrors["runtime-args"]) {
                    const res = stringListSchema.safeParse(next);
                    setFieldError("runtime-args", res.success ? undefined : `启动参数：${res.error.issues[0]?.message}`);
                  }
                }}
                onBlur={() => {
                  const res = stringListSchema.safeParse(args);
                  setFieldError("runtime-args", res.success ? undefined : `启动参数：${res.error.issues[0]?.message}`);
                }}
              />
            </div>
          </section>

          {/* 3b. 部署前钩子（HTTP / TCP / WORKER 可选） */}
          {type !== "CRONJOB" && (
            <section id="sec-hook" className="section scroll-mt-28 space-y-4">
              <div>
                <h3 className="section-title">部署前钩子（Pre-deploy Hook，选填）</h3>
                <p className="mt-1 text-xs text-muted-foreground">
                  在主工作负载滚动更新前以一次性任务执行（例如数据库迁移）。请务必保证脚本幂等，平台会注入环境变量{" "}
                  <code className="inline-code">YUMME_OPERATION_ID</code> 供重试与去重使用。
                </p>
              </div>
              <div className="grid gap-4 sm:grid-cols-2">
                <StringListEditor
                  id="hook-command"
                  label="钩子命令"
                  value={preDeployHook.command}
                  disabled={readOnly}
                  placeholder="/app/migrate"
                  jsonPlaceholder='["/app/migrate"]'
                  emptyHint="留空表示不启用部署前钩子"
                  addLabel="添加命令项"
                  error={fieldErrors["hook-command"]}
                  onChange={(next) => {
                    setPreDeployHook((prev) => ({ ...prev, command: next }));
                    setDirty(true);
                    clearFieldError("hook-command");
                  }}
                />
                <StringListEditor
                  id="hook-args"
                  label="钩子参数"
                  value={preDeployHook.args}
                  disabled={readOnly}
                  placeholder="up"
                  jsonPlaceholder='["up"]'
                  emptyHint="留空表示无额外参数"
                  addLabel="添加参数项"
                  error={fieldErrors["hook-args"]}
                  onChange={(next) => {
                    setPreDeployHook((prev) => ({ ...prev, args: next }));
                    setDirty(true);
                    clearFieldError("hook-args");
                  }}
                />
                <EditorInput
                  id="hook-timeout"
                  label="超时时间（秒，10～1800）"
                  type="number"
                  value={preDeployHook.timeoutSeconds}
                  disabled={readOnly}
                  placeholder="300"
                  error={fieldErrors["hook-timeout"]}
                  onChange={(timeoutSeconds) => {
                    setPreDeployHook((prev) => ({ ...prev, timeoutSeconds }));
                    setDirty(true);
                    clearFieldError("hook-timeout");
                  }}
                  onBlur={() => {
                    const trimmed = preDeployHook.timeoutSeconds.trim();
                    const num = Number(trimmed);
                    setFieldError(
                      "hook-timeout",
                      trimmed && (!/^\d+$/.test(trimmed) || num < 10 || num > 1800)
                        ? "钩子超时时间须为 10～1800 秒的整数。"
                        : undefined,
                    );
                  }}
                />
                <EditorInput
                  id="hook-working-dir"
                  label="工作目录（选填）"
                  value={preDeployHook.workingDir}
                  disabled={readOnly}
                  placeholder="/app"
                  onChange={(workingDir) => {
                    setPreDeployHook((prev) => ({ ...prev, workingDir }));
                    setDirty(true);
                  }}
                />
              </div>
            </section>
          )}

          {/* 4. Resource limits */}
          <section id="sec-resources" className="section scroll-mt-28 space-y-4">
            <div>
              <h3 className="section-title">资源限额</h3>
              <p className="mt-1 text-xs text-muted-foreground">
                默认 CPU 100～500 毫核、内存 128～512 MiB；请求不能高于对应限制，且受平台策略上限约束。
              </p>
            </div>
            <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-4">
              <EditorInput
                id="runtime-cpu-request"
                label="CPU 请求（毫核）"
                type="number"
                required
                value={resource.cpuRequest}
                disabled={readOnly}
                error={fieldErrors["runtime-cpu-request"]}
                onChange={(cpuRequest) => {
                  const next = { ...resource, cpuRequest };
                  setResource(next);
                  if (fieldErrors["runtime-cpu-request"]) setFieldError("runtime-cpu-request", validateResourceField("cpuRequest", next));
                  clearFieldError("runtime-cpu-limit");
                }}
                onBlur={() => setFieldError("runtime-cpu-request", validateResourceField("cpuRequest"))}
              />
              <EditorInput
                id="runtime-cpu-limit"
                label="CPU 限制（毫核）"
                type="number"
                required
                value={resource.cpuLimit}
                disabled={readOnly}
                error={fieldErrors["runtime-cpu-limit"]}
                onChange={(cpuLimit) => {
                  const next = { ...resource, cpuLimit };
                  setResource(next);
                  if (fieldErrors["runtime-cpu-limit"]) setFieldError("runtime-cpu-limit", validateResourceField("cpuLimit", next));
                  if (fieldErrors["runtime-cpu-request"]) setFieldError("runtime-cpu-request", validateResourceField("cpuRequest", next));
                }}
                onBlur={() => {
                  const reqErr = validateResourceField("cpuRequest");
                  const limErr = validateResourceField("cpuLimit");
                  setFieldError("runtime-cpu-request", reqErr);
                  setFieldError("runtime-cpu-limit", limErr && limErr !== reqErr ? limErr : undefined);
                }}
              />
              <EditorInput
                id="runtime-memory-request"
                label="内存请求（MiB）"
                type="number"
                required
                value={resource.memoryRequest}
                disabled={readOnly}
                error={fieldErrors["runtime-memory-request"]}
                onChange={(memoryRequest) => {
                  const next = { ...resource, memoryRequest };
                  setResource(next);
                  if (fieldErrors["runtime-memory-request"]) setFieldError("runtime-memory-request", validateResourceField("memoryRequest", next));
                  clearFieldError("runtime-memory-limit");
                }}
                onBlur={() => setFieldError("runtime-memory-request", validateResourceField("memoryRequest"))}
              />
              <EditorInput
                id="runtime-memory-limit"
                label="内存限制（MiB）"
                type="number"
                required
                value={resource.memoryLimit}
                disabled={readOnly}
                error={fieldErrors["runtime-memory-limit"]}
                onChange={(memoryLimit) => {
                  const next = { ...resource, memoryLimit };
                  setResource(next);
                  if (fieldErrors["runtime-memory-limit"]) setFieldError("runtime-memory-limit", validateResourceField("memoryLimit", next));
                  if (fieldErrors["runtime-memory-request"]) setFieldError("runtime-memory-request", validateResourceField("memoryRequest", next));
                }}
                onBlur={() => {
                  const reqErr = validateResourceField("memoryRequest");
                  const limErr = validateResourceField("memoryLimit");
                  setFieldError("runtime-memory-request", reqErr);
                  setFieldError("runtime-memory-limit", limErr && limErr !== reqErr ? limErr : undefined);
                }}
              />
            </div>
            <div className="flex flex-col gap-3 rounded-lg border bg-surface-subtle/40 px-4 py-3 sm:flex-row sm:items-center sm:justify-between">
              <div className="min-w-0 space-y-0.5">
                <div className="flex items-center">
                  <Label htmlFor="runtime-replicas">副本数（1～16）</Label>
                  {!hasVolumes && (
                    <span className="ml-0.5 text-destructive" aria-hidden="true">
                      *
                    </span>
                  )}
                </div>
                <p className="text-xs text-muted-foreground">
                  {hasVolumes
                    ? "挂载持久卷的应用暂仅支持 1 副本，避免 RWO 卷多节点挂载冲突"
                    : "无状态应用支持 1～16 副本；超过 1 副本时默认采用零停机滚动更新（RollingUpdate）"}
                </p>
              </div>
              <div className="w-full shrink-0 space-y-1 sm:w-28">
                <Input
                  id="runtime-replicas"
                  type="number"
                  min={1}
                  max={16}
                  aria-required={!hasVolumes}
                  aria-invalid={Boolean(fieldErrors["runtime-replicas"])}
                  className={fieldErrors["runtime-replicas"] ? "border-destructive focus-visible:ring-destructive" : undefined}
                  value={hasVolumes ? "1" : replicas}
                  disabled={readOnly || hasVolumes}
                  onChange={(event) => {
                    const next = event.target.value;
                    setReplicas(next);
                    if (fieldErrors["runtime-replicas"]) setFieldError("runtime-replicas", validateReplicasValue(next));
                  }}
                  onBlur={() => setFieldError("runtime-replicas", validateReplicasValue(replicas))}
                />
                {fieldErrors["runtime-replicas"] && (
                  <p role="alert" className="text-xs text-destructive">
                    {fieldErrors["runtime-replicas"]}
                  </p>
                )}
              </div>
            </div>
          </section>

          {/* 5. 环境变量（紧凑高密度表格行编辑器） */}
          <section id="sec-env" className="section scroll-mt-28 space-y-4">
            <div>
              <h3 className="section-title">环境变量（选填）</h3>
              <p className="mt-1 text-xs text-muted-foreground">
                普通值可直接编辑；标记为敏感的变量保存后不再回显明文，仅支持保留原值或替换。
              </p>
            </div>
            <KVEditor
              items={variables}
              onChange={(next) => {
                setVariables(next);
                setDirty(true);
                clearFieldError("sec-env");
              }}
              readOnly={readOnly}
              allowSensitive
              maxItems={200}
              addLabel="添加变量"
              emptyText="尚未添加环境变量。可直接添加，或点击「导入 .env」批量粘贴导入。"
              namePlaceholder="DATABASE_URL"
              dataEditAttr
              headerActions={
                !readOnly && (
                  <EnvImport
                    variables={variables.map((v) => ({ name: v.name, value: v.value, sensitive: !!v.sensitive }))}
                    onApply={(entries) => {
                      const values = new Map(entries.map(({ name, value }) => [name, value]));
                      const existing = new Set(variables.map(({ name }) => name));
                      setVariables([
                        ...variables.map((item) =>
                          !item.sensitive && values.has(item.name) ? { ...item, value: values.get(item.name)! } : item,
                        ),
                        ...entries
                          .filter(({ name }) => !existing.has(name))
                          .map((entry) => ({
                            ...entry,
                            key: crypto.randomUUID(),
                            sensitive: true,
                            keepExisting: false,
                          })),
                      ]);
                      setDirty(true);
                      toast.success(`已向表单应用 ${entries.length} 个变量（尚未保存）`);
                    }}
                  />
                )
              }
            />
            {fieldErrors["sec-env"] && <Notice tone="error">{fieldErrors["sec-env"]}</Notice>}
          </section>

          {/* 5b. 5 层共享变量继承预览 */}
          <SharedVariablePreviewSection
            workspaceId={app.workspaceId}
            applicationId={app.id}
            environmentId={activeEnvironmentId}
            deploymentName={activeDeploymentName}
          />

          {/* 6. 配置文件 */}
          <section id="sec-files" className="section scroll-mt-28 space-y-4">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div>
                <h3 className="section-title">配置文件（选填）</h3>
                <p className="mt-1 text-xs text-muted-foreground">
                  只读挂载进容器目录，单个文件最多 1 MiB；敏感文件永不回显。
                </p>
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={readOnly || files.length >= 50}
                data-config-edit=""
                onClick={() =>
                  setFiles([...files, { key: crypto.randomUUID(), path: "", content: "", sensitive: false, keepExisting: false }])
                }
              >
                <Plus />
                添加文件
              </Button>
            </div>
            {files.length === 0 ? (
              <div className="rounded-md border border-dashed bg-surface-subtle/40 px-4 py-6 text-center text-sm text-muted-foreground">
                尚未添加挂载配置文件。
              </div>
            ) : (
              <div className="space-y-3">
                {files.map((item, index) => (
                  <div key={item.key} className="space-y-3 rounded-lg border bg-surface-subtle/30 p-4">
                    <EditorInput
                      id={`file-path-${item.key}`}
                      label={`文件 ${index + 1} 挂载路径`}
                      required={!item.keepExisting}
                      value={item.path}
                      disabled={readOnly || item.keepExisting}
                      placeholder="/app/config/settings.json"
                      error={fieldErrors[`file-path-${item.key}`]}
                      onChange={(path) => {
                        setFiles(files.map((v) => (v.key === item.key ? { ...v, path } : v)));
                        if (fieldErrors[`file-path-${item.key}`]) {
                          setFieldError(`file-path-${item.key}`, validateMountPath(path, "配置文件挂载路径"));
                        }
                      }}
                      onBlur={() => {
                        if (!item.keepExisting) {
                          setFieldError(`file-path-${item.key}`, validateMountPath(item.path, "配置文件挂载路径"));
                        }
                      }}
                    />
                    <EditorInput
                      label={`文件 ${index + 1} 内容`}
                      value={item.keepExisting ? "" : item.content}
                      textarea
                      disabled={readOnly || item.keepExisting}
                      placeholder={item.keepExisting ? "已配置，保存时保留原内容" : "输入文件内容"}
                      onChange={(content) => setFiles(files.map((v) => (v.key === item.key ? { ...v, content } : v)))}
                    />
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <div className="flex flex-wrap items-center gap-3">
                        <label
                          className={`inline-flex h-8 cursor-pointer items-center gap-1.5 rounded-md border px-2.5 text-xs transition-colors ${
                            item.sensitive
                              ? "border-primary/35 bg-accent/60 font-medium text-foreground"
                              : "bg-surface-subtle/60 text-muted-foreground hover:border-border-strong"
                          }`}
                        >
                          <Checkbox
                            checked={item.sensitive}
                            disabled={readOnly || item.keepExisting}
                            onChange={(event) =>
                              setFiles(files.map((v) => (v.key === item.key ? { ...v, sensitive: event.target.checked } : v)))
                            }
                          />
                          <Lock className="size-3" aria-hidden="true" />
                          敏感文件
                        </label>
                        {item.keepExisting && !readOnly && (
                          <Button
                            type="button"
                            variant="outline"
                            size="sm"
                            data-config-edit=""
                            onClick={() =>
                              setFiles(files.map((v) => (v.key === item.key ? { ...v, content: "", keepExisting: false } : v)))
                            }
                          >
                            替换文件内容
                          </Button>
                        )}
                      </div>
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        className="text-muted-foreground hover:text-destructive"
                        disabled={readOnly}
                        data-config-edit=""
                        onClick={() => setFiles(files.filter((v) => v.key !== item.key))}
                      >
                        <Trash2 />
                        移除
                      </Button>
                    </div>
                  </div>
                ))}
              </div>
            )}
          </section>

          {/* 7. 持久卷 */}
          <section id="sec-volumes" className="section scroll-mt-28 space-y-4">
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div>
                <h3 className="section-title">持久卷（选填）</h3>
                <p className="mt-1 text-xs text-muted-foreground">
                  停止或解除挂载不会删除底层数据；删除卷需在应用归档后单独确认。
                </p>
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={readOnly || volumes.length >= 10}
                data-config-edit=""
                onClick={() => setVolumes([...volumes, { key: crypto.randomUUID(), name: "", mountPath: "", sizeGiB: "1" }])}
              >
                <Plus />
                添加卷
              </Button>
            </div>
            {volumes.length === 0 ? (
              <div className="rounded-md border border-dashed bg-surface-subtle/40 px-4 py-6 text-center text-sm text-muted-foreground">
                尚未添加持久卷。
              </div>
            ) : (
              <div className="space-y-3">
                {volumes.map((item, index) => (
                  <div key={item.key} className="space-y-3 rounded-lg border bg-surface-subtle/30 p-4">
                    <div className="grid gap-3 sm:grid-cols-3">
                      <EditorInput
                        id={`volume-name-${item.key}`}
                        label={`卷 ${index + 1} 名称`}
                        required
                        value={item.name}
                        disabled={readOnly}
                        placeholder="data"
                        error={fieldErrors[`volume-name-${item.key}`]}
                        onChange={(name) => {
                          setVolumes(volumes.map((v) => (v.key === item.key ? { ...v, name } : v)));
                          if (fieldErrors[`volume-name-${item.key}`]) {
                            setFieldError(`volume-name-${item.key}`, validateVolumeNameValue(name, item.key));
                          }
                        }}
                        onBlur={() => setFieldError(`volume-name-${item.key}`, validateVolumeNameValue(item.name, item.key))}
                      />
                      <EditorInput
                        id={`volume-path-${item.key}`}
                        label={`卷 ${index + 1} 挂载路径`}
                        required
                        value={item.mountPath}
                        disabled={readOnly}
                        placeholder="/var/lib/data"
                        error={fieldErrors[`volume-path-${item.key}`]}
                        onChange={(mountPath) => {
                          setVolumes(volumes.map((v) => (v.key === item.key ? { ...v, mountPath } : v)));
                          if (fieldErrors[`volume-path-${item.key}`]) {
                            setFieldError(`volume-path-${item.key}`, validateMountPath(mountPath, "持久卷挂载路径"));
                          }
                        }}
                        onBlur={() => setFieldError(`volume-path-${item.key}`, validateMountPath(item.mountPath, "持久卷挂载路径"))}
                      />
                      <EditorInput
                        id={`volume-size-${item.key}`}
                        label={`卷 ${index + 1} 容量（GiB）`}
                        type="number"
                        required
                        value={item.sizeGiB}
                        disabled={readOnly}
                        error={fieldErrors[`volume-size-${item.key}`]}
                        onChange={(sizeGiB) => {
                          setVolumes(volumes.map((v) => (v.key === item.key ? { ...v, sizeGiB } : v)));
                          if (fieldErrors[`volume-size-${item.key}`]) {
                            setFieldError(`volume-size-${item.key}`, validateVolumeSizeValue(sizeGiB));
                          }
                          clearFieldError("sec-volumes");
                        }}
                        onBlur={() => setFieldError(`volume-size-${item.key}`, validateVolumeSizeValue(item.sizeGiB))}
                      />
                    </div>
                    <div className="flex justify-end">
                      <Button
                        type="button"
                        variant="ghost"
                        size="sm"
                        className="text-muted-foreground hover:text-destructive"
                        disabled={readOnly}
                        data-config-edit=""
                        onClick={() => setVolumes(volumes.filter((v) => v.key !== item.key))}
                      >
                        <Trash2 />
                        移除
                      </Button>
                    </div>
                  </div>
                ))}
              </div>
            )}
            {fieldErrors["sec-volumes"] && <Notice tone="error">{fieldErrors["sec-volumes"]}</Notice>}
          </section>

          {formError &&
            (Object.keys(fieldErrors).length > 0 ? (
              <div
                role="status"
                className="flex items-start gap-2.5 rounded-lg border border-danger-border bg-danger-surface px-4 py-3 text-sm text-destructive"
              >
                <span>{formError}</span>
              </div>
            ) : (
              <Notice tone="error">{formError}</Notice>
            ))}

          {/* Unified sticky save bar prevents overlapping footer buttons and keeps actions reachable while scrolling. */}
          <StickySaveBar
            visible={!readOnly}
            message={
              dirty
                ? "运行配置有未保存的更改"
                : config.revision === 0n
                  ? "当前为系统建议值（尚未保存）"
                  : config.confirmed
                    ? `当前配置 v${config.revision.toString()} 已确认`
                    : `当前配置 v${config.revision.toString()} 为未确认草稿`
            }
            hint={
              dirty
                ? "保存将生成新配置版本，需在部署页发布后生效。"
                : "保存为已确认配置后即可用于部署预检；保存不会自动触发构建或部署。"
            }
          >
            {dirty && (
              <Button type="button" variant="ghost" size="sm" disabled={saving} onClick={resetDraft}>
                放弃修改
              </Button>
            )}
            <Button type="button" variant="outline" size="sm" disabled={saving} onClick={() => void save(false)}>
              存为草稿
            </Button>
            <Button type="button" size="sm" disabled={saving} onClick={() => void save(true)}>
              {saving ? (
                <>
                  <LoaderCircle className="animate-spin" />
                  正在保存…
                </>
              ) : (
                "保存并确认配置"
              )}
            </Button>
          </StickySaveBar>
        </div>
      </div>
    </div>
  );
}

function SavedChanges({ config, canRestore }: { config: RuntimeConfig; canRestore: boolean }) {
  const client = useQueryClient();
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const application = {
    workspaceId: app.workspaceId,
    applicationId: app.id,
    environmentId: activeEnvironmentId,
    deploymentName: activeDeploymentName,
  };
  const status = useRPC(DeploymentService.method.getRuntimeStatus, application);
  const baseRevision = status.data?.status?.servingConfigRevision ?? 0n;
  const targetRevision = config.revision;
  const needsComparison = baseRevision > 0n && baseRevision !== targetRevision;
  const comparison = useRPC(
    RuntimeConfigService.method.compareRuntimeConfigs,
    { ...application, baseRevision, targetRevision },
    { enabled: needsComparison },
  );
  const retry = useRef({ source: 0n, key: "" });

  if (!needsComparison) return null;
  return (
    <section className="section space-y-3 border-warning-border bg-warning-surface/40">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 className="section-title">未部署的配置差异</h3>
          <p className="mt-0.5 text-xs text-muted-foreground tabular-nums">
            当前线上生效 v{baseRevision.toString()}，最新已保存 v{targetRevision.toString()}。
          </p>
        </div>
        {canRestore && baseRevision < targetRevision && !!comparison.data?.changes.length && (
          <ConfirmAction
            label="放弃已保存更改"
            destructive
            successToast={`已按生效版本 v${baseRevision.toString()} 创建新草稿`}
            description={`用生效版本 v${baseRevision.toString()} 的配置创建新草稿。此操作保留历史配置，不重启应用，也不改动持久卷。`}
            onConfirm={async () => {
              const latest = await platform.deployments.getRuntimeStatus(application);
              if (latest.status?.servingConfigRevision !== baseRevision) {
                await invalidateMethods(client, ["GetRuntimeStatus"]);
                throw new Error("生效版本已变化，请重新核对差异。");
              }
              if (retry.current.source !== baseRevision) retry.current = { source: baseRevision, key: crypto.randomUUID() };
              await platform.runtime.restoreRuntimeConfig({
                ...application,
                sourceRevision: baseRevision,
                expectedRevision: targetRevision,
                idempotencyKey: retry.current.key,
              });
              await invalidateMethods(client, ["GetRuntimeConfig", "GetApplicationConnection", "ListAuditEvents"]);
            }}
          />
        )}
      </div>
      <QueryState query={comparison}>
        {comparison.data && <RuntimeChanges changes={comparison.data.changes} />}
      </QueryState>
    </section>
  );
}

// Visual string-array editor backed by a JSON string so existing validation and payload serialization stay intact.
function StringListEditor({
  id,
  label,
  value,
  onChange,
  onBlur,
  disabled,
  placeholder,
  jsonPlaceholder,
  emptyHint,
  addLabel,
  error,
}: {
  id: string;
  label: string;
  value: string;
  onChange: (nextJson: string) => void;
  onBlur?: () => void;
  disabled?: boolean;
  placeholder: string;
  jsonPlaceholder: string;
  emptyHint: string;
  addLabel: string;
  error?: string;
}) {
  const [jsonMode, setJsonMode] = useState(false);
  let parsed: string[] | null = null;
  try {
    const candidate = JSON.parse(value || "[]");
    if (Array.isArray(candidate) && candidate.every((item) => typeof item === "string")) {
      parsed = candidate;
    }
  } catch {
    parsed = null;
  }
  const showJson = jsonMode || parsed === null;
  const items = parsed ?? [];

  function updateItems(next: string[]) {
    onChange(JSON.stringify(next));
  }

  return (
    <div className="min-w-0 space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Label htmlFor={id}>{showJson ? `${label}（JSON 数组）` : label}</Label>
        <button
          type="button"
          className="text-link text-xs"
          onClick={() => setJsonMode((prev) => !prev)}
          disabled={parsed === null && showJson}
        >
          {showJson ? "切回逐项编辑" : "JSON 编辑"}
        </button>
      </div>
      {showJson ? (
        <Input
          id={id}
          value={value}
          disabled={disabled}
          aria-invalid={Boolean(error)}
          placeholder={jsonPlaceholder}
          className={`font-mono text-xs ${error ? "border-destructive focus-visible:ring-destructive" : ""}`}
          onChange={(event) => onChange(event.target.value)}
          onBlur={onBlur}
        />
      ) : (
        <div className="space-y-2">
          {items.length === 0 ? (
            <p className="rounded-md border border-dashed bg-surface-subtle/40 px-3 py-2 text-xs text-muted-foreground">
              {emptyHint}
            </p>
          ) : (
            <div className="space-y-1.5">
              {items.map((entry, index) => (
                <div key={`${id}-${index}`} className="flex items-center gap-1.5">
                  <Input
                    id={index === 0 ? id : undefined}
                    aria-label={`${label}第 ${index + 1} 项`}
                    value={entry}
                    disabled={disabled}
                    placeholder={placeholder}
                    className="h-8 font-mono text-xs"
                    onChange={(event) => updateItems(items.map((cur, i) => (i === index ? event.target.value : cur)))}
                  />
                  <Button
                    type="button"
                    variant="ghost"
                    size="icon"
                    className="size-8 shrink-0 text-muted-foreground hover:text-destructive"
                    aria-label={`移除${label}第 ${index + 1} 项`}
                    disabled={disabled}
                    onClick={() => updateItems(items.filter((_, i) => i !== index))}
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
            id={items.length === 0 ? id : undefined}
            className="h-7 gap-1 text-xs"
            disabled={disabled}
            onClick={() => updateItems([...items, ""])}
          >
            <Plus className="size-3" />
            {addLabel}
          </Button>
        </div>
      )}
      {error && (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      )}
    </div>
  );
}

const sharedScopeBadgeLabel: Record<string, string> = {
  INSTANCE: "INSTANCE",
  INSTANCE_ENVIRONMENT: "INSTANCE_ENV",
  WORKSPACE: "WORKSPACE",
  WORKSPACE_ENVIRONMENT: "WORKSPACE_ENV",
  APPLICATION: "APP",
};

function SharedVariablePreviewSection({
  workspaceId,
  applicationId,
  environmentId,
  deploymentName,
}: {
  workspaceId: string;
  applicationId: string;
  environmentId: string;
  deploymentName: string;
}) {
  const query = useRPC(SharedVariableService.method.previewResolvedVariables, {
    workspaceId,
    applicationId,
    environmentId,
    deploymentName,
  });
  const items = query.data?.variables ?? [];
  const errors = query.data?.errors ?? [];

  return (
    <section id="sec-shared-vars" aria-label="共享变量继承预览" className="section scroll-mt-28 space-y-4">
      <div className="flex flex-wrap items-start justify-between gap-2">
        <div>
          <h3 className="section-title">5 层共享变量继承预览</h3>
          <p className="mt-1 text-xs text-muted-foreground">
            按优先级 <code className="inline-code">INSTANCE</code> → <code className="inline-code">INSTANCE_ENV</code> →{" "}
            <code className="inline-code">WORKSPACE</code> → <code className="inline-code">WORKSPACE_ENV</code> →{" "}
            <code className="inline-code">APP</code> 解析当前部署生效变量。
          </p>
        </div>
        {query.data && (
          <Badge variant="outline" className="tabular-nums">
            共 {query.data.totalCount} 项
          </Badge>
        )}
      </div>
      <p className="text-xs text-muted-foreground">
        跨应用引用语法：在变量值中使用 <code className="inline-code">${`{{app.KEY}}`}</code> 或{" "}
        <code className="inline-code">${`{{app:slot.KEY}}`}</code> 可引用同环境其他应用的变量或输出。
      </p>
      {errors.length > 0 && (
        <Notice tone="warning">
          变量解析存在问题：{errors.join("；")}
        </Notice>
      )}
      <QueryState query={query}>
        {items.length === 0 ? (
          <div className="rounded-md border border-dashed bg-surface-subtle/40 px-4 py-6 text-center text-sm text-muted-foreground">
            当前部署暂无可预览的共享或应用变量。
          </div>
        ) : (
          <div className="overflow-x-auto rounded-lg border">
            <table className="w-full text-left text-xs">
              <thead className="border-b bg-surface-subtle/60 text-muted-foreground">
                <tr>
                  <th className="px-3 py-2 font-medium">变量名</th>
                  <th className="px-3 py-2 font-medium">来源层级</th>
                  <th className="px-3 py-2 font-medium">值</th>
                  <th className="px-3 py-2 font-medium">状态 / 覆盖</th>
                </tr>
              </thead>
              <tbody className="divide-y">
                {items.map((item, idx) => {
                  const badgeLabel = sharedScopeBadgeLabel[item.sourceScope] ?? item.sourceScope;
                  const shadowed = Boolean(item.shadowedBy);
                  return (
                    <tr
                      key={`${item.name}:${item.sourceScope}:${item.sourceEnvironmentId}:${idx}`}
                      className={shadowed ? "bg-surface-subtle/30 text-muted-foreground" : undefined}
                    >
                      <td className="px-3 py-2 font-mono font-medium">{item.name}</td>
                      <td className="px-3 py-2">
                        <Badge variant={shadowed ? "outline" : "secondary"} className="font-mono text-[11px]">
                          {badgeLabel}
                        </Badge>
                      </td>
                      <td className="px-3 py-2 font-mono">
                        {item.sensitive ? (
                          <span className="inline-flex items-center gap-1 text-muted-foreground">
                            <Lock className="size-3" aria-hidden="true" />
                            ••••••
                          </span>
                        ) : (
                          item.plainValue || "—"
                        )}
                      </td>
                      <td className="px-3 py-2">
                        {shadowed ? (
                          <span className="text-muted-foreground">
                            已被 <code className="inline-code">{item.shadowedBy}</code> 覆盖
                          </span>
                        ) : (
                          <span className="font-medium text-success">生效中</span>
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </QueryState>
    </section>
  );
}

function EditorInput({
  id: providedId,
  label,
  value,
  onChange,
  onBlur,
  disabled,
  type = "text",
  placeholder,
  textarea,
  required,
  error,
}: {
  id?: string;
  label: string;
  value: string;
  onChange: (value: string) => void;
  onBlur?: () => void;
  disabled?: boolean;
  type?: string;
  placeholder?: string;
  textarea?: boolean;
  required?: boolean;
  error?: string;
}) {
  const generatedId = useId();
  const id = providedId ?? generatedId;
  const errorClass = error ? "border-destructive focus-visible:ring-destructive" : undefined;
  return (
    <div className="min-w-0 space-y-1.5">
      <div className="flex items-center">
        <Label htmlFor={id}>{label}</Label>
        {required && (
          <span className="ml-0.5 text-destructive" aria-hidden="true">
            *
          </span>
        )}
      </div>
      {textarea ? (
        <Textarea
          id={id}
          value={value}
          disabled={disabled}
          aria-required={required}
          aria-invalid={Boolean(error)}
          className={errorClass}
          rows={4}
          placeholder={placeholder}
          autoComplete="off"
          onChange={(event) => onChange(event.target.value)}
          onBlur={onBlur}
        />
      ) : (
        <Input
          id={id}
          value={value}
          disabled={disabled}
          aria-required={required}
          aria-invalid={Boolean(error)}
          className={errorClass}
          type={type}
          placeholder={placeholder}
          autoComplete="off"
          onChange={(event) => onChange(event.target.value)}
          onBlur={onBlur}
        />
      )}
      {error && (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      )}
    </div>
  );
}
