import { useMemo, useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { BookOpen, Download, Lock, Search } from "lucide-react";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { CopyableValue } from "../components/copyable-value";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Notice } from "../components/console-kit";
import { Loading } from "../components/console-kit";
import { ApiDocsTryItPanel } from "../components/api-docs-try-it";
import { errorMessage } from "../lib/platform";

type OpenApiSchema = {
  $ref?: string;
  title?: string;
  type?: string;
  format?: string;
  description?: string;
  required?: string[];
  enum?: unknown[];
  properties?: Record<string, OpenApiSchema>;
  items?: OpenApiSchema;
  allOf?: OpenApiSchema[];
  anyOf?: OpenApiSchema[];
  oneOf?: OpenApiSchema[];
  $circularRef?: string;
};

type OpenApiParameter = {
  name: string;
  in: string;
  required?: boolean;
  description?: string;
  schema?: OpenApiSchema;
};

type OpenApiOperation = {
  operationId?: string;
  summary?: string;
  description?: string;
  tags?: string[];
  security?: unknown[];
  parameters?: OpenApiParameter[];
  requestBody?: { required?: boolean; content?: Record<string, { schema?: OpenApiSchema }> };
  responses?: Record<string, { description?: string; content?: Record<string, { schema?: OpenApiSchema }> }>;
};

type OpenApiDocument = {
  info?: { title?: string; version?: string; description?: string };
  servers?: { url?: string }[];
  tags?: { name: string; description?: string }[];
  paths?: Record<string, Record<string, OpenApiOperation>>;
  components?: { schemas?: Record<string, OpenApiSchema> };
};

const HTTP_METHODS = ["get", "post", "put", "patch", "delete"] as const;

const METHOD_META: Record<string, { label: string; badgeClass: string }> = {
  get: { label: "GET", badgeClass: "border-info-border bg-info-surface text-info" },
  post: { label: "POST", badgeClass: "border-success-border bg-success-surface text-success" },
  put: { label: "PUT", badgeClass: "border-warning-border bg-warning-surface text-warning" },
  patch: { label: "PATCH", badgeClass: "border-warning-border bg-warning-surface text-warning" },
  delete: { label: "DELETE", badgeClass: "border-danger-border bg-danger-surface text-destructive" },
};

function refName(ref: string): string {
  const parts = ref.split("/");
  return parts[parts.length - 1] ?? ref;
}

// 安全展开 JSON Schema：$ref 仅从 components.schemas 解析，visited 集合阻断循环引用，
// 遇到已展开的引用渲染占位标记而不是无限递归。
function expandSchema(schema: OpenApiSchema | undefined, schemas: Record<string, OpenApiSchema>, visited: Set<string>): OpenApiSchema | undefined {
  if (!schema) return undefined;
  if (schema.$ref) {
    const name = refName(schema.$ref);
    if (visited.has(name)) return { $circularRef: name };
    const target = schemas[name];
    if (!target) return { $circularRef: name };
    const nextVisited = new Set(visited);
    nextVisited.add(name);
    return { ...expandSchema(target, schemas, nextVisited), title: target.title ?? name };
  }
  return {
    ...schema,
    properties: schema.properties
      ? Object.fromEntries(Object.entries(schema.properties).map(([key, value]) => [key, expandSchema(value, schemas, visited) ?? {}]))
      : undefined,
    items: expandSchema(schema.items, schemas, visited),
    allOf: schema.allOf?.map((item) => expandSchema(item, schemas, visited) ?? {}),
    anyOf: schema.anyOf?.map((item) => expandSchema(item, schemas, visited) ?? {}),
    oneOf: schema.oneOf?.map((item) => expandSchema(item, schemas, visited) ?? {}),
  };
}

function SchemaBlock({ title, schema, schemas }: { title: string; schema: OpenApiSchema | undefined; schemas: Record<string, OpenApiSchema> }) {
  const resolved = expandSchema(schema, schemas, new Set());
  if (!resolved) return null;
  return (
    <div className="space-y-1.5">
      <Label>{title}</Label>
      <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-all rounded-lg border bg-surface-subtle/60 p-3 font-mono text-xs leading-relaxed">
        {JSON.stringify(resolved, null, 2)}
      </pre>
    </div>
  );
}

function OperationDetail({
  method,
  path,
  operation,
  schemas,
  curl,
}: {
  method: string;
  path: string;
  operation: OpenApiOperation;
  schemas: Record<string, OpenApiSchema>;
  curl: string;
}) {
  const parameters = operation.parameters ?? [];
  const requestBodySchema = operation.requestBody?.content?.["application/json"]?.schema;
  const okResponseKey = Object.keys(operation.responses ?? {}).find((key) => key.startsWith("2"));
  const responseSchema = okResponseKey ? operation.responses?.[okResponseKey]?.content?.["application/json"]?.schema : undefined;
  return (
    <div className="space-y-4 rounded-lg border bg-card p-4">
      {operation.description && <p className="text-sm leading-relaxed text-muted-foreground">{operation.description}</p>}
      <div className="space-y-1.5">
        <Label>cURL 示例</Label>
        <div className="flex flex-wrap items-center gap-2">
          <code className="inline-code min-w-0 flex-1 truncate">{curl}</code>
          <CopyableValue value={curl} label="cURL 示例" truncate={false} />
        </div>
      </div>
      {parameters.length > 0 && (
        <div className="space-y-1.5">
          <Label>路径与查询参数</Label>
          <div className="overflow-x-auto rounded-lg border">
            <table className="w-full text-left text-xs">
              <thead className="bg-surface-subtle/70 text-muted-foreground">
                <tr>
                  <th className="px-3 py-2 font-medium">名称</th>
                  <th className="px-3 py-2 font-medium">位置</th>
                  <th className="px-3 py-2 font-medium">必填</th>
                  <th className="px-3 py-2 font-medium">说明</th>
                </tr>
              </thead>
              <tbody>
                {parameters.map((parameter) => (
                  <tr key={`${parameter.in}-${parameter.name}`} className="border-t">
                    <td className="px-3 py-2 font-mono">{parameter.name}</td>
                    <td className="px-3 py-2 text-muted-foreground">{parameter.in}</td>
                    <td className="px-3 py-2">{parameter.required ? "是" : "否"}</td>
                    <td className="px-3 py-2 text-muted-foreground">{parameter.description || "—"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </div>
      )}
      <SchemaBlock title="请求体结构" schema={requestBodySchema} schemas={schemas} />
      <SchemaBlock title="响应结构" schema={responseSchema} schemas={schemas} />
      <ApiDocsTryItPanel method={method} path={path} operation={operation} schemas={schemas} />
    </div>
  );
}

export function ApiDocsPage() {
  const [search, setSearch] = useState("");
  const [activeTag, setActiveTag] = useState<string | null>(null);
  const [expanded, setExpanded] = useState<string | null>(null);

  const docsQuery = useQuery<OpenApiDocument>({
    queryKey: ["openapi-docs"],
    queryFn: async ({ signal }) => {
      const response = await fetch("/api/openapi.json", { credentials: "same-origin", signal });
      if (!response.ok) throw new Error(`无法加载 OpenAPI 文档（HTTP ${response.status}）。`);
      return (await response.json()) as OpenApiDocument;
    },
    retry: false,
    staleTime: 5 * 60_000,
  });

  const docs = docsQuery.data;
  const schemas = docs?.components?.schemas ?? {};

  const operations = useMemo(() => {
    const list: { method: string; path: string; operation: OpenApiOperation; tag: string }[] = [];
    for (const [path, methods] of Object.entries(docs?.paths ?? {})) {
      for (const method of HTTP_METHODS) {
        const operation = methods[method];
        if (!operation) continue;
        list.push({ method, path, operation, tag: operation.tags?.[0] ?? "未分组" });
      }
    }
    return list;
  }, [docs]);

  const tagNames = useMemo(() => {
    const declared = (docs?.tags ?? []).map((tag) => tag.name);
    const discovered = [...new Set(operations.map((operation) => operation.tag))];
    return [...new Set([...declared, ...discovered])];
  }, [docs, operations]);

  const filtered = useMemo(() => {
    const keyword = search.trim().toLowerCase();
    return operations.filter((entry) => {
      if (activeTag && entry.tag !== activeTag) return false;
      if (!keyword) return true;
      return (
        entry.path.toLowerCase().includes(keyword)
        || (entry.operation.summary ?? "").toLowerCase().includes(keyword)
        || (entry.operation.operationId ?? "").toLowerCase().includes(keyword)
        || entry.tag.toLowerCase().includes(keyword)
      );
    });
  }, [operations, activeTag, search]);

  const grouped = useMemo(() => {
    const map = new Map<string, typeof filtered>();
    for (const entry of filtered) {
      const bucket = map.get(entry.tag) ?? [];
      bucket.push(entry);
      map.set(entry.tag, bucket);
    }
    return [...map.entries()];
  }, [filtered]);

  const downloadOpenApi = () => {
    if (!docs) return;
    const blob = new Blob([JSON.stringify(docs, null, 2)], { type: "application/json" });
    const url = URL.createObjectURL(blob);
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = "openapi.json";
    document.body.appendChild(anchor);
    anchor.click();
    anchor.remove();
    URL.revokeObjectURL(url);
  };

  if (docsQuery.isPending) return <Loading label="正在加载 API 文档…" />;
  if (docsQuery.error) {
    return (
      <div className="stack">
        <Notice tone="error">{errorMessage(docsQuery.error)}</Notice>
        <div>
          <Button variant="outline" size="sm" onClick={() => void docsQuery.refetch()}>
            重新加载
          </Button>
        </div>
      </div>
    );
  }
  if (!docs) return <Notice>文档数据为空。</Notice>;

  const serverUrl = docs.servers?.[0]?.url ?? "";

  return (
    <div className="stack">
      <div className="page-heading">
        <div className="min-w-0">
          <h1 className="page-title">{docs.info?.title || "平台 API 文档"}</h1>
          <p className="subtitle">
            版本 {docs.info?.version || "—"}
            {serverUrl && (
              <>
                {" · 服务地址 "}
                <code className="inline-code">{serverUrl}</code>
              </>
            )}
          </p>
        </div>
        <div className="flex shrink-0 flex-wrap items-center gap-2">
          <Button type="button" variant="outline" onClick={downloadOpenApi}>
            <Download aria-hidden="true" />
            下载 OpenAPI JSON
          </Button>
        </div>
      </div>

      <div className="flex flex-col gap-3">
        <div className="relative max-w-md">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground" aria-hidden="true" />
          <Input
            id="api-docs-search"
            aria-label="搜索接口"
            className="pl-8"
            placeholder="按路径、摘要或标签搜索接口"
            value={search}
            onChange={(event) => setSearch(event.target.value)}
          />
        </div>
        <div className="flex flex-wrap items-center gap-2" role="group" aria-label="按标签筛选">
          <Button
            type="button"
            variant={activeTag === null ? "default" : "outline"}
            size="sm"
            onClick={() => setActiveTag(null)}
          >
            全部标签
          </Button>
          {tagNames.map((tag) => (
            <Button
              key={tag}
              type="button"
              variant={activeTag === tag ? "default" : "outline"}
              size="sm"
              onClick={() => setActiveTag(activeTag === tag ? null : tag)}
            >
              {tag}
            </Button>
          ))}
        </div>
      </div>

      {grouped.length === 0 ? (
        <Notice>没有匹配的接口，请调整搜索关键字或标签筛选。</Notice>
      ) : (
        grouped.map(([tag, entries]) => (
          <section key={tag} aria-label={`接口分组 ${tag}`} className="space-y-2">
            <div className="flex items-center gap-2">
              <BookOpen className="size-4 text-muted-foreground" aria-hidden="true" />
              <h2 className="text-lg font-semibold">{tag}</h2>
              <Badge variant="secondary">{entries.length}</Badge>
            </div>
            <div className="space-y-2">
              {entries.map((entry) => {
                const key = `${entry.method} ${entry.path}`;
                const meta = METHOD_META[entry.method] ?? { label: entry.method.toUpperCase(), badgeClass: "border-border bg-card text-foreground" };
                const securityItems = Array.isArray(entry.operation.security) ? entry.operation.security : [];
                const hasAnonymous = securityItems.some(
                  (item) => item !== null && typeof item === "object" && Object.keys(item as Record<string, unknown>).length === 0,
                );
                const securityKeys = securityItems.flatMap((item) => (item && typeof item === "object" ? Object.keys(item as Record<string, unknown>) : []));
                const hasBearer = securityKeys.includes("bearerAuth");
                const hasSession = securityKeys.includes("sessionCookie") || securityKeys.includes("session");
                const badge = securityItems.length === 0
                  ? null
                  : hasAnonymous
                    ? { label: "公开（可选鉴权）", variant: "secondary" as const, locked: false }
                    : hasBearer && hasSession
                      ? { label: "会话或 Bearer 令牌", variant: "warning" as const, locked: true }
                      : hasBearer
                        ? { label: "Bearer 令牌", variant: "warning" as const, locked: true }
                        : { label: "仅登录会话", variant: "warning" as const, locked: true };
                const isOpen = expanded === key;
                const curl = `curl -X ${meta.label} '${(serverUrl || "")}${entry.path}'`;
                return (
                  <article key={key} className="rounded-lg border bg-card">
                    <div className="flex flex-wrap items-center gap-2 px-4 py-3">
                      <Badge variant="outline" className={`font-mono ${meta.badgeClass}`}>{meta.label}</Badge>
                      <code className="min-w-0 flex-1 truncate text-sm">{entry.path}</code>
                      {entry.operation.summary && <span className="text-sm text-muted-foreground">{entry.operation.summary}</span>}
                      {badge && (
                        <Badge variant={badge.variant}>
                          {badge.locked && <Lock className="size-3" aria-hidden="true" />}
                          {badge.label}
                        </Badge>
                      )}
                      <Button
                        type="button"
                        variant="outline"
                        size="sm"
                        aria-expanded={isOpen}
                        aria-controls={`api-detail-${encodeURIComponent(key)}`}
                        onClick={() => setExpanded(isOpen ? null : key)}
                      >
                        {isOpen ? "收起详情" : "查看详情"}
                      </Button>
                    </div>
                    {isOpen && (
                      <div id={`api-detail-${encodeURIComponent(key)}`} className="border-t px-4 py-4">
                        <OperationDetail method={entry.method} path={entry.path} operation={entry.operation} schemas={schemas} curl={curl} />
                      </div>
                    )}
                  </article>
                );
              })}
            </div>
          </section>
        ))
      )}
    </div>
  );
}
