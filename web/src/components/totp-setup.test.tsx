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

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("两步验证设置卡片（未开启）", () => {
  it("点击开启后展示 Base32 密钥、otpauth 链接与有效期提示，且不存在任何恢复码 UI", async () => {
    const begin = vi.spyOn(platform.identity, "beginTOTPSetup").mockResolvedValue(
      create(BeginTOTPSetupResponseSchema, {
        secret: "JBSWY3DPEHPK3PXP",
        otpauthUrl: "otpauth://totp/Yumme:ops?secret=JBSWY3DPEHPK3PXP&issuer=Yumme",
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
    await waitFor(() => expect(begin).toHaveBeenCalledWith({}));
    expect(within(card).getAllByText("JBSWY3DPEHPK3PXP").length).toBeGreaterThan(0);
    expect(within(card).getAllByText(/otpauth:\/\/totp\/Yumme:ops/).length).toBeGreaterThan(0);
    expect(within(card).getAllByRole("button", { name: "复制密钥" }).length).toBeGreaterThan(0);
    expect(within(card).getAllByRole("button", { name: "复制otpauth 链接" }).length).toBeGreaterThan(0);
    expect(within(card).getByText(/该绑定密钥将于.*过期/)).toBeTruthy();
    expect(within(card).getByText(/不要扫描外部来源生成的二维码/)).toBeTruthy();
    // 负责人决策：TOTP 流程零恢复码 UI。
    expect(screen.queryByText(/恢复代码/)).toBeNull();
    expect(screen.queryByText(/恢复码/)).toBeNull();
    expect(screen.queryByText(/recovery/i)).toBeNull();
  });

  it("验证码失焦即校验 6 位数字，无效输入出现 role=alert 与红框", async () => {
    vi.spyOn(platform.identity, "beginTOTPSetup").mockResolvedValue(
      create(BeginTOTPSetupResponseSchema, {
        secret: "JBSWY3DPEHPK3PXP",
        otpauthUrl: "otpauth://totp/Yumme:ops?secret=JBSWY3DPEHPK3PXP&issuer=Yumme",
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
    await within(card).findAllByText("JBSWY3DPEHPK3PXP");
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
        secret: "JBSWY3DPEHPK3PXP",
        otpauthUrl: "otpauth://totp/Yumme:ops?secret=JBSWY3DPEHPK3PXP&issuer=Yumme",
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
    await within(card).findAllByText("JBSWY3DPEHPK3PXP");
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
        secret: "JBSWY3DPEHPK3PXP",
        otpauthUrl: "otpauth://totp/Yumme:ops?secret=JBSWY3DPEHPK3PXP&issuer=Yumme",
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
    await within(card).findAllByText("JBSWY3DPEHPK3PXP");
    await user.type(within(card).getByLabelText("验证码"), "999999");
    await user.click(within(card).getByRole("button", { name: "确认开启" }));
    expect(await within(card).findByText("验证码不正确或已过期")).toBeTruthy();
    expect(onChanged).not.toHaveBeenCalled();
    expect(within(card).getByLabelText("验证码")).toBeTruthy();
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
