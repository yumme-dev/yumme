// 源码安全上传真实流：合法 tar.gz 上传、快照 READY、SHA-256/大小/条目核对、
// 创建构建页如实展示执行资格前置；路径逃逸与敏感路径包被服务端真实拒绝。
// 归档在 Node 内按 tar 规范手工编码（系统 tar 会规范化或拒绝 `../` 这类非法成员名），
// 通过 setInputFiles 以内存 buffer 提交，全程不产生临时文件。
// 服务端校验语义依据 internal/platform/sourcearchive/inspect.go 与 policy.go：
// 完整校验发生在 completeSourceUpload（Inspect），拒绝文案来自 connect 错误消息原文。
import { createHash } from "node:crypto";
import { gzipSync } from "node:zlib";
import { expect, type Page, test } from "@playwright/test";

const username = process.env.YUMME_E2E_USERNAME;
const password = process.env.YUMME_E2E_PASSWORD;
const run = Date.now().toString(36);
const workspaceName = `e2e 源码空间 ${run}`;
const slug = `e2e-src-${run}`;
const appName = `e2e-src-app-${run}`;
// 执行节点未注册、平台执行策略未配置时，控制面对执行资格查询返回的具体前置文案。
const executionNotReady = "实例尚未配置部署环境";
// YUMME_E2E_CLUSTER_READY=1 targets a live bootstrapped cluster (worker,
// verified registry, and execution policy already active), where build
// qualification must pass instead of showing the not-ready notice.
const clusterReady = process.env.YUMME_E2E_CLUSTER_READY === "1";

// 按 ustar 规范编码单个普通文件成员：512 字节头 + 内容 + 512 对齐填充。
function tarEntry(name: string, body: Buffer): Buffer {
  const header = Buffer.alloc(512, 0);
  header.write(name, 0, "utf8");
  header.write("0000644\0", 100, "utf8"); // mode
  header.write("0000000\0", 108, "utf8"); // uid
  header.write("0000000\0", 116, "utf8"); // gid
  header.write(`${body.length.toString(8).padStart(11, "0")}\0`, 124, "utf8"); // size
  header.write(`${Math.floor(Date.now() / 1000).toString(8).padStart(11, "0")}\0`, 136, "utf8"); // mtime
  header.write("        ", 148, "utf8"); // chksum 先以空格占位参与求和
  header.write("0", 156, "utf8"); // typeflag：普通文件
  header.write("ustar\0", 257, "utf8");
  header.write("00", 263, "utf8");
  let sum = 0;
  for (const byte of header) sum += byte;
  header.write(`${sum.toString(8).padStart(6, "0")}\0 `, 148, "utf8");
  const padded = Buffer.alloc(Math.ceil(body.length / 512) * 512);
  body.copy(padded);
  return Buffer.concat([header, padded]);
}

// gzip 压缩手工 tar：两个全零结束块并补齐到 10240 字节记录大小，尾部保持全零。
function makeTarGz(entries: { name: string; body: string }[]): { buffer: Buffer; sha256: string; expanded: number } {
  const body = Buffer.concat(entries.map((entry) => tarEntry(entry.name, Buffer.from(entry.body, "utf8"))));
  const padded = Buffer.alloc(Math.ceil((body.length + 1024) / 10240) * 10240);
  body.copy(padded);
  const buffer = gzipSync(padded);
  return { buffer, sha256: createHash("sha256").update(buffer).digest("hex"), expanded: padded.length };
}

// 合法包：构建上下文内包含 Dockerfile 与一个小文件（≤ 服务端 256 MiB 限制）。
const legal = makeTarGz([
  { name: "Dockerfile", body: `FROM alpine:3.20\nCOPY main.py /app/main.py\n` },
  { name: "main.py", body: `print("e2e source ${run}")\n` },
]);
// 纯源码包：没有 Dockerfile，构建时由 Railpack 识别。上传阶段不要求 Dockerfile。
const sourceOnly = makeTarGz([
  { name: "package.json", body: `{"name":"e2e-${run}"}\n` },
  { name: "index.js", body: `console.log("e2e source only ${run}")\n` },
]);
// 恶意包 1：tar 成员名路径逃逸（../），服务端 Inspect 必须在 complete 阶段拒绝。
const evilPath = makeTarGz([{ name: "../evil.txt", body: "e2e path escape probe" }]);
// 恶意包 2：平台排除的敏感路径 .env，验证敏感文件拒绝规则真实生效。
const sensitiveFile = makeTarGz([
  { name: "Dockerfile", body: "FROM alpine:3.20\n" },
  { name: ".env", body: `E2E_DEMO_SECRET=${run}\n` },
]);

async function login(page: Page) {
  await page.goto("/login");
  await page.getByLabel("用户名").fill(username!);
  await page.getByLabel("密码", { exact: true }).fill(password!);
  await page.getByRole("button", { name: "登录", exact: true }).click();
  await expect(page.getByRole("heading", { name: "你的工作空间" })).toBeVisible();
}

// 工作空间列表随运行累积且分页每页 24 条；目标行可能落在后续页，逐页查找。
async function findRow(page: Page, pattern: RegExp, label: string) {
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

async function upload(page: Page, archive: { buffer: Buffer }, fileName: string, dockerfile = "") {
  await page.setInputFiles("#source-file", { name: fileName, mimeType: "application/gzip", buffer: archive.buffer });
  // Dockerfile 路径是可选项：留空表示不指定，构建时自动选择；显式填写则要求归档中存在该文件。
  await page.getByLabel("Dockerfile 相对路径（选填）").fill(dockerfile);
  await page.getByRole("button", { name: "上传并校验源码" }).click();
}

test("源码安全上传、快照核对与恶意包真实拒绝", async ({ page }) => {
  test.setTimeout(90_000);
  test.skip(!username || !password, "由父级提供真实实例的 E2E 用户环境变量");
  await login(page);

  // 自建专用空间与应用（跨 spec 不依赖其他用例的时间戳数据）。
  await page.getByRole("button", { name: "账户菜单" }).click();
  await page.getByRole("menuitem", { name: "全局管理" }).click();
  await expect(page.getByRole("heading", { name: "全部工作空间" })).toBeVisible();
  await page.getByRole("button", { name: "创建空间" }).first().click();
  const wsDialog = page.getByRole("dialog");
  await wsDialog.getByLabel("工作空间名称").fill(workspaceName);
  await wsDialog.getByLabel("空间标识").fill(slug);
  await wsDialog.getByLabel("空间说明").fill("E2E 源码上传用工作空间。");
  await wsDialog.getByRole("button", { name: "创建工作空间" }).click();
  await expect(wsDialog).toHaveCount(0, { timeout: 10000 });
  await page.reload();
  await expect(page.getByRole("table", { name: "全部工作空间" }).or(page.getByText("尚无工作空间"))).toBeVisible({ timeout: 10000 });
  await expect(await findRow(page, new RegExp(slug), "新建工作空间")).toBeVisible({ timeout: 10000 });

  await page.goto("/");
  await page.getByRole("link").filter({ hasText: slug }).click();
  await page.getByRole("button", { name: "创建应用" }).first().click();
  const appDialog = page.getByRole("dialog");
  await appDialog.getByLabel("应用名称").fill(appName);
  await appDialog.getByRole("button", { name: "创建并配置" }).click();
  await page.waitForURL(/\/deployments\/runtime-config$/, { timeout: 15000 });

  // 进入源码快照页：上传后直接在「源码快照列表」实时列出，可检查文件清单或一键创建构建。
  await page.getByRole("link", { name: "构建", exact: true }).click();
  await page.getByRole("link", { name: "源码快照", exact: true }).click();
  await expect(page.getByRole("heading", { name: "上传源码快照" })).toBeVisible();
  await expect(page.getByRole("heading", { name: "源码快照列表" })).toBeVisible();

  // 合法包真实上传：浏览器计算 SHA-256，服务端 Inspect 校验归档后返回 READY 快照并刷新列表。
  await upload(page, legal, `e2e-src-${run}.tar.gz`, "Dockerfile");
  const readyNotice = page.getByRole("status").filter({ hasText: "已校验就绪" });
  await expect(readyNotice).toBeVisible({ timeout: 15000 });
  const snapshotId = (await readyNotice.locator("code").first().textContent())!.trim().replace(/^快照 #/, "");
  expect(snapshotId).toMatch(/^[1-9][0-9]*$/);

  // 核对真实 ListSourceSnapshots 返回的行与「文件清单」弹窗内的校验摘要和条目。
  const legalRow = page.getByRole("row", { name: new RegExp(legal.sha256.slice(0, 12)) });
  await expect(legalRow).toBeVisible({ timeout: 10000 });
  await expect(legalRow.getByText("可用")).toBeVisible();
  await expect(legalRow.getByText("Dockerfile")).toBeVisible();
  await legalRow.getByRole("button", { name: "文件清单" }).click();
  const detailDialog = page.getByRole("dialog");
  await expect(detailDialog.getByText(`快照 #${snapshotId}`, { exact: true })).toBeVisible({ timeout: 10000 });
  await expect(detailDialog.getByText(legal.sha256)).toBeVisible();
  await expect(detailDialog.getByRole("row", { name: /Dockerfile/ })).toBeVisible();
  await expect(detailDialog.getByRole("row", { name: /main\.py/ })).toBeVisible();
  await page.keyboard.press("Escape");

  // 使用该快照进入创建构建页：下拉自动选中刚上传的快照，并如实展示执行资格前置。
  await page.getByRole("link", { name: "使用此快照创建构建" }).click();
  await expect(page.getByRole("heading", { name: "创建构建", exact: true })).toBeVisible();
  await expect(page).toHaveURL(new RegExp(`builds/new\\?snapshotId=${snapshotId}$`));
  await expect(page.getByLabel("源码快照")).toContainText(snapshotId);
  if (clusterReady) {
    // Live cluster: the execution policy is configured, so the page shows
    // qualification passed and never the not-ready notice.
    await expect(page.getByText(/当前构建资格通过/)).toBeVisible();
    await expect(page.getByText(executionNotReady)).toHaveCount(0);
  } else {
    // Bare local E2E server: no execution policy, so the not-ready notice
    // shows and qualification never passes.
    await expect(page.getByText(executionNotReady)).toBeVisible();
    await expect(page.getByText("当前构建资格通过")).toHaveCount(0);
  }

  // 恶意包 1（路径逃逸）：服务端在 complete 阶段真实拒绝，展示原始拒绝文案。
  await page.getByRole("link", { name: "源码快照", exact: true }).click();
  await expect(page.getByRole("heading", { name: "上传源码快照" })).toBeVisible();
  await upload(page, evilPath, `e2e-evil-path-${run}.tar.gz`);
  await expect(page.getByRole("alert").filter({ hasText: "源码路径不合法: ../evil.txt" })).toBeVisible({ timeout: 15000 });
  await expect(page.getByText("已校验就绪")).toHaveCount(0);

  // 恶意包 2（平台排除的敏感路径 .env）：同样被服务端真实拒绝。
  await upload(page, sensitiveFile, `e2e-sensitive-${run}.tar.gz`);
  await expect(page.getByRole("alert").filter({ hasText: "源码包含禁止上传的敏感文件: .env" })).toBeVisible({ timeout: 15000 });
  await expect(page.getByText("已校验就绪")).toHaveCount(0);

  // 刷新复核：快照列表中仅有前面合法上传的 READY 快照（恶意包未落为 READY）。
  await page.reload();
  await expect(page.getByRole("table", { name: "应用源码快照" })).toBeVisible({ timeout: 10000 });
  await expect(page.getByRole("row", { name: new RegExp(legal.sha256.slice(0, 12)) }).getByText("可用")).toBeVisible();
  await expect(page.getByRole("row", { name: new RegExp(evilPath.sha256.slice(0, 12)) })).toHaveCount(0);
  await expect(page.getByRole("row", { name: new RegExp(sensitiveFile.sha256.slice(0, 12)) })).toHaveCount(0);

  // 纯源码包（不指定 Dockerfile）：同样得到 READY 快照，列表中标注「自动识别」。
  await upload(page, sourceOnly, `e2e-source-only-${run}.tar.gz`);
  await expect(page.getByRole("status").filter({ hasText: "已校验就绪" })).toBeVisible({ timeout: 15000 });
  const sourceOnlyRow = page.getByRole("row", { name: new RegExp(sourceOnly.sha256.slice(0, 12)) });
  await expect(sourceOnlyRow).toBeVisible({ timeout: 10000 });
  await expect(sourceOnlyRow.getByText("自动识别")).toBeVisible();
  await sourceOnlyRow.getByRole("button", { name: "文件清单" }).click();
  await expect(page.getByRole("dialog").getByRole("row", { name: /package\.json/ })).toBeVisible({ timeout: 10000 });
});
