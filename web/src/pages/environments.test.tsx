import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { router } from "../router";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";

// Radix Select opens a focus-trapped portal that deadlocks jsdom 29's focus
// event adjustment. Use a plain non-portal stand-in so dialog form state and
// RPC payloads are exercised deterministically in unit tests.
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

const nodeProd = {
  id: "node-1",
  name: "prod-cluster",
  workerId: "worker-prod-1",
  status: "ACTIVE",
  clusterNodeUid: "uid-1",
  os: "linux",
  arch: "amd64",
  connectedAt: "2026-11-01T08:00:00Z",
  lastSeen: "2026-11-01T08:05:00Z",
  buildReady: true,
  runtimeReady: true,
  ingressReady: true,
  metricsReady: true,
  readinessReason: "",
  capacity: 4,
  revision: 1n,
  concurrencyMode: "AUTO",
  autoCapacity: 4,
  effectiveCapacity: 4,
};

const nodeDev = {
  ...nodeProd,
  id: "node-2",
  name: "dev-cluster",
  workerId: "worker-dev-1",
};

const registryMain = {
  id: "reg-1",
  name: "主镜像仓库",
  url: "https://registry.example.com",
  repositoryPrefix: "yumme",
  status: "ACTIVE",
  credentialConfigured: true,
  revision: 1n,
  verifiedAt: "2026-11-01T08:00:00Z",
};

function makeEnvironment(overrides: Partial<Message> = {}): Message {
  return {
    id: "env-prod",
    slug: "prod",
    name: "生产环境",
    description: "默认生产集群",
    clusterNodeId: "node-1",
    clusterNodeName: "prod-cluster",
    buildNodeId: "",
    registryId: "reg-1",
    repositoryPrefix: "yumme-prod",
    baseDomain: "apps.example.com",
    resourceDefault: { cpuMillis: 250n, memoryMib: 256n },
    resourceLimits: { cpuMillis: 2000n, memoryMib: 2048n },
    autoRecoveryEnabled: true,
    sortOrder: 10,
    isDefault: true,
    revision: 2n,
    createdAt: "2026-11-01T08:00:00Z",
    updatedAt: "2026-11-01T08:00:00Z",
    ...overrides,
  };
}

const prodEnv = makeEnvironment();
const stagingEnv = makeEnvironment({
  id: "env-staging",
  slug: "staging",
  name: "预发环境",
  description: "发布前验证环境",
  clusterNodeId: "node-2",
  clusterNodeName: "dev-cluster",
  buildNodeId: "node-1",
  registryId: "reg-1",
  repositoryPrefix: "yumme-staging",
  baseDomain: "staging.apps.example.com",
  resourceDefault: { cpuMillis: 150n, memoryMib: 128n },
  resourceLimits: { cpuMillis: 1000n, memoryMib: 1024n },
  autoRecoveryEnabled: false,
  sortOrder: 20,
  isDefault: false,
  revision: 4n,
});

function mountEnvironmentsPage(handlers: Record<string, Handler> = {}) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const calls: Record<string, Message[]> = {};
  const defaults: Record<string, Handler> = {
    ListEnvironments: () => ({ environments: [prodEnv, stagingEnv] }),
    ListNodes: () => ({ nodes: [nodeProd, nodeDev], nextCursor: "" }),
    ListRegistries: () => ({ registries: [registryMain], nextCursor: "" }),
  };
  const merged = { ...defaults, ...handlers };
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, message) => {
    const handler = merged[method.name];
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
    history: createMemoryHistory({ initialEntries: ["/platform/environments"] }),
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={instance} />
    </QueryClientProvider>,
  );
  return calls;
}

function envRow(name: string) {
  return screen.getByText(name).closest("tr")!;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("全局管理 · 环境与集群", () => {
  it("展示环境列表的默认标记、绑定集群节点、域名、仓库前缀与资源信息", async () => {
    const calls = mountEnvironmentsPage();

    expect(await screen.findByRole("heading", { name: "环境与集群" })).toBeTruthy();
    await screen.findByText("生产环境");
    expect(calls.ListEnvironments).toHaveLength(1);
    expect(calls.ListNodes).toHaveLength(1);
    expect(calls.ListRegistries).toHaveLength(1);

    const prodRow = envRow("生产环境");
    expect(within(prodRow).getByText("默认")).toBeTruthy();
    expect(within(prodRow).getByText("prod")).toBeTruthy();
    expect(within(prodRow).getByText("prod-cluster")).toBeTruthy();
    expect(within(prodRow).getByText("apps.example.com")).toBeTruthy();
    expect(within(prodRow).getByText("yumme-prod")).toBeTruthy();
    expect(within(prodRow).getByText("默认：250m / 256 MiB")).toBeTruthy();
    expect(within(prodRow).getByText("上限：2000m / 2048 MiB")).toBeTruthy();
    expect(within(prodRow).getByText("自动恢复已启用")).toBeTruthy();
    expect(within(prodRow).queryByRole("button", { name: "设为默认" })).toBeNull();
    expect((within(prodRow).getByRole("button", { name: "删除" }) as HTMLButtonElement).disabled).toBe(true);

    const stagingRow = envRow("预发环境");
    expect(within(stagingRow).queryByText("默认")).toBeNull();
    expect(within(stagingRow).getByText("staging")).toBeTruthy();
    expect(within(stagingRow).getByText("dev-cluster")).toBeTruthy();
    expect(within(stagingRow).getByText("staging.apps.example.com")).toBeTruthy();
    expect(within(stagingRow).getByText("自动恢复未启用")).toBeTruthy();
    expect(within(stagingRow).getByRole("button", { name: "设为默认" })).toBeTruthy();
    expect((within(stagingRow).getByRole("button", { name: "删除" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("新建环境弹窗提交 CreateEnvironment 完整载荷并刷新列表", async () => {
    const user = userEvent.setup();
    const calls = mountEnvironmentsPage({
      CreateEnvironment: () => ({
        environment: makeEnvironment({ id: "env-dev", slug: "dev", name: "开发环境", isDefault: false }),
      }),
    });

    await screen.findByText("生产环境");
    await user.click(screen.getByRole("button", { name: "新建环境" }));
    const dialog = await screen.findByRole("dialog");

    await user.type(within(dialog).getByLabelText("环境标识（slug）"), "dev");
    await user.type(within(dialog).getByLabelText("环境名称"), "开发环境");
    await user.type(within(dialog).getByLabelText("环境说明"), "日常开发联调集群");

    const listboxes = within(dialog).getAllByRole("listbox");
    // 0: clusterNodeId, 1: buildNodeId (defaults to __auto__), 2: registryId
    await user.click(within(listboxes[0]!).getByRole("option", { name: /dev-cluster/ }));
    await user.click(within(listboxes[2]!).getByRole("option", { name: /主镜像仓库/ }));

    await user.type(within(dialog).getByLabelText("镜像仓库前缀"), "yumme-dev");
    await user.type(within(dialog).getByLabelText("默认根域名"), "dev.apps.example.com");

    const sortInput = within(dialog).getByLabelText("排序值");
    await user.clear(sortInput);
    await user.type(sortInput, "30");

    await user.click(within(dialog).getByRole("switch", { name: "启用自动恢复" }));
    await user.click(within(dialog).getByRole("button", { name: "创建环境" }));

    await waitFor(() => expect(calls.CreateEnvironment).toHaveLength(1));
    expect(calls.CreateEnvironment![0]).toMatchObject({
      slug: "dev",
      name: "开发环境",
      description: "日常开发联调集群",
      clusterNodeId: "node-2",
      buildNodeId: "",
      registryId: "reg-1",
      repositoryPrefix: "yumme-dev",
      baseDomain: "dev.apps.example.com",
      resourceDefault: { cpuMillis: 250n, memoryMib: 256n },
      resourceLimits: { cpuMillis: 2000n, memoryMib: 2048n },
      autoRecoveryEnabled: true,
      sortOrder: 30,
      isDefault: false,
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(calls.ListEnvironments!.length).toBeGreaterThan(1));
  });

  it("编辑环境弹窗携带 environmentId 与 expectedRevision 提交 UpdateEnvironment", async () => {
    const user = userEvent.setup();
    const calls = mountEnvironmentsPage({
      UpdateEnvironment: () => ({ environment: stagingEnv }),
    });

    await screen.findByText("预发环境");
    await user.click(within(envRow("预发环境")).getByRole("button", { name: "编辑" }));
    const dialog = await screen.findByRole("dialog");

    const nameInput = within(dialog).getByLabelText("环境名称") as HTMLInputElement;
    await waitFor(() => expect(nameInput.value).toBe("预发环境"));
    await user.clear(nameInput);
    await user.type(nameInput, "预发验证环境");

    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(calls.UpdateEnvironment).toHaveLength(1));
    expect(calls.UpdateEnvironment![0]).toMatchObject({
      environmentId: "env-staging",
      name: "预发验证环境",
      clusterNodeId: "node-2",
      buildNodeId: "node-1",
      registryId: "reg-1",
      repositoryPrefix: "yumme-staging",
      baseDomain: "staging.apps.example.com",
      expectedRevision: 4n,
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(calls.ListEnvironments!.length).toBeGreaterThan(1));
  });

  it("点击设为默认调用 SetDefaultEnvironment 并刷新列表", async () => {
    const user = userEvent.setup();
    const calls = mountEnvironmentsPage({
      SetDefaultEnvironment: () => ({ environment: { ...stagingEnv, isDefault: true } }),
    });

    await screen.findByText("预发环境");
    await user.click(within(envRow("预发环境")).getByRole("button", { name: "设为默认" }));

    await waitFor(() => expect(calls.SetDefaultEnvironment).toHaveLength(1));
    expect(calls.SetDefaultEnvironment![0]).toMatchObject({ environmentId: "env-staging" });
    await waitFor(() => expect(calls.ListEnvironments!.length).toBeGreaterThan(1));
  });

  it("非默认环境通过确认弹窗调用 DeleteEnvironment，默认环境禁止删除", async () => {
    const user = userEvent.setup();
    const calls = mountEnvironmentsPage({
      DeleteEnvironment: () => ({}),
    });

    await screen.findByText("预发环境");

    const defaultDeleteBtn = within(envRow("生产环境")).getByRole("button", { name: "删除" }) as HTMLButtonElement;
    expect(defaultDeleteBtn.disabled).toBe(true);

    await user.click(within(envRow("预发环境")).getByRole("button", { name: "删除" }));
    const confirmDialog = await screen.findByRole("dialog");
    await user.click(within(confirmDialog).getByRole("button", { name: "确认" }));

    await waitFor(() => expect(calls.DeleteEnvironment).toHaveLength(1));
    expect(calls.DeleteEnvironment![0]).toMatchObject({ environmentId: "env-staging" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await waitFor(() => expect(calls.ListEnvironments!.length).toBeGreaterThan(1));
  });
});
