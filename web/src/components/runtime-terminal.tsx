import { useCallback, useEffect, useRef, useState } from "react";
import { Terminal, type ITheme } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
// Static CSS import keeps strict CSP happy: xterm ships no runtime style injection.
import "@xterm/xterm/css/xterm.css";
import { Eraser, PlugZap, RefreshCw, SquareTerminal, Unplug } from "lucide-react";
import type { RuntimePod } from "../gen/platform/v1/deployment_pb";
import type { StatusTone } from "../lib/status";
import { useTheme } from "../lib/theme";
import { shortValue } from "../lib/format";
import { Empty, Notice } from "./console-kit";
import { PodContextBar } from "./runtime-pods";
import { StatusBadge } from "./status-badge";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";

export type TerminalShell = "sh" | "bash";
export type TerminalStatus = "idle" | "connecting" | "connected" | "exited";

// Select sentinel for "let the gateway pick a ready replica" (Radix items need non-empty values).
const ALL_PODS_VALUE = "__all_pods__";

const STATUS_META: Record<TerminalStatus, { label: string; tone: StatusTone; pulse?: boolean }> = {
  idle: { label: "未连接", tone: "neutral" },
  connecting: { label: "连接中", tone: "info", pulse: true },
  connected: { label: "已连接", tone: "success" },
  exited: { label: "已退出", tone: "warning" },
};

/** Server → client JSON control frames (binary frames carry raw terminal bytes). */
type TerminalControlFrame =
  | { type: "ready"; sessionId: string }
  | { type: "exit"; exitCode?: number; message?: string }
  | { type: "error"; message: string };

/**
 * Builds the terminal WebSocket URL following the gateway contract:
 * `${protocol}//${host}/ws/workspaces/:workspaceId/apps/:appId/terminal?shell=..&cols=..&rows=..`.
 * `pod`, `environmentId` and `deploymentName` are optional: whenever non-empty they are
 * appended as `&pod=..`, `&environment_id=..` and `&deployment=..`; omitting them preserves
 * the exact original URL.
 */
export function buildTerminalUrl(
  workspaceId: string,
  applicationId: string,
  shell: TerminalShell,
  cols: number,
  rows: number,
  pod?: string,
  environmentId?: string,
  deploymentName?: string,
): string {
  const protocol = window.location.protocol === "https:" ? "wss:" : "ws:";
  const podQuery = pod ? `&pod=${encodeURIComponent(pod)}` : "";
  const envQuery = environmentId ? `&environment_id=${encodeURIComponent(environmentId)}` : "";
  const deploymentQuery = deploymentName ? `&deployment=${encodeURIComponent(deploymentName)}` : "";
  return `${protocol}//${window.location.host}/ws/workspaces/${encodeURIComponent(workspaceId)}/apps/${encodeURIComponent(applicationId)}/terminal?shell=${shell}&cols=${cols}&rows=${rows}${podQuery}${envQuery}${deploymentQuery}`;
}

// Resolve semantic palette entries at call time so the terminal follows the
// console theme. Fallbacks mirror the dark-default tokens in console.css so
// the palette stays correct even before styles (or the DOM) are available.
function terminalTheme(): ITheme {
  const read = (name: string, fallback: string) => {
    if (typeof window === "undefined" || typeof window.getComputedStyle !== "function") return fallback;
    const value = window.getComputedStyle(document.documentElement).getPropertyValue(name).trim();
    return value || fallback;
  };
  return {
    background: read("--log-surface", "#0d1117"),
    foreground: read("--foreground", "#f1f5f9"),
    cursor: read("--primary", "#10b981"),
    cursorAccent: read("--primary-foreground", "#04130d"),
    selectionBackground: read("--accent", "#1b222c"),
  };
}

/**
 * Interactive container web terminal for one running application instance.
 * Talks to the control-plane WebSocket bridge (`w7`) which proxies to `pods/exec`.
 */
export function RuntimeTerminal({
  workspaceId,
  applicationId,
  canExec,
  running,
  pods,
  podItems,
  podColorMap,
  desiredReplicas,
  environmentId,
  environmentSlug,
  deploymentName,
  selectedPod,
  onSelectPod,
  onRequestPodChange,
  onStatusChange,
  disconnectNonce,
  canReadLogs,
  onOpenEvents,
  onOpenDetail,
  onSwitchToLogs,
}: {
  workspaceId: string;
  applicationId: string;
  canExec: boolean;
  running: boolean;
  /** Known pod instances for multi-replica apps; omit (or keep <= 1) for the single-instance UI. */
  pods?: string[];
  /** Optional rich pod snapshots used to render the shared PodContextBar above the shell bar. */
  podItems?: readonly RuntimePod[];
  /** Optional color map matching the upper pod table and multi-pod monitoring charts. */
  podColorMap?: ReadonlyMap<string, string>;
  desiredReplicas?: number;
  /** Target deployment environment ID forwarded as `environment_id` on the WebSocket URL. */
  environmentId?: string;
  /** Human-readable environment slug shown in the terminal header. */
  environmentSlug?: string;
  /** Target deployment slot name forwarded as `deployment` on the WebSocket URL. */
  deploymentName?: string;
  /** Pod pre-selected from shared pod context; when provided the page owns the selection. */
  selectedPod?: string;
  /** Reports pod selection changes back to the page in controlled mode. */
  onSelectPod?: (name: string) => void;
  /** Optional guard hook invoked when switching pods while a terminal session is active. */
  onRequestPodChange?: (name: string) => void;
  /** Reports terminal connection state changes so the page can protect active sessions. */
  onStatusChange?: (status: TerminalStatus) => void;
  /** Incrementing this counter cleanly disconnects any active session after user confirmation. */
  disconnectNonce?: number;
  /** Controls visibility of the quick cross-link back to Logs inside PodContextBar. */
  canReadLogs?: boolean;
  onOpenEvents?: (pod: RuntimePod) => void;
  onOpenDetail?: (pod: RuntimePod) => void;
  onSwitchToLogs?: (podName: string) => void;
}) {
  const [shell, setShell] = useState<TerminalShell>("sh");
  const [localPod, setLocalPod] = useState("");
  const podSelection = selectedPod !== undefined ? selectedPod : localPod;
  function choosePod(name: string) {
    if (onSelectPod) onSelectPod(name);
    else setLocalPod(name);
  }
  const [status, setStatus] = useState<TerminalStatus>("idle");
  const [banner, setBanner] = useState<{ tone: "info" | "error"; text: string } | null>(null);
  const viewportRef = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const socketRef = useRef<WebSocket | null>(null);
  const lastNonceRef = useRef(disconnectNonce ?? 0);
  const { resolved } = useTheme();

  // Ignore a pod selection that disappeared from the discovered list; empty means the gateway picks a ready replica.
  const podNames = podItems && podItems.length > 0 ? podItems.map((pod) => pod.name).filter(Boolean) : pods;
  const effectivePod = podSelection && podNames?.includes(podSelection) ? podSelection : "";
  const showContextBar = Boolean(podItems && podItems.length > 0);
  const sessionActive = status === "connecting" || status === "connected";

  useEffect(() => {
    onStatusChange?.(status);
  }, [status, onStatusChange]);

  function handlePodChoice(nextPod: string) {
    if (sessionActive && onRequestPodChange && nextPod && nextPod !== effectivePod) {
      onRequestPodChange(nextPod);
      return;
    }
    choosePod(nextPod);
  }

  // Send a JSON control frame; silently drops when the socket is not usable.
  const sendFrame = useCallback((frame: unknown) => {
    const socket = socketRef.current;
    if (socket && socket.readyState === WebSocket.OPEN) socket.send(JSON.stringify(frame));
  }, []);

  // Live theme sync: re-resolve the xterm palette whenever the resolved theme
  // flips, so an already-mounted terminal switches palettes without being
  // disposed or disconnected. The `options` guard also tolerates test doubles
  // that do not implement the full Terminal surface.
  useEffect(() => {
    const term = termRef.current;
    if (term?.options) term.options.theme = terminalTheme();
  }, [resolved]);

  // Create and own the xterm.js instance for the lifetime of an exec-enabled runtime view.
  useEffect(() => {
    if (!canExec || !running) return;
    const viewport = viewportRef.current;
    if (!viewport) return;
    const term = new Terminal({
      fontSize: 12,
      fontFamily: "ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace",
      cursorBlink: true,
      scrollback: 5000,
      theme: terminalTheme(),
    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.open(viewport);

    // Forward keystrokes as JSON input frames; keep the server side size in sync.
    term.onData((data) => sendFrame({ type: "input", data }));
    term.onResize(({ cols, rows }) => sendFrame({ type: "resize", cols, rows }));

    const observer = new ResizeObserver(() => {
      try {
        fit.fit();
      } catch {
        // Fitting can throw before the terminal has measurable dimensions; safe to skip.
      }
    });
    observer.observe(viewport);
    termRef.current = term;
    fitRef.current = fit;

    return () => {
      observer.disconnect();
      socketRef.current?.close();
      socketRef.current = null;
      term.dispose();
      termRef.current = null;
      fitRef.current = null;
    };
  }, [canExec, running, sendFrame]);

  const disconnect = useCallback(() => {
    setStatus("idle");
    setBanner(null);
    socketRef.current?.close();
    socketRef.current = null;
  }, []);

  useEffect(() => {
    const next = disconnectNonce ?? 0;
    if (next > lastNonceRef.current) {
      lastNonceRef.current = next;
      disconnect();
    }
  }, [disconnectNonce, disconnect]);

  const connect = useCallback(() => {
    const term = termRef.current;
    const fit = fitRef.current;
    if (!term || !fit) return;
    socketRef.current?.close();
    setBanner(null);
    setStatus("connecting");

    // Seed the URL query with the current viewport size so the remote PTY starts right-sized.
    let dimensions: { cols: number; rows: number } | undefined;
    try {
      dimensions = fit.proposeDimensions() ?? undefined;
    } catch {
      dimensions = undefined;
    }
    const cols = dimensions?.cols ?? 80;
    const rows = dimensions?.rows ?? 24;

    const socket = new WebSocket(
      buildTerminalUrl(
        workspaceId,
        applicationId,
        shell,
        cols,
        rows,
        effectivePod || undefined,
        environmentId || undefined,
        deploymentName || undefined,
      ),
    );
    socket.binaryType = "arraybuffer";
    socketRef.current = socket;

    socket.onmessage = (event: MessageEvent) => {
      if (typeof event.data === "string") {
        // Text frames are JSON control messages; anything unparseable is ignored defensively.
        let frame: TerminalControlFrame | null = null;
        try {
          frame = JSON.parse(event.data) as TerminalControlFrame;
        } catch {
          return;
        }
        if (!frame || typeof frame !== "object") return;
        if (frame.type === "ready") {
          setStatus("connected");
        } else if (frame.type === "exit") {
          setStatus("exited");
          setBanner({ tone: "info", text: frame.message || "远程 Shell 已退出。" });
          socket.close();
        } else if (frame.type === "error") {
          setStatus("exited");
          setBanner({ tone: "error", text: frame.message || "终端会话发生错误。" });
          socket.close();
        }
        return;
      }
      // Binary frames are raw PTY output bytes.
      term.write(new Uint8Array(event.data as ArrayBuffer));
    };
    socket.onerror = () => {
      setBanner({ tone: "error", text: "无法建立终端连接，请确认应用运行状态后重试。" });
    };
    socket.onclose = () => {
      socketRef.current = null;
      // A clean manual disconnect (already "idle") keeps its state; everything else reads as exited.
      setStatus((current) => (current === "idle" ? current : "exited"));
    };
  }, [applicationId, effectivePod, environmentId, deploymentName, shell, workspaceId]);

  if (!canExec) {
    return (
      <section className="section space-y-4" aria-label="容器终端">
        <Notice>需要应用管理员或空间管理员权限才能打开容器终端。</Notice>
      </section>
    );
  }

  if (!running) {
    return (
      <section className="section space-y-4" aria-label="容器终端">
        <Empty
          icon={<SquareTerminal />}
          title="容器终端暂不可用"
          description="应用当前未处于运行状态，请先启动或部署应用后再连接容器终端。"
        />
      </section>
    );
  }

  const meta = STATUS_META[status];

  return (
    <section className="section space-y-4" aria-label="容器终端">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <div className="flex flex-wrap items-center gap-2">
            <h3 className="section-title">容器终端</h3>
            {environmentSlug && (
              <Badge variant="outline" className="font-mono">
                {environmentSlug}
              </Badge>
            )}
            {deploymentName && deploymentName !== "default" && (
              <Badge variant="outline" className="font-mono">
                {deploymentName}
              </Badge>
            )}
          </div>
          <p className="mt-0.5 text-xs text-muted-foreground">
            通过控制面 WebSocket 直连应用容器内的交互式 Shell，会话建立与断开均记入审计日志。
          </p>
        </div>
        <StatusBadge label={meta.label} tone={meta.tone} pulse={meta.pulse} />
      </div>

      {showContextBar && podItems && (
        <PodContextBar
          mode="terminal"
          pods={podItems}
          selectedPodName={effectivePod || podItems[0]?.name || ""}
          podColorMap={podColorMap}
          canReadLogs={Boolean(canReadLogs)}
          canExec={canExec}
          selectorLabel="目标副本"
          onSelectPod={handlePodChoice}
          onOpenEvents={onOpenEvents}
          onOpenDetail={onOpenDetail}
          onCrossSwitch={onSwitchToLogs}
        />
      )}

      <div className="flex flex-wrap items-center gap-2">
        <Select value={shell} onValueChange={(value) => setShell(value === "bash" ? "bash" : "sh")}>
          <SelectTrigger className="w-40" aria-label="Shell 类型">
            <SelectValue placeholder="选择 Shell" />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="sh">/bin/sh</SelectItem>
            <SelectItem value="bash">/bin/bash</SelectItem>
          </SelectContent>
        </Select>

        {!showContextBar && podNames && (podNames.length > 1 || Boolean(effectivePod)) && (
          <Select
            value={effectivePod || ALL_PODS_VALUE}
            onValueChange={(value) => handlePodChoice(value === ALL_PODS_VALUE ? "" : value)}
          >
            <SelectTrigger className="w-56" aria-label="目标副本">
              <SelectValue placeholder="选择副本" />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value={ALL_PODS_VALUE}>自动选择就绪副本</SelectItem>
              {podNames.map((item) => (
                <SelectItem key={item} value={item}>
                  {shortValue(item, 12, 6)}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}

        <Button size="sm" disabled={sessionActive} onClick={connect}>
          {status === "idle" ? <PlugZap /> : <RefreshCw />}
          {status === "idle" ? "连接终端" : "重新连接"}
        </Button>
        <Button size="sm" variant="outline" disabled={!sessionActive} onClick={disconnect}>
          <Unplug />
          断开
        </Button>
        <Button size="sm" variant="outline" onClick={() => termRef.current?.clear()}>
          <Eraser />
          清屏
        </Button>
      </div>

      {desiredReplicas !== undefined && desiredReplicas > 1 && !(pods && pods.length > 1) && (
        <p className="text-xs text-muted-foreground">
          应用配置了 {desiredReplicas} 个副本；实例列表加载完成后可在此选择要连接的目标实例。
        </p>
      )}

      {banner && (
        <Notice tone={banner.tone === "error" ? "error" : "neutral"}>{banner.text}</Notice>
      )}

      <div className="overflow-hidden rounded-lg border border-border bg-log-surface p-2">
        <div ref={viewportRef} className="h-[420px] min-h-[320px] w-full" />
      </div>
    </section>
  );
}
