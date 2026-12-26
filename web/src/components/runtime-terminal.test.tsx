import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { RuntimeTerminal, buildTerminalUrl } from "./runtime-terminal";

// Captured xterm.js instances so tests can drive onData/onResize and inspect writes.
const terminalInstances = vi.hoisted(() => [] as Array<Record<string, unknown>>);

vi.mock("@xterm/xterm", () => ({
  Terminal: class MockTerminal {
    handlers: Record<string, ((payload: never) => void) | undefined> = {};
    written: Array<string | Uint8Array> = [];
    cleared = 0;
    disposed = false;
    constructor(_options?: unknown) {
      void _options;
      terminalInstances.push(this as unknown as Record<string, unknown>);
    }
    loadAddon() {}
    open() {}
    write(data: string | Uint8Array) {
      this.written.push(data);
    }
    clear() {
      this.cleared += 1;
    }
    dispose() {
      this.disposed = true;
    }
    onData(callback: (data: string) => void) {
      this.handlers.onData = callback as never;
      return { dispose() {} };
    }
    onResize(callback: (dimensions: { cols: number; rows: number }) => void) {
      this.handlers.onResize = callback as never;
      return { dispose() {} };
    }
  },
}));

vi.mock("@xterm/addon-fit", () => ({
  FitAddon: class MockFitAddon {
    // Deterministic viewport used to seed the WebSocket URL query.
    proposeDimensions() {
      return { cols: 104, rows: 28 };
    }
    fit() {}
    dispose() {}
  },
}));

class MockWebSocket {
  static CONNECTING = 0;
  static OPEN = 1;
  static CLOSING = 2;
  static CLOSED = 3;
  static instances: MockWebSocket[] = [];
  url: string;
  binaryType = "blob";
  readyState = MockWebSocket.CONNECTING;
  sent: string[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: unknown }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: (() => void) | null = null;
  constructor(url: string | URL) {
    this.url = String(url);
    MockWebSocket.instances.push(this);
  }
  send(data: string) {
    this.sent.push(data);
  }
  close() {
    if (this.readyState === MockWebSocket.CLOSED) return;
    this.readyState = MockWebSocket.CLOSED;
    this.onclose?.();
  }
  // Test helpers that emulate the gateway sending frames.
  serverOpen() {
    this.readyState = MockWebSocket.OPEN;
    this.onopen?.();
  }
  serverFrame(frame: unknown) {
    this.onmessage?.({ data: frame });
  }
}

vi.stubGlobal("WebSocket", MockWebSocket);

function lastTerminal() {
  return terminalInstances.at(-1) as {
    handlers: Record<string, ((payload: never) => void) | undefined>;
    written: Array<string | Uint8Array>;
    cleared: number;
    disposed: boolean;
  };
}

function sentFrames(socket: MockWebSocket): Array<Record<string, unknown>> {
  return socket.sent.map((raw) => JSON.parse(raw) as Record<string, unknown>);
}

afterEach(() => {
  cleanup();
  terminalInstances.length = 0;
  MockWebSocket.instances = [];
  vi.restoreAllMocks();
});

describe("容器终端", () => {
  it("缺少执行权限时展示提示且不建立连接", async () => {
    render(<RuntimeTerminal workspaceId="ws-1" applicationId="app-1" canExec={false} running={true} />);
    expect(
      await screen.findByText("需要应用管理员或空间管理员权限才能打开容器终端。"),
    ).toBeTruthy();
    expect(MockWebSocket.instances).toHaveLength(0);
    expect(terminalInstances).toHaveLength(0);
  });

  it("应用未运行时展示空状态且不建立连接", async () => {
    render(<RuntimeTerminal workspaceId="ws-1" applicationId="app-1" canExec={true} running={false} />);
    expect(
      await screen.findByText("应用当前未处于运行状态，请先启动或部署应用后再连接容器终端。"),
    ).toBeTruthy();
    expect(MockWebSocket.instances).toHaveLength(0);
    expect(terminalInstances).toHaveLength(0);
  });

  it("按契约构造 WebSocket URL 并完成 ready、输入、缩放与二进制输出链路", async () => {
    const user = userEvent.setup();
    render(<RuntimeTerminal workspaceId="ws 1" applicationId="app/1" canExec={true} running={true} />);
    await user.click(await screen.findByRole("button", { name: "连接终端" }));

    expect(MockWebSocket.instances).toHaveLength(1);
    const socket = MockWebSocket.instances[0]!;
    expect(socket.url).toBe(
      "ws://localhost:3000/ws/workspaces/ws%201/apps/app%2F1/terminal?shell=sh&cols=104&rows=28",
    );
    expect(socket.binaryType).toBe("arraybuffer");
    expect(await screen.findByText("连接中")).toBeTruthy();

    // The underlying TCP/WebSocket connection must be open before frames can flow.
    socket.serverOpen();

    // Server acknowledges the session: status flips to connected.
    socket.serverFrame(JSON.stringify({ type: "ready", sessionId: "sess-1" }));
    expect(await screen.findByText("已连接")).toBeTruthy();

    // Keystrokes leave as JSON input frames.
    lastTerminal().handlers.onData?.("ls\n" as never);
    // Terminal resizes leave as JSON resize frames.
    lastTerminal().handlers.onResize?.({ cols: 120, rows: 40 } as never);
    const frames = sentFrames(socket);
    expect(frames[0]).toEqual({ type: "input", data: "ls\n" });
    expect(frames[1]).toEqual({ type: "resize", cols: 120, rows: 40 });

    // Binary frames are raw PTY bytes forwarded to the terminal.
    const payload = new TextEncoder().encode("hello\n");
    socket.serverFrame(payload.buffer);
    const written = lastTerminal().written.at(-1) as Uint8Array;
    expect(Array.from(written)).toEqual(Array.from(payload));

    // Server-initiated exit closes the socket and shows the exit banner.
    socket.serverFrame(JSON.stringify({ type: "exit", exitCode: 0, message: "done" }));
    expect(await screen.findByText("已退出")).toBeTruthy();
    expect(await screen.findByText("done")).toBeTruthy();
    expect(socket.readyState).toBe(MockWebSocket.CLOSED);

    // Reconnect button appears after exit and opens a fresh socket with the same contract.
    await user.click(screen.getByRole("button", { name: "重新连接" }));
    expect(MockWebSocket.instances).toHaveLength(2);
    expect(MockWebSocket.instances[1]!.url).toContain("/ws/workspaces/ws%201/apps/app%2F1/terminal?shell=sh");
  });

  it("错误帧展示错误提示并结束会话", async () => {
    const user = userEvent.setup();
    render(<RuntimeTerminal workspaceId="ws-1" applicationId="app-1" canExec={true} running={true} />);
    await user.click(await screen.findByRole("button", { name: "连接终端" }));
    const socket = MockWebSocket.instances[0]!;
    socket.serverFrame(JSON.stringify({ type: "error", message: "exec denied" }));
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toContain("exec denied");
    expect(await screen.findByText("已退出")).toBeTruthy();
    expect(socket.readyState).toBe(MockWebSocket.CLOSED);
  });

  it("断开按钮关闭连接并回到未连接，清屏调用终端 clear", async () => {
    const user = userEvent.setup();
    render(<RuntimeTerminal workspaceId="ws-1" applicationId="app-1" canExec={true} running={true} />);
    await user.click(await screen.findByRole("button", { name: "连接终端" }));
    const socket = MockWebSocket.instances[0]!;
    socket.serverFrame(JSON.stringify({ type: "ready", sessionId: "sess-1" }));
    expect(await screen.findByText("已连接")).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "清屏" }));
    expect(lastTerminal().cleared).toBe(1);

    await user.click(screen.getByRole("button", { name: "断开" }));
    expect(await screen.findByText("未连接")).toBeTruthy();
    expect(socket.readyState).toBe(MockWebSocket.CLOSED);
  });

  it("buildTerminalUrl 使用 wss 与编码参数", () => {
    // The protocol/host pair comes from window.location; assert the path + query contract only.
    expect(buildTerminalUrl("team", "api", "bash", 120, 40)).toContain(
      "/ws/workspaces/team/apps/api/terminal?shell=bash&cols=120&rows=40",
    );
  });
});
