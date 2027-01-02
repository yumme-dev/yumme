import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { router } from "../router";
import { Code, ConnectError } from "@connectrpc/connect";
import { errorMessage, platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";

// Non-portal stand-in for shadcn Select to avoid jsdom 29 focus-trap deadlock.
vi.mock("../components/ui/select", async () => {
  const React = await import("react");
  type SelectState = { value?: string; onValueChange?: (next: string) => void; disabled?: boolean };
  const SelectContext = React.createContext<SelectState>({});
  const Select = ({
    value,
    onValueChange,
    disabled,
    children,
  }: {
    value?: string;
    onValueChange?: (next: string) => void;
    disabled?: boolean;
    children?: ReactNode;
  }) =>
    React.createElement(
      SelectContext.Provider,
      { value: { value, onValueChange, disabled } },
      React.createElement("div", { "data-slot": "select-mock" }, children),
    );
  const SelectTrigger = ({ children, ...rest }: { children?: ReactNode } & Record<string, unknown>) => {
    const state = React.useContext(SelectContext);
    return React.createElement(
      "button",
      { type: "button", role: "combobox", disabled: state.disabled, ...rest },
      children,
    );
  };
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

function mountPage(path: string, handlers: Record<string, Handler> = {}) {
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
    history: createMemoryHistory({ initialEntries: [path] }),
  });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={instance} />
    </QueryClientProvider>,
  );
  return calls;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("全局管理 · 统一镜像仓库管理", () => {
  const registries = [
    {
      id: "reg-builtin",
      name: "平台内置仓库",
      url: "https://registry.internal.local",
      repositoryPrefix: "yumme",
      provider: "BUILTIN",
      isBuiltin: true,
      cacheMode: "min",
      status: "ACTIVE",
      credentialConfigured: true,
      verifiedAt: "2026-12-30T10:00:00Z",
      revision: 1n,
    },
    {
      id: "reg-ghcr",
      name: "GHCR 输出仓库",
      url: "https://ghcr.io",
      repositoryPrefix: "my-org",
      provider: "GHCR",
      isBuiltin: false,
      cacheMode: "max",
      status: "ACTIVE",
      credentialConfigured: true,
      verifiedAt: "",
      revision: 3n,
    },
  ];
  const environments = [
    { id: "env-1", slug: "prod", name: "生产环境", registryId: "reg-ghcr", revision: 1n },
  ];

  it("区分内置仓库与外部仓库，隐藏内置删除按钮，支持删除外部仓库", async () => {
    const user = userEvent.setup();
    const calls = mountPage("/platform/registries", {
      ListRegistries: () => ({ registries, nextCursor: "" }),
      ListEnvironments: () => ({ environments, nextCursor: "" }),
      DeleteRegistry: () => ({}),
    });

    const builtinRow = (await screen.findByText("平台内置仓库")).closest("tr")!;
    expect(within(builtinRow).getByText("内置仓库")).toBeTruthy();
    expect(within(builtinRow).getByText("精简缓存 (min)")).toBeTruthy();
    expect(within(builtinRow).queryByRole("button", { name: "删除" })).toBeNull();

    const ghcrRow = screen.getByText("GHCR 输出仓库").closest("tr")!;
    expect(within(ghcrRow).getByText("GitHub Container Registry (GHCR)")).toBeTruthy();
    expect(within(ghcrRow).getByText("全量缓存 (max)")).toBeTruthy();
    expect(within(ghcrRow).getByText("生产环境")).toBeTruthy();

    await user.click(within(ghcrRow).getByRole("button", { name: "删除" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("button", { name: "确认" }));
    await waitFor(() => expect(calls.DeleteRegistry).toHaveLength(1));
    expect(calls.DeleteRegistry![0]).toMatchObject({
      registryId: "reg-ghcr",
      expectedRevision: 3n,
    });
  });

  it("添加仓库弹窗支持选择 provider 与 cacheMode，编辑时锁定 provider", async () => {
    const user = userEvent.setup();
    mountPage("/platform/registries", {
      ListRegistries: () => ({ registries, nextCursor: "" }),
      ListEnvironments: () => ({ environments, nextCursor: "" }),
    });

    await screen.findByText("GHCR 输出仓库");
    await user.click(screen.getByRole("button", { name: "添加仓库" }));
    const createDialog = await screen.findByRole("dialog");
    const cacheModeCombo = within(createDialog).getByRole("combobox", { name: "构建缓存模式" });
    expect(cacheModeCombo.textContent).toBe("off");
    const providerCombo = within(createDialog).getByRole("combobox", { name: "仓库类型" }) as HTMLButtonElement;
    expect(providerCombo.disabled).toBe(false);
    await user.click(providerCombo);
    await user.click(within(createDialog).getByRole("option", { name: "Docker Hub" }));
    expect(within(createDialog).getByText(/registry-1\.docker\.io/)).toBeTruthy();
    await user.click(within(createDialog).getByRole("button", { name: "取消" }));

    const ghcrRow = screen.getByText("GHCR 输出仓库").closest("tr")!;
    await user.click(within(ghcrRow).getByRole("button", { name: "编辑" }));
    const editDialog = await screen.findByRole("dialog");
    const editProvider = within(editDialog).getByRole("combobox", { name: "仓库类型" }) as HTMLButtonElement;
    expect(editProvider.disabled).toBe(true);
  });
});

describe("全局管理 · 集群接入命令向导", () => {
  it("创建注册令牌后展示 join-cluster.sh 命令并支持切换接入模式", async () => {
    const user = userEvent.setup();
    mountPage("/platform/clusters", {
      ListClusters: () => ({
        clusters: [{ id: "c1", name: "edge-1", workerId: "w1", status: "ACTIVE", capacity: 1, revision: 1n }],
        nextCursor: "",
      }),
      ListClusterMachines: () => ({ observedAt: "", machines: [] }),
      GetClusterNodeMetrics: () => ({ points: [] }),
      CreateClusterRegistration: () => ({ token: "reg-tok-123" }),
    });

    await screen.findByText("edge-1");
    await user.click(screen.getByRole("button", { name: "注册令牌" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("button", { name: "确认" }));

    expect(await screen.findByText("接入命令向导（join-cluster.sh）")).toBeTruthy();
    expect(screen.getByText(/--mode auto/)).toBeTruthy();
    expect(screen.getByText(/:8443/)).toBeTruthy();

    await user.click(screen.getByRole("combobox", { name: "集群接入模式" }));
    await user.click(screen.getByRole("option", { name: "接入已有 Kubernetes (existing-k8s)" }));
    expect(screen.getAllByText(/--mode existing-k8s/).length).toBeGreaterThan(0);
    expect(screen.getByText(/--ingress-namespace/)).toBeTruthy();
    expect(screen.getByText(/--ingress-pod-selector/)).toBeTruthy();
  });

  it("已接入集群禁用注册令牌按钮并展示已接入状态，冲突错误文案不重复拼接", async () => {
    mountPage("/platform/clusters", {
      ListClusters: () => ({
        clusters: [
          {
            id: "c1", name: "enrolled-1", workerId: "w1", status: "ACTIVE",
            capacity: 1, revision: 1n, hasActiveCertificate: true, hasUnrevokedCertificate: true,
          },
          {
            id: "c2", name: "expired-1", workerId: "w2", status: "ACTIVE",
            capacity: 1, revision: 1n, hasActiveCertificate: false, hasUnrevokedCertificate: true, certificateExpired: true,
          },
          {
            id: "c3", name: "not-yet-1", workerId: "w3", status: "ACTIVE",
            capacity: 1, revision: 1n, hasActiveCertificate: false, hasUnrevokedCertificate: true, certificateNotYetValid: true,
          },
          {
            id: "c4", name: "draining-1", workerId: "w4", status: "DRAINING",
            capacity: 1, revision: 1n, hasActiveCertificate: false, hasUnrevokedCertificate: false,
          },
        ],
        nextCursor: "",
      }),
      ListClusterMachines: () => ({ observedAt: "", machines: [] }),
      GetClusterNodeMetrics: () => ({ points: [] }),
    });

    const clusterTable = await screen.findByRole("table", { name: "实例集群列表" });
    const enrolledRow = within(clusterTable).getByText("enrolled-1").closest("tr")!;
    expect(within(enrolledRow).getByText("已接入")).toBeTruthy();
    expect((within(enrolledRow).getByRole("button", { name: "注册令牌" }) as HTMLButtonElement).disabled).toBe(true);

    const expiredRow = within(clusterTable).getByText("expired-1").closest("tr")!;
    expect(within(expiredRow).getByText("证书已过期")).toBeTruthy();
    expect((within(expiredRow).getByRole("button", { name: "注册令牌" }) as HTMLButtonElement).disabled).toBe(true);

    const notYetRow = within(clusterTable).getByText("not-yet-1").closest("tr")!;
    expect(within(notYetRow).getByText("证书未生效")).toBeTruthy();
    expect((within(notYetRow).getByRole("button", { name: "注册令牌" }) as HTMLButtonElement).disabled).toBe(true);

    const drainingRow = within(clusterTable).getByText("draining-1").closest("tr")!;
    expect((within(drainingRow).getByRole("button", { name: "注册令牌" }) as HTMLButtonElement).disabled).toBe(true);

    // Ensure conflict error formatting never duplicates the generic prefix and preserves exact detail strings.
    expect(errorMessage(new ConnectError("数据已变化，请刷新后重试", Code.Aborted))).toBe("数据发生冲突，请刷新后重试。");
    expect(
      errorMessage(new ConnectError("数据已变化，请刷新后重试: 该集群仍持有未吊销的节点证书，如需重新签发请先吊销现有证书或停用后重新启用", Code.Aborted)),
    ).toBe("数据已变化，请刷新后重试: 该集群仍持有未吊销的节点证书，如需重新签发请先吊销现有证书或停用后重新启用");
  });
});
