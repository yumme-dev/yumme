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
import {
  CreateBackupResponseSchema,
  CreateRestoreResponseSchema,
  DeleteBackupResponseSchema,
  SaveBackupPolicyResponseSchema,
} from "../gen/platform/v1/backup_pb";

const capabilities = ["application:read", "deployment:read", "runtime:read", "runtime:write"];

const policyRecord = {
  id: "pol-1",
  workspaceId: "w1",
  applicationId: "a1",
  engine: "POSTGRES",
  enabled: true,
  cronExpr: "0 2 * * *",
  retentionCount: 7,
  nextRunAt: "2026-01-01T02:00:00Z",
  lastEvaluatedAt: "2025-12-31T02:00:00Z",
  revision: 11n,
  updatedAt: "2025-12-30T10:00:00Z",
};

function backupRecord(overrides: Record<string, unknown> = {}) {
  return {
    id: "bk-1",
    workspaceId: "w1",
    applicationId: "a1",
    policyId: "pol-1",
    triggerType: "SCHEDULED",
    engine: "POSTGRES",
    state: "SUCCEEDED",
    sizeBytes: 1048576n,
    sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
    errorMessage: "",
    downloadPath: "",
    createdAt: "2025-12-31T02:00:05Z",
    startedAt: "2025-12-31T02:00:06Z",
    finishedAt: "2025-12-31T02:01:00Z",
    ...overrides,
  };
}

function mount(path: string) {
  vi.spyOn(window, "scrollTo").mockImplementation(() => {});
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(sessionOptions.queryKey, create(GetSessionResponseSchema, { csrfToken: "csrf", user: { id: "u1", username: "user", status: "ACTIVE", authVersion: 1n } }));
  const instance = createRouter({ routeTree: router.options.routeTree, history: createMemoryHistory({ initialEntries: [path] }) });
  render(<QueryClientProvider client={client}><RouterProvider router={instance} /></QueryClientProvider>);
  return client;
}

const storageTargetsFixture = [
  { id: "builtin", name: "内置默认存储", provider: "BUILTIN", status: "ACTIVE", isBuiltin: true, encryptionMode: "OPTIONAL", accessKeyHint: "" },
  { id: "st-ext-req", name: "异地冷备桶", provider: "S3", status: "ACTIVE", isBuiltin: false, encryptionMode: "REQUIRED", accessKeyHint: "AKIA***" },
];

// Dynamic overrides win per RPC name; everything else falls back to defaults
// for the workspace/application shell plus the backup endpoints.
function transport(overrides?: (methodName: string) => Record<string, unknown> | undefined) {
  return vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values = overrides?.(method.name)
      ?? defaultDeploymentFixture(method.name)
      ?? (method.name === "GetWorkspace" ? { workspace: { id: "w1", slug: "w1", name: "空间", capabilities: ["workspace:read"] } }
        : method.name === "ListWorkspaces" ? { workspaces: [] }
        : method.name === "GetApplication" ? { application: { id: "a1", workspaceId: "w1", name: "my-app", deployMode: "TEMPLATE", capabilities } }
        : method.name === "GetBackupPolicy" ? { supported: true, engine: "POSTGRES", policy: policyRecord }
        : method.name === "ListAvailableStorageTargets" ? { targets: storageTargetsFixture }
        : method.name === "ListBackups" ? { backups: [], nextCursor: "" }
        : method.name === "ListRestores" ? { restores: [], nextCursor: "" }
        : {});
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
}

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

describe("数据库备份与恢复", () => {
  it("不支持的模板只显示原因说明，隐藏全部备份控件且不请求列表", async () => {
    const unary = transport((name) => (name === "GetBackupPolicy" ? { supported: false, engine: "", unsupportedReason: "模板未声明数据库备份能力" } : undefined));
    mount("/w/w1/apps/a1/backups");
    const notice = await screen.findByText(/当前应用不支持自动备份与恢复/);
    expect(notice.textContent).toContain("模板未声明数据库备份能力");
    expect(notice.textContent).toContain("PostgreSQL");
    expect(notice.textContent).not.toContain("控制面返回原因");
    expect(screen.getByRole("link", { name: "返回应用概览" })).toBeTruthy();
    expect(screen.queryByRole("region", { name: "定时备份策略" })).toBeNull();
    expect(screen.queryByRole("button", { name: "立即备份" })).toBeNull();
    expect(screen.queryByRole("button", { name: "保存策略" })).toBeNull();
    expect(unary.mock.calls.some(([method]) => method.name === "ListBackups")).toBe(false);
    expect(unary.mock.calls.some(([method]) => method.name === "ListRestores")).toBe(false);
  });

  it("定时策略卡片展示引擎与执行时间，保存时以 expectedRevision 提交开关、频率与保留份数", async () => {
    const unary = transport();
    mount("/w/w1/apps/a1/backups");
    expect(await screen.findByRole("region", { name: "定时备份策略" })).toBeTruthy();
    expect(screen.getByText("PostgreSQL")).toBeTruthy();
    expect(screen.getByText("下次执行")).toBeTruthy();
    expect(screen.getByText("上次检查")).toBeTruthy();
    const user = userEvent.setup();
    await user.click(screen.getByRole("switch", { name: "启用定时备份" }));
    const retention = screen.getByLabelText("保留份数") as HTMLInputElement;
    expect(retention.value).toBe("7");
    await user.clear(retention);
    await user.type(retention, "14");
    await user.click(screen.getByRole("button", { name: "保存策略" }));
    await waitFor(() => expect(unary.mock.calls.some(([method]) => method.name === "SaveBackupPolicy")).toBe(true));
    const saveCall = unary.mock.calls.find(([method]) => method.name === "SaveBackupPolicy");
    expect(saveCall?.[4]).toEqual(expect.objectContaining({
      workspaceId: "w1",
      applicationId: "a1",
      enabled: false,
      cronExpr: "0 2 * * *",
      retentionCount: 14,
      expectedRevision: 11n,
    }));
  });

  it("手动备份弹窗支持选择存储目标与加密开关，立即备份使用默认策略目标并刷新列表", async () => {
    const records = [backupRecord({ storageTargetName: "内置默认存储", isEncrypted: true })];
    transport((name) => (name === "ListBackups" ? { backups: records, nextCursor: "" } : undefined));
    const createBackup = vi.spyOn(platform.backups, "createBackup").mockImplementation(async () => {
      records.push(backupRecord({ id: "bk-2", triggerType: "MANUAL", state: "QUEUED", sizeBytes: 0n, sha256: "", downloadPath: "", finishedAt: "", storageTargetName: "内置默认存储", isEncrypted: false }));
      return create(CreateBackupResponseSchema, { backup: records[records.length - 1] });
    });
    mount("/w/w1/apps/a1/backups");
    const user = userEvent.setup();
    expect(await screen.findByText("bk-1")).toBeTruthy();
    expect(screen.getByText("已加密")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "指定目标备份" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("立即创建手动备份")).toBeTruthy();
    expect(within(dialog).getByLabelText("存储目标")).toBeTruthy();
    expect(within(dialog).getByRole("switch", { name: "加密备份文件" })).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "确认备份" }));
    expect(createBackup).toHaveBeenCalledWith(expect.objectContaining({ workspaceId: "w1", applicationId: "a1", storageTargetId: "builtin", encryptBackups: false }));
    expect(await screen.findByText("bk-2")).toBeTruthy();
    expect(screen.getAllByText("排队中").length).toBeGreaterThan(0);
    expect(screen.getByText("手动")).toBeTruthy();
    expect(screen.getByText("未加密")).toBeTruthy();
  });

  it("选择 REQUIRED 加密模式的存储目标时自动强制开启并禁用加密开关", async () => {
    transport((name) => (name === "GetBackupPolicy" ? { supported: true, engine: "POSTGRES", policy: { ...policyRecord, storageTargetId: "st-ext-req", encryptBackups: false } } : undefined));
    const save = vi.spyOn(platform.backups, "saveBackupPolicy").mockResolvedValue(
      create(SaveBackupPolicyResponseSchema, { policy: { ...policyRecord, storageTargetId: "st-ext-req", encryptBackups: true, revision: 12n } }),
    );
    mount("/w/w1/apps/a1/backups");
    await screen.findByRole("region", { name: "定时备份策略" });
    const encryptSwitch = screen.getByRole("switch", { name: "加密备份文件" });
    expect(encryptSwitch.getAttribute("aria-checked")).toBe("true");
    expect((encryptSwitch as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(/REQUIRED/)).toBeTruthy();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "保存策略" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(expect.objectContaining({
      storageTargetId: "st-ext-req",
      encryptBackups: true,
    })));
  });

  it("恢复必须输入完整应用名称，确认后才以 confirmation 提交 createRestore", async () => {
    transport((name) => (name === "ListBackups" ? { backups: [backupRecord({ downloadPath: "/api/transfer/backups/bk-1" })], nextCursor: "" } : undefined));
    const restore = vi.spyOn(platform.backups, "createRestore").mockResolvedValue(create(CreateRestoreResponseSchema, { restore: { id: "rs-1", workspaceId: "w1", applicationId: "a1", backupId: "bk-1", engine: "POSTGRES", state: "QUEUED" } }));
    mount("/w/w1/apps/a1/backups");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "恢复" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText(/恢复操作将清空并覆盖当前数据库中的数据，且不可撤销/)).toBeTruthy();
    expect(within(dialog).getByText("bk-1")).toBeTruthy();
    const confirm = within(dialog).getByRole("button", { name: "确认恢复" });
    expect(confirm).toHaveProperty("disabled", true);
    const input = within(dialog).getByLabelText("输入应用名称「my-app」以确认恢复") as HTMLInputElement;
    await user.type(input, "my-app-2");
    expect(confirm).toHaveProperty("disabled", true);
    expect(restore).not.toHaveBeenCalled();
    await user.clear(input);
    await user.type(input, "my-app");
    expect(confirm).toHaveProperty("disabled", false);
    await user.click(confirm);
    await waitFor(() => expect(restore).toHaveBeenCalledWith(expect.objectContaining({ workspaceId: "w1", applicationId: "a1", backupId: "bk-1", confirmation: "my-app" })));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("删除备份经过二次确认并刷新列表为空", async () => {
    const records = [backupRecord()];
    transport((name) => (name === "ListBackups" ? { backups: records, nextCursor: "" } : undefined));
    const remove = vi.spyOn(platform.backups, "deleteBackup").mockImplementation(async () => {
      records.length = 0;
      return create(DeleteBackupResponseSchema, {});
    });
    mount("/w/w1/apps/a1/backups");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "删除" }));
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "确认" }));
    expect(remove).toHaveBeenCalledWith(expect.objectContaining({ workspaceId: "w1", applicationId: "a1", backupId: "bk-1" }));
    expect(await screen.findByText("还没有备份记录")).toBeTruthy();
  });

  it("定时策略表单必填项失焦立即校验并展示字段级中文纠偏提示", async () => {
    transport();
    mount("/w/w1/apps/a1/backups");
    await screen.findByRole("region", { name: "定时备份策略" });
    const user = userEvent.setup();
    const cronInput = screen.getByLabelText("Cron 表达式") as HTMLInputElement;
    await user.clear(cronInput);
    await user.type(cronInput, "0 2 *");
    await user.tab();
    expect((await screen.findByText(/Cron 表达式必须为 5 段格式/)).getAttribute("role")).toBe("alert");
    expect(cronInput.getAttribute("aria-invalid")).toBe("true");
    await user.clear(cronInput);
    await user.type(cronInput, "0 2 * * *");
    expect(screen.queryByText(/Cron 表达式必须为 5 段格式/)).toBeNull();

    const retentionInput = screen.getByLabelText("保留份数") as HTMLInputElement;
    await user.clear(retentionInput);
    await user.type(retentionInput, "99");
    await user.tab();
    expect((await screen.findByText(/保留份数须在 1～90 之间/)).getAttribute("role")).toBe("alert");
    expect(retentionInput.getAttribute("aria-invalid")).toBe("true");
  });

  it("恢复弹窗应用名称失焦为空或不一致时立即提示原因与改法", async () => {
    transport((name) => (name === "ListBackups" ? { backups: [backupRecord()], nextCursor: "" } : undefined));
    mount("/w/w1/apps/a1/backups");
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "恢复" }));
    const dialog = screen.getByRole("dialog");
    const input = within(dialog).getByLabelText("输入应用名称「my-app」以确认恢复");
    await user.click(input);
    await user.tab();
    expect((await within(dialog).findByRole("alert")).textContent).toContain("请输入完整应用名称「my-app」以确认恢复");
    await user.type(input, "wrong");
    expect((await within(dialog).findByRole("alert")).textContent).toContain("不一致");
    await user.clear(input);
    await user.type(input, "my-app");
    expect(within(dialog).queryByRole("alert")).toBeNull();
  });

  it("修改定时备份策略未保存时离开触发确认弹窗", async () => {
    transport();
    mount("/w/w1/apps/a1/backups");
    await screen.findByRole("region", { name: "定时备份策略" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("switch", { name: "启用定时备份" }));
    await user.click(screen.getByRole("link", { name: "概览" }));
    const dialog = await screen.findByRole("dialog");
    expect(within(dialog).getByText("存在未保存的更改")).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "继续编辑" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByRole("region", { name: "定时备份策略" })).toBeTruthy();
  });

  it("无可用部署时展示提示并保留标题", async () => {
    transport((name) => (name === "ListApplicationDeployments" ? { deployments: [] } : undefined));
    mount("/w/w1/apps/a1/backups");
    expect(await screen.findByText("请先启用环境并选择部署。")).toBeTruthy();
    expect(screen.getByRole("heading", { name: "备份与恢复" })).toBeTruthy();
  });

  it("首次保存支持数据库的备份策略时携带 expectedRevision 0n", async () => {
    transport((name) => (name === "GetBackupPolicy" ? { supported: true, engine: "POSTGRES" } : undefined));
    const save = vi.spyOn(platform.backups, "saveBackupPolicy").mockResolvedValue(
      create(SaveBackupPolicyResponseSchema, { policy: { ...policyRecord, revision: 1n } }),
    );
    mount("/w/w1/apps/a1/backups");
    await screen.findByRole("region", { name: "定时备份策略" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "保存策略" }));
    await waitFor(() => expect(save).toHaveBeenCalledWith(expect.objectContaining({
      workspaceId: "w1",
      applicationId: "a1",
      deploymentId: "deployment-prod",
      expectedRevision: 0n,
    })));
  });
});
