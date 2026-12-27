import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { router } from "../router";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { buildTerminalUrl } from "../components/runtime-terminal";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { PromoteDeploymentResponseSchema } from "../gen/platform/v1/deployment_pb";
import { EnableApplicationEnvironmentResponseSchema } from "../gen/platform/v1/resources_pb";
import { SaveRuntimeConfigResponseSchema } from "../gen/platform/v1/runtime_config_pb";
import { CreateBackupResponseSchema } from "../gen/platform/v1/backup_pb";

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
  defaultDomain: "api-abc123.apps.example.com",
  internalHost: "api-default.prod-w1.svc.cluster.local",
  isDefault: true,
  status: "ACTIVE",
  observedState: "RUNNING",
  servingReleaseId: "rel-prod-1",
  desiredReplicas: 2,
  readyReplicas: 2,
  latestConfigRevision: 3n,
  latestConfigConfirmed: true,
  activeOperationState: "",
};

const stagingEnv = {
  environmentId: "env-staging",
  environmentSlug: "staging",
  environmentName: "预发环境",
  clusterId: "node-staging",
  clusterName: "staging-k3s",
  addressSuffix: "def456",
  defaultDomain: "api-staging-def456.staging.example.com",
  internalHost: "api-default.staging-w1.svc.cluster.local",
  isDefault: false,
  status: "ACTIVE",
  observedState: "RUNNING",
  servingReleaseId: "rel-stg-1",
  desiredReplicas: 1,
  readyReplicas: 1,
  latestConfigRevision: 2n,
  latestConfigConfirmed: true,
  activeOperationState: "",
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
              ? { environments: [prodEnv, stagingEnv] }
              : method.name === "ListApplicationDeployments"
                ? { deployments: [{ id: `deployment-${req.environmentId}`, environmentId: req.environmentId, slug: "default", name: "默认部署", status: "ACTIVE" }] }
              : method.name === "GetRuntimeStatus"
                ? {
                    status: {
                      workspaceId: "w1",
                      applicationId: "a1",
                      environmentId: req.environmentId ?? "env-prod",
                      generation: 2n,
                      desiredState: "RUN",
                      observedState: "RUNNING",
                      servingReleaseId: "rel-prod-1",
                      servingConfigRevision: 2n,
                      observedGeneration: 2n,
                    },
                  }
                : method.name === "ResolveExecution"
                  ? {
                      summary: {
                        policyRevision: 4n,
                        ready: true,
                        platform: "linux/amd64",
                        defaultDomain: "api-staging-def456.staging.example.com",
                      },
                    }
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

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("多环境切换、环境作用域与一键晋级", () => {
  it("buildTerminalUrl 兼容 pod 与 environmentId 查询参数并正确编码", () => {
    const protocol = window.location.protocol === "https:" ? "wss:" : "ws:";
    const base = `${protocol}//${window.location.host}/ws/workspaces/w1/apps/a1/terminal?shell=sh&cols=120&rows=36`;

    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36)).toBe(base);
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, "")).toBe(base);
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, undefined, "")).toBe(base);
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, undefined, "env-staging")).toBe(
      `${base}&environment_id=env-staging`,
    );
    expect(buildTerminalUrl("w1", "a1", "sh", 120, 36, "pod-0", "env/staging?a=1")).toBe(
      `${base}&pod=pod-0&environment_id=env%2Fstaging%3Fa%3D1`,
    );
  });

  it("发布记录页按当前环境查询 listDeployments，展示晋级标签并提交 promoteDeployment", async () => {
    const { calls } = mockTransport((method) => {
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
                id: "rel-prod-1",
                runtimeConfigRevision: 3n,
                source: "PROMOTE",
                artifact: {
                  digest: "sha256:abcdef0123456789abcdef0123456789",
                  platform: "linux/amd64",
                },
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
        release: { id: "rel-stg-2", source: "PROMOTE", environmentId: "env-staging", environmentSlug: "staging" },
        operation: { id: "op-2", action: "DEPLOY", state: "QUEUED", environmentId: "env-staging", environmentSlug: "staging" },
        replayed: false,
      }),
    );

    mount("/w/w1/apps/api/deployments/releases");

    // Initial environment is default prod, so ListDeployments receives env-prod once environments load.
    await waitFor(() => {
      expect(calls.ListDeployments?.some((req) => req.environmentId === "env-prod")).toBe(true);
    });

    const user = userEvent.setup();
    await screen.findByRole("combobox", { name: "切换部署环境" });
    const promoteButton = await screen.findByRole("button", { name: "晋级" });
    // Source PROMOTE badge is visible alongside the action button.
    expect(screen.getAllByText("晋级").length).toBeGreaterThanOrEqual(2);

    await user.click(promoteButton);

    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("晋级发布版本到其他环境")).toBeTruthy();
    expect(within(dialog).getByText(/零重构建：直接复用当前已校验的不可变镜像摘要/)).toBeTruthy();
    expect(within(dialog).getByText("sha256:abcdef0123456789abcdef0123456789")).toBeTruthy();

    await user.click(within(dialog).getByRole("button", { name: "确认晋级" }));

    await waitFor(() => {
      expect(promoteSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          workspaceId: "w1",
          applicationId: "a1",
          sourceEnvironmentId: "env-prod",
          targetEnvironmentId: "env-staging",
          sourceReleaseId: "rel-prod-1",
          idempotencyKey: expect.any(String),
        }),
      );
    });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("启用环境弹窗列出尚未启用的实例环境并调用 enableApplicationEnvironment", async () => {
    mockTransport((method) => {
      if (method === "ListApplicationEnvironments") {
        return { environments: [prodEnv] };
      }
      if (method === "ListEnvironments") {
        return {
          environments: [
            { id: "env-prod", slug: "prod", name: "生产环境", defaultClusterName: "prod-k3s", baseDomain: "apps.example.com" },
            { id: "env-dev", slug: "dev", name: "开发环境", defaultClusterName: "dev-k3s", baseDomain: "dev.example.com" },
          ],
        };
      }
      return undefined;
    });
    const enableSpy = vi.spyOn(platform.applications, "enableApplicationEnvironment").mockResolvedValue(
      create(EnableApplicationEnvironmentResponseSchema, {
        environment: {
          ...stagingEnv,
          environmentId: "env-dev",
          environmentSlug: "dev",
          environmentName: "开发环境",
        },
      }),
    );

    mount("/w/w1/apps/api");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "管理部署与环境" }));
    await user.click(await screen.findByRole("menuitem", { name: "启用环境" }));

    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("启用部署环境")).toBeTruthy();
    expect(await within(dialog).findByText("dev-k3s")).toBeTruthy();

    await user.click(within(dialog).getByRole("button", { name: "确认启用" }));
    await waitFor(() => {
      expect(enableSpy).toHaveBeenCalledWith({
        workspaceId: "w1",
        applicationId: "a1",
        environmentId: "env-dev",
      });
    });
  });

  it("实例 0 环境冷启动时，启用环境弹窗提示先接入集群并创建环境", async () => {
    mockTransport((method) => {
      if (method === "ListApplicationEnvironments") return { environments: [] };
      if (method === "ListEnvironments") return { environments: [] };
      return undefined;
    });
    mount("/w/w1/apps/api");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "管理部署与环境" }));
    await user.click(await screen.findByRole("menuitem", { name: "启用环境" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText(/当前实例尚未配置任何集群或部署环境/)).toBeTruthy();
    expect(within(dialog).getByRole("link", { name: "前往集群管理" })).toBeTruthy();
    expect(within(dialog).getByRole("link", { name: "前往环境管理" })).toBeTruthy();
  });

  it("单环境单默认部署实例时收紧操作为下拉菜单，且不重复显示同名模板徽章", async () => {
    mockTransport((method) => {
      if (method === "GetApplication") {
        return {
          application: {
            id: "a-pg",
            workspaceId: "w1",
            name: "postgres",
            deployMode: "TEMPLATE",
            templateId: "postgres",
            capabilities: fullCapabilities,
          },
        };
      }
      if (method === "ListApplicationEnvironments") return { environments: [prodEnv] };
      if (method === "ListApplicationDeployments") {
        return {
          deployments: [
            {
              id: "dep-1",
              slug: "default",
              name: "默认",
              environmentId: "env-prod",
              clusterName: "prod-k3s",
            },
          ],
        };
      }
      return undefined;
    });
    mount("/w/w1/apps/postgres");
    const manageBtn = await screen.findByRole("button", { name: "管理部署与环境" });
    expect(screen.queryByRole("combobox", { name: "切换部署环境" })).toBeNull();
    expect(screen.queryByRole("combobox", { name: "切换部署实例" })).toBeNull();
    expect(screen.queryByRole("button", { name: "新建部署" })).toBeNull();
    // Template badge with identical text to the app name should be suppressed.
    expect(screen.getAllByText("postgres").length).toBeLessThanOrEqual(2); // breadcrumb + h1 only
    const user = userEvent.setup();
    await user.click(manageBtn);
    expect(await screen.findByRole("menuitem", { name: "新建部署" })).toBeTruthy();
    expect(screen.getByRole("menuitem", { name: "启用环境" })).toBeTruthy();
  });

  it("运行配置页将 URL 选中的环境 ID 透传到 GetRuntimeConfig、ResolveExecution 与 saveRuntimeConfig", async () => {
    const { calls } = mockTransport((method, req) => {
      if (method === "GetRuntimeConfig") {
        return {
          config: {
            workspaceId: "w1",
            applicationId: "a1",
            environmentId: req.environmentId ?? "",
            revision: 2n,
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
        };
      }
      return undefined;
    });
    const saveSpy = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(
      create(SaveRuntimeConfigResponseSchema, {
        config: { workspaceId: "w1", applicationId: "a1", environmentId: "env-staging", revision: 3n, confirmed: true },
      }),
    );

    mount("/w/w1/apps/api/deployments/runtime-config?env=staging");

    await waitFor(() => {
      expect(calls.GetRuntimeConfig?.some((req) => req.environmentId === "env-staging")).toBe(true);
      expect(calls.ResolveExecution?.some((req) => req.environmentId === "env-staging")).toBe(true);
    });

    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "保存并确认配置" }));

    await waitFor(() => {
      expect(saveSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          workspaceId: "w1",
          applicationId: "a1",
          environmentId: "env-staging",
          confirmed: true,
        }),
      );
    });
  });

  it("备份页将当前部署 ID 透传到 GetBackupPolicy、ListBackups、ListRestores 与 createBackup", async () => {
    const { calls } = mockTransport((method) => {
      if (method === "GetBackupPolicy") {
        return {
          supported: true,
          engine: "POSTGRES",
          policy: {
            id: "pol-stg",
            workspaceId: "w1",
            applicationId: "a1",
            environmentId: "env-staging",
            engine: "POSTGRES",
            enabled: true,
            cronExpr: "0 2 * * *",
            retentionCount: 7,
            revision: 1n,
          },
        };
      }
      if (method === "ListBackups") return { backups: [], nextCursor: "" };
      if (method === "ListRestores") return { restores: [], nextCursor: "" };
      return undefined;
    });
    const createBackupSpy = vi.spyOn(platform.backups, "createBackup").mockResolvedValue(
      create(CreateBackupResponseSchema, {
        backup: { id: "bk-stg-1", workspaceId: "w1", applicationId: "a1", environmentId: "env-staging", state: "QUEUED" },
      }),
    );

    mount("/w/w1/apps/api/backups?env=staging");

    await waitFor(() => {
      expect(calls.GetBackupPolicy?.some((req) => req.deploymentId === "deployment-env-staging")).toBe(true);
      expect(calls.ListBackups?.some((req) => req.deploymentId === "deployment-env-staging")).toBe(true);
      expect(calls.ListRestores?.some((req) => req.deploymentId === "deployment-env-staging")).toBe(true);
    });

    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "立即备份" }));

    await waitFor(() => {
      expect(createBackupSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          workspaceId: "w1",
          applicationId: "a1",
          deploymentId: "deployment-env-staging",
        }),
      );
    });
  });
});
