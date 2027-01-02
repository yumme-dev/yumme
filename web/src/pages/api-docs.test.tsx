import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { TooltipProvider } from "../components/ui/tooltip";
import { ApiDocsPage } from "./api-docs";

const cycleDoc = {
  openapi: "3.1.0",
  info: { title: "Yumme 控制面 API", version: "0.4.0" },
  servers: [{ url: "https://api.example.com" }],
  tags: [{ name: "应用" }, { name: "备份" }],
  paths: {
    "/v1/apps/{appId}": {
      get: {
        operationId: "getApp",
        summary: "查询应用详情",
        tags: ["应用"],
        security: [{ session: [] }],
        parameters: [
          { name: "appId", in: "path", required: true, description: "应用 ID" },
          { name: "verbose", in: "query", required: false, description: "返回扩展字段" },
        ],
        responses: {
          "200": { description: "OK", content: { "application/json": { schema: { $ref: "#/components/schemas/App" } } } },
        },
      },
      delete: {
        operationId: "deleteApp",
        summary: "删除应用",
        tags: ["应用"],
        responses: { "204": { description: "已删除" } },
      },
    },
    "/v1/backups": {
      post: {
        operationId: "createBackup",
        summary: "创建备份",
        tags: ["备份"],
        requestBody: { required: true, content: { "application/json": { schema: { $ref: "#/components/schemas/BackupRequest" } } } },
        responses: {
          "200": { description: "OK", content: { "application/json": { schema: { $ref: "#/components/schemas/Node" } } } },
        },
      },
    },
  },
  components: {
    schemas: {
      App: {
        type: "object",
        title: "App",
        required: ["id"],
        properties: {
          id: { type: "string" },
          name: { type: "string", description: "应用名" },
        },
      },
      BackupRequest: {
        type: "object",
        properties: { backupId: { type: "string" } },
      },
      // 自引用结构，用于验证循环引用防护。
      Node: {
        type: "object",
        properties: {
          child: { $ref: "#/components/schemas/Node" },
          leaf: { type: "string" },
        },
      },
    },
  },
};

function mountPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  render(
    <QueryClientProvider client={client}>
      <TooltipProvider>
        <ApiDocsPage />
      </TooltipProvider>
    </QueryClientProvider>,
  );
  return client;
}

function jsonResponse(body: unknown, ok = true, status = 200) {
  return {
    ok,
    status,
    json: async () => body,
  };
}

beforeEach(() => {
  vi.stubGlobal("fetch", vi.fn(async (input: RequestInfo | URL) => {
    expect(String(input)).toBe("/api/openapi.json");
    return jsonResponse(cycleDoc);
  }));
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("API 文档页面", () => {
  it("加载中展示加载态，成功后展示标题、版本与服务地址", async () => {
    vi.stubGlobal("fetch", vi.fn(() => new Promise<Response>(() => {})));
    mountPage();
    expect(screen.getByText("正在加载 API 文档…")).toBeTruthy();
    cleanup();

    vi.stubGlobal("fetch", vi.fn(async () => jsonResponse(cycleDoc)));
    mountPage();
    expect(await screen.findByRole("heading", { name: "Yumme 控制面 API" })).toBeTruthy();
    expect(screen.getByText(/版本 0\.4\.0/)).toBeTruthy();
    expect(screen.getByText(/api\.example\.com/)).toBeTruthy();
    expect(fetch).toHaveBeenCalledWith("/api/openapi.json", expect.objectContaining({ credentials: "same-origin" }));
  });

  it("加载失败展示可重试的错误提示", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => jsonResponse({ message: "boom" }, false, 503)));
    mountPage();
    expect(await screen.findByText(/无法加载 OpenAPI 文档（HTTP 503）/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "重新加载" })).toBeTruthy();
  });

  it("按标签分组展示接口，方法徽标与鉴权标识正确", async () => {
    mountPage();
    const appGroup = within(await screen.findByRole("region", { name: "接口分组 应用" }));
    expect(appGroup.getAllByText("/v1/apps/{appId}").length).toBe(2);
    expect(appGroup.getByText("GET")).toBeTruthy();
    expect(appGroup.getByText("DELETE")).toBeTruthy();
    const backupGroup = screen.getByRole("region", { name: "接口分组 备份" });
    expect(within(backupGroup).getByText("POST")).toBeTruthy();
    expect(appGroup.getByText("仅登录会话")).toBeTruthy();
    expect(within(backupGroup).queryByText("仅登录会话")).toBeNull();
  });

  it("标签筛选与关键字搜索均能过滤接口列表", async () => {
    mountPage();
    const user = userEvent.setup();
    await screen.findByText("查询应用详情");

    await user.click(screen.getByRole("button", { name: "备份" }));
    expect(screen.queryByText("查询应用详情")).toBeNull();
    expect(screen.getByText("创建备份")).toBeTruthy();

    await user.click(screen.getByRole("button", { name: "全部标签" }));
    expect(screen.getByText("查询应用详情")).toBeTruthy();

    await user.type(screen.getByRole("textbox", { name: "搜索接口" }), "backup");
    expect(screen.queryByText("查询应用详情")).toBeNull();
    expect(screen.getByText("创建备份")).toBeTruthy();

    await user.type(screen.getByRole("textbox", { name: "搜索接口" }), "zzz-none");
    expect(screen.getByText("没有匹配的接口，请调整搜索关键字或标签筛选。")).toBeTruthy();
  });

  it("展开详情展示参数表、请求与响应结构、cURL 示例", async () => {
    mountPage();
    const user = userEvent.setup();
    const writeText = vi.spyOn(navigator.clipboard, "writeText").mockResolvedValue(undefined);
    const appGroup = within(await screen.findByRole("region", { name: "接口分组 应用" }));
    await user.click(appGroup.getAllByRole("button", { name: "查看详情" })[0]!);
    const detail = screen.getByText("路径与查询参数").closest("div")!.parentElement!;
    const paramTable = within(detail as HTMLElement).getByRole("table");
    expect(within(paramTable).getByText("appId")).toBeTruthy();
    expect(within(paramTable).getByText("verbose")).toBeTruthy();
    expect(within(detail as HTMLElement).getByText(/"id": \{/)).toBeTruthy();
    expect(within(detail as HTMLElement).getByText(/"name"/)).toBeTruthy();
    const curlList = within(detail as HTMLElement).getAllByText(/curl -X GET/);
    expect(curlList).toHaveLength(1);
    const fullCurl = curlList[0]!.textContent ?? "";
    expect(fullCurl).toContain("/v1/apps/{appId}");
    await user.click(within(detail as HTMLElement).getByRole("button", { name: "复制cURL 示例" }));
    expect(writeText).toHaveBeenCalledWith(fullCurl);
    const collapsible = screen.getByRole("button", { name: "收起详情" });
    expect(collapsible.getAttribute("aria-expanded")).toBe("true");
    await user.click(collapsible);
    expect(screen.queryByText("路径与查询参数")).toBeNull();
    // 收起后 GET 与 DELETE 两行恢复各自的"查看详情"按钮。
    expect(screen.getAllByRole("button", { name: "查看详情" }).length).toBe(3);
  });

  it("响应结构解析 $ref 并在自引用处触发循环引用防护", async () => {
    mountPage();
    const user = userEvent.setup();
    await screen.findByText("创建备份");
    await user.click(within(screen.getByRole("region", { name: "接口分组 备份" })).getByRole("button", { name: "查看详情" }));
    const detail = screen.getByText("请求体结构").closest("div")!.parentElement!;
    // BackupRequest 经 $ref 解析后展开为具体属性。
    expect(within(detail as HTMLElement).getByText(/"backupId": \{/)).toBeTruthy();
    // Node 自引用被循环防护截断，不再无限展开。
    expect(within(detail as HTMLElement).getByText(/"\$circularRef": "Node"/)).toBeTruthy();
    expect(within(detail as HTMLElement).getByText(/"leaf": \{/)).toBeTruthy();
  });

  it("下载 OpenAPI JSON 按钮生成同名 Blob 下载", async () => {
    const createObjectURL = vi.fn((_obj: Blob | MediaSource) => "blob:mock");
    const revokeObjectURL = vi.fn();
    URL.createObjectURL = createObjectURL as unknown as typeof URL.createObjectURL;
    URL.revokeObjectURL = revokeObjectURL as unknown as typeof URL.revokeObjectURL;
    const clickSpy = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    mountPage();
    const user = userEvent.setup();
    await screen.findByRole("heading", { name: "Yumme 控制面 API" });
    await user.click(screen.getByRole("button", { name: "下载 OpenAPI JSON" }));
    expect(createObjectURL).toHaveBeenCalledTimes(1);
    const blob = createObjectURL.mock.calls[0]?.[0] as Blob;
    expect(blob.type).toBe("application/json");
    expect(clickSpy).toHaveBeenCalledTimes(1);
    expect(revokeObjectURL).toHaveBeenCalledWith("blob:mock");
  });

  it("fetch 缺少响应体时按错误处理", async () => {
    vi.stubGlobal("fetch", vi.fn(async () => ({ ok: true, status: 200, json: async () => { throw new Error("broken JSON"); } })));
    mountPage();
    expect(await screen.findByText("broken JSON")).toBeTruthy();
  });

  it("按 OpenAPI security 语义准确渲染鉴权徽标", async () => {
    const authDoc = {
      openapi: "3.1.0",
      info: { title: "Auth Matrix API", version: "1.0.0" },
      tags: [{ name: "鉴权" }],
      paths: {
        "/rpc/public": {
          post: { operationId: "pub", summary: "完全公开", tags: ["鉴权"], security: [], responses: { "200": { description: "OK" } } },
        },
        "/rpc/optional": {
          post: {
            operationId: "opt",
            summary: "可选鉴权",
            tags: ["鉴权"],
            security: [{}, { bearerAuth: [] }, { sessionCookie: [] }],
            responses: { "200": { description: "OK" } },
          },
        },
        "/rpc/dual": {
          post: {
            operationId: "dual",
            summary: "双鉴权",
            tags: ["鉴权"],
            security: [{ sessionCookie: [] }, { bearerAuth: [] }],
            responses: { "200": { description: "OK" } },
          },
        },
        "/rpc/bearer": {
          post: {
            operationId: "bearer",
            summary: "仅令牌",
            tags: ["鉴权"],
            security: [{ bearerAuth: [] }],
            responses: { "200": { description: "OK" } },
          },
        },
        "/rpc/session": {
          post: {
            operationId: "session",
            summary: "仅会话",
            tags: ["鉴权"],
            security: [{ sessionCookie: [] }],
            responses: { "200": { description: "OK" } },
          },
        },
      },
      components: { schemas: {} },
    };
    vi.stubGlobal("fetch", vi.fn(async () => jsonResponse(authDoc)));
    mountPage();
    const pubRow = (await screen.findByText("/rpc/public")).closest("article")!;
    expect(within(pubRow).queryByText(/会话|Bearer|公开（可选鉴权）/)).toBeNull();
    const optRow = screen.getByText("/rpc/optional").closest("article")!;
    const optBadge = within(optRow).getByText("公开（可选鉴权）");
    expect(optBadge.querySelector("svg")).toBeNull();
    const dualRow = screen.getByText("/rpc/dual").closest("article")!;
    expect(within(dualRow).getByText("会话或 Bearer 令牌")).toBeTruthy();
    const bearerRow = screen.getByText("/rpc/bearer").closest("article")!;
    expect(within(bearerRow).getByText("Bearer 令牌")).toBeTruthy();
    const sessionRow = screen.getByText("/rpc/session").closest("article")!;
    expect(within(sessionRow).getByText("仅登录会话")).toBeTruthy();
  });
});
