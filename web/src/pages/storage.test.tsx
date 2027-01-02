import { create } from "@bufbuild/protobuf";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";
import { GetSessionResponseSchema } from "../gen/platform/v1/identity_pb";
import {
  CreateStorageTargetResponseSchema,
  DeleteStorageTargetResponseSchema,
  TestStorageTargetResponseSchema,
  UpdateStorageTargetResponseSchema,
} from "../gen/platform/v1/storage_target_pb";
import { platform } from "../lib/platform";
import { SessionContext } from "../lib/queries";
import { TooltipProvider } from "../components/ui/tooltip";
import { StorageTargetsPage } from "./storage";
import type { ReactNode } from "react";

vi.mock("../components/ui/select", async () => {
  const React = await import("react");
  type SelectState = {
    value?: string;
    disabled?: boolean;
    onValueChange?: (next: string) => void;
    labels: React.MutableRefObject<Map<string, string>>;
  };
  const SelectContext = React.createContext<SelectState>({ labels: { current: new Map() } });
  const textOf = (node: ReactNode): string => {
    if (typeof node === "string" || typeof node === "number") return String(node);
    if (Array.isArray(node)) return node.map(textOf).join("");
    if (React.isValidElement(node)) return textOf((node.props as { children?: ReactNode }).children);
    return "";
  };
  const collectLabels = (node: ReactNode, map: Map<string, string>) => {
    React.Children.forEach(node, (child) => {
      if (!React.isValidElement(child)) return;
      const props = child.props as { value?: string; children?: ReactNode };
      if (typeof props.value === "string") map.set(props.value, textOf(props.children));
      if (props.children) collectLabels(props.children, map);
    });
  };
  const Select = ({
    value,
    disabled,
    onValueChange,
    children,
  }: {
    value?: string;
    disabled?: boolean;
    onValueChange?: (next: string) => void;
    children?: ReactNode;
  }) => {
    const labels = React.useRef(new Map<string, string>());
    labels.current.clear();
    collectLabels(children, labels.current);
    return React.createElement(
      SelectContext.Provider,
      { value: { value, disabled, onValueChange, labels } },
      React.createElement("div", { "data-slot": "select-mock" }, children),
    );
  };
  const SelectTrigger = ({ children, disabled, ...rest }: { children?: ReactNode; disabled?: boolean } & Record<string, unknown>) => {
    const state = React.useContext(SelectContext);
    return React.createElement("button", { type: "button", role: "combobox", disabled: disabled ?? state.disabled, ...rest }, children);
  };
  const SelectValue = ({ placeholder }: { placeholder?: string }) => {
    const state = React.useContext(SelectContext);
    const label = state.value !== undefined ? state.labels.current.get(state.value) ?? state.value : "";
    return React.createElement("span", null, label || placeholder || "");
  };
  const SelectContent = ({ children }: { children?: ReactNode }) =>
    React.createElement("div", { role: "listbox" }, children);
  const SelectItem = ({ value, children }: { value: string; children?: ReactNode }) => {
    const state = React.useContext(SelectContext);
    return React.createElement(
      "button",
      {
        type: "button",
        role: "option",
        "aria-selected": state.value === value,
        onClick: () => {
          if (!state.disabled) state.onValueChange?.(value);
        },
      },
      children,
    );
  };
  return { Select, SelectTrigger, SelectValue, SelectContent, SelectItem };
});

function sessionUser() {
  const session = create(GetSessionResponseSchema, {
    csrfToken: "csrf",
    user: { id: "u1", username: "ops", status: "ACTIVE", authVersion: 1n },
  });
  return session.user!;
}

function mountPage() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  render(
    <QueryClientProvider client={client}>
      <SessionContext.Provider value={sessionUser()}>
        <TooltipProvider>
          <StorageTargetsPage />
        </TooltipProvider>
      </SessionContext.Provider>
    </QueryClientProvider>,
  );
  return client;
}

function targetRecord(overrides: Record<string, unknown> = {}) {
  return {
    id: "st-1",
    name: "异地备份仓库",
    provider: "RUSTFS",
    endpoint: "http://rustfs.internal:9000",
    region: "",
    bucket: "yumme-backups",
    prefix: "prod",
    pathStyle: true,
    accessKeyHint: "AKIA…7f2a",
    encryptionMode: "REQUIRED",
    status: "ACTIVE",
    isBuiltin: false,
    revision: 5n,
    verifiedAt: "2026-01-03T02:00:00Z",
    verifiedRevision: 4n,
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-02T00:00:00Z",
    ...overrides,
  };
}

const builtinRecord = targetRecord({
  id: "builtin",
  name: "系统内置存储",
  provider: "RUSTFS",
  endpoint: "",
  bucket: "yumme-builtin",
  prefix: "",
  accessKeyHint: "builtin@local",
  encryptionMode: "OPTIONAL",
  isBuiltin: true,
  revision: 0n,
  verifiedRevision: 0n,
  verifiedAt: "",
});

function transport(overrides?: (methodName: string) => Record<string, unknown> | undefined) {
  return vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
    const values = overrides?.(method.name)
      ?? (method.name === "ListStorageTargets" ? { targets: [builtinRecord, targetRecord()] } : {});
    return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, values) };
  });
}

afterEach(() => {
  cleanup();
  document.body.style.pointerEvents = "";
  vi.restoreAllMocks();
});

describe("对象存储页面", () => {
  it("渲染对象存储标题且内置系统存储单独展示只读卡片，不带编辑与删除入口", async () => {
    transport();
    mountPage();
    expect(await screen.findByRole("heading", { level: 1, name: "对象存储" })).toBeTruthy();
    expect(screen.queryByText(/备份存储/)).toBeNull();
    const card = await screen.findByRole("region", { name: "系统内置存储" });
    expect(within(card).getByText("系统内置（只读）")).toBeTruthy();
    expect(within(card).getByText("平台维护")).toBeTruthy();
    expect(within(card).queryByText("已就绪")).toBeNull();
    expect(within(card).queryByText("未验证")).toBeNull();
    expect(within(card).getByText(/控制面主存储/)).toBeTruthy();
    expect(within(card).getByText(/builtin@local/)).toBeTruthy();
    expect(within(card).queryByRole("button", { name: "编辑" })).toBeNull();
    expect(within(card).queryByRole("button", { name: "删除" })).toBeNull();
    // 外部目标仍在表格中。
    expect(await screen.findByText("异地备份仓库")).toBeTruthy();
    expect(screen.getByText("强制加密")).toBeTruthy();
  });

  it("列表加载失败展示错误提示", async () => {
    vi.spyOn(platform.transport, "unary").mockImplementation(async (method) => {
      if (method.name === "ListStorageTargets") throw new Error("存储服务不可用");
      return { stream: false, service: method.parent, method, header: new Headers(), trailer: new Headers(), message: create(method.output, {}) };
    });
    mountPage();
    expect(await screen.findByText("存储服务不可用")).toBeTruthy();
    expect(screen.getByRole("button", { name: "重新加载" })).toBeTruthy();
  });

  it("空外部目标列表展示引导文案并保留内置卡片", async () => {
    transport(() => ({ targets: [builtinRecord] }));
    mountPage();
    expect(await screen.findByText("还没有外部存储目标")).toBeTruthy();
    expect(screen.getByRole("region", { name: "系统内置存储" })).toBeTruthy();
  });

  it("新建表单必填项失焦即报错，草稿测试连接携带完整凭据", async () => {
    transport(() => ({ targets: [builtinRecord] }));
    const testTarget = vi.spyOn(platform.storageTargets, "testStorageTarget").mockResolvedValue(
      create(TestStorageTargetResponseSchema, { ok: true, message: "写入探测成功", testedAt: "2026-01-03T09:00:00Z", verifiedRevision: 0n }),
    );
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建存储目标" }));
    const dialog = screen.getByRole("dialog");
    const endpoint = within(dialog).getByLabelText("Endpoint") as HTMLInputElement;
    await user.type(endpoint, "rustfs.internal:9000");
    await user.tab();
    expect(await within(dialog).findByText(/必须以 http:\/\/ 或 https:\/\/ 开头/)).toBeTruthy();
    expect(endpoint.getAttribute("aria-invalid")).toBe("true");

    await user.clear(endpoint);
    await user.type(endpoint, "http://rustfs.internal:9000");
    await user.type(within(dialog).getByLabelText("名称"), "冷备仓库");
    await user.type(within(dialog).getByLabelText(/Bucket/), "yumme-cold");
    await user.type(within(dialog).getByLabelText("Access Key"), "AKTEST123");
    await user.type(within(dialog).getByLabelText("Secret Key"), "secret-456");
    await user.click(within(dialog).getByRole("button", { name: "测试连接" }));
    await waitFor(() => expect(testTarget).toHaveBeenCalledTimes(1));
    expect(testTarget.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      storageTargetId: "",
      expectedRevision: 0n,
      provider: "S3",
      endpoint: "http://rustfs.internal:9000",
      bucket: "yumme-cold",
      accessKey: "AKTEST123",
      secretKey: "secret-456",
    }));
    expect(await within(dialog).findByText(/连接成功/)).toBeTruthy();
    expect(await within(dialog).findByText(/写入探测成功/)).toBeTruthy();
  });

  it("创建存储目标成功后刷新列表", async () => {
    let created = false;
    transport(() => ({ targets: created ? [builtinRecord, targetRecord()] : [builtinRecord] }));
    const createTarget = vi.spyOn(platform.storageTargets, "createStorageTarget").mockImplementation(async () => {
      created = true;
      return create(CreateStorageTargetResponseSchema, { target: targetRecord() });
    });
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "新建存储目标" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("名称"), "冷备仓库");
    await user.click(within(dialog).getByRole("combobox", { name: "提供商" }));
    await user.click(screen.getByRole("option", { name: "MinIO" }));
    await user.type(within(dialog).getByLabelText("Endpoint"), "http://minio.internal:9000");
    await user.type(within(dialog).getByLabelText(/Bucket/), "yumme-cold");
    await user.type(within(dialog).getByLabelText("Access Key"), "AKTEST123");
    await user.type(within(dialog).getByLabelText("Secret Key"), "secret-456");
    await user.click(within(dialog).getByRole("switch", { name: /Path-Style/ }));
    await user.click(within(dialog).getByRole("button", { name: "创建存储目标" }));
    await waitFor(() => expect(createTarget).toHaveBeenCalledTimes(1));
    expect(createTarget.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      provider: "MINIO",
      pathStyle: true,
      accessKey: "AKTEST123",
      encryptionMode: "OPTIONAL",
    }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(await screen.findByText("异地备份仓库")).toBeTruthy();
  });

  it("编辑时提供商锁定、凭据留空保留原值（不携带密钥字段），改状态与加密要求生效", async () => {
    transport();
    const updateTarget = vi.spyOn(platform.storageTargets, "updateStorageTarget").mockResolvedValue(
      create(UpdateStorageTargetResponseSchema, { target: targetRecord() }),
    );
    mountPage();
    const user = userEvent.setup();
    const row = (await screen.findByText("异地备份仓库")).closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    const providerTrigger = within(dialog).getByRole("combobox", { name: "提供商" }) as HTMLButtonElement;
    expect(providerTrigger).toHaveProperty("disabled", true);
    expect(within(dialog).getByText(/当前凭据提示：AKIA…7f2a/)).toBeTruthy();
    const accessKey = within(dialog).getByLabelText("Access Key") as HTMLInputElement;
    const secretKey = within(dialog).getByLabelText("Secret Key") as HTMLInputElement;
    expect(accessKey.value).toBe("");
    expect(secretKey.value).toBe("");

    await user.click(within(dialog).getByRole("combobox", { name: "状态" }));
    await user.click(screen.getByRole("option", { name: "停用" }));
    await user.click(within(dialog).getByRole("combobox", { name: "备份加密要求" }));
    await user.click(screen.getByRole("option", { name: "可选加密" }));
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(updateTarget).toHaveBeenCalledTimes(1));
    const payload = updateTarget.mock.calls[0]?.[0];
    expect(payload).toEqual(expect.objectContaining({
      storageTargetId: "st-1",
      status: "DISABLED",
      encryptionMode: "OPTIONAL",
      expectedRevision: 5n,
      pathStyle: true,
    }));
    // 未填写的凭据保持 undefined，服务端保留已存密钥。
    expect(payload?.accessKey).toBeUndefined();
    expect(payload?.secretKey).toBeUndefined();
  });

  it("编辑时填写凭据即轮换（write-only 提交，不回显明文）", async () => {
    transport();
    const updateTarget = vi.spyOn(platform.storageTargets, "updateStorageTarget").mockResolvedValue(
      create(UpdateStorageTargetResponseSchema, { target: targetRecord() }),
    );
    mountPage();
    const user = userEvent.setup();
    const row = (await screen.findByText("异地备份仓库")).closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    await user.type(within(dialog).getByLabelText("Access Key"), "AKNEW789");
    await user.type(within(dialog).getByLabelText("Secret Key"), "new-secret");
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    await waitFor(() => expect(updateTarget).toHaveBeenCalledTimes(1));
    expect(updateTarget.mock.calls[0]?.[0]).toEqual(expect.objectContaining({
      accessKey: "AKNEW789",
      secretKey: "new-secret",
    }));
    // 明文密钥永远不出现在页面文本中。
    expect(document.body.textContent).not.toContain("new-secret");
  });

  it("严格校验 Bucket 命名、Endpoint 路径与编辑时成对凭据轮换", async () => {
    transport();
    mountPage();
    const user = userEvent.setup();
    const row = (await screen.findByText("异地备份仓库")).closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");

    const bucket = within(dialog).getByLabelText("Bucket") as HTMLInputElement;
    await user.clear(bucket);
    await user.type(bucket, "Bad_Bucket");
    await user.tab();
    expect(await within(dialog).findByText(/3～63 位小写字母/)).toBeTruthy();

    const endpoint = within(dialog).getByLabelText("Endpoint") as HTMLInputElement;
    await user.clear(endpoint);
    await user.type(endpoint, "https://s3.example.com/subpath");
    await user.tab();
    expect(await within(dialog).findByText(/不含路径、凭据、查询参数或片段/)).toBeTruthy();

    await user.type(within(dialog).getByLabelText("Access Key"), "AKONLY");
    await user.click(within(dialog).getByRole("button", { name: "保存更改" }));
    expect(await within(dialog).findByText("轮换凭据时必须同时填写 Access Key 与 Secret Key。")).toBeTruthy();
  });

  it("已保存目标可直接测试连接并展示 verifiedRevision", async () => {
    transport();
    const testTarget = vi.spyOn(platform.storageTargets, "testStorageTarget").mockResolvedValue(
      create(TestStorageTargetResponseSchema, { ok: true, message: "目标可写", testedAt: "2026-01-03T09:00:00Z", verifiedRevision: 6n }),
    );
    mountPage();
    const user = userEvent.setup();
    const row = (await screen.findByText("异地备份仓库")).closest("tr")!;
    await user.click(within(row as HTMLElement).getByRole("button", { name: "编辑" }));
    const dialog = screen.getByRole("dialog");
    await user.click(within(dialog).getByRole("button", { name: "测试连接" }));
    await waitFor(() => expect(testTarget).toHaveBeenCalledWith(expect.objectContaining({ storageTargetId: "st-1", expectedRevision: 5n })));
    expect(await within(dialog).findByText(/修订版本 #6/)).toBeTruthy();
  });

  it("删除目标经二次确认并携带 expectedRevision", async () => {
    transport();
    const deleteTarget = vi.spyOn(platform.storageTargets, "deleteStorageTarget").mockResolvedValue(
      create(DeleteStorageTargetResponseSchema, {}),
    );
    mountPage();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "删除" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByText(/不能再作为备份目的地/)).toBeTruthy();
    await user.click(within(dialog).getByRole("button", { name: "确认" }));
    await waitFor(() => expect(deleteTarget).toHaveBeenCalledWith(expect.objectContaining({ storageTargetId: "st-1", expectedRevision: 5n })));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });
});
