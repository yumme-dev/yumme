import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ListEnvironmentsResponseSchema } from "../gen/platform/v1/inventory_pb";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { ListApplicationsResponseSchema, ListWorkspacesResponseSchema } from "../gen/platform/v1/resources_pb";
import { DeleteSharedVariableResponseSchema, UpsertSharedVariableResponseSchema } from "../gen/platform/v1/shared_variable_pb";
import { platform } from "../lib/platform";
import { SessionContext } from "../lib/queries";
import { TooltipProvider } from "../components/ui/tooltip";
import { SharedVariablesPage } from "./shared-variables";
import type { ReactNode } from "react";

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

function mountPage(ui: React.ReactNode) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  render(
    <QueryClientProvider client={client}>
      <SessionContext.Provider value={sessionUser()}>
        <TooltipProvider>{ui}</TooltipProvider>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
  return client;
}

function variableRecord(overrides: Record<string, unknown> = {}) {
  return {
    id: "var-1",
    scopeType: "INSTANCE",
    scopeId: "",
    environmentId: "",
    name: "DATABASE_URL",
    sensitive: false,
    value: "postgres://db.internal:5432/app",
    hasValue: true,
    consumerScopeMode: "ALL",
    allowedTargetIds: [],
    description: "应用数据库连接串",
    revision: 4n,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-02T00:00:00Z",
    ...overrides,
  };
}

const environments = [
  { id: "env-prod", slug: "prod", name: "生产环境", isDefault: true, revision: 1n },
  { id: "env-dev", slug: "dev", name: "开发环境", isDefault: false, revision: 1n },
];

const workspaces = [
  { id: "ws-a", name: "平台一组", slug: "team-a", revision: 1n },
  { id: "ws-b", name: "平台二组", slug: "team-b", revision: 1n },
];

const applications = [
  { id: "app-1", workspaceId: "w1", name: "gateway", revision: 1n },
  { id: "app-2", workspaceId: "w1", name: "billing", revision: 1n },
];

function transport(overrides?: (methodName: string) => Record<string, unknown> | undefined) {
  return vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values = overrides?.(method.name)
      ?? (method.name === "ListEnvironments" ? { environments }
        : method.name === "ListWorkspaces" ? { workspaces }
        : method.name === "ListApplications" ? { applications }
        : method.name === "ListSharedVariables" ? { variables: [variableRecord()] }
        : {});
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
}

afterEach(() => {
  cleanup();
  document.body.style.pointerEvents = "";
  vi.restoreAllMocks();
});

describe("共享变量页面（实例级）", () => {
  it("列表展示环境徽标、敏感掩码与消费者范围，敏感变量永不回显明文", async () => {
    transport((name) => (name === "ListSharedVariables"
      ? { variables: [
          variableRecord(),
          variableRecord({ id: "var-2", name: "SMTP_PASSWORD", sensitive: true, value: "", hasValue: true, consumerScopeMode: "SELECTED_WORKSPACES", allowedTargetIds: ["ws-a", "ws-b"], environmentId: "env-prod" }),
          variableRecord({ id: "var-3", name: "FEATURE_FLAGS", value: "", hasValue: false, consumerScopeMode: "SELECTED_APPS", allowedTargetIds: ["app-1"] }),
        ] }
      : undefined));
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    expect(await screen.findByText("DATABASE_URL")).toBeTruthy();
    expect(screen.getByText("postgres://db.internal:5432/app")).toBeTruthy();
    expect(screen.getByText("已隐藏")).toBeTruthy();
    expect(screen.queryByText(/smtp-password-plain/)).toBeNull();
    const table = within(screen.getByRole("table", { name: "共享变量" }));
    expect(table.getByText("指定空间（2）")).toBeTruthy();
    expect(table.getByText("指定应用（1）")).toBeTruthy();
    expect(table.getByText("生产环境")).toBeTruthy();
    const genericBadges = table.getAllByText("通用");
    expect(genericBadges.length).toBeGreaterThan(0);
    expect(table.getAllByText("#4")).toHaveLength(3);
  });

  it("空列表展示引导文案", async () => {
    transport((name) => (name === "ListSharedVariables" ? { variables: [] } : undefined));
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    expect(await screen.findByText("还没有共享变量")).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
  });

  it("环境筛选切换后按所选环境请求列表", async () => {
    const unary = transport();
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    await screen.findByText("DATABASE_URL");
    await user.click(screen.getByRole("combobox", { name: "按环境筛选变量" }));
    await user.click(await screen.findByRole("option", { name: "生产环境" }));
    await waitFor(() => {
      const call = unary.mock.calls.filter(([method]) => method.name === "ListSharedVariables").at(-1);
      expect(call?.[4]).toEqual(expect.objectContaining({ scopeType: "INSTANCE", scopeId: "", environmentId: "env-prod" }));
    });
  });

  it("新建变量名失焦校验命名规则，敏感默认空白名单且未选目标时禁止保存", async () => {
    transport();
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建共享变量" }));
    const dialog = screen.getByRole("dialog");
    const nameInput = within(dialog).getByLabelText("变量名") as HTMLInputElement;
    await user.type(nameInput, "9BAD-NAME");
    await user.tab();
    expect(await within(dialog).findByText(/变量名必须以字母或下划线开头/)).toBeTruthy();
    expect(nameInput.getAttribute("aria-invalid")).toBe("true");

    await user.clear(nameInput);
    await user.type(nameInput, "API_TOKEN");
    // 打开敏感开关：消费者范围自动切为指定空间且授权名单为空。
    await user.click(within(dialog).getByRole("switch", { name: /敏感变量/ }));
    expect(within(dialog).getByRole("combobox", { name: "消费者范围" }).textContent).toContain("指定空间");
    await user.type(within(dialog).getByLabelText("变量值"), "token-secret-123");
    await user.click(within(dialog).getByRole("button", { name: "创建变量" }));
    expect(await within(dialog).findByText(/请至少勾选一个空间/)).toBeTruthy();

    await user.click(within(dialog).getByRole("checkbox", { name: /平台一组/ }));
    await user.click(within(dialog).getByRole("button", { name: "创建变量" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("敏感变量以 SELECTED_WORKSPACES 空白名单提交并携带明文值（只写）", async () => {
    transport((name) => (name === "ListSharedVariables" ? { variables: [] } : undefined));
    const upsert = vi.spyOn(platform.sharedVariables, "upsertSharedVariable").mockResolvedValue(
      create(UpsertSharedVariableResponseSchema, { variable: variableRecord({ id: "var-new", sensitive: true, value: "", consumerScopeMode: "SELECTED_WORKSPACES", allowedTargetIds: ["ws-a"] }) }),
    );
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建共享变量" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("变量名"), "API_TOKEN");
    await user.click(within(dialog).getByRole("switch", { name: /敏感变量/ }));
    await user.type(within(dialog).getByLabelText("变量值"), "token-secret-123");
    await user.click(within(dialog).getByRole("checkbox", { name: /平台一组/ }));
    await user.click(within(dialog).getByRole("button", { name: "创建变量" }));
    await waitFor(() => expect(upsert).toHaveBeenCalledTimes(1));
    expect(upsert.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      scopeType: "INSTANCE",
      scopeId: "",
      environmentId: "",
      name: "API_TOKEN",
      sensitive: true,
      value: "token-secret-123",
      consumerScopeMode: "SELECTED_WORKSPACES",
      allowedTargetIds: ["ws-a"],
      expectedRevision: 0n,
    }));
  });

  it("新建非敏感变量默认全部应用", async () => {
    transport((name) => (name === "ListSharedVariables" ? { variables: [] } : undefined));
    const upsert = vi.spyOn(platform.sharedVariables, "upsertSharedVariable").mockResolvedValue(
      create(UpsertSharedVariableResponseSchema, { variable: variableRecord({ id: "var-new" }) }),
    );
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建共享变量" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("变量名"), "LOG_LEVEL");
    await user.type(within(dialog).getByLabelText("变量值"), "debug");
    expect(within(dialog).getByRole("combobox", { name: "消费者范围" }).textContent).toContain("全部应用");
    await user.click(within(dialog).getByRole("button", { name: "创建变量" }));
    await waitFor(() => expect(upsert).toHaveBeenCalledTimes(1));
    expect(upsert.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      sensitive: false,
      consumerScopeMode: "ALL",
      allowedTargetIds: [],
    }));
  });

  it("编辑敏感变量时值输入留空表示保留原值（value 不随提交发送）", async () => {
    transport((name) => (name === "ListSharedVariables"
      ? { variables: [variableRecord({ id: "var-2", name: "SMTP_PASSWORD", sensitive: true, value: "", hasValue: true, consumerScopeMode: "SELECTED_WORKSPACES", allowedTargetIds: ["ws-a", "ws-b"], environmentId: "env-prod" })] }
      : undefined));
    const upsert = vi.spyOn(platform.sharedVariables, "upsertSharedVariable").mockResolvedValue(
      create(UpsertSharedVariableResponseSchema, { variable: variableRecord({ sensitive: true, value: "" }) }),
    );
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    const row = (await screen.findByText("SMTP_PASSWORD")).closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    const valueInput = within(dialog).getByLabelText("变量值") as HTMLInputElement;
    expect(valueInput.getAttribute("type")).toBe("password");
    expect(valueInput.value).toBe("");
    expect(within(dialog).getByText(/留空表示保留原值/)).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(upsert).toHaveBeenCalledTimes(1));
    const payload = upsert.mock.calls[0]?.[0];
    expect(payload).toEqual(expect.objectContaining({
      variableId: "var-2",
      scopeType: "INSTANCE",
      name: "SMTP_PASSWORD",
      sensitive: true,
      consumerScopeMode: "SELECTED_WORKSPACES",
      allowedTargetIds: ["ws-a", "ws-b"],
      expectedRevision: 4n,
    }));
    expect(payload?.value).toBeUndefined();
  });

  it.each(["  secret  ", "   ", "new-secret"])("编辑敏感值时原样保留空格：%s", async (value) => {
    transport((name) => name === "ListSharedVariables" ? { variables: [variableRecord({ name: "SMTP_PASSWORD", sensitive: true, value: "", hasValue: true, consumerScopeMode: "SELECTED_WORKSPACES", allowedTargetIds: ["ws-a"] })] } : undefined);
    const upsert = vi.spyOn(platform.sharedVariables, "upsertSharedVariable").mockResolvedValue(create(UpsertSharedVariableResponseSchema, { variable: variableRecord() }));
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    const row = (await screen.findByText("SMTP_PASSWORD")).closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("变量值"), value);
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(upsert).toHaveBeenCalledTimes(1));
    expect(upsert.mock.calls[0]?.[0].value).toBe(value);
  });

  it("编辑敏感变量输入后清空仍保留原值", async () => {
    transport((name) => name === "ListSharedVariables" ? { variables: [variableRecord({ name: "SMTP_PASSWORD", sensitive: true, value: "", hasValue: true, consumerScopeMode: "SELECTED_WORKSPACES", allowedTargetIds: ["ws-a"] })] } : undefined);
    const upsert = vi.spyOn(platform.sharedVariables, "upsertSharedVariable").mockResolvedValue(create(UpsertSharedVariableResponseSchema, { variable: variableRecord() }));
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    const row = (await screen.findByText("SMTP_PASSWORD")).closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    const input = within(dialog).getByLabelText("变量值");
    await user.type(input, "temporary");
    await user.clear(input);
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(upsert).toHaveBeenCalledTimes(1));
    expect(upsert.mock.calls[0]?.[0].value).toBeUndefined();
  });

  it("编辑非敏感变量回显明文值并可修改", async () => {
    transport();
    const upsert = vi.spyOn(platform.sharedVariables, "upsertSharedVariable").mockResolvedValue(
      create(UpsertSharedVariableResponseSchema, { variable: variableRecord() }),
    );
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    const row = (await screen.findByText("DATABASE_URL")).closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    const valueInput = within(dialog).getByLabelText("变量值") as HTMLInputElement;
    expect(valueInput.value).toBe("postgres://db.internal:5432/app");
    await user.clear(valueInput);
    await user.type(valueInput, "postgres://db2.internal:5432/app");
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(upsert).toHaveBeenCalledTimes(1));
    expect(upsert.mock.calls[0]?.[0]).toEqual(expect.objectContaining({ value: "postgres://db2.internal:5432/app" }));
  });

  it("删除变量经二次确认并携带 variableId、scopeType、scopeId 与 expectedRevision", async () => {
    transport();
    const remove = vi.spyOn(platform.sharedVariables, "deleteSharedVariable").mockResolvedValue(
      create(DeleteSharedVariableResponseSchema, {}),
    );
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "删除" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText(/消费者将无法再读取/)).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "确认" }));
    await waitFor(() => expect(remove).toHaveBeenCalledWith(expect.objectContaining({
      variableId: "var-1",
      scopeType: "INSTANCE",
      scopeId: "",
      expectedRevision: 4n,
    })));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("实例级消费者范围不提供指定应用选项", async () => {
    transport();
    mountPage(<SharedVariablesPage scopeType="INSTANCE" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建共享变量" }));
    const dialog = screen.getByRole("dialog");
    await user.click(within(dialog).getByRole("combobox", { name: "消费者范围" }));
    expect(await screen.findByRole("option", { name: "全部应用" })).toBeTruthy();
    expect(screen.queryByRole("option", { name: "指定应用" })).toBeNull();
  });
});

describe("共享变量页面（空间级）", () => {
  it("WORKSPACE 作用域以指定应用为敏感默认，目标来自本空间应用列表", async () => {
    transport();
    const upsert = vi.spyOn(platform.sharedVariables, "upsertSharedVariable").mockResolvedValue(
      create(UpsertSharedVariableResponseSchema, { variable: variableRecord({ scopeType: "WORKSPACE", scopeId: "w1", sensitive: true, value: "", consumerScopeMode: "SELECTED_APPS", allowedTargetIds: ["app-1"] }) }),
    );
    mountPage(<SharedVariablesPage scopeType="WORKSPACE" workspaceId="w1" workspaceSlug="team-a" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建共享变量" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText(/空间「team-a」/)).toBeTruthy();
    await user.type(within(dialog).getByLabelText("变量名"), "PAYMENT_KEY");
    await user.click(within(dialog).getByRole("switch", { name: /敏感变量/ }));
    expect(within(dialog).getByRole("combobox", { name: "消费者范围" }).textContent).toContain("指定应用");
    expect(within(dialog).getByRole("checkbox", { name: /gateway/ })).toBeTruthy();
    await user.type(within(dialog).getByLabelText("变量值"), "pay-secret");
    await user.click(within(dialog).getByRole("checkbox", { name: /gateway/ }));
    await user.click(within(dialog).getByRole("button", { name: "创建变量" }));
    await waitFor(() => expect(upsert).toHaveBeenCalledTimes(1));
    expect(upsert.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      scopeType: "WORKSPACE",
      scopeId: "w1",
      sensitive: true,
      consumerScopeMode: "SELECTED_APPS",
      allowedTargetIds: ["app-1"],
    }));
  });

  it("WORKSPACE 作用域列表请求携带 scopeId", async () => {
    const unary = transport();
    mountPage(<SharedVariablesPage scopeType="WORKSPACE" workspaceId="w1" workspaceSlug="team-a" />);
    await screen.findByText("DATABASE_URL");
    await waitFor(() => {
      const call = unary.mock.calls.filter(([method]) => method.name === "ListSharedVariables").at(-1);
      expect(call?.[4]).toEqual(expect.objectContaining({ scopeType: "WORKSPACE", scopeId: "w1" }));
    });
  });
});
