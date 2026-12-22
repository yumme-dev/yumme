import type { RuntimeConfigChange } from "../gen/platform/v1/runtime_config_pb";
import { Notice } from "./console-kit";
import { Badge } from "./ui/badge";

const fields: Record<string, string> = {
  type: "服务方式",
  port: "监听端口",
  probe: "健康探针",
  command: "启动命令",
  args: "启动参数",
  domains: "自定义域名",
  resources: "资源请求与限制",
  replicas: "副本数",
  volumes: "持久卷",
  confirmed: "配置确认状态",
  variable: "运行变量",
  file: "配置文件",
  // Runtime change records use the snake_case field; keep a camelCase alias for safety.
  extra_ports: "附加内网端口",
  extraPorts: "附加内网端口",
};

const opMeta: Record<string, { label: string; variant: "success" | "warning" | "destructive" | "outline" }> = {
  ADDED: { label: "+ 新增", variant: "success" },
  UPDATED: { label: "~ 修改", variant: "warning" },
  REMOVED: { label: "- 移除", variant: "destructive" },
};

export function RuntimeChanges({ changes }: { changes: RuntimeConfigChange[] }) {
  if (changes.length === 0) return <Notice tone="info">与当前生效版本的运行配置一致。</Notice>;
  return (
    <ul aria-label="运行配置差异" className="divide-y rounded-lg border bg-card text-sm">
      {changes.map(({ field, name, operation }) => {
        const meta = opMeta[operation] ?? { label: operation, variant: "outline" as const };
        return (
          <li key={JSON.stringify([field, name])} className="flex items-center justify-between gap-4 px-3.5 py-2.5">
            <span className="min-w-0 break-all">
              <span className="font-medium">{fields[field] ?? field}</span>
              {name && (
                <>
                  {" "}
                  <code className="inline-code">{name}</code>
                </>
              )}
            </span>
            <Badge variant={meta.variant} className="shrink-0 font-mono">
              {meta.label}
            </Badge>
          </li>
        );
      })}
    </ul>
  );
}
