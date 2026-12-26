import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ConfirmAction, DataForm, Pager, SecretOnce, required, resourceName } from "./console-kit";
afterEach(cleanup);

describe("正式控制台基础组件", () => {
  it("应用创建表单仅接受有效名称，后端失败保留输入", async () => {
    const submit = vi.fn(async () => { throw new Error("当前空间已有同名应用"); });
    const user = userEvent.setup();
    render(<DataForm fields={[{ name: "name", label: "应用名称", schema: resourceName }]} submitLabel="创建并配置" onSubmit={submit} />);
    await user.click(screen.getByRole("button", { name: "创建并配置" }));
    expect(submit).not.toHaveBeenCalled();
    await user.type(screen.getByLabelText("应用名称"), "my-service");
    await user.click(screen.getByRole("button", { name: "创建并配置" }));
    expect(await screen.findByRole("alert")).toHaveProperty("textContent", "当前空间已有同名应用");
    expect((screen.getByLabelText("应用名称") as HTMLInputElement).value).toBe("my-service");
  });
  it("确认密码不一致时阻止提交", async () => {
    const submit = vi.fn(); const user = userEvent.setup();
    render(<DataForm fields={[{ name: "newPassword", label: "新密码", schema: required }, { name: "confirm", label: "确认新密码", schema: required }]} onSubmit={submit} />);
    await user.type(screen.getByLabelText("新密码"), "password-one");
    await user.type(screen.getByLabelText("确认新密码"), "password-two");
    await user.click(screen.getByRole("button", { name: "保存更改" }));
    expect(await screen.findByText(/两次输入的密码不一致/)).toBeTruthy();
    expect(submit).not.toHaveBeenCalled();
  });
  it("分页使用原始服务端cursor且末页不能前进", async () => {
    const page = vi.fn(); const user = userEvent.setup();
    const { rerender } = render(<Pager cursor="" nextCursor="server.cursor" onPage={page} />);
    await user.click(screen.getByRole("button", { name: "下一页" }));
    expect(page).toHaveBeenCalledWith("server.cursor");
    rerender(<Pager cursor="server.cursor" onPage={page} />);
    expect((screen.getByRole("button", { name: "下一页" }) as HTMLButtonElement).disabled).toBe(true);
    await user.click(screen.getByRole("button", { name: "返回首页" }));
    expect(page).toHaveBeenLastCalledWith("");
  });
  it("一次性明文关闭后不再渲染且不会写入浏览器存储", async () => {
    const storage = vi.spyOn(Storage.prototype, "setItem"); const dismiss = vi.fn(); const user = userEvent.setup();
    const { unmount } = render(<SecretOnce value="ym_pat_once" onDismiss={dismiss} />);
    expect(screen.getByText("ym_pat_once")).toBeTruthy();
    await user.click(screen.getByRole("button", { name: "已保存，关闭" }));
    expect(dismiss).toHaveBeenCalledOnce();
    unmount();
    expect(screen.queryByText("ym_pat_once")).toBeNull();
    expect(storage).not.toHaveBeenCalled();
    storage.mockRestore();
  });
  it("ConfirmAction 支持在确认输入框按 Enter 提交", async () => {
    const onConfirm = vi.fn(async () => {});
    const user = userEvent.setup();
    render(
      <ConfirmAction
        label="删除资源"
        description="确认后将执行删除"
        confirmationText="demo-app"
        onConfirm={onConfirm}
      />,
    );
    await user.click(screen.getByRole("button", { name: "删除资源" }));
    const input = await screen.findByRole("textbox");
    await user.type(input, "demo-app{Enter}");
    expect(onConfirm).toHaveBeenCalledOnce();
  });
  it("DataForm 只读下拉字段会禁用触发器", async () => {
    render(
      <DataForm
        fields={[
          {
            name: "mode",
            label: "运行模式",
            value: "AUTO",
            readOnly: true,
            options: [
              { value: "AUTO", label: "自动" },
              { value: "MANUAL", label: "手动" },
            ],
          },
        ]}
        onSubmit={vi.fn(async () => {})}
      />,
    );
    const trigger = screen.getByRole("combobox", { name: "运行模式" }) as HTMLButtonElement;
    expect(trigger.disabled).toBe(true);
  });
  it("DataForm 支持 onBlur 即时校验、密码显隐切换与取消按钮", async () => {
    const onCancel = vi.fn();
    const user = userEvent.setup();
    render(
      <DataForm
        fields={[
          { name: "name", label: "名称", schema: resourceName },
          { name: "secret", label: "密码", type: "password", schema: required },
        ]}
        onCancel={onCancel}
        onSubmit={vi.fn(async () => {})}
      />,
    );
    const nameInput = screen.getByLabelText("名称");
    await user.type(nameInput, "BAD_NAME");
    await user.tab();
    expect(await screen.findByText(/使用小写字母开头的最长 30 位/)).toBeTruthy();

    const pwdInput = screen.getByLabelText("密码") as HTMLInputElement;
    expect(pwdInput.type).toBe("password");
    await user.click(screen.getByRole("button", { name: "显示密码" }));
    expect(pwdInput.type).toBe("text");
    await user.click(screen.getByRole("button", { name: "隐藏密码" }));
    expect(pwdInput.type).toBe("password");

    await user.click(screen.getByRole("button", { name: "取消" }));
    expect(onCancel).toHaveBeenCalledOnce();
  });
  it("ConfirmAction 显示复制确认词按钮", async () => {
    const user = userEvent.setup();
    render(
      <ConfirmAction
        label="归档"
        description="输入名称确认"
        confirmationText="prod-api"
        onConfirm={vi.fn(async () => {})}
      />,
    );
    await user.click(screen.getByRole("button", { name: "归档" }));
    expect(await screen.findByRole("button", { name: "复制确认词" })).toBeTruthy();
  });
  it("DataForm 渲染必填红星、失焦报字段语义错误并在修正后即时清除", async () => {
    const user = userEvent.setup();
    render(
      <DataForm
        fields={[
          { name: "displayName", label: "显示名称", required: true, schema: required },
          { name: "note", label: "备注" },
        ]}
        onSubmit={vi.fn(async () => {})}
      />,
    );
    const requiredWrapper = screen.getByText("显示名称").parentElement!;
    expect(requiredWrapper.textContent).toContain("*");
    const optionalWrapper = screen.getByText("备注").parentElement!;
    expect(optionalWrapper.textContent).not.toContain("*");

    const input = screen.getByLabelText("显示名称");
    await user.click(input);
    await user.tab();
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toBe("请填写显示名称。");
    expect(input.getAttribute("aria-invalid")).toBe("true");

    await user.type(input, "控制台应用");
    expect(screen.queryByRole("alert")).toBeNull();
    expect(input.getAttribute("aria-invalid")).toBe("false");
  });
});
