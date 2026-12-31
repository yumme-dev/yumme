import { validCronHistoryLimit, validCronStartingDeadline } from "./runtime";
import { defaultDeploymentFixture } from "./deployment-fixture";
import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { router } from "../router";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { TriggerCronJobResponseSchema } from "../gen/platform/v1/deployment_pb";

const capabilities = [
  "application:read",
  "config:read",
  "config:write",
  "deployment:read",
  "deployment:write",
  "runtime:read",
];

function mount(path: string) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(
    sessionOptions.queryKey,
    create(GetSessionResponseSchema, {
      csrfToken: "csrf",
      user: { id: "u1", username: "user", status: "ACTIVE", authVersion: 1n },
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
}

function setupTransport(configOverrides: Record<string, unknown> = {}) {
  return vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values =
      defaultDeploymentFixture(method.name) ??
      (method.name === "GetWorkspace"
        ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }
        : method.name === "ListWorkspaces"
          ? { workspaces: [] }
          : method.name === "GetApplication"
            ? { application: { id: "a1", workspaceId: "w1", name: "my-app", deployMode: "SOURCE", capabilities } }
            : method.name === "GetRuntimeConfig"
              ? {
                  config: {
                    revision: 2n,
                    confirmed: true,
                    type: "HTTP",
                    port: 8080,
                    replicas: 1,
                    domains: [],
                    extraPorts: [],
                    command: [],
                    args: [],
                    variables: [],
                    files: [],
                    volumes: [],
                    ...configOverrides,
                  },
                }
              : method.name === "PreviewResolvedVariables"
                ? {
                    totalCount: 3,
                    errors: [],
                    variables: [
                      { name: "LOG_LEVEL", sourceScope: "INSTANCE", sourceEnvironmentId: "0", sensitive: false, plainValue: "info", shadowedBy: "LOG_LEVEL", authorized: true },
                      { name: "LOG_LEVEL", sourceScope: "WORKSPACE_ENVIRONMENT", sourceEnvironmentId: "env-prod", sensitive: false, plainValue: "warn", shadowedBy: "", authorized: true },
                      { name: "API_SECRET", sourceScope: "APPLICATION", sourceEnvironmentId: "0", sensitive: true, plainValue: "SHOULD_NOT_SHOW", shadowedBy: "", authorized: true },
                    ],
                  }
                : method.name === "ResolveExecution"
                  ? { summary: { ready: true, policyRevision: 1n, platform: "linux/amd64", defaultDomain: "my-app.example.com" } }
                  : {});
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("运行配置 v0.40 能力", () => {
  it("CRONJOB 槽位隐藏端口/探针/域名/Hook，展示 Cron 编辑器与立即触发按钮", async () => {
    setupTransport({
      type: "CRONJOB",
      cron: { schedule: "0 */6 * * *", timeZone: "Asia/Shanghai", concurrencyPolicy: "Forbid", suspended: false },
    });
    const triggerSpy = vi.spyOn(platform.deployments, "triggerCronJob").mockResolvedValue(
      create(TriggerCronJobResponseSchema, {}),
    );
    mount("/w/w1/apps/a1/deployments/runtime-config");
    expect(await screen.findByText("定时调度配置（CronJob）")).toBeTruthy();
    expect(screen.queryByLabelText("容器监听端口")).toBeNull();
    expect(screen.queryByText("部署前钩子（Pre-deploy Hook，选填）")).toBeNull();
    expect(screen.queryByLabelText("自定义域名（选填）")).toBeNull();
    expect(screen.queryByText("附加内网端口（可选）")).toBeNull();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "立即触发" }));
    await waitFor(() =>
      expect(triggerSpy).toHaveBeenCalledWith(expect.objectContaining({ workspaceId: "w1", applicationId: "a1" })),
    );
  });

  it("HTTP 服务展示部署前钩子与 YUMME_OPERATION_ID 幂等指引，以及 5 层共享变量继承预览（敏感值脱敏）", async () => {
    setupTransport();
    mount("/w/w1/apps/a1/deployments/runtime-config");
    expect(await screen.findByText("部署前钩子（Pre-deploy Hook，选填）")).toBeTruthy();
    expect(screen.getByText("YUMME_OPERATION_ID")).toBeTruthy();

    const preview = await screen.findByRole("region", { name: "共享变量继承预览" });
    await waitFor(() => expect(preview.textContent).toContain("WORKSPACE_ENV"));
    expect(preview.textContent).toContain("INSTANCE");
    expect(preview.textContent).toContain("APP");
    expect(preview.textContent).toContain("已被 LOG_LEVEL 覆盖");
    expect(preview.textContent).toContain("••••••");
    expect(preview.textContent).not.toContain("SHOULD_NOT_SHOW");
    expect(preview.textContent).toContain("${{app.KEY}}");
    expect(preview.textContent).toContain("${{app:slot.KEY}}");
  });
});

describe("CronJob 数值边界", () => {
  it.each([["", true], ["0", true], ["9", false], ["10", true], ["86400", true], ["86401", false], ["-1", false]])("启动宽限 %s", (value, valid) => {
    expect(validCronStartingDeadline(value as string)).toBe(valid);
  });
  it.each([["", true], ["0", true], ["20", true], ["21", false], ["-1", false]])("历史保留 %s", (value, valid) => {
    expect(validCronHistoryLimit(value as string)).toBe(valid);
  });
});
