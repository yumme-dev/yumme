import { defaultDeploymentFixture } from "./deployment-fixture";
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
import { CreateUserResponseSchema, GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { SaveRuntimeConfigResponseSchema } from "../gen/platform/v1/runtime_config_pb";
import { GetRuntimeSettingResponseSchema, UpdateRegistryResponseSchema, UpdateRuntimeSettingResponseSchema, VerifyRegistryResponseSchema } from "../gen/platform/v1/inventory_pb";

// Radix Select opens a focus-trapped portal that deadlocks jsdom 29's focus
// event adjustment. Use a plain non-portal stand-in so dialog form state and
// RPC payloads are exercised deterministically in unit tests.
vi.mock("../components/ui/select", async () => {
  const React = await import("react");
  type SelectState = { value?: string; onValueChange?: (next: string) => void; labels: Map<string, ReactNode> };
  const SelectContext = React.createContext<SelectState>({ labels: new Map() });
  const collectLabels = (node: ReactNode, map: Map<string, ReactNode>) => {
    React.Children.forEach(node, (child) => {
      if (!React.isValidElement<{ value?: string; children?: ReactNode }>(child)) return;
      if (typeof child.props.value === "string") {
        map.set(child.props.value, child.props.children);
      } else if (child.props.children) {
        collectLabels(child.props.children, map);
      }
    });
  };
  const Select = ({
    value,
    onValueChange,
    children,
  }: {
    value?: string;
    onValueChange?: (next: string) => void;
    children?: ReactNode;
  }) => {
    const labels = new Map<string, ReactNode>();
    collectLabels(children, labels);
    return React.createElement(
      SelectContext.Provider,
      { value: { value, onValueChange, labels } },
      React.createElement("div", { "data-slot": "select-mock" }, children),
    );
  };
  const SelectTrigger = ({ children, ...rest }: { children?: ReactNode } & Record<string, unknown>) =>
    React.createElement("button", { type: "button", role: "combobox", ...rest }, children);
  const SelectValue = ({ placeholder }: { placeholder?: string }) => {
    const state = React.useContext(SelectContext);
    const label = state.value !== undefined ? state.labels.get(state.value) : undefined;
    return React.createElement("span", null, label ?? state.value ?? placeholder ?? "");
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

function mount(path: string, admin = false) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(sessionOptions.queryKey, create(GetSessionResponseSchema, { csrfToken: "csrf", user: { id: "user-current", username: "current", status: "ACTIVE", instanceAdmin: admin, authVersion: 1n } }));
  const instance = createRouter({ routeTree: router.options.routeTree, history: createMemoryHistory({ initialEntries: [path] }) });
  render(<QueryClientProvider client={client}><RouterProvider router={instance} /></QueryClientProvider>);
  return client;
}
afterEach(() => { cleanup(); vi.restoreAllMocks(); });
describe("正式页面权限与作用域", () => {
  it("应用详情顶栏提供交互面包屑，不再渲染页内返回应用行", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }
        : method.name === "ListWorkspaces" ? { workspaces: [] }
        : method.name === "ListApplications" ? { applications: [{ id: "a1", name: "app1", capabilities: ["workspace:read"] }, { id: "a2", name: "app2", capabilities: [] }] }
        : method.name === "GetApplication" ? { application: { id: "a1", workspaceId: "w1", name: "app1", capabilities: ["workspace:read", "build:read"] } }
        : method.name === "ListBuilds" ? { builds: [] }
        : method.name === "ListDeployments" ? { operations: [] }
        : method.name === "GetRuntimeStatus" ? { status: { generation: 1n } }
        : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    mount("/w/w1/apps/a1");
    // 空间名就位（GetWorkspace 返回后，面包屑空间段以空间名渲染为统一下拉切换器）
    const workspaceSwitcher = await screen.findByRole("button", { name: "切换工作空间" });
    await waitFor(() => expect(workspaceSwitcher.textContent).toContain("空间"));
    expect(await screen.findByRole("button", { name: "切换应用" })).toBeTruthy();
    expect(screen.queryByText("返回应用")).toBeNull();
  });

  it("个人页不出现空间切换或空间管理", async () => {
    mount("/account");
    await screen.findByRole("heading", { name: /^个人账户$/ });
    expect(screen.queryByRole("button", { name: "切换工作空间" })).toBeNull();
    expect(screen.queryByText("空间管理")).toBeNull();
    expect(screen.getByRole("heading", { name: "修改密码" })).toBeTruthy();
  });
  it("普通账户直达全局页不请求用户列表", async () => {
    const list = vi.spyOn(platform.identity, "listUsers");
    mount("/platform/users");
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "此页面仅供全局管理员使用。");
    expect(list).not.toHaveBeenCalled();
    expect(screen.queryByRole("button", { name: "切换工作空间" })).toBeNull();
  });
  it("创建应用重试复用幂等键，修改名称才生成新键", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read", "application:create"] } } : method.name === "ListWorkspaces" ? { workspaces: [] } : { applications: [] };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const submit = vi.spyOn(platform.applications, "createApplication").mockRejectedValue(new Error("网络连接中断，结果尚未确认"));
    mount("/w/w1/apps"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "创建应用" }));
    await user.type(screen.getByLabelText("应用名称"), "first-app");
    await user.click(screen.getByRole("button", { name: "创建并配置" }));
    await screen.findByRole("alert");
    await user.click(screen.getByRole("button", { name: "创建并配置" }));
    expect(submit.mock.calls).toHaveLength(2);
    expect(submit.mock.calls[0][0].idempotencyKey).toBe(submit.mock.calls[1][0].idempotencyKey);
    await user.clear(screen.getByLabelText("应用名称"));
    await user.type(screen.getByLabelText("应用名称"), "second-app");
    await user.click(screen.getByRole("button", { name: "创建并配置" }));
    expect(submit.mock.calls[2][0].idempotencyKey).not.toBe(submit.mock.calls[0][0].idempotencyKey);
  });
  it("可删除无执行历史的归档应用，活动构建结束前继续保留", async () => {
    let deleted = false;
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, input) => {
      const archived = method.name === "ListApplications" && "archivedOnly" in input && input.archivedOnly;
      if (method.name === "DeleteApplication") {
        expect(input).toMatchObject({ workspaceId: "w1", applicationId: "unused", expectedRevision: 2n });
        deleted = true;
      }
      const values = method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read", "workspace:write"] } }
        : method.name === "ListWorkspaces" ? { workspaces: [] }
        : method.name === "DeleteApplication" ? { state: "DELETED" }
        : archived ? { applications: [{ id: "built", name: "built-app" }, ...(!deleted ? [{ id: "unused", name: "unused-app", revision: 2n, deletionReady: true }] : [])] }
        : { applications: [] };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    mount("/w/w1/apps");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "已归档应用" }));
    expect(await screen.findByText("等待在途构建结束")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "删除应用" }));
    expect(deleted).toBe(false);
    await user.click(screen.getByRole("button", { name: "确认" }));
    expect(await screen.findByText("已删除「unused-app」，可重新使用该名称")).toBeTruthy();
    await screen.findByText("built-app");
    expect(screen.queryByRole("button", { name: "删除应用" })).toBeNull();
  });
  it("需要输入准确的应用名才会提交持久卷删除，并显示清理已受理", async () => {
    let deleting = false;
    const unary = vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, input) => {
      const archived = method.name === "ListApplications" && "archivedOnly" in input && input.archivedOnly;
      if (method.name === "DeleteApplicationVolumes") {
        expect(input).toMatchObject({ workspaceId: "w1", applicationId: "app-id", expectedRevision: 2n, confirmation: "with-volume" });
        deleting = true;
      }
      const values = method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read", "workspace:write"] } }
        : method.name === "ListWorkspaces" ? { workspaces: [] }
        : method.name === "DeleteApplicationVolumes" ? { state: "PENDING" }
        : archived ? { applications: [{ id: "app-id", name: "with-volume", revision: 2n, deletionState: deleting ? "PENDING" : "WAITING_VOLUMES", deletingVolumes: deleting }] }
        : { applications: [] };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    mount("/w/w1/apps");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "已归档应用" }));
    await user.click(await screen.findByRole("button", { name: "删除持久卷" }));
    const confirmation = screen.getByLabelText(/输入应用名称以确认删除持久卷/);
    const submit = screen.getByRole("button", { name: "确认" });
    await user.type(confirmation, "wrong-name");
    expect((submit as HTMLButtonElement).disabled).toBe(true);
    expect(unary.mock.calls.some(([method]) => method.name === "DeleteApplicationVolumes")).toBe(false);
    await user.clear(confirmation);
    await user.type(confirmation, "with-volume");
    await user.click(submit);
    expect(await screen.findByText("已受理「with-volume」的清理请求")).toBeTruthy();
    expect(await screen.findByText("等待清理持久卷")).toBeTruthy();
  });
  it("未配置默认部署环境时接入检查引导前往部署环境配置", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values: Record<string, Record<string, unknown>> = {
        ListEnvironments: { environments: [] },
        ListWorkspaces: { workspaces: [] },
      };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values[method.name] ?? {}) };
    });
    mount("/platform/system", true);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "接入检查" }));
    expect(await screen.findByText("在部署环境中选择构建和运行集群。请先登记并启动 worker。")).toBeTruthy();
    expect(await screen.findByText("请添加输出仓库并在默认部署环境中选用。")).toBeTruthy();
    expect((await screen.findByRole("link", { name: "配置部署环境" })).getAttribute("href")).toBe("/platform/environments");
    expect((await screen.findByRole("link", { name: "配置应用根域名" })).getAttribute("href")).toBe("/platform/environments");
    expect((await screen.findByRole("link", { name: "前往创建工作空间" })).getAttribute("href")).toBe("/platform/workspaces");
  });
  it("全局接入检查读取默认环境选定的集群和仓库，并区分入口配置与验证", async () => {
    const calls = vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values: Record<string, Record<string, unknown>> = {
        ListEnvironments: {
          environments: [
            {
              id: "env-dev",
              slug: "dev",
              name: "开发环境",
              isDefault: false,
              buildClusterId: "other-b",
              defaultClusterId: "other-r",
              registryId: "other-reg",
              baseDomain: "dev.example.test",
            },
            {
              id: "env-prod",
              slug: "prod",
              name: "生产环境",
              isDefault: true,
              buildClusterId: "b1",
              defaultClusterId: "r1",
              registryId: "reg1",
              baseDomain: "apps.example.test",
            },
          ],
        },
        GetCluster: { cluster: { status: "ACTIVE", os: "linux", arch: "arm64", clusterUid: "k8s-node", lastSeen: new Date().toISOString(), buildReady: true, runtimeReady: true, ingressReady: true, metricsReady: true } },
        GetRegistry: { registry: { id: "reg1", name: "输出", status: "ACTIVE" } },
        ListWorkspaces: { workspaces: [{ id: "w1", name: "验收空间", slug: "demo" }] },
        ListApplications: { applications: [{ id: "app1", name: "gateway" }] },
        GetRuntimeStatus: { status: { observedState: "NOT_DEPLOYED" } },
      };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values[method.name] ?? {}) };
    });
    mount("/platform/system", true);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "接入检查" }));
    expect(await screen.findByText("默认环境中的构建和运行集群均已有在线资格。")).toBeTruthy();
    expect(await screen.findByText("输出仓库尚未验证，请先验证连接。")).toBeTruthy();
    expect(await screen.findByText("apps.example.test 已配置，等待 HTTP 应用的实际入口探测。")).toBeTruthy();
    expect(await screen.findByText("「验收空间」已创建，可继续抽查其应用与运行状态。")).toBeTruthy();
    expect((await screen.findByRole("link", { name: "前往运行观测" })).getAttribute("href")).toBe("/w/demo/apps/gateway/deployments");
    expect(calls.mock.calls.filter(([method]) => method.name === "GetCluster").map((entry) => entry[4])).toEqual(expect.arrayContaining([
      expect.objectContaining({ clusterId: "b1" }), expect.objectContaining({ clusterId: "r1" }),
    ]));
  });

  it("仓库验证使用当前修订，按服务端结果展示失败与重试", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => ({
      stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(),
      message: create(method.output, { registries: [{ id: "reg-a", name: "测试仓库", status: "ACTIVE", revision: 4n }] }),
    }));
    const verify = vi.spyOn(platform.inventory, "verifyRegistry")
      .mockResolvedValueOnce(create(VerifyRegistryResponseSchema, { message: "认证失败" }))
      .mockResolvedValueOnce(create(VerifyRegistryResponseSchema, { ok: true }));
    mount("/platform/registries", true);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "验证连接" }));
    const submit = screen.getByRole("button", { name: "开始验证" });
    await user.click(submit);
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "认证失败");
    expect(verify).toHaveBeenCalledWith({ registryId: "reg-a", expectedRevision: 4n, readReference: "" });
    await user.click(submit);
    expect(await screen.findByText("仓库连接和认证已通过。")).toBeTruthy();
  });
  it("仅向空间审计传入当前路由对应的空间 ID", async () => {
    const request = vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "GetWorkspace"
        ? { workspace: { id: "space-id", slug: "space-name", name: "测试空间", capabilities: ["workspace:write"] } }
        : method.name === "ListAuditEvents"
          ? { events: [{ id: "evt-a", action: "application.archive", objectId: "app-a" }] }
          : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    mount("/w/space-name/manage/audit");
    expect(await screen.findByText("application.archive")).toBeTruthy();
    const call = request.mock.calls.find(([method]) => method.name === "ListAuditEvents");
    expect(call?.[4]).toMatchObject({ workspaceId: "space-id", limit: 24 });
  });
  it("仓库不替换凭据时完全省略optional凭据字段", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => ({ stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, { registries: [{ id: "registry-one", name: "output", url: "https://registry.example.com", status: "ACTIVE", revision: 2n, credentialConfigured: true }] }) }));
    const save = vi.spyOn(platform.inventory, "updateRegistry").mockResolvedValue(create(UpdateRegistryResponseSchema, {}));
    mount("/platform/registries", true); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "编辑" }));
    expect(screen.queryByLabelText("仓库密码 / 访问令牌")).toBeNull();
    await user.click(screen.getByRole("button", { name: "保存仓库设置" }));
    expect(save).toHaveBeenCalledOnce();
    expect(save.mock.calls[0][0]).not.toHaveProperty("username");
    expect(save.mock.calls[0][0]).not.toHaveProperty("password");
    expect(save.mock.calls[0][0]).toHaveProperty("expectedRevision", 2n);
  });
  it("运行配置保留敏感旧值且不发送掩码", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } } : method.name === "ListWorkspaces" ? { workspaces: [] } : method.name === "GetApplication" ? { application: { id: "a1", workspaceId: "w1", name: "app", capabilities: ["config:read", "config:write"] } } : { config: { workspaceId: "w1", applicationId: "a1", revision: 2n, type: "HTTP", port: 8080, variables: [{ name: "API_KEY", sensitive: true, configured: true }], files: [{ path: "/app/secret", sensitive: true, configured: true }] } };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, defaultDeploymentFixture(method.name) ?? values) };
    });
    const save = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(create(SaveRuntimeConfigResponseSchema, { config: { revision: 3n } }));
    mount("/w/w1/apps/a1/deployments/runtime-config");
    const user = userEvent.setup();
    const variable = await screen.findByLabelText("第 1 项值") as HTMLInputElement;
    expect(variable.disabled).toBe(true);
    expect(variable.value).toBe("");
    await user.click(screen.getByRole("button", { name: "保存并确认配置" }));
    expect(save).toHaveBeenCalledWith(expect.objectContaining({ expectedRevision: 2n, variables: [{ name: "API_KEY", value: "", sensitive: true, keepExisting: true }], files: [{ path: "/app/secret", content: "", sensitive: true, keepExisting: true }] }));
  });
  it("导入变量只预览键名，保留既有敏感值并将新变量加入未保存草稿", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "GetWorkspace"
        ? { workspace: { id: "w1", slug: "w1", name: "空间" } }
        : method.name === "GetApplication"
          ? { application: { id: "a1", workspaceId: "w1", name: "app1", capabilities: ["config:read", "config:write"] } }
          : method.name === "GetRuntimeConfig"
            ? { config: { revision: 1n, type: "HTTP", port: 8080, variables: [{ name: "TOKEN", sensitive: true, configured: true }] } }
            : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, defaultDeploymentFixture(method.name) ?? values) };
    });
    const save = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(create(SaveRuntimeConfigResponseSchema, { config: { revision: 2n } }));
    mount("/w/w1/apps/app1/deployments/runtime-config");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "导入 .env" }));
    await user.type(screen.getByLabelText(".env 内容"), "TOKEN=should-not-replace{Enter}NEW_TOKEN=new-secret");
    await user.click(screen.getByRole("button", { name: "预览导入" }));
    expect(screen.getByText("保留敏感值")).toBeTruthy();
    expect(screen.getByText("新增 · 敏感")).toBeTruthy();
    expect(screen.queryByText("new-secret")).toBeNull();
    await user.click(screen.getByRole("button", { name: "应用到表单" }));
    expect(save).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "保存并确认配置" }));
    expect(save).toHaveBeenCalledWith(expect.objectContaining({ variables: [
      { name: "TOKEN", value: "", sensitive: true, keepExisting: true },
      { name: "NEW_TOKEN", value: "new-secret", sensitive: true, keepExisting: false },
    ] }));
  });
  it("首次进入运行配置提供语言模板与必填标注", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } } : method.name === "ListWorkspaces" ? { workspaces: [] } : method.name === "GetApplication" ? { application: { id: "a1", workspaceId: "w1", name: "app", capabilities: ["config:read", "config:write"] } } : method.name === "ResolveExecution" ? { summary: { policyRevision: 1n, ready: true, platform: "linux/amd64" } } : { config: { workspaceId: "w1", applicationId: "a1", revision: 0n, type: "HTTP", port: 8080 } };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, defaultDeploymentFixture(method.name) ?? values) };
    });
    mount("/w/w1/apps/a1/deployments/runtime-config");
    const user = userEvent.setup();
    // 首次进入（尚未保存配置）展示按语言/形态分组的常驻预设卡片
    expect(await screen.findByText("快速套用预设")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: /Node.js 服务/ }));
    expect(await screen.findByText(/已套用「Node.js 服务」预设值/)).toBeTruthy();
    // 必填字段有视觉标记与 aria-required；提示说明默认值
    const port = await screen.findByLabelText("容器监听端口") as HTMLInputElement;
    expect(port.getAttribute("aria-required")).toBe("true");
    expect(port.value).toBe("3000");
  });
  it("运行配置允许清空健康探针路径并提交空的 probe 对象", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "GetWorkspace"
        ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }
        : method.name === "ListWorkspaces"
          ? { workspaces: [] }
          : method.name === "GetApplication"
            ? { application: { id: "a1", workspaceId: "w1", name: "app", capabilities: ["config:read", "config:write"] } }
            : { config: { workspaceId: "w1", applicationId: "a1", revision: 1n, type: "HTTP", port: 8080, probe: { path: "/health", periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3 } } };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, defaultDeploymentFixture(method.name) ?? values) };
    });
    const save = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(create(SaveRuntimeConfigResponseSchema, { config: { revision: 2n } }));
    mount("/w/w1/apps/a1/deployments/runtime-config");
    const user = userEvent.setup();
    const probeInput = await screen.findByLabelText("健康探针路径（选填）");
    await user.clear(probeInput);
    await user.click(screen.getByRole("button", { name: "保存并确认配置" }));
    expect(save).toHaveBeenCalledWith(expect.objectContaining({ expectedRevision: 1n, probe: {} }));
  });
  it("创建PAT显示一次性明文，关闭后不保留在查询缓存", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "ListAccessTokens" ? { tokens: [] } : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const createToken = vi.spyOn(platform.identity, "createAccessToken")
      .mockResolvedValueOnce({ $typeName: "platform.v1.CreateAccessTokenResponse", plaintext: "ym_pat_just-once", token: { $typeName: "platform.v1.AccessToken", id: "1", name: "local-cli", scopes: ["workspace:read", "app:read"], createdAt: "", expiresAt: "", revokedAt: "", lastUsedAt: "" } })
      .mockResolvedValueOnce({ $typeName: "platform.v1.CreateAccessTokenResponse", plaintext: "ym_pat_ci-once", token: { $typeName: "platform.v1.AccessToken", id: "2", name: "deploy-ci", scopes: ["workspace:read", "app:read", "app:deploy"], createdAt: "", expiresAt: "", revokedAt: "", lastUsedAt: "" } });
    vi.spyOn(platform, "listConnections").mockResolvedValue({ connections: [] });
    const client = mount("/account/tokens");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "创建令牌" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("令牌名称"), "local-cli");
    await user.click(within(dialog).getByRole("button", { name: /^创建令牌$/ }));
    expect(await screen.findByText("ym_pat_just-once")).toBeTruthy();
    expect(screen.getByRole("button", { name: "复制环境变量" })).toBeTruthy();
    expect(screen.getByText(/当前为只读令牌，只能查询应用、日志和指标/)).toBeTruthy();
    expect(createToken).toHaveBeenCalledWith(expect.objectContaining({ name: "local-cli", scopes: ["workspace:read", "app:read"] }));
    expect(JSON.stringify(client.getQueryCache().getAll().map((query) => query.state.data), (_, value) => typeof value === "bigint" ? value.toString() : value)).not.toContain("ym_pat_just-once");
    await user.click(screen.getByRole("button", { name: "已保存，关闭" }));
    expect(screen.queryByText("ym_pat_just-once")).toBeNull();

    await user.click(screen.getByRole("button", { name: "创建令牌" }));
    const rwDialog = await screen.findByRole("dialog");
    await user.type(within(rwDialog).getByLabelText("令牌名称"), "deploy-ci");
    await user.click(within(rwDialog).getByRole("button", { name: "CI/CD 构建部署" }));
    await user.click(within(rwDialog).getByRole("button", { name: /^创建令牌$/ }));
    expect(createToken).toHaveBeenLastCalledWith(expect.objectContaining({ name: "deploy-ci", scopes: ["workspace:read", "app:read", "app:deploy"] }));
    expect(await screen.findByText(/已按所选权限范围生效，且受当前账户实时角色限制/)).toBeTruthy();
  });
  it("全局管理用户列表支持编辑并将普通用户设为全局管理员，且保护最后一位正常管理员", async () => {
    vi.spyOn(platform, "externalLoginEnabled").mockResolvedValue(false);
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "ListUsers"
        ? {
            users: [
              { id: "user-current", username: "current", status: "ACTIVE", instanceAdmin: true, authVersion: 1n },
              { id: "user-member", username: "alice", status: "ACTIVE", instanceAdmin: false, authVersion: 1n },
            ],
          }
        : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const setAdmin = vi.spyOn(platform.identity, "setUserInstanceAdmin").mockResolvedValue({ $typeName: "platform.v1.SetUserInstanceAdminResponse" });
    mount("/platform/users", true);
    const user = userEvent.setup();

    // Guard the last active instance admin from being demoted or disabled in both the table row and edit dialog.
    const table = await screen.findByRole("table", { name: "实例用户" });
    const adminRow = within(table).getByRole("row", { name: /user-current/ });
    expect((within(adminRow).getByRole("button", { name: "停用" }) as HTMLButtonElement).disabled).toBe(true);
    await user.click(within(adminRow).getByRole("button", { name: "编辑" }));
    const adminDialog = await screen.findByRole("dialog");
    expect((within(adminDialog).getByRole("switch", { name: "全局管理员" }) as HTMLButtonElement).disabled).toBe(true);
    expect((within(adminDialog).getByRole("switch", { name: "启用账户" }) as HTMLButtonElement).disabled).toBe(true);
    expect(within(adminDialog).getByText(/最后一位正常状态的全局管理员/)).toBeTruthy();
    await user.click(within(adminDialog).getByRole("button", { name: "取消" }));

    // 编辑普通用户：开启全局管理员并保存。
    const memberRow = within(table).getByRole("row", { name: /alice/ });
    await user.click(within(memberRow).getByRole("button", { name: "编辑" }));
    const memberDialog = await screen.findByRole("dialog");
    const adminSwitch = within(memberDialog).getByRole("switch", { name: "全局管理员" });
    await user.click(adminSwitch);
    await user.click(within(memberDialog).getByRole("button", { name: "保存更改" }));
    expect(setAdmin).toHaveBeenCalledWith({ userId: "user-member", instanceAdmin: true });
  });
  it("全局管理用户与工作空间列表支持按关键词筛选和清空", async () => {
    vi.spyOn(platform, "externalLoginEnabled").mockResolvedValue(false);
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => ({
      stream: false,
      service: method.parent,
      method,
      header: new Headers(),
      trailer: new Headers(),
      message: create(
        method.output,
        method.name === "ListUsers"
          ? {
              users: [
                { id: "u1", username: "admin", status: "ACTIVE", instanceAdmin: true, authVersion: 1n },
                { id: "u2", username: "alice", status: "DISABLED", instanceAdmin: false, authVersion: 1n },
              ],
            }
          : method.name === "ListWorkspaces"
            ? {
                workspaces: [
                  { id: "w1", slug: "core-apps", name: "核心业务", description: "在线服务", role: "instance_admin", activeApplicationCount: 3 },
                ],
              }
            : {},
      ),
    }));
    const user = userEvent.setup();
    mount("/platform/users", true);
    expect(await screen.findByText("alice")).toBeTruthy();
    await user.type(screen.getByLabelText("筛选用户"), "no-such-user");
    expect(await screen.findByText("没有匹配的用户")).toBeTruthy();
    await user.click(screen.getAllByRole("button", { name: "清空筛选" })[0]);
    expect(await screen.findByText("alice")).toBeTruthy();

    cleanup();
    mount("/platform/workspaces", true);
    expect(await screen.findByText("核心业务")).toBeTruthy();
    expect(screen.getByText("3")).toBeTruthy();
    await user.type(screen.getByLabelText("筛选工作空间"), "zzz");
    expect(await screen.findByText("没有匹配的工作空间")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "清空筛选" }));
    expect(await screen.findByText("核心业务")).toBeTruthy();
  });
  it("应用成员与权限支持行内编辑显式成员角色并提交新角色", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values =
        method.name === "GetWorkspace"
          ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read", "member:write"] } }
          : method.name === "ListWorkspaces"
            ? { workspaces: [] }
            : method.name === "ListApplications"
              ? { applications: [{ id: "a1", workspaceId: "w1", name: "app1", capabilities: ["member:write"] }] }
              : method.name === "GetApplication"
                ? { application: { id: "a1", workspaceId: "w1", name: "app1", capabilities: ["member:write"] } }
                : method.name === "ListApplicationMembers"
                  ? { members: [{ userId: "u2", username: "bob", userStatus: "ACTIVE", role: "viewer", inherited: false }] }
                  : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const setMember = vi.spyOn(platform.applications, "setApplicationMember").mockResolvedValue({ $typeName: "platform.v1.SetApplicationMemberResponse" });
    mount("/w/w1/apps/app1/settings/access");
    const user = userEvent.setup();
    const table = await screen.findByRole("table", { name: "应用成员权限" });
    const row = within(table).getByRole("row", { name: /bob/ });
    await user.click(within(row).getByRole("button", { name: "编辑角色" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByLabelText("应用角色").textContent).toContain("查看者");
    await user.click(within(dialog).getByRole("button", { name: "保存角色更改" }));
    expect(setMember).toHaveBeenCalledWith({
      workspaceId: "w1",
      applicationId: "a1",
      userId: "u2",
      role: "viewer",
    });
  });
  it("全局管理员创建用户并仅展示一次激活链接与到期时间", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "ListUsers"
        ? { users: [{ id: "user-current", username: "current", status: "ACTIVE", instanceAdmin: true, authVersion: 1n }] }
        : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const createUser = vi.spyOn(platform.identity, "createUser").mockResolvedValue(
      create(CreateUserResponseSchema, { activationToken: "act-token-123", expiresAt: "2026-12-01T00:00:00Z" }),
    );
    mount("/platform/users", true);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "创建用户" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("用户名"), "new-member");
    await user.click(within(dialog).getByRole("button", { name: "创建用户" }));
    expect(createUser).toHaveBeenCalledWith({ username: "new-member", instanceAdmin: false });
    const link = await within(dialog).findByText(/reset-password#token=act-token-123/);
    expect(link.textContent).toContain("/reset-password#token=act-token-123");
    expect(within(dialog).getByText(/链接有效期至/).textContent).toContain("2026年12月1日");
    // 关闭后一次性链接不可再现。
    await user.click(within(dialog).getByRole("button", { name: "完成并关闭" }));
    await waitFor(() => expect(screen.queryByText(/act-token-123/)).toBeNull());
  });
  it("工作空间成员页直接按用户名添加成员并刷新列表", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "GetWorkspace"
        ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read", "workspace:write"] } }
        : method.name === "ListWorkspaces" ? { workspaces: [] }
        : method.name === "ListWorkspaceMembers" ? { members: [] }
        : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const addMember = vi.spyOn(platform.workspaces, "addWorkspaceMember").mockResolvedValue({ $typeName: "platform.v1.AddWorkspaceMemberResponse" });
    mount("/w/w1/manage/members");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "添加成员" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("用户名"), "alice");
    await user.click(within(dialog).getByRole("button", { name: "添加成员" }));
    expect(addMember).toHaveBeenCalledWith({ workspaceId: "w1", username: "alice", role: "member" });
  });
  it("登录页按已启用身份源渲染独立登录按钮并携带 provider 发起外部登录", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values = method.name === "ListPublicOIDCProviders"
        ? { providers: [{ name: "corp", displayName: "企业 SSO" }, { name: "partner-idp", displayName: "" }] }
        : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const startExternal = vi.spyOn(platform, "startExternalLogin").mockImplementation(async () => {});
    mount("/login");
    const corpButton = await screen.findByRole("button", { name: "使用 企业 SSO 登录" });
    expect(screen.getByRole("button", { name: "使用 partner-idp 登录" })).toBeTruthy();
    const user = userEvent.setup();
    await user.click(corpButton);
    expect(startExternal).toHaveBeenCalledWith(expect.objectContaining({ provider: "corp" }));
  });
  it("运行时设置校验授权上限并按修订号保存实例策略", async () => {
    const reads: string[] = [];
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      if (method.name === "GetRuntimeSetting") reads.push("read");
      const values = method.name === "GetRuntimeSetting"
        ? { setting: { auditRetentionDays: 30, oauthEnabled: true, oauthOfflineMaxDays: 30, revision: 4n, updatedAt: "2026-11-01T08:00:00Z" } }
        : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });
    const updateRuntimeSetting = vi.spyOn(platform.inventory, "updateRuntimeSetting").mockResolvedValue(
      create(UpdateRuntimeSettingResponseSchema, {
        setting: { auditRetentionDays: 60, oauthEnabled: false, oauthOfflineMaxDays: 7, revision: 5n, updatedAt: "2026-11-01T09:00:00Z" },
      }),
    );
    const invalidateSpy = vi.spyOn(QueryClient.prototype, "invalidateQueries");
    mount("/platform/settings", true);
    const retentionEditor = await screen.findByRole("region", { name: "实例策略" });
    expect(reads).toEqual(["read"]);
    expect(within(retentionEditor).getByText("修订 v4")).toBeTruthy();
    const cap = within(retentionEditor).getByRole("textbox", { name: "离线授权天数上限" });
    await userEvent.clear(cap);
    await userEvent.type(cap, "31");
    expect(cap.getAttribute("aria-invalid")).toBe("true");
    expect(within(retentionEditor).getByRole("button", { name: "保存设置" }).hasAttribute("disabled")).toBe(true);
    await userEvent.clear(cap);
    await userEvent.type(cap, "7");
    await userEvent.click(within(retentionEditor).getByRole("switch", { name: "允许 OAuth 授权与 OIDC 登录" }));
    const input = within(retentionEditor).getByRole("textbox", { name: "审计事件保留天数" });
    await userEvent.clear(input);
    await userEvent.type(input, "60");
    await userEvent.click(within(retentionEditor).getByRole("button", { name: "保存设置" }));
    await waitFor(() => expect(updateRuntimeSetting).toHaveBeenCalledTimes(1));
    expect(updateRuntimeSetting.mock.calls[0][0]).toEqual({
      auditRetentionDays: 60,
      oauthEnabled: false,
      oauthOfflineMaxDays: 7,
      expectedRevision: 4n,
    });
    await waitFor(() =>
      expect(invalidateSpy).toHaveBeenCalledWith(expect.objectContaining({ queryKey: ["external-login-enabled"] })),
    );
  });
});

describe("运行配置副本数", () => {
  // 运行配置页共用传输层桩：未覆盖的方法回空初始化值，避免每个用例重复罗列。
  function mockRuntimeConfigTransport(config: Record<string, unknown> = {}) {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      const values =
        method.name === "GetWorkspace"
          ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }
          : method.name === "ListWorkspaces"
            ? { workspaces: [] }
            : method.name === "GetApplication"
              ? { application: { id: "a1", workspaceId: "w1", name: "app", capabilities: ["config:read", "config:write"] } }
              : method.name === "ResolveExecution"
                ? { summary: { policyRevision: 1n, ready: true, platform: "linux/amd64" } }
                : { config: { workspaceId: "w1", applicationId: "a1", revision: 1n, type: "HTTP", port: 8080, ...config } };
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, defaultDeploymentFixture(method.name) ?? values) };
    });
  }

  it("保存运行配置时把副本数 3 提交到 saveRuntimeConfig", async () => {
    mockRuntimeConfigTransport();
    const save = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(create(SaveRuntimeConfigResponseSchema, { config: { revision: 2n } }));
    mount("/w/w1/apps/a1/deployments/runtime-config");
    const user = userEvent.setup();
    const replicas = await screen.findByLabelText("副本数（1～16）") as HTMLInputElement;
    expect(replicas.value).toBe("1");
    await user.clear(replicas);
    await user.type(replicas, "3");
    await user.click(screen.getByRole("button", { name: "保存并确认配置" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(expect.objectContaining({ replicas: 3 })));
  });

  it("副本数超出 1～16 时客户端拦截并不发起保存", async () => {
    mockRuntimeConfigTransport();
    const save = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(create(SaveRuntimeConfigResponseSchema, { config: { revision: 2n } }));
    mount("/w/w1/apps/a1/deployments/runtime-config");
    const user = userEvent.setup();
    const replicas = await screen.findByLabelText("副本数（1～16）") as HTMLInputElement;
    await user.clear(replicas);
    await user.type(replicas, "20");
    await user.click(screen.getByRole("button", { name: "保存并确认配置" }));
    expect(await screen.findByText("副本数必须为 1～16 的整数")).toBeTruthy();
    expect(save).not.toHaveBeenCalled();
  });

  it("挂载持久卷时副本数锁定为 1、展示 RWO 提示并提交 1", async () => {
    mockRuntimeConfigTransport({ volumes: [{ name: "data", mountPath: "/var/lib/data", sizeGib: 5n }] });
    const save = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(create(SaveRuntimeConfigResponseSchema, { config: { revision: 2n } }));
    mount("/w/w1/apps/a1/deployments/runtime-config");
    const user = userEvent.setup();
    const replicas = await screen.findByLabelText("副本数（1～16）") as HTMLInputElement;
    expect(replicas.disabled).toBe(true);
    expect(replicas.value).toBe("1");
    expect(screen.getByText("挂载持久卷的应用暂仅支持 1 副本，避免 RWO 卷多节点挂载冲突")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "保存并确认配置" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(expect.objectContaining({ replicas: 1 })));
  });

  it("新增持久卷后副本数输入立即锁定为 1", async () => {
    mockRuntimeConfigTransport();
    mount("/w/w1/apps/a1/deployments/runtime-config");
    const user = userEvent.setup();
    const replicas = await screen.findByLabelText("副本数（1～16）") as HTMLInputElement;
    expect(replicas.disabled).toBe(false);
    await user.click(screen.getByRole("button", { name: "添加卷" }));
    const locked = screen.getByLabelText("副本数（1～16）") as HTMLInputElement;
    expect(locked.disabled).toBe(true);
    expect(locked.value).toBe("1");
    expect(screen.getByText("挂载持久卷的应用暂仅支持 1 副本，避免 RWO 卷多节点挂载冲突")).toBeTruthy();
  });

  it("OIDC 添加身份源弹窗把启用与自动建户开关放在提交按钮之前", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => ({
      stream: false,
      service: method.parent,
      method,
      header: new Headers(),
      trailer: new Headers(),
      message: create(method.output, method.name === "ListOIDCProviders" ? { providers: [] } : {}),
    }));
    mount("/platform/oidc", true);
    const user = userEvent.setup();
    await screen.findByText("尚未配置 OIDC 身份源");
    await user.click(screen.getByRole("button", { name: "添加身份源" }));
    const dialog = await screen.findByRole("dialog");
    const submit = within(dialog).getByRole("button", { name: "添加身份源" });
    const enabledSwitch = within(dialog).getByRole("switch", { name: "启用该身份源" });
    const autoProvisionSwitch = within(dialog).getByRole("switch", { name: "首次登录自动建户" });
    expect(submit.closest("form")).toBeTruthy();
    expect(enabledSwitch.closest("form")).toBe(submit.closest("form"));
    expect(autoProvisionSwitch.closest("form")).toBe(submit.closest("form"));
    expect(Boolean(enabledSwitch.compareDocumentPosition(submit) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
    expect(Boolean(autoProvisionSwitch.compareDocumentPosition(submit) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
  });
});
