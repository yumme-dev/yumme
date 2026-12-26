import { ExternalLink } from "lucide-react";
import { CopyButton } from "./copyable-value";

export const CLI_RELEASES_URL = "https://github.com/yumme-dev/yumme/releases/latest";

export function cliInstallCommand(origin?: string): string {
  const base = origin ? origin.replace(/\/+$/, "") : "https://your-yumme-host";
  return `curl -fsSL ${base}/install-cli.sh | sh`;
}

export function cliLoginCommand(origin?: string): string {
  return `yumme auth login --server ${origin || "https://your-yumme-host"}`;
}

// Compact installation hint for macOS / Linux users who do not have the yumme CLI installed yet.
export function CliInstallCommandBlock({ origin }: { origin?: string }) {
  const resolvedOrigin = origin ?? (typeof window !== "undefined" ? window.location.origin : "");
  const command = cliInstallCommand(resolvedOrigin);

  return (
    <div className="space-y-1.5">
      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground">
        <span>安装 CLI（macOS / Linux，amd64 / arm64）</span>
        <a
          href={CLI_RELEASES_URL}
          target="_blank"
          rel="noreferrer"
          className="inline-flex items-center gap-1 text-primary underline-offset-4 hover:underline"
        >
          GitHub Releases 下载
          <ExternalLink className="size-3" aria-hidden="true" />
        </a>
      </div>
      <div className="flex flex-wrap items-center justify-between gap-2 rounded-md border bg-card px-3 py-2">
        <code className="min-w-0 flex-1 break-all text-xs">{command}</code>
        <CopyButton value={command} label="CLI 安装命令" />
      </div>
      <p className="text-xs text-muted-foreground">
        自动识别系统与架构并校验 SHA-256，安装至 <code>/usr/local/bin</code> 或 <code>~/.local/bin</code>（无需 sudo）。
      </p>
    </div>
  );
}
