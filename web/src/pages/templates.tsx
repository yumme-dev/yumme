import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";
import { Blocks, Pencil, Plus } from "lucide-react";
import { CatalogService, type CatalogTemplate } from "../gen/platform/v1/catalog_pb";
import { errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Switch } from "../components/ui/switch";
import { Textarea } from "../components/ui/textarea";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { ConfirmAction, DataTable, Empty, Notice, QueryState } from "../components/console-kit";
import { TableSkeleton } from "../components/skeletons";

// 全局管理目录页与工作空间部署弹窗共用分类枚举；此处文案按管理视角分组。
const CATEGORY_FILTERS = [
  { value: "ALL", label: "全部分类" },
  { value: "DATABASE", label: "数据库" },
  { value: "MQ", label: "消息队列" },
  { value: "STORAGE", label: "对象存储" },
  { value: "APP", label: "应用与观测" },
];

function categoryLabel(category: string): string {
  switch (category) {
    case "DATABASE":
      return "数据库";
    case "MQ":
      return "消息队列";
    case "STORAGE":
      return "对象存储";
    case "APP":
      return "应用与观测";
    default:
      return category || "其他";
  }
}

// Canonical spec JSON is machine formatted; pretty-print it so admins can
// round-trip edit without diff noise. Fall back to the raw text on parse errors.
function prettySpec(specJson: string): string {
  try {
    return JSON.stringify(JSON.parse(specJson), null, 2);
  } catch {
    return specJson;
  }
}

// Starter spec matching the declarative Template shape accepted by the server
// (see internal/lib/catalog): a minimal HTTP service admins can tweak instead
// of writing from scratch.
const SAMPLE_SPEC = JSON.stringify(
  {
    id: "whoami",
    name: "Whoami",
    category: "APP",
    summary: "轻量 HTTP 示例服务，回显请求头与主机名，适合验证入口与连通性。",
    defaultVersion: "1.10",
    versions: ["1.10"],
    imageTemplate: "docker.io/traefik/whoami:{{version}}",
    runtimeType: "HTTP",
    port: 8080,
    probe: {
      path: "/",
      initialDelaySeconds: 5,
      periodSeconds: 10,
      timeoutSeconds: 3,
      failureThreshold: 3,
    },
    args: ["--port=8080"],
    defaultResources: {
      cpuRequestMilli: 50,
      cpuLimitMilli: 200,
      memoryRequestMiB: 64,
      memoryLimitMiB: 128,
    },
    variables: [],
  },
  null,
  2,
);

function parseSortOrder(value: string): number {
  const trimmed = value.trim();
  if (!/^\d+$/.test(trimmed)) return -1;
  const parsed = Number(trimmed);
  if (!Number.isSafeInteger(parsed) || parsed < 0 || parsed > 1_000_000) return -1;
  return parsed;
}

function RequiredMark() {
  return (
    <span className="ml-0.5 text-destructive" aria-hidden="true">
      *
    </span>
  );
}

function validateTemplateSpec(specText: string): string | undefined {
  const trimmed = specText.trim();
  if (!trimmed) {
    return "请填写模板声明（JSON 或 YAML），或点击「填入示例 JSON」生成起步内容。";
  }
  if (trimmed.startsWith("{") || trimmed.startsWith("[")) {
    try {
      JSON.parse(trimmed);
    } catch {
      return "JSON 语法有误，请检查括号、引号或逗号后重试。";
    }
  }
  return undefined;
}

function validateTemplateSortOrder(sortOrder: string): string | undefined {
  if (parseSortOrder(sortOrder) < 0) {
    return "排序值须为 0～1000000 之间的整数（数字越小越靠前）。";
  }
  return undefined;
}

export function TemplatesPage() {
  const [categoryFilter, setCategoryFilter] = useState("ALL");
  const [createOpen, setCreateOpen] = useState(false);
  const [editing, setEditing] = useState<CatalogTemplate>();
  const [confirmDisable, setConfirmDisable] = useState<CatalogTemplate>();
  const [disableError, setDisableError] = useState("");
  const [togglingId, setTogglingId] = useState<string>();
  const client = useQueryClient();
  const query = useRPC(CatalogService.method.listTemplates, {
    category: categoryFilter === "ALL" ? "" : categoryFilter,
    includeDisabled: true,
  });
  const templates = query.data?.templates ?? [];

  async function toggleEnabled(template: CatalogTemplate, enabled: boolean): Promise<boolean> {
    setTogglingId(template.id);
    try {
      await platform.catalog.setTemplateEnabled({
        templateId: template.id,
        enabled,
        expectedRevision: template.revision,
      });
      toast.success(`已${enabled ? "启用" : "停用"}模板「${template.name}」`);
      await invalidateMethods(client, ["ListTemplates"]);
      return true;
    } catch (reason) {
      const message = errorMessage(reason);
      if (!enabled) setDisableError(message);
      toast.error(message);
      return false;
    } finally {
      setTogglingId(undefined);
    }
  }

  return (
    <div className="stack">
      <div className="flex flex-wrap items-start justify-between gap-4">
        <div className="min-w-0 max-w-2xl">
          <h2 className="text-lg font-semibold">应用模板</h2>
          <p className="mt-1 text-sm text-muted-foreground">
            以 JSON/YAML 声明式规范维护平台应用模板，集中存储在控制面数据库并对全部工作空间可见；工作空间从模板一键部署应用，停用的模板不再出现在部署列表。
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Select value={categoryFilter} onValueChange={setCategoryFilter}>
            <SelectTrigger className="w-36" aria-label="模板分类">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {CATEGORY_FILTERS.map((item) => (
                <SelectItem key={item.value} value={item.value}>
                  {item.label}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          <Button size="sm" onClick={() => setCreateOpen(true)}>
            <Plus />
            新建模板
          </Button>
        </div>
      </div>

      <QueryState query={query} fallback={<TableSkeleton rows={3} cols={6} />}>
        {templates.length ? (
          <div className="overflow-x-auto">
            <DataTable
              label="应用模板目录"
              rows={templates}
              columns={[
                {
                  id: "template",
                  title: "模板",
                  cell: (template) => (
                    <div className="min-w-[10rem] space-y-0.5">
                      <p className="font-medium">{template.name}</p>
                      <code className="inline-code text-[11px] text-muted-foreground">{template.id}</code>
                      <p className="max-w-[14rem] break-words text-xs text-muted-foreground">{template.summary}</p>
                    </div>
                  ),
                },
                {
                  id: "category",
                  title: "分类",
                  className: "whitespace-nowrap",
                  cell: (template) => <Badge variant="outline" className="whitespace-nowrap">{categoryLabel(template.category)}</Badge>,
                },
                {
                  id: "source",
                  title: "来源",
                  className: "whitespace-nowrap",
                  cell: (template) => (
                    <Badge variant={template.source === "BUILTIN" ? "secondary" : "outline"} className="whitespace-nowrap">
                      {template.source === "BUILTIN" ? "内置" : "自定义"}
                    </Badge>
                  ),
                },
                {
                  id: "image",
                  title: "镜像与版本",
                  cell: (template) => (
                    <div className="min-w-0 space-y-1">
                      <p className="text-sm tabular-nums">{template.defaultVersion || "—"}</p>
                      {template.imageTemplate && (
                        <code className="block max-w-[13rem] truncate text-xs text-muted-foreground" title={template.imageTemplate}>
                          {template.imageTemplate}
                        </code>
                      )}
                      {template.backupEngine && (
                        <Badge variant="outline" className="font-normal whitespace-nowrap">
                          备份: {template.backupEngine}
                        </Badge>
                      )}
                    </div>
                  ),
                },
                {
                  id: "status",
                  title: "状态",
                  className: "whitespace-nowrap",
                  cell: (template) => (
                    <div className="flex items-center gap-2 whitespace-nowrap">
                      <Switch
                        checked={template.enabled}
                        disabled={togglingId === template.id}
                        aria-label={`${template.enabled ? "停用" : "启用"}模板 ${template.name}`}
                        onCheckedChange={(next) => {
                          if (!next) {
                            setDisableError("");
                            setConfirmDisable(template);
                            return;
                          }
                          void toggleEnabled(template, true);
                        }}
                      />
                      <span className={template.enabled ? "text-sm whitespace-nowrap" : "text-sm whitespace-nowrap text-muted-foreground"}>
                        {template.enabled ? "已启用" : "已停用"}
                      </span>
                    </div>
                  ),
                },
                {
                  id: "actions",
                  title: "操作",
                  className: "whitespace-nowrap",
                  cell: (template) => (
                    <div className="flex flex-nowrap items-center gap-2">
                      <Button variant="outline" size="sm" onClick={() => setEditing(template)}>
                        <Pencil className="size-3.5" aria-hidden="true" />
                        编辑
                      </Button>
                      {template.source === "BUILTIN" && (
                        <ConfirmAction
                          label="重置"
                          description={`将内置模板「${template.name}」恢复为平台默认定义，丢弃全部自定义覆盖；已部署的应用不受影响。`}
                          successToast={`已重置内置模板「${template.name}」`}
                          onConfirm={async () => {
                            await platform.catalog.resetBuiltinTemplate({ templateId: template.id });
                            await invalidateMethods(client, ["ListTemplates"]);
                          }}
                        />
                      )}
                      {template.source === "CUSTOM" && (
                        <ConfirmAction
                          label="删除"
                          destructive
                          description={`删除自定义模板「${template.name}」；已用它部署的应用不受影响，但无法再用它创建新应用。`}
                          successToast={`已删除模板「${template.name}」`}
                          onConfirm={async () => {
                            await platform.catalog.deleteTemplate({
                              templateId: template.id,
                              expectedRevision: template.revision,
                            });
                            await invalidateMethods(client, ["ListTemplates"]);
                          }}
                        />
                      )}
                    </div>
                  ),
                },
              ]}
            />
          </div>
        ) : (
          <Empty
            icon={<Blocks className="size-5" />}
            title="尚无应用模板"
            description="创建自定义模板，或在内置模板基础上调整声明式规范；工作空间即可从模板一键部署应用。"
          >
            <Button size="sm" onClick={() => setCreateOpen(true)}>
              <Plus />
              新建模板
            </Button>
          </Empty>
        )}
      </QueryState>

      <CreateTemplateDialog open={createOpen} onOpenChange={setCreateOpen} />
      <EditTemplateDialog template={editing} onClose={() => setEditing(undefined)} />
      <Dialog
        open={!!confirmDisable}
        onOpenChange={(next) => {
          if (!next && togglingId !== confirmDisable?.id) {
            setConfirmDisable(undefined);
            setDisableError("");
          }
        }}
      >
        <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
          <form
            className="space-y-4"
            onSubmit={(event) => {
              event.preventDefault();
              if (!confirmDisable || togglingId === confirmDisable.id) return;
              void toggleEnabled(confirmDisable, false).then((ok) => {
                if (ok) {
                  setConfirmDisable(undefined);
                  setDisableError("");
                }
              });
            }}
          >
            <DialogHeader>
              <DialogTitle>停用模板「{confirmDisable?.name}」</DialogTitle>
              <DialogDescription>
                停用后，该模板将不再出现在所有工作空间的部署列表中；已部署的应用不受影响。
              </DialogDescription>
            </DialogHeader>
            {disableError && <Notice tone="error">{disableError}</Notice>}
            <DialogFooter>
              <Button
                type="button"
                variant="outline"
                disabled={!!confirmDisable && togglingId === confirmDisable.id}
                onClick={() => {
                  setConfirmDisable(undefined);
                  setDisableError("");
                }}
              >
                取消
              </Button>
              <Button
                type="submit"
                variant="destructive"
                disabled={!!confirmDisable && togglingId === confirmDisable.id}
              >
                {confirmDisable && togglingId === confirmDisable.id ? "正在停用…" : "确认停用"}
              </Button>
            </DialogFooter>
          </form>
        </DialogContent>
      </Dialog>
    </div>
  );
}

// 创建模板：整段声明式规范（JSON 或 YAML）交给服务端校验，客户端只负责
// 收集文本、排序值与启用状态。
function CreateTemplateDialog({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const [specText, setSpecText] = useState("");
  const [sortOrder, setSortOrder] = useState("100");
  const [enabled, setEnabled] = useState(true);
  const [touched, setTouched] = useState<{ spec?: boolean; order?: boolean }>({});
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const client = useQueryClient();

  const specError = touched.spec ? validateTemplateSpec(specText) : undefined;
  const orderError = touched.order ? validateTemplateSortOrder(sortOrder) : undefined;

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
    setTouched({ spec: true, order: true });
    const nextSpecError = validateTemplateSpec(specText);
    const nextOrderError = validateTemplateSortOrder(sortOrder);
    if (nextSpecError || nextOrderError) {
      setError("请先修正标红的字段后再创建模板。");
      toast.error(nextSpecError ?? nextOrderError ?? "请检查表单输入。");
      requestAnimationFrame(() => {
        document.querySelector<HTMLElement>('[id^="create-template-"][aria-invalid="true"]')?.focus();
      });
      return;
    }
    const order = parseSortOrder(sortOrder);
    setSubmitting(true);
    setError("");
    try {
      await platform.catalog.createTemplate({ specText, enabled, sortOrder: order });
      toast.success("模板已创建");
      onOpenChange(false);
      setSpecText("");
      setSortOrder("100");
      setEnabled(true);
      setTouched({});
      await invalidateMethods(client, ["ListTemplates"]);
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
          <DialogTitle>新建应用模板</DialogTitle>
          <DialogDescription>
            传入完整的声明式模板规范（JSON 或 YAML），服务端校验通过后即对全部工作空间可见。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <div className="space-y-1.5">
            <div className="flex flex-wrap items-start justify-between gap-2">
              <div className="flex items-center pt-1.5">
                <Label htmlFor="create-template-spec">模板声明（JSON 或 YAML）</Label>
                <RequiredMark />
              </div>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => {
                  setSpecText(SAMPLE_SPEC);
                  setTouched((prev) => ({ ...prev, spec: true }));
                  setError("");
                }}
              >
                填入示例 JSON
              </Button>
            </div>
            <Textarea
              id="create-template-spec"
              rows={14}
              spellCheck={false}
              aria-label="模板声明"
              aria-required="true"
              aria-invalid={!!specError}
              aria-describedby={specError ? "create-template-spec-error" : undefined}
              className="font-mono text-xs"
              placeholder={'{\n  "id": "whoami",\n  "name": "Whoami",\n  ...\n}'}
              value={specText}
              onBlur={() => setTouched((prev) => ({ ...prev, spec: true }))}
              onChange={(event) => {
                setSpecText(event.target.value);
                if (error) setError("");
              }}
            />
            {specError && (
              <p id="create-template-spec-error" role="alert" className="text-xs leading-relaxed text-destructive">
                {specError}
              </p>
            )}
          </div>
          <div className="grid gap-4 sm:grid-cols-2">
            <div className="space-y-1.5">
              <div className="flex items-center">
                <Label htmlFor="create-template-sort-order">排序值</Label>
                <RequiredMark />
              </div>
              <Input
                id="create-template-sort-order"
                type="number"
                min={0}
                value={sortOrder}
                aria-required="true"
                aria-invalid={!!orderError}
                aria-describedby={orderError ? "create-template-sort-order-error" : undefined}
                onBlur={() => setTouched((prev) => ({ ...prev, order: true }))}
                onChange={(event) => {
                  setSortOrder(event.target.value);
                  if (error) setError("");
                }}
              />
              {orderError ? (
                <p id="create-template-sort-order-error" role="alert" className="text-xs leading-relaxed text-destructive">
                  {orderError}
                </p>
              ) : (
                <p className="text-xs text-muted-foreground">数字越小，模板在工作空间部署列表中越靠前。</p>
              )}
            </div>
            <div className="flex items-start justify-between gap-4 rounded-lg border p-3.5">
              <div className="space-y-1">
                <Label htmlFor="create-template-enabled" className="font-medium">
                  创建后启用
                </Label>
                <p className="text-xs leading-relaxed text-muted-foreground">停用的模板不会出现在工作空间的部署列表。</p>
              </div>
              <Switch id="create-template-enabled" aria-label="创建后启用" checked={enabled} onCheckedChange={setEnabled} />
            </div>
          </div>
          {error && <Notice tone="error">{error}</Notice>}
          <DialogFooter className="gap-2">
            <Button type="button" variant="outline" disabled={submitting} onClick={() => close(false)}>
              取消
            </Button>
            <Button type="button" disabled={submitting} onClick={() => void submit()}>
              {submitting ? "正在创建…" : "创建模板"}
            </Button>
          </DialogFooter>
        </div>
      </DialogContent>
    </Dialog>
  );
}

// 编辑模板：预填当前规范的美化 JSON，提交时携带服务端返回的乐观并发版本号。
function EditTemplateDialog({ template, onClose }: { template: CatalogTemplate | undefined; onClose: () => void }) {
  const [draft, setDraft] = useState({ spec: "", order: "100" });
  const [touched, setTouched] = useState<{ spec?: boolean; order?: boolean }>({});
  const [error, setError] = useState("");
  const [submitting, setSubmitting] = useState(false);
  const client = useQueryClient();
  // Seed once per opened template: the template object identity changes on
  // every list refetch, so keying on the id avoids clobbering in-flight edits.
  const latest = useRef(template);
  latest.current = template;
  const templateId = template?.id;
  useEffect(() => {
    const current = latest.current;
    if (current) {
      setDraft({ spec: prettySpec(current.specJson), order: String(current.sortOrder) });
      setTouched({});
      setError("");
    }
  }, [templateId]);

  const specError = touched.spec ? validateTemplateSpec(draft.spec) : undefined;
  const orderError = touched.order ? validateTemplateSortOrder(draft.order) : undefined;

  async function submit() {
    const current = latest.current;
    if (!current || submitting) return;
    setTouched({ spec: true, order: true });
    const nextSpecError = validateTemplateSpec(draft.spec);
    const nextOrderError = validateTemplateSortOrder(draft.order);
    if (nextSpecError || nextOrderError) {
      setError("请先修正标红的字段后再保存更改。");
      toast.error(nextSpecError ?? nextOrderError ?? "请检查表单输入。");
      requestAnimationFrame(() => {
        document.querySelector<HTMLElement>('[id^="edit-template-"][aria-invalid="true"]')?.focus();
      });
      return;
    }
    const order = parseSortOrder(draft.order);
    setSubmitting(true);
    setError("");
    try {
      await platform.catalog.updateTemplate({
        templateId: current.id,
        specText: draft.spec,
        sortOrder: order,
        expectedRevision: current.revision,
      });
      toast.success(`已更新模板「${current.name}」`);
      onClose();
      await invalidateMethods(client, ["ListTemplates"]);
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
      open={!!template}
      onOpenChange={(open) => {
        if (!open && !submitting) onClose();
      }}
    >
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>编辑模板「{template?.name}」</DialogTitle>
          <DialogDescription>
            修改声明式规范（JSON 或 YAML）与展示排序；保存后立即对全部工作空间生效，已部署的应用不受影响。
          </DialogDescription>
        </DialogHeader>
        <div className="space-y-4">
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="edit-template-spec">模板声明（JSON 或 YAML）</Label>
              <RequiredMark />
            </div>
            <Textarea
              id="edit-template-spec"
              rows={14}
              spellCheck={false}
              aria-label="模板声明"
              aria-required="true"
              aria-invalid={!!specError}
              aria-describedby={specError ? "edit-template-spec-error" : undefined}
              className="font-mono text-xs"
              value={draft.spec}
              onBlur={() => setTouched((prev) => ({ ...prev, spec: true }))}
              onChange={(event) => {
                setDraft({ ...draft, spec: event.target.value });
                if (error) setError("");
              }}
            />
            {specError && (
              <p id="edit-template-spec-error" role="alert" className="text-xs leading-relaxed text-destructive">
                {specError}
              </p>
            )}
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="edit-template-sort-order">排序值</Label>
              <RequiredMark />
            </div>
            <Input
              id="edit-template-sort-order"
              type="number"
              min={0}
              value={draft.order}
              aria-required="true"
              aria-invalid={!!orderError}
              aria-describedby={orderError ? "edit-template-sort-order-error" : undefined}
              onBlur={() => setTouched((prev) => ({ ...prev, order: true }))}
              onChange={(event) => {
                setDraft({ ...draft, order: event.target.value });
                if (error) setError("");
              }}
            />
            {orderError ? (
              <p id="edit-template-sort-order-error" role="alert" className="text-xs leading-relaxed text-destructive">
                {orderError}
              </p>
            ) : (
              <p className="text-xs text-muted-foreground">数字越小，模板在工作空间部署列表中越靠前。</p>
            )}
          </div>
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
