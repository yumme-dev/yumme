import { useEffect, useRef, useState } from "react";
import { Link, useParams } from "@tanstack/react-router";
import { useQueryClient } from "@tanstack/react-query";
import { Check, Download, FileArchive, FolderSearch, Hammer, LoaderCircle, UploadCloud, X } from "lucide-react";
import { toast } from "sonner";
import { SourceService, type SourceSnapshot } from "../gen/platform/v1/source_pb";
import { invalidateMethods, useRPC } from "../lib/queries";
import { can, errorMessage, platform } from "../lib/platform";
import { formatBytes } from "../lib/format";
import { snapshotStateMeta } from "../lib/status";
import { useApplication, useCursor } from "./workspaces";
import { buildSubNav } from "./builds";
import { DataTable, Empty, Notice, Pager, QueryState } from "../components/console-kit";
import { CopyableValue } from "../components/copyable-value";
import { RelativeTime } from "../components/relative-time";
import { TableSkeleton } from "../components/skeletons";
import { StatusFromMeta } from "../components/status-badge";
import { Button } from "../components/ui/button";
import { Badge } from "../components/ui/badge";
import { Input } from "../components/ui/input";
import { Label } from "../components/ui/label";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "../components/ui/dialog";

const uploadSteps = ["计算 SHA-256", "申请上传会话", "传输归档包", "校验归档内容"] as const;

// Prefix bare numeric snapshot IDs with semantic context.
function snapshotIdDisplay(id: string): string | undefined {
  if (!id) return undefined;
  return /^\d+$/.test(id) ? `快照 #${id}` : undefined;
}

export function SourcePage() {
  const app = useApplication();
  const { workspaceSlug } = useParams({ strict: false }) as { workspaceSlug: string };
  const { cursor, onPage } = useCursor();
  const client = useQueryClient();
  const fileInputId = "source-file";
  const [file, setFile] = useState<File>();
  const [dockerfile, setDockerfile] = useState("");
  const [dockerfileError, setDockerfileError] = useState("");
  const [dragging, setDragging] = useState(false);
  const [stepIndex, setStepIndex] = useState(-1);
  const [uploadError, setUploadError] = useState("");
  const [freshSnapshot, setFreshSnapshot] = useState<SourceSnapshot>();
  const [inspectId, setInspectId] = useState("");
  const controller = useRef<AbortController | undefined>(undefined);
  const session = useRef<{ fingerprint: string; uploadId: string; transferPath: string; transferred: boolean } | undefined>(undefined);

  const listQuery = useRPC(
    SourceService.method.listSourceSnapshots,
    { workspaceId: app.workspaceId, applicationId: app.id, limit: 24, cursor, readyOnly: false },
    { enabled: can(app, "source:read") },
  );

  useEffect(() => () => controller.current?.abort(), []);

  function pickFile(next: File | undefined) {
    setFile(next);
    setUploadError("");
    setFreshSnapshot(undefined);
    session.current = undefined;
  }

  async function handleUpload(event: React.FormEvent) {
    event.preventDefault();
    if (stepIndex >= 0) return;
    setUploadError("");
    const trimmedDf = dockerfile.trim();
    if (trimmedDf && (trimmedDf.startsWith("/") || trimmedDf.split("/").includes("..") || trimmedDf.includes("\\"))) {
      setUploadError("Dockerfile 路径须为源码包内的安全相对路径。");
      return;
    }
    if (!file) {
      setUploadError("请先选择或拖入 .tar.gz / .tgz 源码包。");
      return;
    }
    if (file.size <= 0 || file.size > 256 * 1024 * 1024) {
      setUploadError("源码包必须大于 0 且不超过 256 MiB；实例可能设有更严格的限制。");
      return;
    }
    if (!file.name.endsWith(".tar.gz") && !file.name.endsWith(".tgz")) {
      setUploadError("请选择 .tar.gz 或 .tgz 格式源码包。");
      return;
    }

    const abort = new AbortController();
    controller.current = abort;
    try {
      setStepIndex(0);
      const sha256 = Array.from(new Uint8Array(await crypto.subtle.digest("SHA-256", await file.arrayBuffer())))
        .map((v) => v.toString(16).padStart(2, "0"))
        .join("");
      if (abort.signal.aborted) throw new Error("已取消上传。");

      const fingerprint = `${sha256}:${file.size}:${trimmedDf}`;
      if (session.current?.fingerprint !== fingerprint) {
        setStepIndex(1);
        const response = await platform.sources.createSourceUpload(
          {
            workspaceId: app.workspaceId,
            applicationId: app.id,
            size: BigInt(file.size),
            sha256,
            dockerfile: trimmedDf,
          },
          { signal: abort.signal },
        );
        if (!response.upload || !response.transferPath) throw new Error("控制面没有返回完整上传会话。");
        session.current = {
          fingerprint,
          uploadId: response.upload.id,
          transferPath: response.transferPath,
          transferred: false,
        };
      }
      const upload = session.current;
      if (!upload) throw new Error("上传会话未建立。");
      if (!upload.transferred) {
        setStepIndex(2);
        await platform.uploadSource(upload.transferPath, file, abort.signal);
        upload.transferred = true;
      }
      setStepIndex(3);
      const completed = await platform.sources.completeSourceUpload(
        { workspaceId: app.workspaceId, applicationId: app.id, uploadId: upload.uploadId },
        { signal: abort.signal },
      );
      if (!completed.snapshot) throw new Error("控制面未返回源码快照，请重试完成校验。");
      setFreshSnapshot(completed.snapshot);
      setFile(undefined);
      session.current = undefined;
      toast.success("源码快照已通过校验，可直接创建构建");
      await invalidateMethods(client, ["ListSourceSnapshots"]);
    } catch (reason) {
      setUploadError(errorMessage(reason));
    } finally {
      setStepIndex(-1);
    }
  }

  if (!can(app, "source:read") && !can(app, "source:upload")) {
    return <Notice>当前账户没有查看或上传此应用源码的权限。</Notice>;
  }

  return (
    <div className="stack">
      {buildSubNav(app, workspaceSlug, "source")}

      {can(app, "source:upload") && (
        <section className="section space-y-5">
          <div>
            <h2 className="section-title">上传源码快照</h2>
            <p className="mt-1 text-xs text-muted-foreground">
              支持 .tar.gz / .tgz（上限 256 MiB，保留 7 天）。含 Dockerfile 时自动使用 BuildKit 构建，否则交由 Railpack 自动识别源码。
            </p>
          </div>

          <form className="space-y-4" onSubmit={(event) => void handleUpload(event)}>
            <div
              onDragOver={(event) => {
                event.preventDefault();
                setDragging(true);
              }}
              onDragLeave={() => setDragging(false)}
              onDrop={(event) => {
                event.preventDefault();
                setDragging(false);
                pickFile(event.dataTransfer.files?.[0]);
              }}
              className={`rounded-lg border-2 border-dashed p-6 text-center transition-colors ${
                dragging
                  ? "border-primary bg-accent/60"
                  : file
                    ? "border-success-border bg-success-surface/30"
                    : "border-border bg-surface-subtle/40 hover:border-border-strong"
              }`}
            >
              <input
                id={fileInputId}
                type="file"
                accept=".tar.gz,.tgz,application/gzip"
                disabled={stepIndex >= 0}
                className="sr-only"
                onChange={(event) => pickFile(event.target.files?.[0])}
              />
              {file ? (
                <div className="flex flex-wrap items-center justify-between gap-3 text-left">
                  <div className="flex min-w-0 items-center gap-3">
                    <span className="flex size-10 shrink-0 items-center justify-center rounded-lg border bg-card text-foreground">
                      <FileArchive className="size-5" />
                    </span>
                    <div className="min-w-0">
                      <p className="truncate text-sm font-medium">{file.name}</p>
                      <p className="text-xs tabular-nums text-muted-foreground">{formatBytes(file.size)}</p>
                    </div>
                  </div>
                  <div className="flex items-center gap-2">
                    <Button type="button" variant="outline" size="sm" disabled={stepIndex >= 0} asChild>
                      <label htmlFor={fileInputId} className="cursor-pointer">
                        重新选择
                      </label>
                    </Button>
                    <Button
                      type="button"
                      variant="ghost"
                      size="icon"
                      className="size-8"
                      aria-label="清除所选文件"
                      disabled={stepIndex >= 0}
                      onClick={() => pickFile(undefined)}
                    >
                      <X className="size-4" />
                    </Button>
                  </div>
                </div>
              ) : (
                <label htmlFor={fileInputId} className="flex cursor-pointer flex-col items-center gap-2">
                  <span className="flex size-10 items-center justify-center rounded-lg border bg-card text-muted-foreground">
                    <UploadCloud className="size-5" />
                  </span>
                  <p className="text-sm font-medium">拖拽 .tar.gz 源码包到此处，或点击浏览文件</p>
                  <p className="text-xs text-muted-foreground">浏览器仅计算摘要并传输原归档，不解析执行源码</p>
                </label>
              )}
            </div>

            <div className="grid gap-4 sm:grid-cols-[minmax(0,1fr)_auto] sm:items-end">
              <div className="space-y-1.5">
                <Label htmlFor="source-dockerfile">Dockerfile 相对路径（选填）</Label>
                <Input
                  id="source-dockerfile"
                  value={dockerfile}
                  disabled={stepIndex >= 0}
                  placeholder="留空时自动检测根目录 Dockerfile 或使用 Railpack"
                  aria-invalid={Boolean(dockerfileError)}
                  className="font-mono text-xs"
                  onBlur={() => {
                    const trimmed = dockerfile.trim();
                    if (!trimmed) {
                      setDockerfileError("");
                    } else if (trimmed.startsWith("/") || trimmed.includes("..")) {
                      setDockerfileError("请填写仓库内的相对路径（不能以 / 开头或包含 ..），留空将自动检测。");
                    } else {
                      setDockerfileError("");
                    }
                  }}
                  onChange={(event) => {
                    const next = event.target.value;
                    setDockerfile(next);
                    if (dockerfileError) {
                      const trimmed = next.trim();
                      setDockerfileError(trimmed && (trimmed.startsWith("/") || trimmed.includes("..")) ? dockerfileError : "");
                    }
                  }}
                />
                {dockerfileError && (
                  <p role="alert" className="text-xs text-destructive">
                    {dockerfileError}
                  </p>
                )}
              </div>
              <Button type="submit" disabled={stepIndex >= 0 || !file}>
                {stepIndex >= 0 ? (
                  <>
                    <LoaderCircle className="animate-spin" />
                    {uploadSteps[stepIndex]}…
                  </>
                ) : (
                  <>
                    <UploadCloud className="size-4" />
                    上传并校验源码
                  </>
                )}
              </Button>
            </div>
            {!file && stepIndex < 0 && (
              <p className="text-xs text-muted-foreground">请先选择或拖入 .tar.gz / .tgz 源码包，即可开始上传与校验。</p>
            )}

            {stepIndex >= 0 && (
              <div className="space-y-3 rounded-lg border bg-surface-subtle/60 p-4">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <ol className="flex flex-wrap items-center gap-3 text-xs">
                    {uploadSteps.map((step, i) => (
                      <li
                        key={step}
                        className={`inline-flex items-center gap-1.5 ${
                          i < stepIndex
                            ? "text-success"
                            : i === stepIndex
                              ? "font-medium text-info"
                              : "text-muted-foreground"
                        }`}
                      >
                        {i < stepIndex ? (
                          <Check className="size-3.5" />
                        ) : i === stepIndex ? (
                          <LoaderCircle className="size-3.5 animate-spin" />
                        ) : (
                          <span className="size-1.5 rounded-full bg-border-strong" />
                        )}
                        {step}
                      </li>
                    ))}
                  </ol>
                  <Button type="button" variant="outline" size="sm" onClick={() => controller.current?.abort()}>
                    停止等待
                  </Button>
                </div>
              </div>
            )}

            {uploadError && <Notice tone="error">{uploadError}</Notice>}
          </form>

          {freshSnapshot && (
            <Notice tone="success">
              <div className="flex flex-wrap items-center justify-between gap-3">
                <span>
                  源码{" "}
                  <code className="inline-code">
                    {snapshotIdDisplay(freshSnapshot.id) ?? freshSnapshot.id}
                  </code>{" "}
                  已校验就绪（{formatBytes(freshSnapshot.compressedBytes)}，共 {freshSnapshot.entryCount.toString()} 项）。
                </span>
                {freshSnapshot.state === "READY" && can(app, "build:write") && (
                  <Button size="sm" asChild>
                    <Link
                      to="/w/$workspaceSlug/apps/$applicationSlug/builds/new"
                      params={{ workspaceSlug, applicationSlug: app.name }}
                      search={{ snapshotId: freshSnapshot.id }}
                    >
                      <Hammer className="size-3.5" />
                      使用此快照创建构建
                    </Link>
                  </Button>
                )}
              </div>
            </Notice>
          )}
        </section>
      )}

      {can(app, "source:read") && (
        <div className="space-y-3">
          <div>
            <h2 className="text-lg font-semibold">源码快照列表</h2>
            <p className="mt-0.5 text-sm text-muted-foreground">
              最近上传并通过服务端校验的源码归档（保留 7 天），可直接选取发起构建或检查归档文件清单。
            </p>
          </div>
          <QueryState query={listQuery} fallback={<TableSkeleton rows={3} cols={5} />}>
            {listQuery.data?.snapshots.length ? (
              <>
                <DataTable
                  label="应用源码快照"
                  rows={listQuery.data.snapshots}
                  columns={[
                    {
                      id: "id",
                      title: "快照 / SHA-256",
                      cell: (snap) => (
                        <div className="space-y-1">
                          <CopyableValue
                            value={snap.id}
                            display={snapshotIdDisplay(snap.id)}
                            label="快照 ID"
                            head={12}
                            tail={6}
                          />
                          <p className="font-mono text-[11px] text-muted-foreground">
                            sha256:{snap.sha256.slice(0, 12)}
                          </p>
                        </div>
                      ),
                    },
                    {
                      id: "state",
                      title: "状态",
                      cell: (snap) => <StatusFromMeta meta={snapshotStateMeta(snap.state)} />,
                    },
                    {
                      id: "meta",
                      title: "构建入口 / 体积",
                      cell: (snap) => (
                        <div className="space-y-1 text-xs">
                          <p>
                            {snap.dockerfile ? (
                              <code className="inline-code">{snap.dockerfile}</code>
                            ) : (
                              <Badge variant="outline">自动识别</Badge>
                            )}
                          </p>
                          <p className="tabular-nums text-muted-foreground">
                            {formatBytes(snap.compressedBytes)}（展开 {formatBytes(snap.expandedBytes)} ·{" "}
                            {snap.entryCount.toString()} 项）
                          </p>
                        </div>
                      ),
                    },
                    {
                      id: "time",
                      title: "上传 / 过期",
                      cell: (snap) => (
                        <div className="space-y-0.5 text-xs text-muted-foreground">
                          <p>
                            上传：<RelativeTime value={snap.createdAt} clampFuture />
                          </p>
                          <p>
                            到期：<RelativeTime value={snap.expiresAt} />
                          </p>
                        </div>
                      ),
                    },
                    {
                      id: "actions",
                      title: "操作",
                      cell: (snap) => (
                        <div className="flex flex-wrap gap-2">
                          <Button variant="outline" size="sm" onClick={() => setInspectId(snap.id)}>
                            <FolderSearch className="size-3.5" />
                            文件清单
                          </Button>
                          {snap.state === "READY" && can(app, "build:write") && (
                            <Button size="sm" asChild>
                              <Link
                                to="/w/$workspaceSlug/apps/$applicationSlug/builds/new"
                                params={{ workspaceSlug, applicationSlug: app.name }}
                                search={{ snapshotId: snap.id }}
                              >
                                创建构建
                              </Link>
                            </Button>
                          )}
                        </div>
                      ),
                    },
                  ]}
                />
                <Pager cursor={cursor} nextCursor={listQuery.data.nextCursor} onPage={onPage} />
              </>
            ) : (
              <Empty
                icon={<FileArchive className="size-5" />}
                title="尚无源码快照"
                description="在上方上传 .tar.gz 源码包，或通过 yumme CLI 从本地目录直接打包上传。"
              />
            )}
          </QueryState>
        </div>
      )}

      {inspectId && <SnapshotDetailDialog snapshotId={inspectId} onClose={() => setInspectId("")} />}
    </div>
  );
}

function SnapshotDetailDialog({ snapshotId, onClose }: { snapshotId: string; onClose: () => void }) {
  const app = useApplication();
  const [filter, setFilter] = useState("");
  const query = useRPC(SourceService.method.getSourceSnapshot, {
    workspaceId: app.workspaceId,
    applicationId: app.id,
    snapshotId,
  });
  const snapshot = query.data?.snapshot;
  const entries = (snapshot?.entries ?? []).filter((e) =>
    filter.trim() ? e.path.toLocaleLowerCase().includes(filter.trim().toLocaleLowerCase()) : true,
  );

  return (
    <Dialog open onOpenChange={(open) => !open && onClose()}>
      <DialogContent className="max-h-[90dvh] w-[calc(100%-2rem)] max-w-2xl overflow-y-auto">
        <DialogHeader>
          <DialogTitle>源码快照详情</DialogTitle>
          <DialogDescription>查看归档校验摘要与前 100 项文件清单（仅展示元数据，不执行源码）。</DialogDescription>
        </DialogHeader>
        <QueryState query={query} empty={!snapshot}>
          {snapshot && (
            <div className="space-y-4">
              <dl className="metadata">
                <div>
                  <dt>快照 ID</dt>
                  <dd>
                    <CopyableValue
                      value={snapshot.id}
                      display={snapshotIdDisplay(snapshot.id)}
                      label="快照 ID"
                      truncate={false}
                    />
                  </dd>
                </div>
                <div>
                  <dt>状态</dt>
                  <dd>
                    <StatusFromMeta meta={snapshotStateMeta(snapshot.state)} />
                  </dd>
                </div>
                <div className="sm:col-span-2">
                  <dt>SHA-256</dt>
                  <dd>
                    <CopyableValue value={snapshot.sha256} label="SHA-256" truncate={false} />
                  </dd>
                </div>
              </dl>

              {query.data?.downloadPath?.startsWith("/transfer/") && (
                <div>
                  <Button variant="outline" size="sm" asChild>
                    <a href={query.data.downloadPath} download>
                      <Download className="size-3.5" />
                      下载原始源码包（{formatBytes(snapshot.compressedBytes)}）
                    </a>
                  </Button>
                </div>
              )}

              <Input
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                placeholder="筛选归档路径…"
                aria-label="筛选归档路径"
                className="h-8 text-xs"
              />
              <DataTable
                label="源码包条目"
                rows={entries.slice(0, 100)}
                columns={[
                  {
                    id: "path",
                    title: "路径",
                    cell: (entry) => (
                      <code className="text-xs">
                        {entry.path}
                        {entry.directory ? "/" : ""}
                      </code>
                    ),
                  },
                  {
                    id: "size",
                    title: "大小",
                    cell: (entry) => (
                      <span className="tabular-nums text-xs text-muted-foreground">
                        {entry.directory ? "目录" : formatBytes(entry.size)}
                      </span>
                    ),
                  },
                ]}
              />
            </div>
          )}
        </QueryState>
      </DialogContent>
    </Dialog>
  );
}
