// End-to-end runtime settings (OAuth/OIDC toggle, offline limit, audit retention),
// OIDC provider CRUD with live login-page projection, and audit filter checks.
import { expect, type Page, test } from "@playwright/test";
import { expectCleanResponsiveLayout } from "./layout-checks";

const username = process.env.YUMME_E2E_USERNAME;
const password = process.env.YUMME_E2E_PASSWORD;
const run = Date.now().toString(36);
const providerName = `e2e-idp-${run}`;
const providerDisplayName = `企业单点 E2E ${run}`;
const updatedDisplayName = `企业单点已更新 ${run}`;

async function login(page: Page) {
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
}

async function restoreDefaultSettings(page: Page) {
  const csrfResp = await page.request.get("/auth/csrf");
  if (!csrfResp.ok()) return;
  const { csrfToken } = (await csrfResp.json()) as { csrfToken: string };
  const getResp = await page.request.post("/api/platform.v1.InventoryService/GetRuntimeSetting", {
    headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1", "X-CSRF-Token": csrfToken },
    data: {},
  });
  if (!getResp.ok()) return;
  const current = (await getResp.json()) as { setting?: { revision?: string | number; oauthEnabled?: boolean; oauthOfflineMaxDays?: number; auditRetentionDays?: number } };
  const s = current.setting;
  if (!s || (s.oauthEnabled && s.oauthOfflineMaxDays === 30 && s.auditRetentionDays === 90)) return;
  await page.request.post("/api/platform.v1.InventoryService/UpdateRuntimeSetting", {
    headers: { "Content-Type": "application/json", "Connect-Protocol-Version": "1", "X-CSRF-Token": csrfToken },
    data: {
      oauthEnabled: true,
      oauthOfflineMaxDays: 30,
      auditRetentionDays: 90,
      expectedRevision: String(s.revision ?? "0"),
    },
  });
}

test("runtime settings live toggle, OIDC provider CRUD, and audit filtering", async ({ page, browser }) => {
  test.setTimeout(120_000);
  test.skip(!username || !password, "Requires E2E admin credentials from environment");
  await login(page);

  const anonContext = await browser.newContext();
  const anonPage = await anonContext.newPage();

  try {
    // 1. Validate defaults and inline validation on /platform/settings.
    await page.goto("/platform/settings");
    await expect(page.getByRole("heading", { name: "运行时设置", exact: true })).toBeVisible();
    const oauthSwitch = page.getByRole("switch", { name: "允许 OAuth 授权与 OIDC 登录" });
    const offlineInput = page.getByLabel("离线授权天数上限");
    const auditInput = page.getByLabel("审计事件保留天数");
    const saveButton = page.getByRole("button", { name: "保存设置" });

    await expect(oauthSwitch).toBeChecked();
    await expect(offlineInput).toHaveValue("30");
    await expect(auditInput).toHaveValue("90");
    await expect(saveButton).toBeDisabled();

    await offlineInput.fill("99");
    await expect(page.getByRole("alert")).toContainText("1～30");
    await expect(saveButton).toBeDisabled();

    // 2. Disable OAuth/OIDC and update numeric limits; verify persistence and live 404/status.
    await offlineInput.fill("7");
    await auditInput.fill("180");
    await oauthSwitch.click();
    await expect(page.getByText(/保存前请确认有可用的本地管理员账号/)).toBeVisible();
    await expect(saveButton).toBeEnabled();
    await saveButton.click();
    await expect(page.getByText("修订 v1")).toBeVisible({ timeout: 10000 });
    await expect(saveButton).toBeDisabled({ timeout: 10000 });

    await page.reload();
    await expect(oauthSwitch).not.toBeChecked();
    await expect(offlineInput).toHaveValue("7");
    await expect(auditInput).toHaveValue("180");

    expect((await page.request.get("/.well-known/oauth-authorization-server")).status()).toBe(404);
    expect((await page.request.get("/.well-known/oauth-protected-resource/mcp")).status()).toBe(404);
    const disabledStatus = await page.request.get("/auth/oidc/status");
    expect(disabledStatus.status()).toBe(200);
    expect(((await disabledStatus.json()) as { enabled: boolean }).enabled).toBe(false);

    // 3. Create an enabled OIDC provider while global OAuth/OIDC is off.
    await page.goto("/platform/oidc");
    await expect(page.getByRole("heading", { name: "OIDC 身份源", exact: true })).toBeVisible();
    await page.getByRole("button", { name: "添加身份源" }).first().click();
    const createDialog = page.getByRole("dialog");
    await createDialog.getByLabel("标识名称").fill(providerName);
    await createDialog.getByLabel("显示名称").fill(providerDisplayName);
    await createDialog.getByLabel("Issuer 根地址").fill("https://idp.example.com");
    await createDialog.getByLabel("客户端 ID（client_id）").fill("e2e-oidc-cid");
    await createDialog.getByRole("textbox", { name: "客户端密钥（client_secret）" }).fill("e2e-oidc-secret");
    await createDialog.getByRole("button", { name: "添加身份源" }).click();
    await expect(createDialog).toBeHidden({ timeout: 10000 });

    await page.reload();
    const providerRow = page.getByRole("row", { name: new RegExp(providerName) });
    await expect(providerRow).toBeVisible();
    await expect(providerRow.getByText(providerDisplayName)).toBeVisible();
    await expect(providerRow.getByText("已启用", { exact: true })).toBeVisible();

    // Anonymous login page hides the button while global OAuth/OIDC is disabled.
    await anonPage.goto("/login");
    await expect(anonPage.getByRole("heading", { name: "登录 Yumme" })).toBeVisible();
    await expect(anonPage.getByRole("button", { name: `使用 ${providerDisplayName} 登录` })).toHaveCount(0);

    // 4. Re-enable global OAuth/OIDC and verify live endpoints and anonymous login button recover.
    await page.goto("/platform/settings");
    await oauthSwitch.click();
    await offlineInput.fill("30");
    await auditInput.fill("90");
    await expect(saveButton).toBeEnabled();
    await saveButton.click();
    await expect(page.getByText("修订 v2")).toBeVisible({ timeout: 10000 });
    await expect(saveButton).toBeDisabled({ timeout: 10000 });

    expect((await page.request.get("/.well-known/oauth-authorization-server")).status()).toBe(200);
    expect((await page.request.get("/.well-known/oauth-protected-resource/mcp")).status()).toBe(200);
    const enabledStatus = await page.request.get("/auth/oidc/status");
    expect(enabledStatus.status()).toBe(200);
    expect(((await enabledStatus.json()) as { enabled: boolean }).enabled).toBe(true);

    await anonPage.reload();
    await expect(anonPage.getByRole("button", { name: `使用 ${providerDisplayName} 登录` })).toBeVisible({ timeout: 10000 });

    // 5. Edit provider (rename + disable), verify login button disappears, then delete provider.
    await page.goto("/platform/oidc");
    const editRow = page.getByRole("row", { name: new RegExp(providerName) });
    await editRow.getByRole("button", { name: "编辑" }).click();
    const editDialog = page.getByRole("dialog");
    await editDialog.getByLabel("显示名称").fill(updatedDisplayName);
    await editDialog.getByRole("switch", { name: "启用该身份源" }).click();
    await editDialog.getByRole("button", { name: "保存身份源" }).click();
    await expect(editDialog).toBeHidden({ timeout: 10000 });

    await page.reload();
    const disabledRow = page.getByRole("row", { name: new RegExp(providerName) });
    await expect(disabledRow.getByText(updatedDisplayName)).toBeVisible();
    await expect(disabledRow.getByText("已停用", { exact: true })).toBeVisible();

    await anonPage.reload();
    await expect(anonPage.getByRole("button", { name: new RegExp(updatedDisplayName) })).toHaveCount(0);

    await expectCleanResponsiveLayout(page);

    await disabledRow.getByRole("button", { name: "删除" }).click();
    const deleteDialog = page.getByRole("dialog");
    await deleteDialog.getByRole("button", { name: "确认" }).click();
    await expect(deleteDialog).toBeHidden({ timeout: 10000 });
    await page.reload();
    await expect(page.getByRole("row", { name: new RegExp(providerName) })).toHaveCount(0);

    await page.goto("/platform/settings");
    await expectCleanResponsiveLayout(page);

    // 6. Verify audit trail filtering and metadata modal.
    await page.goto("/platform/audit");
    await expect(page.getByRole("heading", { name: "全局审计", exact: true })).toBeVisible();
    await page.getByLabel("按操作者筛选").fill(username!);
    await expect(page.getByRole("table", { name: "全局审计" })).toBeVisible({ timeout: 10000 });
    const detailBtn = page.getByRole("button", { name: "详情" }).first();
    await expect(detailBtn).toBeVisible();
    await detailBtn.click();
    const metaDialog = page.getByRole("dialog");
    await expect(metaDialog.getByRole("heading", { name: "审计元数据" })).toBeVisible();
    await page.keyboard.press("Escape");
    await expect(metaDialog).toBeHidden();
    await page.getByRole("button", { name: "清空筛选" }).click();
    await expect(page.getByLabel("按操作者筛选")).toHaveValue("");
    await expectCleanResponsiveLayout(page);
  } finally {
    await anonContext.close();
    await restoreDefaultSettings(page);
  }
});
