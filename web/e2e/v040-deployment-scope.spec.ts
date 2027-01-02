import { expect, test } from "@playwright/test";
import { expectCleanResponsiveLayout } from "./layout-checks";

test.use({ actionTimeout: 10_000 });

const username = process.env.YUMME_E2E_USERNAME;
const password = process.env.YUMME_E2E_PASSWORD;

test("runtime observation panel scopes strictly to active deployment slot", async ({ page }) => {
  test.setTimeout(120_000);
  test.skip(!username || !password, "Requires E2E admin credentials");
  const suffix = Date.now().toString(36);
  const wsSlug = `e2e-scope-${suffix}`;
  const appName = `scope-app-${suffix}`;
  const errors: string[] = [];

  page.on("pageerror", (error) => errors.push(`pageerror: ${error.message}`));
  page.on("console", (message) => {
    if (message.type() === "error") errors.push(`console: ${message.text()}`);
  });

  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();

  await page.goto("/platform/workspaces");
  await page.getByRole("button", { name: "创建空间" }).first().click();
  let dialog = page.getByRole("dialog");
  await dialog.getByLabel("工作空间名称").fill(`Scope WS ${suffix}`);
  await dialog.getByLabel("空间标识").fill(wsSlug);
  await dialog.getByRole("button", { name: "创建工作空间" }).click();
  await expect(dialog).toHaveCount(0, { timeout: 10000 });

  await page.goto(`/w/${wsSlug}/apps`);
  await page.getByRole("button", { name: "创建应用" }).first().click();
  dialog = page.getByRole("dialog");
  await dialog.getByLabel("应用名称").fill(appName);
  await dialog.getByRole("button", { name: "创建并配置" }).click();
  await page.waitForURL(/\/deployments\/runtime-config$/, { timeout: 15000 });

  // Intercept deployment list, runtime status, and pods for two slots: default and ttt.
  await page.route("**/api/platform.v1.ApplicationService/ListApplicationDeployments", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        deployments: [
          {
            id: "dep-default",
            slug: "default",
            name: "默认部署",
            clusterId: "cluster-1",
            clusterName: "prod-k3s",
            observedState: "RUNNING",
            desiredReplicas: 1,
            readyReplicas: 1,
            servingReleaseId: "rel-default-1",
          },
          {
            id: "dep-ttt",
            slug: "ttt",
            name: "ttt",
            clusterId: "cluster-2",
            clusterName: "ttt-k3s",
            observedState: "RUNNING",
            desiredReplicas: 1,
            readyReplicas: 1,
            servingReleaseId: "rel-ttt-1",
          },
        ],
      }),
    });
  });

  await page.route("**/api/platform.v1.DeploymentService/GetRuntimeStatus", async (route) => {
    const req = JSON.parse(route.request().postData() || "{}") as { deploymentName?: string };
    const isTtt = req.deploymentName === "ttt";
    const observedAt = new Date(Date.now() + 3000).toISOString();
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        status: {
          observedState: "RUNNING",
          desiredState: "RUN",
          servingReleaseId: isTtt ? "rel-ttt-1" : "rel-default-1",
          desiredReplicas: 1,
          readyReplicas: 1,
          generation: "2",
          observedGeneration: "2",
          lastObservedAt: observedAt,
        },
      }),
    });
  });

  await page.route("**/api/platform.v1.DeploymentService/GetRuntimeMetrics", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ samples: [] }),
    });
  });

  await page.route("**/api/platform.v1.DeploymentService/ListDeployments", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({ deployments: [] }),
    });
  });

  await page.route("**/api/platform.v1.RuntimeConfigService/GetRuntimeConfig", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        config: {
          revision: "1",
          confirmed: true,
          type: "HTTP",
          port: 8080,
          replicas: 1,
          resources: {
            cpuRequestMilli: "100",
            cpuLimitMilli: "500",
            memoryRequestMib: "128",
            memoryLimitMib: "512",
          },
        },
      }),
    });
  });

  await page.route("**/api/platform.v1.DeploymentService/ListRuntimePods", async (route) => {
    const req = JSON.parse(route.request().postData() || "{}") as { deploymentName?: string };
    const isTtt = req.deploymentName === "ttt";
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        clusterName: isTtt ? "ttt-k3s" : "prod-k3s",
        servingReleaseId: isTtt ? "rel-ttt-1" : "rel-default-1",
        pods: [
          {
            name: isTtt ? `${appName}-ttt-pod-0` : `${appName}-default-pod-0`,
            uid: isTtt ? "uid-ttt-0" : "uid-default-0",
            phase: "Running",
            ready: true,
            isCurrentRelease: true,
            servingTraffic: true,
            nodeName: isTtt ? "node-ttt-01" : "node-prod-01",
            podIp: isTtt ? "10.42.9.20" : "10.42.0.10",
            image: "ghcr.io/example-org/sample-web:v1.0.0",
            startedAt: "2026-12-30T10:00:00Z",
            cpuUsageMilli: "120",
            memoryWorkingSetBytes: "67108864",
          },
        ],
      }),
    });
  });

  await page.setViewportSize({ width: 1440, height: 900 });
  const response = await page.goto(`/w/${wsSlug}/apps/${appName}/deployments`);
  expect(response?.headers()["content-security-policy"]).toContain("script-src 'self'");

  const deployTable = page.getByRole("table", { name: "部署列表" });
  const podTable = page.getByRole("table", { name: "运行实例列表" });
  const panel = page.getByRole("region", { name: "部署与运行实例" });
  const switcher = page.getByRole("combobox", { name: "切换部署实例" });

  // Initially default is active: only 1 deployment row (plus 1 expanded pod container row).
  await expect(deployTable).toBeVisible();
  await expect(podTable).toBeVisible();
  await expect(switcher).toBeVisible();
  await expect(deployTable).toContainText("默认部署");
  await expect(deployTable).not.toContainText("ttt");
  await expect(panel).not.toContainText("2 个部署");
  await expect(panel).not.toContainText("当前观测");
  await expect(panel.getByPlaceholder("搜索部署名或集群")).toHaveCount(0);
  await expect(deployTable).toContainText("刚刚");
  await expect(deployTable).not.toContainText("秒后");

  // Switch to ttt via top context selector; ttt renders alone with its pod table expanded by default.
  await switcher.click();
  await page.getByRole("option", { name: /ttt \(ttt\)/ }).click();
  await expect(page).toHaveURL(/deployment=ttt/);
  await expect(deployTable).toContainText("ttt");
  await expect(deployTable).not.toContainText("默认部署");
  await expect(podTable).toBeVisible();
  await expect(podTable.locator(`[title="${appName}-ttt-pod-0"]`)).toBeVisible();
  await expect(podTable).toContainText("node-ttt-01");
  await expect(podTable).toContainText("10.42.9.20");
  await expect(deployTable.locator(":scope > tbody > tr")).toHaveCount(2);
  await expect(deployTable).toContainText("刚刚");
  await expect(deployTable).not.toContainText("秒后");

  // Zero horizontal overflow at 1440x900 for both outer and inner tables and all 4 Pod buttons visible.
  const overflow1440 = await page.evaluate(() => {
    const outer = document.querySelector('table[aria-label="部署列表"]')?.parentElement;
    const inner = document.querySelector('table[aria-label="运行实例列表"]')?.parentElement;
    const podRow = document.querySelector('table[aria-label="运行实例列表"] > tbody > tr');
    const buttons = Array.from(podRow?.querySelectorAll(":scope > td:last-child button") ?? []);
    const named = ["日志", "监控", "终端", "事件"].map((label) => {
      const btn = buttons.find((b) => b.textContent?.trim() === label);
      const rect = btn?.getBoundingClientRect();
      return { label, found: Boolean(btn), height: rect ? Math.round(rect.height) : 0 };
    });
    return {
      pageOverflow: document.documentElement.scrollWidth > window.innerWidth + 1,
      outerOverflow: outer ? outer.scrollWidth > outer.clientWidth + 1 : true,
      innerOverflow: inner ? inner.scrollWidth > inner.clientWidth + 1 : true,
      named,
    };
  });
  expect(overflow1440.pageOverflow, JSON.stringify(overflow1440)).toBe(false);
  expect(overflow1440.outerOverflow, JSON.stringify(overflow1440)).toBe(false);
  expect(overflow1440.innerOverflow, JSON.stringify(overflow1440)).toBe(false);
  for (const nb of overflow1440.named) {
    expect(nb.found && nb.height > 0 && nb.height <= 32, JSON.stringify(overflow1440)).toBe(true);
  }

  // Collapse ttt, then switch back to default: default must render alone and expanded.
  await page.getByRole("button", { name: "收起 Pod 实例" }).click();
  await expect(podTable).toHaveCount(0);
  await switcher.click();
  await page.getByRole("option", { name: /默认部署 \(default\)/ }).click();
  await expect(deployTable).toContainText("默认部署");
  await expect(deployTable).not.toContainText("ttt");
  await expect(podTable).toBeVisible();
  await expect(podTable.locator(`[title="${appName}-default-pod-0"]`)).toBeVisible();
  await expect(podTable).toContainText("node-prod-01");
  await expect(podTable).toContainText("10.42.0.10");
  await expect(deployTable.locator(":scope > tbody > tr")).toHaveCount(2);

  // Verify 375x812 and all standard breakpoints have zero page horizontal overflow.
  await page.setViewportSize({ width: 375, height: 812 });
  const pageOverflow375 = await page.evaluate(() => document.documentElement.scrollWidth > window.innerWidth + 1);
  expect(pageOverflow375).toBe(false);
  await expectCleanResponsiveLayout(page);

  expect(errors).toEqual([]);
});
