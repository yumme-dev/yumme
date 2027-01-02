import { FileClock, X } from "lucide-react";
import { useState } from "react";
import { DataTable, Empty, Pager, QueryState } from "../components/console-kit";
import { Button } from "../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from "../components/ui/dialog";
import { Input } from "../components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../components/ui/select";
import { CopyableValue } from "../components/copyable-value";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusFromMeta } from "../components/status-badge";
import { AuditService } from "../gen/platform/v1/audit_pb";
import { useRPC } from "../lib/queries";
import { auditActionLabel, auditActionOptions, auditObjectTypeLabel, auditResultMeta } from "../lib/status";
import { Tooltip, TooltipContent, TooltipTrigger } from "../components/ui/tooltip";

const ALL_FILTER_VALUE = "__all__";

// 空对象或空串视为无元数据；解析失败时仍按原文展示。
function hasMetadata(metadataJson: string): boolean {
  if (!metadataJson.trim()) return false;
  try {
    const parsed: unknown = JSON.parse(metadataJson);
    return parsed !== null && typeof parsed === "object" && Object.keys(parsed as object).length > 0;
  } catch {
    return true;
  }
}
function prettyMetadata(metadataJson: string): string {
  try {
    return JSON.stringify(JSON.parse(metadataJson), null, 2);
  } catch {
    return metadataJson;
  }
}

// 非空审计元数据详情弹窗：格式化展示 JSON，便于核对变更前后与附加事实。
function AuditMetadataDialog({ metadataJson }: { metadataJson: string }) {
  const [open, setOpen] = useState(false);
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        <Button type="button" variant="ghost" size="sm" className="h-6 px-2 text-xs">
          详情
        </Button>
      </DialogTrigger>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>审计元数据</DialogTitle>
          <DialogDescription>该事件记录的附加结构化信息（只读）。</DialogDescription>
        </DialogHeader>
        <pre className="max-h-96 overflow-auto whitespace-pre-wrap break-all rounded-lg border bg-surface-subtle/60 p-3 font-mono text-xs leading-relaxed">
          {prettyMetadata(metadataJson)}
        </pre>
      </DialogContent>
    </Dialog>
  );
}

export function AuditEvents({
  workspaceId = "",
  cursor,
  onPage,
}: {
  workspaceId?: string;
  cursor: string;
  onPage: (cursor: string) => void;
}) {
  const [actor, setActor] = useState("");
  const [action, setAction] = useState("");
  const [result, setResult] = useState("");
  const [traceId, setTraceId] = useState("");

  const trimmedActor = actor.trim();
  const trimmedTraceId = traceId.trim();
  const hasFilters = Boolean(trimmedActor || action || result || trimmedTraceId);

  const resetCursor = () => {
    if (cursor) onPage("");
  };

  const clearFilters = () => {
    setActor("");
    setAction("");
    setResult("");
    setTraceId("");
    resetCursor();
  };

  const query = useRPC(AuditService.method.listAuditEvents, {
    workspaceId,
    limit: 24,
    cursor,
    actor: trimmedActor,
    action,
    result,
    traceId: trimmedTraceId,
  });
  const title = workspaceId ? "空间审计" : "全局审计";
  return (
    <div className="stack">
      <div>
        <h2 className="text-lg font-semibold">{title}</h2>
        <p className="mt-1 text-sm text-muted-foreground">
          {workspaceId ? "仅记录本空间内的业务与成员授权操作。" : "记录实例全量管理、身份安全与业务变更审计事实。"}
        </p>
      </div>
      <div className="grid gap-2 sm:grid-cols-2 lg:flex lg:flex-wrap lg:items-center" aria-label="审计筛选">
        <Input
          aria-label="按操作者筛选"
          placeholder="操作者（用户名或 ID）"
          value={actor}
          onChange={(event) => {
            setActor(event.target.value);
            resetCursor();
          }}
          className="h-9 lg:w-48"
        />
        <Select
          value={action || ALL_FILTER_VALUE}
          onValueChange={(value) => {
            setAction(value === ALL_FILTER_VALUE ? "" : value);
            resetCursor();
          }}
        >
          <SelectTrigger aria-label="按操作筛选" className="h-9 lg:w-52">
            <SelectValue placeholder="全部操作" />
          </SelectTrigger>
          <SelectContent className="max-h-72">
            <SelectItem value={ALL_FILTER_VALUE}>全部操作</SelectItem>
            {auditActionOptions.map((option) => (
              <SelectItem key={option.value} value={option.value}>
                {option.label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
        <Select
          value={result || ALL_FILTER_VALUE}
          onValueChange={(value) => {
            setResult(value === ALL_FILTER_VALUE ? "" : value);
            resetCursor();
          }}
        >
          <SelectTrigger aria-label="按结果筛选" className="h-9 lg:w-32">
            <SelectValue placeholder="全部结果" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value={ALL_FILTER_VALUE}>全部结果</SelectItem>
            <SelectItem value="SUCCESS">成功</SelectItem>
            <SelectItem value="OK">成功（历史）</SelectItem>
            <SelectItem value="DENIED">已拒绝（DENIED）</SelectItem>
            <SelectItem value="DENIED_PORT">端口无效被拒</SelectItem>
            <SelectItem value="DENIED_DEPLOYMENT">部署标识无效被拒</SelectItem>
            <SelectItem value="DENIED_SCOPE">缺少权限范围被拒</SelectItem>
            <SelectItem value="DENIED_CAPACITY">超出容量被拒</SelectItem>
            <SelectItem value="NOT_FOUND">目标不存在</SelectItem>
            <SelectItem value="FAILED">失败</SelectItem>
            <SelectItem value="ERROR">错误</SelectItem>
            <SelectItem value="DISCONNECTED">已断开</SelectItem>
          </SelectContent>
        </Select>
        <Input
          aria-label="按追踪 ID 筛选"
          placeholder="追踪 ID"
          value={traceId}
          onChange={(event) => {
            setTraceId(event.target.value);
            resetCursor();
          }}
          className="h-9 font-mono text-xs lg:w-52"
        />
        {hasFilters && (
          <Button type="button" variant="outline" size="sm" onClick={clearFilters} className="h-9 justify-center lg:w-auto">
            <X className="size-3.5" aria-hidden="true" />
            清空筛选
          </Button>
        )}
      </div>
      <QueryState query={query} fallback={<TableSkeleton rows={5} cols={5} />}>
        {query.data?.events.length ? (
          <>
            <DataTable
              label={title}
              rows={query.data.events}
              columns={[
                {
                  id: "time",
                  title: "时间",
                  cell: (event) => <RelativeTime value={event.createdAt} clampFuture className="text-xs text-muted-foreground" />,
                },
                {
                  id: "actor",
                  title: "操作者",
                  cell: (event) =>
                    event.actorUsername ? (
                      <Tooltip>
                        <TooltipTrigger asChild>
                          <span className="font-medium">{event.actorUsername}</span>
                        </TooltipTrigger>
                        <TooltipContent className="font-mono text-[11px]">ID: {event.actorId}</TooltipContent>
                      </Tooltip>
                    ) : (
                      <code className="inline-code">{event.actorId || "系统"}</code>
                    ),
                },
                {
                  id: "action",
                  title: "操作",
                  cell: (event) => (
                    <div>
                      <p className="text-sm font-medium">{auditActionLabel(event.action)}</p>
                      {auditActionLabel(event.action) !== event.action && (
                        <code className="text-[11px] text-muted-foreground">{event.action}</code>
                      )}
                    </div>
                  ),
                },
                {
                  id: "object",
                  title: "目标对象",
                  cell: (event) => (
                    <div className="space-y-0.5 text-xs">
                      <p>
                        <span className="text-muted-foreground">{auditObjectTypeLabel(event.objectType)}</span>{" "}
                        <code className="inline-code">{event.objectId}</code>
                      </p>
                      {!workspaceId && event.workspaceId && (
                        <p className="text-muted-foreground">空间 #{event.workspaceId}</p>
                      )}
                    </div>
                  ),
                },
                {
                  id: "result",
                  title: "结果",
                  cell: (event) => (
                    <div className="flex flex-wrap items-center gap-2">
                      <StatusFromMeta meta={auditResultMeta(event.result)} />
                      {hasMetadata(event.metadataJson) && <AuditMetadataDialog metadataJson={event.metadataJson} />}
                    </div>
                  ),
                },
                {
                  id: "trace",
                  title: "追踪 ID",
                  cell: (event) =>
                    event.traceId ? (
                      <CopyableValue value={event.traceId} label="追踪 ID" head={8} tail={4} />
                    ) : (
                      <span className="text-muted-foreground">—</span>
                    ),
                },
              ]}
            />
            <Pager cursor={cursor} nextCursor={query.data.nextCursor} onPage={onPage} />
          </>
        ) : (
          <Empty
            icon={<FileClock className="size-5" />}
            title={hasFilters ? "未找到符合条件的审计记录" : "暂无审计记录"}
            description={hasFilters ? "请调整筛选条件或清空筛选后重试。" : "关键管理与业务变更操作产生后会在这里实时留痕。"}
          >
            {hasFilters && (
              <Button type="button" variant="outline" size="sm" onClick={clearFilters}>
                清空筛选
              </Button>
            )}
          </Empty>
        )}
      </QueryState>
    </div>
  );
}
