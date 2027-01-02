import { expect, test } from "@playwright/test";
import { expectCleanResponsiveLayout } from "./layout-checks";

test.use({ actionTimeout: 10_000 });

const username = process.env.YUMME_E2E_USERNAME;
const password = process.env.YUMME_E2E_PASSWORD;

test("notification and storage management, API documentation and responsive layout", async ({ page }) => {
  test.setTimeout(120_000);
  test.skip(!username || !password, "Requires E2E admin credentials");
  const suffix = Date.now().toString(36);
  const channelName = `E2E channel ${suffix}`;
  const storageName = `E2E storage ${suffix}`;
  const secret = `secret-${suffix}-private`;
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
  await page.goto("/platform/workspaces");
  await page.getByRole("link", { name: "通知中心", exact: true }).first().click();
  await page.getByRole("button", { name: "新建通知渠道" }).first().click();
  let dialog = page.getByRole("dialog");
  await dialog.getByLabel("渠道名称").fill(channelName);
  await dialog.getByLabel("Webhook 地址").fill("https://example.com/hook");
  await dialog.getByLabel("签名密钥").fill(secret);
  await dialog.getByRole("checkbox", { name: "部署成功" }).check();
  await dialog.getByRole("button", { name: "创建渠道" }).click();
  await expect(dialog).toBeHidden();
  await page.reload();
  let row = page.getByRole("row", { name: new RegExp(channelName) });
  await expect(row).toBeVisible();
  await expect(page.locator("body")).not.toContainText(secret);
  await expect(page.getByRole("region", { name: "发送历史" })).toBeVisible();
  await row.getByRole("button", { name: "编辑" }).click();
  await expect(dialog.getByLabel("签名密钥")).toHaveValue("");
  await dialog.getByLabel("渠道名称").fill(`${channelName} updated`);
  await dialog.getByRole("button", { name: "保存更改" }).click();
  await expect(dialog).toBeHidden();
  row = page.getByRole("row", { name: new RegExp(channelName) });
  await row.getByRole("button", { name: "删除" }).click();
  await dialog.getByRole("button", { name: "确认" }).click();
  await expect(row).toHaveCount(0);
  await expectCleanResponsiveLayout(page);

  await page.goto("/platform/storage");
  await expect(page.getByRole("link", { name: "对象存储", exact: true }).first()).toBeVisible();
  await expect(page.getByRole("link", { name: /备份存储/ })).toHaveCount(0);
  await expect(page.getByRole("heading", { level: 1, name: "对象存储" })).toBeVisible();
  await expect(page.locator("body")).not.toContainText("备份存储");
  await expect(page.getByRole("region", { name: "系统内置存储" })).toContainText("只读");
  await page.getByRole("button", { name: "新建存储目标" }).first().click();
  dialog = page.getByRole("dialog");
  await dialog.getByLabel("名称", { exact: true }).fill(storageName);
  await dialog.getByLabel("Endpoint").fill("https://s3.example.com");
  await dialog.getByLabel(/Bucket/).fill("e2e-bucket");
  await dialog.getByLabel("Access Key").fill("e2e-access");
  await dialog.getByLabel("Secret Key").fill(secret);
  await dialog.getByRole("button", { name: "创建存储目标" }).click();
  await expect(dialog).toBeHidden();
  await page.reload();
  row = page.getByRole("row", { name: new RegExp(storageName) });
  await expect(row).toBeVisible();
  await expect(page.locator("body")).not.toContainText(secret);
  await row.getByRole("button", { name: "编辑" }).click();
  await expect(dialog.getByLabel("Secret Key")).toHaveValue("");
  await dialog.getByLabel("名称", { exact: true }).fill(`${storageName} updated`);
  await dialog.getByRole("button", { name: "保存更改" }).click();
  await expect(dialog).toBeHidden();
  await row.getByRole("button", { name: "删除" }).click();
  await dialog.getByRole("button", { name: "确认" }).click();
  await expect(row).toHaveCount(0);
  await expectCleanResponsiveLayout(page);

  const errors: string[] = [];
  page.on("pageerror", (error) => errors.push(error.message));
  page.on("console", (message) => { if (message.type() === "error") errors.push(message.text()); });
  const response = await page.goto("/platform/api-docs");
  expect(response?.headers()["content-security-policy"]).toContain("script-src 'self'");
  await expect(page.getByText("NotificationService").first()).toBeVisible();
  await expect(page.getByText("StorageTargetService").first()).toBeVisible();
  await expect(page.getByText("SharedVariableService").first()).toBeVisible();
  await expect(page.locator("body")).not.toContainText("WorkerGateway");
  expect(errors).toEqual([]);
  await expectCleanResponsiveLayout(page);
  await page.goto("/platform/variables");
  await expect(page.getByRole("heading", { name: "实例共享变量" })).toBeVisible();
  await expectCleanResponsiveLayout(page);
});

test("instance and workspace variables remain masked after reload", async ({ page }) => {
  test.setTimeout(120_000);
  test.skip(!username || !password, "Requires E2E admin credentials");
  const suffix = Date.now().toString(36);
  const slug = `e2e-vars-${suffix}`;
  const name = `E2E vars ${suffix}`;
  const app = `vars-app-${suffix}`;
  const secret = `private-value-${suffix}`;
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
  await page.goto("/platform/workspaces");
  await page.getByRole("button", { name: "创建空间" }).first().click();
  let dialog = page.getByRole("dialog");
  await dialog.getByLabel("工作空间名称").fill(name);
  await dialog.getByLabel("空间标识").fill(slug);
  await dialog.getByRole("button", { name: "创建工作空间" }).click();
  await expect(dialog).toBeHidden();
  await page.goto(`/w/${slug}/apps`);
  await page.getByRole("button", { name: "创建应用" }).first().click();
  dialog = page.getByRole("dialog");
  await dialog.getByLabel("应用名称").fill(app);
  await dialog.getByRole("button", { name: "创建并配置" }).click();
  await page.waitForURL(/\/deployments\/runtime-config$/);
  const preview = page.getByRole("region", { name: "共享变量继承预览" });
  await expect(preview).toContainText("INSTANCE_ENV");
  await expect(preview).toContainText("WORKSPACE_ENV");
  await page.getByRole("combobox", { name: "服务方式" }).click();
  await page.getByRole("option", { name: /定时任务（CronJob/ }).click();
  await expect(page.getByLabel("Cron 表达式")).toBeVisible();
  await expect(page.getByLabel("容器监听端口")).toHaveCount(0);
  await expect(page.getByText(/部署前钩子（Pre-deploy Hook/)).toHaveCount(0);
  await page.getByRole("combobox", { name: "服务方式" }).click();
  await page.getByRole("option", { name: /HTTP 服务/ }).click();
  await expect(page.getByText(/部署前钩子（Pre-deploy Hook/).first()).toBeVisible();
  await page.reload();
  await page.getByRole("button", { name: "管理部署与环境" }).click();
  await page.getByRole("menuitem", { name: "启用环境" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "确认启用" }).click();
  await expect(page.getByRole("dialog")).toBeHidden();
  await page.reload();
  const environment = page.getByRole("combobox", { name: "切换部署环境" });
  await environment.click();
  await page.getByRole("option", { name: /prod/ }).click();
  await expect(page).toHaveURL(/env=prod/);
  await page.getByRole("link", { name: "构建", exact: true }).click();
  await page.getByRole("link", { name: "创建构建" }).first().click();
  await expect(page.getByLabel("目标镜像仓库")).toContainText("只读");
  await expect(page.getByRole("combobox", { name: /镜像仓库/ })).toHaveCount(0);
  await expect(page.getByRole("switch", { name: /本次停用镜像仓库缓存/ })).toBeVisible();
  await page.goto("/platform/variables");
  for (const scope of ["instance", "workspace"] as const) {
    if (scope === "workspace") await page.goto(`/w/${slug}/manage/variables`);
    await page.getByRole("button", { name: "新建共享变量" }).first().click();
    dialog = page.getByRole("dialog");
    const variable = scope === "instance" ? "E2E_INSTANCE_SECRET" : "E2E_WORKSPACE_SECRET";
    await dialog.getByLabel("变量名").fill(variable);
    await dialog.getByRole("switch", { name: /敏感变量/ }).click();
    await dialog.getByLabel("变量值").fill(secret);
    await dialog.getByRole("checkbox", { name: new RegExp(scope === "instance" ? name : app) }).check();
    await dialog.getByRole("button", { name: "创建变量" }).click();
    await expect(dialog).toBeHidden();
    await page.reload();
    const row = page.getByRole("row", { name: new RegExp(variable) });
    await expect(row).toBeVisible();
    await expect(page.locator("body")).not.toContainText(secret);
    await row.getByRole("button", { name: "编辑" }).click();
    await expect(dialog.getByLabel("变量值")).toHaveValue("");
    await page.keyboard.press("Escape");
    await row.getByRole("button", { name: "删除" }).click();
    await dialog.getByRole("button", { name: "确认" }).click();
    await expect(row).toHaveCount(0);
    await expectCleanResponsiveLayout(page);
  }
});

test("registry provider defaults and cluster join modes", async ({ page }) => {
  test.skip(!username || !password, "Requires E2E admin credentials");
  const suffix = Date.now().toString(36);
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
  await page.goto("/platform/registries");
  await page.getByRole("button", { name: "添加仓库" }).first().click();
  let dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("combobox", { name: "构建缓存模式" })).toContainText("off");
  await dialog.getByRole("combobox", { name: "仓库类型" }).click();
  await page.getByRole("option", { name: "GitHub Container Registry (GHCR)" }).click();
  await dialog.getByLabel("仓库连接名称").fill(`E2E GHCR ${suffix}`);
  await dialog.getByLabel("Registry HTTPS 地址").fill("https://ghcr.io");
  await dialog.getByLabel("仓库命名空间 / 前缀").fill("e2e-apps");
  await dialog.getByRole("button", { name: "添加仓库连接" }).click();
  await expect(dialog).toBeHidden();
  await expect(page.getByRole("row", { name: new RegExp(`E2E GHCR ${suffix}`) })).toContainText("off");
  await page.goto("/platform/clusters");
  await page.getByRole("button", { name: "登记集群" }).first().click();
  dialog = page.getByRole("dialog");
  await dialog.getByLabel("集群名称").fill(`E2E join ${suffix}`);
  await dialog.getByLabel("Worker 身份标识").fill(`e2e-join-${suffix}`);
  await dialog.getByRole("button", { name: "登记集群" }).click();
  await expect(dialog).toBeHidden();
  await page.getByRole("row", { name: new RegExp(`E2E join ${suffix}`) }).getByRole("button", { name: "注册令牌" }).click();
  await page.getByRole("dialog").getByRole("button", { name: "确认" }).click();
  await expect(page.getByRole("dialog")).toBeHidden();
  const mode = page.getByRole("combobox", { name: "集群接入模式" });
  for (const [label, value] of [["全新安装 k3s (fresh-k3s)", "fresh-k3s"], ["接入已有 k3s (existing-k3s)", "existing-k3s"], ["接入已有 Kubernetes (existing-k8s)", "existing-k8s"]]) {
    await mode.click();
    await page.getByRole("option", { name: label, exact: true }).click();
    await expect(page.getByText(`--mode ${value}`, { exact: false }).first()).toBeVisible();
  }
});

test("cluster machines and runtime pods tables stay readable at 1440px and clean across 4 breakpoints", async ({ page }) => {
  test.setTimeout(120_000);
  test.skip(!username || !password, "Requires E2E admin credentials");
  const suffix = Date.now().toString(36);
  const wsSlug = `e2e-geo-${suffix}`;
  const appName = `geo-app-${suffix}`;
  const longHost = "k3s-prod-worker-us-west-01";

  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();

  // Mock read-only cluster machine payload with long hyphenated hostname and full metrics.
  await page.route("**/api/platform.v1.InventoryService/ListClusterMachines", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        observedAt: "2026-12-30T11:00:00Z",
        machines: [
          {
            uid: "m-geo-1",
            name: longHost,
            os: "linux",
            arch: "amd64",
            kubeletVersion: "1.30.1",
            ready: true,
            schedulable: true,
            cpuMillis: "4000",
            memoryMib: "8192",
            buildRole: "SHARED",
            recommendedBuildConcurrency: 2,
            effectiveBuildConcurrency: 2,
            activeBuilds: 1,
            buildkitReady: true,
            usage: {
              cpuUtilization: 42.5,
              memoryUsedBytes: "4294967296",
              memoryCapacityBytes: "8589934592",
              diskUsedBytes: "21474836480",
              diskCapacityBytes: "107374182400",
              networkRxBytesPerSec: "102400",
              networkTxBytesPerSec: "51200",
            },
          },
        ],
      }),
    });
  });

  await page.goto("/platform/clusters");
  const machineTable = page.getByRole("table", { name: "集群节点清单" });
  await expect(machineTable).toBeVisible();
  await expectCleanResponsiveLayout(page);

  // Verify the machine table stays reachable across all 4 breakpoints without skippable guards.
  for (const width of [375, 768, 1024, 1440]) {
    await page.setViewportSize({ width, height: 900 });
    await expect(machineTable.getByRole("button", { name: "配置构建" }).first()).toBeVisible();
    await expect(machineTable.getByRole("button", { name: "清理缓存" }).first()).toBeVisible();
    const lastMachineBtn = machineTable.locator(":scope > tbody > tr").first().getByRole("button", { name: "清理缓存" });
    const reachability = await lastMachineBtn.evaluate((el) => {
      const tableScroller = el.closest("table")?.parentElement;
      if (!tableScroller) return { ok: false, reason: "missing table scroller" };
      if (tableScroller.scrollWidth > tableScroller.clientWidth + 1) {
        const ov = getComputedStyle(tableScroller).overflowX;
        if (ov !== "auto" && ov !== "scroll") {
          return { ok: false, reason: `table scroller overflowX=${ov} blocks user scroll` };
        }
      }
      tableScroller.scrollLeft = tableScroller.scrollWidth;
      const r = el.getBoundingClientRect();
      let left = 0;
      let right = window.innerWidth;
      let cur: HTMLElement | null = el.parentElement;
      while (cur) {
        const ov = getComputedStyle(cur).overflowX;
        if (ov !== "visible") {
          const cr = cur.getBoundingClientRect();
          left = Math.max(left, cr.left);
          right = Math.min(right, cr.right);
        }
        cur = cur.parentElement;
      }
      return {
        ok: r.left >= left - 1 && r.right <= right + 1,
        btnLeft: Math.round(r.left),
        btnRight: Math.round(r.right),
        clipLeft: Math.round(left),
        clipRight: Math.round(right),
      };
    });
    expect(reachability.ok, `machine table last action unreachable at ${width}px: ${JSON.stringify(reachability)}`).toBe(true);
    await lastMachineBtn.click({ trial: true });
  }

  await page.setViewportSize({ width: 1440, height: 900 });
  const machineMetrics = await page.evaluate((host) => {
    const table = document.querySelector('table[aria-label="集群节点清单"]');
    if (!table) return null;
    const textEls = Array.from(table.querySelectorAll("span, code"));
    const hostEl = textEls.find((el) => el.textContent?.trim() === host);
    const platEl = textEls.find((el) => el.textContent?.trim() === "linux/amd64");
    const hostRect = hostEl?.getBoundingClientRect();
    const platRect = platEl?.getBoundingClientRect();
    return {
      hostHeight: hostRect ? Math.round(hostRect.height) : 0,
      platHeight: platRect ? Math.round(platRect.height) : 0,
    };
  }, longHost);
  expect(machineMetrics?.hostHeight).toBeGreaterThan(0);
  expect(machineMetrics?.hostHeight).toBeLessThanOrEqual(32);
  expect(machineMetrics?.platHeight).toBeGreaterThan(0);
  expect(machineMetrics?.platHeight).toBeLessThanOrEqual(32);

  // Create a workspace and app to render the real DeploymentsPodTable with expanded pod row.
  await page.goto("/platform/workspaces");
  await page.getByRole("button", { name: "创建空间" }).first().click();
  let dialog = page.getByRole("dialog");
  await dialog.getByLabel("工作空间名称").fill(`Geo WS ${suffix}`);
  await dialog.getByLabel("空间标识").fill(wsSlug);
  await dialog.getByRole("button", { name: "创建工作空间" }).click();
  await expect(dialog).toHaveCount(0, { timeout: 10000 });

  await page.goto(`/w/${wsSlug}/apps`);
  await page.getByRole("button", { name: "创建应用" }).first().click();
  dialog = page.getByRole("dialog");
  await dialog.getByLabel("应用名称").fill(appName);
  await dialog.getByRole("button", { name: "创建并配置" }).click();
  await page.waitForURL(/\/deployments\/runtime-config$/, { timeout: 15000 });

  await page.route("**/api/platform.v1.DeploymentService/GetRuntimeStatus", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        status: {
          observedState: "RUNNING",
          desiredState: "RUN",
          servingReleaseId: "rel-geo-1",
          desiredReplicas: 2,
          readyReplicas: 2,
          generation: "2",
          observedGeneration: "2",
          lastObservedAt: "2026-12-30T11:00:00Z",
        },
      }),
    });
  });
  await page.route("**/api/platform.v1.DeploymentService/ListRuntimePods", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        clusterName: "prod-cluster",
        servingReleaseId: "rel-geo-1",
        pods: [
          {
            name: `${appName}-default-7d9f8c6b5-alpha-01`,
            uid: "uid-geo-1",
            phase: "Running",
            ready: true,
            isCurrentRelease: true,
            servingTraffic: true,
            nodeName: longHost,
            podIp: "10.42.0.11",
            image: "ghcr.io/example-org/production-web-service:v1.23.4-amd64",
            startedAt: "2026-12-30T10:00:00Z",
            cpuUsageMilli: "250",
            memoryWorkingSetBytes: "134217728",
          },
        ],
      }),
    });
  });

  await page.goto(`/w/${wsSlug}/apps/${appName}/deployments`);
  const deployTable = page.getByRole("table", { name: "部署列表" });
  const podTable = page.getByRole("table", { name: "运行实例列表" });
  await expect(deployTable).toBeVisible();
  await expect(podTable).toBeVisible();
  await expectCleanResponsiveLayout(page);

  await page.setViewportSize({ width: 1440, height: 900 });
  const podGeo = await page.evaluate(() => {
    const deploy = document.querySelector('table[aria-label="部署列表"]');
    const pods = document.querySelector('table[aria-label="运行实例列表"]');
    const deployHeader = Array.from(deploy?.querySelectorAll(":scope > thead > tr > th") ?? []).at(-1);
    const deployScroller = deploy?.parentElement;
    const podHeader = Array.from(pods?.querySelectorAll(":scope > thead > tr > th") ?? []).at(-1);
    const podScroller = pods?.parentElement;
    if (podScroller) podScroller.scrollLeft = 0;

    const clipBounds = (el: Element | null) => {
      let left = 0;
      let right = window.innerWidth;
      let cur = el?.parentElement ?? null;
      while (cur) {
        const ov = getComputedStyle(cur).overflowX;
        if (ov !== "visible") {
          const cr = cur.getBoundingClientRect();
          left = Math.max(left, cr.left);
          right = Math.min(right, cr.right);
        }
        cur = cur.parentElement;
      }
      return { left, right };
    };
    const isFullyVisible = (el: Element | null | undefined) => {
      if (!el) return false;
      const r = el.getBoundingClientRect();
      const b = clipBounds(el);
      return r.width > 0 && r.height > 0 && r.left >= b.left - 1 && r.right <= b.right + 1;
    };

    const actionHeaderRect = deployHeader?.getBoundingClientRect();
    const scrollerRect = deployScroller?.getBoundingClientRect();
    const deployRect = deploy?.getBoundingClientRect();
    const podRect = pods?.getBoundingClientRect();
    const podRow = pods?.querySelector(":scope > tbody > tr");
    const lastCell = podRow?.querySelector(":scope > td:last-child");
    const buttons = Array.from(lastCell?.querySelectorAll("button") ?? []);
    const namedButtons = ["日志", "监控", "终端", "事件"].map((label) => {
      const btn = buttons.find((b) => b.textContent?.trim() === label);
      const r = btn?.getBoundingClientRect();
      return {
        label,
        found: Boolean(btn),
        visible: isFullyVisible(btn),
        height: r ? Math.round(r.height) : 0,
        centerY: r ? Math.round(r.top + r.height / 2) : 0,
      };
    });
    const namedCenters = namedButtons.map((b) => b.centerY);
    const maxNamedSpread = namedCenters.length ? Math.max(...namedCenters) - Math.min(...namedCenters) : 999;
    const centers = buttons.map((btn) => {
      const r = btn.getBoundingClientRect();
      return Math.round(r.top + r.height / 2);
    });
    const maxSpread = centers.length ? Math.max(...centers) - Math.min(...centers) : 999;
    return {
      actionHeaderVisible: Boolean(actionHeaderRect && scrollerRect && actionHeaderRect.right <= scrollerRect.right + 1),
      podScrollLeft: podScroller ? podScroller.scrollLeft : -1,
      podScrollWidth: podScroller ? podScroller.scrollWidth : 0,
      podClientWidth: podScroller ? podScroller.clientWidth : 0,
      podActionHeaderVisible: isFullyVisible(podHeader),
      namedButtons,
      maxNamedSpread,
      buttonCount: buttons.length,
      maxVerticalSpread: maxSpread,
      deployTableWidth: deployRect ? Math.round(deployRect.width) : 0,
      scrollerWidth: scrollerRect ? Math.round(scrollerRect.width) : 0,
      scrollerScrollWidth: deployScroller ? deployScroller.scrollWidth : 0,
      podTableWidth: podRect ? Math.round(podRect.width) : 0,
      actionHeaderRight: actionHeaderRect ? Math.round(actionHeaderRect.right) : 0,
      scrollerRight: scrollerRect ? Math.round(scrollerRect.right) : 0,
      colWidths: Array.from(deploy?.querySelectorAll(":scope > thead > tr > th") ?? []).map((th) => ({
        text: th.textContent?.trim(),
        w: Math.round(th.getBoundingClientRect().width),
      })),
    };
  });
  expect(podGeo.actionHeaderVisible, JSON.stringify(podGeo)).toBe(true);
  expect(podGeo.podScrollWidth, JSON.stringify(podGeo)).toBeLessThanOrEqual(podGeo.podClientWidth);
  expect(podGeo.podScrollLeft, JSON.stringify(podGeo)).toBe(0);
  expect(podGeo.podActionHeaderVisible, JSON.stringify(podGeo)).toBe(true);
  for (const nb of podGeo.namedButtons) {
    expect(nb.found && nb.visible, `pod action button ${nb.label} not fully visible at 1440px: ${JSON.stringify(podGeo)}`).toBe(true);
    expect(nb.height, `pod action button ${nb.label} wrapped vertically at 1440px: ${JSON.stringify(podGeo)}`).toBeLessThanOrEqual(32);
  }
  expect(podGeo.maxNamedSpread, JSON.stringify(podGeo)).toBeLessThanOrEqual(2);
  expect(podGeo.buttonCount, JSON.stringify(podGeo)).toBeGreaterThanOrEqual(4);
  expect(podGeo.maxVerticalSpread, JSON.stringify(podGeo)).toBeLessThanOrEqual(6);

  // Verify the rightmost action buttons on both deployment and expanded pod tables are
  // user-scrollable and completely inside the intersection of the viewport and all clipping ancestors.
  for (const width of [375, 768, 1024, 1440]) {
    await page.setViewportSize({ width, height: 900 });
    for (const tableLabel of ["部署列表", "运行实例列表"]) {
      const targetTable = page.getByRole("table", { name: tableLabel });
      const lastBtn = targetTable.locator(":scope > tbody > tr").first().locator(":scope > td:last-child button").last();
      await expect(lastBtn).toBeAttached();
      const reachability = await lastBtn.evaluate((el) => {
        const tableScroller = el.closest("table")?.parentElement;
        if (!tableScroller) return { ok: false, reason: "missing table scroller" };
        if (tableScroller.scrollWidth > tableScroller.clientWidth + 1) {
          const ov = getComputedStyle(tableScroller).overflowX;
          if (ov !== "auto" && ov !== "scroll") {
            return { ok: false, reason: `table scroller overflowX=${ov} blocks user scroll` };
          }
        }
        tableScroller.scrollLeft = tableScroller.scrollWidth;
        const r = el.getBoundingClientRect();
        let left = 0;
        let right = window.innerWidth;
        let cur: HTMLElement | null = el.parentElement;
        while (cur) {
          const ov = getComputedStyle(cur).overflowX;
          if (ov !== "visible") {
            const cr = cur.getBoundingClientRect();
            left = Math.max(left, cr.left);
            right = Math.min(right, cr.right);
          }
          cur = cur.parentElement;
        }
        return {
          ok: r.left >= left - 1 && r.right <= right + 1,
          btnLeft: Math.round(r.left),
          btnRight: Math.round(r.right),
          clipLeft: Math.round(left),
          clipRight: Math.round(right),
        };
      });
      expect(reachability.ok, `${tableLabel} last action unreachable at ${width}px: ${JSON.stringify(reachability)}`).toBe(true);
      await lastBtn.click({ trial: true });
    }
  }
});

test("cluster node metrics tooltips stay high-contrast in dark and light themes and clamp future clock skew", async ({ page }) => {
  test.setTimeout(90_000);
  test.skip(!username || !password, "Requires E2E admin credentials");

  const pageErrors: string[] = [];
  const consoleErrors: string[] = [];
  const cspViolations: string[] = [];
  page.on("pageerror", (err) => pageErrors.push(err.message));
  page.on("console", (msg) => {
    if (msg.type() === "error") consoleErrors.push(msg.text());
  });
  await page.addInitScript(() => {
    document.addEventListener("securitypolicyviolation", (event) => {
      const store = ((window as unknown as Record<string, string[]>).__cspViolations ??= []);
      store.push(`${event.violatedDirective}: ${event.blockedURI}`);
    });
  });

  // Return a realistic 5-point series ending at 21:04 local-equivalent UTC offset.
  const baseMs = Date.parse("2026-12-30T13:04:00Z");
  const samplePoints = [0, 1, 2, 3, 4].map((idx) => ({
    cpuUtilization: 18 + idx * 9.5,
    memoryUsedBytes: String((2 + idx * 0.5) * 1024 * 1024 * 1024),
    memoryCapacityBytes: String(8 * 1024 * 1024 * 1024),
    diskUsedBytes: String((20 + idx * 2) * 1024 * 1024 * 1024),
    diskCapacityBytes: String(100 * 1024 * 1024 * 1024),
    networkRxBytesPerSec: String((120 + idx * 45) * 1024),
    networkTxBytesPerSec: String((60 + idx * 20) * 1024),
    sampledAt: new Date(baseMs - (4 - idx) * 5 * 60_000).toISOString(),
  }));

  await page.route("**/api/platform.v1.InventoryService/ListClusters", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        clusters: [{ id: "c-metrics-1", name: "metrics-e2e-cluster", workerId: "w-metrics-1", status: "ACTIVE", capacity: 2, revision: "1" }],
        nextCursor: "",
      }),
    });
  });

  await page.route("**/api/platform.v1.InventoryService/ListClusterMachines", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        // Simulate a 3-second ahead worker clock skew relative to the browser.
        observedAt: new Date(Date.now() + 3_000).toISOString(),
        machines: [
          {
            uid: "m-metrics-1",
            name: "metrics-node-01",
            os: "linux",
            arch: "amd64",
            kubeletVersion: "1.30.1",
            ready: true,
            schedulable: true,
            cpuMillis: "4000",
            memoryMib: "8192",
            buildRole: "SHARED",
            recommendedBuildConcurrency: 2,
            effectiveBuildConcurrency: 2,
            activeBuilds: 0,
            buildkitReady: true,
            usage: samplePoints[samplePoints.length - 1],
          },
        ],
      }),
    });
  });

  await page.route("**/api/platform.v1.InventoryService/GetClusterNodeMetrics", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ points: samplePoints }),
    });
  });

  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();

  await page.setViewportSize({ width: 1440, height: 900 });

  for (const theme of ["dark", "light"] as const) {
    await page.evaluate((nextTheme) => {
      localStorage.setItem("yumme:theme", nextTheme);
    }, theme);
    await page.goto("/platform/clusters");
    await expect(page.locator("html")).toHaveAttribute("data-theme", theme);
    await expect(page.getByText("节点监控趋势")).toBeVisible();
    await expect(page.getByText("worker 刚刚上报")).toBeVisible();
    await expect(page.getByText(/秒后/)).toHaveCount(0);

    for (const panel of [
      { key: "utilization", expectedUnit: "%" },
      { key: "network", expectedUnit: "KB/s" },
    ] as const) {
      const chartContainer = page.locator(`[data-chart-panel="${panel.key}"] .recharts-wrapper`);
      await expect(chartContainer).toBeVisible();
      await chartContainer.scrollIntoViewIfNeeded();
      const box = await chartContainer.boundingBox();
      expect(box, `missing bounding box for ${panel.key} chart in ${theme}`).not.toBeNull();
      // Sweep pointer across the plot area to reliably activate Recharts hover state.
      await page.mouse.move(box!.x + box!.width * 0.35, box!.y + box!.height * 0.45, { steps: 3 });
      await page.mouse.move(box!.x + box!.width * 0.55, box!.y + box!.height * 0.45, { steps: 5 });

      const tooltip = page.locator(`[data-chart-panel="${panel.key}"] [data-slot="chart-tooltip-content"]`);
      await expect(tooltip, `tooltip not visible for ${panel.key} in ${theme}`).toBeVisible();

      const metrics = await tooltip.evaluate((el) => {
        const parseRgba = (css: string): [number, number, number, number] => {
          const match = css.match(/rgba?\(\s*([\d.]+)[,\s]+([\d.]+)[,\s]+([\d.]+)(?:[,/\s]+([\d.]+))?\s*\)/i);
          if (!match) return [0, 0, 0, 1];
          return [Number(match[1]), Number(match[2]), Number(match[3]), match[4] === undefined ? 1 : Number(match[4])];
        };
        const compositeBg = (node: HTMLElement): [number, number, number] => {
          const stack: [number, number, number, number][] = [];
          let cur: HTMLElement | null = node;
          while (cur) {
            const c = parseRgba(getComputedStyle(cur).backgroundColor);
            if (c[3] > 0) stack.push(c);
            if (c[3] >= 0.999) break;
            cur = cur.parentElement;
          }
          let r = 255;
          let g = 255;
          let b = 255;
          for (let i = stack.length - 1; i >= 0; i -= 1) {
            const [sr, sg, sb, sa] = stack[i]!;
            r = sr * sa + r * (1 - sa);
            g = sg * sa + g * (1 - sa);
            b = sb * sa + b * (1 - sa);
          }
          return [Math.round(r), Math.round(g), Math.round(b)];
        };
        const luminance = ([r, g, b]: [number, number, number]): number => {
          const chan = (v: number) => {
            const s = v / 255;
            return s <= 0.04045 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
          };
          return 0.2126 * chan(r) + 0.7152 * chan(g) + 0.0722 * chan(b);
        };
        const contrastRatio = (l1: number, l2: number) =>
          (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);

        const bg = compositeBg(el as HTMLElement);
        const bgLum = luminance(bg);

        const titleEl = Array.from(el.querySelectorAll("div, p, span")).find((node) =>
          /^\d{2}:\d{2}$/.test((node.textContent ?? "").trim()),
        ) as HTMLElement | undefined;
        const fgRgba = parseRgba(getComputedStyle(titleEl ?? el).color);
        const fgRgb: [number, number, number] = [Math.round(fgRgba[0]), Math.round(fgRgba[1]), Math.round(fgRgba[2])];
        const fgLum = luminance(fgRgb);

        return {
          text: (el.textContent ?? "").trim(),
          titleText: (titleEl?.textContent ?? "").trim(),
          bgCss: `rgb(${bg.join(", ")})`,
          fgCss: `rgb(${fgRgb.join(", ")})`,
          bgLuminance: bgLum,
          fgLuminance: fgLum,
          contrast: contrastRatio(fgLum, bgLum),
        };
      });

      console.log(
        `[tooltip-contrast] theme=${theme} panel=${panel.key} title=${metrics.titleText} bg=${metrics.bgCss} (L=${metrics.bgLuminance.toFixed(4)}) fg=${metrics.fgCss} (L=${metrics.fgLuminance.toFixed(4)}) contrast=${metrics.contrast.toFixed(2)}:1`,
      );
      expect(metrics.titleText).toMatch(/^\d{2}:\d{2}$/);
      expect(metrics.text).toContain(panel.expectedUnit);
      if (theme === "dark") {
        expect(metrics.bgLuminance, `dark tooltip background too bright: ${JSON.stringify(metrics)}`).toBeLessThan(0.2);
      } else {
        expect(metrics.bgLuminance, `light tooltip background too dark: ${JSON.stringify(metrics)}`).toBeGreaterThan(0.8);
      }
      expect(metrics.contrast, `tooltip WCAG contrast below 4.5:1: ${JSON.stringify(metrics)}`).toBeGreaterThanOrEqual(4.5);
    }

    await expectCleanResponsiveLayout(page);
    await page.setViewportSize({ width: 1440, height: 900 });
    const violations = await page.evaluate(() => ((window as unknown as Record<string, string[]>).__cspViolations ?? []));
    cspViolations.push(...violations);
  }

  expect(pageErrors, `page errors: ${pageErrors.join("; ")}`).toEqual([]);
  expect(consoleErrors, `console errors: ${consoleErrors.join("; ")}`).toEqual([]);
  expect(cspViolations, `CSP violations: ${cspViolations.join("; ")}`).toEqual([]);
});

test("rc6 UX audit regressions stay clean at 1440px across clusters, system status, notifications, and environments", async ({ page }) => {
  test.setTimeout(90_000);
  test.skip(!username || !password, "Requires E2E admin credentials");

  await page.setViewportSize({ width: 1440, height: 900 });
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();

  const futureMs = Date.now() + 3_000;
  const samplePoints = [0, 1, 2].map((idx) => ({
    cpuUtilization: 20 + idx * 10,
    memoryUsedBytes: String((2 + idx) * 1024 * 1024 * 1024),
    memoryCapacityBytes: String(8 * 1024 * 1024 * 1024),
    diskUsedBytes: String((20 + idx * 5) * 1024 * 1024 * 1024),
    diskCapacityBytes: String(100 * 1024 * 1024 * 1024),
    networkRxBytesPerSec: String((100 + idx * 20) * 1024),
    networkTxBytesPerSec: String((50 + idx * 10) * 1024),
    sampledAt: new Date(Date.now() - (2 - idx) * 60_000).toISOString(),
  }));

  await page.route("**/api/platform.v1.InventoryService/ListClusters", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        clusters: [
          {
            id: "c-ux-1",
            name: "ux-cluster",
            workerId: "w-ux-1",
            status: "ACTIVE",
            capacity: 2,
            revision: "1",
            hasActiveCertificate: true,
            lastSeen: new Date(futureMs).toISOString(),
          },
        ],
        nextCursor: "",
      }),
    });
  });

  await page.route("**/api/platform.v1.InventoryService/ListClusterMachines", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        observedAt: new Date(futureMs).toISOString(),
        machines: [
          {
            uid: "m-ux-1",
            name: "vm-16-4-ubuntu",
            os: "linux",
            arch: "amd64",
            kubeletVersion: "1.30.1",
            ready: true,
            schedulable: true,
            cpuMillis: "4000",
            memoryMib: "8192",
            buildRole: "SHARED",
            recommendedBuildConcurrency: 2,
            effectiveBuildConcurrency: 2,
            activeBuilds: 1,
            buildkitReady: true,
            usage: samplePoints[2],
          },
        ],
      }),
    });
  });

  await page.route("**/api/platform.v1.InventoryService/GetClusterNodeMetrics", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ points: samplePoints }),
    });
  });

  await page.route("**/api/platform.v1.InventoryService/ListSystemComponents", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        observedAt: new Date(futureMs).toISOString(),
        components: [
          {
            uid: "ux-boot-1",
            namespace: "yumme-system",
            name: "yumme-server-bootstrap",
            podName: "yumme-server-bootstrap-abcde",
            container: "bootstrap",
            image: "ghcr.io/yumme-dev/yumme-server:v0.4.0",
            phase: "Succeeded",
            ready: false,
            restarts: 0,
            nodeName: "vm-16-4-ubuntu",
            startedAt: new Date(Date.now() - 120_000).toISOString(),
            workloadKind: "Job",
            workloadName: "yumme-server-bootstrap",
          },
        ],
      }),
    });
  });

  await page.route("**/api/platform.v1.InventoryService/ReadSystemComponentLogs", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ content: "bootstrap complete\n", truncated: false }),
    });
  });

  // 1) Clusters + Cluster machines: clampFuture on heartbeat, 1440px zero horizontal scroll, legend order.
  await page.goto("/platform/clusters");
  await expect(page.getByText(/最近心跳：刚刚/)).toBeVisible();
  await expect(page.locator("body")).not.toContainText("秒后");

  const machineTable = page.getByRole("table", { name: "集群节点清单" });
  await expect(machineTable).toBeVisible();
  const machineFit = await machineTable.evaluate((table) => {
    const scroller = table.parentElement!;
    scroller.scrollLeft = 0;
    const scrollerRect = scroller.getBoundingClientRect();
    const btns = ["配置构建", "清理缓存"].map((label) => {
      const btn = Array.from(table.querySelectorAll("button")).find((b) => b.textContent?.trim() === label);
      const r = btn?.getBoundingClientRect();
      return { label, visible: Boolean(r && r.right <= scrollerRect.right + 1) };
    });
    return {
      scrollWidth: scroller.scrollWidth,
      clientWidth: scroller.clientWidth,
      btns,
    };
  });
  expect(machineFit.scrollWidth).toBeLessThanOrEqual(machineFit.clientWidth + 1);
  expect(machineFit.btns).toEqual([
    { label: "配置构建", visible: true },
    { label: "清理缓存", visible: true },
  ]);

  const legendLabels = await page.locator('[data-chart-panel="utilization"] .recharts-legend-wrapper').evaluate((el) =>
    Array.from(el.querySelectorAll("div.flex.items-center.gap-1\\.5")).map((item) => item.textContent?.trim() ?? ""),
  );
  expect(legendLabels).toEqual(["CPU", "内存", "磁盘"]);

  // 2) System status: zero column overlap, 1440px zero horizontal scroll, wide log tail selector.
  await page.goto("/platform/system");
  const sysTable = page.getByRole("table", { name: "系统组件运行状态列表" });
  await expect(sysTable).toBeVisible();
  const sysFit = await sysTable.evaluate((table) => {
    const scroller = table.parentElement!;
    const row = table.querySelector("tbody > tr")!;
    const compTd = row.querySelector("td:nth-child(1)")!;
    const imgTd = row.querySelector("td:nth-child(2)")!;
    const nameEl = compTd.querySelector("span[title='yumme-server-bootstrap']")!;
    return {
      scrollWidth: scroller.scrollWidth,
      clientWidth: scroller.clientWidth,
      nameRight: Math.round(nameEl.getBoundingClientRect().right),
      imgLeft: Math.round(imgTd.getBoundingClientRect().left),
    };
  });
  expect(sysFit.scrollWidth).toBeLessThanOrEqual(sysFit.clientWidth + 1);
  expect(sysFit.nameRight).toBeLessThanOrEqual(sysFit.imgLeft + 1);

  await sysTable.getByRole("button", { name: "查看日志" }).first().click();
  const logDialog = page.getByRole("dialog");
  const tailTrigger = logDialog.getByRole("combobox", { name: "拉取行数" });
  await tailTrigger.click();
  await page.getByRole("option", { name: "最近 1000 行" }).click();
  await expect(tailTrigger).toContainText("最近 1000 行");
  const tailClipped = await tailTrigger.evaluate((el) => {
    const span = el.querySelector("[data-slot='select-value'], span") ?? el;
    return span.scrollWidth > span.clientWidth + 1;
  });
  expect(tailClipped).toBe(false);
  await page.keyboard.press("Escape");

  // 3) Notifications create dialog: aligned top edge for Webhook URL & signing secret, no edit-only placeholder.
  await page.goto("/platform/notifications");
  await page.getByRole("button", { name: "新建通知渠道" }).first().click();
  const notifDialog = page.getByRole("dialog");
  const urlInput = notifDialog.getByLabel("Webhook 地址");
  const secretInput = notifDialog.getByLabel("签名密钥");
  await expect(secretInput).not.toHaveAttribute("placeholder", /留空保留已保存值/);
  const topDiff = await Promise.all([urlInput.boundingBox(), secretInput.boundingBox()]).then(([a, b]) =>
    a && b ? Math.abs(a.y - b.y) : 999,
  );
  expect(topDiff).toBeLessThanOrEqual(1);
  await page.keyboard.press("Escape");

  // 4) Environments header: "+ 新建环境" shares the same top row as the heading at 1440px.
  await page.goto("/platform/environments");
  const envHeading = page.getByRole("heading", { level: 2, name: "环境与集群" });
  const envCreateBtn = page.getByRole("button", { name: "新建环境" }).first();
  await expect(envHeading).toBeVisible();
  if (await envCreateBtn.isVisible()) {
    const sameRow = await Promise.all([envHeading.boundingBox(), envCreateBtn.boundingBox()]).then(([h, b]) =>
      h && b ? Math.abs(h.y - b.y) <= 24 : false,
    );
    expect(sameRow).toBe(true);
  }
});
