import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi, type MockInstance } from "vitest";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import {
  CreateNotificationChannelResponseSchema,
  DeleteNotificationChannelResponseSchema,
  TestNotificationChannelResponseSchema,
  UpdateNotificationChannelResponseSchema,
} from "../gen/platform/v1/notification_pb";
import { ListWorkspacesResponseSchema } from "../gen/platform/v1/resources_pb";
import { platform } from "../lib/platform";
import { SessionContext } from "../lib/queries";
import { TooltipProvider } from "../components/ui/tooltip";
import { NotificationsPage } from "./notifications";
import type { ReactNode } from "react";

// Radix Select opens a focus-trapped portal that deadlocks jsdom's focus event
// adjustment (same pattern as cluster-machines.test.tsx).
vi.mock("../components/ui/select", async () => {
  const React = await import("react");
  type SelectState = {
    value?: string;
    disabled?: boolean;
    onValueChange?: (next: string) => void;
    labels: React.MutableRefObject<Map<string, string>>;
  };
  const SelectContext = React.createContext<SelectState>({ labels: { current: new Map() } });
  const textOf = (node: ReactNode): string => {
    if (typeof node === "string" || typeof node === "number") return String(node);
    if (Array.isArray(node)) return node.map(textOf).join("");
    if (React.isValidElement(node)) return textOf((node.props as { children?: ReactNode }).children);
    return "";
  };
  const collectLabels = (node: ReactNode, map: Map<string, string>) => {
    React.Children.forEach(node, (child) => {
      if (!React.isValidElement(child)) return;
      const props = child.props as { value?: string; children?: ReactNode };
      if (typeof props.value === "string") map.set(props.value, textOf(props.children));
      if (props.children) collectLabels(props.children, map);
    });
  };
  const Select = ({
    value,
    disabled,
    onValueChange,
    children,
  }: {
    value?: string;
    disabled?: boolean;
    onValueChange?: (next: string) => void;
    children?: ReactNode;
  }) => {
    const labels = React.useRef(new Map<string, string>());
    labels.current.clear();
    collectLabels(children, labels.current);
    return React.createElement(
      SelectContext.Provider,
      { value: { value, disabled, onValueChange, labels } },
      React.createElement("div", { "data-slot": "select-mock" }, children),
    );
  };
  const SelectTrigger = ({ children, disabled, ...rest }: { children?: ReactNode; disabled?: boolean } & Record<string, unknown>) => {
    const state = React.useContext(SelectContext);
    return React.createElement("button", { type: "button", role: "combobox", disabled: disabled ?? state.disabled, ...rest }, children);
  };
  const SelectValue = ({ placeholder }: { placeholder?: string }) => {
    const state = React.useContext(SelectContext);
    const label = state.value !== undefined ? state.labels.current.get(state.value) ?? state.value : "";
    return React.createElement("span", null, label || placeholder || "");
  };
  const SelectContent = ({ children }: { children?: ReactNode }) =>
    React.createElement("div", { role: "listbox" }, children);
  const SelectItem = ({ value, children }: { value: string; children?: ReactNode }) => {
    const state = React.useContext(SelectContext);
    return React.createElement(
      "button",
      {
        type: "button",
        role: "option",
        "aria-selected": state.value === value,
        onClick: () => {
          if (!state.disabled) state.onValueChange?.(value);
        },
      },
      children,
    );
  };
  return { Select, SelectTrigger, SelectValue, SelectContent, SelectItem };
});

function sessionUser() {
  const session = create(GetSessionResponseSchema, {
    csrfToken: "csrf",
    user: { id: "u1", username: "ops", status: "ACTIVE", authVersion: 1n },
  });
  return session.user!;
}

function mountPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  render(
    <QueryClientProvider client={client}>
      <SessionContext.Provider value={sessionUser()}>
        <TooltipProvider>
          <NotificationsPage />
        </TooltipProvider>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
  return client;
}

function channelRecord(overrides: Record<string, unknown> = {}) {
  return {
    id: "ch-1",
    name: "运维飞书群",
    channelType: "FEISHU",
    enabled: true,
    scopeMode: "SELECTED_WORKSPACES",
    events: ["DEPLOY_FAILED", "BACKUP_FAILED"],
    workspaceIds: ["w1"],
    configSummary: "feishu: open.feishu.cn/hook/***（已脱敏）",
    revision: 3n,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-02T00:00:00Z",
    ...overrides,
  };
}

function deliveryRecord(overrides: Record<string, unknown> = {}) {
  return {
    id: "dl-1",
    channelId: "ch-1",
    eventType: "DEPLOY_FAILED",
    workspaceId: "w1",
    applicationId: "a1",
    clusterId: "",
    state: "SUCCEEDED",
    attemptCount: 1,
    lastError: "",
    sentAt: "2026-01-03T08:00:00Z",
    createdAt: "2026-01-03T08:00:00Z",
    ...overrides,
  };
}

const workspaces = [
  { id: "w1", name: "平台一组", slug: "team-a", revision: 1n },
  { id: "w2", name: "平台二组", slug: "team-b", revision: 1n },
];

function transport(overrides?: (methodName: string) => Record<string, unknown> | undefined): MockInstance {
  return vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values = overrides?.(method.name)
      ?? (method.name === "ListWorkspaces" ? { workspaces }
        : method.name === "ListNotificationChannels" ? { channels: [channelRecord()] }
        : method.name === "ListNotificationDeliveries" ? { deliveries: [deliveryRecord()], nextCursor: "" }
        : {});
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
}

afterEach(() => {
  cleanup();
  document.body.style.pointerEvents = "";
  vi.restoreAllMocks();
});

describe("通知渠道页面", () => {
  it("列表加载失败时展示错误提示与重新加载入口", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      if (method.name === "ListNotificationChannels") throw new Error("控制面连接中断");
      const values = method.name === "ListNotificationDeliveries" ? { deliveries: [], nextCursor: "" } : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    mountPage();
    const notice = await screen.findByText("控制面连接中断");
    expect(notice).toBeTruthy();
    expect(screen.getByRole("button", { name: "重新加载" })).toBeTruthy();
  });

  it("空列表展示引导文案，不渲染表格", async () => {
    transport((name) => (name === "ListNotificationChannels" ? { channels: [] } : name === "ListNotificationDeliveries" ? { deliveries: [], nextCursor: "" } : {}));
    mountPage();
    expect(await screen.findByText("还没有通知渠道")).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("列表展示渠道摘要（脱敏配置、范围与事件），且永不出现明文密钥", async () => {
    transport();
    mountPage();
    const table = within(await screen.findByRole("table", { name: "通知渠道" }));
    expect(table.getByText("运维飞书群")).toBeTruthy();
    expect(table.getByText("飞书机器人")).toBeTruthy();
    expect(table.getByText("已启用")).toBeTruthy();
    expect(table.getByText("指定空间（1）")).toBeTruthy();
    expect(table.getByText("部署失败")).toBeTruthy();
    expect(table.getByText(/open\.feishu\.cn\/hook\/\*\*\*/)).toBeTruthy();
    expect(screen.queryByText(/JBKABC/)).toBeNull();
    expect(screen.getByRole("region", { name: "发送历史" })).toBeTruthy();
    expect(await screen.findByText("已送达")).toBeTruthy();
  });

  it("新建渠道必填项失焦即报错，提交失败聚焦首个无效控件", async () => {
    transport((name) => (name === "ListNotificationChannels" ? { channels: [] } : name === "ListNotificationDeliveries" ? { deliveries: [], nextCursor: "" } : {}));
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建通知渠道" }));
    const dialog = screen.getByRole("dialog");
    const nameInput = within(dialog).getByLabelText("渠道名称") as HTMLInputElement;

    await user.click(nameInput);
    await user.tab();
    expect(await within(dialog).findByText("请输入渠道名称（1～64 个字符）。")).toBeTruthy();
    expect((await within(dialog).findByText("请输入渠道名称（1～64 个字符）。")).getAttribute("role")).toBe("alert");
    expect(nameInput.getAttribute("aria-invalid")).toBe("true");

    // 切换为 Webhook 并输入非法地址。
    await user.click(nameInput);
    await user.type(nameInput, "值班群");
    await user.click(within(dialog).getByRole("combobox", { name: "渠道类型" }));
    await user.click(screen.getByRole("option", { name: "Webhook" }));
    const secretInput = within(dialog).getByLabelText("签名密钥") as HTMLInputElement;
    expect(secretInput.placeholder).not.toContain("留空保留已保存值");
    const urlInput = within(dialog).getByLabelText("Webhook 地址") as HTMLInputElement;
    await user.type(urlInput, "not-a-url");
    await user.tab();
    expect(await within(dialog).findByText(/必须以 http:\/\/ 或 https:\/\/ 开头/)).toBeTruthy();
    expect(urlInput.getAttribute("aria-invalid")).toBe("true");

    // 未勾选事件时提交：聚焦首个无效控件（Webhook 地址），并展示事件错误。
    await user.click(within(dialog).getByRole("button", { name: "创建渠道" }));
    await waitFor(() => expect(document.activeElement).toBe(urlInput));
    expect(await within(dialog).findByText(/请至少选择一个订阅事件/)).toBeTruthy();
  });

  it("填齐草稿后创建渠道，携带选中事件与配置 JSON 并刷新列表", async () => {
    let created = false;
    transport((name) => (name === "ListNotificationChannels" ? { channels: created ? [channelRecord()] : [] } : name === "ListNotificationDeliveries" ? { deliveries: [], nextCursor: "" } : {}));
    const createChannel = vi.spyOn(platform.notifications, "createNotificationChannel").mockImplementation(async () => {
      created = true;
      return create(CreateNotificationChannelResponseSchema, { channel: channelRecord({ channelType: "WEBHOOK", scopeMode: "ALL_WORKSPACES" }) });
    });
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建通知渠道" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("渠道名称"), "值班 Webhook");
    await user.click(within(dialog).getByRole("combobox", { name: "渠道类型" }));
    await user.click(screen.getByRole("option", { name: "Webhook" }));
    await user.type(within(dialog).getByLabelText("Webhook 地址"), "https://example.com/hook");
    await user.click(within(dialog).getByRole("checkbox", { name: "部署成功" }));
    await user.click(within(dialog).getByRole("button", { name: "创建渠道" }));
    await waitFor(() => expect(createChannel).toHaveBeenCalledTimes(1));
    expect(createChannel.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      name: "值班 Webhook",
      channelType: "WEBHOOK",
      scopeMode: "ALL_WORKSPACES",
      events: ["DEPLOY_SUCCEEDED"],
    }));
    expect(JSON.parse(createChannel.mock.calls[0]?.[0].configJson ?? "")).toEqual({ url: "https://example.com/hook" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const table = within(await screen.findByRole("table", { name: "通知渠道" }));
    expect(table.getByText("运维飞书群")).toBeTruthy();
  });

  it("编辑渠道时类型锁定、配置摘要掩码展示，密钥留空保存即保留原配置", async () => {
    transport();
    const updateChannel = vi.spyOn(platform.notifications, "updateNotificationChannel").mockResolvedValue(
      create(UpdateNotificationChannelResponseSchema, { channel: channelRecord() }),
    );
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText(/feishu: open\.feishu\.cn\/hook\/\*\*\*/)).toBeTruthy();
    const typeTrigger = within(dialog).getByRole("combobox", { name: "渠道类型" }) as HTMLButtonElement;
    expect(typeTrigger).toHaveProperty("disabled", true);
    const secretInput = within(dialog).getByLabelText("加签密钥") as HTMLInputElement;
    expect(secretInput.value).toBe("");
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(updateChannel).toHaveBeenCalledTimes(1));
    expect(updateChannel.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      channelId: "ch-1",
      name: "运维飞书群",
      events: ["DEPLOY_FAILED", "BACKUP_FAILED"],
      configJson: "",
      expectedRevision: 3n,
    }));
  });

  it("编辑时发送目的地址并省略留空的密钥", async () => {
    transport();
    const update = vi.spyOn(platform.notifications, "updateNotificationChannel").mockResolvedValue(create(UpdateNotificationChannelResponseSchema, { channel: channelRecord() }));
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("飞书 Webhook 地址"), "https://open.feishu.cn/hook/same");
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
    expect(JSON.parse(update.mock.calls[0]![0].configJson ?? "")).toEqual({ url: "https://open.feishu.cn/hook/same" });
  });

  it("弹窗草稿发送测试走 draft 参数，不落库", async () => {
    transport((name) => (name === "ListNotificationChannels" ? { channels: [] } : name === "ListNotificationDeliveries" ? { deliveries: [], nextCursor: "" } : {}));
    const testChannel = vi.spyOn(platform.notifications, "testNotificationChannel").mockResolvedValue(
      create(TestNotificationChannelResponseSchema, { ok: true, message: "已投递到飞书群", testedAt: "2026-01-03T09:00:00Z" }),
    );
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建通知渠道" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("渠道名称"), "值班 Webhook");
    await user.click(within(dialog).getByRole("combobox", { name: "渠道类型" }));
    await user.click(screen.getByRole("option", { name: "Webhook" }));
    await user.type(within(dialog).getByLabelText("Webhook 地址"), "https://example.com/hook");
    await user.click(within(dialog).getByRole("checkbox", { name: "部署成功" }));
    await user.click(within(dialog).getByRole("button", { name: "发送测试" }));
    await waitFor(() => expect(testChannel).toHaveBeenCalledTimes(1));
    expect(testChannel.mock.calls[0]?.[0]).toEqual(expect.objectContaining({ channelId: "", channelType: "WEBHOOK" }));
    expect(JSON.parse(testChannel.mock.calls[0]?.[0].configJson ?? "")).toEqual({ url: "https://example.com/hook" });
    expect(await within(dialog).findByText(/测试通过/)).toBeTruthy();
    expect(await within(dialog).findByText(/已投递到飞书群/)).toBeTruthy();
  });

  it("已保存渠道的行内发送测试携带 channelId 与 expectedRevision", async () => {
    transport();
    const testChannel = vi.spyOn(platform.notifications, "testNotificationChannel").mockResolvedValue(
      create(TestNotificationChannelResponseSchema, { ok: false, message: "目标返回 503", testedAt: "2026-01-03T09:00:00Z" }),
    );
    mountPage();
    const user = userEvent.setup();
    const table = await screen.findByRole("table", { name: "通知渠道" });
    const row = within(table).getByText("运维飞书群").closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "发送测试" }));
    await waitFor(() => expect(testChannel).toHaveBeenCalledWith(expect.objectContaining({ channelId: "ch-1", expectedRevision: 3n })));
    await waitFor(() => expect(screen.getByText(/测试未通过/)).toBeTruthy());
  });

  it("删除渠道经二次确认后调用删除接口", async () => {
    transport();
    const deleteChannel = vi.spyOn(platform.notifications, "deleteNotificationChannel").mockResolvedValue(
      create(DeleteNotificationChannelResponseSchema, {}),
    );
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "删除" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText(/不再接收任何事件通知/)).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "确认" }));
    await waitFor(() => expect(deleteChannel).toHaveBeenCalledWith(expect.objectContaining({ channelId: "ch-1" })));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("SMTP 与 Telegram 按后端严格字段名与类型序列化 configJson，并校验账号密码成对填写", async () => {
    transport((name) => (name === "ListNotificationChannels" ? { channels: [] } : name === "ListNotificationDeliveries" ? { deliveries: [], nextCursor: "" } : {}));
    const createChannel = vi.spyOn(platform.notifications, "createNotificationChannel").mockResolvedValue(
      create(CreateNotificationChannelResponseSchema, { channel: channelRecord({ channelType: "EMAIL" }) }),
    );
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建通知渠道" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("渠道名称"), "邮件告警");
    await user.click(within(dialog).getByRole("combobox", { name: "渠道类型" }));
    await user.click(within(dialog).getByRole("option", { name: "邮件（SMTP）" }));
    await user.type(within(dialog).getByLabelText("SMTP 服务器"), "smtp.example.com");
    await user.type(within(dialog).getByLabelText("SMTP 端口"), "587");
    await user.type(within(dialog).getByLabelText("SMTP 用户名"), "mailer");
    await user.type(within(dialog).getByLabelText("发件地址"), "noreply@example.com");
    await user.type(within(dialog).getByLabelText("收件地址列表"), "ops@example.com, oncall@example.com");
    await user.click(within(dialog).getByRole("checkbox", { name: "部署失败" }));
    // Only username provided without password -> rejected inline.
    await user.click(within(dialog).getByRole("button", { name: "创建渠道" }));
    expect(await within(dialog).findByText("SMTP 用户名与密码必须同时填写或同时留空。")).toBeTruthy();

    await user.type(within(dialog).getByLabelText("SMTP 密码"), "smtp-pass");
    await user.click(within(dialog).getByRole("button", { name: "创建渠道" }));
    await waitFor(() => expect(createChannel).toHaveBeenCalledTimes(1));
    expect(JSON.parse(createChannel.mock.calls[0]?.[0].configJson ?? "")).toEqual({
      host: "smtp.example.com",
      port: 587,
      start_tls: true,
      username: "mailer",
      password: "smtp-pass",
      from: "noreply@example.com",
      to: ["ops@example.com", "oncall@example.com"],
    });

    // Telegram uses token and chat_id.
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await user.click(screen.getAllByRole("button", { name: "新建通知渠道" })[0]!);
    const tgDialog = screen.getByRole("dialog");
    await user.type(within(tgDialog).getByLabelText("渠道名称"), "TG 告警");
    await user.click(within(tgDialog).getByRole("combobox", { name: "渠道类型" }));
    await user.click(within(tgDialog).getByRole("option", { name: "Telegram Bot" }));
    await user.type(within(tgDialog).getByLabelText("Bot Token"), "123:abc");
    await user.type(within(tgDialog).getByLabelText("Chat ID"), "-100123");
    await user.click(within(tgDialog).getByRole("checkbox", { name: "构建失败" }));
    await user.click(within(tgDialog).getByRole("button", { name: "创建渠道" }));
    await waitFor(() => expect(createChannel).toHaveBeenCalledTimes(2));
    expect(JSON.parse(createChannel.mock.calls[1]?.[0].configJson ?? "")).toEqual({
      token: "123:abc",
      chat_id: "-100123",
    });
  });

  it("发送历史按渠道筛选并分页", async () => {
    const unary = transport((name) => (name === "ListNotificationDeliveries" ? { deliveries: [deliveryRecord({ state: "FAILED", lastError: "HTTP 502" })], nextCursor: "next-1" } : undefined));
    mountPage();
    const user = userEvent.setup();
    expect(await screen.findByText("失败")).toBeTruthy();
    expect(screen.getByText("HTTP 502")).toBeTruthy();
    const history = within(screen.getByRole("region", { name: "发送历史" }));
    await user.click(history.getByRole("combobox", { name: "按渠道筛选发送历史" }));
    await user.click(await history.findByRole("option", { name: "运维飞书群" }));
    await waitFor(() => {
      const call = unary.mock.calls.filter(([method]) => method.name === "ListNotificationDeliveries").at(-1);
      expect(call?.[4]).toEqual(expect.objectContaining({ channelId: "ch-1", limit: 24, cursor: "" }));
    });
    await user.click(screen.getByRole("button", { name: "下一页" }));
    await waitFor(() => {
      const call = unary.mock.calls.filter(([method]) => method.name === "ListNotificationDeliveries").at(-1);
      expect(call?.[4]).toEqual(expect.objectContaining({ channelId: "ch-1", cursor: "next-1" }));
    });
  });
});
