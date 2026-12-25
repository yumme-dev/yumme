import { useEffect, useId, useMemo, useRef, useState } from "react";
import {
  AlertCircle,
  ArrowDown,
  ArrowDownToLine,
  Clock,
  Copy,
  Filter,
  LoaderCircle,
  Radio,
  Search,
  WrapText,
  X,
} from "lucide-react";
import { toast } from "sonner";
import { useApplication, useApplicationDeployment, useApplicationEnvironment } from "../pages/workspaces";
import { errorMessage, formatTime } from "../lib/platform";
import { decodeLogChunks, formatLogClock, usePrefersReducedMotion, useRuntimeLogs } from "../lib/runtime";
import { Button } from "./ui/button";
import { Badge } from "./ui/badge";
import { Input } from "./ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "./ui/popover";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";
import { Empty, Loading, Notice } from "./console-kit";

const ALL_FILTER_VALUE = "__all__";

function highlightText(text: string, term: string) {
  if (!term) return text;
  const escaped = term.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const parts = text.split(new RegExp(`(${escaped})`, "gi"));
  return parts.map((part, index) =>
    part.toLocaleLowerCase() === term ? (
      <mark key={index} className="rounded-xs bg-warning-surface px-0.5 text-foreground ring-1 ring-warning-border">
        {part}
      </mark>
    ) : (
      part
    ),
  );
}

// 应用运行日志：紧凑单行工具栏 + 关键词高亮 + 高级筛选 Popover + 实时跟随。
export function RuntimeLogsCard({ allowFollow }: { allowFollow: boolean }) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const [podUid, setPodUid] = useState("");
  const [container, setContainer] = useState("");
  const [showTime, setShowTime] = useState(true);
  const [wrapLines, setWrapLines] = useState(true);
  const [range, setRange] = useState({ releaseId: "", since: "", until: "" });
  const [draftRelease, setDraftRelease] = useState("");
  const [draftSince, setDraftSince] = useState("");
  const [draftUntil, setDraftUntil] = useState("");
  const [rangeError, setRangeError] = useState("");
  const [filterOpen, setFilterOpen] = useState(false);
  const [search, setSearch] = useState("");
  const [follow, setFollow] = useState(false);
  const releaseOptionsId = useId();
  const following = allowFollow && !range.until && follow;
  const query = useRuntimeLogs(
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      podUid,
      container,
      ...range,
    },
    { follow: following },
  );
  const chunks = useMemo(() => query.data?.pages.flatMap((page) => page.chunks) ?? [], [query.data]);
  const blocks = useMemo(() => decodeLogChunks(chunks), [chunks]);
  const searchTerm = search.trim().toLocaleLowerCase();
  const visibleBlocks = searchTerm
    ? blocks.filter((block) => block.text.toLocaleLowerCase().includes(searchTerm))
    : blocks;
  const podOptions = useMemo(() => [...new Set(chunks.map((chunk) => chunk.podUid).filter(Boolean))], [chunks]);
  const containerOptions = useMemo(() => [...new Set(chunks.map((chunk) => chunk.container).filter(Boolean))], [chunks]);
  const releaseOptions = useMemo(() => [...new Set(chunks.map((chunk) => chunk.releaseId).filter(Boolean))], [chunks]);
  const viewport = useRef<HTMLDivElement>(null);
  const reduced = usePrefersReducedMotion();
  const lastBlock = visibleBlocks.at(-1)?.id;
  const activeFilterCount = Number(!!range.releaseId) + Number(!!range.since) + Number(!!range.until);

  useEffect(() => {
    if (following && viewport.current) viewport.current.scrollTop = viewport.current.scrollHeight;
  }, [following, lastBlock]);

  function scrollToBottom() {
    const el = viewport.current;
    if (!el) return;
    if (typeof el.scrollTo === "function") el.scrollTo({ top: el.scrollHeight, behavior: reduced ? "auto" : "smooth" });
    else el.scrollTop = el.scrollHeight;
  }

  function applyQuickWindow(minutes: number) {
    const sinceIso = new Date(Date.now() - minutes * 60_000).toISOString();
    setRangeError("");
    setRange({ releaseId: draftRelease.trim(), since: sinceIso, until: "" });
    setDraftUntil("");
    setFilterOpen(false);
  }

  function applyFilters(event: React.FormEvent) {
    event.preventDefault();
    if (draftSince && draftUntil && draftSince > draftUntil) {
      setRangeError("结束时间须晚于或等于开始时间。");
      return;
    }
    setRangeError("");
    if (draftUntil) setFollow(false);
    setRange({
      releaseId: draftRelease.trim(),
      since: draftSince ? new Date(draftSince).toISOString() : "",
      until: draftUntil ? new Date(draftUntil).toISOString() : "",
    });
    setFilterOpen(false);
  }

  function clearFilters() {
    setDraftRelease("");
    setDraftSince("");
    setDraftUntil("");
    setRangeError("");
    setRange({ releaseId: "", since: "", until: "" });
    setFilterOpen(false);
  }

  async function copyLogs() {
    const text = visibleBlocks
      .map((block) => (showTime ? `${formatLogClock(block.createdAt)} ${block.text}` : block.text))
      .join("\n");
    if (!text) return;
    try {
      await navigator.clipboard.writeText(text);
      toast.success(`已复制 ${visibleBlocks.length} 条日志块`);
    } catch {
      toast.error("无法访问剪贴板");
    }
  }

  return (
    <section className="section space-y-4" aria-label="运行日志">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 className="section-title">运行日志</h3>
          <p className="mt-0.5 text-xs text-muted-foreground">来自 worker 上报的容器 stdout/stderr 真实日志流。</p>
        </div>
        <div className="flex flex-wrap items-center gap-1.5">
          {allowFollow && !range.until && (
            <Button
              variant={following ? "default" : "outline"}
              size="sm"
              className="h-8 gap-1.5"
              onClick={() => setFollow(!follow)}
            >
              <Radio className={`size-3.5 ${following ? "motion-safe:animate-pulse" : ""}`} />
              {following ? "正在跟随（停止）" : "跟随日志"}
            </Button>
          )}
          <Button
            type="button"
            variant={showTime ? "secondary" : "outline"}
            size="sm"
            className="h-8 gap-1.5"
            aria-pressed={showTime}
            onClick={() => setShowTime((v) => !v)}
          >
            <Clock className="size-3.5" />
            时间戳
          </Button>
          <Button
            type="button"
            variant={wrapLines ? "secondary" : "outline"}
            size="sm"
            className="h-8 gap-1.5"
            aria-pressed={wrapLines}
            onClick={() => setWrapLines((v) => !v)}
          >
            <WrapText className="size-3.5" />
            换行
          </Button>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-8 gap-1.5"
            disabled={visibleBlocks.length === 0}
            onClick={() => void copyLogs()}
          >
            <Copy className="size-3.5" />
            复制
          </Button>
        </div>
      </div>

      {/* 单行紧凑筛选工具栏 */}
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-0 flex-1 sm:max-w-xs">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
          <Input
            type="search"
            aria-label="查找已加载日志"
            placeholder="在已加载日志中查找关键词…"
            value={search}
            onChange={(event) => setSearch(event.target.value)}
            className="h-8 pl-8 pr-8 text-xs [&::-webkit-search-cancel-button]:hidden"
          />
          {search && (
            <button
              type="button"
              aria-label="清空日志搜索"
              onClick={() => setSearch("")}
              className="absolute right-2 top-1/2 flex size-5 -translate-y-1/2 items-center justify-center rounded-sm text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
            >
              <X className="size-3.5" />
            </button>
          )}
        </div>
        {podOptions.length > 0 && (
          <Select value={podUid || ALL_FILTER_VALUE} onValueChange={(next) => setPodUid(next === ALL_FILTER_VALUE ? "" : next)}>
            <SelectTrigger aria-label="按 Pod 过滤" className="h-8 w-auto min-w-[8rem] max-w-[14rem] text-xs">
              <SelectValue placeholder="全部 Pod" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_FILTER_VALUE}>全部 Pod</SelectItem>
              {podOptions.map((value) => (
                <SelectItem key={value} value={value}>
                  {value}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
        {containerOptions.length > 0 && (
          <Select
            value={container || ALL_FILTER_VALUE}
            onValueChange={(next) => setContainer(next === ALL_FILTER_VALUE ? "" : next)}
          >
            <SelectTrigger aria-label="按容器过滤" className="h-8 w-auto min-w-[8rem] max-w-[14rem] text-xs">
              <SelectValue placeholder="全部容器" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_FILTER_VALUE}>全部容器</SelectItem>
              {containerOptions.map((value) => (
                <SelectItem key={value} value={value}>
                  {value}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
        <Popover open={filterOpen} onOpenChange={setFilterOpen}>
          <PopoverTrigger asChild>
            <Button variant="outline" size="sm" className="h-8 gap-1.5">
              <Filter className="size-3.5" />
              时间与发布筛选
              {activeFilterCount > 0 && (
                <Badge variant="info" className="px-1.5 py-0 text-[10px]">
                  {activeFilterCount}
                </Badge>
              )}
            </Button>
          </PopoverTrigger>
          <PopoverContent align="start" className="w-80 space-y-4">
            <div className="space-y-1.5">
              <p className="text-xs font-medium text-muted-foreground">快捷时间范围</p>
              <div className="flex flex-wrap gap-1.5">
                {[
                  { label: "近 15 分钟", min: 15 },
                  { label: "近 1 小时", min: 60 },
                  { label: "近 6 小时", min: 360 },
                ].map((preset) => (
                  <Button
                    key={preset.min}
                    type="button"
                    variant="outline"
                    size="sm"
                    className="h-7 px-2 text-xs"
                    onClick={() => applyQuickWindow(preset.min)}
                  >
                    {preset.label}
                  </Button>
                ))}
              </div>
            </div>
            <form className="space-y-3 border-t pt-3" onSubmit={applyFilters}>
              <label className="block space-y-1 text-xs">
                <span className="font-medium">发布 ID</span>
                <Input
                  name="releaseId"
                  list={releaseOptionsId}
                  maxLength={128}
                  placeholder="全部发布"
                  value={draftRelease}
                  onChange={(e) => setDraftRelease(e.target.value)}
                  className="h-8 text-xs"
                />
              </label>
              <datalist id={releaseOptionsId}>
                {releaseOptions.map((id) => (
                  <option key={id} value={id} />
                ))}
              </datalist>
              <label className="block space-y-1 text-xs">
                <span className="font-medium">开始时间</span>
                <Input
                  type="datetime-local"
                  name="since"
                  value={draftSince}
                  onChange={(e) => setDraftSince(e.target.value)}
                  className="h-8 text-xs"
                />
              </label>
              <label className="block space-y-1 text-xs">
                <span className="font-medium">结束时间</span>
                <Input
                  type="datetime-local"
                  name="until"
                  value={draftUntil}
                  onChange={(e) => setDraftUntil(e.target.value)}
                  className="h-8 text-xs"
                />
              </label>
              {rangeError && <Notice tone="error">{rangeError}</Notice>}
              <div className="flex justify-between gap-2 pt-1">
                <Button type="button" variant="ghost" size="sm" onClick={clearFilters}>
                  重置
                </Button>
                <Button type="submit" size="sm">
                  应用筛选
                </Button>
              </div>
            </form>
          </PopoverContent>
        </Popover>
        {activeFilterCount > 0 && (
          <Button type="button" variant="ghost" size="sm" className="h-8 text-xs text-muted-foreground" onClick={clearFilters}>
            清空筛选
          </Button>
        )}
      </div>

      {query.followError && <Notice tone="error">暂时无法跟随日志，系统将继续尝试。</Notice>}

      <div>
        {query.isPending ? (
          <Loading label="正在加载运行日志…" />
        ) : query.error ? (
          <div className="space-y-3">
            <Notice tone="error">
              <span className="flex items-start gap-2">
                <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
                读取运行日志失败：{errorMessage(query.error)}
              </span>
            </Notice>
            <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
              重新加载
            </Button>
          </div>
        ) : blocks.length === 0 ? (
          <Empty
            title="暂无运行日志"
            description={
              range.releaseId || range.since || range.until || podUid || container
                ? "当前筛选条件下没有已上报的日志。"
                : "此应用当前没有已保留的运行日志。"
            }
          />
        ) : (
          <>
            {searchTerm && visibleBlocks.length === 0 && (
              <p className="mb-3 text-sm text-muted-foreground">已加载日志中没有匹配内容。</p>
            )}
            <div
              ref={viewport}
              role="log"
              aria-label="应用运行日志"
              className="max-h-[480px] min-h-[260px] overflow-auto rounded-lg border bg-log-surface p-3.5 font-mono text-xs leading-relaxed"
            >
              {visibleBlocks.map((block) => (
                <div key={block.id} className="flex gap-3 border-b border-border/50 py-1.5 last:border-b-0 last:pb-0">
                  {showTime && (
                    <time
                      dateTime={block.createdAt}
                      title={formatTime(block.createdAt)}
                      className="w-[4.5rem] shrink-0 select-none tabular-nums text-muted-foreground"
                    >
                      {formatLogClock(block.createdAt)}
                    </time>
                  )}
                  <div className="min-w-0 flex-1 space-y-1">
                    <p className={wrapLines ? "whitespace-pre-wrap break-words" : "whitespace-pre"}>
                      {highlightText(block.text, searchTerm)}
                    </p>
                    {(block.truncated || block.restartCount > 0) && (
                      <p className="flex flex-wrap gap-2 text-[11px] text-muted-foreground">
                        {block.restartCount > 0 && <Badge variant="warning">容器已重启 {block.restartCount} 次</Badge>}
                        {block.truncated && <span className="text-warning">该块超长已被截断</span>}
                      </p>
                    )}
                  </div>
                </div>
              ))}
            </div>
            <div className="mt-3 flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground">
              <span className="tabular-nums">
                已显示 {visibleBlocks.length} 个日志块
                {searchTerm ? `（已加载 ${blocks.length} 个）` : ""}
                {query.hasNextPage ? "，服务端还有更多。" : "，已到保留窗口最新。"}
              </span>
              <div className="flex flex-wrap gap-2">
                <Button variant="outline" size="sm" aria-label="滚动到日志底部" onClick={scrollToBottom}>
                  <ArrowDownToLine />
                  滚动到底部
                </Button>
                {query.hasNextPage && !following && (
                  <Button
                    variant="outline"
                    size="sm"
                    disabled={query.isFetchingNextPage}
                    onClick={() => void query.fetchNextPage()}
                  >
                    {query.isFetchingNextPage ? (
                      <>
                        <LoaderCircle className="animate-spin" />
                        正在加载…
                      </>
                    ) : (
                      <>
                        <ArrowDown />
                        加载更新的日志
                      </>
                    )}
                  </Button>
                )}
              </div>
            </div>
          </>
        )}
      </div>
    </section>
  );
}
