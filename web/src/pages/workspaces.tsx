import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Link, Outlet, useNavigate, useParams, useRouterState, useSearch } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import {
  Activity,
  ArrowRight,
  Boxes,
  Box,
  Database,
  ExternalLink,
  FileClock,
  FolderKanban,
  Hammer,
  Layers,
  LayoutDashboard,
  LayoutGrid,
  List,
  LoaderCircle,
  MoreHorizontal,
  Pencil,
  Plus,
  Rocket,
  Search,
  Settings2,
  SlidersHorizontal,
  Trash2,
  UserPlus,
  Users,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { z } from "zod";
import {
  WorkspaceService,
  ApplicationService,
  type Workspace,
  type Application,
  type ApplicationEnvironment,
  type ApplicationDeployment,
} from "../gen/platform/v1/resources_pb";
import { InventoryService } from "../gen/platform/v1/inventory_pb";
import { CatalogService, type CatalogTemplate } from "../gen/platform/v1/catalog_pb";
import { Button } from "../components/ui/button";
import { Badge } from "../components/ui/badge";
import { Checkbox } from "../components/ui/checkbox";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Textarea } from "../components/ui/textarea";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DialogTrigger,
} from "../components/ui/dialog";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "../components/ui/dropdown-menu";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "../components/ui/tabs";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { Tooltip, TooltipContent, TooltipTrigger } from "../components/ui/tooltip";
import {
  ConfirmAction,
  DataForm,
  DataTable,
  Empty,
  Heading,
  Notice,
  Pager,
  QueryState,
  SecretOnce,
  required,
  resourceName,
} from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { DangerSection } from "../components/danger-section";
import { RelativeTime } from "../components/relative-time";
import { SidebarLayout } from "../components/sidebar-layout";
import { CardsSkeleton, TableSkeleton } from "../components/skeletons";
import { StatusBadge, StatusFromMeta } from "../components/status-badge";
import { entityInitial, suggestSlug } from "../lib/format";
import { can, errorMessage, platform, roleLabel } from "../lib/platform";
import { invalidateMethods, useRPC, useUser } from "../lib/queries";
import { activeStatusMeta, catalogCategoryLabel, deployModeLabel, runtimeStateMeta, runtimeTypeLabel } from "../lib/status";
import { AuditEvents } from "./audit";
import { SharedVariablesPage } from "./shared-variables";

const WorkspaceContext = createContext<Workspace | undefined>(undefined);
const ApplicationContext = createContext<Application | undefined>(undefined);

export type ApplicationEnvironmentContextValue = {
  activeEnvironment?: ApplicationEnvironment;
  environments: ApplicationEnvironment[];
  activeEnvironmentId: string;
  activeEnvironmentSlug: string;
  setEnvironmentSlug: (slug: string) => void;
  loading: boolean;
};

const defaultApplicationEnvironment: ApplicationEnvironmentContextValue = {
  environments: [],
  activeEnvironmentId: "",
  activeEnvironmentSlug: "",
  setEnvironmentSlug: () => {},
  loading: false,
};

const ApplicationEnvironmentContext = createContext<ApplicationEnvironmentContextValue>(
  defaultApplicationEnvironment,
);

export type ApplicationDeploymentContextValue = {
  activeDeployment?: ApplicationDeployment;
  deployments: ApplicationDeployment[];
  activeDeploymentName: string; // always non-empty, defaults to "default"
  setDeploymentName: (slug: string) => void;
  loading: boolean;
};

const defaultApplicationDeployment: ApplicationDeploymentContextValue = {
  deployments: [],
  activeDeploymentName: "default",
  setDeploymentName: () => {},
  loading: false,
};

const ApplicationDeploymentContext = createContext<ApplicationDeploymentContextValue>(
  defaultApplicationDeployment,
);

export function useWorkspace() {
  const value = useContext(WorkspaceContext);
  if (!value) throw new Error("未加载工作空间");
  return value;
}
export function useApplication() {
  const value = useContext(ApplicationContext);
  if (!value) throw new Error("未加载应用");
  return value;
}
export function useApplicationEnvironment() {
  return useContext(ApplicationEnvironmentContext);
}
export function useApplicationDeployment() {
  return useContext(ApplicationDeploymentContext);
}

function readEnvFromLocation(search: unknown, searchStr?: string): string {
  if (search && typeof search === "object" && "env" in search && typeof (search as { env?: unknown }).env === "string") {
    const val = (search as { env: string }).env.trim();
    if (val) return val;
  }
  if (searchStr) {
    const val = new URLSearchParams(searchStr).get("env")?.trim();
    if (val) return val;
  }
  if (typeof window !== "undefined") {
    const val = new URLSearchParams(window.location.search).get("env")?.trim();
    if (val) return val;
  }
  return "";
}

function readDeploymentFromLocation(search: unknown, searchStr?: string): string {
  if (search && typeof search === "object" && "deployment" in search && typeof (search as { deployment?: unknown }).deployment === "string") {
    const val = (search as { deployment: string }).deployment.trim();
    if (val) return val;
  }
  if (searchStr) {
    const val = new URLSearchParams(searchStr).get("deployment")?.trim();
    if (val) return val;
  }
  if (typeof window !== "undefined") {
    const val = new URLSearchParams(window.location.search).get("deployment")?.trim();
    if (val) return val;
  }
  return "";
}

export function needsFirstConfig(deployment?: ApplicationDeployment) {
  return Boolean(
    deployment &&
      !deployment.servingReleaseId &&
      (!deployment.observedState || deployment.observedState === "NOT_DEPLOYED") &&
      (deployment.latestConfigRevision === 0n || !deployment.latestConfigConfirmed),
  );
}

// Builds the shared `{ env, deployment }` search params for app navigation links;
// default environment and "default" deployment slots are omitted to keep URLs clean.
export function contextSearchParams(
  activeEnvironment?: ApplicationEnvironment,
  deploymentName?: string,
): { env?: string; deployment?: string } {
  return {
    env: activeEnvironment && !activeEnvironment.isDefault ? activeEnvironment.environmentSlug : undefined,
    deployment: deploymentName && deploymentName !== "default" ? deploymentName : undefined,
  };
}

export function useCursor() {
  const search = useSearch({ strict: false }) as { cursor?: string };
  const navigate = useNavigate();
  return {
    cursor: search.cursor ?? "",
    onPage: (cursor: string) => void navigate({ to: ".", search: { cursor: cursor || undefined } as never }),
  };
}

export function CreateWorkspaceDialog({
  open,
  onOpenChange,
  trigger,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  trigger?: ReactNode;
  onCreated?: () => Promise<void> | void;
}) {
  const client = useQueryClient();
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [slugEdited, setSlugEdited] = useState(false);
  const [description, setDescription] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const [fieldErrors, setFieldErrors] = useState<{ name?: string; slug?: string; description?: string }>({});

  function validateWsField(field: "name" | "slug" | "description", value: string): string {
    if (field === "name") {
      if (!value.trim()) return "请填写工作空间名称（例如：核心业务）。";
      const res = required.max(100, "名称最多 100 字符，请精简后重试。").safeParse(value);
      return res.success ? "" : res.error.issues[0]?.message ?? "请填写工作空间名称";
    }
    if (field === "slug") {
      if (!value.trim()) return "请填写空间标识（小写字母开头，仅含小写字母、数字与中划线，如 core-apps）。";
      const res = resourceName.safeParse(value);
      return res.success ? "" : res.error.issues[0]?.message ?? "空间标识格式不符合要求";
    }
    if (value.length > 2000) return "说明最多 2000 字符，请精简后重试。";
    return "";
  }

  function reset() {
    setName("");
    setSlug("");
    setSlugEdited(false);
    setDescription("");
    setError("");
    setFieldErrors({});
  }

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (pending) return;
    const nextErrors = {
      name: validateWsField("name", name),
      slug: validateWsField("slug", slug),
      description: validateWsField("description", description),
    };
    setFieldErrors(nextErrors);
    const firstMsg = nextErrors.name || nextErrors.slug || nextErrors.description;
    if (firstMsg) {
      setError(firstMsg);
      return;
    }
    setPending(true);
    setError("");
    try {
      await platform.workspaces.createWorkspace({
        name: name.trim(),
        slug: slug.trim(),
        description,
      });
      await invalidateMethods(client, ["ListWorkspaces"]);
      await onCreated?.();
      toast.success(`已创建工作空间「${name.trim()}」`);
      reset();
      onOpenChange(false);
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  }

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!pending) {
          onOpenChange(next);
          if (!next) reset();
        }
      }}
    >
      {trigger && <DialogTrigger asChild>{trigger}</DialogTrigger>}
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>创建工作空间</DialogTitle>
          <DialogDescription>
            空间用于组织团队成员与归属应用。空间标识创建后不可修改，将用于 URL 与命令行。
          </DialogDescription>
        </DialogHeader>
        <form className="space-y-4" noValidate onSubmit={(event) => void submit(event)}>
          <div className="space-y-1.5">
            <div className="flex items-center gap-1">
              <Label htmlFor="create-ws-name">工作空间名称</Label>
              <span aria-hidden="true" className="text-sm leading-none text-destructive">
                *
              </span>
            </div>
            <Input
              id="create-ws-name"
              aria-required="true"
              aria-invalid={Boolean(fieldErrors.name)}
              value={name}
              placeholder="例如 核心业务"
              disabled={pending}
              onBlur={() => setFieldErrors((prev) => ({ ...prev, name: validateWsField("name", name) }))}
              onChange={(event) => {
                const next = event.target.value;
                setName(next);
                if (fieldErrors.name) setFieldErrors((prev) => ({ ...prev, name: validateWsField("name", next) }));
                if (!slugEdited) {
                  const suggested = suggestSlug(next);
                  setSlug(suggested);
                  if (fieldErrors.slug) setFieldErrors((prev) => ({ ...prev, slug: validateWsField("slug", suggested) }));
                }
              }}
            />
            {fieldErrors.name && (
              <p role="alert" className="text-xs text-destructive">
                {fieldErrors.name}
              </p>
            )}
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center gap-1">
              <Label htmlFor="create-ws-slug">空间标识</Label>
              <span aria-hidden="true" className="text-sm leading-none text-destructive">
                *
              </span>
            </div>
            <Input
              id="create-ws-slug"
              aria-required="true"
              aria-invalid={Boolean(fieldErrors.slug)}
              value={slug}
              placeholder="例如 core-apps"
              disabled={pending}
              className="font-mono text-sm"
              onBlur={() => setFieldErrors((prev) => ({ ...prev, slug: validateWsField("slug", slug) }))}
              onChange={(event) => {
                const next = event.target.value;
                setSlug(next);
                setSlugEdited(true);
                if (fieldErrors.slug) setFieldErrors((prev) => ({ ...prev, slug: validateWsField("slug", next) }));
              }}
            />
            {fieldErrors.slug ? (
              <p role="alert" className="text-xs text-destructive">
                {fieldErrors.slug}
              </p>
            ) : (
              <p className="text-xs text-muted-foreground">
                {name.trim() && !slugEdited && !suggestSlug(name)
                  ? "当前名称不含可自动转换的英文或数字，请手动输入小写字母开头的英文标识。"
                  : "小写字母开头，支持小写字母、数字与中划线，最长 30 位且全局唯一。"}
              </p>
            )}
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="create-ws-desc">空间说明</Label>
            <Textarea
              id="create-ws-desc"
              rows={3}
              aria-invalid={Boolean(fieldErrors.description)}
              value={description}
              disabled={pending}
              placeholder="选填；简要说明此空间的业务职责"
              className="min-h-[72px]"
              onBlur={() => setFieldErrors((prev) => ({ ...prev, description: validateWsField("description", description) }))}
              onChange={(event) => {
                const next = event.target.value;
                setDescription(next);
                if (fieldErrors.description) setFieldErrors((prev) => ({ ...prev, description: validateWsField("description", next) }));
              }}
            />
            {fieldErrors.description && (
              <p role="alert" className="text-xs text-destructive">
                {fieldErrors.description}
              </p>
            )}
          </div>
          {error && <Notice tone="error">{error}</Notice>}
          <div className="flex justify-end gap-2 pt-2">
            <Button type="button" variant="outline" disabled={pending} onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={pending}>
              {pending ? "正在创建…" : "创建工作空间"}
            </Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// Unified 3-mode creation dialog: source deploy, direct image deploy, and one-click template deploy.
function CreateApplicationDialog({
  open,
  onOpenChange,
  trigger,
  workspace,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  trigger?: ReactNode;
  workspace: Workspace;
}) {
  const client = useQueryClient();
  const navigate = useNavigate();
  const [mode, setMode] = useState("source");
  const [sourceName, setSourceName] = useState("");
  const [imageName, setImageName] = useState("");
  const [pending, setPending] = useState(false);
  const [error, setError] = useState("");
  const [key, setKey] = useState(() => crypto.randomUUID());
  const [submittedKey, setSubmittedKey] = useState("");

  const catalog = useRPC(CatalogService.method.listTemplates, { category: "" }, { enabled: open });
  const [category, setCategory] = useState("");
  const [selected, setSelected] = useState<CatalogTemplate>();
  const [tplName, setTplName] = useState("");
  const [version, setVersion] = useState("");
  const [storage, setStorage] = useState("");
  const [overrides, setOverrides] = useState<Record<string, string>>({});
  const [plainErrors, setPlainErrors] = useState<{ SOURCE?: string; IMAGE?: string }>({});
  const [tplErrors, setTplErrors] = useState<{ name?: string; storage?: string }>({});
  const idempotency = useRef({ fingerprint: "", key: "" });
  const validateAppName = (raw: string) => {
    const res = resourceName.safeParse(raw);
    return res.success ? "" : res.error.issues[0]?.message ?? "请填写应用名称";
  };
  const validateTplStorage = (raw: string) => {
    if (!selected?.volumes.length) return "";
    if (!/^\d+$/.test(raw) || Number(raw) < 1 || Number(raw) > 100) {
      return "存储容量必须为 1～100 GiB 的整数。";
    }
    return "";
  };

  function reset() {
    setSourceName("");
    setImageName("");
    setMode("source");
    setError("");
    setPlainErrors({});
    setTplErrors({});
    setCategory("");
    setSelected(undefined);
    setTplName("");
    setVersion("");
    setStorage("");
    setOverrides({});
    setSubmittedKey("");
    idempotency.current = { fingerprint: "", key: "" };
  }

  async function submitPlain(deployMode: "SOURCE" | "IMAGE") {
    if (pending) return;
    const rawName = deployMode === "SOURCE" ? sourceName : imageName;
    const nameCheck = resourceName.safeParse(rawName);
    if (!nameCheck.success) {
      setError(nameCheck.error.issues[0]?.message ?? "请填写应用名称");
      return;
    }
    setPending(true);
    setError("");
    try {
      // Retrying the same mode and name reuses the idempotency key; changing either generates a fresh one.
      const fingerprint = `${deployMode}:${rawName}`;
      const same = submittedKey === fingerprint;
      const requestKey = !submittedKey || same ? key : crypto.randomUUID();
      setKey(requestKey);
      setSubmittedKey(fingerprint);
      const response = await platform.applications.createApplication({
        workspaceId: workspace.id,
        name: rawName.trim(),
        deployMode,
        idempotencyKey: requestKey,
      });
      if (!response.application) {
        throw new Error("控制面没有返回应用，请刷新列表确认后再重试。");
      }
      toast.success(
        deployMode === "SOURCE"
          ? `已创建应用「${response.application.name}」，请确认运行配置`
          : `已创建镜像应用「${response.application.name}」，请确认端口与卷配置后部署镜像`,
      );
      await invalidateMethods(client, ["ListApplications"]);
      reset();
      onOpenChange(false);
      await navigate({
        to: "/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config",
        params: { workspaceSlug: workspace.slug, applicationSlug: response.application.name },
      });
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  }

  function selectTemplate(template: CatalogTemplate) {
    setSelected(template);
    setTplName(template.id);
    setVersion(template.defaultVersion || template.versions[0] || "");
    setStorage(template.volumes.length ? String(template.volumes[0].defaultSizeGib) : "");
    const next: Record<string, string> = {};
    for (const variable of template.variables) {
      if (variable.editable) next[variable.name] = variable.defaultValue;
    }
    setOverrides(next);
    setError("");
  }

  async function submitTemplate() {
    if (pending || !selected) return;
    const nameCheck = resourceName.safeParse(tplName);
    if (!nameCheck.success) {
      setError(nameCheck.error.issues[0]?.message ?? "请填写应用名称");
      return;
    }
    if (selected.volumes.length && (!/^\d+$/.test(storage) || Number(storage) < 1 || Number(storage) > 100)) {
      setError("存储容量必须为 1～100 GiB 的整数。");
      return;
    }
    setPending(true);
    setError("");
    try {
      // Same template input reuses the idempotency key on retry; any change generates a fresh one.
      const fingerprint = JSON.stringify({ id: selected.id, name: tplName.trim(), version, storage, overrides });
      if (fingerprint !== idempotency.current.fingerprint) {
        idempotency.current = { fingerprint, key: crypto.randomUUID() };
      }
      const response = await platform.catalog.deployTemplate({
        workspaceId: workspace.id,
        name: tplName.trim(),
        templateId: selected.id,
        version,
        storageSizeGib: selected.volumes.length ? BigInt(storage) : 0n,
        // Only editable variables are shown; empty values fall back to template defaults.
        overrides: Object.fromEntries(Object.entries(overrides).filter(([, value]) => value.trim() !== "")),
        idempotencyKey: idempotency.current.key,
      });
      if (!response.application) {
        throw new Error("控制面没有返回应用，请刷新列表确认后再重试。");
      }
      toast.success(`已创建模板应用「${response.application.name}」，可在概览页查看连接信息`);
      await invalidateMethods(client, ["ListApplications"]);
      reset();
      onOpenChange(false);
      await navigate({
        to: "/w/$workspaceSlug/apps/$applicationSlug",
        params: { workspaceSlug: workspace.slug, applicationSlug: response.application.name },
      });
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  }

  const categories = [
    { value: "", label: "全部" },
    { value: "DATABASE", label: catalogCategoryLabel("DATABASE") },
    { value: "MQ", label: catalogCategoryLabel("MQ") },
    { value: "STORAGE", label: catalogCategoryLabel("STORAGE") },
    { value: "APP", label: catalogCategoryLabel("APP") },
  ];
  const templates = (catalog.data?.templates ?? []).filter((item) => !category || item.category === category);
  const editableVariables = selected?.variables.filter((variable) => variable.editable) ?? [];

  const plainNameForm = (deployMode: "SOURCE" | "IMAGE") => {
    const inputId = deployMode === "SOURCE" ? "create-app-name-source" : "create-app-name-image";
    const value = deployMode === "SOURCE" ? sourceName : imageName;
    const setValue = deployMode === "SOURCE" ? setSourceName : setImageName;
    const fieldError = plainErrors[deployMode];
    return (
      <form
        className="space-y-4"
        noValidate
        onSubmit={(event) => {
          event.preventDefault();
          void submitPlain(deployMode);
        }}
      >
        <div className="space-y-1.5">
          <div className="flex items-center gap-1">
            <Label htmlFor={inputId}>应用名称</Label>
            <span aria-hidden="true" className="text-sm leading-none text-destructive">
              *
            </span>
          </div>
          <Input
            id={inputId}
            aria-required="true"
            aria-invalid={Boolean(fieldError)}
            value={value}
            placeholder="例如 my-service"
            disabled={pending}
            onBlur={() => setPlainErrors((prev) => ({ ...prev, [deployMode]: validateAppName(value) }))}
            onChange={(event) => {
              const next = event.target.value;
              setValue(next);
              if (fieldError) setPlainErrors((prev) => ({ ...prev, [deployMode]: validateAppName(next) }));
            }}
          />
          {fieldError ? (
            <p role="alert" className="text-xs text-destructive">
              {fieldError}
            </p>
          ) : (
            <p className="text-xs text-muted-foreground">小写字母开头，支持小写字母、数字和中划线，最长 30 位，创建后不可修改。</p>
          )}
        </div>
        <div className="flex justify-end gap-2">
          <Button
            type="button"
            variant="outline"
            disabled={pending}
            onClick={() => {
              onOpenChange(false);
              reset();
            }}
          >
            取消
          </Button>
          <Button type="submit" disabled={pending}>
            {pending ? "正在创建…" : "创建并配置"}
          </Button>
        </div>
      </form>
    );
  };

  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!pending) {
          onOpenChange(next);
          if (!next) reset();
        }
      }}
    >
      {trigger && <DialogTrigger asChild>{trigger}</DialogTrigger>}
      <DialogContent
        className={`max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto ${mode === "template" ? "sm:max-w-2xl" : "sm:max-w-lg"}`}
      >
        <DialogHeader>
          <DialogTitle>创建应用</DialogTitle>
          <DialogDescription>
            归属「{workspace.name}」。三种方式共用同一套运行配置：源码部署稍后构建，镜像与模板可更快上线。
          </DialogDescription>
        </DialogHeader>
        <Tabs
          value={mode}
          onValueChange={(next) => {
            setMode(next);
            setError("");
          }}
        >
          <TabsList className="grid w-full grid-cols-3">
            <TabsTrigger value="source">源码部署</TabsTrigger>
            <TabsTrigger value="image">镜像直部署</TabsTrigger>
            <TabsTrigger value="template">模板部署</TabsTrigger>
          </TabsList>
          <TabsContent value="source" className="mt-4 space-y-3">
            <p className="text-sm text-muted-foreground">
              创建后可直接构建。首次部署前，需在「运行配置」中核对服务类型和端口，点击「保存并确认配置」。
            </p>
            {plainNameForm("SOURCE")}
          </TabsContent>
          <TabsContent value="image" className="mt-4 space-y-3">
            <Notice tone="info">直接部署 OCI 镜像前，需在「运行配置」中核对服务类型和端口，点击「保存并确认配置」。</Notice>
            {plainNameForm("IMAGE")}
          </TabsContent>
          <TabsContent value="template" className="mt-4 space-y-4">
            {!selected ? (
              <>
                <div className="flex flex-wrap gap-1.5" role="group" aria-label="模板分类">
                  {categories.map((item) => (
                    <button
                      key={item.value}
                      type="button"
                      aria-pressed={category === item.value}
                      onClick={() => setCategory(item.value)}
                      className={`rounded-full border px-2.5 py-1 text-xs font-medium transition-colors ${
                        category === item.value
                          ? "border-primary/40 bg-accent text-foreground"
                          : "bg-surface-subtle/60 text-muted-foreground hover:border-border-strong hover:text-foreground"
                      }`}
                    >
                      {item.label}
                    </button>
                  ))}
                </div>
                <QueryState query={catalog}>
                  {templates.length ? (
                    <div className="grid gap-2.5 sm:grid-cols-2">
                      {templates.map((template) => (
                        <button
                          key={template.id}
                          type="button"
                          onClick={() => selectTemplate(template)}
                          className="rounded-lg border bg-card px-3.5 py-2.5 text-left transition-all hover:border-border-strong hover:bg-surface-subtle/50"
                        >
                          <div className="flex items-center justify-between gap-2">
                            <span className="text-sm font-medium">{template.name}</span>
                            <Badge variant="outline">{runtimeTypeLabel(template.runtimeType)}</Badge>
                          </div>
                          <span className="mt-0.5 block text-xs text-muted-foreground">{template.summary}</span>
                          {template.resourceNote && (
                            <span className="mt-1 block text-xs text-warning">{template.resourceNote}</span>
                          )}
                        </button>
                      ))}
                    </div>
                  ) : (
                    <p className="rounded-md border border-dashed bg-surface-subtle/40 px-4 py-6 text-center text-sm text-muted-foreground">
                      该分类暂无模板，请更换分类或稍后再试。
                    </p>
                  )}
                </QueryState>
              </>
            ) : (
              <form
                className="space-y-4"
                noValidate
                onSubmit={(event) => {
                  event.preventDefault();
                  void submitTemplate();
                }}
              >
                <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border bg-surface-subtle/60 px-3.5 py-2.5">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="text-sm font-semibold">{selected.name}</span>
                      <Badge variant="outline">{runtimeTypeLabel(selected.runtimeType)}</Badge>
                    </div>
                    <p className="mt-0.5 text-xs text-muted-foreground">{selected.summary}</p>
                  </div>
                  <Button type="button" variant="outline" size="sm" disabled={pending} onClick={() => setSelected(undefined)}>
                    更换模板
                  </Button>
                </div>
                {selected.resourceNote && <Notice tone="warning">{selected.resourceNote}</Notice>}
                <div className="grid gap-4 sm:grid-cols-2">
                  <div className="space-y-1.5">
                    <div className="flex items-center gap-1">
                      <Label htmlFor="tpl-app-name">应用名称</Label>
                      <span aria-hidden="true" className="text-sm leading-none text-destructive">
                        *
                      </span>
                    </div>
                    <Input
                      id="tpl-app-name"
                      aria-required="true"
                      aria-invalid={Boolean(tplErrors.name)}
                      value={tplName}
                      disabled={pending}
                      className="font-mono text-sm"
                      onBlur={() => setTplErrors((prev) => ({ ...prev, name: validateAppName(tplName) }))}
                      onChange={(event) => {
                        const next = event.target.value;
                        setTplName(next);
                        if (tplErrors.name) setTplErrors((prev) => ({ ...prev, name: validateAppName(next) }));
                      }}
                    />
                    {tplErrors.name && (
                      <p role="alert" className="text-xs text-destructive">
                        {tplErrors.name}
                      </p>
                    )}
                  </div>
                  {selected.versions.length > 0 && (
                    <div className="space-y-1.5">
                      <Label htmlFor="tpl-version">版本</Label>
                      <Select value={version} disabled={pending} onValueChange={setVersion}>
                        <SelectTrigger id="tpl-version">
                          <SelectValue />
                        </SelectTrigger>
                        <SelectContent>
                          {selected.versions.map((item) => (
                            <SelectItem key={item} value={item}>
                              {item}
                            </SelectItem>
                          ))}
                        </SelectContent>
                      </Select>
                    </div>
                  )}
                  {selected.volumes.length > 0 && (
                    <div className="space-y-1.5">
                      <Label htmlFor="tpl-storage">存储容量（GiB）</Label>
                      <Input
                        id="tpl-storage"
                        type="number"
                        min={1}
                        max={100}
                        aria-invalid={Boolean(tplErrors.storage)}
                        value={storage}
                        disabled={pending}
                        onBlur={() => setTplErrors((prev) => ({ ...prev, storage: validateTplStorage(storage) }))}
                        onChange={(event) => {
                          const next = event.target.value;
                          setStorage(next);
                          if (tplErrors.storage) setTplErrors((prev) => ({ ...prev, storage: validateTplStorage(next) }));
                        }}
                      />
                      {tplErrors.storage ? (
                        <p role="alert" className="text-xs text-destructive">
                          {tplErrors.storage}
                        </p>
                      ) : (
                        <p className="text-xs text-muted-foreground">挂载于 {selected.volumes[0].mountPath}，范围 1～100 GiB。</p>
                      )}
                    </div>
                  )}
                </div>
                {editableVariables.length > 0 && (
                  <div className="space-y-3">
                    <p className="text-sm font-medium">可编辑变量</p>
                    {editableVariables.map((variable) => (
                      <div key={variable.name} className="space-y-1.5">
                        <Label htmlFor={`tpl-var-${variable.name}`}>{variable.label || variable.name}</Label>
                        <Input
                          id={`tpl-var-${variable.name}`}
                          value={overrides[variable.name] ?? ""}
                          disabled={pending}
                          onChange={(event) => setOverrides({ ...overrides, [variable.name]: event.target.value })}
                        />
                        {variable.description && <p className="text-xs text-muted-foreground">{variable.description}</p>}
                      </div>
                    ))}
                    <p className="text-xs text-muted-foreground">
                      密码、密钥等敏感变量由平台自动生成并以加密形式保存，不会在此显示，也无需手动填写。
                    </p>
                  </div>
                )}
                <div className="flex justify-end gap-2 border-t pt-4">
                  <Button
                    type="button"
                    variant="outline"
                    disabled={pending}
                    onClick={() => {
                      onOpenChange(false);
                      reset();
                    }}
                  >
                    取消
                  </Button>
                  <Button type="submit" disabled={pending}>
                    {pending ? "正在创建…" : "创建并部署模板"}
                  </Button>
                </div>
              </form>
            )}
          </TabsContent>
        </Tabs>
        {error && (
          <Notice tone="error" className="mt-3">
            {error}
          </Notice>
        )}
      </DialogContent>
    </Dialog>
  );
}

export function WorkspaceHome() {
  const { cursor, onPage } = useCursor();
  const query = useRPC(WorkspaceService.method.listWorkspaces, { limit: 24, cursor });
  const user = useUser();
  const canCreate = user.instanceAdmin === true;
  const [createOpen, setCreateOpen] = useState(false);
  const [search, setSearch] = useState("");
  const [viewMode, setViewMode] = useState<"grid" | "list">("grid");

  const workspaces = query.data?.workspaces ?? [];
  const filtered = useMemo(() => {
    const term = search.trim().toLocaleLowerCase();
    if (!term) return workspaces;
    return workspaces.filter((ws) =>
      `${ws.name} ${ws.slug} ${ws.description}`.toLocaleLowerCase().includes(term),
    );
  }, [workspaces, search]);

  return (
    <div className="page">
      <Heading
        title="你的工作空间"
        description="选择一个工作空间，开始管理你的应用与团队协作。"
        action={
          canCreate && (
            <CreateWorkspaceDialog
              open={createOpen}
              onOpenChange={setCreateOpen}
              trigger={
                workspaces.length > 0 ? (
                  <Button size="sm">
                    <Plus />
                    创建工作空间
                  </Button>
                ) : undefined
              }
            />
          )
        }
      />

      {workspaces.length > 0 && (
        <div className="mb-5 flex flex-wrap items-center justify-between gap-3">
          <div className="flex flex-wrap items-center gap-3">
            <div className="relative w-full sm:w-80">
              <Search className="pointer-events-none absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                placeholder="按名称或标识筛选工作空间…"
                aria-label="筛选工作空间"
                className={search ? "pl-9 pr-8" : "pl-9"}
              />
              {search && (
                <button
                  type="button"
                  aria-label="清空工作空间筛选"
                  onClick={() => setSearch("")}
                  className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                >
                  <X className="size-3.5" aria-hidden="true" />
                </button>
              )}
            </div>
            {search.trim() && query.data?.nextCursor && (
              <span className="text-xs text-muted-foreground">
                当前仅筛选已加载的 {workspaces.length} 个空间（还有更多页）
              </span>
            )}
          </div>
          <div className="inline-flex rounded-lg border bg-surface-subtle p-0.5">
            <button
              type="button"
              aria-label="卡片视图"
              aria-pressed={viewMode === "grid"}
              onClick={() => setViewMode("grid")}
              className={`inline-flex size-7 items-center justify-center rounded-md transition-colors ${
                viewMode === "grid" ? "bg-card text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <LayoutGrid className="size-3.5" />
            </button>
            <button
              type="button"
              aria-label="列表视图"
              aria-pressed={viewMode === "list"}
              onClick={() => setViewMode("list")}
              className={`inline-flex size-7 items-center justify-center rounded-md transition-colors ${
                viewMode === "list" ? "bg-card text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground"
              }`}
            >
              <List className="size-3.5" />
            </button>
          </div>
        </div>
      )}

      <QueryState query={query} fallback={<CardsSkeleton count={3} />}>
        {workspaces.length ? (
          filtered.length ? (
            viewMode === "grid" ? (
              <>
                <div className="grid gap-4 md:grid-cols-2 lg:grid-cols-3">
                  {filtered.map((workspace) => (
                    <Link
                      key={workspace.id}
                      to="/w/$workspaceSlug/apps"
                      params={{ workspaceSlug: workspace.slug }}
                      className="group flex min-w-0 flex-col rounded-lg border bg-card p-5 shadow-[0_1px_2px_rgba(0,0,0,0.025)] transition-all hover:border-border-strong hover:shadow-xs"
                    >
                      <div className="flex items-start justify-between gap-3">
                        <div className="flex min-w-0 items-center gap-3">
                          <span className="flex size-9 shrink-0 items-center justify-center rounded-lg border bg-surface-subtle text-sm font-semibold">
                            {entityInitial(workspace.name)}
                          </span>
                          <div className="min-w-0">
                            <h2 className="truncate text-base font-semibold tracking-tight group-hover:text-link">
                              {workspace.name}
                            </h2>
                            <p className="truncate font-mono text-xs text-muted-foreground">{workspace.slug}</p>
                          </div>
                        </div>
                        <ArrowRight className="mt-1 size-4 shrink-0 text-muted-foreground transition-transform group-hover:translate-x-0.5 group-hover:text-foreground" />
                      </div>
                      <p className="mt-3.5 line-clamp-2 min-h-10 text-sm text-muted-foreground">
                        {workspace.description || "在此空间组织应用、交付记录与成员权限。"}
                      </p>
                      <div className="mt-4 flex flex-wrap items-center justify-between gap-2 border-t pt-3.5 text-xs text-muted-foreground">
                        <div className="flex items-center gap-2">
                          <Badge variant="outline">{roleLabel(workspace.role)}</Badge>
                          <span className="tabular-nums">{workspace.activeApplicationCount ?? 0} 个应用</span>
                        </div>
                        <RelativeTime value={workspace.updatedAt} prefix="更新于 " clampFuture />
                      </div>
                    </Link>
                  ))}
                </div>
                <Pager cursor={cursor} nextCursor={query.data?.nextCursor} onPage={onPage} />
              </>
            ) : (
              <>
                <DataTable
                  label="工作空间列表"
                  rows={filtered}
                  columns={[
                    {
                      id: "name",
                      title: "工作空间",
                      cell: (workspace) => (
                        <Link
                          to="/w/$workspaceSlug/apps"
                          params={{ workspaceSlug: workspace.slug }}
                          className="group flex items-center gap-2.5"
                        >
                          <span className="flex size-8 shrink-0 items-center justify-center rounded-md border bg-surface-subtle text-xs font-semibold">
                            {entityInitial(workspace.name)}
                          </span>
                          <div className="min-w-0">
                            <p className="truncate font-medium group-hover:text-link">{workspace.name}</p>
                            <p className="truncate font-mono text-xs text-muted-foreground">{workspace.slug}</p>
                          </div>
                        </Link>
                      ),
                    },
                    {
                      id: "apps",
                      title: "活跃应用",
                      cell: (workspace) => (
                        <span className="tabular-nums text-xs text-muted-foreground">
                          {workspace.activeApplicationCount ?? 0} 个应用
                        </span>
                      ),
                    },
                    {
                      id: "role",
                      title: "角色",
                      cell: (workspace) => <Badge variant="outline">{roleLabel(workspace.role)}</Badge>,
                    },
                    {
                      id: "updated",
                      title: "更新时间",
                      cell: (workspace) => (
                        <RelativeTime value={workspace.updatedAt} clampFuture className="text-xs text-muted-foreground" />
                      ),
                    },
                  ]}
                />
                <Pager cursor={cursor} nextCursor={query.data?.nextCursor} onPage={onPage} />
              </>
            )
          ) : (
            <Empty title="没有匹配的工作空间" description="尝试更换关键词，或清空搜索条件查看全部空间。">
              <Button variant="outline" size="sm" onClick={() => setSearch("")}>
                清空筛选
              </Button>
            </Empty>
          )
        ) : (
          <Empty
            icon={<FolderKanban className="size-5" />}
            title="还没有可访问的工作空间"
            description={canCreate ? "创建你的第一个工作空间，开始组织和部署应用。" : "请联系全局管理员开通工作空间。"}
          >
            {canCreate && (
              <Button size="sm" onClick={() => setCreateOpen(true)}>
                <Plus />
                创建工作空间
              </Button>
            )}
          </Empty>
        )}
      </QueryState>
    </div>
  );
}

export function WorkspaceLayout() {
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const query = useRPC(WorkspaceService.method.getWorkspace, { slug: workspaceSlug });
  return (
    <QueryState query={query} empty={!query.data?.workspace}>
      <WorkspaceContext.Provider value={query.data?.workspace}>
        <Outlet />
      </WorkspaceContext.Provider>
    </QueryState>
  );
}

export function ApplicationsPage() {
  const workspace = useWorkspace();
  const { cursor, onPage } = useCursor();
  const isAdmin = can(workspace, "workspace:write");
  const canCreateApp = can(workspace, "application:create");
  const [scopeTab, setScopeTab] = useState<"active" | "archived">("active");
  const [viewMode, setViewMode] = useState<"grid" | "list">("grid");
  const [search, setSearch] = useState("");
  const [createOpen, setCreateOpen] = useState(false);
  const [modeFilter, setModeFilter] = useState<"all" | "source" | "image" | "template">("all");

  const query = useRPC(
    ApplicationService.method.listApplications,
    { workspaceId: workspace.id, limit: 24, cursor },
    { enabled: scopeTab === "active" },
  );

  const apps = query.data?.applications ?? [];
  const filtered = useMemo(() => {
    const term = search.trim().toLocaleLowerCase();
    return apps.filter((app) => {
      if (modeFilter !== "all" && (app.deployMode || "SOURCE").toLowerCase() !== modeFilter) return false;
      if (!term) return true;
      return `${app.name} ${app.description} ${app.summary?.defaultDomain ?? ""}`.toLocaleLowerCase().includes(term);
    });
  }, [apps, search, modeFilter]);

  return (
    <div className="page">
      <Heading
        title="应用"
        description={`${workspace.name}（${workspace.slug}）下的所有应用与交付入口。`}
        action={
          <>
            {isAdmin && (
              <Button variant="outline" size="sm" asChild>
                <Link to="/w/$workspaceSlug/manage/settings" params={{ workspaceSlug: workspace.slug }}>
                  <Settings2 />
                  空间管理
                </Link>
              </Button>
            )}
            {canCreateApp && (
              <CreateApplicationDialog
                open={createOpen}
                onOpenChange={setCreateOpen}
                workspace={workspace}
                trigger={
                  <Button size="sm">
                    <Plus />
                    创建应用
                  </Button>
                }
              />
            )}
          </>
        }
      />

      <div className="mb-5 flex flex-wrap items-center justify-between gap-3">
        <div className="flex flex-wrap items-center gap-3">
          {scopeTab === "active" && apps.length > 0 && (
            <div className="relative w-full sm:w-64">
              <Search className="pointer-events-none absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input
                value={search}
                onChange={(event) => setSearch(event.target.value)}
                placeholder="搜索应用名称、说明或域名…"
                aria-label="搜索应用"
                className={search ? "pl-9 pr-8" : "pl-9"}
              />
              {search && (
                <button
                  type="button"
                  aria-label="清空应用搜索"
                  onClick={() => setSearch("")}
                  className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                >
                  <X className="size-3.5" aria-hidden="true" />
                </button>
              )}
            </div>
          )}
          {scopeTab === "active" && apps.length > 0 && (
            <div className="inline-flex rounded-lg border bg-surface-subtle p-0.5 text-xs font-medium" role="group" aria-label="按创建方式筛选">
              {([
                { value: "all", label: "全部" },
                { value: "source", label: "源码" },
                { value: "image", label: "镜像" },
                { value: "template", label: "模板" },
              ] as const).map((item) => (
                <button
                  key={item.value}
                  type="button"
                  aria-pressed={modeFilter === item.value}
                  onClick={() => setModeFilter(item.value)}
                  className={`rounded-md px-3 py-1.5 transition-colors ${
                    modeFilter === item.value ? "bg-card text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground"
                  }`}
                >
                  {item.label}
                </button>
              ))}
            </div>
          )}
          {scopeTab === "active" && (search.trim() || modeFilter !== "all") && query.data?.nextCursor && (
            <span className="text-xs text-muted-foreground">
              当前仅筛选已加载的 {apps.length} 个应用（还有更多页）
            </span>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-2.5">
          {isAdmin && (
            <div className="inline-flex items-center gap-0.5 border-b border-border text-xs font-medium">
              <button
                type="button"
                onClick={() => setScopeTab("active")}
                className={`-mb-px border-b-2 px-2.5 py-1.5 transition-colors ${
                  scopeTab === "active"
                    ? "border-primary text-foreground"
                    : "border-transparent text-muted-foreground hover:text-foreground"
                }`}
              >
                活跃应用
              </button>
              <button
                type="button"
                onClick={() => setScopeTab("archived")}
                className={`-mb-px border-b-2 px-2.5 py-1.5 transition-colors ${
                  scopeTab === "archived"
                    ? "border-primary text-foreground"
                    : "border-transparent text-muted-foreground hover:text-foreground"
                }`}
              >
                已归档应用
              </button>
            </div>
          )}
          {scopeTab === "active" && apps.length > 0 && (
            <div className="inline-flex rounded-lg border bg-surface-subtle p-0.5">
              <button
                type="button"
                aria-label="卡片视图"
                aria-pressed={viewMode === "grid"}
                onClick={() => setViewMode("grid")}
                className={`inline-flex size-7 items-center justify-center rounded-md transition-colors ${
                  viewMode === "grid" ? "bg-card text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <LayoutGrid className="size-3.5" />
              </button>
              <button
                type="button"
                aria-label="列表视图"
                aria-pressed={viewMode === "list"}
                onClick={() => setViewMode("list")}
                className={`inline-flex size-7 items-center justify-center rounded-md transition-colors ${
                  viewMode === "list" ? "bg-card text-foreground shadow-xs" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <List className="size-3.5" />
              </button>
            </div>
          )}
        </div>
      </div>

      {scopeTab === "archived" && isAdmin ? (
        <ArchivedApplications workspaceId={workspace.id} />
      ) : (
        <QueryState query={query} fallback={<CardsSkeleton count={3} />}>
          {apps.length ? (
            filtered.length ? (
              viewMode === "grid" ? (
                <>
                  <div className="grid gap-4 md:grid-cols-2 xl:grid-cols-3">
                    {filtered.map((application) => (
                      <ApplicationCard key={application.id} workspaceSlug={workspace.slug} application={application} />
                    ))}
                  </div>
                  <Pager cursor={cursor} nextCursor={query.data?.nextCursor} onPage={onPage} />
                </>
              ) : (
                <>
                  <DataTable
                    label="应用列表"
                    rows={filtered}
                    columns={[
                      {
                        id: "name",
                        title: "应用",
                        cell: (application) => (
                          <Link
                            to="/w/$workspaceSlug/apps/$applicationSlug"
                            params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
                            className="group flex items-center gap-2.5"
                          >
                            <span className="flex size-8 shrink-0 items-center justify-center rounded-md border bg-surface-subtle text-xs font-semibold">
                              {entityInitial(application.name)}
                            </span>
                            <div className="min-w-0">
                              <p className="flex items-center gap-1.5 truncate font-medium group-hover:text-link">
                                <span className="truncate">{application.name}</span>
                                <Badge variant="secondary">{sourceBadgeLabel(application)}</Badge>
                              </p>
                              <p className="truncate text-xs text-muted-foreground">
                                {application.description || "未填写应用说明"}
                              </p>
                            </div>
                          </Link>
                        ),
                      },
                      {
                        id: "status",
                        title: "运行观察",
                        cell: (application) =>
                          application.summary?.observedState ? (
                            <StatusFromMeta meta={runtimeStateMeta(application.summary.observedState)} />
                          ) : (
                            <span className="text-xs text-muted-foreground">—</span>
                          ),
                      },
                      {
                        id: "domain",
                        title: "默认地址 / 形态",
                        cell: (application) => (
                          <div className="space-y-0.5 text-xs">
                            <p className="text-muted-foreground">
                              {runtimeTypeLabel(application.summary?.runtimeType)}
                            </p>
                            {application.summary?.runtimeType !== "TCP" &&
                            application.summary?.runtimeType !== "WORKER" && application.summary?.runtimeType !== "CRONJOB" &&
                            application.summary?.defaultDomain ? (
                              <code className="text-foreground">{application.summary.defaultDomain}</code>
                            ) : (
                              application.summary?.internalHost &&
                              (application.summary?.servicePort ?? 0) > 0 && (
                                <code className="text-foreground">
                                  {application.summary.internalHost}:{application.summary.servicePort}
                                </code>
                              )
                            )}
                          </div>
                        ),
                      },
                      {
                        id: "updated",
                        title: "更新时间",
                        cell: (application) => (
                          <RelativeTime value={application.updatedAt} clampFuture className="text-xs text-muted-foreground" />
                        ),
                      },
                    ]}
                  />
                  <Pager cursor={cursor} nextCursor={query.data?.nextCursor} onPage={onPage} />
                </>
              )
            ) : (
              <Empty title="没有匹配的应用" description="请尝试调整搜索词，或清空搜索条件查看全部应用。">
                <Button
                  variant="outline"
                  size="sm"
                  onClick={() => {
                    setSearch("");
                    setModeFilter("all");
                  }}
                >
                  清空筛选
                </Button>
              </Empty>
            )
          ) : (
            <Empty
              icon={<Box className="size-5" />}
              title="从你的第一个应用开始"
              description={
                canCreateApp
                  ? "创建只需一个名称。配置保存、源码构建与部署上线相互独立，不会自动执行。"
                  : "当前没有已授权的应用，请联系空间管理员授予应用访问权限。"
              }
            >
              {canCreateApp && (
                <Button size="sm" onClick={() => setCreateOpen(true)}>
                  <Plus />
                  创建应用
                </Button>
              )}
            </Empty>
          )}
        </QueryState>
      )}
    </div>
  );
}

// Subtle source badge: deploy mode at a glance, plus template id for template apps.
function sourceBadgeLabel(application: Application): string {
  if (application.deployMode === "IMAGE") return "镜像";
  if (application.deployMode === "TEMPLATE") return application.templateId ? `模板 · ${application.templateId}` : "模板";
  return "源码";
}

function ApplicationCard({ workspaceSlug, application }: { workspaceSlug: string; application: Application }) {
  const summary = application.summary;
  const hasPendingConfig =
    summary &&
    summary.servingConfigRevision > 0n &&
    summary.latestConfigRevision > summary.servingConfigRevision;
  const isHttpRuntime = summary?.runtimeType !== "TCP" && summary?.runtimeType !== "WORKER" && summary?.runtimeType !== "CRONJOB";

  return (
    <div className="group flex min-w-0 flex-col rounded-lg border bg-card p-5 shadow-[0_1px_2px_rgba(0,0,0,0.025)] transition-all hover:border-border-strong hover:shadow-xs">
      <Link
        to="/w/$workspaceSlug/apps/$applicationSlug"
        params={{ workspaceSlug, applicationSlug: application.name }}
        className="flex min-w-0 flex-1 flex-col"
      >
        <div className="flex items-start justify-between gap-3">
          <div className="flex min-w-0 items-center gap-3">
            <span className="flex size-9 shrink-0 items-center justify-center rounded-lg border bg-surface-subtle text-sm font-semibold">
              {entityInitial(application.name)}
            </span>
            <div className="min-w-0">
              <h2 className="truncate text-base font-semibold tracking-tight group-hover:text-link">
                {application.name}
              </h2>
              <div className="mt-0.5 flex items-center gap-1.5">
                <Badge variant="secondary">{sourceBadgeLabel(application)}</Badge>
                <p className="min-w-0 truncate text-xs text-muted-foreground">
                  {summary?.runtimeType ? runtimeTypeLabel(summary.runtimeType) : "应用"}
                  {summary?.latestConfigRevision ? ` · 配置 v${summary.latestConfigRevision}` : ""}
                </p>
              </div>
            </div>
          </div>
          {summary?.observedState && <StatusFromMeta meta={runtimeStateMeta(summary.observedState)} />}
        </div>

        {((isHttpRuntime && summary?.defaultDomain) ||
          (summary?.internalHost && (summary?.servicePort ?? 0) > 0)) && (
          <p className="mt-3 truncate font-mono text-xs text-muted-foreground">
            {isHttpRuntime && summary?.defaultDomain
              ? summary.defaultDomain
              : `${summary?.internalHost}:${summary?.servicePort}`}
          </p>
        )}

        <p className="mt-2.5 line-clamp-2 min-h-10 text-sm text-muted-foreground">
          {application.description || "尚未填写应用说明"}
        </p>
      </Link>

      <div className="mt-4 flex flex-wrap items-center justify-between gap-2 border-t pt-3.5 text-xs text-muted-foreground">
        <div className="flex items-center gap-2">
          <RelativeTime value={application.updatedAt} prefix="更新于 " clampFuture />
          {hasPendingConfig && <Badge variant="warning">有未部署更改</Badge>}
        </div>
        <div className="flex items-center gap-1">
          <Link
            to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
            params={{ workspaceSlug, applicationSlug: application.name }}
            className="rounded px-1.5 py-0.5 text-xs transition-colors hover:bg-accent hover:text-foreground"
          >
            配置
          </Link>
          <Link
            to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
            params={{ workspaceSlug, applicationSlug: application.name }}
            className="rounded px-1.5 py-0.5 text-xs transition-colors hover:bg-accent hover:text-foreground"
          >
            部署
          </Link>
          <Link
            to="/w/$workspaceSlug/apps/$applicationSlug"
            params={{ workspaceSlug, applicationSlug: application.name }}
            aria-label={`进入 ${application.name}`}
            className="inline-flex size-6 items-center justify-center rounded transition-colors hover:bg-accent hover:text-foreground"
          >
            <ArrowRight className="size-3.5" />
          </Link>
        </div>
      </div>
    </div>
  );
}

function ArchivedApplications({ workspaceId }: { workspaceId: string }) {
  const [cursor, setCursor] = useState("");
  const client = useQueryClient();
  const query = useRPC(
    ApplicationService.method.listApplications,
    { workspaceId, archivedOnly: true, limit: 24, cursor },
    { refetchInterval: 5000 },
  );
  const request = async (app: Application, volumes: boolean) => {
    const input = { workspaceId, applicationId: app.id, expectedRevision: app.revision };
    const result = volumes
      ? await platform.applications.deleteApplicationVolumes({ ...input, confirmation: app.name })
      : await platform.applications.deleteApplication(input);
    toast.success(
      result.state === "DELETED"
        ? `已删除「${app.name}」，可重新使用该名称`
        : `已受理「${app.name}」的清理请求`,
    );
    await invalidateMethods(client, ["ListApplications", "ListAuditEvents"]);
  };

  return (
    <QueryState query={query} fallback={<TableSkeleton rows={3} cols={3} />}>
      {query.data?.applications.length ? (
        <>
          <DataTable
            rows={query.data.applications}
            label="已归档应用"
            columns={[
              {
                id: "name",
                title: "应用",
                cell: (app) => <span className="break-all font-medium">{app.name}</span>,
              },
              {
                id: "updated",
                title: "归档时间",
                cell: (app) => <RelativeTime value={app.updatedAt} clampFuture className="text-xs text-muted-foreground" />,
              },
              {
                id: "delete",
                title: "清理状态与操作",
                cell: (app) => <ArchivedApplicationAction app={app} request={request} />,
              },
            ]}
          />
          <Pager cursor={cursor} nextCursor={query.data?.nextCursor} onPage={setCursor} />
        </>
      ) : (
        <Empty
          icon={<Box className="size-5" />}
          title="没有已归档应用"
          description="已停止且归档的应用会显示在此处，支持清理集群资源与持久卷后释放名称。"
        />
      )}
    </QueryState>
  );
}

const deletionErrors: Record<string, string> = {
  OWNERSHIP_CONFLICT: "集群资源的归属核验失败。",
  PERMISSION_DENIED: "worker 缺少所需的 Kubernetes 权限。",
  KUBERNETES_UNAVAILABLE: "worker 无法完成 Kubernetes 资源清理。",
};

function ArchivedApplicationAction({
  app,
  request,
}: {
  app: Application;
  request: (app: Application, volumes: boolean) => Promise<void>;
}) {
  if (app.deletionState === "PENDING") {
    return (
      <StatusBadge
        label={app.deletingVolumes ? "等待清理持久卷" : "等待清理集群资源"}
        tone="info"
        pulse
      />
    );
  }
  const retry = app.deletionState === "FAILED";
  const volumes = app.deletionState === "WAITING_VOLUMES" || (retry && app.deletingVolumes);
  if (!app.deletionReady && !volumes && !retry) {
    return <StatusBadge label="等待在途构建结束" tone="warning" />;
  }
  return (
    <div className="space-y-2">
      {retry && <p className="text-xs text-destructive">{deletionErrors[app.deletionError] ?? "清理失败。"}</p>}
      {app.deletionState === "WAITING_VOLUMES" && (
        <p className="text-xs text-muted-foreground">应用工作负载已清理，持久卷仍保留。</p>
      )}
      <ConfirmAction
        label={volumes ? "删除持久卷" : retry ? "重试清理" : "删除应用"}
        destructive
        title={`${volumes ? "删除持久卷" : "删除应用"}「${app.name}」`}
        confirmationText={volumes ? app.name : undefined}
        confirmationLabel="输入应用名称以确认删除持久卷"
        description={
          volumes
            ? "此操作删除应用保留的卷声明，底层数据按存储类的回收策略处理。完成后释放该应用名称。"
            : "删除应用资源。已有持久卷会保留并等待单独确认，审计和历史记录仍关联原应用。"
        }
        onConfirm={() => request(app, volumes)}
      />
    </div>
  );
}

// 应用详情壳层：一体化 44px 附着导航条 + 高信噪比 App Identity Hero Header，消灭双下划线 Tab 堆叠。
export function ApplicationLayout() {
  const workspace = useWorkspace();
  const { applicationSlug } = useParams({ strict: false }) as { applicationSlug: string };
  const location = useRouterState({ select: (state) => state.location });
  const navigate = useNavigate();
  const pathname = location.pathname;
  const query = useRPC(ApplicationService.method.getApplication, {
    workspaceId: workspace.id,
    applicationName: applicationSlug,
  });
  const application = query.data?.application;
  const envQuery = useRPC(
    ApplicationService.method.listApplicationEnvironments,
    { workspaceId: workspace.id, applicationId: application?.id ?? "" },
    { enabled: Boolean(application?.id) },
  );

  const [selectedByApp, setSelectedByApp] = useState<{ appId: string; slug: string }>({ appId: "", slug: "" });
  const urlEnvSlug = readEnvFromLocation(location.search, location.searchStr);

  useEffect(() => {
    if (!application?.id || !urlEnvSlug) return;
    setSelectedByApp({ appId: application.id, slug: urlEnvSlug });
  }, [application?.id, urlEnvSlug]);

  const environments = useMemo(
    () => (envQuery.data?.environments ?? []).filter((item) => item.status !== "DISABLED"),
    [envQuery.data],
  );
  const requestedSlug = (selectedByApp.appId === (application?.id ?? "") ? selectedByApp.slug : "") || urlEnvSlug;

  const activeEnvironment = useMemo(() => {
    if (!environments.length) return undefined;
    if (requestedSlug) {
      const matched = environments.find(
        (item) => item.environmentSlug === requestedSlug || item.environmentId === requestedSlug,
      );
      if (matched) return matched;
    }
    return environments.find((item) => item.isDefault) ?? environments[0];
  }, [environments, requestedSlug]);

  const setEnvironmentSlug = useCallback(
    (slug: string) => {
      if (!application?.id) return;
      setSelectedByApp({ appId: application.id, slug });
      // Deployment slots are scoped per environment: switching environments resets the active slot to "default".
      setSelectedDeploymentByApp({ appId: application.id, slug: "default" });
      void navigate({
        to: pathname as never,
        search: ((prev: Record<string, unknown>) => ({ ...prev, env: slug, deployment: undefined })) as never,
        replace: true,
      });
    },
    [application?.id, navigate, pathname],
  );

  const envContextValue = useMemo<ApplicationEnvironmentContextValue>(
    () => ({
      activeEnvironment,
      environments,
      activeEnvironmentId: activeEnvironment?.environmentId ?? "",
      activeEnvironmentSlug: activeEnvironment?.environmentSlug || requestedSlug || "",
      setEnvironmentSlug,
      loading: envQuery.isPending,
    }),
    [activeEnvironment, environments, requestedSlug, setEnvironmentSlug, envQuery.isPending],
  );

  // Deployment slot context: list slots of the active environment and resolve the requested `?deployment=` slug.
  const deployQuery = useRPC(
    ApplicationService.method.listApplicationDeployments,
    {
      workspaceId: workspace.id,
      applicationId: application?.id ?? "",
      environmentId: activeEnvironment?.environmentId ?? "",
    },
    { enabled: Boolean(application?.id && activeEnvironment?.environmentId) },
  );

  const [selectedDeploymentByApp, setSelectedDeploymentByApp] = useState<{ appId: string; slug: string }>({ appId: "", slug: "" });
  const urlDeploySlug = readDeploymentFromLocation(location.search, location.searchStr);

  useEffect(() => {
    if (!application?.id || !urlDeploySlug) return;
    setSelectedDeploymentByApp({ appId: application.id, slug: urlDeploySlug });
  }, [application?.id, urlDeploySlug]);

  const deployments = deployQuery.data?.deployments ?? [];
  const requestedDeploy =
    (selectedDeploymentByApp.appId === (application?.id ?? "") ? selectedDeploymentByApp.slug : "") || urlDeploySlug;

  const activeDeployment = useMemo(() => {
    if (!deployments.length) return undefined;
    if (requestedDeploy) {
      const matched = deployments.find((item) => item.slug === requestedDeploy);
      if (matched) return matched;
    }
    return deployments.find((item) => item.slug === "default") ?? deployments[0];
  }, [deployments, requestedDeploy]);

  const setDeploymentName = useCallback(
    (slug: string) => {
      if (!application?.id) return;
      setSelectedDeploymentByApp({ appId: application.id, slug });
      void navigate({
        to: pathname as never,
        search: ((prev: Record<string, unknown>) => ({
          ...prev,
          deployment: slug === "default" ? undefined : slug,
        })) as never,
        replace: true,
      });
    },
    [application?.id, navigate, pathname],
  );

  const deployContextValue = useMemo<ApplicationDeploymentContextValue>(
    () => ({
      activeDeployment,
      deployments,
      activeDeploymentName: activeDeployment?.slug || requestedDeploy || "default",
      setDeploymentName,
      loading: Boolean(activeEnvironment) && deployQuery.isPending,
    }),
    [activeDeployment, activeEnvironment, deployments, requestedDeploy, setDeploymentName, deployQuery.isPending],
  );

  const activeDeploymentName = deployContextValue.activeDeploymentName;
  const contextSearch = contextSearchParams(activeEnvironment, activeDeploymentName);
  const basePath = `/w/${workspace.slug}/apps/${application?.name ?? applicationSlug}`;
  const inSettings = pathname.startsWith(`${basePath}/settings`);
  const inBuilds = pathname.startsWith(`${basePath}/builds`);
  const inDeployments = pathname.startsWith(`${basePath}/deployments`);
  const inRuntimeConfig = pathname.startsWith(`${basePath}/deployments/runtime-config`);
  const inBackups = pathname.startsWith(`${basePath}/backups`);
  const isOverview = pathname === basePath || pathname === `${basePath}/`;

  return (
    <QueryState query={query} empty={!application}>
      {application && (
        <ApplicationContext.Provider value={application}>
          <ApplicationEnvironmentContext.Provider value={envContextValue}>
            <ApplicationDeploymentContext.Provider value={deployContextValue}>
            <div className="sticky top-13 z-20 border-b bg-card/95 backdrop-blur">
              <div className="console-container">
                <nav className="context-nav" aria-label="应用导航">
                  <Link
                    to="/w/$workspaceSlug/apps/$applicationSlug"
                    params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
                    search={contextSearch as never}
                    activeOptions={{ exact: true }}
                    aria-current={isOverview ? "page" : undefined}
                  >
                    <LayoutDashboard className="size-3.5" aria-hidden="true" />
                    概览
                  </Link>
                  {(can(application, "deployment:read") || can(application, "runtime:read") || can(application, "config:read")) && (
                    <Link
                      to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                      params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
                      search={contextSearch as never}
                      aria-current={inDeployments ? "page" : undefined}
                    >
                      <Activity className="size-3.5" aria-hidden="true" />
                      部署与运行
                    </Link>
                  )}
                  {/* Build navigation only exists for source-built apps; image and template apps have nothing to build. */}
                  {application.deployMode !== "IMAGE" && application.deployMode !== "TEMPLATE" && can(application, "build:read") && (
                    <Link
                      to="/w/$workspaceSlug/apps/$applicationSlug/builds"
                      params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
                      search={contextSearch as never}
                      aria-current={inBuilds ? "page" : undefined}
                    >
                      <Hammer className="size-3.5" aria-hidden="true" />
                      构建
                    </Link>
                  )}
                  {/* Backup navigation only exists for template apps with a backup-capable engine. */}
                  {application.deployMode === "TEMPLATE" &&
                    application.summary?.backupSupported === true &&
                    can(application, "runtime:read") && (
                    <Link
                      to="/w/$workspaceSlug/apps/$applicationSlug/backups"
                      params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
                      search={contextSearch as never}
                      aria-current={inBackups ? "page" : undefined}
                    >
                      <Database className="size-3.5" aria-hidden="true" />
                      备份与恢复
                    </Link>
                  )}
                  <Link
                    to="/w/$workspaceSlug/apps/$applicationSlug/settings/basic"
                    params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
                    search={contextSearch as never}
                    aria-current={inSettings ? "page" : undefined}
                  >
                    <Settings2 className="size-3.5" aria-hidden="true" />
                    设置
                  </Link>
                </nav>
              </div>
            </div>

            <div className="page">
              <AppIdentityHeader
                workspace={workspace}
                application={application}
                envLoaded={envQuery.isSuccess}
                showEnvBar={isOverview || inDeployments || inBackups}
                showConfirmConfigAction={!isOverview && !inRuntimeConfig}
              />
              <div className="mt-6">
                <Outlet key={application.id} />
              </div>
            </div>
            </ApplicationDeploymentContext.Provider>
          </ApplicationEnvironmentContext.Provider>
        </ApplicationContext.Provider>
      )}
    </QueryState>
  );
}

function AppIdentityHeader({
  workspace,
  application,
  envLoaded,
  showEnvBar: showEnvBarForPage,
  showConfirmConfigAction,
}: {
  workspace: Workspace;
  application: Application;
  envLoaded: boolean;
  showEnvBar: boolean;
  showConfirmConfigAction: boolean;
}) {
  const { activeEnvironment, environments, setEnvironmentSlug } = useApplicationEnvironment();
  const { activeDeployment, deployments, activeDeploymentName, setDeploymentName } = useApplicationDeployment();
  const [enableOpen, setEnableOpen] = useState(false);
  const [createOpen, setCreateOpen] = useState(false);
  const [editingDeployment, setEditingDeployment] = useState<ApplicationDeployment>();
  const [deletingDeployment, setDeletingDeployment] = useState<ApplicationDeployment>();
  const summary = application.summary;
  const isHttpRuntime = summary?.runtimeType !== "TCP" && summary?.runtimeType !== "WORKER" && summary?.runtimeType !== "CRONJOB";
  const isSourceApp = application.deployMode !== "IMAGE" && application.deployMode !== "TEMPLATE";
  // Deployment slot facts first; public HTTPS domains only apply to HTTP apps, never TCP or WORKER.
  const domain = isHttpRuntime
    ? activeDeployment?.defaultDomain || activeEnvironment?.defaultDomain || summary?.defaultDomain
    : "";
  const internalHost = activeDeployment?.internalHost || activeEnvironment?.internalHost || summary?.internalHost || "";
  const tcpEndpoint = internalHost && (summary?.servicePort ?? 0) > 0 ? `${internalHost}:${summary?.servicePort}` : "";
  const observedState = activeDeployment?.observedState || activeEnvironment?.observedState || summary?.observedState;
  const latestConfigRevision = activeDeployment
    ? activeDeployment.latestConfigRevision
    : activeEnvironment
      ? activeEnvironment.latestConfigRevision
      : (summary?.latestConfigRevision ?? 0n);
  const latestConfigConfirmed = activeDeployment
    ? activeDeployment.latestConfigConfirmed
    : activeEnvironment
      ? activeEnvironment.latestConfigConfirmed
      : (summary?.latestConfigConfirmed ?? false);
  const isRunning = observedState === "RUNNING";
  const canEnableEnv =
    can(application, "deployment:write") ||
    can(application, "application:write") ||
    can(application, "app:write") ||
    can(application, "deploy:write");
  const showEnvBar = showEnvBarForPage && (environments.length > 0 || deployments.length > 0 || (envLoaded && canEnableEnv));

  return (
    <div className="space-y-3 border-b pb-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex min-w-0 items-start gap-3">
          <span className="mt-0.5 flex size-9 shrink-0 items-center justify-center rounded-lg border bg-card text-sm font-semibold shadow-xs">
            {entityInitial(application.name)}
          </span>
          <div className="min-w-0 space-y-0.5">
            <div className="flex flex-wrap items-center gap-2">
              <h1 className="truncate text-xl font-semibold tracking-tight">{application.name}</h1>
              {observedState && <StatusFromMeta meta={runtimeStateMeta(observedState)} />}
              {summary?.runtimeType && <Badge variant="outline">{runtimeTypeLabel(summary.runtimeType)}</Badge>}
              <Badge variant="outline">{deployModeLabel(application.deployMode)}</Badge>
              {application.deployMode === "TEMPLATE" &&
                application.templateId !== "" &&
                application.templateId !== application.name && (
                  <Badge variant="secondary" className="font-mono">{application.templateId}</Badge>
                )}
            </div>
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted-foreground">
              {domain ? (
                <span className="inline-flex max-w-full items-center gap-1">
                  <CopyableValue value={`https://${domain}`} display={domain} label="默认访问地址" truncate={false} />
                  {isRunning && (
                    <a
                      href={`https://${domain}`}
                      target="_blank"
                      rel="noreferrer"
                      aria-label="在新窗口打开应用地址"
                      className="inline-flex size-6 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
                    >
                      <ExternalLink className="size-3.5" />
                    </a>
                  )}
                </span>
              ) : tcpEndpoint ? (
                <CopyableValue value={tcpEndpoint} display={tcpEndpoint} label="集群内网地址" truncate={false} />
              ) : (
                <span>{application.description || `归属工作空间「${workspace.name}」`}</span>
              )}
              {latestConfigRevision > 0n && (
                <span className="tabular-nums">
                  运行配置 v{latestConfigRevision.toString()}（{latestConfigConfirmed ? "已确认" : "未确认草稿"}）
                </span>
              )}
            </div>
          </div>
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-2">
          {domain && isRunning && (
            <Button variant="outline" size="sm" asChild>
              <a href={`https://${domain}`} target="_blank" rel="noreferrer">
                访问应用
                <ExternalLink className="size-3.5" />
              </a>
            </Button>
          )}
          {isSourceApp && can(application, "build:write") && (
            <Button variant="outline" size="sm" asChild>
              <Link
                to="/w/$workspaceSlug/apps/$applicationSlug/builds/new"
                params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
              >
                <Hammer className="size-3.5" />
                创建构建
              </Link>
            </Button>
          )}
          {showConfirmConfigAction &&
            application.deployMode !== "TEMPLATE" &&
            needsFirstConfig(activeDeployment) &&
            can(application, "config:write") && (
              <Button size="sm" asChild>
                <Link
                  to="/w/$workspaceSlug/apps/$applicationSlug/deployments/runtime-config"
                  params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
                  search={contextSearchParams(activeEnvironment, activeDeploymentName) as never}
                >
                  <Settings2 className="size-3.5" />
                  确认运行配置
                </Link>
              </Button>
            )}
          {can(application, "deployment:write") && (application.deployMode === "TEMPLATE" || !needsFirstConfig(activeDeployment)) && (
            <Button size="sm" asChild>
              <Link
                to="/w/$workspaceSlug/apps/$applicationSlug/deployments"
                params={{ workspaceSlug: workspace.slug, applicationSlug: application.name }}
                search={{ deploy: "1", ...contextSearchParams(activeEnvironment, activeDeploymentName) } as never}
              >
                <Rocket className="size-3.5" />
                部署新版本
              </Link>
            </Button>
          )}
        </div>
      </div>

      {showEnvBar && (
        <div
          className="flex flex-wrap items-center justify-between gap-2.5 rounded-lg border bg-surface-subtle/50 px-3.5 py-2.5"
          role="region"
          aria-label="部署环境与部署实例切换"
        >
          <div className="flex min-w-0 flex-wrap items-center gap-2">
            {environments.length === 0 && deployments.length === 0 ? (
              <span className="inline-flex shrink-0 items-center gap-1.5 text-xs text-muted-foreground">
                <Layers className="size-3.5" aria-hidden="true" />
                尚未配置部署环境
              </span>
            ) : (
              <>
                {/* The context already resolves single targets. Keep their identity visible without a one-item picker. */}
                {environments.length === 1 && (
                  <span className="inline-flex min-w-0 items-center gap-1.5 break-all text-xs text-muted-foreground">
                    <Layers className="size-3.5 shrink-0" aria-hidden="true" />
                    {environments[0].environmentName || environments[0].environmentSlug}
                  </span>
                )}
                {environments.length > 1 && (
                  <>
                    <span className="inline-flex shrink-0 items-center gap-1.5 text-xs font-medium text-muted-foreground">
                      <Layers className="size-3.5" aria-hidden="true" />
                      部署环境
                    </span>
                    <Select
                      value={activeEnvironment?.environmentSlug ?? environments[0]?.environmentSlug ?? ""}
                      onValueChange={setEnvironmentSlug}
                    >
                      <SelectTrigger aria-label="切换部署环境" className="h-8 w-auto min-w-[160px] max-w-full bg-card text-xs">
                        <SelectValue placeholder="选择部署环境" />
                      </SelectTrigger>
                      <SelectContent>
                        {environments.map((env) => (
                          <SelectItem key={env.environmentId} value={env.environmentSlug}>
                            {env.environmentName} ({env.environmentSlug}){env.isDefault ? " · 默认" : ""}
                          </SelectItem>
                        ))}
                      </SelectContent>
                    </Select>
                  </>
                )}
                {(() => {
                  if (deployments.length !== 1) return null;
                  const meta = [deployments[0].slug !== "default" && deployments[0].name, deployments[0].clusterName]
                    .filter(Boolean)
                    .join(" · ");
                  if (!meta) return null;
                  return (
                    <span className="inline-flex min-w-0 items-center gap-1.5 break-all text-xs text-muted-foreground">
                      {environments.length === 1 && <span aria-hidden="true">·</span>}
                      {meta}
                    </span>
                  );
                })()}
                {deployments.length > 1 && (
                  <>
                    <span className="inline-flex shrink-0 items-center gap-1.5 text-xs font-medium text-muted-foreground">
                      <Boxes className="size-3.5" aria-hidden="true" />
                      部署实例
                    </span>
                    <Select value={activeDeploymentName} onValueChange={setDeploymentName}>
                      <SelectTrigger aria-label="切换部署实例" className="h-8 w-auto min-w-[150px] max-w-full bg-card text-xs">
                        <SelectValue placeholder="选择部署实例" />
                      </SelectTrigger>
                      <SelectContent>
                        {deployments.map((deployment) => {
                          const stateMeta = runtimeStateMeta(deployment.observedState);
                          const replicaText =
                            deployment.observedState && deployment.observedState !== "NOT_DEPLOYED"
                              ? `${stateMeta.label} ${deployment.readyReplicas}/${deployment.desiredReplicas}`
                              : stateMeta.label;
                          return (
                            <SelectItem key={deployment.id} value={deployment.slug}>
                              {[
                                `${deployment.name} (${deployment.slug})`,
                                deployment.clusterName || "",
                                replicaText,
                              ]
                                .filter(Boolean)
                                .join(" · ")}
                            </SelectItem>
                          );
                        })}
                      </SelectContent>
                    </Select>
                  </>
                )}
              </>
            )}
          </div>
          {canEnableEnv && (
            <div className="flex shrink-0 flex-wrap items-center gap-2">
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button type="button" variant="outline" size="sm" className="h-8 gap-1.5 text-xs">
                    <MoreHorizontal className="size-3.5" aria-hidden="true" />
                    管理部署与环境
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  {activeDeployment && (
                    <>
                      <DropdownMenuItem onSelect={() => setEditingDeployment(activeDeployment)}>
                        <Pencil className="size-3.5" />
                        编辑当前部署
                      </DropdownMenuItem>
                      <DropdownMenuItem
                        disabled={activeDeployment.slug === "default"}
                        className={activeDeployment.slug === "default" ? undefined : "text-destructive focus:text-destructive"}
                        onSelect={() => {
                          if (activeDeployment.slug !== "default") setDeletingDeployment(activeDeployment);
                        }}
                      >
                        <Trash2 className="size-3.5" />
                        {activeDeployment.slug === "default" ? "删除当前部署（默认不可删）" : "删除当前部署"}
                      </DropdownMenuItem>
                      <DropdownMenuSeparator />
                    </>
                  )}
                  <DropdownMenuItem disabled={!activeEnvironment} onSelect={() => setCreateOpen(true)}>
                    <Plus className="size-3.5" />
                    新建部署
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => setEnableOpen(true)}>
                    <Layers className="size-3.5" />
                    启用环境
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
              <EnableEnvironmentDialog
                open={enableOpen}
                onOpenChange={setEnableOpen}
                workspace={workspace}
                application={application}
                enabledEnvironments={environments}
                onEnabled={setEnvironmentSlug}
              />
              <CreateDeploymentDialog
                open={createOpen}
                onOpenChange={setCreateOpen}
                workspace={workspace}
                application={application}
                onCreated={setDeploymentName}
              />
              {editingDeployment && (
                <EditDeploymentDialog
                  application={application}
                  deployment={editingDeployment}
                  onClose={() => setEditingDeployment(undefined)}
                />
              )}
              {deletingDeployment && (
                <DeleteDeploymentDialog
                  application={application}
                  deployment={deletingDeployment}
                  onClose={() => setDeletingDeployment(undefined)}
                />
              )}
            </div>
          )}
        </div>
      )}
    </div>
  );
}

// Edit an application deployment slot; environment, cluster, and slug stay immutable.
function EditDeploymentDialog({
  application,
  deployment,
  onClose,
}: {
  application: Application;
  deployment: ApplicationDeployment;
  onClose: () => void;
}) {
  const client = useQueryClient();
  const [name, setName] = useState(deployment.name);
  const [description, setDescription] = useState(deployment.description);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (submitting) return;
    const trimmed = name.trim();
    if (!trimmed || trimmed.length > 64) {
      setError("请填写 1～64 字符的显示名称。");
      return;
    }
    if (description.length > 2000) {
      setError("说明最多 2000 字符。");
      return;
    }
    setSubmitting(true);
    setError("");
    try {
      await platform.applications.updateApplicationDeployment({
        workspaceId: application.workspaceId,
        applicationId: application.id,
        environmentId: deployment.environmentId,
        deploymentName: deployment.slug,
        name: trimmed,
        description,
        expectedRevision: deployment.revision,
      });
      await invalidateMethods(client, ["ListApplicationDeployments"]);
      toast.success(`已更新部署实例「${trimmed}」`);
      onClose();
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !submitting && onClose()}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>编辑部署实例「{deployment.name}」</DialogTitle>
          <DialogDescription>仅显示名称与说明可修改；环境、绑定集群与部署标识创建后不可更改。</DialogDescription>
        </DialogHeader>
        <form className="space-y-4" noValidate onSubmit={(event) => void submit(event)}>
          <div className="space-y-1.5">
            <div className="flex items-center gap-1">
              <Label htmlFor="edit-deploy-name">显示名称</Label>
              <span aria-hidden="true" className="text-sm leading-none text-destructive">
                *
              </span>
            </div>
            <Input
              id="edit-deploy-name"
              aria-required="true"
              aria-invalid={Boolean(error && !name.trim())}
              value={name}
              disabled={submitting}
              onBlur={() => {
                if (!name.trim()) setError("请填写部署实例显示名称。");
                else if (name.trim().length > 100) setError("显示名称最多 100 字符，请精简后重试。");
                else setError("");
              }}
              onChange={(event) => {
                const next = event.target.value;
                setName(next);
                if (error && next.trim() && next.trim().length <= 100) setError("");
              }}
            />
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="edit-deploy-desc">说明</Label>
            <Textarea
              id="edit-deploy-desc"
              rows={3}
              value={description}
              disabled={submitting}
              className="min-h-[72px]"
              onChange={(event) => setDescription(event.target.value)}
            />
          </div>
          <dl className="space-y-1.5 rounded-lg border bg-surface-subtle/50 p-3 text-xs text-muted-foreground">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <dt>部署标识</dt>
              <dd className="font-mono text-foreground">{deployment.slug}</dd>
            </div>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <dt>所属环境</dt>
              <dd className="font-mono text-foreground">{deployment.environmentSlug}</dd>
            </div>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <dt>绑定集群</dt>
              <dd className="font-mono text-foreground">{deployment.clusterName || deployment.clusterId}</dd>
            </div>
          </dl>
          {error && <Notice tone="error">{error}</Notice>}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={submitting} onClick={onClose}>
              取消
            </Button>
            <Button type="submit" disabled={submitting}>
              {submitting ? (
                <>
                  <LoaderCircle className="animate-spin" />
                  正在保存…
                </>
              ) : (
                "保存更改"
              )}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

// Delete a non-default deployment slot after typed slug confirmation.
function DeleteDeploymentDialog({
  application,
  deployment,
  onClose,
}: {
  application: Application;
  deployment: ApplicationDeployment;
  onClose: () => void;
}) {
  const client = useQueryClient();
  const { activeDeploymentName, setDeploymentName } = useApplicationDeployment();
  const [confirmation, setConfirmation] = useState("");
  const [confirmationTouched, setConfirmationTouched] = useState(false);
  const [deleteVolumes, setDeleteVolumes] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");

  async function submit() {
    if (submitting || confirmation !== deployment.slug) return;
    setSubmitting(true);
    setError("");
    try {
      await platform.applications.deleteApplicationDeployment({
        workspaceId: application.workspaceId,
        applicationId: application.id,
        environmentId: deployment.environmentId,
        deploymentName: deployment.slug,
        deleteVolumes,
      });
      await invalidateMethods(client, ["ListApplicationDeployments", "GetApplicationConnection", "ListAuditEvents"]);
      toast.success(`已受理删除部署实例「${deployment.name}」，集群资源将异步清理`);
      if (activeDeploymentName === deployment.slug) setDeploymentName("default");
      onClose();
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open onOpenChange={(open) => !open && !submitting && onClose()}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>删除部署实例「{deployment.name}」</DialogTitle>
          <DialogDescription>
            删除该部署实例及其工作负载，独立访问地址与发布记录随之停用。实例须处于停止状态且无在途操作；此操作不可撤销。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <div className="space-y-1.5">
            <div className="flex items-center gap-1">
              <Label htmlFor="delete-deploy-confirm">输入部署标识 {deployment.slug} 以确认删除</Label>
              <span aria-hidden="true" className="text-sm leading-none text-destructive">
                *
              </span>
            </div>
            <Input
              id="delete-deploy-confirm"
              aria-required="true"
              aria-invalid={Boolean(confirmationTouched && confirmation !== deployment.slug)}
              value={confirmation}
              disabled={submitting}
              autoComplete="off"
              className="font-mono text-sm"
              onBlur={() => setConfirmationTouched(true)}
              onChange={(event) => setConfirmation(event.target.value)}
            />
            {confirmationTouched && confirmation !== deployment.slug && (
              <p role="alert" className="text-xs text-destructive">
                请输入完全一致的部署标识「{deployment.slug}」以确认删除。
              </p>
            )}
          </div>
          <label className="flex cursor-pointer items-center gap-2 text-sm" htmlFor="delete-deploy-volumes">
            <Checkbox
              id="delete-deploy-volumes"
              checked={deleteVolumes}
              disabled={submitting}
              onChange={(event) => setDeleteVolumes(event.target.checked)}
            />
            同时删除实例绑定的持久卷（数据不可恢复）
          </label>
          {error && <Notice tone="error">{error}</Notice>}
        </div>
        <DialogFooter>
          <Button type="button" variant="outline" disabled={submitting} onClick={onClose}>
            取消
          </Button>
          <Button
            type="button"
            variant="destructive"
            disabled={submitting || confirmation !== deployment.slug}
            onClick={() => void submit()}
          >
            {submitting ? (
              <>
                <LoaderCircle className="animate-spin" />
                正在删除…
              </>
            ) : (
              "确认删除"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function EnableEnvironmentDialog({
  open,
  onOpenChange,
  workspace,
  application,
  enabledEnvironments,
  onEnabled,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  workspace: Workspace;
  application: Application;
  enabledEnvironments: ApplicationEnvironment[];
  onEnabled: (slug: string) => void;
}) {
  const client = useQueryClient();
  const user = useUser();
  const listQuery = useRPC(InventoryService.method.listEnvironments, {}, { enabled: open });
  const [selectedEnvId, setSelectedEnvId] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");

  const allEnvironments = useMemo(() => listQuery.data?.environments ?? [], [listQuery.data]);
  const enabledIds = useMemo(
    () => new Set(enabledEnvironments.map((env) => env.environmentId)),
    [enabledEnvironments],
  );
  const candidates = useMemo(
    () => allEnvironments.filter((env) => !enabledIds.has(env.id)),
    [allEnvironments, enabledIds],
  );

  useEffect(() => {
    if (!open) {
      setSelectedEnvId("");
      setError("");
      return;
    }
    if (candidates.length > 0 && !candidates.some((env) => env.id === selectedEnvId)) {
      setSelectedEnvId(candidates[0].id);
    }
  }, [open, candidates, selectedEnvId]);

  const chosen = candidates.find((env) => env.id === selectedEnvId);

  async function confirmEnable() {
    if (!chosen || submitting) return;
    setSubmitting(true);
    setError("");
    try {
      const response = await platform.applications.enableApplicationEnvironment({
        workspaceId: workspace.id,
        applicationId: application.id,
        environmentId: chosen.id,
      });
      await invalidateMethods(client, ["ListApplicationEnvironments", "GetApplication"]);
      onEnabled(response.environment?.environmentSlug || chosen.slug);
      toast.success(`已为应用启用环境「${chosen.name}」`);
      onOpenChange(false);
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={(next) => !submitting && onOpenChange(next)}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>启用部署环境</DialogTitle>
          <DialogDescription>
            为「{application.name}」启用实例中尚未绑定的部署环境；启用后该环境将拥有独立的运行配置、发布记录与访问域名。
          </DialogDescription>
        </DialogHeader>
        <QueryState query={listQuery}>
          {allEnvironments.length === 0 ? (
            <div className="space-y-3">
              <Notice tone="warning">
                当前实例尚未配置任何集群或部署环境。请先在全局管理中接入集群并创建环境，再为应用启用。
              </Notice>
              {user.instanceAdmin && (
                <div className="flex flex-wrap gap-2">
                  <Button variant="outline" size="sm" asChild>
                    <Link to="/platform/clusters" onClick={() => onOpenChange(false)}>
                      前往集群管理
                    </Link>
                  </Button>
                  <Button variant="outline" size="sm" asChild>
                    <Link to="/platform/environments" onClick={() => onOpenChange(false)}>
                      前往环境管理
                    </Link>
                  </Button>
                </div>
              )}
            </div>
          ) : candidates.length === 0 ? (
            <Notice>所有实例环境均已为当前应用启用，无需重复绑定。</Notice>
          ) : (
            <div className="space-y-3">
              <div className="space-y-1.5">
                <Label htmlFor="enable-env-select">目标部署环境</Label>
                <Select value={selectedEnvId} disabled={submitting} onValueChange={setSelectedEnvId}>
                  <SelectTrigger id="enable-env-select" aria-label="选择要启用的环境">
                    <SelectValue placeholder="请选择环境" />
                  </SelectTrigger>
                  <SelectContent>
                    {candidates.map((env) => (
                      <SelectItem key={env.id} value={env.id}>
                        {env.name} ({env.slug})
                        {env.defaultClusterName ? ` · ${env.defaultClusterName}` : ""}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              </div>
              {chosen && (
                <dl className="space-y-1.5 rounded-lg border bg-surface-subtle/50 p-3 text-xs text-muted-foreground">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <dt>环境标识</dt>
                    <dd className="font-mono text-foreground">{chosen.slug}</dd>
                  </div>
                  {chosen.defaultClusterName && (
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <dt>默认集群</dt>
                      <dd className="font-mono text-foreground">{chosen.defaultClusterName}</dd>
                    </div>
                  )}
                  {chosen.baseDomain && (
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <dt>基础域名</dt>
                      <dd className="break-all font-mono text-foreground">{chosen.baseDomain}</dd>
                    </div>
                  )}
                </dl>
              )}
            </div>
          )}
        </QueryState>
        {error && <Notice tone="error">{error}</Notice>}
        <DialogFooter>
          <Button type="button" variant="outline" disabled={submitting} onClick={() => onOpenChange(false)}>
            取消
          </Button>
          <Button type="button" disabled={submitting || !chosen} onClick={() => void confirmEnable()}>
            {submitting ? (
              <>
                <LoaderCircle className="animate-spin" />
                正在启用…
              </>
            ) : (
              "确认启用"
            )}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );}

// Sentinel for the Radix "clone nothing" option; SelectItem values must be non-empty.
const CLONE_NONE_VALUE = "__none__";
// Mirrors the server-side deployment slug pattern: lowercase DNS label, 1..20 bytes.
const deploymentSlugPattern = /^[a-z](-?[a-z0-9])*$/;

/** Creates a new deployment slot in the active environment with an immutable (environment, cluster) binding. */
export function CreateDeploymentDialog({
  open,
  onOpenChange,
  workspace,
  application,
  onCreated,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  workspace: Workspace;
  application: Application;
  onCreated?: (slug: string) => void;
}) {
  const client = useQueryClient();
  const user = useUser();
  const { activeEnvironment, activeEnvironmentId } = useApplicationEnvironment();
  const { deployments } = useApplicationDeployment();
  const instanceEnvironments = useRPC(InventoryService.method.listEnvironments, {}, { enabled: open });
  const [slug, setSlug] = useState("");
  const [name, setName] = useState("");
  const [description, setDescription] = useState("");
  const [clusterId, setClusterId] = useState("");
  const [cloneFrom, setCloneFrom] = useState(CLONE_NONE_VALUE);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState("");
  const [deployFieldErrors, setDeployFieldErrors] = useState<{ slug?: string; name?: string }>({});
  const validateDeployField = (field: "slug" | "name", raw: string) => {
    if (field === "slug") {
      if (!raw.trim()) return "请填写部署标识（小写字母开头，最长 20 位，如 canary）。";
      if (!/^[a-z](?:-?[a-z0-9]){0,19}$/.test(raw.trim())) {
        return "部署标识需小写字母开头，仅含小写字母、数字与单个中划线，最长 20 位。";
      }
      return "";
    }
    if (!raw.trim()) return "请填写部署实例显示名称。";
    if (raw.trim().length > 100) return "显示名称最多 100 字符，请精简后重试。";
    return "";
  };

  const boundEnvironment = useMemo(
    () => (instanceEnvironments.data?.environments ?? []).find((env) => env.id === activeEnvironmentId),
    [instanceEnvironments.data, activeEnvironmentId],
  );
  const clusters = useMemo(() => boundEnvironment?.clusters ?? [], [boundEnvironment]);

  useEffect(() => {
    if (!open) {
      setSlug("");
      setName("");
      setDescription("");
      setCloneFrom(CLONE_NONE_VALUE);
      setError("");
      setDeployFieldErrors({});
    }
  }, [open]);

  // Default to the environment's default cluster once the bound cluster list loads; keep a stale pick honest.
  useEffect(() => {
    if (!open) return;
    if (clusters.length === 0) {
      setClusterId("");
      return;
    }
    if (clusters.some((cluster) => cluster.clusterId === clusterId)) return;
    const defaultId =
      boundEnvironment?.defaultClusterId && clusters.some((cluster) => cluster.clusterId === boundEnvironment.defaultClusterId)
        ? boundEnvironment.defaultClusterId
        : (clusters.find((cluster) => cluster.isDefault)?.clusterId ?? clusters[0].clusterId);
    setClusterId(defaultId);
  }, [open, clusters, boundEnvironment, clusterId]);

  async function submit(event: React.FormEvent) {
    event.preventDefault();
    if (submitting) return;
    const trimmedSlug = slug.trim();
    if (!trimmedSlug || trimmedSlug.length > 20 || !deploymentSlugPattern.test(trimmedSlug)) {
      setError("部署标识需以小写字母开头，仅含小写字母、数字与中划线，最长 20 位。");
      return;
    }
    if (deployments.some((deployment) => deployment.slug === trimmedSlug)) {
      setError("该部署标识已存在于当前环境，请更换。");
      return;
    }
    const trimmedName = name.trim();
    if (!trimmedName || trimmedName.length > 64) {
      setError("请填写 1～64 字符的显示名称。");
      return;
    }
    if (description.length > 2000) {
      setError("说明最多 2000 字符。");
      return;
    }
    if (clusters.length > 0 && !clusterId) {
      setError("请选择目标集群。");
      return;
    }
    setSubmitting(true);
    setError("");
    try {
      const response = await platform.applications.createApplicationDeployment({
        workspaceId: workspace.id,
        applicationId: application.id,
        environmentId: activeEnvironmentId,
        clusterId,
        slug: trimmedSlug,
        name: trimmedName,
        description,
        cloneFromDeployment: cloneFrom === CLONE_NONE_VALUE ? "" : cloneFrom,
      });
      await invalidateMethods(client, [
        "ListApplicationDeployments",
        "ListApplicationEnvironments",
        "GetApplication",
        "GetApplicationConnection",
      ]);
      toast.success(`已创建部署实例「${response.deployment?.name ?? trimmedName}」`);
      onOpenChange(false);
      onCreated?.(response.deployment?.slug || trimmedSlug);
    } catch (reason) {
      setError(errorMessage(reason));
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Dialog open={open} onOpenChange={(next) => !submitting && onOpenChange(next)}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>新建部署实例</DialogTitle>
          <DialogDescription>
            {activeEnvironment?.environmentName
              ? `在「${activeEnvironment.environmentName}」中创建一个独立部署实例：独立的副本、发布记录与访问地址，与已有部署实例互不影响。`
              : "创建一个独立部署实例：拥有独立的副本、发布记录与访问地址，与已有部署实例互不影响。"}
          </DialogDescription>
        </DialogHeader>
        {!activeEnvironmentId && (
          <div className="space-y-3">
            <Notice tone="warning">
              当前应用尚未绑定可用的部署环境或集群。请先为应用启用环境；若实例尚无环境，请联系全局管理员先接入集群并创建环境。
            </Notice>
            {user.instanceAdmin && (
              <div className="flex flex-wrap gap-2">
                <Button variant="outline" size="sm" asChild>
                  <Link to="/platform/clusters" onClick={() => onOpenChange(false)}>
                    前往集群管理
                  </Link>
                </Button>
                <Button variant="outline" size="sm" asChild>
                  <Link to="/platform/environments" onClick={() => onOpenChange(false)}>
                    前往环境管理
                  </Link>
                </Button>
              </div>
            )}
          </div>
        )}
        <form className="space-y-4" noValidate onSubmit={(event) => void submit(event)}>
          <div className="space-y-1.5">
            <div className="flex items-center gap-1">
              <Label htmlFor="create-deploy-slug">部署标识（slug）</Label>
              <span aria-hidden="true" className="text-sm leading-none text-destructive">
                *
              </span>
            </div>
            <Input
              id="create-deploy-slug"
              aria-required="true"
              aria-invalid={Boolean(deployFieldErrors.slug)}
              value={slug}
              placeholder="例如 worker、canary、us-west"
              disabled={submitting}
              className="font-mono text-sm"
              onBlur={() => setDeployFieldErrors((prev) => ({ ...prev, slug: validateDeployField("slug", slug) }))}
              onChange={(event) => {
                const next = event.target.value;
                setSlug(next);
                if (deployFieldErrors.slug) setDeployFieldErrors((prev) => ({ ...prev, slug: validateDeployField("slug", next) }));
              }}
            />
            {deployFieldErrors.slug ? (
              <p role="alert" className="text-xs text-destructive">
                {deployFieldErrors.slug}
              </p>
            ) : (
              <p className="text-xs text-muted-foreground">小写字母开头，最长 20 位。创建后不可修改。</p>
            )}
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center gap-1">
              <Label htmlFor="create-deploy-name">显示名称</Label>
              <span aria-hidden="true" className="text-sm leading-none text-destructive">
                *
              </span>
            </div>
            <Input
              id="create-deploy-name"
              aria-required="true"
              aria-invalid={Boolean(deployFieldErrors.name)}
              value={name}
              placeholder="例如 后台队列 Worker"
              disabled={submitting}
              onBlur={() => setDeployFieldErrors((prev) => ({ ...prev, name: validateDeployField("name", name) }))}
              onChange={(event) => {
                const next = event.target.value;
                setName(next);
                if (deployFieldErrors.name) setDeployFieldErrors((prev) => ({ ...prev, name: validateDeployField("name", next) }));
              }}
            />
            {deployFieldErrors.name && (
              <p role="alert" className="text-xs text-destructive">
                {deployFieldErrors.name}
              </p>
            )}
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="create-deploy-desc">说明</Label>
            <Textarea
              id="create-deploy-desc"
              rows={3}
              value={description}
              disabled={submitting}
              placeholder="选填；这个部署实例承担什么职责"
              className="min-h-[72px]"
              onChange={(event) => setDescription(event.target.value)}
            />
          </div>
          {clusters.length === 1 ? (
            <p className="break-all text-sm text-muted-foreground">
              将部署到 {clusters[0].clusterName || clusters[0].clusterId}，创建后不可更改。
            </p>
          ) : (
            <div className="space-y-1.5">
              <div className="flex items-center gap-1">
                <Label htmlFor="create-deploy-cluster">目标集群</Label>
                <span aria-hidden="true" className="text-sm leading-none text-destructive">
                  *
                </span>
              </div>
              {clusters.length > 0 ? (
                <Select value={clusterId} disabled={submitting} onValueChange={setClusterId}>
                  <SelectTrigger id="create-deploy-cluster" aria-label="目标集群">
                    <SelectValue placeholder="选择目标集群" />
                  </SelectTrigger>
                  <SelectContent>
                    {clusters.map((cluster) => (
                      <SelectItem key={cluster.clusterId} value={cluster.clusterId}>
                        {cluster.clusterName || cluster.clusterId}
                        {cluster.isDefault ? " · 默认" : ""}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
              ) : (
                <Input
                  id="create-deploy-cluster"
                  aria-label="目标集群"
                  readOnly
                  value={activeEnvironment?.clusterName ?? ""}
                  placeholder="跟随环境默认集群"
                  className="font-mono text-sm"
                />
              )}
              <p className="text-xs text-muted-foreground">绑定后不可更改，将在该集群创建独立 Kubernetes Deployment。</p>
            </div>
          )}
          <div className="space-y-1.5">
            <Label htmlFor="create-deploy-clone">复制运行配置（可选）</Label>
            <Select value={cloneFrom} disabled={submitting} onValueChange={setCloneFrom}>
              <SelectTrigger id="create-deploy-clone" aria-label="复制运行配置">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value={CLONE_NONE_VALUE}>不复制（使用空白草稿）</SelectItem>
                {deployments.map((deployment) => (
                  <SelectItem key={deployment.slug} value={deployment.slug}>
                    {deployment.name} ({deployment.slug})
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
            <p className="text-xs text-muted-foreground">复制后作为未确认草稿保存，自定义域名不复制以避免冲突。</p>
          </div>
          {error && <Notice tone="error">{error}</Notice>}
          <div className="flex justify-end gap-2 pt-2">
            <Button type="button" variant="outline" disabled={submitting} onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={submitting || !activeEnvironmentId}>
              {submitting ? (
                <>
                  <LoaderCircle className="animate-spin" />
                  正在创建…
                </>
              ) : (
                "创建部署"
              )}
            </Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function ApplicationSettingsShell({
  active,
  children,
}: {
  active: "basic" | "access";
  children: ReactNode;
}) {
  const workspace = useWorkspace();
  const app = useApplication();
  const params = { workspaceSlug: workspace.slug, applicationSlug: app.name };
  const items = [
    {
      to: "/w/$workspaceSlug/apps/$applicationSlug/settings/basic",
      params,
      label: "基本信息",
      icon: SlidersHorizontal,
      active: active === "basic",
    },
    ...(can(app, "member:write")
      ? [
          {
            to: "/w/$workspaceSlug/apps/$applicationSlug/settings/access",
            params,
            label: "成员与权限",
            icon: Users,
            active: active === "access",
          },
        ]
      : []),
  ];

  return (
    <div className="grid items-start gap-6 lg:grid-cols-[200px_minmax(0,1fr)] lg:gap-8">
      <nav aria-label="应用设置导航" className="lg:sticky lg:top-28">
        <div className="flex w-full flex-wrap gap-1 rounded-lg border bg-surface-subtle p-1 lg:flex-col lg:gap-1 lg:rounded-none lg:border-0 lg:bg-transparent lg:p-0">
          {items.map((item) => {
            const Icon = item.icon;
            return (
              <Link
                key={item.to}
                to={item.to as never}
                params={item.params as never}
                aria-current={item.active ? "page" : undefined}
                className={`inline-flex items-center gap-2 rounded-md px-3 py-1.5 text-xs font-medium transition-colors lg:flex lg:gap-2.5 lg:px-2.5 lg:py-2 lg:text-sm ${
                  item.active
                    ? "bg-card text-foreground shadow-xs lg:bg-accent lg:shadow-none"
                    : "text-muted-foreground hover:text-foreground lg:hover:bg-accent/60"
                }`}
              >
                <Icon className="hidden size-4 shrink-0 text-muted-foreground lg:block" aria-hidden="true" />
                <span>{item.label}</span>
              </Link>
            );
          })}
        </div>
      </nav>
      <div className="min-w-0">{children}</div>
    </div>
  );
}

export function ApplicationBasic() {
  const app = useApplication();
  const client = useQueryClient();
  const workspace = useWorkspace();
  const navigate = useNavigate();
  return (
    <ApplicationSettingsShell active="basic">
      <div className="stack max-w-3xl">
        <section className="section space-y-5">
          <div>
            <h2 className="section-title">基本信息</h2>
            <p className="mt-1 text-sm text-muted-foreground">
              此处只更新应用名称说明等资料，不会修改运行配置或触发部署。
            </p>
          </div>
          <DataForm
            key={app.revision.toString()}
            disabled={!can(app, "config:write")}
            toastSuccess="应用资料已保存"
            fields={[
              {
                name: "name",
                label: "应用名称",
                value: app.name,
                readOnly: true,
                hint: "应用名创建后不可修改；用于访问地址与 URL。",
              },
              {
                name: "description",
                label: "应用说明",
                value: app.description,
                type: "textarea",
                schema: z.string().max(2000, "说明最多 2000 字符"),
              },
            ]}
            successMessage="应用资料已保存。"
            onSubmit={async (value) => {
              await platform.applications.updateApplication({
                workspaceId: app.workspaceId,
                applicationId: app.id,
                name: value.name,
                description: value.description,
                expectedRevision: app.revision,
              });
              await invalidateMethods(client, ["GetApplication", "ListApplications", "ListWorkspaceMembers"]);
            }}
          />
          {!can(app, "config:write") && (
            <p className="text-sm text-muted-foreground">你有查看权限，但不能修改应用资料。</p>
          )}
        </section>

        {can(workspace, "workspace:write") && (
          <DangerSection
            title="归档应用"
            description="应用必须先停止运行，并等待在途部署结束。归档后应用从日常列表移除，保留名称、历史记录和持久卷。"
          >
            <ConfirmAction
              label="归档应用"
              destructive
              successToast={`已归档应用「${app.name}」`}
              description={`确认归档「${app.name}」？归档后应用将从活跃列表移除，并停止接受新操作。`}
              onConfirm={async () => {
                await platform.applications.archiveApplication({
                  workspaceId: workspace.id,
                  applicationId: app.id,
                  expectedRevision: app.revision,
                });
                await navigate({ to: "/w/$workspaceSlug/apps", params: { workspaceSlug: workspace.slug } });
                await invalidateMethods(client, [
                  "GetApplication",
                  "ListApplications",
                  "ListWorkspaceMembers",
                  "ListAuditEvents",
                ]);
              }}
            />
          </DangerSection>
        )}
      </div>
    </ApplicationSettingsShell>
  );
}

const applicationRoleOptions = [
  { value: "viewer", label: "查看者（只读构建、产物、日志与监控）" },
  { value: "developer", label: "开发者（源码、构建、发布、回滚与重启）" },
  { value: "maintainer", label: "应用管理员（含运行/构建配置、构建密钥与启停）" },
];

export function ApplicationAccess() {
  const app = useApplication();
  const workspace = useWorkspace();
  const { cursor, onPage } = useCursor();
  const client = useQueryClient();
  const allowed = can(app, "member:write");
  const [grantOpen, setGrantOpen] = useState(false);
  const [editingMember, setEditingMember] = useState<{ userId: string; username: string; role: string }>();
  const members = useRPC(
    ApplicationService.method.listApplicationMembers,
    { workspaceId: workspace.id, applicationId: app.id, limit: 24, cursor },
    { enabled: allowed },
  );
  const candidates = useRPC(
    WorkspaceService.method.listWorkspaceMembers,
    { workspaceId: workspace.id, limit: 100, cursor: "" },
    { enabled: allowed && grantOpen },
  );
  const refresh = () =>
    invalidateMethods(client, [
      "ListApplicationMembers",
      "ListWorkspaceMembers",
      "GetApplication",
      "GetWorkspace",
      "ListApplications",
      "ListWorkspaces",
    ]);

  if (!allowed) {
    return (
      <ApplicationSettingsShell active="access">
        <Notice>当前账户没有管理此应用成员的权限。</Notice>
      </ApplicationSettingsShell>
    );
  }

  const selectableMembers = (candidates.data?.members ?? []).filter((m) => m.role !== "admin");

  return (
    <ApplicationSettingsShell active="access">
      <div className="stack">
        <div className="flex flex-wrap items-start justify-between gap-4">
          <div>
            <h2 className="text-lg font-semibold">成员与权限</h2>
            <p className="mt-1 text-sm text-muted-foreground">
              授权仅作用于此应用；空间管理员与全局管理员自动继承业务权限，不能在此移除。
            </p>
          </div>
          <Dialog open={grantOpen} onOpenChange={setGrantOpen}>
            <DialogTrigger asChild>
              <Button size="sm">
                <UserPlus />
                授予成员权限
              </Button>
            </DialogTrigger>
            <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
              <DialogHeader>
                <DialogTitle>授予 / 更新应用权限</DialogTitle>
                <DialogDescription>为本空间的普通成员分配「{app.name}」的访问角色。</DialogDescription>
              </DialogHeader>
              <QueryState query={candidates}>
                {selectableMembers.length === 0 ? (
                  <div className="space-y-3">
                    <Notice>
                      本空间目前没有可单独授权的普通成员（空间管理员已自动继承所有应用权限）。请先在空间管理中添加成员。
                    </Notice>
                    {can(workspace, "workspace:write") && (
                      <Button variant="outline" size="sm" asChild>
                        <Link
                          to="/w/$workspaceSlug/manage/members"
                          params={{ workspaceSlug: workspace.slug }}
                          onClick={() => setGrantOpen(false)}
                        >
                          前往空间成员管理
                        </Link>
                      </Button>
                    )}
                  </div>
                ) : (
                  <DataForm
                    submitLabel="保存应用授权"
                    toastSuccess="应用授权已保存"
                    fields={[
                      {
                        name: "userId",
                        label: "空间成员",
                        required: true,
                        options: [
                          { value: "", label: "选择成员" },
                          ...selectableMembers.map((m) => ({ value: m.userId, label: m.username })),
                        ],
                        schema: required,
                      },
                      {
                        name: "role",
                        label: "应用角色",
                        value: "viewer",
                        required: true,
                        options: applicationRoleOptions,
                        schema: required,
                      },
                    ]}
                    onSubmit={async (value) => {
                      await platform.applications.setApplicationMember({
                        workspaceId: workspace.id,
                        applicationId: app.id,
                        userId: value.userId,
                        role: value.role,
                      });
                      setGrantOpen(false);
                      await refresh();
                    }}
                  />
                )}
              </QueryState>
            </DialogContent>
          </Dialog>
        </div>

        <Dialog open={!!editingMember} onOpenChange={(open) => !open && setEditingMember(undefined)}>
          <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
            <DialogHeader>
              <DialogTitle>调整「{editingMember?.username}」的应用角色</DialogTitle>
              <DialogDescription>更新该成员在「{app.name}」中的访问角色，变更立即生效。</DialogDescription>
            </DialogHeader>
            {editingMember && (
              <DataForm
                key={`${editingMember.userId}:${editingMember.role}`}
                submitLabel="保存角色更改"
                toastSuccess={`已更新 ${editingMember.username} 的应用角色`}
                fields={[
                  {
                    name: "role",
                    label: "应用角色",
                    value: editingMember.role,
                    required: true,
                    options: applicationRoleOptions,
                    schema: required,
                  },
                ]}
                onSubmit={async (value) => {
                  await platform.applications.setApplicationMember({
                    workspaceId: workspace.id,
                    applicationId: app.id,
                    userId: editingMember.userId,
                    role: value.role,
                  });
                  setEditingMember(undefined);
                  await refresh();
                }}
              />
            )}
          </DialogContent>
        </Dialog>

        <QueryState query={members} fallback={<TableSkeleton rows={3} cols={3} />}>
          {members.data?.members.length ? (
            <>
              <DataTable
                label="应用成员权限"
                rows={members.data.members}
                columns={[
                  {
                    id: "user",
                    title: "成员",
                    cell: (member) => (
                      <div className="flex items-center gap-2.5">
                        <span className="flex size-7 shrink-0 items-center justify-center rounded-full border bg-surface-subtle text-xs font-semibold">
                          {entityInitial(member.username)}
                        </span>
                        <div>
                          <p className="font-medium">{member.username}</p>
                          <div className="mt-0.5">
                            <StatusFromMeta meta={activeStatusMeta(member.userStatus)} />
                          </div>
                        </div>
                      </div>
                    ),
                  },
                  {
                    id: "role",
                    title: "应用角色",
                    cell: (member) => (
                      <div className="flex flex-wrap items-center gap-1.5">
                        <Badge variant="outline">{roleLabel(member.role)}</Badge>
                        {member.inherited && <Badge variant="secondary">继承</Badge>}
                      </div>
                    ),
                  },
                  {
                    id: "action",
                    title: "操作",
                    cell: (member) =>
                      member.inherited ? (
                        can(workspace, "workspace:write") ? (
                          <Link
                            to="/w/$workspaceSlug/manage/members"
                            params={{ workspaceSlug: workspace.slug }}
                            className="text-link text-xs"
                          >
                            前往空间成员管理
                          </Link>
                        ) : (
                          <span className="text-xs text-muted-foreground">在所属管理域维护</span>
                        )
                      ) : (
                        <div className="flex flex-wrap gap-2">
                          <Button
                            variant="outline"
                            size="sm"
                            onClick={() =>
                              setEditingMember({ userId: member.userId, username: member.username, role: member.role })
                            }
                          >
                            <Pencil className="size-3.5" aria-hidden="true" />
                            编辑角色
                          </Button>
                          <ConfirmAction
                            label="移除授权"
                            destructive
                            successToast={`已移除 ${member.username} 的应用访问权`}
                            description={`移除 ${member.username} 对此应用的访问，不会将其移出工作空间。`}
                            onConfirm={async () => {
                              await platform.applications.removeApplicationMember({
                                workspaceId: workspace.id,
                                applicationId: app.id,
                                userId: member.userId,
                              });
                              await refresh();
                            }}
                          />
                        </div>
                      ),
                  },
                ]}
              />
              <Pager cursor={cursor} nextCursor={members.data.nextCursor} onPage={onPage} />
            </>
          ) : (
            <Empty
              icon={<Users className="size-5" />}
              title="没有显式应用成员"
              description="空间及全局管理员自动继承业务访问权限；点击上方按钮可为普通成员单独授权。"
            >
              <Button size="sm" onClick={() => setGrantOpen(true)}>
                <UserPlus />
                授予成员权限
              </Button>
            </Empty>
          )}
        </QueryState>
      </div>
    </ApplicationSettingsShell>
  );
}

export function WorkspaceManagement({ tab }: { tab: "settings" | "members" | "variables" | "audit" }) {
  const workspace = useWorkspace();
  const allowed = can(workspace, "workspace:write");
  if (!allowed) {
    return (
      <div className="page">
        <Notice>当前账户没有管理此工作空间的权限。</Notice>
      </div>
    );
  }
  const params = { workspaceSlug: workspace.slug };
  return (
    <SidebarLayout
      navLabel="工作空间管理导航"
      header={
        <Heading
          title="工作空间管理"
          description={`${workspace.name} · 管理本空间资料、成员身份与应用授权概览。`}
          action={
            <Button variant="outline" size="sm" asChild>
              <Link to="/w/$workspaceSlug/apps" params={params}>
                返回应用列表
              </Link>
            </Button>
          }
        />
      }
      groups={[
        {
          items: [
            { to: "/w/$workspaceSlug/manage/settings", params, label: "空间设置", icon: Settings2, active: tab === "settings" },
            { to: "/w/$workspaceSlug/manage/members", params, label: "成员与授权", icon: Users, active: tab === "members" },
            { to: "/w/$workspaceSlug/manage/variables", params, label: "共享变量", icon: Settings2, active: tab === "variables" },
            { to: "/w/$workspaceSlug/manage/audit", params, label: "空间审计", icon: FileClock, active: tab === "audit" },
          ],
        },
      ]}
    >
      {tab === "settings" ? (
        <WorkspaceSettings />
      ) : tab === "members" ? (
        <WorkspaceMembers />
      ) : tab === "variables" ? (
        <SharedVariablesPage scopeType="WORKSPACE" workspaceId={workspace.id} workspaceSlug={workspace.slug} />
      ) : (
        <WorkspaceAudit workspaceId={workspace.id} />
      )}
    </SidebarLayout>
  );
}

function WorkspaceAudit({ workspaceId }: { workspaceId: string }) {
  const pagination = useCursor();
  return <AuditEvents workspaceId={workspaceId} {...pagination} />;
}

function WorkspaceSettings() {
  const workspace = useWorkspace();
  const client = useQueryClient();
  const navigate = useNavigate();
  return (
    <div className="stack max-w-3xl">
      <section className="section space-y-5">
        <div>
          <h2 className="section-title">空间资料</h2>
          <p className="mt-1 text-sm text-muted-foreground">修改空间显示名称与说明；空间标识创建后不可变更。</p>
        </div>
        <DataForm
          key={workspace.revision.toString()}
          warnOnDirty
          toastSuccess="工作空间资料已保存"
          fields={[
            { name: "name", label: "空间名称", value: workspace.name, required: true, schema: required.max(100, "名称最多 100 字符") },
            { name: "slug", label: "空间标识", value: workspace.slug, readOnly: true, hint: "空间标识创建后不可修改；用于访问地址与命令行。" },
            { name: "description", label: "空间说明", value: workspace.description, type: "textarea", schema: z.string().max(2000, "说明最多 2000 字符") },
          ]}
          successMessage="工作空间资料已保存。"
          onSubmit={async (value) => {
            await platform.workspaces.updateWorkspace({
              workspaceId: workspace.id,
              name: value.name,
              slug: value.slug,
              description: value.description,
              expectedRevision: workspace.revision,
            });
            await invalidateMethods(client, ["GetWorkspace", "ListWorkspaces"]);
          }}
        />
      </section>

      <DangerSection
        title="归档工作空间"
        description="归档前须先归档本空间的全部应用，并完成已受理的应用清理。归档后保留原空间名称与审计记录。"
      >
        {(workspace.activeApplicationCount ?? 0) > 0 && (
          <Notice tone="warning" className="mb-3">
            当前仍有 {workspace.activeApplicationCount} 个活跃应用，请先归档全部应用后再归档工作空间。
          </Notice>
        )}
        <ConfirmAction
          label="归档工作空间"
          destructive
          successToast={`已归档工作空间「${workspace.name}」`}
          description={`确认归档「${workspace.name}」？归档后成员将无法进入此工作空间。`}
          onConfirm={async () => {
            await platform.workspaces.archiveWorkspace({
              workspaceId: workspace.id,
              expectedRevision: workspace.revision,
            });
            await navigate({ to: "/" });
            await invalidateMethods(client, ["GetWorkspace", "ListWorkspaces", "ListAuditEvents"]);
          }}
        />
      </DangerSection>
    </div>
  );
}

function WorkspaceMembers() {
  const workspace = useWorkspace();
  const currentUser = useUser();
  const { cursor, onPage } = useCursor();
  const client = useQueryClient();
  const [memberSearch, setMemberSearch] = useState("");
  const query = useRPC(WorkspaceService.method.listWorkspaceMembers, { workspaceId: workspace.id, limit: 24, cursor });
  const refresh = () =>
    invalidateMethods(client, [
      "ListApplicationMembers",
      "ListWorkspaceMembers",
      "GetApplication",
      "GetWorkspace",
      "ListApplications",
      "ListWorkspaces",
    ]);

  const members = query.data?.members ?? [];
  const term = memberSearch.trim().toLocaleLowerCase();
  const filteredMembers = term
    ? members.filter((m) => m.username.toLocaleLowerCase().includes(term))
    : members;
  const adminCount = members.filter((m) => m.role === "admin").length;

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div>
          <h2 className="text-lg font-semibold">成员与授权概览</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            应用级授权的主要入口在各应用的「设置 → 成员与权限」；移出空间将同时收回本空间全部应用访问。
          </p>
        </div>
        <AddWorkspaceMemberDialog
          workspaceId={workspace.id}
          onAdded={refresh}
          trigger={
            <Button size="sm">
              <UserPlus />
              添加成员
            </Button>
          }
        />
      </div>

      {members.length > 0 && (
        <div className="flex flex-wrap items-center gap-3">
          <div className="relative w-full sm:w-72">
            <Search className="pointer-events-none absolute left-3 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" />
            <Input
              value={memberSearch}
              onChange={(event) => setMemberSearch(event.target.value)}
              placeholder="按用户名筛选成员…"
              aria-label="筛选空间成员"
              className={memberSearch ? "pl-9 pr-8" : "pl-9"}
            />
            {memberSearch && (
              <button
                type="button"
                aria-label="清空成员筛选"
                onClick={() => setMemberSearch("")}
                className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
              >
                <X className="size-3.5" aria-hidden="true" />
              </button>
            )}
          </div>
          {term && query.data?.nextCursor && (
            <span className="text-xs text-muted-foreground">
              当前仅筛选已加载的 {members.length} 名成员（还有更多页）
            </span>
          )}
        </div>
      )}

      <QueryState query={query} fallback={<TableSkeleton rows={4} cols={4} />}>
        {members.length ? (
          filteredMembers.length ? (
          <>
            <DataTable
              label="空间成员与应用授权"
              rows={filteredMembers}
              columns={[
                {
                  id: "user",
                  title: "成员",
                  cell: (member) => (
                    <div className="flex items-center gap-2.5">
                      <span className="flex size-7 shrink-0 items-center justify-center rounded-full border bg-surface-subtle text-xs font-semibold">
                        {entityInitial(member.username)}
                      </span>
                      <div>
                        <p className="font-medium">{member.username}</p>
                        <div className="mt-0.5">
                          <StatusFromMeta meta={activeStatusMeta(member.userStatus)} />
                        </div>
                      </div>
                    </div>
                  ),
                },
                {
                  id: "role",
                  title: "空间角色",
                  cell: (member) => <Badge variant="outline">{roleLabel(member.role)}</Badge>,
                },
                {
                  id: "grants",
                  title: "应用访问权",
                  cell: (member) =>
                    member.inheritsAllApplications ? (
                      <span className="text-xs text-muted-foreground">继承本空间全部应用</span>
                    ) : (
                      <div className="flex max-w-xs flex-wrap gap-1.5">
                        {member.applications.length ? (
                          member.applications.map((grant) => (
                            <Link
                              key={grant.applicationId}
                              to="/w/$workspaceSlug/apps/$applicationSlug/settings/access"
                              params={{ workspaceSlug: workspace.slug, applicationSlug: grant.applicationName }}
                              className="inline-flex items-center rounded border bg-surface-subtle/70 px-2 py-0.5 text-xs hover:border-border-strong hover:text-link"
                            >
                              {grant.applicationName} · {roleLabel(grant.role)}
                            </Link>
                          ))
                        ) : (
                          <span className="text-xs text-muted-foreground">尚无应用授权</span>
                        )}
                        {member.applicationsTruncated && (
                          <span className="block w-full text-[11px] text-muted-foreground">
                            仅展示部分授权，请进入各应用查看完整名单。
                          </span>
                        )}
                      </div>
                    ),
                },
                {
                  id: "actions",
                  title: "操作",
                  cell: (member) => {
                    const isSoleAdmin = member.role === "admin" && adminCount <= 1 && !cursor && !query.data?.nextCursor;
                    const buttons = (
                      <div className="flex flex-wrap gap-2">
                        <ConfirmAction
                          label={member.role === "admin" ? "设为普通成员" : "设为空间管理员"}
                          disabled={isSoleAdmin}
                          successToast={`已更新 ${member.username} 的空间角色`}
                          description={
                            member.role === "admin"
                              ? `将 ${member.username} 设为普通成员，会失去空间管理与继承应用权限。最后一位管理员不能被降级。`
                              : `${member.username} 将获得本空间管理和所有应用业务权限，不会获得实例管理权限。`
                          }
                          onConfirm={async () => {
                            await platform.workspaces.changeWorkspaceMemberRole({
                              workspaceId: workspace.id,
                              userId: member.userId,
                              role: member.role === "admin" ? "member" : "admin",
                            });
                            await refresh();
                          }}
                        />
                        <ConfirmAction
                          label="移出空间"
                          destructive
                          disabled={isSoleAdmin}
                          successToast={`已将 ${member.username} 移出空间`}
                          description={`移出 ${member.username} 将收回本空间所有应用访问，不删除个人账户或其个人凭证。`}
                          onConfirm={async () => {
                            await platform.workspaces.removeWorkspaceMember({
                              workspaceId: workspace.id,
                              userId: member.userId,
                            });
                            await refresh();
                          }}
                        />
                      </div>
                    );
                    if (!isSoleAdmin) return buttons;
                    const isSelf = member.userId === currentUser.id;
                    return (
                      <Tooltip>
                        <TooltipTrigger asChild>
                          <span className="inline-flex">{buttons}</span>
                        </TooltipTrigger>
                        <TooltipContent>
                          {isSelf ? "当前账户是最后一位空间管理员，不能被降级或移出" : "最后一位空间管理员不能被降级或移出"}
                        </TooltipContent>
                      </Tooltip>
                    );
                  },
                },
              ]}
            />
            <Pager cursor={cursor} nextCursor={query.data?.nextCursor} onPage={onPage} />
          </>
          ) : (
            <Empty title="没有匹配的空间成员" description="尝试更换用户名关键词，或清空筛选查看全部成员。">
              <Button variant="outline" size="sm" onClick={() => setMemberSearch("")}>
                清空筛选
              </Button>
            </Empty>
          )
        ) : (
          <Empty
            icon={<Users className="size-5" />}
            title="暂无显式空间成员"
            description="全局管理员仍具备所有空间的业务权限；点击右上角可直接添加团队成员加入。"
          >
            <AddWorkspaceMemberDialog
              workspaceId={workspace.id}
              onAdded={refresh}
              trigger={
                <Button size="sm">
                  <UserPlus />
                  添加成员
                </Button>
              }
            />
          </Empty>
        )}
      </QueryState>
    </div>
  );
}

// 直接按用户名添加已有用户为空间成员；用户须已存在（先由全局管理员创建）。
function AddWorkspaceMemberDialog({
  workspaceId,
  trigger,
  onAdded,
}: {
  workspaceId: string;
  trigger: ReactNode;
  onAdded: () => Promise<void> | void;
}) {
  const [open, setOpen] = useState(false);
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      {trigger && <DialogTrigger asChild>{trigger}</DialogTrigger>}
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>添加成员</DialogTitle>
          <DialogDescription>
            将实例中已有的用户直接加入本工作空间；新用户请先由全局管理员在「用户与安全」中创建并发送激活链接。
          </DialogDescription>
        </DialogHeader>
        <DataForm
          key={String(open)}
          submitLabel="添加成员"
          toastSuccess="成员已添加"
          fields={[
            { name: "username", label: "用户名", required: true, schema: required.max(64) },
            {
              name: "role",
              label: "空间角色",
              value: "member",
              required: true,
              options: [
                { value: "member", label: "普通成员" },
                { value: "admin", label: "空间管理员" },
              ],
              schema: required,
            },
          ]}
          onSubmit={async (value) => {
            await platform.workspaces.addWorkspaceMember({
              workspaceId,
              username: value.username.trim(),
              role: value.role,
            });
            setOpen(false);
            await onAdded();
          }}
        />
      </DialogContent>
    </Dialog>
  );
}
