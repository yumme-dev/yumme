import { useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { useForm } from "@tanstack/react-form";
import { useBlocker } from "@tanstack/react-router";
import { createColumnHelper, tableFeatures, useTable } from "@tanstack/react-table";
import { z } from "zod";
import { AlertCircle, AlertTriangle, ArrowRight, Check, CheckCircle2, Copy, Eye, EyeOff, Info, LoaderCircle } from "lucide-react";
import { toast } from "sonner";
import { Button } from "./ui/button";
import { Input } from "./ui/input";
import { Label } from "./ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";
import { Textarea } from "./ui/textarea";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "./ui/dialog";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "./ui/table";
import { errorMessage } from "../lib/platform";
import { cn } from "../lib/utils";

export function Notice({
  children,
  tone = "neutral",
  className,
}: {
  children: ReactNode;
  tone?: "neutral" | "error" | "success" | "warning" | "info";
  className?: string;
}) {
  const Icon =
    tone === "error"
      ? AlertCircle
      : tone === "success"
        ? CheckCircle2
        : tone === "warning"
          ? AlertTriangle
          : Info;
  return (
    <div
      role={tone === "error" ? "alert" : "status"}
      className={cn(
        "flex items-start gap-2.5 rounded-lg border px-3.5 py-2.5 text-sm leading-relaxed",
        tone === "error"
          ? "border-danger-border bg-danger-surface text-destructive"
          : tone === "success"
            ? "border-success-border bg-success-surface text-success"
            : tone === "warning"
              ? "border-warning-border bg-warning-surface text-warning"
              : tone === "info"
                ? "border-info-border bg-info-surface text-info"
                : "border-border bg-surface-subtle/70 text-muted-foreground",
        className,
      )}
    >
      <Icon className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <div className="min-w-0 flex-1">{children}</div>
    </div>
  );
}

export function Loading({ label = "正在加载…" }: { label?: string }) {
  return (
    <div role="status" className="flex min-h-36 items-center justify-center gap-2 text-sm text-muted-foreground">
      <LoaderCircle className="size-4 animate-spin" aria-hidden="true" />
      <span>{label}</span>
    </div>
  );
}

export function QueryState({
  query,
  children,
  empty,
  fallback,
}: {
  query: { isPending: boolean; error: unknown; refetch: () => unknown };
  children: ReactNode;
  empty?: boolean;
  fallback?: ReactNode;
}) {
  if (query.isPending) return fallback ?? <Loading />;
  if (query.error) {
    return (
      <div className="space-y-3">
        <Notice tone="error">{errorMessage(query.error)}</Notice>
        <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
          重新加载
        </Button>
      </div>
    );
  }
  if (empty) return <Notice>资源不存在或当前账户无权访问。</Notice>;
  return children;
}

export function Heading({
  title,
  description,
  action,
}: {
  title: string;
  description?: string;
  action?: ReactNode;
}) {
  return (
    <div className="page-heading">
      <div className="min-w-0">
        <h1 className="page-title">{title}</h1>
        {description && <p className="subtitle">{description}</p>}
      </div>
      {action && <div className="flex shrink-0 flex-wrap items-center gap-2">{action}</div>}
    </div>
  );
}

export function Empty({
  title,
  description,
  icon,
  children,
}: {
  title: string;
  description: string;
  icon?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <div className="rounded-lg border border-dashed bg-card px-6 py-12 text-center">
      {icon && (
        <div className="mx-auto mb-3 flex size-10 items-center justify-center rounded-lg border bg-surface-subtle text-muted-foreground">
          {icon}
        </div>
      )}
      <h2 className="text-base font-semibold tracking-tight">{title}</h2>
      <p className="mx-auto mt-1.5 max-w-lg text-sm leading-relaxed text-muted-foreground [text-wrap:balance]">
        {description}
      </p>
      {children && <div className="mt-5 flex flex-wrap justify-center gap-2">{children}</div>}
    </div>
  );
}

export type FieldGroup = { id?: string; title: string; description?: string; fields: FieldDefinition[] };
export type FieldDefinition = {
  name: string;
  label: string;
  value?: string;
  type?: string;
  placeholder?: string;
  hint?: string;
  autoComplete?: string;
  readOnly?: boolean;
  required?: boolean;
  options?: { value: string; label: string }[];
  schema?: z.ZodType<string>;
};
export const required = z.string().trim().min(1, "请填写此项");
// 统一命名规范（2026-10-26 设计）：小写字母开头，最长 30 位，无连续 --，不以 - 结尾。
export const resourceName = required.regex(
  /^[a-z](?:-?[a-z0-9]){0,29}$/,
  "使用小写字母开头的最长 30 位小写字母、数字或中划线（无连续中划线，不以中划线结尾）",
);
export const passwordSchema = z.string().refine((v) => {
  const length = new TextEncoder().encode(v).length;
  return length >= 12 && length <= 128;
}, "密码必须为 12～128 个字节");

// 所有业务表单共用 TanStack Form 生命周期，字段与提交校验由 Zod 执行。
export function DataForm({
  fields,
  groups,
  submitLabel = "保存更改",
  onSubmit,
  children,
  disabled = false,
  successMessage,
  toastSuccess,
  footer,
  submitFullWidth = false,
  hideSubmit = false,
  formId,
  onValuesChange,
  onCancel,
  cancelLabel = "取消",
  warnOnDirty = false,
}: {
  fields?: FieldDefinition[];
  groups?: FieldGroup[];
  submitLabel?: string;
  onSubmit: (values: Record<string, string>) => Promise<void>;
  children?: ReactNode;
  disabled?: boolean;
  successMessage?: string;
  toastSuccess?: string;
  footer?: ReactNode;
  submitFullWidth?: boolean;
  hideSubmit?: boolean;
  formId?: string;
  onValuesChange?: (name: string, value: string) => void;
  onCancel?: () => void;
  cancelLabel?: string;
  warnOnDirty?: boolean;
}) {
  const id = useId();
  const [error, setError] = useState("");
  const [success, setSuccess] = useState(false);
  const [isDirty, setIsDirty] = useState(false);
  const [visiblePasswords, setVisiblePasswords] = useState<Record<string, boolean>>({});
  const allFields = useMemo(() => (groups?.length ? groups.flatMap((group) => group.fields) : fields ?? []), [fields, groups]);
  const values = useMemo(() => Object.fromEntries(allFields.map((f) => [f.name, f.value ?? ""])), [allFields]);
  const formatIssueMessage = (field: FieldDefinition, message: string) => {
    if (message === "请填写此项") {
      return field.options ? `请选择${field.label}。` : `请填写${field.label}。`;
    }
    return message;
  };
  const validateValues = (vals: Record<string, string>) => {
    const schema = z.record(z.string(), z.string()).superRefine((next, context) => {
      for (const field of allFields) {
        const result = (field.schema ?? z.string()).safeParse(next[field.name]);
        if (!result.success) {
          for (const issue of result.error.issues) {
            context.addIssue({ code: "custom", path: [field.name], message: formatIssueMessage(field, issue.message) });
          }
        }
      }
      if (next.confirm !== undefined && next.confirm !== (next.newPassword ?? next.password)) {
        context.addIssue({ code: "custom", path: ["confirm"], message: "两次输入的密码不一致，请重新确认。" });
      }
    });
    return schema.safeParse(vals);
  };
  const schema = z.record(z.string(), z.string()).superRefine((vals, context) => {
    const result = validateValues(vals);
    if (!result.success) {
      for (const issue of result.error.issues) {
        context.addIssue({ code: "custom", path: issue.path, message: issue.message });
      }
    }
  });
  const form = useForm({
    defaultValues: values,
    validators: { onSubmit: schema },
    onSubmit: async ({ value }) => {
      setError("");
      setSuccess(false);
      try {
        await onSubmit(value);
        for (const field of allFields) if (field.type === "password") form.setFieldValue(field.name, "");
        setIsDirty(false);
        setSuccess(true);
        if (toastSuccess) toast.success(toastSuccess);
      } catch (reason) {
        setError(errorMessage(reason));
      }
    },
  });
  const shouldWarn = warnOnDirty && isDirty;
  const isPasswordVisible = (name: string) => visiblePasswords[name] === true;
  const validateSingleField = (name: string, nextValue: string) => {
    const def = allFields.find((item) => item.name === name);
    if (!def) return undefined;
    if (name === "confirm") {
      const target = form.getFieldValue("newPassword") ?? form.getFieldValue("password");
      if (target !== undefined && nextValue !== target) return "两次输入的密码不一致，请重新确认。";
    }
    if (!def.schema) return undefined;
    const parsed = def.schema.safeParse(nextValue);
    return parsed.success
      ? undefined
      : parsed.error.issues.map((issue) => formatIssueMessage(def, issue.message)).join("；");
  };
  const syncDirty = (changedName: string, nextValue: string) => {
    if (!warnOnDirty) return;
    const changed = allFields.some((item) => {
      const current = item.name === changedName ? nextValue : form.getFieldValue(item.name);
      return (current ?? "") !== (item.value ?? "");
    });
    setIsDirty(changed);
  };
  return (
    <form
      id={formId}
      className="space-y-5"
      noValidate
      onSubmit={(event) => {
        event.preventDefault();
        const element = event.currentTarget;
        if (form.state.isSubmitting) return;
        void form.handleSubmit().then(() => {
          if (form.state.isValid === false) {
            const firstInvalid = element.querySelector<HTMLElement>('[aria-invalid="true"]');
            firstInvalid?.focus();
          }
        });
      }}
    >
      {(() => {
        const renderField = (definition: FieldDefinition) => (
          <form.Field
            key={definition.name}
            name={definition.name}
            validators={{
              onBlur: ({ value }) => validateSingleField(definition.name, value),
            }}
          >
            {(field) => {
              const invalid = field.state.meta.errors.length > 0;
              const fieldID = `${id}-${definition.name}`;
              const isPassword = definition.type === "password";
              const revalidateAfterChange = (nextValue: string) => {
                if (field.state.meta.isTouched || field.state.meta.errors.length > 0) {
                  const nextError = validateSingleField(definition.name, nextValue);
                  form.setFieldMeta(definition.name, (prev) => ({
                    ...prev,
                    errorMap: {
                      ...prev.errorMap,
                      onBlur: nextError,
                      onSubmit: undefined,
                    },
                  }));
                }
                if (
                  (definition.name === "newPassword" || definition.name === "password") &&
                  (form.getFieldMeta("confirm")?.isTouched || form.getFieldMeta("confirm")?.errors.length)
                ) {
                  const confirmValue = form.getFieldValue("confirm");
                  const confirmError = confirmValue !== nextValue ? "两次输入的密码不一致，请重新确认。" : undefined;
                  form.setFieldMeta("confirm", (prev) => ({
                    ...prev,
                    errorMap: {
                      ...prev.errorMap,
                      onBlur: confirmError,
                      onSubmit: undefined,
                    },
                  }));
                }
              };
              const props = {
                id: fieldID,
                name: definition.name,
                value: field.state.value,
                disabled: disabled || definition.readOnly,
                placeholder: definition.placeholder,
                onBlur: field.handleBlur,
                onChange: (event: { target: { value: string } }) => {
                  const nextValue = event.target.value;
                  field.handleChange(nextValue);
                  revalidateAfterChange(nextValue);
                  setSuccess(false);
                  syncDirty(definition.name, nextValue);
                  onValuesChange?.(definition.name, nextValue);
                },
                "aria-invalid": invalid,
                "aria-describedby": invalid || definition.hint ? `${fieldID}-description` : undefined,
                "aria-required": definition.required === true,
              };
              return (
                <div className="min-w-0 space-y-1.5">
                  <div className="flex items-center">
                    <Label htmlFor={fieldID}>{definition.label}</Label>
                    {definition.required && (
                      <span aria-hidden="true" className="ml-0.5 text-sm leading-none text-destructive">
                        *
                      </span>
                    )}
                  </div>
                  {definition.options ? (
                    (() => {
                      const emptyOption = definition.options.find((option) => option.value === "");
                      const selectableOptions = definition.options.filter((option) => option.value !== "");
                      const placeholder = emptyOption?.label ?? definition.placeholder ?? "请选择…";
                      return (
                        <Select
                          value={field.state.value}
                          disabled={disabled || definition.readOnly}
                          onOpenChange={(open) => {
                            if (!open) field.handleBlur();
                          }}
                          onValueChange={(nextValue) => {
                            field.handleChange(nextValue);
                            field.handleBlur();
                            setSuccess(false);
                            syncDirty(definition.name, nextValue);
                            onValuesChange?.(definition.name, nextValue);
                          }}
                        >
                          <SelectTrigger
                            id={fieldID}
                            aria-invalid={invalid}
                            aria-describedby={invalid || definition.hint ? `${fieldID}-description` : undefined}
                            aria-required={definition.required === true}
                            onBlur={field.handleBlur}
                          >
                            <SelectValue placeholder={placeholder} />
                          </SelectTrigger>
                          <SelectContent>
                            {selectableOptions.map((option) => (
                              <SelectItem key={option.value} value={option.value}>
                                {option.label}
                              </SelectItem>
                            ))}
                          </SelectContent>
                        </Select>
                      );
                    })()
                  ) : definition.type === "textarea" ? (
                    <Textarea {...props} rows={3} />
                  ) : isPassword ? (
                    <div className="relative">
                      <Input
                        {...props}
                        type={isPasswordVisible(definition.name) ? "text" : "password"}
                        autoComplete={definition.autoComplete ?? "off"}
                        className="pr-10"
                      />
                      <Button
                        type="button"
                        variant="ghost"
                        size="icon"
                        disabled={disabled || definition.readOnly}
                        className="absolute right-0.5 top-1/2 size-8 -translate-y-1/2 text-muted-foreground hover:text-foreground"
                        aria-label={`${isPasswordVisible(definition.name) ? "隐藏" : "显示"}${definition.label}`}
                        onClick={() =>
                          setVisiblePasswords((prev) => ({ ...prev, [definition.name]: !prev[definition.name] }))
                        }
                      >
                        {isPasswordVisible(definition.name) ? (
                          <EyeOff className="size-4" aria-hidden="true" />
                        ) : (
                          <Eye className="size-4" aria-hidden="true" />
                        )}
                      </Button>
                    </div>
                  ) : (
                    <Input
                      {...props}
                      type={definition.type ?? "text"}
                      autoComplete={definition.autoComplete ?? "off"}
                    />
                  )}
                  {(invalid || definition.hint) && (
                    <div
                      id={`${fieldID}-description`}
                      role={invalid ? "alert" : undefined}
                      className={`text-xs leading-relaxed ${invalid ? "text-destructive" : "text-muted-foreground"}`}
                    >
                      {invalid
                        ? field.state.meta.errors
                            .map((err) =>
                              typeof err === "object" && err && "message" in err ? String(err.message) : String(err),
                            )
                            .join("；")
                        : definition.hint}
                    </div>
                  )}
                </div>
              );
            }}
          </form.Field>
        );
        const sections = groups?.length ? groups : fields?.length ? [{ title: "", fields }] : [];
        return sections.map((section, index) => (
          <section
            key={section.id || section.title || index}
            id={section.id}
            className={cn(index > 0 && "border-t pt-5", section.id && "scroll-mt-24")}
          >
            {section.title && <h3 className="text-[15px] font-semibold">{section.title}</h3>}
            {section.description && <p className="mt-1 text-xs leading-relaxed text-muted-foreground">{section.description}</p>}
            <div className={section.title ? "mt-4 space-y-4" : "space-y-4"}>{section.fields.map(renderField)}</div>
          </section>
        ));
      })()}
      {children}
      {error && <Notice tone="error">{error}</Notice>}
      {success && successMessage && <Notice tone="success">{successMessage}</Notice>}
      {!hideSubmit && (
        <div
          className={cn(
            "flex flex-wrap items-center gap-3 pt-1",
            submitFullWidth && "flex-col items-stretch",
            !submitFullWidth && onCancel && "justify-end",
          )}
        >
          {onCancel && (
            <Button type="button" variant="outline" disabled={disabled} onClick={onCancel}>
              {cancelLabel}
            </Button>
          )}
          <form.Subscribe selector={(state) => state.isSubmitting}>
            {(pending) => (
              <Button disabled={disabled || pending} type="submit" className={cn(submitFullWidth && "w-full")}>
                {pending ? (
                  <>
                    <LoaderCircle className="animate-spin" />
                    正在提交…
                  </>
                ) : (
                  submitLabel
                )}
              </Button>
            )}
          </form.Subscribe>
          {footer}
        </div>
      )}
      {warnOnDirty && <DirtyNavigationBlocker when={shouldWarn} />}
    </form>
  );
}

// Mounted only when warnOnDirty is opted in so isolated forms without a RouterProvider keep working.
function DirtyNavigationBlocker({ when }: { when: boolean }) {
  const navigationBlocker = useBlocker({
    shouldBlockFn: () => when,
    enableBeforeUnload: when,
    withResolver: true,
  });
  if (navigationBlocker.status !== "blocked") return null;
  return (
    <Dialog open onOpenChange={(open) => !open && navigationBlocker.reset?.()}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>离开当前页面？</DialogTitle>
          <DialogDescription>当前表单存在未保存的修改，离开后将丢失这些变更。</DialogDescription>
        </DialogHeader>
        <DialogFooter>
          <Button type="button" variant="outline" onClick={() => navigationBlocker.reset?.()}>
            留在此页
          </Button>
          <Button type="button" variant="destructive" onClick={() => navigationBlocker.proceed?.()}>
            放弃修改并离开
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

export function ConfirmAction({
  label,
  title,
  description,
  onConfirm,
  destructive = false,
  disabled = false,
  variant,
  size = "sm",
  confirmationText,
  confirmationLabel = "输入名称以确认",
  successToast,
}: {
  label: string;
  title?: string;
  description: string;
  onConfirm: () => Promise<void>;
  destructive?: boolean;
  disabled?: boolean;
  variant?: "default" | "destructive" | "outline" | "secondary" | "ghost";
  size?: "default" | "sm" | "lg" | "icon";
  confirmationText?: string;
  confirmationLabel?: string;
  successToast?: string;
}) {
  const confirmInputId = useId();
  const [open, setOpen] = useState(false);
  const [error, setError] = useState("");
  const [pending, setPending] = useState(false);
  const [confirmation, setConfirmation] = useState("");
  const [copiedWord, setCopiedWord] = useState(false);
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        if (!pending) {
          setOpen(next);
          setError("");
          setConfirmation("");
        }
      }}
    >
      <DialogTrigger asChild>
        <Button disabled={disabled} variant={variant ?? (destructive ? "destructive" : "outline")} size={size}>
          {label}
        </Button>
      </DialogTrigger>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <form
          className="space-y-4"
          onSubmit={(event) => {
            event.preventDefault();
            if (pending || (confirmationText !== undefined && confirmation !== confirmationText)) return;
            void (async () => {
              setPending(true);
              setError("");
              try {
                await onConfirm();
                setOpen(false);
                if (successToast) toast.success(successToast);
              } catch (reason) {
                setError(errorMessage(reason));
              } finally {
                setPending(false);
              }
            })();
          }}
        >
          <DialogHeader>
            <DialogTitle>{title ?? label}</DialogTitle>
            <DialogDescription>{description}</DialogDescription>
          </DialogHeader>
          {confirmationText && (
            <div className="space-y-2 text-sm">
              <div className="flex flex-wrap items-center gap-1.5">
                <Label htmlFor={confirmInputId}>
                  {confirmationLabel}（<code className="inline-code font-semibold text-foreground">{confirmationText}</code>）
                </Label>
                <Button
                  type="button"
                  variant="ghost"
                  size="icon"
                  className="size-6 shrink-0 text-muted-foreground hover:text-foreground"
                  aria-label="复制确认词"
                  title="复制确认词"
                  onClick={() => {
                    void navigator.clipboard?.writeText(confirmationText).then(() => {
                      setCopiedWord(true);
                      toast.success("已复制确认词");
                      window.setTimeout(() => setCopiedWord(false), 1500);
                    }).catch(() => {});
                  }}
                >
                  {copiedWord ? <Check className="size-3.5 text-success" aria-hidden="true" /> : <Copy className="size-3.5" aria-hidden="true" />}
                </Button>
              </div>
              <Input
                id={confirmInputId}
                value={confirmation}
                onChange={(event) => setConfirmation(event.target.value)}
                autoComplete="off"
                disabled={pending}
              />
            </div>
          )}
          {error && <Notice tone="error">{error}</Notice>}
          <DialogFooter>
            <Button type="button" variant="outline" disabled={pending} onClick={() => setOpen(false)}>
              取消
            </Button>
            <Button
              type="submit"
              variant={destructive ? "destructive" : "default"}
              disabled={pending || (confirmationText !== undefined && confirmation !== confirmationText)}
            >
              {pending ? (
                <>
                  <LoaderCircle className="animate-spin" />
                  正在处理…
                </>
              ) : (
                "确认"
              )}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

export function SecretOnce({
  value,
  title = "请立即保存",
  onDismiss,
  copySnippet,
  copySnippetLabel = "复制环境变量",
}: {
  value: string;
  title?: string;
  onDismiss: () => void;
  copySnippet?: string;
  copySnippetLabel?: string;
}) {
  const [copied, setCopied] = useState(false);
  const [copiedSnippet, setCopiedSnippet] = useState(false);
  const [copyError, setCopyError] = useState(false);
  return (
    <section
      className="space-y-3 rounded-lg border border-warning-border bg-warning-surface p-5"
      aria-label={title}
    >
      <h2 className="section-title">{title}</h2>
      <p className="text-sm text-warning">
        此内容只显示一次，离开或关闭后无法再次查看。请通过安全渠道保存或分享。
      </p>
      <code className="block break-all rounded-md border bg-card p-3 text-xs leading-relaxed">{value}</code>
      <div className="flex flex-wrap gap-2">
        <Button
          variant="outline"
          size="sm"
          onClick={async () => {
            try {
              await navigator.clipboard.writeText(value);
              setCopied(true);
              toast.success("已复制到剪贴板");
            } catch {
              setCopyError(true);
            }
          }}
        >
          {copied ? <Check className="text-success" /> : <Copy />}
          {copied ? "已复制" : "复制"}
        </Button>
        {copySnippet && (
          <Button
            variant="outline"
            size="sm"
            onClick={async () => {
              try {
                await navigator.clipboard.writeText(copySnippet);
                setCopiedSnippet(true);
                toast.success("已复制环境变量命令");
              } catch {
                setCopyError(true);
              }
            }}
          >
            {copiedSnippet ? <Check className="text-success" /> : <Copy />}
            {copiedSnippet ? "已复制" : copySnippetLabel}
          </Button>
        )}
        <Button variant="ghost" size="sm" onClick={onDismiss}>
          已保存，关闭
        </Button>
      </div>
      {copyError && (
        <p role="alert" className="text-sm text-destructive">
          无法访问剪贴板，请手动选中复制。
        </p>
      )}
    </section>
  );
}

// 仅当存在翻页历史或下一页游标时显示分页栏，消除单页数据底部的冗余噪音。
export function Pager({
  cursor,
  nextCursor,
  onPage,
}: {
  cursor: string;
  nextCursor?: string;
  onPage: (cursor: string) => void;
}) {
  if (!cursor && !nextCursor) return null;
  return (
    <div className="mt-4 flex flex-wrap items-center justify-between gap-3 text-xs text-muted-foreground">
      <span>按服务端游标分页，每页最多 24 条</span>
      <div className="flex gap-2">
        {cursor && (
          <Button variant="outline" size="sm" onClick={() => onPage("")}>
            返回首页
          </Button>
        )}
        <Button variant="outline" size="sm" disabled={!nextCursor} onClick={() => nextCursor && onPage(nextCursor)}>
          下一页
          <ArrowRight />
        </Button>
      </div>
    </div>
  );
}

const features = tableFeatures({});
export type DisplayColumn<T> = { id: string; title: string; cell: (row: T) => ReactNode; className?: string; headerClassName?: string };
export function DataTable<T extends object>({
  rows,
  columns,
  label,
}: {
  rows: T[];
  columns: DisplayColumn<T>[];
  label: string;
}) {
  const definitions = useMemo(() => {
    const helper = createColumnHelper<typeof features, T>();
    return helper.columns(
      columns.map((column) =>
        helper.display({
          id: column.id,
          header: column.title,
          cell: ({ row }) => column.cell(row.original),
        }),
      ),
    );
  }, [columns]);
  const table = useTable({ features, columns: definitions, data: rows });
  const scrollWrapRef = useRef<HTMLDivElement>(null);
  const [scrollEdges, setScrollEdges] = useState({ left: false, right: false });

  useEffect(() => {
    const scroller = scrollWrapRef.current?.firstElementChild as HTMLElement | null;
    if (!scroller) return;
    const update = () => {
      const left = scroller.scrollLeft > 2;
      const right = scroller.scrollLeft + scroller.clientWidth < scroller.scrollWidth - 2;
      setScrollEdges((prev) => (prev.left === left && prev.right === right ? prev : { left, right }));
    };
    update();
    scroller.addEventListener("scroll", update, { passive: true });
    const observer = typeof ResizeObserver !== "undefined" ? new ResizeObserver(update) : undefined;
    observer?.observe(scroller);
    window.addEventListener("resize", update);
    return () => {
      scroller.removeEventListener("scroll", update);
      observer?.disconnect();
      window.removeEventListener("resize", update);
    };
  }, [rows.length, columns.length]);

  return (
    <div className="relative min-w-0 overflow-hidden rounded-lg border bg-card shadow-[0_1px_2px_rgba(0,0,0,0.02)]">
      {scrollEdges.left && (
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-y-0 left-0 z-10 w-6 bg-gradient-to-r from-card to-transparent"
        />
      )}
      {scrollEdges.right && (
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-y-0 right-0 z-10 w-6 bg-gradient-to-l from-card to-transparent"
        />
      )}
      <div ref={scrollWrapRef} className="min-w-0">
        <Table aria-label={label}>
          <TableHeader>
            {table.getHeaderGroups().map((group) => (
              <TableRow key={group.id} className="hover:bg-transparent">
                {group.headers.map((header, index) => (
                  <TableHead key={header.id} className={cn("h-9 whitespace-nowrap px-4 text-xs font-medium", columns[index]?.headerClassName)}>
                    <table.FlexRender header={header} />
                  </TableHead>
                ))}
              </TableRow>
            ))}
          </TableHeader>
          <TableBody>
            {table.getRowModel().rows.map((row) => (
              <TableRow key={row.id}>
                {row.getAllCells().map((cell, index) => (
                  <TableCell className={cn("px-4 py-3 align-middle", columns[index]?.className)} key={cell.id}>
                    <table.FlexRender cell={cell} />
                  </TableCell>
                ))}
              </TableRow>
            ))}
          </TableBody>
        </Table>
      </div>
    </div>
  );
}
