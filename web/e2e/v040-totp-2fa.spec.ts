import { createHmac } from "node:crypto";
import { expect, test } from "@playwright/test";

test.use({ actionTimeout: 10_000, extraHTTPHeaders: { "X-Forwarded-For": "198.51.100.41" } });

const admin = process.env.YUMME_E2E_USERNAME;
const adminPassword = process.env.YUMME_E2E_PASSWORD;

function totp(secret: string): string {
  const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
  let bits = "";
  for (const character of secret.replace(/=+$/, "").toUpperCase()) {
    const value = alphabet.indexOf(character);
    if (value < 0) throw new Error("Invalid Base32 secret");
    bits += value.toString(2).padStart(5, "0");
  }
  const key = Buffer.from(bits.match(/.{8}/g)?.map((byte) => parseInt(byte, 2)) ?? []);
  const counter = Buffer.alloc(8);
  counter.writeBigUInt64BE(BigInt(Math.floor(Date.now() / 30000)));
  const digest = createHmac("sha1", key).update(counter).digest();
  const offset = digest[digest.length - 1] & 15;
  return String((digest.readUInt32BE(offset) & 0x7fffffff) % 1000000).padStart(6, "0");
}

test("isolated user TOTP enrollment, challenge and admin reset", async ({ page, browser }) => {
  test.setTimeout(120_000);
  test.skip(!admin || !adminPassword, "Requires E2E admin credentials");
  const username = `totp-${Date.now().toString(36)}`;
  const password = "E2e-isolated-password-123!";
  await page.goto("/login");
  await page.getByLabel("用户名").fill(admin!);
  await page.getByLabel("密码", { exact: true }).fill(adminPassword!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
  await page.goto("/platform/users");
  await page.getByRole("button", { name: "创建用户" }).first().click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("用户名").fill(username);
  await dialog.getByRole("button", { name: "创建用户" }).click();
  const activation = await dialog.getByRole("region", { name: /激活链接已生成/ }).locator("code").innerText();
  await dialog.getByRole("button", { name: "完成并关闭" }).click();
  const context = await browser.newContext({ extraHTTPHeaders: { "X-Forwarded-For": "198.51.100.42" } });
  try {
    const user = await context.newPage();
    await user.goto(activation);
    await user.getByLabel("新密码", { exact: true }).fill(password);
    await user.getByLabel("确认新密码", { exact: true }).fill(password);
    await user.getByRole("button", { name: "设置新密码" }).click();
    await user.getByRole("link", { name: "前往登录" }).click();
    const login = async () => {
      await user.getByLabel("用户名").fill(username);
      await user.getByLabel("密码", { exact: true }).fill(password);
      await user.getByRole("button", { name: "登录", exact: true }).click();
    };
    await login();
    await expect(user).not.toHaveURL(/\/login/);
    await user.goto("/account");
    const card = user.getByRole("region", { name: "两步验证" });
    await expect(user.locator("body")).not.toContainText(/恢复码|recovery code/i);
    await card.getByRole("button", { name: "开启两步验证" }).click();
    const secret = await user.locator("#totp-secret").innerText();
    await card.getByLabel("验证码", { exact: true }).fill(totp(secret));
    await card.getByRole("button", { name: "确认开启" }).click();
    await expect(card.getByText("已开启两步验证")).toBeVisible();
    await user.getByRole("button", { name: "账户菜单" }).click();
    await user.getByRole("menuitem", { name: "退出登录" }).click();
    await login();
    const code = user.getByLabel("6 位动态验证码");
    await expect(code).toBeVisible();
    const valid = totp(secret);
    await code.fill(valid === "000000" ? "000001" : "000000");
    await user.getByRole("button", { name: /验证/ }).click();
    await expect(code).toBeVisible();
    await user.waitForTimeout(30_100 - (Date.now() % 30_000));
    await code.fill(totp(secret));
    await user.getByRole("button", { name: /验证/ }).click();
    await expect(user).not.toHaveURL(/\/login/);
    await page.reload();
    const row = page.locator("tr").filter({ hasText: username });
    await expect(row.getByText("已开启 2FA")).toBeVisible();
    await row.getByRole("button", { name: "重置 2FA" }).click();
    const resetDialog = page.getByRole("dialog");
    await resetDialog.getByLabel("管理员密码").fill("wrong-admin-password");
    await resetDialog.getByRole("button", { name: "确认" }).click();
    await expect(resetDialog.getByRole("alert")).toBeVisible();
    await expect(row).toContainText("已开启 2FA");
    await resetDialog.getByLabel("管理员密码").fill(adminPassword!);
    await resetDialog.getByRole("button", { name: "确认" }).click();
    await expect(resetDialog).toBeHidden();
    await expect(row.getByText("未开启")).toBeVisible();
    await user.goto("/login");
    await login();
    await expect(user).not.toHaveURL(/\/login/);
    await expect(user.getByLabel("6 位动态验证码")).toHaveCount(0);
  } finally {
    await context.close();
  }
});
