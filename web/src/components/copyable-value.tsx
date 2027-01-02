import { useState } from "react";
import { Check, Copy } from "lucide-react";
import { toast } from "sonner";
import { shortValue } from "../lib/format";
import { cn } from "../lib/utils";
import { Tooltip, TooltipContent, TooltipTrigger } from "./ui/tooltip";

// Icon-only copy trigger for values that are already visibly rendered beside it.
export function CopyIconButton({
  value,
  label = "内容",
  className,
}: {
  value: string;
  label?: string;
  className?: string;
}) {
  const [copied, setCopied] = useState(false);

  async function copy() {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      toast.success(`已复制${label}`);
      window.setTimeout(() => setCopied(false), 1600);
    } catch {
      toast.error("无法访问剪贴板，请手动选中复制");
    }
  }

  return (
    <button
      type="button"
      aria-label={`复制${label}`}
      onClick={(event) => {
        event.stopPropagation();
        void copy();
      }}
      className={cn(
        "inline-flex size-6 shrink-0 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-accent hover:text-foreground",
        className,
      )}
    >
      {copied ? <Check className="size-3.5 text-success" aria-hidden="true" /> : <Copy className="size-3.5" aria-hidden="true" />}
    </button>
  );
}

export function CopyableValue({
  value,
  display,
  label = "内容",
  truncate = true,
  head = 12,
  tail = 6,
  mono = true,
  className,
}: {
  value: string;
  display?: string;
  label?: string;
  truncate?: boolean;
  head?: number;
  tail?: number;
  mono?: boolean;
  className?: string;
}) {
  if (!value) return <span className="text-muted-foreground">—</span>;
  const shown = display ?? (truncate ? shortValue(value, head, tail) : value);

  return (
    <span className={cn("inline-flex max-w-full items-center gap-1 align-middle", className)}>
      <Tooltip>
        <TooltipTrigger asChild>
          <code className={cn("inline-code truncate", !mono && "font-sans")}>{shown}</code>
        </TooltipTrigger>
        <TooltipContent className="break-all font-mono text-[11px]">{value}</TooltipContent>
      </Tooltip>
      <CopyIconButton value={value} label={label} />
    </span>
  );
}

// 独立的轻量复制按钮，适用于整段命令或 JSON 代码块，避免出现文字与图标并列冗余。
export function CopyButton({
  value,
  label = "内容",
  text = "复制",
  className,
}: {
  value: string;
  label?: string;
  text?: string;
  className?: string;
}) {
  const [copied, setCopied] = useState(false);

  async function copy() {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      toast.success(`已复制${label}`);
      window.setTimeout(() => setCopied(false), 1600);
    } catch {
      toast.error("无法访问剪贴板，请手动选中复制");
    }
  }

  return (
    <button
      type="button"
      aria-label={`复制${label}`}
      onClick={(event) => {
        event.stopPropagation();
        void copy();
      }}
      className={cn(
        "inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md border bg-card px-2.5 text-xs font-medium text-muted-foreground transition-colors hover:bg-accent hover:text-foreground",
        className,
      )}
    >
      {copied ? <Check className="size-3.5 text-success" aria-hidden="true" /> : <Copy className="size-3.5" aria-hidden="true" />}
      <span>{copied ? "已复制" : text}</span>
    </button>
  );
}
