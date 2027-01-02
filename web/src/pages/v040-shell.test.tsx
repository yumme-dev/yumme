import { describe, expect, it } from "vitest";
import { router } from "../router";
import { auditActionLabel, auditObjectTypeLabel, runtimeTypeLabel } from "../lib/status";

describe("v0.4 shell routes and labels", () => {
  it("registers the platform and workspace management routes", () => {
    const routes = router.routesByPath;
    expect(routes["/platform/variables"]).toBeDefined();
    expect(routes["/platform/notifications"]).toBeDefined();
    expect(routes["/platform/storage"]).toBeDefined();
    expect(routes["/platform/api-docs"]).toBeDefined();
    expect(routes["/w/$workspaceSlug/manage/variables"]).toBeDefined();
  });

  it("labels scheduled workloads and v0.4 audit events", () => {
    expect(runtimeTypeLabel("CRONJOB")).toBe("定时任务");
    expect(auditActionLabel("instance.user.totp.reset")).toBe("重置用户双重认证");
    expect(auditActionLabel("application.cronjob.trigger")).toBe("触发定时任务");
    expect(auditActionLabel("deployment.recovery.failed")).toBe("自动恢复入队失败");
    expect(auditObjectTypeLabel("shared_variable")).toBe("共享变量");
  });
});

import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, vi } from "vitest";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { TriggerCronJobResponseSchema } from "../gen/platform/v1/deployment_pb";
import { GetSessionResponseSchema, ResetUserTOTPResponseSchema, UserSchema } from "../gen/platform/v1/identity_pb";

vi.mock("./shared-variables", () => ({ SharedVariablesPage: (props: { scopeType: string; workspaceId?: string }) => <div>变量范围 {props.scopeType} {props.workspaceId}</div> }));
vi.mock("./storage", () => ({ StorageTargetsPage: () => <div>存储页面</div> }));
vi.mock("./notifications", () => ({ NotificationsPage: () => <div>通知页面</div> }));
vi.mock("./api-docs", () => ({ ApiDocsPage: () => <div>文档页面</div> }));

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

function mount(path: string, cron = false) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values = cron && method.name === "GetApplication" ? { application: { id: "a1", workspaceId: "w1", name: "app", capabilities: ["application:read", "deployment:read", "deployment:write", "runtime:read"] } }
      : cron && method.name === "ListApplicationEnvironments" ? { environments: [{ environmentId: "env1", environmentSlug: "prod", environmentName: "Prod", isDefault: true, status: "ACTIVE" }] }
      : cron && method.name === "ListApplicationDeployments" ? { deployments: [{ id: "d1", environmentId: "env1", slug: "default", name: "Default", status: "ACTIVE", servingReleaseId: "r1", observedState: "RUNNING" }] }
      : cron && method.name === "GetRuntimeStatus" ? { status: { servingReleaseId: "r1", observedState: "RUNNING", generation: 1n, observedGeneration: 1n } }
      : cron && method.name === "ListDeployments" ? { deployments: [{ release: { id: "r1", placement: { runtimeType: "CRONJOB" } }, operation: { id: "op1", state: "SUCCEEDED" } }] }
      : method.name === "ListUsers" ? { users: [{ id: "u1", username: "admin", status: "ACTIVE", instanceAdmin: true, totpEnabled: true }, { id: "u2", username: "other", status: "ACTIVE", totpEnabled: true }] }
      : method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "team", name: "Team", capabilities: ["workspace:read", "workspace:write"] } } : {};
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(sessionOptions.queryKey, create(GetSessionResponseSchema, { user: { id: "u1", username: "admin", status: "ACTIVE", instanceAdmin: true } }));
  const instance = createRouter({ routeTree: router.options.routeTree, history: createMemoryHistory({ initialEntries: [path] }) });
  render(<QueryClientProvider client={client}><RouterProvider router={instance} /></QueryClientProvider>);
}

describe("management shell", () => {
  it.each([["variables", "变量范围 INSTANCE"], ["storage", "存储页面"], ["notifications", "通知页面"], ["api-docs", "文档页面"]])("renders platform %s and all navigation labels", async (path, content) => {
    mount(`/platform/${path}`);
    expect(await screen.findByText(content)).toBeTruthy();
    for (const label of ["工作空间", "用户与安全", "OIDC 身份源", "OAuth 客户端", "集群管理", "输出仓库", "环境与集群", "应用模板", "系统状态", "运行时设置", "全局审计", "共享变量", "对象存储", "通知中心", "API 文档"]) {
      expect(screen.getByRole("link", { name: label })).toBeTruthy();
    }
    expect(screen.queryByRole("link", { name: /备份存储/ })).toBeNull();
  });
  it("renders workspace-scoped variables", async () => {
    mount("/w/team/manage/variables");
    expect(await screen.findByText("变量范围 WORKSPACE w1")).toBeTruthy();
  });
  it("confirms and resets an active user's 2FA", async () => {
    const reset = vi.spyOn(platform.identity, "resetUserTOTP").mockResolvedValue(create(ResetUserTOTPResponseSchema, {}));
    mount("/platform/users");
    const own = await screen.findByRole("row", { name: /admin/ });
    expect((within(own).getByRole("button", { name: "重置 2FA" }) as HTMLButtonElement).disabled).toBe(true);
    const user = userEvent.setup();
    await user.click(within(screen.getByRole("row", { name: /other/ })).getByRole("button", { name: "重置 2FA" }));
    expect(screen.getByText(/将移除 TOTP/)).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "确认" }));
    expect(reset).not.toHaveBeenCalled();
    await user.type(screen.getByLabelText("管理员密码"), "admin-password");
    await user.click(screen.getByRole("button", { name: "确认" }));
    await waitFor(() => expect(reset).toHaveBeenCalledWith({ userId: "u2", password: "admin-password" }));
  });
});


describe("scheduled deployment actions", () => {
  it("triggers the serving CronJob on the deployment page", async () => {
    const trigger = vi.spyOn(platform.deployments, "triggerCronJob").mockResolvedValue(create(TriggerCronJobResponseSchema, {}));
    mount("/w/team/apps/app/deployments", true);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "立即触发" }));
    await waitFor(() => expect(trigger).toHaveBeenCalledWith(expect.objectContaining({ applicationId: "a1" })));
    expect(screen.queryByRole("button", { name: "重启" })).toBeNull();
  });
});


import { DeploymentsPodTable } from "../components/runtime-pods";
import { ApplicationSchema, ApplicationDeploymentSchema } from "../gen/platform/v1/resources_pb";
import * as workspaceHooks from "./workspaces";
import { SessionContext } from "../lib/queries";
import { TooltipProvider } from "../components/ui/tooltip";

describe("deployment restart visibility", () => {
  it.each([["CRONJOB", false], ["HTTP", true], [undefined, true]])(
    "renders only the active deployment and sets restart visibility for %s: %s", async (runtimeType, activeVisible) => {
      vi.spyOn(workspaceHooks, "useApplication").mockReturnValue(create(ApplicationSchema, { id: "a1", workspaceId: "w1", name: "app", capabilities: ["deployment:write"] }));
      const deployments = [
        create(ApplicationDeploymentSchema, { slug: "default", name: "Primary", servingReleaseId: "r1", observedState: "RUNNING" }),
        create(ApplicationDeploymentSchema, { slug: "other", name: "Secondary", servingReleaseId: "r2", observedState: "RUNNING" }),
      ];
      const noop = () => {};
      const renderFor = (activeSlug: string) => {
        const root = createRootRoute({ component: () => <DeploymentsPodTable deployments={deployments} activeDeploymentName={activeSlug} activeRuntimeType={runtimeType} activePods={[]} activePodsQuery={{ refetch: noop }} podColorMap={new Map()} focusedPodName="" activeWorkbenchTab="metrics" onOpenLogs={noop} onOpenMetrics={noop} onOpenTerminal={noop} onOpenEvents={noop} onOpenDetail={noop} onOpenRestartPod={noop} onDeploymentAction={noop} /> });
        const instance = createRouter({ routeTree: root, history: createMemoryHistory({ initialEntries: ["/"] }) });
        const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
        client.setQueryData(sessionOptions.queryKey, create(GetSessionResponseSchema, { user: { id: "u1", username: "admin", status: "ACTIVE" } }));
        vi.spyOn(window, "scrollTo").mockImplementation(() => {});
        return render(<QueryClientProvider client={client}><SessionContext.Provider value={create(UserSchema, { id: "u1", username: "admin", status: "ACTIVE" })}><TooltipProvider><RouterProvider router={instance} /></TooltipProvider></SessionContext.Provider></QueryClientProvider>);
      };
      const first = renderFor("default");
      const activeRow = (await screen.findByText("Primary")).closest("tr")!;
      expect(screen.queryByText("Secondary")).toBeNull();
      expect(Boolean(within(activeRow).queryByRole("button", { name: "重启" }))).toBe(activeVisible);
      first.unmount();

      renderFor("other");
      const otherRow = (await screen.findByText("Secondary")).closest("tr")!;
      expect(screen.queryByText("Primary")).toBeNull();
      expect(Boolean(within(otherRow).queryByRole("button", { name: "重启" }))).toBe(activeVisible);
    },
  );
});
