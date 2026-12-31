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
import { PreviewBuildResponseSchema, CreateBuildResponseSchema } from "../gen/platform/v1/build_pb";

const capabilities = [
  "application:read",
  "config:read",
  "source:read",
  "build:read",
  "build:write",
  "deployment:read",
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

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("构建页 v0.40 能力", () => {
  it("非默认环境下展示该环境真实的只读目标仓库且无任何仓库选择器，支持 disableCache 跳过缓存", async () => {
    const resolveCalls: unknown[] = [];
    const registryCalls: unknown[] = [];
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _s, _t, _h, input) => {
      if (method.name === "ResolveExecution") resolveCalls.push(input);
      if (method.name === "GetRegistry") registryCalls.push(input);
      const values =
        method.name === "GetWorkspace"
          ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }
          : method.name === "ListWorkspaces"
            ? { workspaces: [] }
            : method.name === "GetApplication"
              ? { application: { id: "a1", workspaceId: "w1", name: "my-app", deployMode: "SOURCE", capabilities } }
              : method.name === "ListApplicationEnvironments"
                ? {
                    environments: [
                      { environmentId: "env-prod", environmentSlug: "prod", environmentName: "生产环境", isDefault: true, status: "ACTIVE" },
                      { environmentId: "env-staging", environmentSlug: "staging", environmentName: "预发环境", isDefault: false, status: "ACTIVE" },
                    ],
                  }
                : method.name === "ListApplicationDeployments"
                  ? { deployments: [{ id: "dep-staging", name: "default", slug: "default", environmentId: "env-staging", isDefault: true }] }
                  : method.name === "ListEnvironments"
                    ? {
                        environments: [
                          { id: "env-prod", slug: "prod", name: "生产环境", registryId: "reg-prod", isDefault: true },
                          { id: "env-staging", slug: "staging", name: "预发环境", registryId: "reg-staging", isDefault: false },
                        ],
                      }
                    : method.name === "GetRegistry"
                      ? {
                          registry:
                            (input as { registryId?: string })?.registryId === "reg-staging"
                              ? { id: "reg-staging", name: "预发专用仓库", url: "ghcr.io/staging-org" }
                              : { id: "reg-prod", name: "默认生产仓库", url: "ghcr.io/prod-org" },
                        }
                      : method.name === "ResolveExecution"
                        ? {
                            summary: {
                              ready: true,
                              policyRevision: 5n,
                              environmentId: "env-staging",
                              environmentSlug: "staging",
                              platform: "linux/amd64",
                              clusterName: "staging-cluster",
                              imageRepository: "ghcr.io/staging-org/my-app",
                            },
                          }
                        : method.name === "GetBuildConfig"
                          ? { revision: 1n, config: { dockerfile: "Dockerfile", context: "." } }
                          : method.name === "GetRuntimeConfig"
                            ? { config: { revision: 1n, confirmed: true } }
                            : method.name === "ListSourceSnapshots"
                              ? {
                                  snapshots: [
                                    { id: "snap-1", compressedBytes: 1024n, createdAt: "2026-01-01T00:00:00Z", dockerfile: "Dockerfile" },
                                  ],
                                }
                              : {};
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
    });

    const previewSpy = vi.spyOn(platform.builds, "previewBuild").mockResolvedValue(
      create(PreviewBuildResponseSchema, {
        preview: {
          config: { dockerfile: "Dockerfile", context: "." },
          execution: { ready: true, clusterName: "staging-cluster", platform: "linux/amd64", imageRepository: "ghcr.io/staging-org/my-app" },
          sourceSha256: "abc",
          autoDeploy: false,
        },
      }),
    );
    const createSpy = vi.spyOn(platform.builds, "createBuild").mockResolvedValue(
      create(CreateBuildResponseSchema, { build: { id: "b-99", state: "QUEUED" } }),
    );

    mount("/w/w1/apps/a1/builds/new?env=staging");
    const registryCard = await screen.findByLabelText("目标镜像仓库");
    await waitFor(() => expect(registryCard.textContent).toContain("reg-staging"));
    expect(registryCalls).toHaveLength(0);
    expect(registryCard.textContent).not.toContain("默认生产仓库");
    expect(resolveCalls.some((c) => (c as { environmentId?: string }).environmentId === "env-staging")).toBe(true);
    expect(screen.queryByLabelText(/选择.*仓库|覆盖.*仓库/)).toBeNull();

    const user = userEvent.setup();
    const skipCache = screen.getByRole("switch", { name: "本次停用镜像仓库缓存" });
    await user.click(skipCache);
    await user.click(screen.getByRole("button", { name: "预览冻结输入" }));
    await waitFor(() => expect(previewSpy).toHaveBeenCalled());
    const previewInput = previewSpy.mock.calls[previewSpy.mock.calls.length - 1]?.[0].input;
    expect(previewInput?.overrides?.disableCache).toBe(true);
    expect(previewInput).not.toHaveProperty("registryId");
    expect(previewInput?.overrides).not.toHaveProperty("registryId");

    await user.click(await screen.findByRole("button", { name: "确认创建构建" }));
    await waitFor(() => expect(createSpy).toHaveBeenCalled());
    const createInput = createSpy.mock.calls[0]?.[0].input;
    expect(createInput?.overrides?.disableCache).toBe(true);
    expect(createInput?.overrides).not.toHaveProperty("registryId");
  });
});
