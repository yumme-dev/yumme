// End-to-end template catalog CRUD and workspace/application archive+delete lifecycle.
import { expect, type Page, test } from "@playwright/test";
import { expectCleanResponsiveLayout } from "./layout-checks";

const username = process.env.YUMME_E2E_USERNAME;
const password = process.env.YUMME_E2E_PASSWORD;
const run = Date.now().toString(36);
const templateId = `e2e-tpl-${run}`;
const templateName = `E2E Whoami ${run}`;
const workspaceName = `e2e 生命周期空间 ${run}`;
const workspaceSlug = `e2e-life-${run}`;
const appName = `e2e-life-app-${run}`;

async function login(page: Page) {
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
}

async function findRow(page: Page, pattern: RegExp, label: string) {
  await page.locator("table tbody tr").first().waitFor({ state: "visible", timeout: 10000 });
  for (let attempt = 0; attempt < 2; attempt++) {
    for (let index = 0; index < 12; index++) {
      const row = page.getByRole("row", { name: pattern });
      if (await row.count()) {
        await row.first().waitFor({ state: "visible" });
        return row.first();
      }
      const next = page.getByRole("button", { name: /下一页/ });
      if (!(await next.count()) || !(await next.isEnabled())) break;
      await next.click();
      await page.waitForTimeout(150);
    }
    if (attempt === 0) await page.waitForTimeout(500);
  }
  throw new Error(`${label} not found across paginated rows`);
}

test("template catalog CRUD and workspace/app archive-delete lifecycle", async ({ page }) => {
  test.setTimeout(120_000);
  test.skip(!username || !password, "Requires E2E admin credentials from environment");
  await login(page);

  // Built-in catalog templates and category filter.
  await page.goto("/platform/templates");
  await expect(page.getByRole("heading", { name: "应用模板" })).toBeVisible();
  await expect(page.getByRole("table", { name: "应用模板目录" })).toBeVisible();
  await expect(page.getByRole("row", { name: /redis/i })).toBeVisible();

  await page.getByRole("combobox", { name: "模板分类" }).click();
  await page.getByRole("option", { name: "数据库", exact: true }).click();
  await expect(page.getByRole("row", { name: /redis/i })).toBeVisible();
  await page.getByRole("combobox", { name: "模板分类" }).click();
  await page.getByRole("option", { name: "全部分类", exact: true }).click();

  // Create custom template from starter JSON and verify persistence across reload.
  await page.getByRole("button", { name: "新建模板" }).click();
  const createDialog = page.getByRole("dialog");
  await createDialog.getByRole("button", { name: "填入示例 JSON" }).click();
  const specInput = createDialog.locator("#create-template-spec");
  const starterSpec = JSON.parse(await specInput.inputValue()) as Record<string, unknown>;
  starterSpec.id = templateId;
  starterSpec.name = templateName;
  starterSpec.summary = `Initial summary ${run}`;
  await specInput.fill(JSON.stringify(starterSpec, null, 2));
  await createDialog.locator("#create-template-sort-order").fill("77");
  await createDialog.getByRole("button", { name: "创建模板" }).click();
  await expect(createDialog).toBeHidden({ timeout: 10000 });

  await page.reload();
  let tplRow = await findRow(page, new RegExp(templateId), "custom template");
  await expect(tplRow.getByText(templateName)).toBeVisible();
  await expect(tplRow.getByText("自定义", { exact: true })).toBeVisible();
  await expect(tplRow.getByText("已启用", { exact: true })).toBeVisible();

  // Edit custom template and confirm updated summary persists.
  await tplRow.getByRole("button", { name: "编辑" }).click();
  const editDialog = page.getByRole("dialog");
  const editSpecInput = editDialog.locator("#edit-template-spec");
  const editedSpec = JSON.parse(await editSpecInput.inputValue()) as Record<string, unknown>;
  editedSpec.summary = `Updated summary ${run}`;
  await editSpecInput.fill(JSON.stringify(editedSpec, null, 2));
  await editDialog.locator("#edit-template-sort-order").fill("55");
  await editDialog.getByRole("button", { name: "保存更改" }).click();
  await expect(editDialog).toBeHidden({ timeout: 10000 });

  await page.reload();
  tplRow = await findRow(page, new RegExp(templateId), "edited custom template");
  await expect(tplRow.getByText(`Updated summary ${run}`)).toBeVisible();

  // Disable via confirmation dialog, verify persistence, then re-enable.
  await tplRow.getByRole("switch", { name: `停用模板 ${templateName}` }).click();
  const disableDialog = page.getByRole("dialog");
  await expect(disableDialog.getByRole("heading", { name: `停用模板「${templateName}」` })).toBeVisible();
  await disableDialog.getByRole("button", { name: "确认停用" }).click();
  await expect(disableDialog).toBeHidden({ timeout: 10000 });

  await page.reload();
  tplRow = await findRow(page, new RegExp(templateId), "disabled custom template");
  await expect(tplRow.getByText("已停用", { exact: true })).toBeVisible();

  await tplRow.getByRole("switch", { name: `启用模板 ${templateName}` }).click();
  await expect(tplRow.getByText("已启用", { exact: true })).toBeVisible({ timeout: 10000 });

  await expectCleanResponsiveLayout(page);

  // Delete custom template and confirm removal after reload.
  await tplRow.getByRole("button", { name: "删除" }).click();
  const deleteTplDialog = page.getByRole("dialog");
  await deleteTplDialog.getByRole("button", { name: "确认" }).click();
  await expect(deleteTplDialog).toBeHidden({ timeout: 10000 });
  await page.reload();
  await expect(page.getByRole("row", { name: new RegExp(templateId) })).toHaveCount(0);

  // Workspace and application archive/delete lifecycle.
  await page.goto("/platform/workspaces");
  await page.getByRole("button", { name: "创建空间" }).first().click();
  const wsDialog = page.getByRole("dialog");
  await wsDialog.getByLabel("工作空间名称").fill(workspaceName);
  await wsDialog.getByLabel("空间标识").fill(workspaceSlug);
  await wsDialog.getByRole("button", { name: "创建工作空间" }).click();
  await expect(wsDialog).toHaveCount(0, { timeout: 10000 });

  await page.goto(`/w/${workspaceSlug}/apps`);
  await page.getByRole("button", { name: "创建应用" }).first().click();
  const appDialog = page.getByRole("dialog");
  await appDialog.getByLabel("应用名称").fill(appName);
  await appDialog.getByRole("button", { name: "创建并配置" }).click();
  await page.waitForURL(/\/deployments\/runtime-config$/, { timeout: 15000 });

  // Workspace archiving must warn and stay blocked while an active application exists.
  await page.goto(`/w/${workspaceSlug}/manage/settings`);
  await expect(page.getByText("当前仍有 1 个活跃应用")).toBeVisible({ timeout: 10000 });
  await expectCleanResponsiveLayout(page);

  // Archive the application from its settings page.
  await page.goto(`/w/${workspaceSlug}/apps/${appName}/settings/basic`);
  await expect(page.getByRole("button", { name: "归档应用" })).toBeVisible();
  await page.getByRole("button", { name: "归档应用" }).click();
  const archiveAppDialog = page.getByRole("dialog");
  await archiveAppDialog.getByRole("button", { name: "确认" }).click();
  await page.waitForURL(new RegExp(`/w/${workspaceSlug}/apps$`), { timeout: 15000 });

  // Delete the archived application from the archived view.
  await page.getByRole("button", { name: "已归档应用", exact: true }).click();
  const archivedRow = await findRow(page, new RegExp(appName), "archived application");
  await archivedRow.getByRole("button", { name: "删除应用" }).click();
  const deleteAppDialog = page.getByRole("dialog");
  await deleteAppDialog.getByRole("button", { name: "确认" }).click();
  await expect(deleteAppDialog).toBeHidden({ timeout: 10000 });
  await expect(page.getByRole("row", { name: new RegExp(appName) })).toHaveCount(0);

  // Now archive the empty workspace and verify it leaves the active workspace list.
  await page.goto(`/w/${workspaceSlug}/manage/settings`);
  await expect(page.getByText("当前仍有 1 个活跃应用")).toHaveCount(0);
  await page.getByRole("button", { name: "归档工作空间" }).click();
  const archiveWsDialog = page.getByRole("dialog");
  await archiveWsDialog.getByRole("button", { name: "确认" }).click();
  await expect(archiveWsDialog).toBeHidden({ timeout: 10000 });

  await page.goto("/platform/workspaces");
  await page.reload();
  await expect(page.getByRole("row", { name: new RegExp(workspaceSlug) })).toHaveCount(0);
});
