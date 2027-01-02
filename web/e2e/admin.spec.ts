// 实例管理员（全局管理）跨页流程：管理入口、页签切换、OAuth 客户端全生命周期。
// 全部断言基于真实控制面的持久化结果（刷新后复核），凭证只读环境变量，不写死。
import { expect, type Page, test } from "@playwright/test";
import { expectCleanResponsiveLayout } from "./layout-checks";

const username = process.env.YUMME_E2E_USERNAME;
const password = process.env.YUMME_E2E_PASSWORD;
// 本实例 PublicBaseURL 与测试 base URL 一致，OAuth 资源必须是本实例 API 资源或应用 MCP 规范地址。
const origin = new URL(process.env.YUMME_E2E_BASE_URL ?? "http://127.0.0.1:8080").origin;
const run = Date.now().toString(36);
// 测试数据跨运行累积且列表按 id ASC 每页 24 条；目标行可能落在后续页。
// 逐页（最多 12 页）查找目标行，找不到时以明确错误失败而不是误报元素不存在。
async function findRow(page: Page, pattern: RegExp, label: string) {
  // Wait for the table data rows to finish loading after reload or navigation over WAN.
  await page.locator("table tbody tr").first().waitFor({ state: "visible", timeout: 10000 });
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
  // 列表查询可能在加载中短暂为空；等待后从首页重试。
  await page.waitForTimeout(500);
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
  throw new Error(`${label} 在全部分页中未找到`);
}

const clientId = `e2e-client-${run}`;

async function login(page: Page) {
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
}

// 页签内容可能是空态或非空表格，两者都是该页签的正确呈现，分别断言各自真实文案。
async function expectTabShowsEmptyOrTable(page: Page, emptyTitle: string, tableLabel: string) {
  await expect(page.getByRole("heading", { name: emptyTitle }).or(page.getByRole("table", { name: tableLabel }))).toBeVisible();
}

test("实例管理员经账户菜单进入全局管理并切换全部页签", async ({ page }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  await login(page);

  // 全局管理入口只应出现在账户菜单里（实例管理员可见）。
  await page.getByRole("button", { name: "账户菜单" }).click();
  await page.getByRole("menuitem", { name: "全局管理" }).click();
  await expect(page.getByRole("heading", { name: "全局管理" })).toBeVisible();
  // /platform 重定向到工作空间页签，工作空间页签成为当前页。
  await expect(page).toHaveURL(/\/platform\/workspaces$/);
  await expect(page.getByRole("link", { name: "工作空间", exact: true })).toHaveAttribute("aria-current", "page");
  await expect(page.getByRole("heading", { name: "全部工作空间" })).toBeVisible();
  await expectTabShowsEmptyOrTable(page, "尚无工作空间", "全部工作空间");

  const tabs: [string, () => Promise<void>][] = [
    ["用户与安全", async () => {
      await expect(page.getByRole("table", { name: "实例用户" })).toBeVisible();
      // 实例管理员能看到自己：实例身份、正常状态，以及编辑与停用操作。
      const adminRow = page.getByRole("row", { name: new RegExp(username!) });
      await expect(adminRow).toBeVisible();
      await expect(adminRow.getByText("全局管理员")).toBeVisible();
      await expect(adminRow.getByText("正常", { exact: true })).toBeVisible();
      await expect(adminRow.getByRole("button", { name: "停用", exact: true })).toBeVisible();
      await adminRow.getByRole("button", { name: "编辑", exact: true }).click();
      const editDialog = page.getByRole("dialog");
      await expect(editDialog.getByRole("switch", { name: "全局管理员" })).toBeVisible();
      await expect(editDialog.getByRole("switch", { name: "启用账户" })).toBeVisible();
      await page.keyboard.press("Escape");
    }],
    ["集群管理", () => expectTabShowsEmptyOrTable(page, "尚未登记集群", "实例集群")],
    ["输出仓库", () => expectTabShowsEmptyOrTable(page, "尚未配置输出仓库", "实例输出仓库")],
    ["系统状态", async () => {
      await expect(page.getByRole("heading", { name: "系统组件状态" })).toBeVisible();
      await expect(
        page.getByRole("table", { name: "系统组件运行状态列表" })
          .or(page.getByRole("heading", { name: "未发现平台系统组件" }))
          .or(page.getByText(/请先接入集群并完成注册|控制面尚未启用 worker 网关|等待.*worker 上报/)),
      ).toBeVisible();
      await expectCleanResponsiveLayout(page);
      await page.setViewportSize({ width: 1440, height: 900 });
      const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
      expect(overflow, "1440x900 /platform/system 页面不应横向溢出").toBeLessThanOrEqual(1);
      const sysTable = page.getByRole("table", { name: "系统组件运行状态列表" });
      if (await sysTable.count()) {
        const nodeWrapped = await sysTable.evaluate((table) => {
          const headers = [...table.querySelectorAll("thead th")].map((th) => th.textContent?.trim() ?? "");
          const nodeIdx = headers.findIndex((h) => h.includes("节点与启动"));
          if (nodeIdx < 0) return false;
          return [...table.querySelectorAll("tbody tr")].some((row) => {
            const cell = row.querySelectorAll("td")[nodeIdx];
            const firstLine = cell?.querySelector("div > div");
            if (!firstLine) return false;
            return firstLine.getClientRects().length > 1;
          });
        });
        expect(nodeWrapped, "1440x900 节点名应单行不折行").toBe(false);
      }
      await page.setViewportSize({ width: 1280, height: 900 });
    }],
    ["环境与集群", () => expectTabShowsEmptyOrTable(page, "尚无部署环境", "部署环境与集群列表")],
    ["OIDC 身份源", () => expectTabShowsEmptyOrTable(page, "尚未配置 OIDC 身份源", "OIDC 身份源")],
    ["运行时设置", async () => {
      await expect(page.getByRole("heading", { name: "运行时设置" })).toBeVisible();
      await expect(page.getByLabel("审计事件保留天数")).toBeVisible();
      await expect(page.getByRole("region", { name: "实例策略" })).toBeVisible();
      await expect(page.getByRole("switch", { name: "允许 OAuth 授权与 OIDC 登录" })).toBeVisible();
      await expect(page.getByLabel("离线授权天数上限")).toBeVisible();
    }],
    ["OAuth 客户端", async () => {
      await expect(page.getByRole("table", { name: "OAuth 客户端" })).toBeVisible();
      // 第一方 CLI 客户端真实存在于列表且处于启用状态。
      const cliRow = await findRow(page, /yumme-cli/, "第一方 CLI 客户端");
      await expect(cliRow).toBeVisible();
      await expect(cliRow.getByText("已启用")).toBeVisible();
    }],
  ];
  for (const [tab, assertTab] of tabs) {
    await page.getByRole("link", { name: tab, exact: true }).click();
    await expect(page.getByRole("link", { name: tab, exact: true })).toHaveAttribute("aria-current", "page");
    await assertTab();
  }

  // 响应式抽查：375/768/1024/1440 四档无横向溢出，且窄屏全局管理导航全部可见不裁切。
  await page.goto("/platform/workspaces");
  await expect(page.getByRole("heading", { name: "全部工作空间" })).toBeVisible();
  await expectCleanResponsiveLayout(page);
  await page.setViewportSize({ width: 768, height: 900 });
  const mobileNav = page.getByRole("navigation", { name: "全局管理导航（移动导航）" });
  await expect(mobileNav).toBeVisible();
  await mobileNav.getByRole("button", { name: /工作空间/ }).click();
  for (const label of ["工作空间", "用户与安全", "OIDC 身份源", "OAuth 客户端", "集群管理", "输出仓库", "环境与集群", "应用模板", "系统状态", "运行时设置", "全局审计"]) {
    const link = mobileNav.getByRole("link", { name: label, exact: true });
    await expect(link).toBeVisible();
    const box = await link.boundingBox();
    expect(box, `${label} 应完整处于 768px 视口内`).not.toBeNull();
    expect(box!.x).toBeGreaterThanOrEqual(0);
    expect(box!.x + box!.width).toBeLessThanOrEqual(768);
  }
  await page.setViewportSize({ width: 1280, height: 900 });
});

test("OAuth 客户端注册、停用、重新启用、再次停用均真实持久化", async ({ page }) => {
  test.setTimeout(90_000);
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  await login(page);
  const clientName = `e2e 客户端 ${run}`;

  await page.goto("/platform/oauth-clients");
  await expect(page.getByRole("table", { name: "OAuth 客户端" })).toBeVisible();
  await page.getByRole("button", { name: "注册客户端" }).click();
  await page.getByLabel("客户端标识（client_id）").fill(clientId);
  await page.getByLabel("客户端名称").fill(clientName);
  await page.getByLabel("回调地址（每行一个）").fill("https://127.0.0.1/callback");
  const workspaceScope = page.getByRole("checkbox", { name: "工作空间全部权限（workspace）", exact: true });
  if (!(await workspaceScope.isChecked())) await workspaceScope.click();
  const appScope = page.getByRole("checkbox", { name: "应用与部署全部权限（app）", exact: true });
  if (!(await appScope.isChecked())) await appScope.click();
  await page.getByLabel("目标资源（每行一个）").fill(`${origin}/api`);
  await page.getByRole("button", { name: "登记客户端" }).click();
  await expect(page.getByRole("dialog")).toBeHidden({ timeout: 10000 });

  const row = await findRow(page, new RegExp(clientId), "本用例注册的客户端");
  await expect(row).toBeVisible({ timeout: 10000 });
  await expect(row.getByText(clientName)).toBeVisible();
  await expect(row.getByText("预登记")).toBeVisible();
  await expect(row.getByText("已启用")).toBeVisible();
  await row.getByRole("button", { name: "详情" }).click();
  await expect(page.getByRole("dialog").getByText("https://127.0.0.1/callback")).toBeVisible();
  await page.keyboard.press("Escape");

  // 刷新复核：注册结果已真实持久化。
  await page.reload();
  await expect((await findRow(page, new RegExp(clientId), "本用例注册的客户端")).getByText("已启用")).toBeVisible({ timeout: 10000 });

  async function setActive(buttonName: string, expectBadge: string) {
    const current = await findRow(page, new RegExp(clientId), "本用例注册的客户端");
    await current.getByRole("button", { name: buttonName }).click();
    // 确认弹窗展示该客户端的后果说明后才执行。
    await expect(page.getByRole("dialog")).toBeVisible();
    await expect(page.getByRole("dialog").getByText(clientName)).toBeVisible();
    await page.getByRole("dialog").getByRole("button", { name: "确认" }).click();
    await expect(page.getByRole("dialog")).toBeHidden({ timeout: 10000 });
    await expect((await findRow(page, new RegExp(clientId), "本用例注册的客户端")).getByText(expectBadge)).toBeVisible({ timeout: 10000 });
  }

  await setActive("停用", "已停用");
  // 刷新复核：停用已持久化。
  await page.reload();
  await expect((await findRow(page, new RegExp(clientId), "本用例注册的客户端")).getByText("已停用")).toBeVisible({ timeout: 10000 });

  await setActive("启用", "已启用");
  await setActive("停用", "已停用");
  // 刷新复核：再次停用仍保持已停用。
  await page.reload();
  await expect((await findRow(page, new RegExp(clientId), "本用例注册的客户端")).getByText("已停用")).toBeVisible({ timeout: 10000 });

  await expectCleanResponsiveLayout(page);
});

test("滚动状态下打开 Select 和 Dialog 不位移吸顶元素", async ({ page }) => {
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  await login(page);
  await page.goto("/platform/audit");
  // Short viewport guarantees vertical scrolling is available even on a fresh database
  // while keeping the audit filter Select visible after scrolling.
  await page.setViewportSize({ width: 1280, height: 460 });
  const actionSelect = page.getByRole("combobox", { name: "按操作筛选" });
  await expect(actionSelect).toBeVisible();

  await page.evaluate(() => window.scrollTo(0, 120));
  await page.waitForFunction(() => window.scrollY >= 80);

  const measure = () =>
    page.evaluate(() => {
      const header = document.querySelector("header");
      const aside = document.querySelector("aside");
      if (!header || !aside) throw new Error("Missing sticky header or sidebar");
      return {
        scrollY: window.scrollY,
        bodyWidth: document.body.getBoundingClientRect().width,
        headerTop: header.getBoundingClientRect().top,
        asideTop: aside.getBoundingClientRect().top,
        scrollLocked: document.body.hasAttribute("data-scroll-locked"),
        htmlOverflow: window.getComputedStyle(document.documentElement).overflow,
        bodyOverflowY: window.getComputedStyle(document.body).overflowY,
      };
    });

  const baseline = await measure();
  expect(baseline.scrollY).toBeGreaterThanOrEqual(80);
  expect(baseline.scrollLocked).toBe(false);

  const expectStable = (current: typeof baseline, label: string) => {
    expect(Math.abs(current.scrollY - baseline.scrollY), `${label}: scrollY`).toBeLessThanOrEqual(1);
    expect(Math.abs(current.bodyWidth - baseline.bodyWidth), `${label}: bodyWidth`).toBeLessThanOrEqual(1);
    expect(Math.abs(current.headerTop - baseline.headerTop), `${label}: headerTop`).toBeLessThanOrEqual(1);
    expect(Math.abs(current.asideTop - baseline.asideTop), `${label}: asideTop`).toBeLessThanOrEqual(1);
  };

  // Radix Select wraps its portal in react-remove-scroll and triggers data-scroll-locked.
  await actionSelect.click();
  await expect(page.getByRole("listbox")).toBeVisible();
  const withSelect = await measure();
  expect(withSelect.scrollLocked).toBe(true);
  expect(withSelect.htmlOverflow).toBe("hidden");
  expect(withSelect.bodyOverflowY).toBe("visible");
  expectStable(withSelect, "Select open");

  await page.keyboard.press("Escape");
  await expect(page.getByRole("listbox")).toBeHidden();
  const afterSelect = await measure();
  expect(afterSelect.scrollLocked).toBe(false);
  expectStable(afterSelect, "Select closed");

  // Command palette uses Radix Dialog and shares the same scroll-lock path.
  await page.getByRole("button", { name: "快速跳转" }).click();
  await expect(page.getByRole("dialog")).toBeVisible();
  const withDialog = await measure();
  expect(withDialog.scrollLocked).toBe(true);
  expect(withDialog.htmlOverflow).toBe("hidden");
  expect(withDialog.bodyOverflowY).toBe("visible");
  expectStable(withDialog, "Dialog open");

  await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toBeHidden();
  await page.setViewportSize({ width: 1280, height: 900 });
});
