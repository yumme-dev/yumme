import { useEffect, useMemo, useRef, useState } from "react";
import {
  AlertCircle,
  ArrowDownToLine,
  Clock,
  Copy,
  History,
  Radio,
  RefreshCw,
  Search,
  WrapText,
  X,
} from "lucide-react";
import { toast } from "sonner";
import type { RuntimePod } from "../gen/platform/v1/deployment_pb";
import { useApplication, useApplicationDeployment, useApplicationEnvironment } from "../pages/workspaces";
import { can, errorMessage, formatTime } from "../lib/platform";
import {
  formatLogClock,
  parseRuntimeLogLines,
  runtimeLogDefaultTailLines,
  runtimeLogTailLineOptions,
  usePrefersReducedMotion,
  useRuntimeLogs,
} from "../lib/runtime";
import { Button } from "./ui/button";
import { Input } from "./ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";
import { Empty, Loading, Notice } from "./console-kit";
import { PodContextBar } from "./runtime-pods";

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

function formatPodHint(pod: RuntimePod): string {
  const state = pod.ready ? "就绪" : pod.phase || "未就绪";
  return pod.restartCount > 0 ? `${state} · 重启 ${pod.restartCount} 次` : state;
}

// On-demand container runtime logs fetched directly from cluster pods/log.
// `selectedPod`/`onSelectPod` form a controlled/uncontrolled hybrid: when the page owns the
// pod selection (shared with Terminal and the upper pod table), the card follows the prop and
// reports changes back; when `livePods` is supplied, it renders the shared PodContextBar.
export function RuntimeLogsCard({
  allowFollow,
  selectedPod,
  onSelectPod,
  livePods,
  podColorMap,
  onOpenEvents,
  onOpenDetail,
  onSwitchToTerminal,
}: {
  allowFollow: boolean;
  selectedPod?: string;
  onSelectPod?: (name: string) => void;
  livePods?: readonly RuntimePod[];
  podColorMap?: ReadonlyMap<string, string>;
  onOpenEvents?: (pod: RuntimePod) => void;
  onOpenDetail?: (pod: RuntimePod) => void;
  onSwitchToTerminal?: (podName: string) => void;
}) {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const [localPodName, setLocalPodName] = useState("");
  const podName = selectedPod !== undefined ? selectedPod : localPodName;
  function choosePod(name: string) {
    if (onSelectPod) onSelectPod(name);
    else setLocalPodName(name);
  }
  const [tailLines, setTailLines] = useState<number>(runtimeLogDefaultTailLines);
  const [previous, setPrevious] = useState(false);
  const [showTime, setShowTime] = useState(true);
  const [wrapLines, setWrapLines] = useState(true);
  const [levelFilter, setLevelFilter] = useState<"ALL" | "ERROR" | "WARN">("ALL");
  const [search, setSearch] = useState("");
  const [follow, setFollow] = useState(false);
  const [followPaused, setFollowPaused] = useState(false);
  const following = allowFollow && follow;
  const activeAutoScroll = following && !followPaused;

  const query = useRuntimeLogs(
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      podName,
      container: "",
      tailLines,
      sinceSeconds: 0,
      previous,
    },
    { follow: following },
  );

  // Merge rich live pods with any pods returned by GetRuntimeLogs so IP/node/status stay populated.
  const pods = useMemo(() => {
    const queryPods = query.data?.pods ?? [];
    if (!livePods || livePods.length === 0) return queryPods;
    const byName = new Map<string, RuntimePod>();
    for (const pod of livePods) {
      if (pod.name) byName.set(pod.name, pod);
    }
    for (const pod of queryPods) {
      if (pod.name && !byName.has(pod.name)) byName.set(pod.name, pod);
    }
    return [...byName.values()];
  }, [livePods, query.data?.pods]);
  const showContextBar = Boolean(livePods) && pods.length > 0;
  const activePodName = podName || query.data?.podName || pods[0]?.name || "";
  const lines = useMemo(
    () => (query.data?.content ? parseRuntimeLogLines(query.data.content) : []),
    [query.data?.content],
  );
  const searchTerm = search.trim().toLocaleLowerCase();
  const visibleLines = useMemo(() => {
    const levelPattern =
      levelFilter === "ERROR"
        ? /\b(error|err|fatal|panic|crit|critical)\b/i
        : levelFilter === "WARN"
          ? /\b(warn|warning)\b/i
          : null;
    return lines.filter((line) => {
      if (levelPattern && !levelPattern.test(line.text)) return false;
      if (searchTerm && !line.text.toLocaleLowerCase().includes(searchTerm)) return false;
      return true;
    });
  }, [lines, searchTerm, levelFilter]);

  const viewport = useRef<HTMLDivElement>(null);
  const reduced = usePrefersReducedMotion();
  const lastLineKey = `${lines.length}:${lines.at(-1)?.timestamp ?? ""}:${lines.at(-1)?.text ?? ""}`;

  useEffect(() => {
    if (activeAutoScroll && viewport.current) viewport.current.scrollTop = viewport.current.scrollHeight;
  }, [activeAutoScroll, lastLineKey]);

  function handleViewportScroll() {
    if (!following) return;
    const el = viewport.current;
    if (!el) return;
    // Pause auto-scroll once the operator scrolls away from the bottom to inspect older lines.
    const distanceFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    setFollowPaused(distanceFromBottom > 48);
  }

  function scrollToBottom() {
    const el = viewport.current;
    if (el) {
      if (typeof el.scrollTo === "function") el.scrollTo({ top: el.scrollHeight, behavior: reduced ? "auto" : "smooth" });
      else el.scrollTop = el.scrollHeight;
    }
    if (followPaused) setFollowPaused(false);
  }

  async function copyLogs() {
    const text = visibleLines
      .map((line) => (showTime && line.timestamp ? `${formatLogClock(line.timestamp)} ${line.text}` : line.text))
      .join("\n");
    if (!text) return;
    try {
      await navigator.clipboard.writeText(text);
      toast.success(`已复制 ${visibleLines.length} 行日志`);
    } catch {
      toast.error("无法访问剪贴板");
    }
  }

  return (
    <section className="section space-y-4" aria-label="运行日志">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="min-w-0">
          <h3 className="section-title">运行日志</h3>
          <p className="mt-0.5 text-xs text-muted-foreground">实时直连集群读取运行中容器的 stdout/stderr 日志（K8s pods/log）。</p>
        </div>
        <div className="flex flex-wrap items-center gap-1.5">
          {allowFollow && (
            <Button
              type="button"
              variant={following ? "default" : "outline"}
              size="sm"
              className="h-7 gap-1 px-2.5 text-xs"
              onClick={() => {
                setFollow((v) => {
                  if (v) setFollowPaused(false);
                  return !v;
                });
              }}
            >
              <Radio className={`size-3.5 ${following && !followPaused ? "motion-safe:animate-pulse" : ""}`} />
              {following ? (followPaused ? "跟随已暂停（停止）" : "正在跟随（停止）") : "跟随日志"}
            </Button>
          )}
          <Button
            type="button"
            variant={previous ? "secondary" : "outline"}
            size="sm"
            className="h-7 gap-1 px-2.5 text-xs"
            aria-pressed={previous}
            onClick={() => setPrevious((v) => !v)}
          >
            <History className="size-3.5" />
            上次重启
          </Button>
          <Button
            type="button"
            variant="outline"
            size="sm"
            className="h-7 gap-1 px-2.5 text-xs"
            disabled={query.isFetching}
            onClick={() => void query.refetch()}
          >
            <RefreshCw className={`size-3.5 ${query.isFetching && !query.isPending ? "motion-safe:animate-spin" : ""}`} />
            刷新
          </Button>
          <Button
            type="button"
            variant={showTime ? "secondary" : "outline"}
            size="sm"
            className="h-7 gap-1 px-2.5 text-xs"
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
            className="h-7 gap-1 px-2.5 text-xs"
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
            className="h-7 gap-1 px-2.5 text-xs"
            disabled={visibleLines.length === 0}
            onClick={() => void copyLogs()}
          >
            <Copy className="size-3.5" />
            复制
          </Button>
        </div>
      </div>

      {showContextBar && (
        <PodContextBar
          mode="logs"
          pods={pods}
          selectedPodName={activePodName}
          podColorMap={podColorMap}
          canReadLogs={can(app, "logs:read")}
          canExec={can(app, "runtime:write")}
          selectorLabel="选择 Pod"
          onSelectPod={choosePod}
          onOpenEvents={onOpenEvents}
          onOpenDetail={onOpenDetail}
          onCrossSwitch={onSwitchToTerminal}
        />
      )}

      {/* Compact filter toolbar: search, level chips, optional standalone pod selector, and tail-line selector */}
      <div className="flex flex-wrap items-center gap-2">
        <div className="relative min-w-0 flex-1 sm:max-w-xs">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
          <Input
            type="search"
            aria-label="查找已加载日志"
            placeholder="在当前日志中查找关键词…"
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
        <div
          role="group"
          aria-label="日志级别过滤"
          className="inline-flex h-8 items-center gap-0.5 rounded-md border bg-muted p-0.5 text-xs"
        >
          {(
            [
              { value: "ALL", label: "全部" },
              { value: "ERROR", label: "Error" },
              { value: "WARN", label: "Warn" },
            ] as const
          ).map((item) => {
            const active = levelFilter === item.value;
            return (
              <button
                key={item.value}
                type="button"
                aria-pressed={active}
                onClick={() => setLevelFilter(item.value)}
                className={`h-full rounded-[5px] px-2.5 font-medium transition-colors ${
                  active
                    ? item.value === "ERROR"
                      ? "bg-card text-destructive shadow-xs"
                      : item.value === "WARN"
                        ? "bg-card text-warning shadow-xs"
                        : "bg-card text-foreground shadow-xs"
                    : "text-muted-foreground hover:text-foreground"
                }`}
              >
                {item.label}
              </button>
            );
          })}
        </div>
        {!showContextBar && pods.length > 0 && (
          <Select value={activePodName} onValueChange={choosePod}>
            <SelectTrigger aria-label="选择 Pod" className="h-8 w-auto min-w-[10rem] max-w-[20rem] text-xs">
              <SelectValue placeholder="选择 Pod" />
            </SelectTrigger>
            <SelectContent>
              {pods.map((pod) => (
                <SelectItem key={pod.name} value={pod.name}>
                  {`${pod.name} (${formatPodHint(pod)})`}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
        <Select value={String(tailLines)} onValueChange={(next) => setTailLines(Number(next))}>
          <SelectTrigger aria-label="日志行数" className="h-8 w-auto min-w-[6.5rem] text-xs">
            <SelectValue placeholder="200 行" />
          </SelectTrigger>
          <SelectContent>
            {runtimeLogTailLineOptions.map((count) => (
              <SelectItem key={count} value={String(count)}>
                {count} 行
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>

      {query.data?.truncated && (
        <Notice tone="warning">日志超过单次 256 KiB 上限，已截断尾部；可减少行数或按 Pod 过滤。</Notice>
      )}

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
            <Button type="button" variant="outline" size="sm" onClick={() => void query.refetch()}>
              重新加载
            </Button>
          </div>
        ) : pods.length === 0 && lines.length === 0 ? (
          <Empty title="暂无运行日志" description="当前部署暂无运行中的 Pod。" />
        ) : lines.length === 0 ? (
          <Empty
            title="暂无运行日志"
            description={previous ? "当前容器尚无上次重启的日志记录。" : "当前容器暂无日志输出。"}
          />
        ) : (
          <>
            {(searchTerm || levelFilter !== "ALL") && visibleLines.length === 0 && (
              <div className="mb-3 flex flex-wrap items-center gap-2 text-sm text-muted-foreground">
                <span>当前已加载 {lines.length} 行中没有匹配内容。</span>
                {tailLines < 1000 && (
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    className="h-7 text-xs"
                    onClick={() => setTailLines(tailLines < 500 ? 500 : 1000)}
                  >
                    扩大到 {tailLines < 500 ? "500" : "1000"} 行
                  </Button>
                )}
                {levelFilter !== "ALL" && (
                  <Button
                    type="button"
                    variant="ghost"
                    size="sm"
                    className="h-7 text-xs"
                    onClick={() => setLevelFilter("ALL")}
                  >
                    重置级别
                  </Button>
                )}
              </div>
            )}
            <div
              ref={viewport}
              role="log"
              aria-label="应用运行日志"
              onScroll={handleViewportScroll}
              className="max-h-[480px] min-h-[260px] overflow-auto rounded-lg border bg-log-surface p-3.5 font-mono text-xs leading-relaxed"
            >
              {visibleLines.map((line, index) => (
                <div key={`${index}:${line.timestamp}`} className="flex gap-3 py-0.5">
                  {showTime && line.timestamp && (
                    <time
                      dateTime={line.timestamp}
                      title={formatTime(line.timestamp)}
                      className="w-[4.5rem] shrink-0 select-none tabular-nums text-muted-foreground"
                    >
                      {formatLogClock(line.timestamp)}
                    </time>
                  )}
                  <p className={`min-w-0 flex-1 ${wrapLines ? "whitespace-pre-wrap break-words" : "whitespace-pre"}`}>
                    {highlightText(line.text, searchTerm)}
                  </p>
                </div>
              ))}
            </div>
            <div className="mt-3 flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground">
              <span className="tabular-nums">
                已显示 {visibleLines.length} 行
                {searchTerm || levelFilter !== "ALL" ? `（共 ${lines.length} 行）` : ""}
                {query.data?.podName ? ` · Pod: ${query.data.podName}` : ""}
                {query.data?.container ? ` · 容器: ${query.data.container}` : ""}
              </span>
              <Button
                type="button"
                variant={followPaused ? "default" : "outline"}
                size="sm"
                aria-label={followPaused ? "回到底部并恢复跟随" : "滚动到日志底部"}
                onClick={scrollToBottom}
              >
                <ArrowDownToLine />
                {followPaused ? "回到底部并恢复跟随" : "滚动到底部"}
              </Button>
            </div>
          </>
        )}
      </div>
    </section>
  );
}
