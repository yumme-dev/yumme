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

const clusterProd = {
  id: "node-1",
  name: "prod-cluster",
  workerId: "worker-prod-1",
  status: "ACTIVE",
  clusterUid: "uid-1",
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

const clusterDev = {
  ...clusterProd,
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
    defaultClusterId: "node-1",
    defaultClusterName: "prod-cluster",
    buildClusterId: "",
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
    clusters: [{ clusterId: "node-1", clusterName: "prod-cluster", isDefault: true }],
    ...overrides,
  };
}

const prodEnv = makeEnvironment();
const stagingEnv = makeEnvironment({
  id: "env-staging",
  slug: "staging",
  name: "预发环境",
  description: "发布前验证环境",
  defaultClusterId: "node-2",
  defaultClusterName: "dev-cluster",
  buildClusterId: "node-1",
  registryId: "reg-1",
  repositoryPrefix: "yumme-staging",
  baseDomain: "staging.apps.example.com",
  resourceDefault: { cpuMillis: 150n, memoryMib: 128n },
  resourceLimits: { cpuMillis: 1000n, memoryMib: 1024n },
  autoRecoveryEnabled: false,
  sortOrder: 20,
  isDefault: false,
  revision: 4n,
  clusters: [
    { clusterId: "node-2", clusterName: "dev-cluster", isDefault: true },
    { clusterId: "node-1", clusterName: "prod-cluster", isDefault: false },
  ],
});

function mountEnvironmentsPage(handlers: Record<string, Handler> = {}) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const calls: Record<string, Message[]> = {};
  const defaults: Record<string, Handler> = {
    ListEnvironments: () => ({ environments: [prodEnv, stagingEnv] }),
    ListClusters: () => ({ clusters: [clusterProd, clusterDev], nextCursor: "" }),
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
  it("展示环境列表的默认标记、多集群关联徽章、域名、仓库前缀与资源信息", async () => {
    const calls = mountEnvironmentsPage();

    expect(await screen.findByRole("heading", { name: "环境与集群" })).toBeTruthy();
    await screen.findByText("生产环境");
    expect(calls.ListEnvironments).toHaveLength(1);
    expect(calls.ListClusters).toHaveLength(1);
    expect(calls.ListRegistries).toHaveLength(1);

    const prodRow = envRow("生产环境");
    // 环境默认徽章 + 默认集群徽章各出现一次。
    expect(within(prodRow).getAllByText("默认")).toHaveLength(2);
    expect(within(prodRow).getByText("prod")).toBeTruthy();
    expect(within(prodRow).getByText("prod-cluster")).toBeTruthy();
    expect(within(prodRow).getByText("构建集群：自动选择")).toBeTruthy();
    expect(within(prodRow).getByText("apps.example.com")).toBeTruthy();
    expect(within(prodRow).getByText("yumme-prod")).toBeTruthy();
    expect(within(prodRow).getByText("默认：250m / 256 MiB")).toBeTruthy();
    expect(within(prodRow).getByText("上限：2000m / 2048 MiB")).toBeTruthy();
    expect(within(prodRow).getByText("自动恢复已启用")).toBeTruthy();
    expect(within(prodRow).queryByRole("button", { name: "设为默认" })).toBeNull();
    expect((within(prodRow).getByRole("button", { name: "删除" }) as HTMLButtonElement).disabled).toBe(true);

    const stagingRow = envRow("预发环境");
    // M:N：预发环境同时关联 dev-cluster（默认）与 prod-cluster，且有构建集群提示。
    expect(within(stagingRow).getAllByText("默认")).toHaveLength(1);
    expect(within(stagingRow).getByText("staging")).toBeTruthy();
    expect(within(stagingRow).getByText("dev-cluster")).toBeTruthy();
    expect(within(stagingRow).getByText("prod-cluster")).toBeTruthy();
    expect(within(stagingRow).getByText("构建集群：prod-cluster")).toBeTruthy();
    expect(within(stagingRow).getByText("staging.apps.example.com")).toBeTruthy();
    expect(within(stagingRow).getByText("自动恢复未启用")).toBeTruthy();
    expect(within(stagingRow).getByRole("button", { name: "设为默认" })).toBeTruthy();
    expect((within(stagingRow).getByRole("button", { name: "删除" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("新建环境弹窗支持多选集群、默认集群与构建集群，提交 CreateEnvironment 完整载荷并刷新列表", async () => {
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

    // 通过 shadcn Checkbox 多选两个集群；勾选首个集群后自动成为默认集群。
    await user.click(within(dialog).getByLabelText(/dev-cluster/));
    await user.click(within(dialog).getByLabelText(/prod-cluster/));
    expect(within(dialog).getByRole("checkbox", { name: /dev-cluster/ })).toHaveProperty("checked", true);
    expect(within(dialog).getByRole("checkbox", { name: /prod-cluster/ })).toHaveProperty("checked", true);

    // listboxes: 0 默认集群（仅含已关联集群）, 1 构建集群, 2 输出仓库
    const listboxes = within(dialog).getAllByRole("listbox");
    await user.click(within(listboxes[0]!).getByRole("option", { name: /prod-cluster/ }));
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
      clusterIds: ["node-2", "node-1"],
      defaultClusterId: "node-1",
      buildClusterId: "",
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

  it("取消勾选默认集群时自动改选剩余集群中的第一个为默认", async () => {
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

    await user.click(within(dialog).getByLabelText(/prod-cluster/));
    await user.click(within(dialog).getByLabelText(/dev-cluster/));
    // 默认集群随首选项自动落为 prod-cluster；默认集群下拉仅包含已关联集群。
    const listboxes = within(dialog).getAllByRole("listbox");
    expect(within(listboxes[0]!).getByRole("option", { name: /prod-cluster/ })).toBeTruthy();
    expect(within(listboxes[0]!).getByRole("option", { name: /dev-cluster/ })).toBeTruthy();

    // 取消勾选当前默认集群 prod-cluster 后，默认自动改选为剩余的 dev-cluster。
    await user.click(within(dialog).getByLabelText(/prod-cluster/));
    expect(within(dialog).getByRole("checkbox", { name: /prod-cluster/ })).toHaveProperty("checked", false);
    expect(within(listboxes[0]!).queryByRole("option", { name: /prod-cluster/ })).toBeNull();

    // 选择输出仓库后提交。
    await user.click(within(listboxes[2]!).getByRole("option", { name: /主镜像仓库/ }));
    await user.click(within(dialog).getByRole("button", { name: "创建环境" }));

    await waitFor(() => expect(calls.CreateEnvironment).toHaveLength(1));
    expect(calls.CreateEnvironment![0]).toMatchObject({
      slug: "dev",
      clusterIds: ["node-2"],
      defaultClusterId: "node-2",
      buildClusterId: "",
    });
  });

  it("编辑环境弹窗回填多集群关联并携带 environmentId 与 expectedRevision 提交 UpdateEnvironment", async () => {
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

    // 回填：预发环境同时关联 dev-cluster（默认）与 prod-cluster。
    expect(within(dialog).getByRole("checkbox", { name: /dev-cluster/ })).toHaveProperty("checked", true);
    expect(within(dialog).getByRole("checkbox", { name: /prod-cluster/ })).toHaveProperty("checked", true);
    // 追加勾选不会改动已有选择；直接保存。
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(calls.UpdateEnvironment).toHaveLength(1));
    expect(calls.UpdateEnvironment![0]).toMatchObject({
      environmentId: "env-staging",
      name: "预发验证环境",
      clusterIds: ["node-2", "node-1"],
      defaultClusterId: "node-2",
      buildClusterId: "node-1",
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

  it("新建环境弹窗为必填字段展示红星，失焦即时校验域名与资源上限并在修正后清除", async () => {
    const user = userEvent.setup();
    mountEnvironmentsPage();

    await screen.findByText("生产环境");
    await user.click(screen.getByRole("button", { name: "新建环境" }));
    const dialog = await screen.findByRole("dialog");

    // Required fields show a red asterisk; optional fields omit it.
    expect(within(dialog).getByText("环境标识（slug）").parentElement?.textContent).toContain("*");
    expect(within(dialog).getByText("环境名称").parentElement?.textContent).toContain("*");
    expect(within(dialog).getByText("关联集群").parentElement?.textContent).toContain("*");
    expect(within(dialog).getByText("默认集群").parentElement?.textContent).toContain("*");
    expect(within(dialog).getByText("输出镜像仓库").parentElement?.textContent).toContain("*");
    expect(within(dialog).getByText("排序值").parentElement?.textContent).toContain("*");
    expect(within(dialog).getByText("默认 CPU（毫核）").parentElement?.textContent).toContain("*");
    expect(within(dialog).getByText("环境说明").parentElement?.textContent).not.toContain("*");
    expect(within(dialog).getByText("构建集群（选填）").parentElement?.textContent).not.toContain("*");
    expect(within(dialog).getByText("镜像仓库前缀").parentElement?.textContent).not.toContain("*");
    expect(within(dialog).getByText("默认根域名").parentElement?.textContent).not.toContain("*");

    // Blurring an empty slug immediately reports an error and marks aria-invalid.
    const slugInput = within(dialog).getByLabelText("环境标识（slug）");
    await user.click(slugInput);
    await user.tab();
    expect(await within(dialog).findByText("请填写环境标识（slug），例如 dev 或 staging。")).toBeTruthy();
    expect(slugInput.getAttribute("aria-invalid")).toBe("true");
    await user.type(slugInput, "dev");
    expect(within(dialog).queryByText("请填写环境标识（slug），例如 dev 或 staging。")).toBeNull();
    expect(slugInput.getAttribute("aria-invalid")).toBe("false");

    // A base domain with a URL scheme fails on blur and clears once fixed.
    const domainInput = within(dialog).getByLabelText("默认根域名");
    await user.type(domainInput, "https://dev.apps.example.com");
    await user.tab();
    expect(
      await within(dialog).findByText("默认根域名不能包含协议头（如 https://）或路径，请仅填写域名本身（例如 dev.apps.example.com）。"),
    ).toBeTruthy();
    expect(domainInput.getAttribute("aria-invalid")).toBe("true");
    await user.clear(domainInput);
    await user.type(domainInput, "dev.apps.example.com");
    expect(domainInput.getAttribute("aria-invalid")).toBe("false");

    // Default CPU above the limit reports immediately and clears when the limit is raised.
    const defaultCpuInput = within(dialog).getByLabelText("默认 CPU（毫核）");
    const limitCpuInput = within(dialog).getByLabelText("CPU 上限（毫核）");
    await user.clear(defaultCpuInput);
    await user.type(defaultCpuInput, "3000");
    await user.tab();
    expect(await within(dialog).findByText("默认 CPU 不能大于 CPU 上限（2000m），请调小默认值或提高上限。")).toBeTruthy();
    await user.clear(limitCpuInput);
    await user.type(limitCpuInput, "4000");
    expect(defaultCpuInput.getAttribute("aria-invalid")).toBe("false");
  });
});
