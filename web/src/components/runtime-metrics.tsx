import { useId, useState } from "react";
import { AlertCircle, RefreshCw } from "lucide-react";
import { Area, AreaChart, CartesianGrid, ReferenceLine, XAxis, YAxis } from "recharts";
import { RuntimeConfigService } from "../gen/platform/v1/runtime_config_pb";
import { useApplication, useApplicationDeployment, useApplicationEnvironment } from "../pages/workspaces";
import { can, errorMessage } from "../lib/platform";
import { useRPC } from "../lib/queries";
import {
  buildMetricSeries,
  formatMib,
  formatMetricClock,
  formatMilliCores,
  metricWindows,
  usePrefersReducedMotion,
  useRuntimeMetrics,
  type MetricPoint,
} from "../lib/runtime";
import { ChartContainer, ChartTooltip, ChartTooltipContent, type ChartConfig } from "./ui/chart";
import { Tabs, TabsList, TabsTrigger } from "./ui/tabs";
import { Button } from "./ui/button";
import { Empty, Loading, Notice } from "./console-kit";

const cpuConfig = { cpu: { label: "CPU", color: "var(--chart-1)" } } satisfies ChartConfig;
const memoryConfig = { memory: { label: "内存", color: "var(--chart-2)" } } satisfies ChartConfig;
const axisMilliCores = (value: number) => (value >= 1000 ? `${(value / 1000).toFixed(1)}核` : `${Math.round(value)}m`);
const axisMib = (value: number) => (value >= 1024 ? `${(value / 1024).toFixed(1)}Gi` : `${Math.round(value)}Mi`);

// 应用基础监控：CPU 与内存真实采样时间序列，带当前值/峰值 KPI、渐变填充与运行配额上限参考线。
export function RuntimeMetricsCard() {
  const app = useApplication();
  const { activeEnvironmentId } = useApplicationEnvironment();
  const { activeDeploymentName } = useApplicationDeployment();
  const [windowMinutes, setWindowMinutes] = useState(60);
  const reduced = usePrefersReducedMotion();
  const gradId = useId().replace(/:/g, "");
  const query = useRuntimeMetrics(
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
      windowMinutes,
    },
    { refetchInterval: 30_000 },
  );
  const configQuery = useRPC(
    RuntimeConfigService.method.getRuntimeConfig,
    {
      workspaceId: app.workspaceId,
      applicationId: app.id,
      environmentId: activeEnvironmentId,
      deploymentName: activeDeploymentName,
    },
    { enabled: can(app, "config:read") },
  );
  const limits = configQuery.data?.config?.resources;
  const cpuLimit = limits ? Number(limits.cpuLimitMilli) : 0;
  const memLimit = limits ? Number(limits.memoryLimitMib) : 0;

  const series = query.data ? buildMetricSeries(query.data.samples) : undefined;
  const points = series?.points ?? [];
  const latest = points.at(-1);
  const peakCpu = points.length ? Math.max(...points.map((p) => p.cpu)) : 0;
  const peakMem = points.length ? Math.max(...points.map((p) => p.memory)) : 0;

  return (
    <section className="section space-y-4" aria-label="基础监控">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h3 className="section-title">基础监控</h3>
          <p className="mt-0.5 text-xs text-muted-foreground">
            CPU 与内存来自 worker 真实采样
            {series && series.podCount > 1 ? `；当前 ${series.podCount} 个 Pod 按秒对齐求和` : ""}，不补零造点。
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <Tabs value={String(windowMinutes)} onValueChange={(value) => setWindowMinutes(Number(value))}>
            <TabsList aria-label="监控时间窗口" className="h-auto max-w-full flex-wrap">
              {metricWindows.map((option) => (
                <TabsTrigger
                  key={option.minutes}
                  value={String(option.minutes)}
                  className="whitespace-nowrap px-2.5 text-xs"
                >
                  {option.label}
                </TabsTrigger>
              ))}
            </TabsList>
          </Tabs>
          <Button
            type="button"
            variant="outline"
            size="sm"
            aria-label="刷新监控数据"
            className="h-8 gap-1.5"
            disabled={query.isFetching}
            onClick={() => void query.refetch()}
          >
            <RefreshCw className={`size-3.5 ${query.isFetching && !query.isPending ? "motion-safe:animate-spin" : ""}`} />
            刷新
          </Button>
        </div>
      </div>

      <div>
        {query.isPending ? (
          <Loading label="正在加载监控采样…" />
        ) : query.error ? (
          <div className="space-y-3">
            <Notice tone="error">
              <span className="flex items-start gap-2">
                <AlertCircle className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
                读取监控数据失败：{errorMessage(query.error)}
              </span>
            </Notice>
            <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
              重新加载
            </Button>
          </div>
        ) : points.length === 0 ? (
          <Empty
            title="暂无监控数据"
            description="应用在运行中，但该窗口内尚无采样点；worker 上报后将直接呈现真实曲线。"
          />
        ) : points.length === 1 ? (
          <SinglePointSummary point={points[0]} />
        ) : (
          <div className="grid gap-4 md:grid-cols-2">
            <div className="min-w-0 rounded-lg border bg-card p-4">
              <div className="mb-3 flex flex-wrap items-baseline justify-between gap-2">
                <div>
                  <h4 className="text-sm font-semibold">CPU</h4>
                  <p className="text-[11px] text-muted-foreground">
                    {cpuLimit > 0
                      ? `配额上限 ${formatMilliCores(cpuLimit)}${latest ? ` · 当前 ${Math.round((latest.cpu / cpuLimit) * 100)}%` : ""}`
                      : "窗口内纳秒消耗换算毫核"}
                  </p>
                </div>
                {latest && (
                  <div className="text-right tabular-nums">
                    <p className="text-base font-semibold tracking-tight">{formatMilliCores(latest.cpu)}</p>
                    <p className="text-[11px] text-muted-foreground">峰值 {formatMilliCores(peakCpu)}</p>
                  </div>
                )}
              </div>
              <ChartContainer config={cpuConfig} className="h-52 w-full sm:h-56">
                <AreaChart data={points} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
                  <defs>
                    <linearGradient id={`cpu-fill-${gradId}`} x1="0" y1="0" x2="0" y2="1">
                      <stop offset="5%" stopColor="var(--color-cpu)" stopOpacity={0.24} />
                      <stop offset="95%" stopColor="var(--color-cpu)" stopOpacity={0.01} />
                    </linearGradient>
                  </defs>
                  <CartesianGrid vertical={false} stroke="var(--border)" strokeDasharray="3 3" />
                  <XAxis
                    dataKey="time"
                    type="number"
                    domain={["dataMin", "dataMax"]}
                    tickFormatter={(value) => formatMetricClock(Number(value))}
                    minTickGap={40}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={6}
                  />
                  <YAxis
                    width={52}
                    domain={[0, cpuLimit > 0 && peakCpu > cpuLimit * 0.5 ? Math.ceil(Math.max(cpuLimit, peakCpu) * 1.1) : "auto"]}
                    tickFormatter={(value) => axisMilliCores(Number(value))}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={4}
                  />
                  {cpuLimit > 0 && peakCpu > cpuLimit * 0.5 && (
                    <ReferenceLine
                      y={cpuLimit}
                      stroke="var(--chart-limit)"
                      strokeDasharray="4 4"
                      strokeOpacity={0.7}
                    />
                  )}
                  <ChartTooltip
                    cursor={{ stroke: "var(--border-strong)" }}
                    content={
                      <ChartTooltipContent
                        labelFormatter={(_, payload) =>
                          formatMetricClock(Number((payload?.[0]?.payload as MetricPoint | undefined)?.time), true)
                        }
                        formatter={(value) => (
                          <div className="flex min-w-0 flex-1 items-center justify-between gap-3">
                            <span className="text-muted-foreground">CPU 使用</span>
                            <span className="font-mono font-medium tabular-nums">{formatMilliCores(Number(value))}</span>
                          </div>
                        )}
                      />
                    }
                  />
                  <Area
                    dataKey="cpu"
                    name="cpu"
                    type="monotone"
                    stroke="var(--color-cpu)"
                    fill={`url(#cpu-fill-${gradId})`}
                    strokeWidth={1.75}
                    dot={points.length <= 24 ? { r: 2, strokeWidth: 0, fill: "var(--color-cpu)" } : false}
                    isAnimationActive={!reduced}
                  />
                </AreaChart>
              </ChartContainer>
            </div>

            <div className="min-w-0 rounded-lg border bg-card p-4">
              <div className="mb-3 flex flex-wrap items-baseline justify-between gap-2">
                <div>
                  <h4 className="text-sm font-semibold">内存</h4>
                  <p className="text-[11px] text-muted-foreground">
                    {memLimit > 0
                      ? `配额上限 ${formatMib(memLimit)}${latest ? ` · 当前 ${Math.round((latest.memory / memLimit) * 100)}%` : ""}`
                      : "工作集（MiB）"}
                  </p>
                </div>
                {latest && (
                  <div className="text-right tabular-nums">
                    <p className="text-base font-semibold tracking-tight">{formatMib(latest.memory)}</p>
                    <p className="text-[11px] text-muted-foreground">峰值 {formatMib(peakMem)}</p>
                  </div>
                )}
              </div>
              <ChartContainer config={memoryConfig} className="h-52 w-full sm:h-56">
                <AreaChart data={points} margin={{ top: 8, right: 8, left: 0, bottom: 0 }}>
                  <defs>
                    <linearGradient id={`mem-fill-${gradId}`} x1="0" y1="0" x2="0" y2="1">
                      <stop offset="5%" stopColor="var(--color-memory)" stopOpacity={0.24} />
                      <stop offset="95%" stopColor="var(--color-memory)" stopOpacity={0.01} />
                    </linearGradient>
                  </defs>
                  <CartesianGrid vertical={false} stroke="var(--border)" strokeDasharray="3 3" />
                  <XAxis
                    dataKey="time"
                    type="number"
                    domain={["dataMin", "dataMax"]}
                    tickFormatter={(value) => formatMetricClock(Number(value))}
                    minTickGap={40}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={6}
                  />
                  <YAxis
                    width={52}
                    domain={[0, memLimit > 0 && peakMem > memLimit * 0.5 ? Math.ceil(Math.max(memLimit, peakMem) * 1.1) : "auto"]}
                    tickFormatter={(value) => axisMib(Number(value))}
                    tickLine={false}
                    axisLine={false}
                    tickMargin={4}
                  />
                  {memLimit > 0 && peakMem > memLimit * 0.5 && (
                    <ReferenceLine
                      y={memLimit}
                      stroke="var(--chart-limit)"
                      strokeDasharray="4 4"
                      strokeOpacity={0.7}
                    />
                  )}
                  <ChartTooltip
                    cursor={{ stroke: "var(--border-strong)" }}
                    content={
                      <ChartTooltipContent
                        labelFormatter={(_, payload) =>
                          formatMetricClock(Number((payload?.[0]?.payload as MetricPoint | undefined)?.time), true)
                        }
                        formatter={(value) => (
                          <div className="flex min-w-0 flex-1 items-center justify-between gap-3">
                            <span className="text-muted-foreground">内存工作集</span>
                            <span className="font-mono font-medium tabular-nums">{formatMib(Number(value))}</span>
                          </div>
                        )}
                      />
                    }
                  />
                  <Area
                    dataKey="memory"
                    name="memory"
                    type="monotone"
                    stroke="var(--color-memory)"
                    fill={`url(#mem-fill-${gradId})`}
                    strokeWidth={1.75}
                    dot={points.length <= 24 ? { r: 2, strokeWidth: 0, fill: "var(--color-memory)" } : false}
                    isAnimationActive={!reduced}
                  />
                </AreaChart>
              </ChartContainer>
            </div>
          </div>
        )}
      </div>
    </section>
  );
}

function SinglePointSummary({ point }: { point: MetricPoint }) {
  return (
    <div className="rounded-lg border bg-surface-subtle/50 p-4 text-sm tabular-nums">
      <p>
        窗口内只有 1 个采样点（{formatMetricClock(point.time, true)}）：CPU {formatMilliCores(point.cpu)}，内存{" "}
        {formatMib(point.memory)}。
      </p>
      <p className="mt-1 text-xs text-muted-foreground">样本不足以绘制趋势图；展示真实读数，不补零造点。</p>
    </div>
  );
}
