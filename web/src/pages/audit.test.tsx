import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "../components/ui/tooltip";
import { UserSchema } from "../gen/platform/v1/identity_pb";
import { platform } from "../lib/platform";
import { SessionContext } from "../lib/queries";
import { auditActionLabel, auditObjectTypeLabel, catalogCategoryLabel } from "../lib/status";
import { AuditEvents } from "./audit";

function renderAudit(cursor = "", onPage = vi.fn()) {
  const calls: Array<Record<string, unknown>> = [];
  vi.spyOn(platform.transport, "unary").mockImplementation(async (method, _signal, _timeout, _header, message) => {
    calls.push(message as unknown as Record<string, unknown>);
    return {
      stream: false,
      service: method.parent,
      method,
      header: new Headers(),
      trailer: new Headers(),
      message: create(method.output, {
        events: [
          {
            id: "1",
            workspaceId: "",
            applicationId: "",
            actorId: "101",
            actorUsername: "root",
            action: "catalog.template.disable",
            objectType: "catalog_template",
            objectId: "grafana",
            result: "SUCCESS",
            traceId: "trace-1234567890",
            createdAt: "2026-12-25T10:00:00Z",
            metadataJson: "",
          },
        ],
        nextCursor: "",
      } as never),
    };
  });
  const client = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
    },
  });
  const user = create(UserSchema, {
    id: "101",
    username: "root",
    status: "ACTIVE",
    instanceAdmin: true,
    authVersion: 1n,
  });
  render(
    <QueryClientProvider client={client}>
      <SessionContext.Provider value={user}>
        <TooltipProvider>
          <AuditEvents cursor={cursor} onPage={onPage} />
        </TooltipProvider>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
  return { calls, onPage };
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("audit status mappings", () => {
  it("maps previously unmapped backend audit actions and object types to Chinese", () => {
    expect(auditActionLabel("catalog.template.disable")).toBe("禁用模板");
    expect(auditActionLabel("application.backup.restore")).toBe("恢复数据库备份");
    expect(auditActionLabel("instance.environment.set_default")).toBe("设为默认运行环境");
    expect(auditActionLabel("instance.cluster.cert.rotate")).toBe("轮换集群证书");
    expect(auditActionLabel("deployment.promote")).toBe("跨环境/跨部署晋级");
    expect(auditActionLabel("application.runtime.pod_restart")).toBe("重建单个实例");
    expect(auditActionLabel("application.deployment.autodeploy.skip.branch")).toBe("跳过自动部署");
    expect(auditObjectTypeLabel("catalog_template")).toBe("应用模板");
    expect(auditObjectTypeLabel("runtime_pod")).toBe("运行实例");
    expect(auditObjectTypeLabel("database_backup")).toBe("数据库备份");
    expect(auditObjectTypeLabel("environment")).toBe("运行环境");
    expect(auditActionLabel("storage.target.create")).toBe("创建对象存储");
    expect(auditActionLabel("storage.target.update")).toBe("更新对象存储");
    expect(auditActionLabel("storage.target.delete")).toBe("删除对象存储");
    expect(auditActionLabel("storage.target.test")).toBe("测试对象存储");
    expect(auditObjectTypeLabel("storage_target")).toBe("对象存储");
  });

  it("unifies APP template category label with templates.tsx", () => {
    expect(catalogCategoryLabel("APP")).toBe("应用与观测");
  });
});

describe("AuditEvents", () => {
  // Heavy Radix-select interactions can exceed the 5s default when the full suite
  // runs in parallel; give this UI test an explicit budget to stay deterministic.
  it("renders Chinese action labels and passes filter params to listAuditEvents", { timeout: 20000 }, async () => {
    const user = userEvent.setup();
    const { calls, onPage } = renderAudit("cursor-prev");

    expect(await screen.findByText("禁用模板")).toBeTruthy();
    expect(screen.getByText("应用模板")).toBeTruthy();

    await user.type(screen.getByLabelText("按操作者筛选"), "root");
    await waitFor(() => {
      expect(onPage).toHaveBeenCalledWith("");
      expect(calls.at(-1)).toMatchObject({
        actor: "root",
        action: "",
        result: "",
        traceId: "",
      });
    });

    await user.type(screen.getByLabelText("按追踪 ID 筛选"), "trace-abc");
    await waitFor(() => {
      expect(calls.at(-1)).toMatchObject({
        actor: "root",
        traceId: "trace-abc",
      });
    });

    await user.click(screen.getByRole("combobox", { name: "按结果筛选" }));
    await user.click(await screen.findByRole("option", { name: "已拒绝（DENIED）" }));
    await waitFor(() => {
      expect(calls.at(-1)).toMatchObject({
        actor: "root",
        result: "DENIED",
        traceId: "trace-abc",
      });
    });

    await user.click(screen.getByRole("combobox", { name: "按结果筛选" }));
    await user.click(await screen.findByRole("option", { name: "目标不存在" }));
    await waitFor(() => {
      expect(onPage).toHaveBeenCalledWith("");
      expect(calls.at(-1)).toMatchObject({
        actor: "root",
        result: "NOT_FOUND",
        traceId: "trace-abc",
      });
    });

    await user.click(screen.getByRole("combobox", { name: "按操作筛选" }));
    await user.click(await screen.findByRole("option", { name: "禁用模板" }));
    await waitFor(() => {
      expect(calls.at(-1)).toMatchObject({
        actor: "root",
        action: "catalog.template.disable",
        result: "NOT_FOUND",
        traceId: "trace-abc",
      });
    });

    await user.click(screen.getByRole("button", { name: "清空筛选" }));
    await waitFor(() => {
      expect(calls.at(-1)).toMatchObject({
        actor: "",
        action: "",
        result: "",
        traceId: "",
      });
    });
  });
});
