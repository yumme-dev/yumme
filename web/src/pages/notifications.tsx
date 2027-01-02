import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { BellRing, Plus, Send } from "lucide-react";
import { toast } from "sonner";
import { ConfirmAction, DataTable, Empty, Heading, Notice, Pager, QueryState, type DisplayColumn } from "../components/console-kit";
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
import { NotificationService, type NotificationChannel, type NotificationDelivery } from "../gen/platform/v1/notification_pb";
import { WorkspaceService, type Workspace } from "../gen/platform/v1/resources_pb";
import { errorMessage, platform } from "../lib/platform";
import { invalidateMethods, useRPC } from "../lib/queries";

const ALL_CHANNELS_VALUE = "__all__";

const CHANNEL_TYPE_OPTIONS = [
  { value: "WEBHOOK", label: "Webhook", fields: [
    { key: "url", label: "Webhook 地址", required: true, kind: "url" as const, placeholder: "https://example.com/hook" },
    { key: "secret", label: "签名密钥", secret: true, placeholder: "选填，用于签名校验" },
  ] },
  { value: "FEISHU", label: "飞书机器人", fields: [
    { key: "url", label: "飞书 Webhook 地址", required: true, kind: "url" as const, placeholder: "https://open.feishu.cn/open-apis/bot/v2/hook/…" },
    { key: "secret", label: "加签密钥", secret: true, placeholder: "选填，开启加签时填写" },
  ] },
  { value: "SLACK", label: "Slack Incoming Webhook", fields: [
    { key: "url", label: "Slack Webhook 地址", required: true, kind: "url" as const, placeholder: "https://hooks.slack.com/services/…" },
  ] },
  { value: "DISCORD", label: "Discord Webhook", fields: [
    { key: "url", label: "Discord Webhook 地址", required: true, kind: "url" as const, placeholder: "https://discord.com/api/webhooks/…" },
  ] },
  { value: "TELEGRAM", label: "Telegram Bot", fields: [
    { key: "token", label: "Bot Token", required: true, secret: true, placeholder: "123456:ABC-DEF…" },
    { key: "chat_id", label: "Chat ID", required: true, placeholder: "例如 -1001234567890" },
    { key: "api_base", label: "API 地址", kind: "url" as const, placeholder: "选填，默认 https://api.telegram.org" },
  ] },
  { value: "EMAIL", label: "邮件（SMTP）", fields: [
    { key: "host", label: "SMTP 服务器", required: true, placeholder: "smtp.example.com" },
    { key: "port", label: "SMTP 端口", required: true, kind: "port" as const, placeholder: "465" },
    { key: "username", label: "SMTP 用户名", placeholder: "选填，需与密码同时填写" },
    { key: "password", label: "SMTP 密码", secret: true, placeholder: "选填，需与用户名同时填写" },
    { key: "from", label: "发件地址", required: true, kind: "email" as const, placeholder: "noreply@example.com" },
    { key: "to", label: "收件地址列表", required: true, kind: "list" as const, placeholder: "ops@example.com, oncall@example.com" },
  ] },
];

const EVENT_OPTIONS = [
  { value: "DEPLOY_SUCCEEDED", label: "部署成功" },
  { value: "DEPLOY_FAILED", label: "部署失败" },
  { value: "BUILD_FAILED", label: "构建失败" },
  { value: "BACKUP_SUCCEEDED", label: "备份成功" },
  { value: "BACKUP_FAILED", label: "备份失败" },
];

const EVENT_LABELS = new Map(EVENT_OPTIONS.map((option) => [option.value, option.label]));
const CHANNEL_TYPE_LABELS = new Map(CHANNEL_TYPE_OPTIONS.map((option) => [option.value, option.label]));

const DELIVERY_STATE_META: Record<string, { label: string; variant: "secondary" | "info" | "success" | "destructive" }> = {
  PENDING: { label: "待发送", variant: "secondary" },
  SENDING: { label: "发送中", variant: "info" },
  SUCCEEDED: { label: "已送达", variant: "success" },
  FAILED: { label: "失败", variant: "destructive" },
};

type ConfigFieldSpec = {
  key: string;
  label: string;
  required?: boolean;
  secret?: boolean;
  kind?: "url" | "port" | "email" | "list";
  placeholder?: string;
};

function channelTypeSpec(channelType: string) {
  return CHANNEL_TYPE_OPTIONS.find((option) => option.value === channelType) ?? CHANNEL_TYPE_OPTIONS[0];
}

function scopeSummary(channel: NotificationChannel): string {
  return channel.scopeMode === "SELECTED_WORKSPACES"
    ? `指定空间（${channel.workspaceIds.length}）`
    : "全部空间";
}

// Channel configs are write-only; keys and types match the backend strict
// JSON decoder (DisallowUnknownFields) in internal/domains/notification.
function draftConfigJson(channelType: string, values: Record<string, string>, emailStartTls: boolean): string {
  const spec = channelTypeSpec(channelType);
  const config: Record<string, unknown> = {};
  for (const field of spec.fields) {
    const raw = (values[`config.${field.key}`] ?? "").trim();
    if (!raw) continue;
    if (channelType === "EMAIL" && field.key === "port") {
      config.port = Number(raw);
    } else if (channelType === "EMAIL" && field.key === "to") {
      config.to = raw.split(",").map((part) => part.trim()).filter(Boolean);
    } else {
      config[field.key] = raw;
    }
  }
  if (Object.keys(config).length === 0) return "";
  if (channelType === "EMAIL") config.start_tls = emailStartTls;
  return JSON.stringify(config);
}

function validateField(id: string, value: string, channelType: string, values?: Record<string, string>, editing = false): string {
  const trimmed = value.trim();
  if (id === "name") {
    if (!trimmed) return "请输入渠道名称（1～64 个字符）。";
    if (trimmed.length > 64) return "渠道名称最长 64 个字符，请缩短后重试。";
    return "";
  }
  if (id.startsWith("config.")) {
    const key = id.slice("config.".length);
    const spec = channelTypeSpec(channelType).fields.find((field) => field.key === key) as ConfigFieldSpec | undefined;
    if (!spec) return "";
    if (editing && spec.secret && !trimmed) return "";
    if (spec.kind === "url") {
      if (!trimmed) return spec.required ? `请填写${spec.label}，需以 http:// 或 https:// 开头。` : "";
      if (!/^https?:\/\/\S+$/.test(trimmed)) return `${spec.label}必须以 http:// 或 https:// 开头，请填写完整地址。`;
      return "";
    }
    if (spec.kind === "port") {
      if (!trimmed) return `请填写${spec.label}（1～65535 之间的数字）。`;
      if (!/^\d{1,5}$/.test(trimmed) || Number(trimmed) < 1 || Number(trimmed) > 65535) return `${spec.label}须为 1～65535 之间的数字，请修正后重试。`;
      return "";
    }
    if (spec.kind === "email") {
      if (!trimmed) return `请填写${spec.label}，例如 ops@example.com。`;
      if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(trimmed)) return `${spec.label}格式不正确，请填写完整邮箱地址。`;
      return "";
    }
    if (spec.kind === "list") {
      const addresses = trimmed.split(",").map((part) => part.trim()).filter(Boolean);
      if (addresses.length === 0) return `请填写${spec.label}，多个地址用英文逗号分隔。`;
      if (addresses.some((addr) => !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(addr))) {
        return `${spec.label}中存在无效邮箱，请检查逗号分隔的每个地址。`;
      }
      return "";
    }
    if (channelType === "EMAIL" && (key === "username" || key === "password") && values) {
      const otherKey = key === "username" ? "config.password" : "config.username";
      const otherValue = (values[otherKey] ?? "").trim();
      if (!trimmed && otherValue && !editing) return "SMTP 用户名与密码必须同时填写或同时留空。";
    }
    if (spec.required && !trimmed) return `请填写${spec.label}。`;
    return "";
  }
  return "";
}

function FieldError({ id, error }: { id: string; error?: string }) {
  if (!error) return null;
  return (
    <div id={`${id}-error`} role="alert" className="text-xs leading-relaxed text-destructive">
      {error}
    </div>
  );
}

function TextConfigField({
  field,
  channelType,
  values,
  touched,
  editing,
  onChange,
  onBlur,
}: {
  field: ConfigFieldSpec;
  channelType: string;
  values: Record<string, string>;
  touched: Record<string, boolean>;
  editing: boolean;
  onChange: (id: string, value: string) => void;
  onBlur: (id: string) => void;
}) {
  const id = `config.${field.key}`;
  const error = touched[id] ? validateField(id, values[id] ?? "", channelType, values, editing) : undefined;
  return (
    <div className="space-y-1.5">
      <div className="flex min-h-5 items-center">
        <Label htmlFor={id}>{field.label}</Label>
        {field.required && <span className="ml-0.5 leading-none text-destructive" aria-hidden="true">*</span>}
      </div>
      <Input
        id={id}
        type={field.secret ? "password" : "text"}
        value={values[id] ?? ""}
        placeholder={editing && field.secret && !field.required ? `${field.placeholder ?? "选填"}，留空保留已保存值` : field.placeholder}
        autoComplete="off"
        aria-invalid={error ? true : undefined}
        aria-describedby={error ? `${id}-error` : undefined}
        onChange={(event) => onChange(id, event.target.value)}
        onBlur={() => onBlur(id)}
      />
      <FieldError id={id} error={error} />
    </div>
  );
}

function ChannelFormDialog({
  open,
  onOpenChange,
  channel,
  workspaces,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  channel?: NotificationChannel | undefined;
  workspaces: Workspace[];
}) {
  const client = useQueryClient();
  const formRef = useRef<HTMLFormElement>(null);
  const editing = !!channel;
  const [values, setValues] = useState<Record<string, string>>({});
  const [touched, setTouched] = useState<Record<string, boolean>>({});
  const [channelType, setChannelType] = useState("WEBHOOK");
  const [emailStartTls, setEmailStartTls] = useState(true);
  const [enabled, setEnabled] = useState(true);
  const [scopeMode, setScopeMode] = useState("ALL_WORKSPACES");
  const [events, setEvents] = useState<string[]>([]);
  const [eventsTouched, setEventsTouched] = useState(false);
  const [workspaceIds, setWorkspaceIds] = useState<string[]>([]);
  const [workspaceTouched, setWorkspaceTouched] = useState(false);
  const [pending, setPending] = useState(false);
  const [formError, setFormError] = useState("");
  const [testResult, setTestResult] = useState<{ ok: boolean; message: string } | null>(null);

  // 每次打开时按编辑对象重置草稿；编辑时密钥字段保持为空（留空即保留已存配置）。
  useEffect(() => {
    if (open) {
      setValues({ name: channel?.name ?? "" });
      setTouched({});
      setChannelType(channel?.channelType ?? "WEBHOOK");
      setEmailStartTls(true);
      setEnabled(channel?.enabled ?? true);
      setScopeMode(channel?.scopeMode ?? "ALL_WORKSPACES");
      setEvents(channel?.events ?? []);
      setEventsTouched(false);
      setWorkspaceIds(channel?.workspaceIds ?? []);
      setWorkspaceTouched(false);
      setFormError("");
      setTestResult(null);
    }
  }, [open, channel]);

  const setValue = (id: string, value: string) => {
    setValues((prev) => ({ ...prev, [id]: value }));
    if (touched[id]) setTouched((prev) => ({ ...prev, [id]: true }));
  };
  const markTouched = (id: string) => setTouched((prev) => ({ ...prev, [id]: true }));
  const fieldError = (id: string) => (touched[id] ? validateField(id, values[id] ?? "", channelType, values, editing) : undefined);

  const eventsError = eventsTouched && events.length === 0 ? "请至少选择一个订阅事件，否则任何事件都不会触发通知。" : "";
  const workspacesError = workspaceTouched && scopeMode === "SELECTED_WORKSPACES" && workspaceIds.length === 0
    ? "已选择按空间生效，请至少勾选一个空间。"
    : "";

  const validateAll = () => {
    const nextTouched: Record<string, boolean> = { ...touched, name: true };
    const spec = channelTypeSpec(channelType);
    // 仅在校验新配置（创建，或编辑时填写了任意配置字段）时标记配置字段。
    const fillingConfig = !editing || spec.fields.some((field) => (values[`config.${field.key}`] ?? "").trim());
    for (const field of spec.fields) if (fillingConfig) nextTouched[`config.${field.key}`] = true;
    setTouched(nextTouched);
    setEventsTouched(true);
    if (scopeMode === "SELECTED_WORKSPACES") setWorkspaceTouched(true);
    const errors: string[] = [];
    const nameError = validateField("name", values.name ?? "", channelType, values);
    if (nameError) errors.push(nameError);
    if (fillingConfig) {
      for (const field of spec.fields) {
        const message = validateField(`config.${field.key}`, values[`config.${field.key}`] ?? "", channelType, values, editing);
        if (message) errors.push(message);
      }
    }
    if (events.length === 0) errors.push(eventsError || "请至少选择一个订阅事件，否则任何事件都不会触发通知。");
    if (scopeMode === "SELECTED_WORKSPACES" && workspaceIds.length === 0) errors.push("已选择按空间生效，请至少勾选一个空间。");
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
      const configJson = draftConfigJson(channelType, values, emailStartTls);
      const effectiveWorkspaceIds = scopeMode === "SELECTED_WORKSPACES" ? workspaceIds : [];
      if (editing && channel) {
        await platform.notifications.updateNotificationChannel({
          channelId: channel.id,
          name: (values.name ?? "").trim(),
          enabled,
          scopeMode,
          events,
          workspaceIds: effectiveWorkspaceIds,
          // Empty config preserves the stored configuration; omitted secrets are retained for the same destination.
          configJson,
          expectedRevision: channel.revision,
        });
      } else {
        await platform.notifications.createNotificationChannel({
          name: (values.name ?? "").trim(),
          channelType,
          enabled,
          scopeMode,
          events,
          workspaceIds: effectiveWorkspaceIds,
          configJson,
        });
      }
      await invalidateMethods(client, ["ListNotificationChannels", "ListNotificationDeliveries"]);
      toast.success(editing ? "通知渠道已更新。" : "通知渠道已创建。");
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
    if (!editing) {
      const errors = validateAll();
      if (errors.length > 0) {
        window.requestAnimationFrame(() => {
          formRef.current?.querySelector<HTMLElement>('[aria-invalid="true"]')?.focus();
        });
        return;
      }
    }
    setPending(true);
    try {
      const response = editing && channel
        ? await platform.notifications.testNotificationChannel({ channelId: channel.id, expectedRevision: channel.revision })
        : await platform.notifications.testNotificationChannel({ channelId: "", configJson: draftConfigJson(channelType, values, emailStartTls), channelType });
      setTestResult({ ok: response.ok, message: response.message });
      if (response.ok) toast.success(`测试消息已发送：${response.message || "渠道可达。"}`);
      else toast.error(`测试未通过：${response.message || "请检查渠道配置。"}`);
    } catch (reason) {
      setFormError(errorMessage(reason));
    } finally {
      setPending(false);
    }
  };

  const spec = channelTypeSpec(channelType);

  return (
    <Dialog open={open} onOpenChange={(next) => { if (!pending) onOpenChange(next); }}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>{editing ? "编辑通知渠道" : "新建通知渠道"}</DialogTitle>
          <DialogDescription>
            渠道配置（地址、密钥、SMTP 账号）为只写保存，读取时仅返回掩码摘要。
            {editing ? "编辑时密钥字段留空表示保留已保存的配置；修改后将以新值整体替换。" : ""}
          </DialogDescription>
        </DialogHeader>
        <form ref={formRef} className="space-y-5" noValidate onSubmit={(event) => { event.preventDefault(); void handleSubmit(); }}>
          {editing && channel?.configSummary && (
            <div className="space-y-1.5">
              <Label>已保存配置摘要</Label>
              <p className="rounded-md border bg-surface-subtle/60 px-3 py-2 text-xs leading-relaxed text-muted-foreground">
                {channel.configSummary}
              </p>
            </div>
          )}
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="channel-name">渠道名称</Label>
              <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
            </div>
            <Input
              id="channel-name"
              value={values.name ?? ""}
              placeholder="例如 运维值班群"
              autoComplete="off"
              aria-invalid={fieldError("name") ? true : undefined}
              aria-describedby={fieldError("name") ? "channel-name-error" : undefined}
              onChange={(event) => setValue("name", event.target.value)}
              onBlur={() => markTouched("name")}
            />
            <FieldError id="channel-name" error={fieldError("name")} />
          </div>
          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="channel-type">渠道类型</Label>
              <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
            </div>
            <Select
              value={channelType}
              disabled={editing}
              onValueChange={(next) => {
                setChannelType(next);
                setTestResult(null);
                setTouched((prev) => {
                  const nextTouched: Record<string, boolean> = {};
                  for (const key of Object.keys(prev)) if (!key.startsWith("config.")) nextTouched[key] = prev[key];
                  return nextTouched;
                });
                setValues((prev) => {
                  const nextValues: Record<string, string> = {};
                  for (const key of Object.keys(prev)) if (!key.startsWith("config.")) nextValues[key] = prev[key];
                  return nextValues;
                });
              }}
            >
              <SelectTrigger id="channel-type" aria-required="true">
                <SelectValue placeholder="请选择渠道类型" />
              </SelectTrigger>
              <SelectContent>
                {CHANNEL_TYPE_OPTIONS.map((option) => (
                  <SelectItem key={option.value} value={option.value}>{option.label}</SelectItem>
                ))}
              </SelectContent>
            </Select>
            {editing && <p className="text-xs text-muted-foreground">创建后不可更改渠道类型。</p>}
          </div>

          <div className="space-y-2">
            <div className="flex items-center">
              <Label>订阅事件</Label>
              <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
            </div>
            <div
              role="group"
              aria-label="订阅事件"
              tabIndex={-1}
              aria-invalid={eventsError ? true : undefined}
              aria-describedby={eventsError ? "channel-events-error" : undefined}
              className="grid gap-2 rounded-lg border p-3 sm:grid-cols-2"
            >
              {EVENT_OPTIONS.map((option) => (
                <label key={option.value} className="flex cursor-pointer items-center gap-2 text-sm">
                  <Checkbox
                    id={`channel-event-${option.value}`}
                    checked={events.includes(option.value)}
                    onChange={(event) => {
                      const checked = event.target.checked;
                      setEvents((prev) => (checked ? [...prev, option.value] : prev.filter((item) => item !== option.value)));
                      setEventsTouched(true);
                    }}
                  />
                  {option.label}
                </label>
              ))}
            </div>
            <FieldError id="channel-events" error={eventsError} />
          </div>

          <div className="space-y-1.5">
            <div className="flex items-center">
              <Label htmlFor="channel-scope">生效范围</Label>
              <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
            </div>
            <Select value={scopeMode} onValueChange={(next) => { setScopeMode(next); if (next === "ALL_WORKSPACES") setWorkspaceTouched(false); }}>
              <SelectTrigger id="channel-scope">
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                <SelectItem value="ALL_WORKSPACES">全部空间</SelectItem>
                <SelectItem value="SELECTED_WORKSPACES">指定空间</SelectItem>
              </SelectContent>
            </Select>
          </div>
          {scopeMode === "SELECTED_WORKSPACES" && (
            <div className="space-y-2">
              <div className="flex items-center">
                <Label>生效空间</Label>
                <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
              </div>
              <div
                role="group"
                aria-label="生效空间"
                tabIndex={-1}
                aria-invalid={workspacesError ? true : undefined}
                aria-describedby={workspacesError ? "channel-workspaces-error" : undefined}
                className="grid max-h-40 gap-2 overflow-y-auto rounded-lg border p-3"
              >
                {workspaces.length === 0 && <p className="text-xs text-muted-foreground">暂无可选空间。</p>}
                {workspaces.map((workspace) => (
                  <label key={workspace.id} className="flex cursor-pointer items-center gap-2 text-sm">
                    <Checkbox
                      id={`channel-ws-${workspace.id}`}
                      checked={workspaceIds.includes(workspace.id)}
                      onChange={(event) => {
                        const checked = event.target.checked;
                        setWorkspaceIds((prev) => (checked ? [...prev, workspace.id] : prev.filter((item) => item !== workspace.id)));
                        setWorkspaceTouched(true);
                      }}
                    />
                    {workspace.name}
                    <code className="text-[11px] text-muted-foreground">{workspace.slug}</code>
                  </label>
                ))}
              </div>
              <FieldError id="channel-workspaces" error={workspacesError} />
            </div>
          )}

          <div className="space-y-3">
            <Label>渠道配置</Label>
            <div className="grid gap-4 sm:grid-cols-2">
              {spec.fields.map((field) => (
                <TextConfigField key={field.key} field={field} channelType={channelType} values={values} touched={touched} editing={editing} onChange={setValue} onBlur={markTouched} />
              ))}
            </div>
            {channelType === "EMAIL" && (
              <label className="flex cursor-pointer items-center gap-2 text-sm">
                <Switch id="channel-email-start-tls" checked={emailStartTls} onCheckedChange={(checked) => setEmailStartTls(checked === true)} />
                启用 STARTTLS 加密传输
              </label>
            )}
          </div>

          <label className="flex cursor-pointer items-center gap-2 text-sm">
            <Switch id="channel-enabled" checked={enabled} onCheckedChange={(checked) => setEnabled(checked === true)} />
            启用该渠道
          </label>

          {testResult && (
            <Notice tone={testResult.ok ? "success" : "error"}>
              {testResult.ok ? "测试通过" : "测试未通过"}：{testResult.message || "渠道可达。"}
            </Notice>
          )}
          {formError && <Notice tone="error">{formError}</Notice>}

          <DialogFooter className="flex-wrap gap-2">
            <Button type="button" variant="outline" disabled={pending} onClick={() => void handleTest()}>
              <Send aria-hidden="true" />
              发送测试
            </Button>
            <Button type="button" variant="ghost" disabled={pending} onClick={() => onOpenChange(false)}>
              取消
            </Button>
            <Button type="submit" disabled={pending}>{editing ? "保存更改" : "创建渠道"}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

function DeliveryHistory({ channels }: { channels: NotificationChannel[] }) {
  const [channelFilter, setChannelFilter] = useState(ALL_CHANNELS_VALUE);
  const [cursor, setCursor] = useState("");
  const query = useRPC(NotificationService.method.listNotificationDeliveries, {
    channelId: channelFilter === ALL_CHANNELS_VALUE ? "" : channelFilter,
    limit: 24,
    cursor,
  });
  return (
    <section aria-label="发送历史" className="stack">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-lg font-semibold">发送历史</h2>
          <p className="mt-1 text-sm text-muted-foreground">按事件投递记录展示实际通知发送结果。</p>
        </div>
        <Select
          value={channelFilter}
          onValueChange={(next) => {
            setChannelFilter(next);
            setCursor("");
          }}
        >
          <SelectTrigger aria-label="按渠道筛选发送历史" className="h-9 w-56">
            <SelectValue placeholder="全部渠道" />
          </SelectTrigger>
          <SelectContent className="max-h-72">
            <SelectItem value={ALL_CHANNELS_VALUE}>全部渠道</SelectItem>
            {channels.map((channel) => (
              <SelectItem key={channel.id} value={channel.id}>{channel.name}</SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      <QueryState query={query} fallback={<TableSkeleton rows={4} cols={5} />}>
        {query.data?.deliveries.length ? (
          <>
            <DataTable
              label="发送历史"
              rows={query.data.deliveries}
              columns={[
                {
                  id: "time",
                  title: "时间",
                  cell: (delivery) => <RelativeTime value={delivery.sentAt || delivery.createdAt} clampFuture className="text-xs text-muted-foreground" />,
                },
                {
                  id: "event",
                  title: "事件",
                  cell: (delivery) => <span className="text-sm">{EVENT_LABELS.get(delivery.eventType) ?? delivery.eventType}</span>,
                },
                {
                  id: "channel",
                  title: "渠道",
                  cell: (delivery) => <code className="inline-code">{delivery.channelId}</code>,
                },
                {
                  id: "state",
                  title: "状态",
                  cell: (delivery) => {
                    const meta = DELIVERY_STATE_META[delivery.state] ?? { label: delivery.state, variant: "secondary" as const };
                    return <Badge variant={meta.variant}>{meta.label}</Badge>;
                  },
                },
                {
                  id: "attempts",
                  title: "尝试",
                  cell: (delivery) => <span className="text-sm text-muted-foreground">{delivery.attemptCount}</span>,
                },
                {
                  id: "error",
                  title: "错误",
                  cell: (delivery) =>
                    delivery.lastError ? (
                      <CopyableValue value={delivery.lastError} label="错误信息" head={16} tail={8} className="max-w-56" />
                    ) : (
                      <span className="text-muted-foreground">—</span>
                    ),
                },
              ]}
            />
            <Pager cursor={cursor} nextCursor={query.data.nextCursor} onPage={setCursor} />
          </>
        ) : (
          <Empty
            icon={<Send className="size-5" />}
            title="暂无发送记录"
            description="事件触发通知后，每次投递的结果都会在这里留痕。"
          />
        )}
      </QueryState>
    </section>
  );
}

export function NotificationsPage() {
  const client = useQueryClient();
  const [dialogOpen, setDialogOpen] = useState(false);
  const [editing, setEditing] = useState<NotificationChannel | undefined>(undefined);
  const [rowTestResult, setRowTestResult] = useState<{ channelName: string; ok: boolean; message: string } | null>(null);
  const channelsQuery = useRPC(NotificationService.method.listNotificationChannels, {});
  const workspacesQuery = useRPC(WorkspaceService.method.listWorkspaces, { limit: 100, cursor: "" });

  const removeChannel = async (channel: NotificationChannel) => {
    await platform.notifications.deleteNotificationChannel({ channelId: channel.id });
    await invalidateMethods(client, ["ListNotificationChannels", "ListNotificationDeliveries"]);
    toast.success("通知渠道已删除。");
  };

  const sendTest = async (channel: NotificationChannel) => {
    setRowTestResult(null);
    try {
      const response = await platform.notifications.testNotificationChannel({ channelId: channel.id, expectedRevision: channel.revision });
      const message = response.message || (response.ok ? "渠道可达。" : "请检查渠道配置。");
      setRowTestResult({ channelName: channel.name, ok: response.ok, message });
      if (response.ok) toast.success(`测试消息已发送：${message}`);
      else toast.error(`测试未通过：${message}`);
    } catch (reason) {
      const message = errorMessage(reason);
      setRowTestResult({ channelName: channel.name, ok: false, message });
      toast.error(message);
    }
  };

  const openCreate = () => {
    setEditing(undefined);
    setDialogOpen(true);
  };
  const openEdit = (channel: NotificationChannel) => {
    setEditing(channel);
    setDialogOpen(true);
  };

  const channels = channelsQuery.data?.channels ?? [];
  const columns: DisplayColumn<NotificationChannel>[] = [
    {
      id: "name",
      title: "名称",
      cell: (channel) => (
        <div className="space-y-0.5">
          <p className="text-sm font-medium">{channel.name}</p>
          <code className="text-[11px] text-muted-foreground">{channel.id}</code>
        </div>
      ),
    },
    {
      id: "type",
      title: "类型",
      cell: (channel) => <Badge variant="outline">{CHANNEL_TYPE_LABELS.get(channel.channelType) ?? channel.channelType}</Badge>,
    },
    {
      id: "status",
      title: "状态",
      cell: (channel) => (channel.enabled ? <Badge variant="success">已启用</Badge> : <Badge variant="secondary">已停用</Badge>),
    },
    {
      id: "scope",
      title: "生效范围",
      cell: (channel) => <span className="text-sm text-muted-foreground">{scopeSummary(channel)}</span>,
    },
    {
      id: "events",
      title: "订阅事件",
      cell: (channel) => (
        <div className="flex max-w-64 flex-wrap gap-1">
          {channel.events.map((event) => (
            <Badge key={event} variant="secondary">{EVENT_LABELS.get(event) ?? event}</Badge>
          ))}
        </div>
      ),
    },
    {
      id: "config",
      title: "配置摘要",
      cell: (channel) =>
        channel.configSummary ? (
          <CopyableValue value={channel.configSummary} label="配置摘要" truncate={false} className="max-w-64" />
        ) : (
          <span className="text-muted-foreground">—</span>
        ),
    },
    {
      id: "updated",
      title: "更新时间",
      cell: (channel) => <RelativeTime value={channel.updatedAt} clampFuture className="text-xs text-muted-foreground" />,
    },
    {
      id: "actions",
      title: "操作",
      className: "w-56",
      cell: (channel) => (
        <div className="flex flex-wrap items-center gap-1.5">
          <Button type="button" variant="outline" size="sm" onClick={() => openEdit(channel)}>
            编辑
          </Button>
          <Button type="button" variant="outline" size="sm" onClick={() => void sendTest(channel)}>
            发送测试
          </Button>
          <ConfirmAction
            label="删除"
            title="删除通知渠道"
            description={`删除后「${channel.name}」将不再接收任何事件通知，此操作不可撤销。`}
            destructive
            successToast="通知渠道已删除。"
            onConfirm={() => removeChannel(channel)}
          />
        </div>
      ),
    },
  ];

  return (
    <div className="stack">
      <Heading
        title="通知渠道"
        description="配置 Webhook、飞书、Slack、Discord、Telegram 或邮件渠道，订阅部署、构建与备份事件。"
        action={
          <Button type="button" onClick={openCreate}>
            <Plus aria-hidden="true" />
            新建通知渠道
          </Button>
        }
      />
      {rowTestResult && (
        <Notice tone={rowTestResult.ok ? "success" : "error"}>
          「{rowTestResult.channelName}」{rowTestResult.ok ? "测试通过" : "测试未通过"}：{rowTestResult.message}
        </Notice>
      )}
      <QueryState query={channelsQuery}>
        {channels.length ? (
          <>
            <section aria-label="通知渠道列表" className="flex items-center gap-2 text-sm text-muted-foreground">
              <BellRing className="size-4" aria-hidden="true" />
              共 {channels.length} 个渠道
            </section>
            <DataTable label="通知渠道" rows={channels} columns={columns} />
          </>
        ) : (
          <Empty
            icon={<BellRing className="size-5" />}
            title="还没有通知渠道"
            description="创建第一个通知渠道，在部署、构建或备份事件发生时第一时间收到消息。"
          >
            <Button type="button" onClick={openCreate}>
              <Plus aria-hidden="true" />
              新建通知渠道
            </Button>
          </Empty>
        )}
      </QueryState>
      <DeliveryHistory channels={channels} />
      <ChannelFormDialog
        open={dialogOpen}
        onOpenChange={setDialogOpen}
        channel={editing}
        workspaces={workspacesQuery.data?.workspaces ?? []}
      />
    </div>
  );
}
