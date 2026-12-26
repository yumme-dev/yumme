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
import { buildTerminalUrl } from "../components/runtime-terminal";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import {
  CreateApplicationDeploymentResponseSchema,
  DeleteApplicationDeploymentResponseSchema,
  UpdateApplicationDeploymentResponseSchema,
} from "../gen/platform/v1/resources_pb";
import { PromoteDeploymentResponseSchema } from "../gen/platform/v1/deployment_pb";
import { SaveRuntimeConfigResponseSchema } from "../gen/platform/v1/runtime_config_pb";

// Radix Select opens a focus-trapped portal that deadlocks jsdom 29's focus
// event adjustment when nested inside a Radix Dialog. Use a plain non-portal
// stand-in so switcher and dialog form state are exercised deterministically.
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

const fullCapabilities = [
  "application:read",
  "application:write",
  "config:read",
  "config:write",
  "deployment:read",
  "deployment:write",
  "runtime:read",
  "runtime:write",
  "logs:read",
  "build:read",
];

const prodEnv = {
  environmentId: "env-prod",
  environmentSlug: "prod",
  environmentName: "生产环境",
  clusterId: "node-prod",
  clusterName: "prod-k3s",
  addressSuffix: "abc123",
  defaultDomain: "api-default-abc123.apps.example.com",
  internalHost: "api-default.prod-w1.svc.cluster.local",
  isDefault: true,
  status: "ACTIVE",
  observedState: "RUNNING",
  servingReleaseId: "rel-1",
  desiredReplicas: 1,
  readyReplicas: 1,
  latestConfigRevision: 3n,
  latestConfigConfirmed: true,
  activeOperationState: "",
};

const defaultDeployment = {
  id: "dep-default",
  workspaceId: "w1",
  applicationId: "a1",
  environmentId: "env-prod",
  environmentSlug: "prod",
  clusterId: "node-prod",
  clusterName: "prod-k3s",
  slug: "default",
  name: "默认部署",
  description: "",
  addressSuffix: "abc123",
  defaultDomain: "api-default-abc123.apps.example.com",
  internalHost: "api-default.prod-w1.svc.cluster.local",
  status: "ACTIVE",
  observedState: "RUNNING",
  servingReleaseId: "rel-1",
  desiredReplicas: 1,
  readyReplicas: 1,
  latestConfigRevision: 3n,
  latestConfigConfirmed: true,
  activeOperationState: "",
  revision: 2n,
};

const workerDeployment = {
  ...defaultDeployment,
  id: "dep-worker",
  clusterId: "node-worker",
  clusterName: "worker-k3s",
  slug: "worker",
  name: "后台队列 Worker",
  description: "后台队列消费进程",
  addressSuffix: "xyz789",
  defaultDomain: "api-worker-xyz789.apps.example.com",
  internalHost: "api-worker.prod-w1.svc.cluster.local",
  observedState: "STOPPED",
  servingReleaseId: "",
  desiredReplicas: 0,
  readyReplicas: 0,
  revision: 5n,
};

const canaryDeployment = {
  ...defaultDeployment,
  id: "dep-canary",
  slug: "canary",
  name: "灰度 Canary",
  description: "灰度验证实例",
  addressSuffix: "can555",
  defaultDomain: "api-canary-can555.apps.example.com",
  internalHost: "api-canary.prod-w1.svc.cluster.local",
  revision: 4n,
};

function mount(path: string) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(
    sessionOptions.queryKey,
    create(GetSessionResponseSchema, {
      csrfToken: "csrf",
      user: { id: "u1", username: "admin", status: "ACTIVE", instanceAdmin: true, authVersion: 1n },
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
  return { client, router: instance };
}

function mockTransport(overrides?: (methodName: string, message: Record<string, unknown>) => Record<string, unknown> | undefined) {
  const calls: Record<string, Record<string, unknown>[]> = {};
  const spy = vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, message) => {
    const req = (message ?? {}) as unknown as Record<string, unknown>;
    (calls[method.name] ??= []).push(req);
    const values =
      overrides?.(method.name, req) ??
      (method.name === "GetWorkspace"
        ? { workspace: { id: "w1", slug: "w1", name: "核心空间", capabilities: ["workspace:read"] } }
        : method.name === "ListWorkspaces"
          ? { workspaces: [] }
          : method.name === "GetApplication"
            ? {
                application: {
                  id: "a1",
                  workspaceId: "w1",
                  name: "api",
                  deployMode: "TEMPLATE",
                  capabilities: fullCapabilities,
                },
              }
            : method.name === "ListApplicationEnvironments"
              ? { environments: [prodEnv] }
              : method.name === "ListApplicationDeployments"
                ? { deployments: [defaultDeployment, workerDeployment] }
                : method.name === "GetRuntimeStatus"
                  ? {
                      status: {
                        workspaceId: "w1",
                        applicationId: "a1",
                        environmentId: req.environmentId ?? "env-prod",
                        generation: 2n,
                        desiredState: "RUN",
                        observedState: "RUNNING",
                        servingReleaseId: "rel-1",
                        servingConfigRevision: 3n,
                        observedGeneration: 2n,
                        desiredReplicas: 1,
                        readyReplicas: 1,
                      },
                    }
                  : method.name === "GetRuntimeConfig"
                    ? {
                        config: {
                          workspaceId: "w1",
                          applicationId: "a1",
                          environmentId: req.environmentId ?? "env-prod",
                          revision: 3n,
                          confirmed: true,
                          type: "HTTP",
                          port: 8080,
                          replicas: 1,
                          resources: {
                            cpuRequestMilli: 100n,
                            cpuLimitMilli: 500n,
                            memoryRequestMib: 128n,
                            memoryLimitMib: 512n,
                          },
                        },
                      }
                    : method.name === "ResolveExecution"
                      ? {
                          summary: {
                            policyRevision: 4n,
                            ready: true,
                            platform: "linux/amd64",
                            defaultDomain: "api-default-abc123.apps.example.com",
                          },
                        }
                      : method.name === "GetRuntimeLogs"
                        ? { content: new Uint8Array(), truncated: false, podName: "", podUid: "", container: "", releaseId: "", pods: [] }
                        : method.name === "GetRuntimeMetrics"
                          ? { samples: [] }
                          : {});
    return {
      stream: false,
      service: method.parent,
      method,
      header: new Headers(),
      trailer: new Headers(),
      message: create(method.output, values),
    };
  });
  return { spy, calls };
}

async function selectOption(combobox: HTMLElement, optionName: string | RegExp) {
  const user = userEvent.setup();
  const wrapper = combobox.closest('[data-slot="select-mock"]') as HTMLElement | null;
  if (!wrapper) throw new Error("missing select-mock wrapper");
  await user.click(within(wrapper).getByRole("option", { name: optionName }));
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("单应用多部署：切换、创建、管理与作用域", () => {
  it("部署实例切换器列出 default 与 worker，展示不可变集群徽标并把 deploymentName 传入 getRuntimeStatus", async () => {
    const { calls } = mockTransport();
    const { router: instance } = mount("/w/w1/apps/api/deployments");

    // Active slot defaults to "default": cluster names appear in slot options (deduplicated from the switcher bar)
    // and every GetRuntimeStatus call is scoped with deploymentName "default".
    const switcher = await screen.findByRole("combobox", { name: "切换部署实例" });
    const switcherBar = screen.getByRole("region", { name: "部署环境与部署实例切换" });
    expect(within(switcherBar).getByRole("option", { name: /默认部署 \(default\) · prod-k3s/ })).toBeTruthy();
    expect(within(switcherBar).getByRole("option", { name: /后台队列 Worker \(worker\) · worker-k3s/ })).toBeTruthy();
    await waitFor(() => {
      expect(calls.GetRuntimeStatus?.every((req) => req.deploymentName === "default")).toBe(true);
    });

    await selectOption(switcher, /后台队列 Worker \(worker\)/);

    // Every GetRuntimeStatus call after switching is scoped with deploymentName "worker".
    await waitFor(() => {
      expect(calls.GetRuntimeStatus?.some((req) => req.deploymentName === "worker")).toBe(true);
    });
    expect((instance.state.location.search as { deployment?: string }).deployment).toBe("worker");
    expect(calls.GetRuntimeStatus?.filter((req) => req.deploymentName === "default").length).toBeGreaterThan(0);
  });

  it("运行配置页把 URL 中的 deployment 作用域传入 GetRuntimeConfig、ResolveExecution 与 saveRuntimeConfig", async () => {
    const { calls } = mockTransport();
    const saveSpy = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(
      create(SaveRuntimeConfigResponseSchema, {
        config: { workspaceId: "w1", applicationId: "a1", environmentId: "env-prod", revision: 4n, confirmed: true },
      }),
    );

    mount("/w/w1/apps/api/deployments/runtime-config?deployment=worker");

    await waitFor(() => {
      expect(calls.GetRuntimeConfig?.some((req) => req.deploymentName === "worker")).toBe(true);
      expect(calls.ResolveExecution?.some((req) => req.deploymentName === "worker")).toBe(true);
    });

    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "保存并确认配置" }));

    await waitFor(() => {
      expect(saveSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          workspaceId: "w1",
          applicationId: "a1",
          environmentId: "env-prod",
          deploymentName: "worker",
          confirmed: true,
        }),
      );
    });
  });

  it("新建部署弹窗选择目标集群与复制来源后提交 createApplicationDeployment，并切换到新实例", async () => {
    const { calls } = mockTransport((method) => {
      if (method === "ListApplicationDeployments") return { deployments: [defaultDeployment] };
      if (method === "ListEnvironments") {
        return {
          environments: [
            {
              id: "env-prod",
              slug: "prod",
              name: "生产环境",
              defaultClusterId: "node-prod",
              defaultClusterName: "prod-k3s",
              baseDomain: "apps.example.com",
              clusters: [
                { clusterId: "node-prod", clusterName: "prod-k3s", isDefault: true },
                { clusterId: "node-b", clusterName: "backup-k3s", isDefault: false },
              ],
            },
          ],
        };
      }
      return undefined;
    });
    const createSpy = vi.spyOn(platform.applications, "createApplicationDeployment").mockResolvedValue(
      create(CreateApplicationDeploymentResponseSchema, { deployment: workerDeployment }),
    );

    const { router: instance } = mount("/w/w1/apps/api");
    const user = userEvent.setup();
    // Single environment with only the default slot collapses create/enable actions into one menu.
    await user.click(await screen.findByRole("button", { name: "管理部署与环境" }));
    await user.click(await screen.findByRole("menuitem", { name: "新建部署" }));

    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("新建部署实例")).toBeTruthy();

    await user.type(within(dialog).getByLabelText("部署标识（slug）"), "worker");
    await user.type(within(dialog).getByLabelText("显示名称"), "后台队列 Worker");
    await user.type(within(dialog).getByLabelText("说明"), "后台队列消费进程");

    // Target cluster defaults to the environment default; pick the second bound cluster.
    await selectOption(within(dialog).getByRole("combobox", { name: "目标集群" }), "backup-k3s");
    // Clone source: pick the existing default deployment via the non-empty sentinel list.
    await selectOption(within(dialog).getByRole("combobox", { name: "复制运行配置" }), /默认部署 \(default\)/);

    await user.click(within(dialog).getByRole("button", { name: "创建部署" }));

    await waitFor(() => {
      expect(createSpy).toHaveBeenCalledWith({
        workspaceId: "w1",
        applicationId: "a1",
        environmentId: "env-prod",
        clusterId: "node-b",
        slug: "worker",
        name: "后台队列 Worker",
        description: "后台队列消费进程",
        cloneFromDeployment: "default",
      });
    });
    // Success switches the active deployment to the created slot via the URL param.
    await waitFor(() => {
      expect((instance.state.location.search as { deployment?: string }).deployment).toBe("worker");
    });
    expect(await screen.queryByRole("dialog")).toBeNull();
    expect(calls.ListApplicationDeployments?.length).toBeGreaterThan(0);
  });

  it("本环境部署列表禁用 default 的删除，允许编辑 worker 并以 deleteVolumes 提交删除", async () => {
    mockTransport();
    const updateSpy = vi.spyOn(platform.applications, "updateApplicationDeployment").mockResolvedValue(
      create(UpdateApplicationDeploymentResponseSchema, {
        deployment: { ...workerDeployment, name: "后台 Worker v2", revision: 6n },
      }),
    );
    const deleteSpy = vi.spyOn(platform.applications, "deleteApplicationDeployment").mockResolvedValue(
      create(DeleteApplicationDeploymentResponseSchema, { state: "QUEUED" }),
    );

    mount("/w/w1/apps/api/deployments");
    await screen.findByRole("region", { name: "部署环境与部署实例切换" });
    const section = await screen.findByRole("region", { name: "本环境部署列表" });

    // Both slots are listed with immutable cluster badges; the active default row is highlighted.
    expect(within(section).getByText("默认部署")).toBeTruthy();
    expect(within(section).getByText("后台队列 Worker")).toBeTruthy();
    expect(within(section).getAllByText("prod-k3s").length).toBeGreaterThan(0);
    expect(within(section).getByText("worker-k3s")).toBeTruthy();
    expect(within(section).getByText("当前")).toBeTruthy();

    const switchButtons = within(section).getAllByRole("button", { name: "切换" });
    expect(switchButtons[0]).toHaveProperty("disabled", true);
    expect(switchButtons[1]).toHaveProperty("disabled", false);

    // default row delete is disabled with the hint; worker row delete stays available.
    const deleteButtons = within(section).getAllByRole("button", { name: "删除" });
    expect(deleteButtons[0]).toHaveProperty("disabled", true);
    expect(deleteButtons[1]).toHaveProperty("disabled", false);

    // Edit worker: name is mutable, immutable fields are shown read-only.
    const user = userEvent.setup();
    const editButtons = within(section).getAllByRole("button", { name: "编辑" });
    await user.click(editButtons[1]);
    const editDialog = await screen.findByRole("dialog");
    expect(within(editDialog).getByText("编辑部署实例「后台队列 Worker」")).toBeTruthy();
    const nameInput = within(editDialog).getByLabelText("显示名称") as HTMLInputElement;
    expect(nameInput.value).toBe("后台队列 Worker");
    await user.clear(nameInput);
    await user.type(nameInput, "后台 Worker v2");
    await user.click(within(editDialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => {
      expect(updateSpy).toHaveBeenCalledWith({
        workspaceId: "w1",
        applicationId: "a1",
        environmentId: "env-prod",
        deploymentName: "worker",
        name: "后台 Worker v2",
        description: "后台队列消费进程",
        expectedRevision: 5n,
      });
    });

    // Delete worker with typed confirmation and the persistent-volume checkbox.
    await user.click(within(section).getAllByRole("button", { name: "删除" })[1]);
    const deleteDialog = await screen.findByRole("dialog");
    await user.type(within(deleteDialog).getByLabelText("输入部署标识 worker 以确认删除"), "worker");
    await user.click(within(deleteDialog).getByRole("checkbox"));
    await user.click(within(deleteDialog).getByRole("button", { name: "确认删除" }));
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith({
        workspaceId: "w1",
        applicationId: "a1",
        environmentId: "env-prod",
        deploymentName: "worker",
        deleteVolumes: true,
      });
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("晋级弹窗支持同环境跨部署实例晋级，携带 sourceDeploymentName 与 targetDeploymentName", async () => {
    const { calls } = mockTransport((method) => {
      if (method === "ListApplicationDeployments") {
        return { deployments: [defaultDeployment, canaryDeployment] };
      }
      if (method === "ListDeployments") {
        return {
          deployments: [
            {
              operation: {
                id: "op-1",
                action: "DEPLOY",
                state: "SUCCEEDED",
                generation: 2n,
                createdAt: "2026-12-20T08:00:00Z",
              },
              release: {
                id: "rel-1",
                runtimeConfigRevision: 3n,
                source: "DEPLOY",
                artifact: { digest: "sha256:abcdef0123456789", platform: "linux/amd64" },
              },
            },
          ],
          nextCursor: "",
        };
      }
      return undefined;
    });
    const promoteSpy = vi.spyOn(platform.deployments, "promoteDeployment").mockResolvedValue(
      create(PromoteDeploymentResponseSchema, {
        release: { id: "rel-canary-2", source: "PROMOTE" },
        operation: { id: "op-2", action: "DEPLOY", state: "QUEUED" },
        replayed: false,
      }),
    );

    mount("/w/w1/apps/api/deployments/releases");

    // Only one environment exists, so the promote entry comes from cross-slot promotion.
    const promoteButton = await screen.findByRole("button", { name: "晋级" });
    const user = userEvent.setup();
    await user.click(promoteButton);

    const dialog = await screen.findByRole("dialog");
    const targetEnvSelect = within(dialog).getByRole("combobox", { name: "目标环境" });
    expect(within(targetEnvSelect).getByText("env-prod")).toBeTruthy();

    // Same-environment targeting defaults to the first other deployment: canary, not the source slot.
    const targetDeploySelect = within(dialog).getByRole("combobox", { name: "目标部署" });
    expect(within(targetDeploySelect).getByText("canary")).toBeTruthy();
    expect(calls.ListApplicationDeployments?.some((req) => req.environmentId === "env-prod")).toBe(true);

    await user.click(within(dialog).getByRole("button", { name: "确认晋级" }));

    await waitFor(() => {
      expect(promoteSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          workspaceId: "w1",
          applicationId: "a1",
          sourceEnvironmentId: "env-prod",
          targetEnvironmentId: "env-prod",
          sourceReleaseId: "rel-1",
          sourceDeploymentName: "default",
          targetDeploymentName: "canary",
          idempotencyKey: expect.any(String),
        }),
      );
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("buildTerminalUrl 追加 deployment 参数并在省略时保留历史 URL", () => {
    const protocol = window.location.protocol === "https:" ? "wss:" : "ws:";
    const base = `${protocol}//${window.location.host}/ws/workspaces/w1/apps/a1/terminal?shell=sh&cols=120&rows=36`;

    // Historical signatures stay byte-identical.
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36)).toBe(base);
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, "")).toBe(base);
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, undefined, "")).toBe(base);
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, undefined, "env-prod")).toBe(`${base}&environment_id=env-prod`);

    // Deployment slot is appended whenever non-empty, after pod and environment.
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, undefined, undefined, "worker")).toBe(
      `${base}&deployment=worker`,
    );
    expect(buildTerminalUrl("w1", "a1", "bash", 80, 24, "pod-0", "env-prod", "worker")).toBe(
      `${protocol}//${window.location.host}/ws/workspaces/w1/apps/a1/terminal?shell=bash&cols=80&rows=24&pod=pod-0&environment_id=env-prod&deployment=worker`,
    );
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, undefined, undefined, "us west/1")).toBe(
      `${base}&deployment=us%20west%2F1`,
    );
    // Explicit "default" is still forwarded so the gateway can scope the exec session.
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, undefined, undefined, "default")).toBe(
      `${base}&deployment=default`,
    );
  });
});
