// End-to-end cluster, registry, environment CRUD, and multi-env / multi-deployment UI flows.
import { expect, type Page, test } from "@playwright/test";
import { expectCleanResponsiveLayout } from "./layout-checks";

const username = process.env.YUMME_E2E_USERNAME;
const password = process.env.YUMME_E2E_PASSWORD;
const run = Date.now().toString(36);
const clusterName = `E2E 集群 ${run}`;
const workerId = `e2e-worker-${run}`;
const registryName = `E2E 仓库 ${run}`;
const workspaceName = `e2e 环境空间 ${run}`;
const workspaceSlug = `e2e-env-ws-${run}`;
const appName = `e2e-env-app-${run}`;

async function login(page: Page) {
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
}

async function createEnvironment(
  page: Page,
  opts: { slug: string; name: string; baseDomain: string; makeDefault?: boolean },
) {
  await page.getByRole("button", { name: "新建环境" }).first().click();
  const dialog = page.getByRole("dialog");
  await dialog.locator("#create-env-slug").fill(opts.slug);
  await dialog.locator("#create-env-name").fill(opts.name);
  await dialog.getByLabel(new RegExp(clusterName)).check();
  await dialog.getByRole("combobox", { name: "输出镜像仓库" }).click();
  await page.getByRole("option", { name: new RegExp(registryName) }).click();
  await dialog.locator("#create-env-base-domain").fill(opts.baseDomain);
  if (opts.makeDefault) {
    await dialog.getByRole("switch", { name: "设为默认环境" }).click();
  }
  await dialog.getByRole("button", { name: "创建环境" }).click();
  await expect(dialog).toBeHidden({ timeout: 10000 });
}

test("cluster, registry, environment CRUD and multi-env/multi-deployment auto-hide flow", async ({ page }) => {
  test.setTimeout(120_000);
  test.skip(!username || !password, "Requires E2E admin credentials from environment");
  await login(page);

  // 1. Register a cluster and edit its capacity.
  await page.goto("/platform/clusters");
  await page.getByRole("button", { name: "登记集群" }).first().click();
  const clusterDialog = page.getByRole("dialog");
  await clusterDialog.getByLabel("集群名称").fill(clusterName);
  await clusterDialog.getByLabel("Worker 身份标识").fill(workerId);
  await clusterDialog.getByRole("button", { name: "登记集群" }).click();
  await expect(clusterDialog).toBeHidden({ timeout: 10000 });

  await page.reload();
  let clusterRow = page.getByRole("row", { name: new RegExp(clusterName) });
  await expect(clusterRow).toBeVisible();
  await clusterRow.getByRole("button", { name: "编辑" }).click();
  const editClusterDialog = page.getByRole("dialog");
  await editClusterDialog.getByLabel("任务容量").fill("2");
  await editClusterDialog.getByRole("button", { name: "保存集群设置" }).click();
  await expect(editClusterDialog).toBeHidden({ timeout: 10000 });

  await page.reload();
  clusterRow = page.getByRole("row", { name: new RegExp(clusterName) });
  await expect(clusterRow).toBeVisible();
  await clusterRow.getByRole("button", { name: "编辑" }).click();
  await expect(page.getByRole("dialog").getByLabel("任务容量")).toHaveValue("2");
  await page.keyboard.press("Escape");

  // 2. Add a registry connection and verify persistence.
  await page.goto("/platform/registries");
  await page.getByRole("button", { name: "添加仓库" }).first().click();
  const regDialog = page.getByRole("dialog");
  await regDialog.getByLabel("仓库连接名称").fill(registryName);
  await regDialog.getByLabel("Registry HTTPS 地址").fill("https://registry.example.com");
  await regDialog.getByLabel("仓库命名空间 / 前缀").fill("e2e-apps");
  await regDialog.getByRole("button", { name: "添加仓库连接" }).click();
  await expect(regDialog).toBeHidden({ timeout: 10000 });

  await page.reload();
  await expect(page.getByRole("row", { name: new RegExp(registryName) })).toBeVisible();

  // 3. Create staging (default), prod, and a disposable qa-tmp environment; delete qa-tmp.
  await page.goto("/platform/environments");
  await expect(page.getByRole("heading", { name: "环境与集群", exact: true })).toBeVisible();
  await createEnvironment(page, { slug: "staging", name: "预发环境", baseDomain: "staging.apps.example.com", makeDefault: true });
  await createEnvironment(page, { slug: "prod", name: "生产环境", baseDomain: "prod.apps.example.com" });
  await createEnvironment(page, { slug: "qa-tmp", name: "临时验证", baseDomain: "qa.apps.example.com" });

  await page.reload();
  await expect(page.getByRole("row", { name: /staging/ })).toBeVisible();
  await expect(page.getByRole("row", { name: /prod/ })).toBeVisible();
  const tmpRow = page.getByRole("row", { name: /qa-tmp/ });
  await expect(tmpRow).toBeVisible();
  await tmpRow.getByRole("button", { name: "删除" }).click();
  const delEnvDialog = page.getByRole("dialog");
  await delEnvDialog.getByRole("button", { name: "确认" }).click();
  await expect(delEnvDialog).toBeHidden({ timeout: 10000 });
  await page.reload();
  await expect(page.getByRole("row", { name: /qa-tmp/ })).toHaveCount(0);
  await expectCleanResponsiveLayout(page);

  // 4. Create workspace + app and verify single-target auto-hide vs multi-env/multi-deploy switchers.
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

  // Only one environment and one default deployment exist -> both dropdowns stay hidden.
  await expect(page.getByRole("combobox", { name: "切换部署环境" })).toHaveCount(0);
  await expect(page.getByRole("combobox", { name: "切换部署实例" })).toHaveCount(0);

  // Enable prod environment -> environment selector becomes visible and updates URL ?env=.
  await page.getByRole("button", { name: "管理部署与环境" }).click();
  await page.getByRole("menuitem", { name: "启用环境" }).click();
  const enableDialog = page.getByRole("dialog");
  await expect(enableDialog.getByRole("heading", { name: "启用部署环境" })).toBeVisible();
  await enableDialog.getByRole("button", { name: "确认启用" }).click();
  await expect(enableDialog).toBeHidden({ timeout: 10000 });

  await page.reload();
  const envSelect = page.getByRole("combobox", { name: "切换部署环境" });
  await expect(envSelect).toBeVisible({ timeout: 10000 });
  await envSelect.click();
  await page.getByRole("option", { name: /staging/ }).click();
  await expect(page).toHaveURL(/env=staging/);
  await envSelect.click();
  await page.getByRole("option", { name: /prod/ }).click();
  await expect(page).toHaveURL(/env=prod/);

  // Create canary deployment -> single-cluster auto-selection text is shown, deployment switcher appears.
  await page.getByRole("button", { name: "管理部署与环境" }).click();
  await page.getByRole("menuitem", { name: "新建部署" }).click();
  const createDepDialog = page.getByRole("dialog");
  await expect(createDepDialog.getByText(new RegExp(`将部署到 ${clusterName}，创建后不可更改`))).toBeVisible();
  await createDepDialog.locator("#create-deploy-slug").fill("canary");
  await createDepDialog.locator("#create-deploy-name").fill("金丝雀实例");
  await createDepDialog.getByRole("button", { name: "创建部署" }).click();
  await expect(createDepDialog).toBeHidden({ timeout: 10000 });

  const deploySelect = page.getByRole("combobox", { name: "切换部署实例" });
  await expect(deploySelect).toBeVisible({ timeout: 10000 });
  await expect(page).toHaveURL(/deployment=canary/);
  await expectCleanResponsiveLayout(page);

  // Verify the upper-lower linked runtime observation workbench and responsive layout.
  await page.getByRole("link", { name: "运行观测", exact: true }).click();
  await expect(page.getByRole("table", { name: "部署列表" })).toBeVisible({ timeout: 10000 });
  const collapsePods = page.getByRole("button", { name: "收起 Pod 实例" }).first();
  await expect(collapsePods).toBeVisible();
  await collapsePods.click();
  const expandPods = page.getByRole("button", { name: "展开 Pod 实例" }).first();
  await expect(expandPods).toBeVisible();
  await expandPods.click();
  await expect(page.getByRole("button", { name: "收起 Pod 实例" }).first()).toBeVisible();
  await expect(page.getByRole("tab", { name: "基础监控" })).toBeVisible();
  await expect(page.getByRole("tab", { name: "运行日志" })).toBeVisible();
  await expect(page.getByRole("tab", { name: "容器终端" })).toBeVisible();
  await page.getByRole("tab", { name: "运行日志" }).click();
  await expect(page).toHaveURL(/tab=logs/);
  await page.getByRole("tab", { name: "容器终端" }).click();
  await expect(page).toHaveURL(/tab=terminal/);
  await page.getByRole("tab", { name: "基础监控" }).click();
  await expect(page).toHaveURL(/tab=metrics/);
  await expectCleanResponsiveLayout(page);
  await page.getByRole("link", { name: "运行配置", exact: true }).click();
  await expect(page.getByRole("combobox", { name: "切换部署实例" })).toBeVisible({ timeout: 10000 });

  // Edit canary display name and verify persistence.
  await page.getByRole("button", { name: "管理部署与环境" }).click();
  await page.getByRole("menuitem", { name: "编辑当前部署" }).click();
  const editDepDialog = page.getByRole("dialog");
  await editDepDialog.locator("#edit-deploy-name").fill("金丝雀实例-已更新");
  await editDepDialog.getByRole("button", { name: "保存更改" }).click();
  await expect(editDepDialog).toBeHidden({ timeout: 10000 });
  await page.reload();
  await expect(page.getByRole("combobox", { name: "切换部署实例" })).toContainText("金丝雀实例-已更新");

  // Delete canary deployment and verify single-deployment selector hides again.
  await page.getByRole("button", { name: "管理部署与环境" }).click();
  await page.getByRole("menuitem", { name: "删除当前部署" }).click();
  const delDepDialog = page.getByRole("dialog");
  await delDepDialog.locator("#delete-deploy-confirm").fill("canary");
  await delDepDialog.getByRole("button", { name: "确认删除" }).click();
  await expect(delDepDialog).toBeHidden({ timeout: 10000 });

  await page.reload();
  await expect(page.getByRole("combobox", { name: "切换部署实例" })).toHaveCount(0);
});
