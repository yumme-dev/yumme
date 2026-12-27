export type ScopeRisk = "read" | "write" | "sensitive" | "high";

export type ScopeDefinition = {
  code: string;
  title: string;
  description: string;
  risk: ScopeRisk;
};

export type ScopeGroup = {
  parent: string;
  title: string;
  description: string;
  children: ScopeDefinition[];
};

export const OFFLINE_ACCESS_SCOPE = "offline_access";

export const SCOPE_GROUPS: ScopeGroup[] = [
  {
    parent: "workspace",
    title: "工作空间",
    description: "查看或管理你有权访问的工作空间及成员。",
    children: [
      {
        code: "workspace:read",
        title: "查看工作空间",
        description: "查看工作空间列表、详情、成员列表与空间审计记录。",
        risk: "read",
      },
      {
        code: "workspace:write",
        title: "管理工作空间",
        description: "修改工作空间设置、归档空间以及增删成员或调整角色。",
        risk: "write",
      },
    ],
  },
  {
    parent: "app",
    title: "应用与部署",
    description: "按职责细粒度授权应用查询、部署交付、配置、密钥与管理操作。",
    children: [
      {
        code: "app:read",
        title: "查看应用与观测",
        description: "查看应用列表、配置、构建记录、日志、指标、部署状态及预检。",
        risk: "read",
      },
      {
        code: "app:deploy",
        title: "构建与部署",
        description: "上传源码、触发/取消/重试构建、创建/提升/回滚部署及启停应用。",
        risk: "write",
      },
      {
        code: "app:config",
        title: "运行与构建配置",
        description: "修改应用说明、构建/Git 配置、运行配置以及数据库备份与恢复策略。",
        risk: "write",
      },
      {
        code: "app:secret",
        title: "密钥与敏感数据",
        description: "管理构建密钥、查看连接凭据明文、下载备份文件以及打开容器终端。",
        risk: "sensitive",
      },
      {
        code: "app:manage",
        title: "管理应用与成员",
        description: "创建、归档或删除应用与持久卷，以及管理应用成员授权。",
        risk: "high",
      },
    ],
  },
  {
    parent: "platform",
    title: "平台全局管理",
    description: "仅全局管理员可授权；日常开发与 CI/CD 不建议授予。",
    children: [
      {
        code: "platform:read",
        title: "查看平台信息",
        description: "查看用户、集群、镜像仓库、系统状态、OAuth 客户端、OIDC 身份源与全局审计。",
        risk: "read",
      },
      {
        code: "platform:write",
        title: "管理平台与创建空间",
        description: "创建工作空间、管理用户、集群、镜像仓库、模板、平台升级与身份配置。",
        risk: "high",
      },
    ],
  },
];

export const ALL_BUSINESS_SCOPES = SCOPE_GROUPS.flatMap((group) => [
  group.parent,
  ...group.children.map((child) => child.code),
]);

export const DEFAULT_READ_ONLY_SCOPES = ["workspace:read", "app:read"];

export const SCOPE_PRESETS = [
  { id: "readonly", label: "只读查看", scopes: ["workspace:read", "app:read"] },
  { id: "cicd", label: "CI/CD 构建部署", scopes: ["workspace:read", "app:read", "app:deploy"] },
  { id: "dev", label: "日常开发读写", scopes: ["workspace", "app"] },
  { id: "all", label: "全部权限", scopes: ["workspace", "app", "platform"] },
] as const;

const VALID_BUSINESS_SET = new Set(ALL_BUSINESS_SCOPES);

const SCOPE_TITLE_MAP = new Map<string, string>([
  ...SCOPE_GROUPS.map((group) => [group.parent, `${group.title}全部权限`] as const),
  ...SCOPE_GROUPS.flatMap((group) => group.children.map((child) => [child.code, child.title] as const)),
  [OFFLINE_ACCESS_SCOPE, "离线自动续期"],
]);

export function scopeTitle(code: string): string {
  return SCOPE_TITLE_MAP.get(code) ?? code;
}

export function isPlatformScope(code: string): boolean {
  return code === "platform" || code.startsWith("platform:");
}

export function hasPlatformScopes(scopes: string[]): boolean {
  return scopes.some(isPlatformScope);
}

export function satisfies(granted: string[], required: string): boolean {
  if (!VALID_BUSINESS_SET.has(required)) return false;
  return granted.some((g) => VALID_BUSINESS_SET.has(g) && (g === required || required.startsWith(`${g}:`)));
}

export function expandScopes(scopes: string[]): string[] {
  const leafCodes = SCOPE_GROUPS.flatMap((group) => group.children.map((child) => child.code));
  return leafCodes.filter((leaf) => satisfies(scopes, leaf));
}

export function canonicalizeScopes(scopes: string[]): string[] {
  const present = new Set(scopes.filter((scope) => VALID_BUSINESS_SET.has(scope)));
  for (const group of SCOPE_GROUPS) {
    if (!present.has(group.parent) && group.children.every((child) => present.has(child.code))) {
      present.add(group.parent);
    }
  }
  const result: string[] = [];
  for (const candidate of ALL_BUSINESS_SCOPES) {
    if (!present.has(candidate)) continue;
    if (satisfies(result, candidate)) continue;
    result.push(candidate);
  }
  return result;
}

export function businessScopes(scopes: string[]): string[] {
  return scopes.filter((scope) => scope !== OFFLINE_ACCESS_SCOPE);
}

export function isReadOnlyScopes(scopes: string[]): boolean {
  const leaves = expandScopes(scopes);
  if (leaves.length === 0) return true;
  return leaves.every((leaf) => leaf.endsWith(":read"));
}

export function hasHighRiskScopes(scopes: string[]): boolean {
  const leaves = expandScopes(scopes);
  return leaves.includes("app:manage") || leaves.includes("platform:write");
}

export function hasSensitiveScopes(scopes: string[]): boolean {
  return expandScopes(scopes).includes("app:secret");
}

export function summarizeScopes(rawScopes: string[]): {
  label: string;
  tone: "secondary" | "warning" | "destructive";
} {
  const scopes = canonicalizeScopes(businessScopes(rawScopes));
  if (scopes.length === 0) return { label: "无业务权限", tone: "secondary" };
  if (isReadOnlyScopes(scopes)) return { label: "只读", tone: "secondary" };
  if (scopes.some((s) => s === "platform" || s === "platform:write")) {
    return { label: "含平台管理", tone: "destructive" };
  }
  if (
    scopes.length === 2 &&
    scopes[0] === "workspace" &&
    scopes[1] === "app"
  ) {
    return { label: "日常开发读写", tone: "warning" };
  }
  if (
    scopes.length === 3 &&
    scopes[0] === "workspace:read" &&
    scopes[1] === "app:read" &&
    scopes[2] === "app:deploy"
  ) {
    return { label: "CI/CD 构建部署", tone: "warning" };
  }
  return { label: "自定义读写", tone: "warning" };
}
