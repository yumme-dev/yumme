// 通用格式化工具：字节单位、相对时间、短 ID、合规标识建议与实体首字母图标。

export function formatBytes(value: number | bigint | undefined): string {
  if (value === undefined) return "—";
  const bytes = typeof value === "bigint" ? Number(value) : value;
  if (!Number.isFinite(bytes) || bytes < 0) return "—";
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KiB`;
  if (bytes < 1024 * 1024 * 1024) return `${(bytes / (1024 * 1024)).toFixed(2)} MiB`;
  return `${(bytes / (1024 * 1024 * 1024)).toFixed(2)} GiB`;
}

export type RelativeTimeOptions = {
  // Clamp future clock skew to "刚刚" for past-only timestamps (e.g. last reported/observed).
  clampFuture?: boolean;
};

export function formatRelativeTime(value?: string, options?: RelativeTimeOptions): string {
  if (!value) return "—";
  const parsed = Date.parse(value);
  if (!Number.isFinite(parsed)) return "—";
  const diffSec = Math.round((Date.now() - parsed) / 1000);
  if (diffSec < 0) {
    if (options?.clampFuture) return "刚刚";
    const abs = Math.abs(diffSec);
    if (abs < 60) return `${abs} 秒后`;
    if (abs < 3600) return `${Math.floor(abs / 60)} 分钟后`;
    if (abs < 86400) return `${Math.floor(abs / 3600)} 小时后`;
    return `${Math.floor(abs / 86400)} 天后`;
  }
  if (diffSec < 15) return "刚刚";
  if (diffSec < 60) return `${diffSec} 秒前`;
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)} 分钟前`;
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)} 小时前`;
  if (diffSec < 86400 * 30) return `${Math.floor(diffSec / 86400)} 天前`;
  return new Intl.DateTimeFormat("zh-CN", { dateStyle: "medium" }).format(parsed);
}

export function shortValue(value: string, head = 12, tail = 6): string {
  if (!value) return "—";
  if (value.length <= head + tail + 2) return value;
  return `${value.slice(0, head)}…${value.slice(-tail)}`;
}

export function shortCommit(sha?: string): string {
  const trimmed = (sha ?? "").trim();
  if (!trimmed) return "";
  return trimmed.slice(0, 7);
}

export function formatGitRef(branch?: string, commitSha?: string): string {
  const b = (branch ?? "").trim();
  const c = shortCommit(commitSha);
  if (b && c) return `${b}@${c}`;
  return b || c;
}

// 从用户输入的工作空间显示名推导合规的 slug 建议（小写字母开头，最长 30 位，无连续 --）。
export function suggestSlug(name: string): string {
  const cleaned = name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "")
    .replace(/--+/g, "-");
  if (!cleaned) return "";
  const withAlpha = /^[a-z]/.test(cleaned) ? cleaned : `ws-${cleaned}`;
  return withAlpha.slice(0, 30).replace(/-+$/g, "");
}

export function entityInitial(name: string): string {
  const trimmed = name.trim();
  if (!trimmed) return "Y";
  return trimmed.slice(0, 1).toUpperCase();
}
