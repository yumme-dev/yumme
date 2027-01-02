import { formatRelativeTime } from "../lib/format";
import { formatTime } from "../lib/platform";
import { cn } from "../lib/utils";
import { Tooltip, TooltipContent, TooltipTrigger } from "./ui/tooltip";

export function RelativeTime({
  value,
  fallback = "—",
  prefix,
  clampFuture = false,
  className,
}: {
  value?: string;
  fallback?: string;
  prefix?: string;
  clampFuture?: boolean;
  className?: string;
}) {
  if (!value || !Number.isFinite(Date.parse(value))) {
    return <span className={cn("tabular-nums text-muted-foreground", className)}>{fallback}</span>;
  }
  const exact = formatTime(value);
  const rel = formatRelativeTime(value, { clampFuture });
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <time dateTime={value} className={cn("whitespace-nowrap tabular-nums", className)}>
          {prefix ? `${prefix}${rel}` : rel}
        </time>
      </TooltipTrigger>
      <TooltipContent className="tabular-nums">{exact}</TooltipContent>
    </Tooltip>
  );
}

// Consistent worker heartbeat label shared across cluster-machines and system-status.
export function WorkerObservedAt({
  value,
  className = "mt-0.5 text-xs text-muted-foreground",
}: {
  value: string;
  className?: string;
}) {
  const rel = formatRelativeTime(value, { clampFuture: true });
  return (
    <p className={className}>
      {rel === "刚刚" ? (
        <>
          worker <RelativeTime value={value} clampFuture />上报
        </>
      ) : (
        <>
          worker 最近上报于 <RelativeTime value={value} clampFuture />
        </>
      )}
    </p>
  );
}
