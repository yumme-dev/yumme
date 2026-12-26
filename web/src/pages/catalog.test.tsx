import { defaultDeploymentFixture } from "./deployment-fixture";
import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { router } from "../router";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { CreateApplicationResponseSchema } from "../gen/platform/v1/resources_pb";
import {
  DeployTemplateResponseSchema,
  GetApplicationConnectionResponseSchema,
  ListTemplatesResponseSchema,
  RevealApplicationConnectionResponseSchema,
} from "../gen/platform/v1/catalog_pb";
import { GetRuntimeConfigResponseSchema, SaveRuntimeConfigResponseSchema } from "../gen/platform/v1/runtime_config_pb";
import { GetRuntimeStatusResponseSchema } from "../gen/platform/v1/deployment_pb";
import { ResolveExecutionResponseSchema } from "../gen/platform/v1/inventory_pb";

function mount(path: string) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(sessionOptions.queryKey, create(GetSessionResponseSchema, { csrfToken: "csrf", user: { id: "u1", username: "user", status: "ACTIVE", authVersion: 1n } }));
  const instance = createRouter({ routeTree: router.options.routeTree, history: createMemoryHistory({ initialEntries: [path] }) });
  render(<QueryClientProvider client={client}><RouterProvider router={instance} /></QueryClientProvider>);
  return client;
}
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

const postgresTemplate = {
  id: "postgres",
  name: "PostgreSQL",
  category: "DATABASE",
  summary: "关系型数据库，默认端口 5432",
  defaultVersion: "18-alpine",
  versions: ["18-alpine", "17-alpine"],
  runtimeType: "TCP",
  port: 5432,
  volumes: [{ name: "data", mountPath: "/var/lib/postgresql", defaultSizeGib: 5n }],
  variables: [
    { name: "POSTGRES_PASSWORD", label: "管理员密码", sensitive: true, autoGenerate: true },
    { name: "POSTGRES_DB", label: "默认数据库", defaultValue: "app", editable: true },
  ],
};

function mockTransport(overrides: Record<string, Record<string, unknown>> = {}) {
  return vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values = overrides[method.name]
      ?? defaultDeploymentFixture(method.name)
      ?? (method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read", "application:create"] } }
        : method.name === "ListWorkspaces" ? { workspaces: [] }
        : method.name === "ListApplications" ? { applications: [] }
        : {});
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
}

describe("统一创建应用（三模式）", () => {
  it("源码部署为默认页签，创建应用发送 SOURCE 并进入运行配置页", async () => {
    mockTransport();
    const createApp = vi.spyOn(platform.applications, "createApplication").mockResolvedValue(
      create(CreateApplicationResponseSchema, { application: { id: "a1", workspaceId: "w1", name: "svc", deployMode: "SOURCE" } }),
    );
    mount("/w/w1/apps"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "创建应用" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByRole("tab", { name: "源码部署" }).getAttribute("aria-selected")).toBe("true");
    expect(within(dialog).getByRole("tab", { name: "镜像直部署" })).toBeTruthy();
    expect(within(dialog).getByRole("tab", { name: "模板部署" })).toBeTruthy();
    await user.type(within(dialog).getByLabelText("应用名称"), "svc");
    await user.click(within(dialog).getByRole("button", { name: "创建并配置" }));
    await waitFor(() => expect(createApp).toHaveBeenCalledWith(expect.objectContaining({ workspaceId: "w1", name: "svc", deployMode: "SOURCE", idempotencyKey: expect.any(String) })));
  });

  it("镜像直部署页签发送 IMAGE，并提示先确认端口与卷配置", async () => {
    mockTransport();
    const createApp = vi.spyOn(platform.applications, "createApplication").mockResolvedValue(
      create(CreateApplicationResponseSchema, { application: { id: "a2", workspaceId: "w1", name: "image-app", deployMode: "IMAGE" } }),
    );
    mount("/w/w1/apps"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "创建应用" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("tab", { name: "镜像直部署" }));
    expect(await within(dialog).findByText(/直接部署 OCI 镜像/)).toBeTruthy();
    await user.type(within(dialog).getByLabelText("应用名称"), "image-app");
    await user.click(within(dialog).getByRole("button", { name: "创建并配置" }));
    await waitFor(() => expect(createApp).toHaveBeenCalledWith(expect.objectContaining({ workspaceId: "w1", name: "image-app", deployMode: "IMAGE", idempotencyKey: expect.any(String) })));
  });

  it("模板部署选择 PostgreSQL 后提交 deployTemplate 并跳转到应用概览", async () => {
    mockTransport({ ListTemplates: { templates: [postgresTemplate] } });
    const deploy = vi.spyOn(platform.catalog, "deployTemplate").mockResolvedValue(
      create(DeployTemplateResponseSchema, { application: { id: "a3", workspaceId: "w1", name: "postgres", deployMode: "TEMPLATE", templateId: "postgres" } }),
    );
    mount("/w/w1/apps"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "创建应用" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("tab", { name: "模板部署" }));
    // Template step 1 switches to step 2 config view once PostgreSQL is selected.
    await user.click(await within(dialog).findByRole("button", { name: /PostgreSQL/ }));
    expect(await within(dialog).findByRole("button", { name: "更换模板" })).toBeTruthy();
    expect(within(dialog).queryByRole("group", { name: "模板分类" })).toBeNull();
    const nameInput = (await within(dialog).findByLabelText("应用名称")) as HTMLInputElement;
    expect(nameInput.value).toBe("postgres");
    const dbInput = within(dialog).getByLabelText("默认数据库") as HTMLInputElement;
    expect(dbInput.value).toBe("app");
    expect(within(dialog).queryByLabelText("管理员密码")).toBeNull();
    const storageInput = (await within(dialog).findByLabelText("存储容量（GiB）")) as HTMLInputElement;
    expect(storageInput.value).toBe("5");
    await user.clear(dbInput);
    await user.type(dbInput, "shop");
    await user.click(within(dialog).getByRole("button", { name: "创建并部署模板" }));
    await waitFor(() => expect(deploy).toHaveBeenCalledWith(expect.objectContaining({
      workspaceId: "w1",
      name: "postgres",
      templateId: "postgres",
      version: "18-alpine",
      storageSizeGib: 5n,
      overrides: { POSTGRES_DB: "shop" },
      idempotencyKey: expect.any(String),
    })));
  });

  it("模板部署分类筛选只显示所选分类的模板", async () => {
    mockTransport({
      ListTemplates: {
        templates: [
          postgresTemplate,
          { id: "rustfs", name: "RustFS", category: "STORAGE", summary: "S3 兼容对象存储", defaultVersion: "latest", versions: ["latest"], runtimeType: "TCP", port: 9000 },
        ],
      },
    });
    mount("/w/w1/apps"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "创建应用" }));
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("tab", { name: "模板部署" }));
    expect(await within(dialog).findByText("PostgreSQL")).toBeTruthy();
    expect(within(dialog).getByText("RustFS")).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "对象存储" }));
    expect(within(dialog).getByText("RustFS")).toBeTruthy();
    expect(within(dialog).queryByText("PostgreSQL")).toBeNull();
    await user.click(within(dialog).getByRole("button", { name: "全部" }));
    expect(within(dialog).getByText("PostgreSQL")).toBeTruthy();
  });

  it("源码与镜像页签使用独立名称状态，互不携带非法输入", async () => {
    mockTransport();
    mount("/w/w1/apps"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "创建应用" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("应用名称"), "Bad_Name");
    await user.click(within(dialog).getByRole("tab", { name: "镜像直部署" }));
    expect((within(dialog).getByLabelText("应用名称") as HTMLInputElement).value).toBe("");
    await user.type(within(dialog).getByLabelText("应用名称"), "img-svc");
    await user.click(within(dialog).getByRole("tab", { name: "源码部署" }));
    expect((within(dialog).getByLabelText("应用名称") as HTMLInputElement).value).toBe("Bad_Name");
    expect(within(dialog).getByRole("button", { name: "取消" })).toBeTruthy();
  });
});

describe("空间应用列表与导航", () => {
  const apps = [
    { id: "a-src", name: "src-app", capabilities: ["workspace:read"], deployMode: "SOURCE" },
    { id: "a-img", name: "img-app", capabilities: ["workspace:read"], deployMode: "IMAGE" },
    { id: "a-tpl", name: "tpl-app", capabilities: ["workspace:read"], deployMode: "TEMPLATE", templateId: "redis" },
    { id: "a-tcp", name: "tcp-app", capabilities: ["workspace:read"], summary: { runtimeType: "TCP", internalHost: "tcp-app-default.prod-w1.svc.cluster.local", servicePort: 5432 } },
  ];

  it("应用卡片展示来源徽标与 TCP 内网地址，来源筛选生效", async () => {
    mockTransport({ ListApplications: { applications: apps } });
    mount("/w/w1/apps");
    expect(await screen.findByText("tcp-app-default.prod-w1.svc.cluster.local:5432")).toBeTruthy();
    expect(screen.getByText("模板 · redis")).toBeTruthy();
    // "镜像" appears both as a filter pill and as card badges.
    expect(screen.getAllByText("镜像").length).toBeGreaterThan(0);
    const filter = screen.getByRole("group", { name: "按创建方式筛选" });
    await userEvent.setup().click(within(filter).getByRole("button", { name: "模板" }));
    expect(screen.getByText("tpl-app")).toBeTruthy();
    expect(screen.queryByText("src-app")).toBeNull();
    expect(screen.queryByText("img-app")).toBeNull();
    expect(screen.queryByText("tcp-app")).toBeNull();
  });

  it("模板与镜像应用隐藏「构建」导航与头部「创建构建」按钮，源码应用保留", async () => {
    mockTransport({
      GetApplication: { application: { id: "a1", workspaceId: "w1", name: "tpl-app", deployMode: "TEMPLATE", templateId: "redis", capabilities: ["build:read", "build:write", "deployment:read", "config:read", "runtime:read"], summary: { backupSupported: true } } },
    });
    mount("/w/w1/apps/tpl-app");
    expect(await screen.findByRole("link", { name: "部署与运行" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "构建" })).toBeNull();
    expect(screen.queryByRole("link", { name: "创建构建" })).toBeNull();
    expect(screen.getByRole("link", { name: "备份与恢复" })).toBeTruthy();
    cleanup();
    vi.restoreAllMocks();
    mockTransport({
      GetApplication: { application: { id: "a3", workspaceId: "w1", name: "grafana", deployMode: "TEMPLATE", templateId: "grafana", capabilities: ["build:read", "build:write", "deployment:read", "config:read", "runtime:read"], summary: { backupSupported: false } } },
    });
    mount("/w/w1/apps/grafana");
    expect(await screen.findByRole("link", { name: "部署与运行" })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "备份与恢复" })).toBeNull();
    cleanup();
    vi.restoreAllMocks();
    mockTransport({
      GetApplication: { application: { id: "a4", workspaceId: "w1", name: "img-app", deployMode: "IMAGE", capabilities: ["build:read", "build:write", "deployment:read", "deployment:write", "config:read", "runtime:read"] } },
    });
    mount("/w/w1/apps/img-app");
    expect(await screen.findByText("快速上手：部署 OCI 镜像到此应用")).toBeTruthy();
    expect(screen.queryByRole("link", { name: "创建构建" })).toBeNull();
    expect(screen.queryByRole("link", { name: "网页上传源码" })).toBeNull();
    expect(screen.getByRole("link", { name: "部署镜像" })).toBeTruthy();
    cleanup();
    vi.restoreAllMocks();
    mockTransport({
      GetApplication: { application: { id: "a2", workspaceId: "w1", name: "src-app", deployMode: "SOURCE", capabilities: ["build:read", "build:write", "deployment:read", "config:read"] } },
    });
    mount("/w/w1/apps/src-app");
    expect(await screen.findByRole("link", { name: "构建" })).toBeTruthy();
    expect(screen.getAllByRole("link", { name: "创建构建" }).length).toBeGreaterThanOrEqual(1);
  });

  it("TCP 内网服务头部隐藏公网域名与「访问应用」，改展内网地址", async () => {
    mockTransport({
      GetApplication: {
        application: {
          id: "a-tcp",
          workspaceId: "w1",
          name: "pg",
          deployMode: "TEMPLATE",
          templateId: "postgres",
          capabilities: ["runtime:read", "deployment:read"],
          summary: {
            runtimeType: "TCP",
            defaultDomain: "pg.apps.example.com",
            internalHost: "pg-default.prod-w1.svc.cluster.local",
            servicePort: 5432,
            observedState: "RUNNING",
          },
        },
      },
    });
    mount("/w/w1/apps/pg");
    expect(await screen.findByText("pg-default.prod-w1.svc.cluster.local:5432")).toBeTruthy();
    expect(screen.queryByText("pg.apps.example.com")).toBeNull();
    expect(screen.queryByRole("link", { name: "访问应用" })).toBeNull();
    expect(screen.queryByRole("link", { name: "在新窗口打开应用地址" })).toBeNull();
  });
});

describe("概览连接信息卡片", () => {
  const connection = {
    workspaceId: "w1",
    applicationId: "a1",
    environmentId: "env-prod",
    deploymentName: "default",
    templateId: "postgres",
    internalHost: "pg-default.prod-w1.svc.cluster.local",
    shortHost: "pg-default",
    servicePort: 5432,
    extraPorts: [{ name: "console", port: 9001 }],
    connectionUrl: "postgresql://app:••••••@pg-default:5432/app",
    configRevision: 1n,
    configConfirmed: true,
    deployed: true,
    observedState: "RUNNING",
    fields: [
      { name: "username", label: "用户名", value: "app" },
      { name: "password", label: "密码", value: "••••••", sensitive: true },
    ],
  };
  const revealedConnection = {
    ...connection,
    connectionUrl: "postgresql://app:real-secret@pg-default:5432/app",
    fields: [
      { name: "username", label: "用户名", value: "app" },
      { name: "password", label: "密码", value: "real-secret", sensitive: true },
    ],
  };

  function mockOverview(overrides: Record<string, Record<string, unknown>> = {}) {
    return mockTransport({
      GetApplication: { application: { id: "a1", workspaceId: "w1", name: "pg", deployMode: "TEMPLATE", templateId: "postgres", capabilities: ["runtime:read", "config:read", "config:write", "deployment:read", "deployment:write"] } },
      GetApplicationConnection: { connection },
      ListDeployments: { deployments: [] },
      GetRuntimeStatus: { status: { observedState: "RUNNING", servingReleaseId: "rel-1" } },
      ListBuilds: { builds: [] },
      ...overrides,
    });
  }

  it("镜像应用按当前部署的 TCP 配置展示连接卡片", async () => {
    mockOverview({
      GetApplication: {
        application: {
          id: "a1", workspaceId: "w1", name: "pg", deployMode: "IMAGE",
          capabilities: ["runtime:read", "config:read"], summary: { runtimeType: "HTTP" },
        },
      },
      GetApplicationConnection: {
        connection: { ...connection, runtimeType: "TCP", templateId: "", fields: [], extraPorts: [] },
      },
    });
    mount("/w/w1/apps/pg");
    expect(await screen.findByText("连接与访问信息")).toBeTruthy();
    expect(screen.getByText("pg-default:5432")).toBeTruthy();
  });

  it("首次发布已受理时不因观测状态滞后隐藏凭据入口", async () => {
    mockOverview({ GetApplicationConnection: { connection: { ...connection, observedState: "NOT_DEPLOYED" } } });
    mount("/w/w1/apps/pg");
    expect(await screen.findByRole("button", { name: "查看连接凭据" })).toBeTruthy();
  });

  it("展示脱敏连接串、附加端口与非敏感字段，明文密码不出现", async () => {
    mockOverview();
    mount("/w/w1/apps/pg");
    expect(await screen.findByText("连接与访问信息")).toBeTruthy();
    expect(screen.getByText("postgresql://app:••••••@pg-default:5432/app")).toBeTruthy();
    expect(screen.getByText("pg-default.prod-w1.svc.cluster.local:5432")).toBeTruthy();
    expect(screen.getByText("pg-default:5432")).toBeTruthy();
    expect(screen.getByText("console: 9001")).toBeTruthy();
    expect(screen.getByText("app", { selector: "dd" })).toBeTruthy();
    expect(screen.queryByText("real-secret")).toBeNull();
    expect(screen.queryByRole("button", { name: "复制脱敏连接串" })).toBeNull();
    expect(screen.getByRole("button", { name: "查看连接凭据" })).toBeTruthy();
  });

  it("查看连接凭据调用 reveal 接口展示明文，关闭后清空状态", async () => {
    const reveal = vi.spyOn(platform.catalog, "revealApplicationConnection").mockResolvedValue(
      create(RevealApplicationConnectionResponseSchema, { connection: revealedConnection }),
    );
    mockOverview();
    mount("/w/w1/apps/pg"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "查看连接凭据" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText("postgresql://app:real-secret@pg-default:5432/app")).toBeTruthy();
    expect(within(dialog).getByText("real-secret")).toBeTruthy();
    expect(reveal).toHaveBeenCalledWith({
      workspaceId: "w1",
      applicationId: "a1",
      environmentId: "env-prod",
      deploymentName: "default",
    });
    // Close: the revealed plaintext must be removed from the DOM and component state.
    await user.click(within(dialog).getByRole("button", { name: "关闭" }));
    await waitFor(() => expect(screen.queryByText("postgresql://app:real-secret@pg-default:5432/app")).toBeNull());
    expect(screen.queryByText("real-secret")).toBeNull();
  });

  it("未发布的附加部署显示尚未部署待发布态与预计地址，不展示 default 连接串或揭示入口", async () => {
    mockOverview({
      ListApplicationDeployments: {
        deployments: [
          {
            id: "dep-default",
            environmentId: "env-prod",
            slug: "default",
            name: "默认部署",
            status: "ACTIVE",
            observedState: "RUNNING",
            internalHost: "pg-default.prod-w1.svc.cluster.local",
          },
          {
            id: "dep-readonly",
            environmentId: "env-prod",
            slug: "readonly",
            name: "只读部署",
            status: "ACTIVE",
            observedState: "NOT_DEPLOYED",
            internalHost: "pg-readonly.prod-w1.svc.cluster.local",
            latestConfigRevision: 1n,
            latestConfigConfirmed: false,
          },
        ],
      },
      GetApplicationConnection: {
        connection: {
          workspaceId: "w1",
          applicationId: "a1",
          environmentId: "env-prod",
          deploymentName: "readonly",
          templateId: "postgres",
          runtimeType: "TCP",
          internalHost: "pg-readonly.prod-w1.svc.cluster.local",
          shortHost: "pg-readonly",
          servicePort: 5432,
          configRevision: 1n,
          configConfirmed: false,
          deployed: false,
          observedState: "NOT_DEPLOYED",
        },
      },
      GetRuntimeStatus: { status: { observedState: "NOT_DEPLOYED" } },
    });
    mount("/w/w1/apps/pg?deployment=readonly");
    expect(await screen.findByText("连接与访问信息")).toBeTruthy();
    const section = screen.getByText("连接与访问信息").closest("section") as HTMLElement;
    expect(within(section).getByText("尚未部署")).toBeTruthy();
    expect(within(section).getByText("预计集群内网地址")).toBeTruthy();
    expect(within(section).getByText("pg-readonly.prod-w1.svc.cluster.local:5432")).toBeTruthy();
    expect(within(section).getByText("pg-readonly:5432")).toBeTruthy();
    expect(within(section).queryByText(/pg-default/)).toBeNull();
    expect(within(section).queryByRole("button", { name: "查看连接凭据" })).toBeNull();
    const confirmLink = within(section).getByRole("link", { name: "前往确认运行配置" });
    expect(confirmLink.getAttribute("href")).toContain("deployment=readonly");
  });

  it("已发布的附加部署按 deploymentName 读取并揭示该部署凭据", async () => {
    const readonlyConnection = {
      ...connection,
      deploymentName: "readonly",
      internalHost: "pg-readonly.prod-w1.svc.cluster.local",
      shortHost: "pg-readonly",
      connectionUrl: "postgresql://app:••••••@pg-readonly:5432/app",
    };
    const readonlyRevealed = {
      ...readonlyConnection,
      connectionUrl: "postgresql://app:readonly-secret@pg-readonly:5432/app",
      fields: [
        { name: "username", label: "用户名", value: "app" },
        { name: "password", label: "密码", value: "readonly-secret", sensitive: true },
      ],
    };
    const spy = mockOverview({
      ListApplicationDeployments: {
        deployments: [
          {
            id: "dep-default",
            environmentId: "env-prod",
            slug: "default",
            name: "默认部署",
            status: "ACTIVE",
            observedState: "RUNNING",
          },
          {
            id: "dep-readonly",
            environmentId: "env-prod",
            slug: "readonly",
            name: "只读部署",
            status: "ACTIVE",
            observedState: "RUNNING",
            internalHost: "pg-readonly.prod-w1.svc.cluster.local",
          },
        ],
      },
      GetApplicationConnection: { connection: readonlyConnection },
    });
    const reveal = vi.spyOn(platform.catalog, "revealApplicationConnection").mockResolvedValue(
      create(RevealApplicationConnectionResponseSchema, { connection: readonlyRevealed }),
    );
    mount("/w/w1/apps/pg?deployment=readonly");
    expect(await screen.findByText("pg-readonly.prod-w1.svc.cluster.local:5432")).toBeTruthy();
    expect(spy.mock.calls.some(([method, , , , message]) => {
      if (method.name !== "GetApplicationConnection") return false;
      const req = message as { deploymentName?: string; environmentId?: string };
      return req.deploymentName === "readonly" && req.environmentId === "env-prod";
    })).toBe(true);
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "查看连接凭据" }));
    const dialog = await screen.findByRole("dialog");
    expect(await within(dialog).findByText("readonly-secret")).toBeTruthy();
    expect(reveal).toHaveBeenCalledWith({
      workspaceId: "w1",
      applicationId: "a1",
      environmentId: "env-prod",
      deploymentName: "readonly",
    });
  });
});

describe("首页与应用列表浏览效率", () => {
  it("工作空间首页展示活跃应用数、支持列表切换与清空筛选", async () => {
    mockTransport({
      ListWorkspaces: {
        workspaces: [
          { id: "w1", slug: "core-apps", name: "核心业务", description: "核心服务", role: "admin", activeApplicationCount: 3 },
        ],
      },
    });
    mount("/"); const user = userEvent.setup();
    expect(await screen.findByText("3 个应用")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "列表视图" }));
    expect(screen.getByRole("table", { name: "工作空间列表" })).toBeTruthy();
    await user.type(screen.getByLabelText("筛选工作空间"), "no-match");
    expect(await screen.findByText("没有匹配的工作空间")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "清空筛选" }));
    expect(await screen.findByText("核心业务")).toBeTruthy();
  });

  it("空间设置存在活跃应用时前置归档提示，成员管理支持按用户名搜索与清空筛选", async () => {
    mockTransport({
      GetWorkspace: {
        workspace: { id: "w1", slug: "core-apps", name: "核心业务", role: "admin", revision: 1n, activeApplicationCount: 2, capabilities: ["workspace:read", "workspace:write"] },
      },
      ListWorkspaceMembers: {
        members: [
          { userId: "u1", username: "admin-user", userStatus: "ACTIVE", role: "admin", inheritsAllApplications: true },
          { userId: "u2", username: "alice", userStatus: "ACTIVE", role: "member", applications: [] },
        ],
      },
    });
    mount("/w/core-apps/manage/settings");
    expect(await screen.findByText("当前仍有 2 个活跃应用，请先归档全部应用后再归档工作空间。")).toBeTruthy();
    const user = userEvent.setup();
    await user.click(screen.getAllByRole("link", { name: "成员与授权" })[0]);
    expect(await screen.findByText("alice")).toBeTruthy();
    await user.type(screen.getByLabelText("筛选空间成员"), "alice");
    expect(screen.queryByText("admin-user")).toBeNull();
    expect(screen.getByText("alice")).toBeTruthy();
    await user.type(screen.getByLabelText("筛选空间成员"), "-missing");
    expect(await screen.findByText("没有匹配的空间成员")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "清空筛选" }));
    expect(await screen.findByText("admin-user")).toBeTruthy();
  });

  it("应用设置导航单份 DOM 链接渲染，成员与权限页为继承成员提供空间管理直链", async () => {
    mockTransport({
      GetWorkspace: { workspace: { id: "w1", slug: "core-apps", name: "核心业务", capabilities: ["workspace:read", "workspace:write"] } },
      GetApplication: { application: { id: "a1", workspaceId: "w1", name: "svc", deployMode: "SOURCE", capabilities: ["member:write", "config:write"] } },
      ListApplicationMembers: {
        members: [{ userId: "u1", username: "admin-user", userStatus: "ACTIVE", role: "admin", inherited: true }],
      },
    });
    mount("/w/core-apps/apps/svc/settings/access");
    const nav = await screen.findByRole("navigation", { name: "应用设置导航" });
    expect(within(nav).getAllByRole("link", { name: "基本信息" })).toHaveLength(1);
    expect(within(nav).getAllByRole("link", { name: "成员与权限" })).toHaveLength(1);
    expect((await screen.findByRole("link", { name: "前往空间成员管理" })).getAttribute("href")).toBe("/w/core-apps/manage/members");
  });
});

describe("运行配置 TCP 与附加内网端口", () => {
  function mockRuntime(overrides: Record<string, Record<string, unknown>> = {}) {
    vi.spyOn(platform.deployments, "getRuntimeStatus").mockResolvedValue(create(GetRuntimeStatusResponseSchema, { status: { generation: 1n } }));
    return mockTransport({
      GetApplication: { application: { id: "a1", workspaceId: "w1", name: "pg", capabilities: ["config:read", "config:write"] } },
      GetRuntimeConfig: { config: { revision: 1n, type: "HTTP", port: 8080, extraPorts: [{ name: "admin", port: 9090 }] } },
      ResolveExecution: { summary: { policyRevision: 1n, ready: true, platform: "linux/amd64" } },
      ...overrides,
    });
  }

  it("切换 TCP 后隐藏域名与 HTTP 探针路径，保存发送空路径探测与 extraPorts", async () => {
    mockRuntime();
    const save = vi.spyOn(platform.runtime, "saveRuntimeConfig").mockResolvedValue(create(SaveRuntimeConfigResponseSchema, { config: { revision: 2n } }));
    mount("/w/w1/apps/pg/deployments/runtime-config"); const user = userEvent.setup();
    expect(((await screen.findByLabelText("端口 1 名称")) as HTMLInputElement).value).toBe("admin");
    await user.click(screen.getByLabelText("服务方式"));
    await user.click(await screen.findByRole("option", { name: /内网服务/ }));
    await waitFor(() => expect(screen.queryByLabelText("自定义域名（选填）")).toBeNull());
    expect(screen.queryByLabelText("健康探针路径（选填）")).toBeNull();
    expect((screen.getByLabelText("容器监听端口") as HTMLInputElement).value).toBe("8080");
    expect(screen.getByLabelText("初始延迟（秒）")).toBeTruthy();
    // Add one more extra port row and fill it in.
    await user.click(screen.getByRole("button", { name: "添加端口" }));
    await user.type(screen.getByLabelText("端口 2 名称"), "metrics");
    await user.type(screen.getByLabelText("端口 2 号"), "9101");
    await user.click(screen.getByRole("button", { name: "保存并确认配置" }));
    await waitFor(() => expect(save).toHaveBeenCalled());
    expect(save.mock.calls[0][0]).toEqual(expect.objectContaining({
      type: "TCP",
      port: 8080,
      probe: { path: "", initialDelaySeconds: 0, periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3 },
      domains: [],
      extraPorts: [{ name: "admin", port: 9090 }, { name: "metrics", port: 9101 }],
    }));
  });

  it("TCP 探测节奏非法值与重复附加端口被拦截，不发送保存请求", async () => {
    mockRuntime({
      GetRuntimeConfig: { config: { revision: 1n, type: "TCP", port: 5432, probe: { path: "", periodSeconds: 10, timeoutSeconds: 2, failureThreshold: 3 }, extraPorts: [{ name: "admin", port: 5432 }] } },
    });
    const save = vi.spyOn(platform.runtime, "saveRuntimeConfig");
    mount("/w/w1/apps/pg/deployments/runtime-config"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "保存并确认配置" }));
    expect((await screen.findByRole("alert")).textContent).toContain("附加端口「admin」的端口不能与主监听端口相同");
    expect(save).not.toHaveBeenCalled();
  });
});
