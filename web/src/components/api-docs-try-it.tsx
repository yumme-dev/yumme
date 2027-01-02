import { useEffect, useId, useMemo, useRef, useState } from "react";
import { AlertTriangle, Braces, Clock, Info, Loader2, Play, RotateCcw, ShieldAlert, Square } from "lucide-react";
import { platform } from "../lib/platform";
import { CopyButton, CopyableValue } from "./copyable-value";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Checkbox } from "./ui/checkbox";
import { Input } from "./ui/input";
import { Label } from "./ui/label";
import { Textarea } from "./ui/textarea";

export type OpenApiSchemaLike = {
  $ref?: string;
  title?: string;
  type?: string;
  format?: string;
  description?: string;
  required?: string[];
  enum?: unknown[];
  properties?: Record<string, OpenApiSchemaLike>;
  items?: OpenApiSchemaLike;
  allOf?: OpenApiSchemaLike[];
  anyOf?: OpenApiSchemaLike[];
  oneOf?: OpenApiSchemaLike[];
  additionalProperties?: OpenApiSchemaLike | boolean;
  "x-optional"?: boolean;
  "x-oneofs"?: { name: string; fields: string[] }[];
};

export type OpenApiParameterLike = {
  name: string;
  in: string;
  required?: boolean;
  description?: string;
  schema?: OpenApiSchemaLike;
};

export type OpenApiOperationLike = {
  operationId?: string;
  summary?: string;
  description?: string;
  tags?: string[];
  security?: unknown[];
  parameters?: OpenApiParameterLike[];
  requestBody?: { required?: boolean; content?: Record<string, { schema?: OpenApiSchemaLike }> };
  responses?: Record<string, { description?: string; content?: Record<string, { schema?: OpenApiSchemaLike }> }>;
  "x-streaming"?: boolean;
};

export type TryItEligibility =
  | {
      allowed: true;
      isConnectRpc: boolean;
      isWrite: boolean;
      modeLabel: string;
    }
  | {
      allowed: false;
      reason: string;
    };

export type FetchWithCsrfFn = (url: string, buildInit: (token: string) => RequestInit) => Promise<Response>;

export const MAX_SCHEMA_DEPTH = 5;
export const MAX_RESPONSE_CHARS = 100_000;

export const READ_ONLY_RPC_PREFIXES = [
  "Get",
  "List",
  "Check",
  "Preview",
  "Read",
  "Describe",
  "Search",
  "Inspect",
  "Export",
  "Validate",
] as const;

const ALLOWED_METHODS = new Set(["get", "head", "post", "put", "patch", "delete"]);
const WRITE_BODY_METHODS = new Set(["post", "put", "patch", "delete"]);
const CONNECT_RPC_PATH_RE = /^\/api\/[A-Za-z0-9_.]+\/([A-Za-z0-9_]+)$/;

const BINARY_CONTENT_TYPE_RE =
  /^(?:multipart\/form-data|application\/octet-stream|application\/gzip|application\/x-gzip|application\/zip|application\/x-tar|application\/pdf|image\/|audio\/|video\/)/i;
const STREAMING_CONTENT_TYPE_RE = /^(?:text\/event-stream|application\/x-ndjson|application\/connect\+proto|application\/grpc)/i;
const SENSITIVE_JSON_KEY_RE =
  /^(?:csrfToken|csrf_token|set-cookie|cookie|authorization|x-csrf-token|plaintext|token|accessToken|access_token|refreshToken|refresh_token|idToken|id_token|challengeToken|challenge_token|secret|clientSecret|client_secret|webhookSecret|webhook_secret|password|connectionUrl|connection_url|otpauthUrl|otpauth_url|registrationToken|registration_token|activationToken|activation_token|resetToken|reset_token|privateKey|private_key|signingKey|signing_key|apiKey|api_key)$/i;

const SENSITIVE_ENTRY_VALUE_KEY_RE = /^(?:value|defaultValue|default_value|content)$/i;
const SPEC_JSON_KEY_RE = /^(?:specJson|spec_json)$/i;

const BUILD_SECRET_RPC_PATHS = new Set([
  "/api/platform.v1.BuildSecretService/CreateBuildSecret",
  "/api/platform.v1.BuildSecretService/ReplaceBuildSecret",
]);

// Safe metadata fields of platform.v1.BuildSecret (api/platform/v1/build_secret.proto).
const BUILD_SECRET_SAFE_KEYS = new Set([
  "id",
  "name",
  "purpose",
  "status",
  "configured",
  "createdAt",
  "created_at",
  "updatedAt",
  "updated_at",
]);

const SESSION_MUTATING_RPC_PATHS = new Set([
  "/api/platform.v1.IdentityService/Login",
  "/api/platform.v1.IdentityService/VerifyLoginTOTP",
  "/api/platform.v1.IdentityService/Logout",
  "/api/platform.v1.IdentityService/ChangePassword",
  "/api/platform.v1.IdentityService/CompletePasswordReset",
  "/api/platform.v1.IdentityService/SetUserStatus",
  "/api/platform.v1.IdentityService/SetUserInstanceAdmin",
]);

const SECRET_RPC_BLOCKLIST_PATHS = new Set([
  "/api/platform.v1.IdentityService/CreateAccessToken",
  "/api/platform.v1.IdentityService/CreateUser",
  "/api/platform.v1.IdentityService/CreatePasswordReset",
  "/api/platform.v1.IdentityService/BeginTOTPSetup",
  "/api/platform.v1.IdentityService/ConfirmTOTPSetup",
  "/api/platform.v1.IdentityService/DisableTOTP",
  "/api/platform.v1.IdentityService/ResetUserTOTP",
  "/api/platform.v1.EnrollmentService/CreateClusterRegistration",
  "/api/platform.v1.GitSourceService/SaveGitSource",
  "/api/platform.v1.GitSourceService/RotateWebhookSecret",
  "/api/platform.v1.CatalogService/RevealApplicationConnection",
]);

const REDACTED_INVALID_JSON_MESSAGE =
  "[响应体声明为 JSON 或内容类型未知，但 JSON 解析失败，出于安全考虑已隐藏原文]";

function refName(ref: string): string {
  const parts = ref.split("/");
  return parts[parts.length - 1] ?? ref;
}

function getRequestContentTypes(operation: OpenApiOperationLike): string[] {
  return Object.keys(operation.requestBody?.content ?? {});
}

function getResponseContentTypes(operation: OpenApiOperationLike): string[] {
  const types: string[] = [];
  for (const [status, response] of Object.entries(operation.responses ?? {})) {
    if (!status.startsWith("2")) continue;
    types.push(...Object.keys(response?.content ?? {}));
  }
  return types;
}

function securityAllowsBrowserOrAnonymous(security: unknown[] | undefined): { allowed: boolean; reason?: string } {
  if (!Array.isArray(security) || security.length === 0) {
    return { allowed: true };
  }
  let hasAnonymous = false;
  let hasSession = false;
  let hasBearer = false;
  for (const item of security) {
    if (!item || typeof item !== "object") continue;
    const keys = Object.keys(item as Record<string, unknown>);
    if (keys.length === 0) {
      hasAnonymous = true;
      continue;
    }
    if (keys.includes("sessionCookie") || keys.includes("session")) {
      hasSession = true;
    }
    if (keys.includes("bearerAuth")) {
      hasBearer = true;
    }
  }
  if (hasAnonymous || hasSession) {
    return { allowed: true };
  }
  if (hasBearer) {
    return {
      allowed: false,
      reason: "该接口仅接受 Bearer 令牌鉴权，不支持复用浏览器会话 Cookie。请使用上方 cURL 示例携带令牌调用。",
    };
  }
  return {
    allowed: false,
    reason: "该接口的鉴权方式不支持复用当前浏览器会话 Cookie。请使用上方 cURL 示例调用。",
  };
}

export function isReadOnlyRpcMethod(methodName: string): boolean {
  return READ_ONLY_RPC_PREFIXES.some((prefix) => methodName.startsWith(prefix));
}

// Evaluate whether an OpenAPI operation is safe and supported for same-origin in-page calls.
// Unknown POST endpoints default to write operations (fail-safe).
export function evaluateTryItEligibility(method: string, path: string, operation: OpenApiOperationLike): TryItEligibility {
  const lowerMethod = method.toLowerCase();
  const normalizedPath = path.toLowerCase();
  const summaryText = `${operation.summary ?? ""} ${operation.description ?? ""}`.toLowerCase();

  if (!ALLOWED_METHODS.has(lowerMethod)) {
    return { allowed: false, reason: `暂不支持在页内调试 ${method.toUpperCase()} 方法，请使用上方 cURL 示例。` };
  }
  if (!path.startsWith("/") || path.startsWith("//") || path.startsWith("/\\")) {
    return { allowed: false, reason: "仅支持同源相对路径接口的页内调试，请使用上方 cURL 示例。" };
  }
  if (normalizedPath.startsWith("/ws/") || normalizedPath.includes("/ws/") || /\bwebsocket\b/.test(summaryText)) {
    return { allowed: false, reason: "WebSocket 升级接口不支持在文档页内直接发起 HTTP 调试，请使用上方 cURL 示例或专用客户端。" };
  }
  if (
    operation["x-streaming"] === true
    || getResponseContentTypes(operation).some((type) => STREAMING_CONTENT_TYPE_RE.test(type))
    || getRequestContentTypes(operation).some((type) => STREAMING_CONTENT_TYPE_RE.test(type))
  ) {
    return { allowed: false, reason: "流式响应接口暂不支持页内一元调试，请使用上方 cURL 示例。" };
  }
  if (
    normalizedPath.startsWith("/transfer/")
    || getRequestContentTypes(operation).some((type) => BINARY_CONTENT_TYPE_RE.test(type))
    || getResponseContentTypes(operation).some((type) => BINARY_CONTENT_TYPE_RE.test(type))
  ) {
    return { allowed: false, reason: "二进制文件上传、下载或 multipart 接口不支持页内 JSON 调试，请使用上方 cURL 示例。" };
  }
  if (
    normalizedPath === "/auth/oidc/callback"
    || normalizedPath === "/auth/oidc/start"
    || normalizedPath === "/oauth/authorize"
    || normalizedPath === "/oauth/callback"
    || normalizedPath.endsWith("/callback")
    || normalizedPath.endsWith("/authorize")
  ) {
    return { allowed: false, reason: "OAuth/OIDC 浏览器重定向与回调路由不支持页内调试，请使用登录流程验证或查看 cURL 示例。" };
  }
  if (normalizedPath === "/auth/csrf") {
    return { allowed: false, reason: "CSRF 令牌接口由调试器自动维护且禁止明文展示，不支持在页内直接调试。" };
  }
  if (normalizedPath.startsWith("/webhooks/")) {
    return { allowed: false, reason: "外部 Webhook 回调依赖独立签名令牌（非浏览器会话），不支持页内调试，请使用上方 cURL 示例。" };
  }
  if (lowerMethod === "post" && SESSION_MUTATING_RPC_PATHS.has(path)) {
    return {
      allowed: false,
      reason: "该接口会创建、切换、注销当前浏览器会话或变更自身访问权限；为避免控制台缓存与真实 Cookie 身份错位，请使用登录、账户或「用户与安全」管理页面，或参考上方 cURL 示例。",
    };
  }
  if (lowerMethod === "post" && SECRET_RPC_BLOCKLIST_PATHS.has(path)) {
    return {
      allowed: false,
      reason: "该接口会签发一次性密钥/令牌、变更两步验证或揭示明文凭据；为防止秘密残留于调试面板与剪贴板，请使用对应管理页面或参考上方 cURL 示例。",
    };
  }

  const authCheck = securityAllowsBrowserOrAnonymous(operation.security);
  if (!authCheck.allowed) {
    return { allowed: false, reason: authCheck.reason ?? "该接口不支持浏览器会话直调。" };
  }

  const connectMatch = lowerMethod === "post" ? path.match(CONNECT_RPC_PATH_RE) : null;
  if (connectMatch) {
    const rpcMethod = connectMatch[1] ?? "";
    const isWrite = !isReadOnlyRpcMethod(rpcMethod);
    return {
      allowed: true,
      isConnectRpc: true,
      isWrite,
      modeLabel: isWrite ? "Connect RPC · 写操作" : "Connect RPC · 只读",
    };
  }

  if (lowerMethod === "get" || lowerMethod === "head") {
    return {
      allowed: true,
      isConnectRpc: false,
      isWrite: false,
      modeLabel: `HTTP ${lowerMethod.toUpperCase()} · 只读`,
    };
  }

  return {
    allowed: true,
    isConnectRpc: false,
    isWrite: true,
    modeLabel: `HTTP ${lowerMethod.toUpperCase()} · 写操作`,
  };
}

function defaultScalar(schema: OpenApiSchemaLike): unknown {
  if (Array.isArray(schema.enum) && schema.enum.length > 0) {
    return schema.enum[0];
  }
  switch (schema.type) {
    case "boolean":
      return false;
    case "integer":
    case "number":
      return 0;
    case "string":
      if (schema.format === "int64" || schema.format === "uint64") return "0";
      if (schema.format === "date-time") return "2027-01-01T00:00:00Z";
      return "";
    case "array":
      return [];
    case "object":
      return {};
    default:
      return {};
  }
}

function buildSkeletonInternal(
  schema: OpenApiSchemaLike | undefined,
  schemas: Record<string, OpenApiSchemaLike>,
  visited: Set<string>,
  depth: number,
  maxDepth: number,
): unknown {
  if (!schema) return {};
  if (depth >= maxDepth) {
    if (schema.type === "array") return [];
    if (schema.type && schema.type !== "object") return defaultScalar(schema);
    return {};
  }
  if (schema.$ref) {
    const name = refName(schema.$ref);
    if (visited.has(name)) return {};
    const target = schemas[name];
    if (!target) return {};
    const nextVisited = new Set(visited);
    nextVisited.add(name);
    // Keep the current depth when dereferencing $ref so depth measures nesting levels, not indirections.
    return buildSkeletonInternal(target, schemas, nextVisited, depth, maxDepth);
  }
  if (Array.isArray(schema.allOf) && schema.allOf.length > 0) {
    const merged: Record<string, unknown> = {};
    for (const part of schema.allOf) {
      const generated = buildSkeletonInternal(part, schemas, visited, depth + 1, maxDepth);
      if (generated && typeof generated === "object" && !Array.isArray(generated)) {
        Object.assign(merged, generated);
      }
    }
    return merged;
  }
  const union = schema.oneOf ?? schema.anyOf;
  if (Array.isArray(union) && union.length > 0) {
    return buildSkeletonInternal(union[0], schemas, visited, depth + 1, maxDepth);
  }
  if (Array.isArray(schema.enum) && schema.enum.length > 0) {
    return schema.enum[0];
  }
  if (schema.type === "array") {
    if (!schema.items || depth + 1 >= maxDepth) return [];
    const item = buildSkeletonInternal(schema.items, schemas, visited, depth + 1, maxDepth);
    return [item];
  }
  if (schema.type === "object" || schema.properties) {
    const result: Record<string, unknown> = {};
    const skippedOneofFields = new Set<string>();
    for (const oneof of schema["x-oneofs"] ?? []) {
      for (const field of oneof.fields.slice(1)) {
        skippedOneofFields.add(field);
      }
    }
    for (const [key, propSchema] of Object.entries(schema.properties ?? {})) {
      if (skippedOneofFields.has(key)) continue;
      // Omit proto3 optional scalars so defaults never wipe stored credentials or explicit unset semantics.
      if (propSchema?.["x-optional"] === true) continue;
      result[key] = buildSkeletonInternal(propSchema, schemas, visited, depth + 1, maxDepth);
    }
    return result;
  }
  return defaultScalar(schema);
}

function hasOmittedOptionalInternal(
  schema: OpenApiSchemaLike | undefined,
  schemas: Record<string, OpenApiSchemaLike>,
  visited: Set<string>,
  depth: number,
  maxDepth: number,
): boolean {
  if (!schema || depth >= maxDepth) return false;
  if (schema.$ref) {
    const name = refName(schema.$ref);
    if (visited.has(name)) return false;
    const target = schemas[name];
    if (!target) return false;
    const nextVisited = new Set(visited);
    nextVisited.add(name);
    return hasOmittedOptionalInternal(target, schemas, nextVisited, depth, maxDepth);
  }
  if (Array.isArray(schema.allOf)) {
    for (const part of schema.allOf) {
      if (hasOmittedOptionalInternal(part, schemas, visited, depth + 1, maxDepth)) return true;
    }
  }
  const union = schema.oneOf ?? schema.anyOf;
  if (Array.isArray(union) && union.length > 0) {
    if (hasOmittedOptionalInternal(union[0], schemas, visited, depth + 1, maxDepth)) return true;
  }
  if (schema.type === "array" && schema.items) {
    return hasOmittedOptionalInternal(schema.items, schemas, visited, depth + 1, maxDepth);
  }
  if (schema.type === "object" || schema.properties) {
    for (const propSchema of Object.values(schema.properties ?? {})) {
      if (propSchema?.["x-optional"] === true) return true;
      if (hasOmittedOptionalInternal(propSchema, schemas, visited, depth + 1, maxDepth)) return true;
    }
  }
  return false;
}

export function schemaHasOmittedOptionalFields(
  schema: OpenApiSchemaLike | undefined,
  schemas: Record<string, OpenApiSchemaLike>,
  maxDepth = MAX_SCHEMA_DEPTH,
): boolean {
  if (!schema) return false;
  return hasOmittedOptionalInternal(schema, schemas, new Set(), 0, maxDepth);
}

// Generate a valid JSON request skeleton from an OpenAPI schema with cycle protection
// and a bounded recursion depth.
export function buildSchemaSkeleton(
  schema: OpenApiSchemaLike | undefined,
  schemas: Record<string, OpenApiSchemaLike>,
  maxDepth = MAX_SCHEMA_DEPTH,
): unknown {
  if (!schema) return {};
  return buildSkeletonInternal(schema, schemas, new Set(), 0, maxDepth);
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function redactBuildSecretMetadata(secret: Record<string, unknown>): Record<string, unknown> {
  const projected: Record<string, unknown> = {};
  for (const [key, entry] of Object.entries(secret)) {
    if (BUILD_SECRET_SAFE_KEYS.has(key)) {
      projected[key] = redactSensitiveJson(entry);
    } else {
      projected[key] = "[已隐藏]";
    }
  }
  return projected;
}

// Defensively mask sensitive token/header/credential fields if an API ever returns them in JSON.
export function redactSensitiveJson(value: unknown, requestPath?: string): unknown {
  return redactSensitiveJsonInternal(value, requestPath, true);
}

function redactSensitiveJsonInternal(value: unknown, requestPath: string | undefined, isTopLevel: boolean): unknown {
  if (Array.isArray(value)) {
    return value.map((item) => redactSensitiveJsonInternal(item, requestPath, false));
  }
  if (isPlainObject(value)) {
    const isSensitiveEntry = value.sensitive === true;
    const allowBuildSecretMeta = isTopLevel && Boolean(requestPath && BUILD_SECRET_RPC_PATHS.has(requestPath));
    const next: Record<string, unknown> = {};
    for (const [key, entry] of Object.entries(value)) {
      if (allowBuildSecretMeta && key === "secret" && isPlainObject(entry)) {
        next[key] = redactBuildSecretMetadata(entry);
      } else if (SENSITIVE_JSON_KEY_RE.test(key) || (isSensitiveEntry && SENSITIVE_ENTRY_VALUE_KEY_RE.test(key))) {
        next[key] = "[已隐藏]";
      } else if (SPEC_JSON_KEY_RE.test(key) && typeof entry === "string") {
        try {
          const parsedSpec: unknown = JSON.parse(entry);
          next[key] = JSON.stringify(redactSensitiveJsonInternal(parsedSpec, undefined, false));
        } catch {
          next[key] = "[已隐藏]";
        }
      } else {
        next[key] = redactSensitiveJsonInternal(entry, undefined, false);
      }
    }
    return next;
  }
  return value;
}

export function formatResponseText(
  raw: string,
  contentType: string | null,
  maxChars = MAX_RESPONSE_CHARS,
  requestPath?: string,
): { text: string; isJson: boolean; truncated: boolean; totalChars: number } {
  const normalizedType = (contentType ?? "").toLowerCase();
  const declaresJson = normalizedType.includes("json");
  const isUnknownType = normalizedType.trim() === "";
  const looksJson = declaresJson || /^\s*[{[]/.test(raw);
  let formatted = raw;
  let isJson = false;
  if (raw && (looksJson || isUnknownType)) {
    try {
      const parsed: unknown = JSON.parse(raw);
      formatted = JSON.stringify(redactSensitiveJson(parsed, requestPath), null, 2);
      isJson = true;
    } catch {
      // Never leak unredacted text to DOM or clipboard when JSON parsing fails on JSON or unknown responses.
      formatted = REDACTED_INVALID_JSON_MESSAGE;
      isJson = false;
    }
  }
  const totalChars = formatted.length;
  if (totalChars > maxChars) {
    return {
      text: `${formatted.slice(0, maxChars)}\n…（已截断）`,
      isJson,
      truncated: true,
      totalChars,
    };
  }
  return { text: formatted, isJson, truncated: false, totalChars };
}

function collectPathParams(path: string, parameters: OpenApiParameterLike[]): OpenApiParameterLike[] {
  const map = new Map<string, OpenApiParameterLike>();
  for (const param of parameters) {
    if (param.in === "path") {
      map.set(param.name, { ...param, required: true });
    }
  }
  for (const match of path.matchAll(/\{([^}]+)\}/g)) {
    const name = match[1];
    if (name && !map.has(name)) {
      map.set(name, { name, in: "path", required: true });
    }
  }
  return [...map.values()];
}

function buildResolvedUrl(
  pathTemplate: string,
  pathValues: Record<string, string>,
  queryParams: OpenApiParameterLike[],
  queryValues: Record<string, string>,
): string {
  const resolvedPath = pathTemplate.replace(/\{([^}]+)\}/g, (_match, name: string) => {
    const val = (pathValues[name] ?? "").trim();
    return val ? encodeURIComponent(val) : `{${name}}`;
  });
  const search = new URLSearchParams();
  for (const param of queryParams) {
    const val = queryValues[param.name] ?? "";
    if (val !== "") {
      search.set(param.name, val);
    }
  }
  const qs = search.toString();
  return qs ? `${resolvedPath}?${qs}` : resolvedPath;
}

function statusBadgeVariant(status: number | null): "success" | "warning" | "destructive" | "info" {
  if (status === null) return "destructive";
  if (status >= 200 && status < 300) return "success";
  if (status >= 400 && status < 500) return "warning";
  if (status >= 500) return "destructive";
  return "info";
}

type TryItResult =
  | {
      kind: "response";
      status: number;
      statusText: string;
      durationMs: number;
      traceId: string;
      bodyText: string;
      isJson: boolean;
      truncated: boolean;
      totalChars: number;
    }
  | {
      kind: "error";
      durationMs: number;
      message: string;
    }
  | {
      kind: "aborted";
      durationMs: number;
    };

export type ApiDocsTryItPanelProps = {
  method: string;
  path: string;
  operation: OpenApiOperationLike;
  schemas: Record<string, OpenApiSchemaLike>;
  fetcher?: typeof fetch;
  fetchWithCsrf?: FetchWithCsrfFn;
};

export function ApiDocsTryItPanel({
  method,
  path,
  operation,
  schemas,
  fetcher,
  fetchWithCsrf,
}: ApiDocsTryItPanelProps) {
  const idPrefix = useId();
  const routeKey = `${method.toLowerCase()} ${path}`;
  const eligibility = useMemo(() => evaluateTryItEligibility(method, path, operation), [method, path, operation]);
  const allParams = operation.parameters ?? [];
  const pathParams = useMemo(() => collectPathParams(path, allParams), [path, allParams]);
  const queryParams = useMemo(() => allParams.filter((param) => param.in === "query"), [allParams]);
  const requestBodySchema = operation.requestBody?.content?.["application/json"]?.schema;
  const hasJsonBody = useMemo(() => {
    const lower = method.toLowerCase();
    return Boolean(requestBodySchema) || (eligibility.allowed && eligibility.isConnectRpc) || (WRITE_BODY_METHODS.has(lower) && Boolean(operation.requestBody?.content?.["application/json"]));
  }, [eligibility, method, operation.requestBody, requestBodySchema]);

  const initialBody = useMemo(() => {
    if (!hasJsonBody) return "";
    const skeleton = buildSchemaSkeleton(requestBodySchema, schemas, MAX_SCHEMA_DEPTH);
    return JSON.stringify(skeleton, null, 2);
  }, [hasJsonBody, requestBodySchema, schemas]);

  const omittedOptionalHint = useMemo(
    () => hasJsonBody && schemaHasOmittedOptionalFields(requestBodySchema, schemas),
    [hasJsonBody, requestBodySchema, schemas],
  );

  const [pathValues, setPathValues] = useState<Record<string, string>>({});
  const [queryValues, setQueryValues] = useState<Record<string, string>>({});
  const [bodyText, setBodyText] = useState(initialBody);
  const [touched, setTouched] = useState<Record<string, boolean>>({});
  const [bodyError, setBodyError] = useState<string | null>(null);
  const [writeConfirmed, setWriteConfirmed] = useState(false);
  const [inFlight, setInFlight] = useState(false);
  const [result, setResult] = useState<TryItResult | null>(null);

  const abortRef = useRef<AbortController | null>(null);
  const fieldRefs = useRef<Record<string, HTMLInputElement | HTMLTextAreaElement | null>>({});

  // Reset form state, confirmation checkbox, and abort any pending request when switching operations.
  useEffect(() => {
    abortRef.current?.abort();
    abortRef.current = null;
    setPathValues({});
    setQueryValues({});
    setBodyText(initialBody);
    setTouched({});
    setBodyError(null);
    setWriteConfirmed(false);
    setInFlight(false);
    setResult(null);
  }, [routeKey, initialBody]);

  // Always abort in-flight calls on unmount (including when collapsing the operation panel).
  useEffect(() => {
    return () => {
      abortRef.current?.abort();
      abortRef.current = null;
    };
  }, []);

  if (!eligibility.allowed) {
    return (
      <section aria-label="在线调试" className="space-y-2 rounded-lg border bg-surface-subtle/50 p-3.5">
        <div className="flex flex-wrap items-center gap-2">
          <Info className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
          <span className="text-sm font-medium">不支持页内直接调试</span>
        </div>
        <p className="text-xs leading-relaxed text-muted-foreground">{eligibility.reason}</p>
      </section>
    );
  }

  const resolvedUrl = buildResolvedUrl(path, pathValues, queryParams, queryValues);
  const upperMethod = method.toUpperCase();

  const validatePathParam = (name: string, value: string): string | null => {
    if (!value.trim()) return `请填写路径参数 ${name}（必填）。`;
    return null;
  };

  const validateQueryParam = (param: OpenApiParameterLike, value: string): string | null => {
    if (param.required && !value.trim()) return `请填写查询参数 ${param.name}（必填）。`;
    return null;
  };

  const validateJsonBody = (raw: string): string | null => {
    if (!hasJsonBody) return null;
    const trimmed = raw.trim();
    if (!trimmed) {
      return eligibility.isConnectRpc
        ? "请填写合法的 JSON 请求体（空请求可填写 {}）。"
        : null;
    }
    try {
      JSON.parse(trimmed);
      return null;
    } catch (error) {
      const detail = error instanceof Error ? error.message : "格式错误";
      return `请求体不是合法的 JSON（${detail}），请检查括号、引号与逗号后重试。`;
    }
  };

  const fieldErrors: Record<string, string | null> = {};
  for (const param of pathParams) {
    fieldErrors[`path:${param.name}`] = validatePathParam(param.name, pathValues[param.name] ?? "");
  }
  for (const param of queryParams) {
    fieldErrors[`query:${param.name}`] = validateQueryParam(param, queryValues[param.name] ?? "");
  }

  const formatJsonBody = () => {
    const error = validateJsonBody(bodyText);
    if (error) {
      setBodyError(error);
      fieldRefs.current.body?.focus();
      return;
    }
    const trimmed = bodyText.trim();
    if (!trimmed) {
      setBodyText("{}");
      setBodyError(null);
      return;
    }
    setBodyText(JSON.stringify(JSON.parse(trimmed), null, 2));
    setBodyError(null);
  };

  const resetJsonBody = () => {
    setBodyText(initialBody);
    setBodyError(null);
  };

  const cancelRequest = () => {
    abortRef.current?.abort();
  };

  const sendRequest = async () => {
    if (inFlight) return;
    // Defense in depth: never send write requests without explicit confirmation.
    if (eligibility.isWrite && !writeConfirmed) return;

    const nextTouched: Record<string, boolean> = {};
    let firstInvalidKey: string | null = null;
    for (const param of pathParams) {
      const key = `path:${param.name}`;
      nextTouched[key] = true;
      if (fieldErrors[key] && !firstInvalidKey) firstInvalidKey = key;
    }
    for (const param of queryParams) {
      const key = `query:${param.name}`;
      nextTouched[key] = true;
      if (fieldErrors[key] && !firstInvalidKey) firstInvalidKey = key;
    }
    const jsonErr = validateJsonBody(bodyText);
    setTouched((prev) => ({ ...prev, ...nextTouched }));
    setBodyError(jsonErr);
    if (firstInvalidKey) {
      fieldRefs.current[firstInvalidKey]?.focus();
      return;
    }
    if (jsonErr) {
      fieldRefs.current.body?.focus();
      return;
    }

    const currentOrigin = window.location.origin;
    let parsedTarget: URL;
    try {
      parsedTarget = new URL(resolvedUrl, currentOrigin);
    } catch {
      setResult({ kind: "error", durationMs: 0, message: "目标请求地址无效，已拒绝发起请求。" });
      return;
    }
    if (parsedTarget.origin !== currentOrigin) {
      setResult({ kind: "error", durationMs: 0, message: "仅允许调用当前控制台同源接口，已拦截跨源请求。" });
      return;
    }

    const controller = new AbortController();
    abortRef.current = controller;
    setInFlight(true);
    setResult(null);
    const startedAt = performance.now();
    const doFetch = fetcher ?? ((...args: Parameters<typeof fetch>) => fetch(...args));
    const doFetchWithCsrf: FetchWithCsrfFn = fetchWithCsrf ?? ((url, buildInit) => platform.fetchWithCsrf(url, buildInit));

    try {
      const trimmedBody = bodyText.trim();
      const sendBody = hasJsonBody && (trimmedBody.length > 0 || eligibility.isConnectRpc);
      const bodyPayload = sendBody ? (trimmedBody || "{}") : undefined;

      let response: Response;
      if (upperMethod === "GET" || upperMethod === "HEAD") {
        response = await doFetch(resolvedUrl, {
          method: upperMethod,
          credentials: "same-origin",
          cache: "no-store",
          signal: controller.signal,
        });
      } else {
        response = await doFetchWithCsrf(resolvedUrl, (csrfToken) => {
          const headers = new Headers();
          headers.set("X-CSRF-Token", csrfToken);
          if (bodyPayload !== undefined) {
            headers.set("Content-Type", "application/json");
          }
          if (eligibility.isConnectRpc) {
            headers.set("Connect-Protocol-Version", "1");
          }
          return {
            method: upperMethod,
            credentials: "same-origin",
            cache: "no-store",
            headers,
            body: bodyPayload,
            signal: controller.signal,
          };
        });
      }

      if (abortRef.current !== controller) return;
      const durationMs = Math.max(0, Math.round(performance.now() - startedAt));
      const traceId = response.headers.get("X-Trace-Id") ?? "";

      if (upperMethod === "HEAD") {
        setResult({
          kind: "response",
          status: response.status,
          statusText: response.statusText,
          durationMs,
          traceId,
          bodyText: "",
          isJson: false,
          truncated: false,
          totalChars: 0,
        });
        return;
      }

      const rawText = await response.text();
      if (abortRef.current !== controller) return;
      const formatted = formatResponseText(rawText, response.headers.get("Content-Type"), MAX_RESPONSE_CHARS, path);
      setResult({
        kind: "response",
        status: response.status,
        statusText: response.statusText,
        durationMs,
        traceId,
        bodyText: formatted.text,
        isJson: formatted.isJson,
        truncated: formatted.truncated,
        totalChars: formatted.totalChars,
      });
    } catch (error) {
      if (abortRef.current !== controller) return;
      const durationMs = Math.max(0, Math.round(performance.now() - startedAt));
      if (error instanceof DOMException && error.name === "AbortError") {
        setResult({ kind: "aborted", durationMs });
      } else if (error instanceof Error && error.name === "AbortError") {
        setResult({ kind: "aborted", durationMs });
      } else {
        setResult({
          kind: "error",
          durationMs,
          message: error instanceof Error ? error.message : "网络请求失败，请检查服务连接后重试。",
        });
      }
    } finally {
      if (abortRef.current !== controller) return;
      abortRef.current = null;
      setInFlight(false);
      // Reset write confirmation after every attempt to prevent accidental repeat mutations.
      setWriteConfirmed(false);
    }
  };

  const confirmCheckboxId = `${idPrefix}-write-confirm`;
  const bodyFieldId = `${idPrefix}-json-body`;
  const bodyErrorId = `${idPrefix}-json-body-error`;

  return (
    <section aria-label="在线调试" className="space-y-3 rounded-lg border bg-surface-subtle/40 p-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-sm font-semibold">在线调试</h3>
          <Badge variant={eligibility.isWrite ? "warning" : "success"}>{eligibility.modeLabel}</Badge>
        </div>
        <span className="text-xs text-muted-foreground">复用当前浏览器会话（自动携带 CSRF，不显示令牌明文）</span>
      </div>

      <div className="flex flex-wrap items-center gap-2 rounded-md border bg-card px-3 py-2">
        <span className="font-mono text-xs font-semibold text-muted-foreground">{upperMethod}</span>
        <code className="inline-code min-w-0 flex-1 break-all whitespace-normal text-xs">{resolvedUrl}</code>
      </div>

      {pathParams.length > 0 && (
        <div className="space-y-2">
          <Label>路径参数</Label>
          <div className="grid gap-3 sm:grid-cols-2">
            {pathParams.map((param) => {
              const key = `path:${param.name}`;
              const inputId = `${idPrefix}-${key}`;
              const errorId = `${inputId}-error`;
              const error = touched[key] ? fieldErrors[key] : null;
              return (
                <div key={key} className="space-y-1">
                  <div className="flex items-center">
                    <Label htmlFor={inputId} className="font-mono text-xs">{param.name}</Label>
                    <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>
                  </div>
                  <Input
                    ref={(el) => { fieldRefs.current[key] = el; }}
                    id={inputId}
                    value={pathValues[param.name] ?? ""}
                    placeholder={param.description || `请输入 ${param.name}`}
                    aria-invalid={error ? "true" : undefined}
                    aria-describedby={error ? errorId : undefined}
                    onChange={(event) => {
                      const val = event.target.value;
                      setPathValues((prev) => ({ ...prev, [param.name]: val }));
                    }}
                    onBlur={() => setTouched((prev) => ({ ...prev, [key]: true }))}
                  />
                  {error && (
                    <p id={errorId} role="alert" className="text-xs text-destructive">
                      {error}
                    </p>
                  )}
                </div>
              );
            })}
          </div>
        </div>
      )}

      {queryParams.length > 0 && (
        <div className="space-y-2">
          <Label>查询参数</Label>
          <div className="grid gap-3 sm:grid-cols-2">
            {queryParams.map((param) => {
              const key = `query:${param.name}`;
              const inputId = `${idPrefix}-${key}`;
              const errorId = `${inputId}-error`;
              const error = touched[key] ? fieldErrors[key] : null;
              return (
                <div key={key} className="space-y-1">
                  <div className="flex items-center">
                    <Label htmlFor={inputId} className="font-mono text-xs">{param.name}</Label>
                    {param.required && <span className="ml-0.5 text-destructive" aria-hidden="true">*</span>}
                  </div>
                  <Input
                    ref={(el) => { fieldRefs.current[key] = el; }}
                    id={inputId}
                    value={queryValues[param.name] ?? ""}
                    placeholder={param.description || (param.required ? `请输入 ${param.name}` : "选填")}
                    aria-invalid={error ? "true" : undefined}
                    aria-describedby={error ? errorId : undefined}
                    onChange={(event) => {
                      const val = event.target.value;
                      setQueryValues((prev) => ({ ...prev, [param.name]: val }));
                    }}
                    onBlur={() => setTouched((prev) => ({ ...prev, [key]: true }))}
                  />
                  {error && (
                    <p id={errorId} role="alert" className="text-xs text-destructive">
                      {error}
                    </p>
                  )}
                </div>
              );
            })}
          </div>
        </div>
      )}

      {hasJsonBody && (
        <div className="space-y-1.5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <Label htmlFor={bodyFieldId}>JSON 请求体</Label>
            <div className="flex flex-wrap items-center gap-1.5">
              <Button type="button" variant="outline" size="sm" onClick={formatJsonBody}>
                <Braces aria-hidden="true" />
                格式化 JSON
              </Button>
              <Button type="button" variant="outline" size="sm" onClick={resetJsonBody}>
                <RotateCcw aria-hidden="true" />
                重置示例
              </Button>
            </div>
          </div>
          <Textarea
            ref={(el) => { fieldRefs.current.body = el; }}
            id={bodyFieldId}
            rows={6}
            spellCheck={false}
            className="font-mono text-xs leading-relaxed"
            value={bodyText}
            aria-invalid={bodyError ? "true" : undefined}
            aria-describedby={bodyError ? bodyErrorId : undefined}
            onChange={(event) => {
              const next = event.target.value;
              setBodyText(next);
              if (bodyError) {
                setBodyError(validateJsonBody(next));
              }
            }}
            onBlur={() => setBodyError(validateJsonBody(bodyText))}
          />
          {omittedOptionalHint && (
            <p className="text-xs text-muted-foreground">
              已默认省略可选字段，避免误清空已保存值；如需显式修改或清空，请手动补充对应键。
            </p>
          )}
          {bodyError && (
            <p id={bodyErrorId} role="alert" className="text-xs text-destructive">
              {bodyError}
            </p>
          )}
        </div>
      )}

      {eligibility.isWrite && (
        <div
          role="status"
          aria-label="写操作风险提示"
          className="space-y-2 rounded-md border border-warning-border bg-warning-surface p-3 text-warning"
        >
          <div className="flex items-start gap-2 text-xs leading-relaxed">
            <AlertTriangle className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
            <span>写操作将使用当前登录身份真实修改实例数据，请确认路径、参数与请求体无误后再发送。</span>
          </div>
          <div className="flex items-center gap-2">
            <Checkbox
              id={confirmCheckboxId}
              checked={writeConfirmed}
              onChange={(event) => setWriteConfirmed(event.target.checked)}
            />
            <Label htmlFor={confirmCheckboxId} className="cursor-pointer text-xs font-medium text-foreground">
              我已知晓此操作将真实修改实例数据
            </Label>
          </div>
        </div>
      )}

      <div className="flex flex-wrap items-center gap-2">
        <Button
          type="button"
          size="sm"
          disabled={inFlight || (eligibility.isWrite && !writeConfirmed)}
          onClick={() => void sendRequest()}
        >
          {inFlight ? <Loader2 className="animate-spin" aria-hidden="true" /> : <Play aria-hidden="true" />}
          {eligibility.isWrite ? "确认发送写请求" : "发送请求"}
        </Button>
        {inFlight && (
          <Button type="button" variant="outline" size="sm" onClick={cancelRequest}>
            <Square aria-hidden="true" />
            取消请求
          </Button>
        )}
      </div>

      {result && result.kind === "aborted" && (
        <div role="status" className="flex flex-wrap items-center gap-2 rounded-md border bg-card px-3 py-2 text-xs text-muted-foreground">
          <Info className="size-4 shrink-0" aria-hidden="true" />
          <span>已取消请求（耗时 {result.durationMs} ms）。</span>
        </div>
      )}

      {result && result.kind === "error" && (
        <div role="alert" className="space-y-1.5 rounded-md border border-danger-border bg-danger-surface p-3 text-destructive">
          <div className="flex flex-wrap items-center gap-2 text-xs font-medium">
            <ShieldAlert className="size-4 shrink-0" aria-hidden="true" />
            <Badge variant="destructive">网络异常</Badge>
            <span className="inline-flex items-center gap-1 tabular-nums text-muted-foreground">
              <Clock className="size-3" aria-hidden="true" />
              {result.durationMs} ms
            </span>
          </div>
          <p className="break-all text-xs leading-relaxed">{result.message}</p>
        </div>
      )}

      {result && result.kind === "response" && (
        <section className="space-y-2 rounded-md border bg-card p-3" aria-label="调试响应结果">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-2">
              <Badge variant={statusBadgeVariant(result.status)}>
                HTTP {result.status}{result.statusText ? ` ${result.statusText}` : ""}
              </Badge>
              <span className="inline-flex items-center gap-1 text-xs tabular-nums text-muted-foreground">
                <Clock className="size-3" aria-hidden="true" />
                {result.durationMs} ms
              </span>
              {result.traceId && (
                <span className="inline-flex min-w-0 flex-wrap items-center gap-1 text-xs text-muted-foreground">
                  <span>X-Trace-Id:</span>
                  <CopyableValue value={result.traceId} label="Trace ID" head={10} tail={6} />
                </span>
              )}
            </div>
            {result.bodyText && <CopyButton value={result.bodyText} label="响应体" text="复制响应" />}
          </div>
          {result.truncated && (
            <p role="status" className="rounded-md border border-warning-border bg-warning-surface px-2.5 py-1.5 text-xs text-warning">
              响应体较大（共 {result.totalChars.toLocaleString("zh-CN")} 字符），已安全截断前 {MAX_RESPONSE_CHARS.toLocaleString("zh-CN")} 字符。
            </p>
          )}
          <pre className="max-h-80 overflow-auto whitespace-pre-wrap break-all rounded-md border bg-surface-subtle/60 p-3 font-mono text-xs leading-relaxed">
            {upperMethod === "HEAD" ? "(HEAD 响应无正文)" : result.bodyText || "(空响应体)"}
          </pre>
        </section>
      )}
    </section>
  );
}
