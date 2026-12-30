// 宿主构建执行路径：worker 进程直接驱动节点级 rootless BuildKit 守护。
// 背景（2026-11-13 实机验收发现）：k8s pod 内嵌套 rootless 被 containerd 锁定
// 挂载与默认 seccomp 双重封锁，privileged 方案违背安全不变量；经负责人确认，
// 构建改由宿主 rootless BuildKit 常驻守护承担（专用系统用户 + systemd user 服务）。
// 隔离语义如实声明：依赖 Linux userns rootless 隔离与专用守护用户，弱于 pod
// 容器边界；部署仍走 Kubernetes pod（restricted PSA），不随本路径放宽。
// 事件/日志/摘要协议与 pod 路径完全一致：ACCEPTED（宿主稳定 UID）→
// 分块日志（maxLogChunk，与 domains/build.MaxLogChunk 保持一致）→ SUCCEEDED（metadata digest）或 FAILED。
package workerexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/buildrunner"
	"github.com/yumme-dev/yumme/internal/infra/gitclone"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"
)

// hostJobUIDPrefix 标记宿主构建的稳定 UID：同一 attempt 的 RECONCILE 复用同值，
// 控制面据此去重；它不对应任何 Kubernetes UID，仅是协议内的稳定标识。
const hostJobUIDPrefix = "host-"

// HostBuildFixedMetadataPath 是宿主构建的 metadata 固定路径：与 buildrunner
// 固定契约同值，构建在守护进程（专用用户）侧写入，worker（root）读取。
const HostBuildFixedMetadataPath = "/workspace/buildkit-metadata.json"

// hostBuildWorkspace 是宿主构建的固定工作根：源码由 worker(root) 准备
// （世界可读），metadata 由守护（专用用户）写入。
const hostBuildWorkspace = "/workspace"

// hostSourceAuthDir 是宿主构建源码授权的固定契约目录：快照构建令牌位于
// hostSourceAuthDir/source-token，GIT 克隆的临时 askpass 脚本也写入其中。
const hostSourceAuthDir = "/run/source-auth"

// hostBuildSourceDir 是宿主构建的固定源码目录：快照解包与 GIT 克隆共用。
const hostBuildSourceDir = hostBuildWorkspace + "/source"

type hostBuildExecution struct {
	cancel context.CancelFunc
	done   chan struct{}
	jobUID string
}

// attemptDirName derives the per-attempt directory name under the host build
// roots. Only [A-Za-z0-9._-] survives, traversal shapes are rejected, and the
// result is bounded, so a hostile attempt ID can never escape the roots that
// concurrent builds share.
func attemptDirName(attemptID string) (string, error) {
	const maxAttemptIDRunes = 128
	id := strings.TrimSpace(attemptID)
	if id == "" || len(id) > maxAttemptIDRunes || id == "." || id == ".." || strings.Contains(id, "..") {
		return "", fmt.Errorf("workerexec: attempt 标识无法映射为安全目录名 %q", attemptID)
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return "", fmt.Errorf("workerexec: attempt 标识包含不安全字符 %q", attemptID)
		}
	}
	return "attempt-" + id, nil
}

// hostBuildRoots resolves the per-attempt directory roots from Options, keeping
// the fixed Pod-era locations when the overrides are unset.
func (e *Executor) hostBuildRoots() (workspaceRoot, sourceAuthRoot, buildAuthRoot string) {
	workspaceRoot = e.options.BuildWorkspaceRoot
	if workspaceRoot == "" {
		workspaceRoot = hostBuildWorkspace
	}
	sourceAuthRoot = e.options.SourceAuthRoot
	if sourceAuthRoot == "" {
		sourceAuthRoot = hostSourceAuthDir
	}
	buildAuthRoot = e.options.BuildAuthRoot
	if buildAuthRoot == "" {
		buildAuthRoot = buildrunner.BuildAuthDir
	}
	return workspaceRoot, sourceAuthRoot, buildAuthRoot
}

func (e *Executor) hostJobUID(task kube.BuildTask) string {
	return hostJobUIDPrefix + task.StableJobName
}

// runHostBuild 驱动一次宿主构建：ACCEPTED → 源码准备（限界下载+SHA 校验）→
// buildctl 提交 → 分块日志 → SUCCEEDED/FAILED。RECONCILE 复用同一路径：
// BuildKit 层缓存使重放廉价，事件由控制面按稳定 UID 去重。
func (e *Executor) runHostBuild(ctx context.Context, command *platformv1.WorkerBuildCommand, task kube.BuildTask, emitter Emitter) error {
	if e.options.BuildKitAddr == "" || e.options.HostBuildCtl == "" {
		return errors.New("workerexec: 宿主构建缺少 --buildkit-addr/--buildctl-path（失败关闭）")
	}
	jobUID := e.hostJobUID(task)
	if command.Action == "RECONCILE" && command.JobUid != "" {
		// 控制面已持久化宿主稳定 UID：沿用，绝不发明新值。
		jobUID = command.JobUid
	}
	e.hostBuildMu.Lock()
	// 受理后控制面可能同时下发 RECONCILE，已有执行会自行上报，不重复操作固定工作目录。
	if existing := e.hostBuildExecutions[task.AttemptID]; existing != nil {
		runningJobUID := existing.jobUID
		e.hostBuildMu.Unlock()
		if command.Action == "RECONCILE" {
			// 在途任务若长时间无新日志（如拉取基础镜像或规划阶段联网），控制面在 90s 后会下发 RECONCILE；
			// 上报 RUNNING 刷新活跃时间并退出 RECONCILING，避免仍在执行的构建 5 分钟后被误判为 LOST。
			return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "RUNNING", JobUid: runningJobUID})
		}
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	if command.DeadlineUnix > 0 {
		// Enforce the control-plane build deadline at the worker: expired builds
		// unwind via ctx before Acquire and never start a doomed buildctl run.
		deadlineCtx, deadlineCancel := context.WithDeadline(ctx, time.Unix(command.DeadlineUnix, 0))
		defer deadlineCancel()
		ctx = deadlineCtx
	}
	execution := &hostBuildExecution{cancel: cancel, done: make(chan struct{}), jobUID: jobUID}
	e.hostBuildExecutions[task.AttemptID] = execution
	e.hostBuildMu.Unlock()
	defer func() {
		cancel()
		e.hostBuildMu.Lock()
		delete(e.hostBuildExecutions, task.AttemptID)
		close(execution.done)
		e.hostBuildMu.Unlock()
	}()
	if command.Action == "RUN" {
		if err := emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "ACCEPTED", JobUid: jobUID}); err != nil {
			return err
		}
	}
	// 并发槽位由 BuildKit pool 分发（多节点发现 + 缓存感知粘性路由），取代旧的全局单槽：
	// 不同应用可真正并行，各自使用互不干扰的 attempt 隔离目录。AcquireForPlatform
	// applies strict multi-arch routing: a linux/arm64 build only lands on an
	// arm64 BuildKit node, and the pool fails fast when no backend matches.
	targetAddr, _, release, err := e.buildPool.AcquireForPlatform(ctx, task.ApplicationID, task.Platform)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	err = e.hostBuildRun(ctx, command, task, jobUID, emitter, targetAddr)
	if err != nil {
		// 可运维性：错误携带 attempt 标识，区分并发/重试中的多个构建。
		return fmt.Errorf("workerexec: 宿主构建 %s: %w", command.AttemptId, err)
	}
	return nil
}

// SweepOrphanBuildDirs removes leftover attempt-* subdirectories under the
// build workspace, source-auth and build-auth roots. It runs once at executor
// init (worker startup) when no builds are active: a crashed worker leaves
// attempt directories behind (extracted sources, secrets, metadata) and they
// must not accumulate forever. The parent roots themselves are never removed;
// unset roots are skipped. Sweep failures are reported but never fatal.
func (e *Executor) SweepOrphanBuildDirs() error {
	var firstErr error
	for _, root := range []string{e.options.BuildWorkspaceRoot, e.options.SourceAuthRoot, e.options.BuildAuthRoot} {
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("workerexec: 清理孤儿构建目录失败: %w", err)
			}
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "attempt-") {
				continue
			}
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("workerexec: 清理孤儿构建目录失败: %w", err)
			}
		}
	}
	return firstErr
}

// hostBuildArgsAt 生成交给固定校验器的 buildctl 参数（attempt 隔离坐标）；args[0] 是校验契约
// 的子命令标记。零值 BuildPaths 保持固定 Pod 布局，供既有调用方与固定布局测试使用。
func hostBuildArgsAt(task kube.BuildTask, bp buildrunner.BuildPaths) []string {
	workspace := bp.Workspace
	if workspace == "" {
		workspace = hostBuildWorkspace
	}
	buildAuth := bp.BuildAuth
	if buildAuth == "" {
		buildAuth = buildrunner.BuildAuthDir
	}
	metadata := bp.Metadata
	if metadata == "" {
		metadata = HostBuildFixedMetadataPath
	}
	args := []string{"build", "--frontend=dockerfile.v0",
		"--metadata-file=" + metadata,
		"--local=context=" + filepath.Join(workspace, "source", task.Context),
		"--local=dockerfile=" + filepath.Join(workspace, "source", filepath.Dir(task.Dockerfile)),
		"--opt=filename=" + filepath.Base(task.Dockerfile),
		"--opt=platform=" + task.Platform,
		"--output=type=image,name=" + task.ImageTag + ",push=true"}
	if task.Target != "" {
		args = append(args, "--opt=target="+task.Target)
	}
	for _, key := range sortedBuildArgKeys(task.BuildArgs) {
		args = append(args, "--opt=build-arg:"+key+"="+task.BuildArgs[key])
	}
	for i, secret := range task.Secrets {
		args = append(args, "--secret=id="+secret.ID+",src="+filepath.Join(buildAuth, "secret-"+strconv.Itoa(i)))
	}
	return args
}

// hostBuildArgs 生成交给固定校验器的 buildctl 参数；args[0] 是校验契约的子命令标记。
func hostBuildArgs(task kube.BuildTask) []string {
	return hostBuildArgsAt(task, buildrunner.BuildPaths{})
}

// appendBuildCacheArgs 按 task.RegistryCacheMode（off/min/max）把成对的
// --import-cache/--export-cache 注册表缓存参数追加到 args；off/空值不变。
// 追加发生在 ValidateBuildArgsAt 之前，让固定校验器核对匹配的缓存参数对。
func appendBuildCacheArgs(args []string, task kube.BuildTask) ([]string, error) {
	cacheArgs, err := buildrunner.BuildCacheArgs(task.ImageTag, task.Platform, task.RegistryCacheMode)
	if err != nil {
		return nil, fmt.Errorf("workerexec: 注册表缓存参数无效: %w", err)
	}
	return append(args, cacheArgs...), nil
}

// prepareHostBuildArgs 是 hostBuildRun 的唯一参数装配点：Railpack 路径由
// hostRailpackArgsAt 在生成参数时追加注册表缓存参数，Dockerfile 路径在此追加。
// 两条路径都保证缓存参数恰好追加一次（此前两条路径各追加一次，min/max 模式
// 产生重复 flag 被固定校验器拒绝），随后 hostBuildRun 的固定校验器统一核对。
func (e *Executor) prepareHostBuildArgs(task kube.BuildTask, bp buildrunner.BuildPaths) ([]string, []buildrunner.RailpackMount, error) {
	if task.Method == kube.MethodRailpack {
		args, mounts, err := e.hostRailpackArgsAt(task, bp)
		if err != nil {
			return nil, nil, fmt.Errorf("workerexec: Railpack 构建参数无效: %w", err)
		}
		return args, mounts, nil
	}
	args, err := appendBuildCacheArgs(hostBuildArgsAt(task, bp), task)
	if err != nil {
		return nil, nil, err
	}
	return args, nil, nil
}

// writeHostSecrets 把构建密钥写成 dir 下的 secret-<序号> 文件。目录先整体清掉
// （上次异常退出可能残留旧密钥），再以 0700 重建，文件 0600；没有密钥时不创建目录。
// buildctl 在客户端读取这些文件并经会话交给守护进程，守护用户不需要读取权限。
func writeHostSecrets(dir string, secrets []kube.BuildSecret) error {
	files := make([]hostMountFile, 0, len(secrets))
	for i, secret := range secrets {
		files = append(files, hostMountFile{name: "secret-" + strconv.Itoa(i), value: secret.Value})
	}
	return writeHostFiles(dir, files)
}

// writeHostMounts 写 Railpack 路径的挂载文件：构建密钥为 secret-<序号>，非敏感构建参数为 arg-<序号>，
// 目录与权限规则和 writeHostSecrets 相同。
func writeHostMounts(dir string, mounts []buildrunner.RailpackMount) error {
	files := make([]hostMountFile, 0, len(mounts))
	for _, mount := range mounts {
		files = append(files, hostMountFile{name: mount.File, value: mount.Value})
	}
	return writeHostFiles(dir, files)
}

type hostMountFile struct {
	name  string
	value []byte
}

// clearDirContents 清空固定契约目录的全部内容但保留目录本身。
// 背景（2026-12-12 实机验收发现）：全容器化部署下 /run/build-auth 等固定路径是
// worker Pod 的 emptyDir 挂载点，挂载点不可 unlink，RemoveAll 整目录必然
// permission denied；宿主二进制部署下该路径是普通目录。本函数对两种形态都正确：
// 目录不存在视为已清理，存在则只删除子条目。
func clearDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func writeHostFiles(dir string, files []hostMountFile) error {
	// 固定契约目录本身保留（容器化部署下是挂载点），只清空内容。
	if err := clearDirContents(dir); err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	// MkdirAll 受 umask 影响，显式设置才能保证 0700。容器化部署下该目录是 kubelet
	// 建立的挂载点（属主 root、组为 fsGroup=运行身份），非属主进程 chmod 必然 EPERM；
	// 此时组权限恰为 worker 运行身份，保密性与 0700 等价，忽略该失败。
	if err := os.Chmod(dir, 0700); err != nil && !errors.Is(err, os.ErrPermission) {
		return err
	}
	for _, file := range files {
		if err := os.WriteFile(filepath.Join(dir, file.name), file.value, 0600); err != nil {
			return err
		}
	}
	return nil
}

// hostRedactionSecrets 汇总需要从构建输出脱敏的已知明文：仓库凭据（与 Pod 路径同一规则，
// 含 base64 解码形态）与全部构建密钥值。仓库凭据形态不合规时失败关闭。
func hostRedactionSecrets(task kube.BuildTask) ([][]byte, error) {
	var known [][]byte
	if len(task.RegistryDockerConfig) > 0 {
		registry, err := buildrunner.RegistrySecrets(task.RegistryDockerConfig)
		if err != nil {
			return nil, err
		}
		known = append(known, registry...)
	}
	for _, secret := range task.Secrets {
		known = append(known, secret.Value)
	}
	return known, nil
}

// hostLogWriter 把写入按协议块上限切分后上报。脱敏器会补回上次扣留的尾部，
// [REDACTED] 占位也可能比原文长，单次写入可能超过 maxLogChunk；
// 直接交给 emitChunk 会被截断而丢字节，所以在这里切分。
type hostLogWriter struct{ emit func([]byte) }

func (w hostLogWriter) Write(p []byte) (int, error) {
	for rest := p; len(rest) > 0; {
		n := min(len(rest), maxLogChunk)
		// 切块时尽量不从多字节 UTF-8 字符中间劈断，最多回退 3 字节。
		if n < len(rest) {
			trimmed := n
			for back := 0; back < utf8.UTFMax-1 && trimmed > 0 && !utf8.RuneStart(rest[trimmed]); back++ {
				trimmed--
			}
			if trimmed > 0 {
				n = trimmed
			}
		}
		w.emit(rest[:n])
		rest = rest[n:]
	}
	return len(p), nil
}

// buildKitDisconnectedHint is appended to the build log when buildctl exits
// after a BuildKit daemon gRPC disconnect (typically an OOMKilled or restarted
// daemon on the build node). It gives the operator an actionable first hint
// without querying Kubernetes from the worker.
const buildKitDisconnectedHint = "BuildKit 连接中断：构建守护进程可能因内存不足（OOMKilled）或重启而中止，请检查构建节点资源与 BuildKit Pod 状态。"

// buildKitDisconnectMarkers are the lowercase gRPC transport failure
// signatures buildctl prints when the BuildKit daemon dies or restarts
// mid-build.
var buildKitDisconnectMarkers = []string{
	"rpc error: code = unavailable",
	"error reading from server: eof",
	"transport is closing",
}

// maxObservedLineBytes bounds the line buffer of buildOutputObserver: a
// BuildKit output line longer than this carries no stage or disconnect
// signal, so the observer drops it instead of growing without limit.
const maxObservedLineBytes = 4096

// buildOutputObserver wraps the redacting build-log writer and watches
// buildctl output without altering it: bytes are always forwarded verbatim.
// It detects BuildKit plain-progress push vertices (`#18 pushing layers`) to
// advance the attempt to PUSHING, and daemon gRPC disconnect markers to
// classify a failed build as BUILDKIT_DISCONNECTED. Vertex lines (`#N ...`)
// are also where container RUN output lands, so every detector must
// distinguish plain-progress lines (`#N verb`) from RUN output (`#N time
// verb`).
type buildOutputObserver struct {
	next         io.Writer
	onPushing    func()
	mu           sync.Mutex
	buf          []byte
	overflowed   bool
	pushed       bool
	disconnected bool
}

// newBuildOutputObserver wires the observer over next; onPushing is invoked
// at most once, outside the internal lock, when the first push vertex is
// seen.
func newBuildOutputObserver(next io.Writer, onPushing func()) *buildOutputObserver {
	return &buildOutputObserver{next: next, onPushing: onPushing}
}

// Write forwards bytes verbatim first, then scans the accepted prefix for
// stage and disconnect signals. Detection never blocks or rewrites the log
// stream.
func (o *buildOutputObserver) Write(p []byte) (int, error) {
	n, err := o.next.Write(p)
	o.observe(p[:n])
	return n, err
}

// Flush processes any buffered partial line left after the command exited:
// buildctl's final error summary frequently lacks a trailing newline.
func (o *buildOutputObserver) Flush() {
	var fire bool
	o.mu.Lock()
	line := string(o.buf)
	o.buf = nil
	if !o.overflowed && line != "" {
		if !o.pushed && isBuildKitPushingLine(line) {
			o.pushed = true
			fire = true
		}
		if isBuildKitDisconnectLine(line) {
			o.disconnected = true
		}
	}
	o.overflowed = false
	o.mu.Unlock()
	if fire && o.onPushing != nil {
		o.onPushing()
	}
}

// DaemonDisconnected reports whether any non-vertex output line carried a
// BuildKit daemon gRPC disconnect marker.
func (o *buildOutputObserver) DaemonDisconnected() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.disconnected
}

// observe scans one forwarded chunk, buffering partial lines across Write
// calls. Oversized lines (no newline within maxObservedLineBytes) are marked
// overflowed and dropped until the next line boundary; onPushing fires
// outside the mutex because it emits a gRPC event.
func (o *buildOutputObserver) observe(p []byte) {
	var fire bool
	o.mu.Lock()
	for _, b := range p {
		if b != '\n' && b != '\r' {
			if o.overflowed {
				continue
			}
			o.buf = append(o.buf, b)
			if len(o.buf) > maxObservedLineBytes {
				o.overflowed = true
				o.buf = nil
			}
			continue
		}
		line := string(o.buf)
		o.buf = nil
		if o.overflowed {
			// The oversized line just ended: drop its tail without scanning.
			o.overflowed = false
			continue
		}
		if !o.pushed && isBuildKitPushingLine(line) {
			o.pushed = true
			fire = true
		}
		if isBuildKitDisconnectLine(line) {
			o.disconnected = true
		}
	}
	o.mu.Unlock()
	if fire && o.onPushing != nil {
		o.onPushing()
	}
}

// isBuildKitVertexLine reports whether trimmed is a BuildKit progress vertex
// line: `#`, at least one ASCII digit and a space (e.g. `#18 2.347 DONE`).
func isBuildKitVertexLine(trimmed string) bool {
	if len(trimmed) < 3 || trimmed[0] != '#' || trimmed[1] < '0' || trimmed[1] > '9' {
		return false
	}
	i := 1
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	return i < len(trimmed) && trimmed[i] == ' '
}

// isBuildKitPushingLine reports whether line is a plain-progress vertex that
// exports the built image (`#18 pushing layers`, `#19 pushing manifest 0.4s`).
// Container RUN output like `#25 0.42 pushing layers` carries a timestamp
// after the vertex number, so the exact remainder check rejects it.
func isBuildKitPushingLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !isBuildKitVertexLine(trimmed) {
		return false
	}
	i := 1
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	rest := trimmed[i+1:]
	return rest == "pushing layers" || strings.HasPrefix(rest, "pushing layers ") ||
		rest == "pushing manifest" || strings.HasPrefix(rest, "pushing manifest ")
}

// isBuildKitDisconnectLine reports whether a non-vertex output line carries a
// BuildKit daemon gRPC disconnect marker. Vertex lines are user RUN output
// and never count: a container echoing such text must not fail the build
// with BUILDKIT_DISCONNECTED.
func isBuildKitDisconnectLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if isBuildKitVertexLine(trimmed) {
		return false
	}
	lowered := strings.ToLower(trimmed)
	for _, marker := range buildKitDisconnectMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

func (e *Executor) hostBuildRun(ctx context.Context, command *platformv1.WorkerBuildCommand, task kube.BuildTask, jobUID string, emitter Emitter, buildkitAddr string) error {
	// Fail-closed pre-check for builds already frozen to Railpack before touching
	// host filesystem paths (GIT auto-detected Railpack is re-checked post-clone).
	if task.Method == kube.MethodRailpack && !e.hostRailpackReady() {
		return e.railpackUnavailable(command, jobUID, emitter)
	}

	// Per-attempt isolation: every concurrent build lives in its own
	// attempt-<id> subtree under the workspace/auth roots, cleaned on exit
	// without touching the shared parent mount points.
	workspaceRoot, sourceAuthRoot, buildAuthRoot := e.hostBuildRoots()
	dirName, err := attemptDirName(command.AttemptId)
	if err != nil {
		return err
	}
	attemptWorkspace := filepath.Join(workspaceRoot, dirName)
	attemptSourceDir := filepath.Join(attemptWorkspace, "source")
	attemptPlanDir := filepath.Join(attemptWorkspace, "railpack")
	attemptMetadataPath := filepath.Join(attemptWorkspace, "buildkit-metadata.json")
	attemptSourceAuthDir := filepath.Join(sourceAuthRoot, dirName)
	attemptBuildAuthDir := filepath.Join(buildAuthRoot, dirName)

	// Attempt workspace: worker prepares world-readable source; daemon writes metadata.
	if err := os.MkdirAll(attemptWorkspace, 0755); err != nil {
		return err
	}
	// Clean up all three per-attempt directories on exit; the parent roots
	// (container mount points) are never removed so sibling concurrent
	// builds stay untouched.
	defer os.RemoveAll(attemptWorkspace)
	defer os.RemoveAll(attemptSourceAuthDir)
	defer os.RemoveAll(attemptBuildAuthDir)

	// RECONCILE may omit the source grant token (e.g. recovery after worker restart):
	// if no live process or metadata exists, report the error truthfully without faking completion.
	// GIT builds carry GitSource instead of a snapshot token and follow the clone branch below.
	if command.GitSource == nil && (task.Source.Token == nil || len(task.Source.Token) == 0) {
		if data, err := os.ReadFile(attemptMetadataPath); err == nil {
			if digest, err := buildrunner.HostBuildDigest(data); err == nil && digest != "" {
				return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "SUCCEEDED", JobUid: jobUID, Digest: digest})
			}
		}
		return fmt.Errorf("workerexec: RECONCILE 缺少源码授权令牌且无可信 metadata")
	}
	// Stale metadata from a previous invocation is cleared only here — after
	// the RECONCILE recovery read above — so a fresh buildctl run never finds a
	// leftover digest and RECONCILE replay can still recover it.
	_ = os.Remove(attemptMetadataPath)
	// Clear previous source tree: both archive extraction and git clone expect an empty target.
	if err := os.RemoveAll(attemptSourceDir); err != nil {
		return err
	}
	var resolvedCommit string
	if command.GitSource != nil {
		// GIT build: shallow clone via ephemeral GIT_ASKPASS so credentials never appear
		// in repository URLs, command arguments, or build logs.
		if err := os.MkdirAll(attemptSourceAuthDir, 0700); err != nil {
			return err
		}
		var err error
		resolvedCommit, err = gitclone.Clone(ctx, gitclone.Options{
			RepoURL:   command.GitSource.RepoUrl,
			Branch:    command.GitSource.Branch,
			CommitSHA: command.GitSource.CommitSha,
			Username:  command.GitSource.Username,
			Token:     string(command.GitSource.Token),
			DestDir:   attemptSourceDir,
			AuthDir:   attemptSourceAuthDir,
		})
		if err != nil {
			return err
		}
		// Refresh the pushed image tag with the resolved commit SHA so manual Git
		// builds carry the actual commit provenance on the OCI image version.
		if resolvedCommit != "" {
			task.ImageTag = command.Repository + ":" + naming.ArtifactTag(command.BuildId, command.GitSource.Branch, resolvedCommit)
		}
		if command.BuildMethod == "" {
			// Auto-detect Dockerfile vs Railpack against the cloned tree, matching
			// internal/domains/build/method.go resolveMethod.
			dockerfile, railpack := detectGitBuildMethod(attemptSourceDir, task.Context)
			if railpack {
				task.Method, task.Dockerfile = kube.MethodRailpack, ""
			} else {
				task.Method, task.Dockerfile = "", dockerfile
			}
		}
	} else {
		// Prepare uploaded source snapshot: the attempt token file sits inside
		// the attempt's source-auth directory (removed with the whole directory on exit).
		if err := os.MkdirAll(attemptSourceAuthDir, 0700); err != nil {
			return err
		}
		attemptTokenPath := filepath.Join(attemptSourceAuthDir, "source-token")
		if err := os.WriteFile(attemptTokenPath, task.Source.Token, 0600); err != nil {
			return err
		}
		if err := buildrunner.PrepareSourceAt(ctx, buildrunner.PrepareOptions{
			URI: task.Source.URI, TokenFile: attemptTokenPath,
			ArchiveSHA256: task.Source.ArchiveSHA256,
			MaxBytes:      task.Source.MaxBytes,
			Destination:   attemptSourceDir,
			Dockerfile:    task.Dockerfile,
		}, attemptWorkspace, attemptTokenPath); err != nil {
			return err
		}
	}
	// Make prepared source readable by the dedicated BuildKit daemon user.
	if err := hostWorldReadable(attemptSourceDir); err != nil {
		return err
	}

	// Re-check Railpack availability after GIT auto-detection may have selected Railpack.
	railpack := task.Method == kube.MethodRailpack
	if railpack && !e.hostRailpackReady() {
		return e.railpackUnavailable(command, jobUID, emitter)
	}
	buildPaths := buildrunner.BuildPaths{Workspace: attemptWorkspace, BuildAuth: attemptBuildAuthDir, Metadata: attemptMetadataPath, Plan: attemptPlanDir}
	// 参数装配只在 prepareHostBuildArgs 进行：Railpack 与 Dockerfile 路径都在
	// 这里恰好追加一次注册表缓存参数，再交给固定校验器统一核对。
	args, mounts, err := e.prepareHostBuildArgs(task, buildPaths)
	if err != nil {
		return err
	}
	if err := buildrunner.ValidateBuildArgsAt(args, buildPaths); err != nil {
		// 可运维性：只输出参数键名（不含值，防泄漏 build-arg 敏感值）。
		keys := make([]string, 0, len(args))
		for _, arg := range args {
			key := arg
			for i := 0; i < len(key); i++ {
				if key[i] == '=' {
					key = key[:i]
					break
				}
			}
			keys = append(keys, key)
		}
		return fmt.Errorf("workerexec: 构建参数校验失败 %w（键名序列: %v）", err, keys)
	}
	// 尽早汇总脱敏表：仓库凭据形态不合规时在写任何文件、启动任何进程之前失败关闭。
	redactionSecrets, err := hostRedactionSecrets(task)
	if err != nil {
		return fmt.Errorf("workerexec: 构建输出脱敏表生成失败: %w", err)
	}

	// registry 凭据：0600 临时目录，仅 buildctl 进程经 DOCKER_CONFIG 读取。
	credDir, err := os.MkdirTemp("", "yumme-cred-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(credDir)
	if err := os.WriteFile(filepath.Join(credDir, "config.json"), task.RegistryDockerConfig, 0600); err != nil {
		return err
	}

	// 构建密钥文件：attempt 专属目录、0700/0600，构建结束（含失败、取消）整体删除。
	// defer 先于写入登记，写到一半失败也不会残留；兄弟 attempt 的目录互不可见。
	if railpack {
		err = writeHostMounts(attemptBuildAuthDir, mounts)
	} else {
		err = writeHostSecrets(attemptBuildAuthDir, task.Secrets)
	}
	if err != nil {
		return err
	}

	// 日志脱敏与 Pod 路径同一实现：仓库凭据与构建密钥的已知明文替换为 [REDACTED]。
	// 脱敏器会扣留最长秘密长度的尾部，输出读完后必须 Close 才会冲出；识别输出与构建输出共用同一条日志序列。
	// Journal owns monotonic sequencing: Seq 0 matches every other emitter
	// caller so the journal assigns clean per-stream sequences. A per-process
	// counter desyncs across RECONCILE replays (replayed chunks carry stale
	// higher sequence numbers) and poisons Journal.done().
	emitChunk := func(content []byte) {
		if len(content) == 0 {
			return
		}
		chunk := content
		if len(chunk) > maxLogChunk {
			chunk = chunk[:maxLogChunk]
		}
		_ = emitter.BuildLog(&platformv1.WorkerBuildLog{AttemptId: command.AttemptId, Seq: 0, Content: chunk})
	}
	redactor := buildrunner.NewRedactingWriter(hostLogWriter{emit: emitChunk}, redactionSecrets)
	// 提前返回的路径也要冲出被扣留的尾部；重复 Close 无副作用。
	defer redactor.Close()

	if railpack {
		// 识别阶段：Railpack 只读取源码并生成计划，不运行项目脚本；失败原因进入构建日志。
		if err := e.hostStage(command, jobUID, emitter, "PLANNING"); err != nil {
			return err
		}
		uid, gid := railpackDropIdentity()
		result, planErr := buildrunner.PlanRailpack(ctx, buildrunner.PlanOptions{
			Binary: e.options.RailpackPath, SourceDir: filepath.Join(attemptWorkspace, "source", filepath.FromSlash(task.Context)),
			Args: task.BuildArgs, SecretNames: secretIDs(task.Secrets), DropToUID: uid, DropToGID: gid, Output: redactor,
			WorkspaceDir: attemptWorkspace, PlanDir: attemptPlanDir,
		})
		if planErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			code := railpackFailureCode(planErr)
			if code == "" {
				// 目录不可写等宿主环境问题不是用户可修复的失败，交给重投而不是伪造构建失败。
				return planErr
			}
			_, _ = fmt.Fprintf(redactor, "Railpack 识别失败：%v\n", planErr)
			_ = redactor.Close()
			return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "FAILED", JobUid: jobUID, ErrorCode: code, GitCommitSha: resolvedCommit})
		}
		_, _ = fmt.Fprintln(redactor, buildrunner.PlanSummary(result))
	}

	// Both Dockerfile and Railpack builds report BUILDING right before buildctl
	// starts: the Dockerfile path previously skipped the stage entirely and the
	// control plane kept the attempt stuck on PREPARING_SOURCE for the whole
	// image build. RECONCILE replays stay silent inside hostStage.
	if err := e.hostStage(command, jobUID, emitter, "BUILDING"); err != nil {
		return err
	}

	// buildctl 提交：构建在 pool 选中的 BuildKit 端点（守护进程侧）执行；stdout/stderr 合流后分块上报。
	// args[0] 是固定校验契约的子命令标记，buildctl 的 build 子命令参数就是 args 本身；
	// metadata 由 buildctl --metadata-file 写入 attempt 隔离路径（与 pod 路径同契约）。
	cmdArgs := append([]string{"--addr", buildkitAddr}, args...)
	cmd := exec.CommandContext(ctx, e.options.HostBuildCtl, cmdArgs...)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/tmp", "DOCKER_CONFIG=" + credDir, "TMPDIR=" + credDir}
	// Process-group isolation: buildctl spawns helpers (tar, local workers) and
	// a canceled build must never orphan them. Run in its own process group and
	// signal the whole group; WaitDelay bounds the graceful SIGTERM window
	// before the Context kill escalates.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second
	// The observer watches buildctl output for push vertices and daemon
	// disconnect markers; bytes are forwarded verbatim to the redactor and
	// detection never rewrites the log stream. The PUSHING callback emits a
	// STAGE event, and hostStage is a no-op for RECONCILE replays, keeping the
	// control plane's monotonic stage validation intact.
	observer := newBuildOutputObserver(redactor, func() { _ = e.hostStage(command, jobUID, emitter, "PUSHING") })
	cmd.Stdout = observer
	cmd.Stderr = observer
	if err := cmd.Start(); err != nil {
		return err
	}
	err = cmd.Wait()
	// Flush the observer's final partial line first, then the redactor's
	// retained tail, so journal replay keeps log chunks ahead of the terminal
	// event.
	observer.Flush()
	if err != nil {
		if ctx.Err() != nil {
			_ = redactor.Close()
			return ctx.Err()
		}
		errorCode := "BUILD_EXEC_FAILED"
		if observer.DaemonDisconnected() {
			// The BuildKit daemon died mid-build: append the actionable hint
			// before closing the redactor so it lands in the build log ahead
			// of the FAILED event.
			errorCode = "BUILDKIT_DISCONNECTED"
			_, _ = fmt.Fprintln(redactor, buildKitDisconnectedHint)
		}
		_ = redactor.Close()
		return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "FAILED", JobUid: jobUID, ErrorCode: errorCode, GitCommitSha: resolvedCommit})
	}
	_ = redactor.Close()

	// 摘要：只取守护写入 attempt metadata 的可信 digest，绝不由日志文本推断。
	data, err := os.ReadFile(attemptMetadataPath)
	if err != nil {
		return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "FAILED", JobUid: jobUID, ErrorCode: "ARTIFACT_METADATA_MISSING", GitCommitSha: resolvedCommit})
	}
	digest, err := buildrunner.HostBuildDigest(data)
	if err != nil {
		return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "FAILED", JobUid: jobUID, ErrorCode: "ARTIFACT_METADATA_MISSING", GitCommitSha: resolvedCommit})
	}
	return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "SUCCEEDED", JobUid: jobUID, Digest: digest, GitCommitSha: resolvedCommit})
}

// cancelHostBuild 取消在飞执行并等待源码准备、规划、构建和清理全部退出后才发射 STOPPED。
func (e *Executor) cancelHostBuild(ctx context.Context, command *platformv1.WorkerBuildCommand, emitter Emitter) error {
	e.hostBuildMu.Lock()
	execution := e.hostBuildExecutions[command.AttemptId]
	e.hostBuildMu.Unlock()
	jobUID := command.JobUid
	if execution != nil {
		execution.cancel()
		select {
		case <-execution.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		if jobUID == "" {
			jobUID = execution.jobUID
		}
	}
	return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "STOPPED", JobUid: jobUID})
}

// hostWorldReadable 让守护用户读取 worker(root) 准备的源码上下文。
func hostWorldReadable(root string) error {
	return filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return os.Chmod(path, 0755)
		}
		return os.Chmod(path, 0644)
	})
}

// detectGitBuildMethod implements GIT build method auto-detection against the
// cloned tree, mirroring internal/domains/build/method.go resolveMethod: a
// plain-file Dockerfile at the build context root selects a Dockerfile build
// (path relative to the source root); anything else falls back to Railpack.
// It returns the Dockerfile path relative to the source root plus a railpack
// flag, so callers can freeze task.Method/task.Dockerfile from it.
func detectGitBuildMethod(sourceDir, contextPath string) (dockerfile string, railpack bool) {
	candidate := filepath.Join(sourceDir, filepath.FromSlash(contextPath), "Dockerfile")
	if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
		if filepath.FromSlash(contextPath) == "." {
			return "Dockerfile", false
		}
		return filepath.Join(filepath.FromSlash(contextPath), "Dockerfile"), false
	}
	return "", true
}

func sortedBuildArgKeys(args map[string]string) []string {
	keys := make([]string, 0, len(args))
	for key := range args {
		keys = append(keys, key)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}
