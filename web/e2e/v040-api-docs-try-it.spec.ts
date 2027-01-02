import { expect, test } from "@playwright/test";
import { expectCleanResponsiveLayout } from "./layout-checks";

test.use({ actionTimeout: 10_000, extraHTTPHeaders: { "X-Forwarded-For": "198.51.100.43" } });

const admin = process.env.YUMME_E2E_USERNAME;
const adminPassword = process.env.YUMME_E2E_PASSWORD;

test("api docs in-page try-it-out executes real GET and Connect RPC with guardrails", async ({ page }) => {
  test.setTimeout(90_000);
  test.skip(!admin || !adminPassword, "Requires E2E admin credentials");

  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(`pageerror: ${error.message}`));
  page.on("console", (message) => {
    if (message.type() === "error") errors.push(`console.error: ${message.text()}`);
  });

  await page.goto("/login");
  await page.getByLabel("用户名").fill(admin!);
  await page.getByLabel("密码", { exact: true }).fill(adminPassword!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();

  const docsResponse = await page.goto("/platform/api-docs");
  expect(docsResponse?.headers()["content-security-policy"]).toContain("script-src 'self'");
  await expect(page.getByRole("heading", { name: "Yumme Platform API" })).toBeVisible();

  // 1) Real safe GET call.
  const wellKnownRow = page.locator("article", { hasText: "/.well-known/oauth-authorization-server" }).first();
  await wellKnownRow.getByRole("button", { name: "查看详情" }).click();
  const wellKnownTryIt = wellKnownRow.getByRole("region", { name: "在线调试" });
  await wellKnownTryIt.getByRole("button", { name: "发送请求" }).click();
  const getResult = wellKnownTryIt.getByRole("region", { name: "调试响应结果" });
  await expect(getResult).toContainText("HTTP 200");
  await expect(getResult).toContainText(/\d+\s*ms/);
  await expect(getResult).toContainText(/"issuer"/);
  await wellKnownRow.getByRole("button", { name: "收起详情" }).click();

  // 2) Real safe Connect POST RPC call reusing session cookie and automatic CSRF token.
  const listWsRow = page.locator("article", { hasText: "/api/platform.v1.WorkspaceService/ListWorkspaces" }).first();
  await listWsRow.getByRole("button", { name: "查看详情" }).click();
  const listWsTryIt = listWsRow.getByRole("region", { name: "在线调试" });
  await listWsTryIt.getByRole("button", { name: "发送请求" }).click();
  const rpcResult = listWsTryIt.getByRole("region", { name: "调试响应结果" });
  await expect(rpcResult).toContainText("HTTP 200");
  await expect(rpcResult).toContainText(/\d+\s*ms/);
  await expect(rpcResult).toContainText(/"workspaces"/);

  // Check responsive overflow at 1440x900 and 375x812 with response panel expanded.
  await page.setViewportSize({ width: 1440, height: 900 });
  await expectCleanResponsiveLayout(page, [1440]);
  await page.setViewportSize({ width: 375, height: 812 });
  await expectCleanResponsiveLayout(page, [375]);
  await page.setViewportSize({ width: 1280, height: 900 });
  await listWsRow.getByRole("button", { name: "收起详情" }).click();

  // 3) Write RPC shows warning notice and blocks sending until explicitly confirmed.
  const createWsRow = page.locator("article", { hasText: "/api/platform.v1.WorkspaceService/CreateWorkspace" }).first();
  await createWsRow.getByRole("button", { name: "查看详情" }).click();
  const createWsTryIt = createWsRow.getByRole("region", { name: "在线调试" });
  await expect(createWsTryIt.getByRole("status", { name: "写操作风险提示" })).toBeVisible();
  await expect(createWsTryIt.getByRole("button", { name: "确认发送写请求" })).toBeDisabled();
  await expect(createWsTryIt.getByLabel("我已知晓此操作将真实修改实例数据")).not.toBeChecked();
  await createWsRow.getByRole("button", { name: "收起详情" }).click();

  // 4) Pure Bearer /mcp route is blocked with a clear Chinese explanation.
  const searchInput = page.getByRole("textbox", { name: "搜索接口" });
  await searchInput.fill("/mcp");
  const mcpRow = page.locator("article").filter({ has: page.locator("code", { hasText: /^\/mcp$/ }) }).first();
  await mcpRow.getByRole("button", { name: "查看详情" }).click();
  const mcpTryIt = mcpRow.getByRole("region", { name: "在线调试" });
  await expect(mcpTryIt).toContainText("不支持页内直接调试");
  await expect(mcpTryIt).toContainText(/Bearer 令牌/);
  await expect(mcpTryIt.getByRole("button", { name: /发送/ })).toHaveCount(0);

  expect(errors).toEqual([]);
});
