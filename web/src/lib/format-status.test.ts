import { describe, expect, it, vi } from "vitest";
import { entityInitial, formatBytes, formatRelativeTime, shortValue, suggestSlug } from "./format";
import {
  auditActionLabel,
  auditResultMeta,
  buildStateMeta,
  deploymentStateMeta,
  hookErrorLabel,
  hookStateMeta,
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

  it("formatRelativeTime 支持仅对过去时间类字段钳制未来时钟偏移，不影响到期倒计时", () => {
    const base = Date.parse("2026-12-30T13:04:00Z");
    const nowSpy = vi.spyOn(Date, "now").mockReturnValue(base);
    try {
      const plus3s = new Date(base + 3_000).toISOString();
      const plus45s = new Date(base + 45_000).toISOString();
      const minus5s = new Date(base - 5_000).toISOString();
      const minus30s = new Date(base - 30_000).toISOString();
      const minus5m = new Date(base - 5 * 60_000).toISOString();

      // Past-only timestamps (e.g. worker last reported) clamp future skew to "刚刚".
      expect(formatRelativeTime(plus3s, { clampFuture: true })).toBe("刚刚");
      expect(formatRelativeTime(plus45s, { clampFuture: true })).toBe("刚刚");
      expect(formatRelativeTime(minus5s, { clampFuture: true })).toBe("刚刚");
      expect(formatRelativeTime(minus30s, { clampFuture: true })).toBe("30 秒前");
      expect(formatRelativeTime(minus5m, { clampFuture: true })).toBe("5 分钟前");

      // Default mode preserves genuine future countdown strings for expiry / next run.
      expect(formatRelativeTime(plus3s)).toBe("3 秒后");
      expect(formatRelativeTime(plus45s)).toBe("45 秒后");
      expect(formatRelativeTime(minus30s)).toBe("30 秒前");
      expect(formatRelativeTime(minus5m)).toBe("5 分钟前");
    } finally {
      nowSpy.mockRestore();
    }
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
    // Tunnel and historical audit result labels remain distinct and localized.
    expect(auditResultMeta("OK")).toMatchObject({ label: "成功（历史）", tone: "success" });
    expect(auditResultMeta("SUCCESS")).toMatchObject({ label: "成功", tone: "success" });
    expect(auditResultMeta("DISCONNECTED")).toMatchObject({ label: "已断开", tone: "neutral" });
    expect(auditResultMeta("CLOSED")).toMatchObject({ label: "已关闭", tone: "neutral" });
    expect(auditResultMeta("IDLE_TIMEOUT")).toMatchObject({ label: "空闲超时", tone: "warning" });
    expect(auditResultMeta("WORKER_OFFLINE")).toMatchObject({ label: "节点离线", tone: "warning" });
    expect(auditResultMeta("OPEN_FAILED")).toMatchObject({ label: "打开失败", tone: "danger" });
    expect(auditResultMeta("REAUTH_DENIED")).toMatchObject({ label: "重新鉴权拒绝", tone: "warning" });
    expect(auditResultMeta("DENIED_PORT")).toMatchObject({ label: "端口无效被拒", tone: "warning" });
    expect(auditResultMeta("DENIED_DEPLOYMENT")).toMatchObject({ label: "部署标识无效被拒", tone: "warning" });
    expect(auditResultMeta("DENIED_SCOPE")).toMatchObject({ label: "缺少权限范围被拒", tone: "warning" });
    expect(auditResultMeta("DENIED_CAPACITY")).toMatchObject({ label: "超出容量被拒", tone: "warning" });
    expect(auditResultMeta("DENIED_503")).toMatchObject({ label: "已拒绝（503）", tone: "warning" });
    expect(auditResultMeta("NOT_FOUND")).toMatchObject({ label: "目标不存在", tone: "warning" });
    expect(auditResultMeta("FORBIDDEN")).toMatchObject({ label: "节点拒绝访问", tone: "warning" });
    expect(auditResultMeta("UNAVAILABLE")).toMatchObject({ label: "节点不可用", tone: "warning" });
    expect(auditResultMeta("RESOURCE_EXHAUSTED")).toMatchObject({ label: "节点资源耗尽", tone: "warning" });
    expect(auditResultMeta("INVALID_ARGUMENT")).toMatchObject({ label: "参数无效", tone: "warning" });
    expect(auditResultMeta("DEADLINE_EXCEEDED")).toMatchObject({ label: "连接超时", tone: "warning" });
    expect(auditResultMeta("INTERNAL")).toMatchObject({ label: "节点内部错误", tone: "danger" });
    expect(auditResultMeta("CANCELED")).toMatchObject({ label: "已取消", tone: "neutral" });
    expect(auditResultMeta("INVALID")).toMatchObject({ label: "请求无效", tone: "warning" });
    expect(auditResultMeta("PROTOCOL_ERROR")).toMatchObject({ label: "协议错误", tone: "danger" });
    expect(auditResultMeta("OUT_OF_ORDER")).toMatchObject({ label: "消息乱序", tone: "danger" });
    expect(auditResultMeta("DIAL_FAILED")).toMatchObject({ label: "拨号失败", tone: "danger" });
    expect(auditResultMeta("RELAY_ERROR")).toMatchObject({ label: "中继错误", tone: "danger" });
    expect(auditResultMeta("INTEGRITY_ERROR")).toMatchObject({ label: "完整性校验失败", tone: "danger" });
    expect(auditResultMeta("ERROR")).toMatchObject({ label: "错误", tone: "danger" });
    expect(auditResultMeta("FAILED")).toMatchObject({ label: "失败", tone: "danger" });
    // Pre-deploy hook state and error code labels.
    expect(hookStateMeta("ARMED")).toMatchObject({ label: "待执行（已创建）", tone: "info" });
    expect(hookStateMeta("RUNNING")).toMatchObject({ label: "执行中", tone: "info" });
    expect(hookStateMeta("SUCCEEDED")).toMatchObject({ label: "执行成功", tone: "success" });
    expect(hookStateMeta("FAILED")).toMatchObject({ label: "执行失败", tone: "danger" });
    expect(hookErrorLabel("PRE_DEPLOY_HOOK_FAILED")).toContain("失败");
    expect(hookErrorLabel("PRE_DEPLOY_HOOK_TIMEOUT")).toContain("超时");
    expect(hookErrorLabel("PRE_DEPLOY_HOOK_OUTCOME_UNKNOWN")).toContain("未知");
  });
});
