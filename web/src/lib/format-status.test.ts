import { describe, expect, it } from "vitest";
import { entityInitial, formatBytes, shortValue, suggestSlug } from "./format";
import {
  auditActionLabel,
  buildStateMeta,
  deploymentStateMeta,
  runtimeStateMeta,
  snapshotStateMeta,
} from "./status";

describe("格式化与状态词典工具", () => {
  it("suggestSlug 规范化工作空间名称为合法 slug", () => {
    expect(suggestSlug("Core Apps 01")).toBe("core-apps-01");
    expect(suggestSlug("  123_Demo__Space!!  ")).toBe("ws-123-demo-space");
    expect(suggestSlug("纯中文名称")).toBe("");
    expect(suggestSlug("a".repeat(50)).length).toBeLessThanOrEqual(30);
  });

  it("formatBytes 与 shortValue 格式化字节和长标识", () => {
    expect(formatBytes(0)).toBe("0 B");
    expect(formatBytes(1024)).toBe("1.0 KiB");
    expect(formatBytes(1024n * 1024n * 2n)).toBe("2.00 MiB");
    expect(shortValue("abcdef1234567890", 6, 4)).toBe("abcdef…7890");
    expect(shortValue("short", 6, 4)).toBe("short");
    expect(entityInitial("demo")).toBe("D");
    expect(entityInitial("核心业务")).toBe("核");
  });

  it("状态词典为所有主状态提供中文标签与语义色阶，未知值原样回退", () => {
    expect(runtimeStateMeta("RUNNING")).toMatchObject({ label: "运行中", tone: "success" });
    expect(runtimeStateMeta("NOT_DEPLOYED")).toMatchObject({ label: "尚未部署", tone: "neutral" });
    expect(runtimeStateMeta("UNHEALTHY")).toMatchObject({ label: "运行异常", tone: "danger" });
    expect(buildStateMeta("RUNNING")).toMatchObject({ label: "构建中", tone: "info", pulse: true });
    expect(deploymentStateMeta("SUCCEEDED")).toMatchObject({ label: "操作成功", tone: "success" });
    expect(deploymentStateMeta("VERIFYING_INGRESS")).toMatchObject({ label: "VERIFYING_INGRESS", tone: "neutral" });
    expect(snapshotStateMeta("READY")).toMatchObject({ label: "可用", tone: "success" });
    expect(auditActionLabel("application.archive")).toBe("归档应用");
    expect(auditActionLabel("custom.unknown.action")).toBe("custom.unknown.action");
  });
});
