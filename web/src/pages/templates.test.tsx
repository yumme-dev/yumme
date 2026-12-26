import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { router } from "../router";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";

// Radix Select opens a focus-trapped portal that deadlocks jsdom 29's focus
// event adjustment (infinite focus ping-pong). Unit tests therefore render a
// plain non-portal stand-in for the shadcn Select so page logic (which values
// flow into the RPC) is exercised deterministically; real popup behavior is
// covered by Playwright E2E.
vi.mock("../components/ui/select", async () => {
  const React = await import("react");
  type SelectState = { value?: string; onValueChange?: (next: string) => void };
  const SelectContext = React.createContext<SelectState>({});
  const Select = ({
    value,
    onValueChange,
    children,
  }: {
    value?: string;
    onValueChange?: (next: string) => void;
    children?: ReactNode;
  }) =>
    React.createElement(
      SelectContext.Provider,
      { value: { value, onValueChange } },
      React.createElement("div", { "data-slot": "select-mock" }, children),
    );
  const SelectTrigger = ({ children, ...rest }: { children?: ReactNode } & Record<string, unknown>) =>
    React.createElement("button", { type: "button", role: "combobox", ...rest }, children);
  const SelectValue = ({ placeholder }: { placeholder?: string }) => {
    const state = React.useContext(SelectContext);
    return React.createElement("span", null, state.value || placeholder || "");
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
        onClick: () => state.onValueChange?.(value),
      },
      children,
    );
  };
  return { Select, SelectTrigger, SelectValue, SelectContent, SelectItem };
});

type Message = Record<string, unknown>;
type Handler = (message: Message) => unknown;

// One builtin template (overridable, resettable, with backup engine) and one
// custom template (deletable) cover every source-specific action in the table.
function makeTemplate(overrides: Partial<Message> = {}): Message {
  return {
    id: "postgres",
    name: "PostgreSQL",
    category: "DATABASE",
    summary: "可靠的关系型数据库，适合业务主库与事务型负载。",
    description: "",
    defaultVersion: "18-alpine",
    versions: ["18-alpine", "17-alpine"],
    runtimeType: "TCP",
    port: 5432,
    extraPorts: [],
    volumes: [],
    defaultResources: {},
    variables: [],
    resourceNote: "",
    source: "BUILTIN",
    enabled: true,
    revision: 3n,
    imageTemplate: "docker.io/library/postgres:{{version}}",
    connectionTemplate: "",
    command: [],
    args: [],
    backupEngine: "POSTGRES",
    specJson:
      '{"id":"postgres","name":"PostgreSQL","category":"DATABASE","summary":"可靠的关系型数据库，适合业务主库与事务型负载。","defaultVersion":"18-alpine","versions":["18-alpine","17-alpine"],"imageTemplate":"docker.io/library/postgres:{{version}}","runtimeType":"TCP","port":5432,"defaultResources":{"cpuRequestMilli":250,"cpuLimitMilli":1000,"memoryRequestMiB":256,"memoryLimitMiB":512},"variables":[]}',
    updatedAt: "2026-11-01T08:00:00Z",
    sortOrder: 10,
    ...overrides,
  };
}

const builtinPostgres = makeTemplate();
const customWhoami = makeTemplate({
  id: "whoami",
  name: "Whoami",
  category: "APP",
  summary: "团队自建的无状态 HTTP 示例服务。",
  defaultVersion: "1.10",
  versions: ["1.10"],
  runtimeType: "HTTP",
  port: 80,
  source: "CUSTOM",
  enabled: false,
  revision: 1n,
  imageTemplate: "docker.io/traefik/whoami:{{version}}",
  backupEngine: "",
  specJson:
    '{"id":"whoami","name":"Whoami","category":"APP","summary":"团队自建的无状态 HTTP 示例服务。","defaultVersion":"1.10","versions":["1.10"],"imageTemplate":"docker.io/traefik/whoami:{{version}}","runtimeType":"HTTP","port":80,"defaultResources":{"cpuRequestMilli":50,"cpuLimitMilli":200,"memoryRequestMiB":64,"memoryLimitMiB":128},"variables":[]}',
  sortOrder: 100,
});

function mountTemplatesPage(handlers: Record<string, Handler> = {}) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const calls: Record<string, Message[]> = {};
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, message) => {
    const handler = handlers[method.name];
    (calls[method.name] ??= []).push(message as Message);
    if (!handler) throw new Error(`测试未处理方法 ${method.name}`);
    return {
      stream: false,
      service: method.parent,
      method,
      header: new Headers(),
      trailer: new Headers(),
      message: create(method.output, handler(message as unknown as Message) as never),
    };
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(
    sessionOptions.queryKey,
    create(GetSessionResponseSchema, {
      csrfToken: "csrf",
      user: { id: "1", username: "admin", status: "ACTIVE", instanceAdmin: true, authVersion: 1n },
    }),
  );
  const instance = createRouter({
    routeTree: router.options.routeTree,
    history: createMemoryHistory({ initialEntries: ["/platform/templates"] }),
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={instance} />
    </QueryClientProvider>,
  );
  return calls;
}

function templateRow(name: string) {
  const cell = screen.getByText(name);
  return cell.closest("tr")!;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("全局管理 · 应用模板目录", () => {
  it("展示内置与自定义模板的分类、来源、备份引擎、状态徽章，并按分类过滤发起查询", async () => {
    const user = userEvent.setup();
    const calls = mountTemplatesPage({ ListTemplates: () => ({ templates: [builtinPostgres, customWhoami] }) });

    expect(await screen.findByRole("heading", { name: "应用模板" })).toBeTruthy();
    expect(calls.ListTemplates![0]).toMatchObject({ category: "", includeDisabled: true });
    await screen.findByText("PostgreSQL");

    const builtinRow = templateRow("PostgreSQL");
    expect(within(builtinRow).getByText("postgres")).toBeTruthy();
    expect(within(builtinRow).getByText("数据库")).toBeTruthy();
    expect(within(builtinRow).getByText("内置")).toBeTruthy();
    expect(within(builtinRow).getByText("备份: POSTGRES")).toBeTruthy();
    expect(within(builtinRow).getByText("已启用")).toBeTruthy();
    expect(within(builtinRow).getByRole("button", { name: "编辑" })).toBeTruthy();
    expect(within(builtinRow).getByRole("button", { name: "重置" })).toBeTruthy();
    expect(within(builtinRow).queryByRole("button", { name: "删除" })).toBeNull();

    const customRow = templateRow("Whoami");
    expect(within(customRow).getByText("whoami")).toBeTruthy();
    expect(within(customRow).getByText("应用与观测")).toBeTruthy();
    expect(within(customRow).getByText("自定义")).toBeTruthy();
    expect(within(customRow).queryByText(/备份:/)).toBeNull();
    expect(within(customRow).getByText("已停用")).toBeTruthy();
    expect(within(customRow).getByRole("button", { name: "编辑" })).toBeTruthy();
    expect(within(customRow).getByRole("button", { name: "删除" })).toBeTruthy();
    expect(within(customRow).queryByRole("button", { name: "重置" })).toBeNull();

    await user.click(screen.getByRole("option", { name: "数据库" }));
    await waitFor(() => expect(calls.ListTemplates!.length).toBeGreaterThan(1));
    expect(calls.ListTemplates!.at(-1)).toMatchObject({ category: "DATABASE", includeDisabled: true });
  });

  it("新建模板支持填入示例 JSON，提交 CreateTemplate 载荷并刷新列表", async () => {
    const user = userEvent.setup();
    const calls = mountTemplatesPage({
      ListTemplates: () => ({ templates: [builtinPostgres] }),
      CreateTemplate: () => ({ template: customWhoami }),
    });

    await screen.findByRole("heading", { name: "应用模板" });
    await user.click(screen.getByRole("button", { name: "新建模板" }));
    const dialog = await screen.findByRole("dialog");

    // Starter JSON removes the from-scratch burden; admins tweak and submit.
    await user.click(within(dialog).getByRole("button", { name: "填入示例 JSON" }));
    const specInput = within(dialog).getByLabelText("模板声明") as HTMLTextAreaElement;
    expect(specInput.value).toContain('"id": "whoami"');

    const sortInput = within(dialog).getByLabelText("排序值") as HTMLInputElement;
    expect(sortInput.value).toBe("100");
    await user.clear(sortInput);
    await user.type(sortInput, "50");
    await user.click(within(dialog).getByRole("switch", { name: "创建后启用" }));

    await user.click(within(dialog).getByRole("button", { name: "创建模板" }));
    await waitFor(() => expect(calls.CreateTemplate).toHaveLength(1));
    expect(calls.CreateTemplate![0]).toMatchObject({
      specText: expect.stringContaining('"id": "whoami"'),
      enabled: false,
      sortOrder: 50,
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(calls.ListTemplates!.length).toBeGreaterThan(1));
  });

  it("编辑模板预填美化 JSON，提交 UpdateTemplate 载荷含 expectedRevision 并刷新列表", async () => {
    const user = userEvent.setup();
    const calls = mountTemplatesPage({
      ListTemplates: () => ({ templates: [builtinPostgres] }),
      UpdateTemplate: () => ({ template: builtinPostgres }),
    });

    await screen.findByText("PostgreSQL");
    await user.click(within(templateRow("PostgreSQL")).getByRole("button", { name: "编辑" }));
    const dialog = await screen.findByRole("dialog");

    const specInput = (await waitFor(() => {
      const input = within(dialog).getByLabelText("模板声明") as HTMLTextAreaElement;
      expect(input.value).toContain('"id": "postgres"');
      return input;
    })) as HTMLTextAreaElement;

    const editedSpec = JSON.stringify({ id: "postgres", name: "PostgreSQL", category: "DATABASE", runtimeType: "TCP", port: 6543 });
    await user.clear(specInput);
    // userEvent.type treats braces as key syntax; paste declarative JSON via a change event instead.
    fireEvent.change(specInput, { target: { value: editedSpec } });
    const sortInput = within(dialog).getByLabelText("排序值") as HTMLInputElement;
    await user.clear(sortInput);
    await user.type(sortInput, "20");

    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(calls.UpdateTemplate).toHaveLength(1));
    expect(calls.UpdateTemplate![0]).toMatchObject({
      templateId: "postgres",
      specText: editedSpec,
      sortOrder: 20,
      expectedRevision: 3n,
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(calls.ListTemplates!.length).toBeGreaterThan(1));
  });

  it("停用模板需二次确认，启用开关直接提交 SetTemplateEnabled 并刷新列表", async () => {
    const user = userEvent.setup();
    const calls = mountTemplatesPage({
      ListTemplates: () => ({ templates: [builtinPostgres, customWhoami] }),
      SetTemplateEnabled: () => ({ template: builtinPostgres }),
    });

    await screen.findByText("Whoami");
    await user.click(screen.getByRole("switch", { name: "停用模板 PostgreSQL" }));
    const confirmDialog = await screen.findByRole("dialog");
    expect(calls.SetTemplateEnabled).toBeUndefined();
    await user.click(within(confirmDialog).getByRole("button", { name: "确认停用" }));
    await waitFor(() => expect(calls.SetTemplateEnabled).toHaveLength(1));
    expect(calls.SetTemplateEnabled![0]).toMatchObject({
      templateId: "postgres",
      enabled: false,
      expectedRevision: 3n,
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    await user.click(screen.getByRole("switch", { name: "启用模板 Whoami" }));
    await waitFor(() => expect(calls.SetTemplateEnabled).toHaveLength(2));
    expect(calls.SetTemplateEnabled![1]).toMatchObject({
      templateId: "whoami",
      enabled: true,
      expectedRevision: 1n,
    });
    await waitFor(() => expect(calls.ListTemplates!.length).toBeGreaterThan(1));
  });

  it("内置模板重置走 ResetBuiltinTemplate，自定义模板删除走 DeleteTemplate 且内置行无删除入口", async () => {
    const user = userEvent.setup();
    const calls = mountTemplatesPage({
      ListTemplates: () => ({ templates: [builtinPostgres, customWhoami] }),
      ResetBuiltinTemplate: () => ({ template: builtinPostgres }),
      DeleteTemplate: () => ({}),
    });

    await screen.findByText("Whoami");

    // Builtin rows offer reset but never delete.
    await user.click(within(templateRow("PostgreSQL")).getByRole("button", { name: "重置" }));
    const resetDialog = await screen.findByRole("dialog");
    await user.click(within(resetDialog).getByRole("button", { name: "确认" }));
    await waitFor(() => expect(calls.ResetBuiltinTemplate).toHaveLength(1));
    expect(calls.ResetBuiltinTemplate![0]).toMatchObject({ templateId: "postgres" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    // Custom rows offer delete but never reset.
    await user.click(within(templateRow("Whoami")).getByRole("button", { name: "删除" }));
    const deleteDialog = await screen.findByRole("dialog");
    await user.click(within(deleteDialog).getByRole("button", { name: "确认" }));
    await waitFor(() => expect(calls.DeleteTemplate).toHaveLength(1));
    expect(calls.DeleteTemplate![0]).toMatchObject({ templateId: "whoami", expectedRevision: 1n });
    await waitFor(() => expect(calls.ListTemplates!.length).toBeGreaterThan(1));
  });

  it("新建模板弹窗渲染必填红星并在失焦时校验空值、非法 JSON 与非法排序值", async () => {
    const user = userEvent.setup();
    mountTemplatesPage({
      ListTemplates: () => ({ templates: [builtinPostgres] }),
    });

    await screen.findByRole("heading", { name: "应用模板" });
    await user.click(screen.getByRole("button", { name: "新建模板" }));
    const dialog = await screen.findByRole("dialog");

    expect(within(dialog).getByText("模板声明（JSON 或 YAML）").parentElement?.textContent).toContain("*");
    expect(within(dialog).getByText("排序值").parentElement?.textContent).toContain("*");

    const specInput = within(dialog).getByLabelText("模板声明");
    await user.click(specInput);
    await user.tab();
    expect(await within(dialog).findByText(/请填写模板声明（JSON 或 YAML）/)).toBeTruthy();
    expect(specInput.getAttribute("aria-invalid")).toBe("true");

    fireEvent.change(specInput, { target: { value: "{ bad json" } });
    expect(await within(dialog).findByText(/JSON 语法有误/)).toBeTruthy();

    await user.click(within(dialog).getByRole("button", { name: "填入示例 JSON" }));
    expect(specInput.getAttribute("aria-invalid")).toBe("false");

    const sortInput = within(dialog).getByLabelText("排序值");
    await user.clear(sortInput);
    await user.tab();
    expect(await within(dialog).findByText(/排序值须为 0～1000000 之间的整数/)).toBeTruthy();
    expect(sortInput.getAttribute("aria-invalid")).toBe("true");
  });
});
