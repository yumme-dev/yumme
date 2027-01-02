import { create } from "@bufbuild/protobuf";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  BeginTOTPSetupResponseSchema,
  ConfirmTOTPSetupResponseSchema,
  DisableTOTPResponseSchema,
} from "../gen/platform/v1/identity_pb";
import { platform } from "../lib/platform";
import { TooltipProvider } from "./ui/tooltip";
import { TotpSetupCard } from "./totp-setup";

const SAMPLE_SECRET_A = "JBSWY3DPEHPK3PXP";
const SAMPLE_URL_A = `otpauth://totp/Yumme:ops?secret=${SAMPLE_SECRET_A}&issuer=Yumme`;
const SAMPLE_SECRET_B = "NB2W45DFOIZA2345";
const SAMPLE_URL_B = `otpauth://totp/Yumme:ops?secret=${SAMPLE_SECRET_B}&issuer=Yumme`;

function countOccurrences(haystack: string, needle: string): number {
  if (!needle) return 0;
  return haystack.split(needle).length - 1;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("两步验证设置卡片（未开启）", () => {
  it("点击开启后仅展示一次 Base32 密钥与 otpauth 链接，提供本地 SVG 二维码与复制按钮，且无恢复码 UI", async () => {
    const begin = vi
      .spyOn(platform.identity, "beginTOTPSetup")
      .mockResolvedValueOnce(
        create(BeginTOTPSetupResponseSchema, {
          secret: SAMPLE_SECRET_A,
          otpauthUrl: SAMPLE_URL_A,
          expiresAt: "2026-02-01T00:00:00Z",
        }),
      )
      .mockResolvedValueOnce(
        create(BeginTOTPSetupResponseSchema, {
          secret: SAMPLE_SECRET_B,
          otpauthUrl: SAMPLE_URL_B,
          expiresAt: "2026-02-01T00:10:00Z",
        }),
      );
    render(
      <TooltipProvider>
        <TotpSetupCard enabled={false} username="ops" />
      </TooltipProvider>,
    );
    const card = screen.getByRole("region", { name: "两步验证" });
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined);
    await user.click(within(card).getByRole("button", { name: "开启两步验证" }));
    await waitFor(() => expect(begin).toHaveBeenCalledWith({}));

    // Base32 secret and otpauth URL must each appear exactly once in the rendered DOM.
    expect(within(card).getAllByText(SAMPLE_SECRET_A)).toHaveLength(1);
    expect(within(card).getAllByText(SAMPLE_URL_A)).toHaveLength(1);
    const fullText = card.textContent ?? "";
    expect(countOccurrences(fullText, SAMPLE_URL_A)).toBe(1);
    expect(countOccurrences(fullText.replace(SAMPLE_URL_A, ""), SAMPLE_SECRET_A)).toBe(1);

    // Inline offline SVG QR code with a single non-empty path and zero external <img> tags.
    const qrSvg = within(card).getByRole("img", { name: "两步验证二维码" });
    expect(qrSvg.tagName.toLowerCase()).toBe("svg");
    const pathNodes = qrSvg.querySelectorAll("path");
    expect(pathNodes).toHaveLength(1);
    const initialPath = pathNodes[0]!.getAttribute("d") ?? "";
    expect(initialPath.length).toBeGreaterThan(20);
    expect(pathNodes[0]!.getAttribute("fill")).toBe("currentColor");
    const viewBoxParts = (qrSvg.getAttribute("viewBox") ?? "").split(/\s+/).map(Number);
    expect(viewBoxParts).toHaveLength(4);
    expect(viewBoxParts[2]).toBeGreaterThanOrEqual(29);
    expect(card.querySelectorAll("img")).toHaveLength(0);

    // Copy buttons copy the full secret and otpauth URI without truncation.
    const copySecretBtn = within(card).getByRole("button", { name: "复制密钥" });
    const copyUrlBtn = within(card).getByRole("button", { name: "复制otpauth 链接" });
    await user.click(copySecretBtn);
    expect(writeText).toHaveBeenCalledWith(SAMPLE_SECRET_A);
    await user.click(copyUrlBtn);
    expect(writeText).toHaveBeenCalledWith(SAMPLE_URL_A);

    expect(within(card).getByText(/该绑定密钥将于.*过期/)).toBeTruthy();
    expect(within(card).getByText(/二维码在浏览器本地生成，密钥不会发送给第三方服务/)).toBeTruthy();
    // 负责人决策：TOTP 流程零恢复码 UI。
    expect(screen.queryByText(/恢复代码/)).toBeNull();
    expect(screen.queryByText(/恢复码/)).toBeNull();
    expect(screen.queryByText(/recovery/i)).toBeNull();

    // Regenerating updates text values (still single occurrence each) and QR SVG path geometry.
    await user.click(within(card).getByRole("button", { name: "重新生成密钥" }));
    await waitFor(() => expect(begin).toHaveBeenCalledTimes(2));
    expect(within(card).getAllByText(SAMPLE_SECRET_B)).toHaveLength(1);
    expect(within(card).getAllByText(SAMPLE_URL_B)).toHaveLength(1);
    const updatedPath = within(card).getByRole("img", { name: "两步验证二维码" }).querySelector("path")?.getAttribute("d") ?? "";
    expect(updatedPath.length).toBeGreaterThan(20);
    expect(updatedPath).not.toBe(initialPath);
  });

  it("取消绑定后返回未开启空闲状态", async () => {
    vi.spyOn(platform.identity, "beginTOTPSetup").mockResolvedValue(
      create(BeginTOTPSetupResponseSchema, {
        secret: SAMPLE_SECRET_A,
        otpauthUrl: SAMPLE_URL_A,
        expiresAt: "2026-02-01T00:00:00Z",
      }),
    );
    render(
      <TooltipProvider>
        <TotpSetupCard enabled={false} username="ops" />
      </TooltipProvider>,
    );
    const card = screen.getByRole("region", { name: "两步验证" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "开启两步验证" }));
    expect(await within(card).findByRole("img", { name: "两步验证二维码" })).toBeTruthy();

    await user.click(within(card).getByRole("button", { name: "取消" }));
    expect(within(card).queryByRole("img", { name: "两步验证二维码" })).toBeNull();
    expect(within(card).getByRole("button", { name: "开启两步验证" })).toBeTruthy();
  });

  it("验证码失焦即校验 6 位数字，无效输入出现 role=alert 与红框", async () => {
    vi.spyOn(platform.identity, "beginTOTPSetup").mockResolvedValue(
      create(BeginTOTPSetupResponseSchema, {
        secret: SAMPLE_SECRET_A,
        otpauthUrl: SAMPLE_URL_A,
        expiresAt: "2026-02-01T00:00:00Z",
      }),
    );
    render(
      <TooltipProvider>
        <TotpSetupCard enabled={false} username="ops" />
      </TooltipProvider>,
    );
    const card = screen.getByRole("region", { name: "两步验证" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "开启两步验证" }));
    await within(card).findByText(SAMPLE_SECRET_A);
    const codeInput = within(card).getByLabelText("验证码") as HTMLInputElement;

    await user.click(codeInput);
    await user.tab();
    expect(await within(card).findByText("请输入验证器应用当前显示的 6 位数字验证码。")).toBeTruthy();
    expect(codeInput.getAttribute("aria-invalid")).toBe("true");

    await user.type(codeInput, "12ab");
    expect((await within(card).findByText("验证码必须为 6 位数字，请核对验证器应用后重新输入。")).getAttribute("role")).toBe("alert");
    expect(codeInput.getAttribute("aria-invalid")).toBe("true");
    // 非数字字符被即时过滤。
    expect(codeInput.value).toBe("12");
  });

  it("输入有效验证码确认开启，成功后回调 onChanged 并复位 UI", async () => {
    vi.spyOn(platform.identity, "beginTOTPSetup").mockResolvedValue(
      create(BeginTOTPSetupResponseSchema, {
        secret: SAMPLE_SECRET_A,
        otpauthUrl: SAMPLE_URL_A,
        expiresAt: "2026-02-01T00:00:00Z",
      }),
    );
    const confirm = vi.spyOn(platform.identity, "confirmTOTPSetup").mockResolvedValue(
      create(ConfirmTOTPSetupResponseSchema, { user: { id: "u1", username: "ops", status: "ACTIVE", authVersion: 2n } }),
    );
    const onChanged = vi.fn();
    render(
      <TooltipProvider>
        <TotpSetupCard enabled={false} username="ops" onChanged={onChanged} />
      </TooltipProvider>,
    );
    const card = screen.getByRole("region", { name: "两步验证" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "开启两步验证" }));
    await within(card).findByText(SAMPLE_SECRET_A);
    await user.type(within(card).getByLabelText("验证码"), "123456");
    await user.click(within(card).getByRole("button", { name: "确认开启" }));
    await waitFor(() => expect(confirm).toHaveBeenCalledWith({ code: "123456" }));
    await waitFor(() => expect(onChanged).toHaveBeenCalledTimes(1));
    expect(within(card).getByRole("button", { name: "开启两步验证" })).toBeTruthy();
    expect(within(card).queryByLabelText("验证码")).toBeNull();
  });

  it("确认失败时展示错误提示且不触发 onChanged", async () => {
    vi.spyOn(platform.identity, "beginTOTPSetup").mockResolvedValue(
      create(BeginTOTPSetupResponseSchema, {
        secret: SAMPLE_SECRET_A,
        otpauthUrl: SAMPLE_URL_A,
        expiresAt: "2026-02-01T00:00:00Z",
      }),
    );
    vi.spyOn(platform.identity, "confirmTOTPSetup").mockRejectedValue(new Error("验证码不正确或已过期"));
    const onChanged = vi.fn();
    render(
      <TooltipProvider>
        <TotpSetupCard enabled={false} username="ops" onChanged={onChanged} />
      </TooltipProvider>,
    );
    const card = screen.getByRole("region", { name: "两步验证" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "开启两步验证" }));
    await within(card).findByText(SAMPLE_SECRET_A);
    await user.type(within(card).getByLabelText("验证码"), "999999");
    await user.click(within(card).getByRole("button", { name: "确认开启" }));
    expect(await within(card).findByText("验证码不正确或已过期")).toBeTruthy();
    expect(onChanged).not.toHaveBeenCalled();
    expect(within(card).getByLabelText("验证码")).toBeTruthy();
    expect(within(card).queryByText(/窄屏位于上方/)).toBeNull();
    expect(within(card).getByText(/使用验证器应用扫描二维码/)).toBeTruthy();
  });
});

describe("两步验证设置卡片（已开启）", () => {
  it("展示已开启徽标、管理员重置与 CLI 兜底说明，且无恢复码 UI", () => {
    render(
      <TooltipProvider>
        <TotpSetupCard enabled username="ops" />
      </TooltipProvider>,
    );
    const card = screen.getByRole("region", { name: "两步验证" });
    expect(within(card).getByText("已开启两步验证")).toBeTruthy();
    expect(within(card).getByText(/全局管理 → 用户/)).toBeTruthy();
    expect(within(card).getByText(/yumme-server admin reset-totp/)).toBeTruthy();
    expect(screen.queryByText(/恢复代码/)).toBeNull();
    expect(screen.queryByText(/恢复码/)).toBeNull();
    expect(screen.queryByText(/recovery/i)).toBeNull();
  });

  it("关闭两步验证需当前密码，失焦为空即报错，确认后携带密码提交并回调", async () => {
    const disable = vi.spyOn(platform.identity, "disableTOTP").mockResolvedValue(
      create(DisableTOTPResponseSchema, { user: { id: "u1", username: "ops", status: "ACTIVE", authVersion: 3n } }),
    );
    const onChanged = vi.fn();
    render(
      <TooltipProvider>
        <TotpSetupCard enabled username="ops" onChanged={onChanged} />
      </TooltipProvider>,
    );
    const card = screen.getByRole("region", { name: "两步验证" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "关闭两步验证" }));
    const dialog = screen.getByRole("dialog");
    const passwordInput = within(dialog).getByLabelText("当前密码") as HTMLInputElement;
    await user.click(passwordInput);
    await user.tab();
    expect(await within(dialog).findByText("请输入当前登录密码，用于确认关闭两步验证。")).toBeTruthy();
    expect((await within(dialog).findByText("请输入当前登录密码，用于确认关闭两步验证。")).getAttribute("role")).toBe("alert");
    expect(passwordInput.getAttribute("aria-invalid")).toBe("true");

    await user.type(passwordInput, "hunter2boss");
    await user.click(within(dialog).getByRole("button", { name: "确认关闭" }));
    await waitFor(() => expect(disable).toHaveBeenCalledWith({ password: "hunter2boss" }));
    await waitFor(() => {
      expect(onChanged).toHaveBeenCalledTimes(1);
      expect(screen.queryByRole("dialog")).toBeNull();
    });
  });

  it("密码错误时关闭失败，弹窗内展示错误并保持打开", async () => {
    vi.spyOn(platform.identity, "disableTOTP").mockRejectedValue(new Error("密码不正确"));
    const onChanged = vi.fn();
    render(<TotpSetupCard enabled username="ops" onChanged={onChanged} />);
    const card = screen.getByRole("region", { name: "两步验证" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "关闭两步验证" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("当前密码"), "wrong-pass");
    await user.click(within(dialog).getByRole("button", { name: "确认关闭" }));
    expect(await within(dialog).findByText("密码不正确")).toBeTruthy();
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(onChanged).not.toHaveBeenCalled();
  });
});
