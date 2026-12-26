import type { RuntimeStatus } from "../gen/platform/v1/deployment_pb";
import { can } from "../lib/platform";
import { isRuntimeActive, runtimeStateLabel } from "../lib/runtime";
import { useApplication } from "../pages/workspaces";
import { Loading, Notice } from "./console-kit";
import { RuntimeLogsCard } from "./runtime-logs";
import { RuntimeMetricsCard } from "./runtime-metrics";

// 应用详情页「部署与运行 → 运行观测」内的日志查看 + 基础监控，全部来自真实 RPC；
// 日志改为按需直连集群读取（pods/log），已停止的应用无运行中容器。
export function RuntimeObservation({ status, statusPending }: { status?: RuntimeStatus; statusPending?: boolean }) {
  const app = useApplication();
  if (!can(app, "runtime:read")) return null;
  if (statusPending && !status) return <Loading label="正在读取运行状态…" />;
  if (status?.observedState === "STOPPED" || status?.observedState === "STOPPING") {
    return (
      <div className="stack">
        <Notice tone="info">应用当前{runtimeStateLabel(status)}，无运行中的容器，启动后可实时查看容器日志与监控。</Notice>
      </div>
    );
  }
  if (!isRuntimeActive(status)) {
    return (
      <section className="section space-y-2" aria-label="运行日志与基础监控">
        <h3 className="section-title">运行日志与基础监控</h3>
        <p className="text-sm text-muted-foreground">
          应用当前状态为「{runtimeStateLabel(status)}」，尚无运行中的实例。
          {app.deployMode === "IMAGE" || app.deployMode === "TEMPLATE"
            ? "完成部署上线后，此处将实时呈现容器日志与 CPU/内存监控曲线。"
            : "完成构建并部署上线后，此处将实时呈现容器日志与 CPU/内存监控曲线。"}
        </p>
      </section>
    );
  }
  return (
    <div className="stack">
      {can(app, "logs:read") && <RuntimeLogsCard allowFollow />}
      <RuntimeMetricsCard />
    </div>
  );
}
