import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryHistory, createRouter, RouterProvider } from "@tanstack/react-router";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { router } from "../router";
import { buildErrorText } from "./builds";
import { platform } from "../lib/platform";
import { sessionOptions } from "../session";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import { PreviewBuildResponseSchema, ReadBuildLogsResponseSchema, SaveBuildConfigResponseSchema } from "../gen/platform/v1/build_pb";
import { CreateDeploymentResponseSchema, GetRuntimeStatusResponseSchema, PreviewDeploymentResponseSchema } from "../gen/platform/v1/deployment_pb";
import { GetRuntimeConfigResponseSchema } from "../gen/platform/v1/runtime_config_pb";
import { ResolveExecutionResponseSchema } from "../gen/platform/v1/inventory_pb";

const capabilities = ["application:read", "source:read", "source:upload", "build:read", "build:write", "logs:read", "config:read", "config:write", "deployment:read", "deployment:write", "runtime:read", "runtime:write", "secret:write"];
function mount(path: string) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(sessionOptions.queryKey, create(GetSessionResponseSchema, { csrfToken: "csrf", user: { id: "u1", username: "user", status: "ACTIVE", authVersion: 1n } }));
  const instance = createRouter({ routeTree: router.options.routeTree, history: createMemoryHistory({ initialEntries: [path] }) });
  render(<QueryClientProvider client={client}><RouterProvider router={instance} /></QueryClientProvider>);
  return client;
}
function transport(overrides: Record<string, Record<string, unknown>> = {}) {
  vi.spyOn(platform.runtime, "getRuntimeConfig").mockResolvedValue(create(GetRuntimeConfigResponseSchema, { config: { revision: 5n, confirmed: true } }));
  vi.spyOn(platform.deployments, "getRuntimeStatus").mockResolvedValue(create(GetRuntimeStatusResponseSchema, { status: { generation: 3n, servingReleaseId: "release-old" } }));
  return vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values = overrides[method.name] ?? (method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }
      : method.name === "ListWorkspaces" ? { workspaces: [] }
      : method.name === "GetApplication" ? { application: { id: "a1", workspaceId: "w1", name: "my-app", capabilities } }
      : method.name === "GetBuildConfig" ? { config: { dockerfile: "Dockerfile", context: "." }, revision: 2n }
      : method.name === "GetRuntimeConfig" ? { config: { revision: 5n, confirmed: true, type: "HTTP", port: 8080 } }
      : method.name === "GetRuntimeStatus" ? { status: { workspaceId: "w1", applicationId: "a1", generation: 3n, servingReleaseId: "release-old", observedGeneration: 3n, observedState: "RUNNING" } }
      : method.name === "ResolveExecution" ? { summary: { policyRevision: 7n, ready: true, platform: "linux/amd64", imageRepository: "registry.example.com/a1" } }
      : method.name === "PreviewDeployment" ? { artifactDigest: "sha256:verified", platform: "linux/amd64", runtimeConfigRevision: 5n, domains: ["my-app.apps.example.com"], tlsStatus: "PENDING" }
      : method.name === "GetBuild" ? { build: { id: "b1", workspaceId: "w1", applicationId: "a1", state: "FAILED", sourceSnapshotId: "src1", configRevision: 2n, policyRevision: 7n } }
      : {});
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
}
function stageItem(stage: string) {
  return document.querySelector(`ol[aria-label="构建流水线阶段"] li[data-stage="${stage}"]`) as HTMLElement | null;
}
afterEach(() => { cleanup(); vi.restoreAllMocks(); });
describe("构建与发布冻结交互", () => {
  it("预览使用业务策略摘要且修改输入后必须重新预览，不提前创建构建", async () => {
    transport();
    const preview = vi.spyOn(platform.builds, "previewBuild").mockResolvedValue(create(PreviewBuildResponseSchema, { preview: { sourceSnapshotId: "src1", sourceSha256: "sha256-source", execution: { policyRevision: 7n, ready: true, platform: "linux/amd64" } } }));
    const createBuild = vi.spyOn(platform.builds, "createBuild");
    mount("/w/w1/apps/a1/builds/new"); const user = userEvent.setup();
    await user.type(await screen.findByLabelText("源码快照"), "src1");
    expect(await screen.findByText(/平台策略 v7/)).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "预览冻结输入" }));
    expect(await screen.findByRole("button", { name: "确认创建构建" })).toBeTruthy();
    expect(preview).toHaveBeenCalledWith(expect.objectContaining({ workspaceId: "w1", applicationId: "a1", input: expect.objectContaining({ configRevision: 2n, expectedPolicyRevision: 7n, runtimeConfigRevision: 5n, expectedServingRelease: "release-old", autoDeploy: true, idempotencyKey: expect.any(String) }) }));
    expect(createBuild).not.toHaveBeenCalled();
    await user.type(screen.getByLabelText("源码快照"), "-changed");
    expect(screen.queryByRole("button", { name: "确认创建构建" })).toBeNull();
  });
  it("重试构建发送新完整输入且失败重试保留幂等键", async () => {
    transport();
    vi.spyOn(platform.builds, "previewBuild").mockResolvedValue(create(PreviewBuildResponseSchema, { preview: { sourceSnapshotId: "src1", execution: { policyRevision: 7n, ready: true } } }));
    const retry = vi.spyOn(platform.builds, "retryBuild").mockRejectedValue(new Error("网络中断"));
    mount("/w/w1/apps/a1/builds/new?retryOf=b-old&snapshotId=src1"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "预览冻结输入" }));
    const confirmBtn = await screen.findByRole("button", { name: "确认重试构建" });
    await user.click(confirmBtn);
    await screen.findByRole("alert");
    await user.click(confirmBtn);
    expect(retry).toHaveBeenCalledTimes(2);
    expect(retry.mock.calls[0][0]).toEqual(expect.objectContaining({ buildId: "b-old", input: expect.objectContaining({ sourceSnapshotId: "src1", expectedPolicyRevision: 7n, runtimeConfigRevision: 5n }) }));
    expect(retry.mock.calls[0][0].input?.idempotencyKey).toBe(retry.mock.calls[1][0].input?.idempotencyKey);
  });
  it("构建日志当纯文本展示并沿服务端序号增量读取", async () => {
    transport();
    const logs = vi.spyOn(platform.builds, "readBuildLogs").mockResolvedValue(create(ReadBuildLogsResponseSchema, { chunks: [{ seq: 12n, content: '<img src=x onerror="alert(1)">日志内容' }], nextSeq: 12n, complete: false }));
    mount("/w/w1/apps/a1/builds/b1"); const user = userEvent.setup();
    expect(await screen.findByText('<img src=x onerror="alert(1)">日志内容')).toBeTruthy();
    expect(document.querySelector("img")).toBeNull();
    await user.click(screen.getByRole("button", { name: "刷新" }));
    expect(logs.mock.calls[1][0]).toEqual(expect.objectContaining({ workspaceId: "w1", applicationId: "a1", buildId: "b1", afterSeq: 12n }));
  });
  it("部署检查绑定最新草稿/当前服务/generation，确认前不发送部署", async () => {
    transport();
    vi.spyOn(platform.deployments, "getRuntimeStatus").mockResolvedValue(create(GetRuntimeStatusResponseSchema, { status: { generation: 4n, servingReleaseId: "serving-current" } }));
    vi.spyOn(platform.runtime, "getRuntimeConfig").mockResolvedValue(create(GetRuntimeConfigResponseSchema, { config: { revision: 9n, confirmed: true } }));
    vi.spyOn(platform.inventory, "resolveExecution").mockResolvedValue(create(ResolveExecutionResponseSchema, { summary: { policyRevision: 8n, ready: true } }));
    const deploy = vi.spyOn(platform.deployments, "createDeployment").mockRejectedValue(new Error("暂时断线"));
    mount("/w/w1/apps/a1/deployments?artifactId=artifact1"); const user = userEvent.setup();
    const dialog = await screen.findByRole("dialog");
    await waitFor(() => expect(within(dialog).getByText(/v5/)).toBeTruthy());
    await user.click(within(dialog).getByRole("button", { name: "检查部署更改" }));
    // 弹窗最初读取配置 v5；检查后发现服务端已推进到 v9，拒绝静默部署未审阅版本。
    expect((await within(dialog).findByRole("alert")).textContent).toContain("运行配置已更新（v5 → v9）");
    expect(deploy).not.toHaveBeenCalled();
  });
  it("部署确认发送最新draft CAS和幂等键，不提前宣告健康", async () => {
    transport();
    vi.spyOn(platform.deployments, "getRuntimeStatus").mockResolvedValue(create(GetRuntimeStatusResponseSchema, { status: { generation: 4n, servingReleaseId: "serving-current" } }));
    vi.spyOn(platform.runtime, "getRuntimeConfig").mockResolvedValue(create(GetRuntimeConfigResponseSchema, { config: { revision: 5n, confirmed: true } }));
    vi.spyOn(platform.inventory, "resolveExecution").mockResolvedValue(create(ResolveExecutionResponseSchema, { summary: { policyRevision: 8n, ready: true } }));
    const deploy = vi.spyOn(platform.deployments, "createDeployment").mockRejectedValue(new Error("暂时断线"));
    mount("/w/w1/apps/a1/deployments?artifactId=artifact1"); const user = userEvent.setup();
    const dialog = await screen.findByRole("dialog");
    await waitFor(() => expect(within(dialog).getByText(/v5/)).toBeTruthy());
    await user.click(within(dialog).getByRole("button", { name: "检查部署更改" }));
    expect(await within(dialog).findByText("sha256:verified")).toBeTruthy();
    expect(within(dialog).getByText("入口证书绑定待处理；域名与 HTTPS 连通性将在发布后检查。")).toBeTruthy();
    expect(deploy).not.toHaveBeenCalled();
    const confirmBtn = within(dialog).getByRole("button", { name: "确认部署此版本" });
    await user.click(confirmBtn);
    await within(dialog).findByRole("alert");
    await user.click(confirmBtn);
    expect(deploy).toHaveBeenCalledTimes(2);
    expect(deploy.mock.calls[0][0]).toEqual(expect.objectContaining({ artifactId: "artifact1", runtimeConfigRevision: 5n, expectedPolicyRevision: 8n, expected: { generation: 4n, servingReleaseId: "serving-current", configRevision: 5n }, idempotencyKey: expect.any(String) }));
    expect(deploy.mock.calls[0][0].idempotencyKey).toBe(deploy.mock.calls[1][0].idempotencyKey);
    expect(screen.queryByText("应用已上线")).toBeNull();
  });
  it("无secret:write时不显示构建密钥管理或请求密钥列表", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => ({ stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, method.name === "GetApplication" ? { application: { id: "a1", workspaceId: "w1", name: "app", capabilities: ["config:read"] } } : method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1" } } : { config: { dockerfile: "Dockerfile", context: "." } }) }));
    const secrets = vi.spyOn(platform.buildSecrets, "listBuildSecrets");
    mount("/w/w1/apps/a1/builds/settings");
    await screen.findByRole("heading", { name: "应用构建配置" });
    expect(screen.queryByRole("button", { name: "创建构建密钥" })).toBeNull();
    expect(secrets).not.toHaveBeenCalled();
  });
  it("预览展示自动选定的构建方式：没有 Dockerfile 时说明由 Railpack 识别，目标阶段不适用", async () => {
    transport();
    vi.spyOn(platform.builds, "previewBuild").mockResolvedValue(create(PreviewBuildResponseSchema, { preview: { sourceSnapshotId: "src1", execution: { policyRevision: 7n, ready: true }, config: { method: "RAILPACK", dockerfile: "", context: "." } } }));
    mount("/w/w1/apps/a1/builds/new?snapshotId=src1"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "预览冻结输入" }));
    await screen.findByRole("button", { name: "确认创建构建" });
    expect(screen.getByText("构建方式").nextElementSibling?.textContent).toContain("Railpack");
    expect(screen.getByText(/源码未含 Dockerfile，由 Railpack 识别后交给 BuildKit 构建/)).toBeTruthy();
    expect(screen.getByText("Dockerfile / 上下文 / 阶段").nextElementSibling?.textContent).toBe("无 · . · 不适用");
  });
  it("预览展示使用源码 Dockerfile 的构建方式与实际文件路径", async () => {
    transport();
    vi.spyOn(platform.builds, "previewBuild").mockResolvedValue(create(PreviewBuildResponseSchema, { preview: { sourceSnapshotId: "src1", execution: { policyRevision: 7n, ready: true }, config: { method: "DOCKERFILE", dockerfile: "svc/Dockerfile", context: "svc", target: "prod" } } }));
    mount("/w/w1/apps/a1/builds/new?snapshotId=src1"); const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "预览冻结输入" }));
    await screen.findByRole("button", { name: "确认创建构建" });
    expect(screen.getByText(/使用源码中的 Dockerfile，由 BuildKit 构建/)).toBeTruthy();
    expect(screen.getByText("Dockerfile / 上下文 / 阶段").nextElementSibling?.textContent).toBe("svc/Dockerfile · svc · prod");
  });
  it("构建详情按实际阶段显示识别结果，并给出 Railpack 失败的可操作说明", async () => {
    transport({ GetBuild: { build: { id: "b1", workspaceId: "w1", applicationId: "a1", state: "FAILED", stage: "PLANNING", errorCode: "RAILPACK_PLAN_FAILED", sourceSnapshotId: "src1", configRevision: 2n, policyRevision: 7n, config: { method: "RAILPACK", dockerfile: "", context: "." } } } });
    mount("/w/w1/apps/a1/builds/b1");
    expect((await screen.findByText(/Railpack 无法识别源码/)).textContent).toContain("RAILPACK_PLAN_FAILED");
    expect(screen.getByText("构建方式").nextElementSibling?.textContent).toBe("Railpack");
    expect(screen.getByText("Dockerfile / 上下文").nextElementSibling?.textContent).toBe("无 / .");
  });
  it("Dockerfile 构建详情展示 4 步流水线，失败阶段与 BUILD_EXEC_FAILED 指引一一对应", async () => {
    transport({ GetBuild: { build: { id: "b1", workspaceId: "w1", applicationId: "a1", state: "FAILED", stage: "BUILDING", errorCode: "BUILD_EXEC_FAILED", sourceSnapshotId: "src1", configRevision: 2n, policyRevision: 7n, config: { method: "DOCKERFILE", dockerfile: "Dockerfile", context: "." } } } });
    mount("/w/w1/apps/a1/builds/b1");
    const notice = (await screen.findByText(/镜像构建或推送失败/)).textContent ?? "";
    expect(notice).toContain("BUILD_EXEC_FAILED");
    expect(notice).toContain("构建日志");
    const pipeline = await screen.findByRole("list", { name: "构建流水线阶段" });
    expect(within(pipeline).getAllByRole("listitem")).toHaveLength(4);
    expect(within(pipeline).queryByText("识别源码")).toBeNull();
    expect(stageItem("PREPARING_SOURCE")?.getAttribute("data-status")).toBe("done");
    expect(stageItem("BUILDING")?.getAttribute("data-status")).toBe("failed");
    expect(stageItem("PUSHING")?.getAttribute("data-status")).toBe("pending");
    expect(stageItem("VERIFYING_ARTIFACT")?.getAttribute("data-status")).toBe("pending");
  });
  it("BUILDKIT_DISCONNECTED 提示解释断连原因并给出 OOMKilled 排查指引", async () => {
    transport({ GetBuild: { build: { id: "b1", workspaceId: "w1", applicationId: "a1", state: "FAILED", stage: "BUILDING", errorCode: "BUILDKIT_DISCONNECTED", sourceSnapshotId: "src1", configRevision: 2n, policyRevision: 7n, config: { method: "DOCKERFILE", dockerfile: "Dockerfile", context: "." } } } });
    mount("/w/w1/apps/a1/builds/b1");
    const notice = (await screen.findByText(/BuildKit 构建服务连接中断/)).textContent ?? "";
    expect(notice).toContain("BUILDKIT_DISCONNECTED");
    expect(notice).toContain("OOMKilled");
  });
  it("Railpack 构建详情保留含识别源码的 5 步流水线并推进到构建镜像", async () => {
    transport({ GetBuild: { build: { id: "b1", workspaceId: "w1", applicationId: "a1", state: "RUNNING", stage: "BUILDING", sourceSnapshotId: "src1", configRevision: 2n, policyRevision: 7n, config: { method: "RAILPACK", dockerfile: "", context: "." } } } });
    mount("/w/w1/apps/a1/builds/b1");
    const pipeline = await screen.findByRole("list", { name: "构建流水线阶段" });
    expect(within(pipeline).getAllByRole("listitem")).toHaveLength(5);
    expect(stageItem("PLANNING")?.getAttribute("data-status")).toBe("done");
    expect(stageItem("BUILDING")?.getAttribute("data-status")).toBe("running");
    expect(within(pipeline).getByText("识别源码")).toBeTruthy();
    expect(within(pipeline).getByText("构建镜像")).toBeTruthy();
  });
  it("取消的 Dockerfile 构建停在当前阶段为取消态且流水线不再转圈", async () => {
    transport({ GetBuild: { build: { id: "b1", workspaceId: "w1", applicationId: "a1", state: "CANCELED", stage: "BUILDING", sourceSnapshotId: "src1", configRevision: 2n, policyRevision: 7n, config: { method: "DOCKERFILE", dockerfile: "Dockerfile", context: "." } } } });
    mount("/w/w1/apps/a1/builds/b1");
    const pipeline = await screen.findByRole("list", { name: "构建流水线阶段" });
    expect(stageItem("BUILDING")?.getAttribute("data-status")).toBe("canceled");
    expect(stageItem("PREPARING_SOURCE")?.getAttribute("data-status")).toBe("done");
    // A canceled build must not keep any spinning loader inside the pipeline.
    expect(pipeline.querySelector(".animate-spin")).toBeNull();
  });
  it("构建配置的 Dockerfile 路径可以留空并原样保存，由受理时自动选择", async () => {
    transport({ GetBuildConfig: { config: { dockerfile: "", context: "." }, revision: 2n } });
    const save = vi.spyOn(platform.builds, "saveBuildConfig").mockResolvedValue(create(SaveBuildConfigResponseSchema, { revision: 3n }));
    mount("/w/w1/apps/a1/builds/settings"); const user = userEvent.setup();
    const dockerfile = (await screen.findByLabelText("Dockerfile 路径（可选）")) as HTMLInputElement;
    expect(dockerfile.value).toBe("");
    expect(screen.getByText(/没有则由 Railpack 识别源码构建/)).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "保存构建配置" }));
    await waitFor(() => expect(save).toHaveBeenCalled());
    expect(save.mock.calls[0][0]).toEqual(expect.objectContaining({ expectedRevision: 2n, config: expect.objectContaining({ dockerfile: "", context: "." }) }));
  });
  it("源码上传页的 Dockerfile 路径是可选项，默认留空", async () => {
    transport();
    mount("/w/w1/apps/a1/builds/source");
    const dockerfile = (await screen.findByLabelText("Dockerfile 相对路径（选填）")) as HTMLInputElement;
    expect(dockerfile.value).toBe("");
    expect(dockerfile.placeholder).toContain("留空时自动检测");
  });
  it("非源码应用直达构建页展示边界提示与返回概览入口", async () => {
    transport({
      GetApplication: { application: { id: "a-img", workspaceId: "w1", name: "img-app", deployMode: "IMAGE", capabilities } },
    });
    mount("/w/w1/apps/img-app/builds");
    expect(await screen.findByText("当前镜像直部署应用不使用源码构建")).toBeTruthy();
    expect(screen.getByRole("link", { name: "返回应用概览" })).toBeTruthy();
  });
  it("运行配置未确认时，新建构建默认关闭自动部署并提供配置跳转", async () => {
    transport({
      GetRuntimeConfig: { config: { revision: 0n, confirmed: false, type: "HTTP", port: 8080 } },
    });
    mount("/w/w1/apps/a1/builds/new");
    const toggle = await screen.findByRole("switch", { name: "构建成功后尝试自动部署" });
    await waitFor(() => expect(toggle.getAttribute("data-state")).toBe("unchecked"));
    expect(screen.getByRole("link", { name: /前往运行配置确认/ })).toBeTruthy();
  });
});

describe("构建错误码文案", () => {
  it("补齐产物、源码与执行错误码的完整中文说明并保留 Railpack 原文与未知码回退", () => {
    expect(buildErrorText("BUILD_EXEC_FAILED")).toBe("镜像构建或推送失败（BUILD_EXEC_FAILED）：请查看下方构建日志定位具体报错步骤");
    expect(buildErrorText("BUILDKIT_DISCONNECTED")).toBe("BuildKit 构建服务连接中断（BUILDKIT_DISCONNECTED）：构建守护进程可能因内存不足（OOMKilled）或重启而中止，请查看下方构建日志并检查构建节点资源与 BuildKit 状态");
    expect(buildErrorText("ARTIFACT_METADATA_MISSING")).toBe("构建产物摘要缺失（ARTIFACT_METADATA_MISSING）：构建已结束但未生成可信镜像摘要，请查看构建日志后重试");
    expect(buildErrorText("ARTIFACT_VERIFICATION_FAILED")).toBe("镜像产物校验失败（ARTIFACT_VERIFICATION_FAILED）：推送后的镜像仓库、摘要或目标架构与预期不符，请检查仓库配置后重试");
    expect(buildErrorText("SOURCE_EXPIRED")).toBe("源码快照已过期（SOURCE_EXPIRED）：请重新上传源码后再创建构建");
    expect(buildErrorText("EXECUTION_FAILED")).toBe("构建执行异常中止（EXECUTION_FAILED）：请查看下方构建日志后重试");
    expect(buildErrorText("RAILPACK_PLAN_FAILED")).toBe("Railpack 无法识别源码（RAILPACK_PLAN_FAILED）：请查看构建日志中的原因，补充必要文件或在源码中加入 Dockerfile");
    expect(buildErrorText("RAILPACK_PLAN_TRANSIENT")).toBe("Railpack 识别时遇到暂时性网络故障（RAILPACK_PLAN_TRANSIENT）：可稍后重试");
    expect(buildErrorText("RAILPACK_UNAVAILABLE")).toBe("构建节点未配置 Railpack（RAILPACK_UNAVAILABLE）：请在源码中加入 Dockerfile，或联系全局管理员");
    expect(buildErrorText("SOME_FUTURE_CODE")).toBe("SOME_FUTURE_CODE");
  });
});

describe("直接镜像部署与 Git 自动部署", () => {
  it("直接镜像部署切到「直接部署镜像」后提交空 artifactId 与 imageRef，确认前不发送部署", async () => {
    transport();
    vi.spyOn(platform.inventory, "resolveExecution").mockResolvedValue(create(ResolveExecutionResponseSchema, { summary: { policyRevision: 8n, ready: true } }));
    const preview = vi.spyOn(platform.deployments, "previewDeployment").mockResolvedValue(create(PreviewDeploymentResponseSchema, { imageRef: "nginx:alpine", platform: "linux/amd64", runtimeConfigRevision: 5n, tlsStatus: "PENDING" }));
    const deploy = vi.spyOn(platform.deployments, "createDeployment").mockRejectedValue(new Error("暂时断线"));
    // deploy must be a non-numeric string: TanStack JSON-parses search values and
    // deploySearch drops non-string payloads, so "1" would never open the dialog.
    mount("/w/w1/apps/a1/deployments?deploy=open"); const user = userEvent.setup();
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("tab", { name: "直接部署镜像" }));
    await user.type(within(dialog).getByLabelText("镜像引用"), "nginx:alpine");
    expect(within(dialog).getByRole("button", { name: "确认部署此版本" })).toHaveProperty("disabled", true);
    await user.click(within(dialog).getByRole("button", { name: "检查部署更改" }));
    expect(await within(dialog).findByText("nginx:alpine")).toBeTruthy();
    expect(within(dialog).getByText("直接镜像")).toBeTruthy();
    expect(preview.mock.calls[0][0]).toEqual(expect.objectContaining({ artifactId: "", imageRef: "nginx:alpine", registryId: "", runtimeConfigRevision: 5n, expectedPolicyRevision: 8n }));
    expect(deploy).not.toHaveBeenCalled();
    await user.click(within(dialog).getByRole("button", { name: "确认部署此版本" }));
    await waitFor(() => expect(deploy).toHaveBeenCalled());
    expect(deploy.mock.calls[0][0]).toEqual(expect.objectContaining({ artifactId: "", imageRef: "nginx:alpine", registryId: "", expected: { generation: 3n, servingReleaseId: "release-old", configRevision: 5n }, idempotencyKey: expect.any(String) }));
  });
  it("直接镜像部署可填私有仓库 ID 并随预检与部署提交", async () => {
    transport();
    vi.spyOn(platform.inventory, "resolveExecution").mockResolvedValue(create(ResolveExecutionResponseSchema, { summary: { policyRevision: 8n, ready: true } }));
    const preview = vi.spyOn(platform.deployments, "previewDeployment").mockResolvedValue(create(PreviewDeploymentResponseSchema, { imageRef: "ghcr.io/org/app:v1.2.3", platform: "linux/amd64", runtimeConfigRevision: 5n }));
    const deploy = vi.spyOn(platform.deployments, "createDeployment").mockRejectedValue(new Error("暂时断线"));
    mount("/w/w1/apps/a1/deployments?deploy=open"); const user = userEvent.setup();
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("tab", { name: "直接部署镜像" }));
    await user.type(within(dialog).getByLabelText("镜像引用"), "ghcr.io/org/app:v1.2.3");
    await user.type(within(dialog).getByLabelText("私有镜像仓库 ID（可选）"), "reg-1");
    await user.click(within(dialog).getByRole("button", { name: "检查部署更改" }));
    await within(dialog).findByText("ghcr.io/org/app:v1.2.3");
    expect(preview.mock.calls[0][0]).toEqual(expect.objectContaining({ imageRef: "ghcr.io/org/app:v1.2.3", registryId: "reg-1", artifactId: "" }));
    await user.click(within(dialog).getByRole("button", { name: "确认部署此版本" }));
    await waitFor(() => expect(deploy).toHaveBeenCalled());
    expect(deploy.mock.calls[0][0]).toEqual(expect.objectContaining({ imageRef: "ghcr.io/org/app:v1.2.3", registryId: "reg-1", artifactId: "" }));
  });
  it("发布记录对直接镜像发布展示镜像引用与「直接镜像」标签", async () => {
    transport({ ListDeployments: { deployments: [{ operation: { id: "op1", state: "SUCCEEDED", action: "DEPLOY", createdAt: "2025-01-01T00:00:00Z" }, release: { id: "r-img", workspaceId: "w1", applicationId: "a1", runtimeConfigRevision: 5n, artifact: { imageRef: "ghcr.io/org/app:v1.2.3" } } }] } });
    mount("/w/w1/apps/a1/deployments/releases");
    expect(await screen.findByText("ghcr.io/org/app:v1.2.3")).toBeTruthy();
    expect(screen.getByText("直接镜像")).toBeTruthy();
    expect(screen.queryByText("无镜像摘要")).toBeNull();
  });
  it("构建记录为 Git 构建展示 GIT 徽标、分支与短提交 SHA", async () => {
    transport({ ListBuilds: { builds: [{ id: "b-git", workspaceId: "w1", applicationId: "a1", state: "SUCCEEDED", sourceType: "GIT", gitRepoUrl: "https://github.com/org/repo.git", gitBranch: "main", gitCommitSha: "deadbeef1234567890", configRevision: 2n, policyRevision: 7n }], nextCursor: "" } });
    mount("/w/w1/apps/a1/builds");
    expect(await screen.findByText("GIT")).toBeTruthy();
    expect(screen.getByText("main")).toBeTruthy();
    expect(screen.getByText("deadbee")).toBeTruthy();
  });
  it("Git 仓库配置保存仓库/分支/令牌，一次性展示 Webhook 密钥，支持轮换与从 Git 构建", async () => {
    const webhookUrl = "https://yumme.example.com/webhooks/git/wt-abc";
    const gitSource = { workspaceId: "w1", applicationId: "a1", repoUrl: "https://github.com/org/repo.git", branch: "main", authType: "NONE", username: "", hasToken: false, autoDeploy: true, webhookEnabled: true, webhookUrl, lastCommitSha: "abc1234567890" };
    const unary = transport({
      GetGitSource: { source: gitSource },
      ListBuildSecrets: { secrets: [] },
      SaveGitSource: { source: gitSource, webhookSecret: "whsec-one-time" },
      RotateWebhookSecret: { source: gitSource, webhookSecret: "whsec-rotated" },
      TriggerGitBuild: { build: { id: "b-git", workspaceId: "w1", applicationId: "a1", state: "PENDING", sourceType: "GIT", gitBranch: "main", gitCommitSha: "abcdef123456" } },
    });
    mount("/w/w1/apps/a1/builds/settings"); const user = userEvent.setup();
    await user.click(await screen.findByRole("tab", { name: "Git 仓库与自动部署" }));
    const repoInput = (await screen.findByLabelText("仓库地址")) as HTMLInputElement;
    expect(repoInput.value).toBe("https://github.com/org/repo.git");
    expect(screen.getByText("Webhook 回调地址")).toBeTruthy();
    // Switch to token auth and save repo/branch/token; the token must reach the save request.
    await user.click(screen.getByLabelText("认证方式"));
    await user.click(await screen.findByRole("option", { name: "访问令牌" }));
    await user.type(screen.getByLabelText("用户名"), "git");
    await user.type(screen.getByLabelText("访问令牌（只写）"), "tok-123");
    const branchInput = screen.getByLabelText("分支") as HTMLInputElement;
    await user.clear(branchInput);
    await user.type(branchInput, "dev");
    await user.click(screen.getByRole("button", { name: "保存 Git 配置" }));
    const saveCall = unary.mock.calls.find(([method]) => method.name === "SaveGitSource");
    expect(saveCall?.[4]).toEqual(expect.objectContaining({ repoUrl: "https://github.com/org/repo.git", branch: "dev", authType: "TOKEN", username: "git", token: "tok-123", autoDeploy: true, webhookEnabled: true }));
    // The webhook secret is shown exactly once together with the callback URL.
    expect(await screen.findByText("whsec-one-time")).toBeTruthy();
    expect((await screen.findAllByText(webhookUrl)).length).toBeGreaterThan(0);
    // Rotating issues a fresh one-time secret through RotateWebhookSecret.
    await user.click(screen.getByRole("button", { name: "轮换 Webhook 密钥" }));
    expect(await screen.findByText("whsec-rotated")).toBeTruthy();
    expect(unary.mock.calls.some(([method]) => method.name === "RotateWebhookSecret")).toBe(true);
    // Manual git build pins the configured branch and a confirmed runtime revision.
    await user.click(screen.getByRole("button", { name: "从 Git 构建" }));
    const buildCall = unary.mock.calls.find(([method]) => method.name === "TriggerGitBuild");
    expect(buildCall?.[4]).toEqual(expect.objectContaining({ workspaceId: "w1", applicationId: "a1", branch: "main", commitSha: "abc1234567890", autoDeploy: true, runtimeConfigRevision: 5n, expectedPolicyRevision: 7n, idempotencyKey: expect.any(String) }));
    expect(await screen.findByText("构建详情")).toBeTruthy();
  });
  it("无 Git 配置时展示空表单，缺少令牌时阻止保存", async () => {
    const unary = transport({ GetGitSource: {}, ListBuildSecrets: { secrets: [] } });
    mount("/w/w1/apps/a1/builds/settings"); const user = userEvent.setup();
    await user.click(await screen.findByRole("tab", { name: "Git 仓库与自动部署" }));
    const repoInput = (await screen.findByLabelText("仓库地址")) as HTMLInputElement;
    expect(repoInput.value).toBe("");
    expect(screen.queryByText("Webhook 回调地址")).toBeNull();
    await user.type(repoInput, "https://github.com/org/new.git");
    await user.click(screen.getByLabelText("认证方式"));
    await user.click(await screen.findByRole("option", { name: "访问令牌" }));
    await user.click(screen.getByRole("button", { name: "保存 Git 配置" }));
    expect((await screen.findByRole("alert")).textContent).toContain("访问令牌认证需要填写令牌");
    expect(unary.mock.calls.some(([method]) => method.name === "SaveGitSource")).toBe(false);
  });
  it("无构建密钥时禁用添加密钥引用并引导前往密钥页签，不暴露原始密钥 ID 输入", async () => {
    transport({ ListBuildSecrets: { secrets: [] } });
    mount("/w/w1/apps/a1/builds/settings"); const user = userEvent.setup();
    const addBtn = await screen.findByRole("button", { name: "添加密钥引用" });
    expect((addBtn as HTMLButtonElement).disabled).toBe(true);
    expect(screen.queryByPlaceholderText("密钥 ID")).toBeNull();
    await user.click(screen.getByRole("button", { name: "前往创建构建密钥" }));
    expect(await screen.findByRole("heading", { name: "本应用构建密钥" })).toBeTruthy();
  });

  it("直接部署镜像输入框在失焦为空或含空格时立即显示中文纠偏提示", async () => {
    transport();
    mount("/w/w1/apps/a1/deployments?deploy=open");
    const user = userEvent.setup();
    const dialog = await screen.findByRole("dialog");
    await user.click(within(dialog).getByRole("tab", { name: "直接部署镜像" }));
    const imageInput = within(dialog).getByLabelText("镜像引用");
    await user.click(imageInput);
    await user.tab();
    expect((await within(dialog).findByRole("alert")).textContent).toContain("请填写要部署的镜像引用");
    expect(imageInput.getAttribute("aria-invalid")).toBe("true");
    await user.type(imageInput, "nginx alpine");
    expect((await within(dialog).findByRole("alert")).textContent).toContain("镜像引用不能包含空格");
    await user.clear(imageInput);
    await user.type(imageInput, "nginx:alpine");
    expect(within(dialog).queryByRole("alert")).toBeNull();
  });

  it("部署弹窗移除手动输入产物 ID，无构建时给出构建引导并支持展示 Git 分支与镜像版本", async () => {
    transport({ ListBuilds: { builds: [], nextCursor: "" } });
    mount("/w/w1/apps/a1/deployments?deploy=open");
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).queryByRole("button", { name: "手动输入产物 ID" })).toBeNull();
    expect(within(dialog).queryByPlaceholderText("输入本应用成功构建的 Artifact ID")).toBeNull();
    expect(await within(dialog).findByText(/当前应用暂无通过校验的构建产物/)).toBeTruthy();
    expect(within(dialog).getByRole("link", { name: /前往构建源码/ })).toBeTruthy();
  });

  it("部署弹窗下拉与预检展示 Git 分支/提交和镜像版本，深链旧构建经 GetBuild 补全", async () => {
    transport({
      ListBuilds: {
        builds: [
          {
            id: "12",
            workspaceId: "w1",
            applicationId: "a1",
            state: "SUCCEEDED",
            sourceType: "GIT",
            gitBranch: "main",
            gitCommitSha: "3e1e042abcdef1234",
            createdAt: new Date().toISOString(),
            artifact: {
              id: "12",
              repository: "registry.example.com/a1",
              tag: "main-3e1e042-b12",
              digest: "sha256:11111111111111112222222222222222",
              platform: "linux/amd64",
              state: "VERIFIED",
            },
          },
        ],
        nextCursor: "",
      },
      GetBuild: {
        build: {
          id: "2",
          workspaceId: "w1",
          applicationId: "a1",
          state: "SUCCEEDED",
          sourceType: "SNAPSHOT",
          gitBranch: "release/v1",
          gitCommitSha: "abcdef0123456789",
          createdAt: new Date().toISOString(),
          artifact: {
            id: "2",
            repository: "registry.example.com/a1",
            tag: "release-v1-abcdef0-b2",
            digest: "sha256:aaaaaaaaaaaaaaaabbbbbbbbbbbbbbbb",
            platform: "linux/amd64",
            state: "VERIFIED",
          },
        },
      },
    });
    const preview = vi.spyOn(platform.deployments, "previewDeployment").mockResolvedValue(
      create(PreviewDeploymentResponseSchema, {
        artifactDigest: "sha256:aaaaaaaaaaaaaaaabbbbbbbbbbbbbbbb",
        artifactTag: "release-v1-abcdef0-b2",
        gitBranch: "release/v1",
        gitCommitSha: "abcdef0123456789",
        platform: "linux/amd64",
        runtimeConfigRevision: 5n,
        tlsStatus: "PENDING",
      }),
    );
    mount("/w/w1/apps/a1/deployments/releases?artifactId=2");
    const user = userEvent.setup();
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).queryByRole("button", { name: "手动输入产物 ID" })).toBeNull();
    expect(await within(dialog).findByText(/构建 #2 · release\/v1@abcdef0/)).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "检查部署更改" }));
    expect(await within(dialog).findByText("release-v1-abcdef0-b2")).toBeTruthy();
    expect(within(dialog).getByText("release/v1")).toBeTruthy();
    expect(within(dialog).getByText("abcdef0")).toBeTruthy();

    // Closing and reopening without artifactId resets to the newest verified build (#12) instead of keeping stale #2.
    await user.click(within(dialog).getByRole("button", { name: "取消" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    await user.click(screen.getByRole("button", { name: "部署新版本" }));
    const reopened = await screen.findByRole("dialog");
    expect(await within(reopened).findByText(/构建 #12 · main@3e1e042/)).toBeTruthy();
    await user.click(within(reopened).getByRole("button", { name: "检查部署更改" }));
    await waitFor(() => expect(preview.mock.calls.at(-1)?.[0]?.artifactId).toBe("12"));
  });

  it("发布记录与发布详情展示构建镜像版本、Git 分支与短提交", async () => {
    const release = {
      id: "r-git",
      workspaceId: "w1",
      applicationId: "a1",
      runtimeConfigRevision: 5n,
      placement: { clusterId: "c1", policyRevision: 7n, runtimeType: "HTTP" },
      artifact: {
        id: "12",
        repository: "registry.example.com/a1",
        tag: "main-3e1e042-b12",
        gitBranch: "main",
        gitCommitSha: "3e1e042abcdef1234",
        digest: "sha256:11111111111111112222222222222222",
        platform: "linux/amd64",
      },
    };
    transport({
      ListDeployments: {
        deployments: [{ operation: { id: "op-git", state: "SUCCEEDED", action: "DEPLOY", createdAt: "2025-01-01T00:00:00Z" }, release }],
      },
      GetDeployment: {
        deployment: { operation: { id: "op-git", releaseId: "r-git", state: "SUCCEEDED", action: "DEPLOY", createdAt: "2025-01-01T00:00:00Z" }, release },
      },
    });
    mount("/w/w1/apps/a1/deployments/releases");
    expect(await screen.findByText("main-3e1e042-b12")).toBeTruthy();
    expect(screen.getByText("main")).toBeTruthy();
    expect(screen.getByText("3e1e042")).toBeTruthy();
    cleanup();
    mount("/w/w1/apps/a1/deployments/op-git");
    expect(await screen.findByText("main-3e1e042-b12")).toBeTruthy();
    expect(screen.getByText("main")).toBeTruthy();
    expect(screen.getByText("3e1e042")).toBeTruthy();
    expect(screen.queryByRole("region", { name: "Pre-deploy Hook" })).toBeNull();
  });

  it("发布详情页在配置 Pre-deploy Hook 时展示成功/失败状态与日志", async () => {
    const release = {
      id: "r-hook",
      workspaceId: "w1",
      applicationId: "a1",
      runtimeConfigRevision: 5n,
      placement: { clusterId: "c1", policyRevision: 7n, runtimeType: "HTTP" },
      artifact: {
        id: "12",
        repository: "registry.example.com/a1",
        digest: "sha256:11111111111111112222222222222222",
        platform: "linux/amd64",
      },
    };
    const encoder = new TextEncoder();
    // Success case.
    transport({
      GetDeployment: {
        deployment: {
          operation: {
            id: "op-hook-ok",
            releaseId: "r-hook",
            state: "SUCCEEDED",
            action: "DEPLOY",
            hookState: "SUCCEEDED",
            hookJobName: "yh-0123456789abcdef0123456789abcdef",
            hookJobUid: "job-uid-ok-1",
            createdAt: "2025-01-01T00:00:00Z",
          },
          release,
        },
      },
      GetDeploymentHookLogs: {
        content: encoder.encode("migration ok: 3 tables updated\n"),
        available: true,
        jobName: "yh-0123456789abcdef0123456789abcdef",
        jobUid: "job-uid-ok-1",
        podName: "yh-0123456789abcdef0123456789abcdef-pod1",
      },
    });
    mount("/w/w1/apps/a1/deployments/op-hook-ok");
    const hookOk = await screen.findByRole("region", { name: "Pre-deploy Hook" });
    expect(within(hookOk).getByText("执行成功")).toBeTruthy();
    expect(await within(hookOk).findByText(/migration ok: 3 tables updated/)).toBeTruthy();

    // Failure case.
    cleanup();
    transport({
      GetDeployment: {
        deployment: {
          operation: {
            id: "op-hook-fail",
            releaseId: "r-hook",
            state: "FAILED",
            action: "DEPLOY",
            errorCode: "PRE_DEPLOY_HOOK_FAILED",
            hookState: "FAILED",
            hookJobName: "yh-fedcba9876543210fedcba9876543210",
            hookJobUid: "job-uid-fail-1",
            createdAt: "2025-01-01T00:00:00Z",
          },
          release,
        },
      },
      GetDeploymentHookLogs: {
        content: encoder.encode("ERR: syntax error in migration\n"),
        available: true,
        jobName: "yh-fedcba9876543210fedcba9876543210",
        jobUid: "job-uid-fail-1",
        podName: "yh-fedcba9876543210fedcba9876543210-pod1",
      },
    });
    mount("/w/w1/apps/a1/deployments/op-hook-fail");
    const hookFail = await screen.findByRole("region", { name: "Pre-deploy Hook" });
    expect(within(hookFail).getByText("执行失败")).toBeTruthy();
    expect(within(hookFail).getByText(/钩子命令执行失败/)).toBeTruthy();
    expect(await within(hookFail).findByText(/ERR: syntax error in migration/)).toBeTruthy();

    // Error-only hook without job identity must render static hint and never issue a log RPC.
    cleanup();
    let hookLogCalls = 0;
    const unarySpy = transport({
      GetDeployment: {
        deployment: {
          operation: { id: "op-hook-noid", releaseId: "r-hook", state: "FAILED", action: "DEPLOY", errorCode: "PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN", createdAt: "2025-01-01T00:00:00Z" },
          release,
        },
      },
    });
    const origImpl = unarySpy.getMockImplementation()!;
    unarySpy.mockImplementation(async (method, signal, timeout, header, message) => {
      if (method.name === "GetDeploymentHookLogs") hookLogCalls += 1;
      return origImpl(method, signal, timeout, header, message);
    });
    mount("/w/w1/apps/a1/deployments/op-hook-noid");
    const hookNoId = await screen.findByRole("region", { name: "Pre-deploy Hook" });
    expect(within(hookNoId).getByText("暂无可读的 Hook Job 标识与日志。")).toBeTruthy();
    expect(hookLogCalls).toBe(0);

    // Without logs:read permission, no hook log request is emitted.
    cleanup();
    hookLogCalls = 0;
    const noLogsSpy = transport({
      GetApplication: {
        application: { id: "a1", workspaceId: "w1", name: "my-app", capabilities: ["application:read", "deployment:read"] },
      },
      GetDeployment: {
        deployment: {
          operation: { id: "op-hook-nologs", releaseId: "r-hook", state: "SUCCEEDED", action: "DEPLOY", hookState: "SUCCEEDED", hookJobName: "yh-0123", hookJobUid: "uid-1", createdAt: "2025-01-01T00:00:00Z" },
          release,
        },
      },
    });
    const origNoLogs = noLogsSpy.getMockImplementation()!;
    noLogsSpy.mockImplementation(async (method, signal, timeout, header, message) => {
      if (method.name === "GetDeploymentHookLogs") hookLogCalls += 1;
      return origNoLogs(method, signal, timeout, header, message);
    });
    mount("/w/w1/apps/a1/deployments/op-hook-nologs");
    const hookNoPerm = await screen.findByRole("region", { name: "Pre-deploy Hook" });
    expect(within(hookNoPerm).getByText(/没有日志读取权限/)).toBeTruthy();
    expect(hookLogCalls).toBe(0);
  });

  it("Pre-deploy Hook 在首次 ARMED 请求未返回时转终态会发出独立终态请求且不被迟到空响应覆盖", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    try {
      const release = {
        id: "r-hook-trans",
        workspaceId: "w1",
        applicationId: "a1",
        runtimeConfigRevision: 1n,
        placement: { clusterId: "c1", policyRevision: 1n, runtimeType: "HTTP" },
        artifact: { id: "12", repository: "registry.example.com/a1", digest: "sha256:11111111111111112222222222222222", platform: "linux/amd64" },
      };
      const encoder = new TextEncoder();
      let detailCalls = 0;
      let logCalls = 0;
      let releaseStaleFirstLog: (() => void) | undefined;
      const transSpy = transport();
      const origTrans = transSpy.getMockImplementation()!;
      transSpy.mockImplementation(async (method, signal, timeout, header, message) => {
        if (method.name === "GetDeployment") {
          detailCalls += 1;
          const terminal = detailCalls >= 2;
          return {
            stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(),
            message: create(method.output, {
              deployment: {
                operation: {
                  id: "op-hook-trans",
                  releaseId: "r-hook-trans",
                  state: terminal ? "SUCCEEDED" : "APPLYING",
                  action: "DEPLOY",
                  hookState: terminal ? "SUCCEEDED" : "ARMED",
                  hookJobName: "yh-trans0123456789abcdef01234567",
                  hookJobUid: "job-uid-trans-1",
                  createdAt: "2025-01-01T00:00:00Z",
                },
                release,
              },
            }),
          };
        }
        if (method.name === "GetDeploymentHookLogs") {
          logCalls += 1;
          if (logCalls === 1) {
            await new Promise<void>((resolve) => {
              releaseStaleFirstLog = resolve;
            });
            return {
              stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(),
              message: create(method.output, {
                available: false,
                unavailableReason: "stale-empty-response",
                jobName: "yh-trans0123456789abcdef01234567",
                jobUid: "job-uid-trans-1",
              }),
            };
          }
          return {
            stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(),
            message: create(method.output, {
              available: true,
              content: encoder.encode("final hook line\n"),
              jobName: "yh-trans0123456789abcdef01234567",
              jobUid: "job-uid-trans-1",
              podName: "yh-trans-pod",
            }),
          };
        }
        return origTrans(method, signal, timeout, header, message);
      });

      mount("/w/w1/apps/a1/deployments/op-hook-trans");
      const section = await screen.findByRole("region", { name: "Pre-deploy Hook" });
      expect(logCalls).toBe(1);
      expect(releaseStaleFirstLog).toBeDefined();

      // Transition detail to SUCCEEDED while the first ARMED log request is still in flight.
      await vi.advanceTimersByTimeAsync(4100);
      expect(logCalls).toBe(2);
      expect(await within(section).findByText(/final hook line/)).toBeTruthy();

      // Release the stale in-flight ARMED response; it must not overwrite the terminal trailing log.
      releaseStaleFirstLog!();
      await vi.advanceTimersByTimeAsync(50);
      expect(within(section).getByText(/final hook line/)).toBeTruthy();
      expect(within(section).queryByText("stale-empty-response")).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });
});
