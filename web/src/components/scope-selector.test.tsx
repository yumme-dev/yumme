import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ScopeSelector } from "./scope-selector";

afterEach(cleanup);

describe("ScopeSelector", () => {
  it("supports parent-child tri-state selection and batch presets", () => {
    const onChange = vi.fn();
    const { rerender } = render(
      <ScopeSelector value={["workspace:read", "app:read"]} onChange={onChange} showPlatform />,
    );

    const workspaceParent = screen.getByRole("checkbox", { name: "工作空间全部权限（workspace）" }) as HTMLInputElement;
    expect(workspaceParent.checked).toBe(false);
    expect(workspaceParent.indeterminate).toBe(true);

    // Clicking a partially selected parent selects every child and folds to parent code.
    fireEvent.click(workspaceParent);
    expect(onChange).toHaveBeenLastCalledWith(["workspace", "app:read"]);

    // Rerender with parent scope selected and verify unchecking clears the whole module.
    rerender(<ScopeSelector value={["workspace", "app:read"]} onChange={onChange} showPlatform />);
    const checkedParent = screen.getByRole("checkbox", { name: "工作空间全部权限（workspace）" }) as HTMLInputElement;
    expect(checkedParent.checked).toBe(true);
    expect(checkedParent.indeterminate).toBe(false);
    fireEvent.click(checkedParent);
    expect(onChange).toHaveBeenLastCalledWith(["app:read"]);

    // Batch presets apply exact canonical combinations.
    fireEvent.click(screen.getByRole("button", { name: "CI/CD 构建部署" }));
    expect(onChange).toHaveBeenLastCalledWith(["workspace:read", "app:read", "app:deploy"]);

    fireEvent.click(screen.getByRole("button", { name: "日常开发读写" }));
    expect(onChange).toHaveBeenLastCalledWith(["workspace", "app"]);

    fireEvent.click(screen.getByRole("button", { name: "全部权限" }));
    expect(onChange).toHaveBeenLastCalledWith(["workspace", "app", "platform"]);
  });

  it("filters scopes to allowedScopes and shows inline error alerts", () => {
    const onChange = vi.fn();
    render(
      <ScopeSelector
        value={["app:read"]}
        onChange={onChange}
        allowedScopes={["app:read", "app:deploy"]}
        showPlatform={false}
        error="请至少选择一项权限。"
      />,
    );

    expect(screen.queryByRole("checkbox", { name: "工作空间全部权限（workspace）" })).toBeNull();
    expect(screen.queryByRole("checkbox", { name: "平台全局管理全部权限（platform）" })).toBeNull();
    expect(screen.queryByRole("checkbox", { name: "运行与构建配置（app:config）" })).toBeNull();
    expect(screen.getByRole("checkbox", { name: "查看应用与观测（app:read）" })).toBeTruthy();
    expect(screen.getByRole("checkbox", { name: "构建与部署（app:deploy）" })).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toContain("请至少选择一项权限");

    fireEvent.click(screen.getByRole("button", { name: "CI/CD 构建部署" }));
    expect(onChange).toHaveBeenLastCalledWith(["app:read", "app:deploy"]);
  });
});
