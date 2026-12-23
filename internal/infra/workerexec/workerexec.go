// Package workerexec 把控制面 worker 网关命令装配为节点内 Kubernetes 适配器调用，
// 是 worker 进程的产品执行内核：不读取 kubeconfig、不访问宿主 Shell、不新增常驻服务。
// 序列号策略：所有事件/日志/观察都以 Seq=0 交给 Emitter，由 workerclient.Journal 依据
// 已持久化序列自动递增（journal.append 在 seq==0 时回写 oldSeq+1），从而跨重连稳定。
package workerexec

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/buildrunner"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/infra/kubeexec"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// GenerationClient 由 workerclient.WorkerClient 实现：复用同一条已验证 mTLS 连接，
// 在每次 Kubernetes 写入前查询控制面当前持久期望态。
type GenerationClient interface {
	CheckGeneration(ctx context.Context, request *platformv1.WorkerGenerationRequest) error
}

// ExecSessionManager runs interactive container exec sessions; it is
// satisfied by kubeexec.Manager. Sessions live in memory only and must die
// with the worker via CloseAll.
type ExecSessionManager interface {
	HandleCommand(ctx context.Context, command *platformv1.WorkerExecCommand, emit kubeexec.EmitFunc) error
	CloseAll()
}

// generationGuard 适配 kube.GenerationGuard；不缓存任何校验结果。
type generationGuard struct{ client GenerationClient }

func (g generationGuard) Check(ctx context.Context, c kube.RuntimeChange) error {
	return g.client.CheckGeneration(ctx, &platformv1.WorkerGenerationRequest{
		WorkspaceId:    c.Release.WorkspaceID,
		ApplicationId:  c.Release.ApplicationID,
		OperationId:    c.OperationID,
		Generation:     c.ExpectedGeneration,
		ReleaseId:      c.Release.ID,
		ClusterNodeUid: string(c.Release.Placement.UID),
	})
}

// GenerationGuard 把网关客户端包装成 kube.Runtime(GenerationGuard) 所需的守卫。
func GenerationGuard(client GenerationClient) kube.GenerationGuard {
	return generationGuard{client: client}
}

// Options 全部显式注入；worker 进程入口负责从 flags/文件构造，禁止环境隐式默认。
type Options struct {
	// Adapter 执行构建 Job 与运行时变更的 Kubernetes 适配器。
	Adapter *kube.Adapter
	// Client 仅用于按受管标签发现构建 Pod 以便跟随日志；真正的归属核对
	// 仍由 Adapter.FollowLogs 对 Job/Pod UID 重新验证完成。
	Client kubernetes.Interface
	// Node 本节点冻结身份；BuildTask.Node 与 RuntimeChange Placement 必须与其一致。
	Node kube.NodeTarget
	// BuildNamespace 构建命名空间，用于 Pod 发现与日志请求。
	BuildNamespace string
	// RuntimeNamespace 运行命名空间，用于部署失败条件复核等补充读取。
	RuntimeNamespace string
	// Generation 每次 Kubernetes 写入前的控制面代际守卫，必填。
	Generation kube.GenerationGuard
	// BuildPollInterval 构建证据轮询间隔（默认2秒）。
	BuildPollInterval time.Duration
	// Installed 安装能力快照（镜像与执行路径开关来自安装文件/CLI；就绪布尔
	// 由 ProbeCapabilities 自探得出，用于 WorkerQualification 自报）。
	Installed kube.InstalledCapabilities
	// BuildKitAddr 宿主构建模式下的节点级 rootless BuildKit 守护 socket 地址；
	// Installed.HostBuild 为真时必填，缺失即失败关闭。
	BuildKitAddr string
	// HostBuildCtl 宿主构建模式下的 buildctl 固定二进制路径；同为必填。
	HostBuildCtl string
	// RailpackPath 宿主构建模式下的 Railpack 固定二进制路径。与资格配置里 digest 钉住的
	// RailpackFrontendImage 同时具备，节点才接受没有 Dockerfile 的构建（失败关闭）；
	// Pod 构建模式的 Railpack 随 runner 镜像提供，不使用此项。
	RailpackPath string
	// ObserveInterval 部署观察间隔（默认5秒）。
	ObserveInterval time.Duration
	// SourceMaxBytes 源码归档大小上限；wire 协议未携带，须由节点配置显式给出
	//（默认1GiB，kube 适配器上限2GiB）。
	SourceMaxBytes int64
	// LogChunkBytes 单个日志块上限（默认16KiB，协议上限 maxLogChunk）。
	LogChunkBytes int
	// MetricsEnabled 是否采集并上报 CPU/内存基础监控；默认 false 失败关闭，
	// 未显式开启时绝不发射指标。
	MetricsEnabled bool
	// KubeletMetrics 本节点 kubelet /metrics/resource 的显式凭据注入（CA 与
	// nodes/metrics 受限凭据，形态即 kube.MetricsConfig）；MetricsEnabled 为真时
	// 必填，构造失败直接拒绝启动，指标采集器与 Executor 同生命周期。
	KubeletMetrics *kube.MetricsConfig
	// HeartbeatInterval interval at which the persistent runtime collector
	// re-emits a WorkerDeploymentObservation heartbeat after the deployment
	// has converged (default 30s). Heartbeats keep the control plane's
	// last_observed_at fresh so healthy apps are not flipped to UNKNOWN by
	// staleness marking. Zero takes the default; tests may configure smaller
	// values for deterministic assertions.
	HeartbeatInterval time.Duration
	// Exec 容器 Web 终端会话管理器（kubeexec.Manager）。nil 表示本节点未开放
	// 该能力，收到 WorkerExecCommand 时按 UNAVAILABLE 退出上报。
	Exec ExecSessionManager
	// BuildConcurrency is the --build-concurrency flag: the worker's total
	// concurrent build slots. 0 = auto (multi-node DaemonSet capacities, or
	// auto-derived fallback); >0 pins the fallback capacity and caps the
	// DaemonSet total. Bounded by buildconcurrency.MaxManualConcurrency.
	BuildConcurrency int
	// BuildWorkspaceRoot overrides the host-build workspace root holding one
	// attempt-<id> directory per concurrent build. Empty keeps the fixed
	// "/workspace"; tests point it at an isolated temporary root. Must be a
	// cleaned absolute path when set.
	BuildWorkspaceRoot string
	// SourceAuthRoot overrides the root holding per-attempt source
	// authorization directories. Empty keeps "/run/source-auth". Must be a
	// cleaned absolute path when set.
	SourceAuthRoot string
	// BuildAuthRoot overrides the root holding per-attempt BuildKit secret
	// mount directories. Empty keeps buildrunner.BuildAuthDir
	// ("/run/build-auth"). Must be a cleaned absolute path when set.
	BuildAuthRoot string
}

// Executor 实现 workerclient.Executor；生命周期独立于任何一次流连接，
// 长循环一律尊重 ctx 取消，返回非 nil 错误时保留 journal 待重投。
type Executor struct {
	options Options
	runtime *kube.Runtime
	// metrics 为 nil 表示未启用指标采集（MetricsEnabled 默认 false 失败关闭）；
	// 启用时跨 Deploy 复用，CPU counter 基线因此跨发布保持连续。
	metrics *kube.MetricsCollector
	// metricsHub 单飞合并全部应用的指标采集：每个观察间隔只做一次集群抓取
	// （O(1) 抓取与 N 个应用数无关），并为每个旁路提供相干一致的 CPU 窗口。
	metricsHub *metricsHub
	// lifecycle 绑定 worker 进程生命周期：持久采集器从此派生 context，停机时
	// StopAllCollectors 统一取消并等待退出；未绑定时（测试/嵌入使用）退化为
	// 独立后台 context。
	lifecycleMu     sync.Mutex
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	// collectorsMu/collectors 管理按 release 的持久运行采集器（生命周期挂部署
	// 本体，见 collectors.go）；进程关闭时统一等待退出。
	collectorsMu sync.Mutex
	collectors   map[string]*collectorHandle
	wgCollectors sync.WaitGroup
	// buildPool 负责多节点 BuildKit 发现与缓存感知粘性路由；宿主构建经
	// Acquire 获取并发槽位（替代旧的进程级单槽通道）。
	buildPool *BuildPool
	// hostBuildMu/hostBuildExecutions 跟踪在飞的宿主构建执行（按 attempt）。
	// 属于 Executor 实例而非包全局，测试里多个 Executor 互不干扰。
	hostBuildMu         sync.Mutex
	hostBuildExecutions map[string]*hostBuildExecution
}

// NewExecutor 校验并冻结执行参数，构造 kube.Runtime 变更通道。
func NewExecutor(options Options) (*Executor, error) {
	if options.Adapter == nil || options.Client == nil || options.Node.Name == "" || options.Node.UID == "" || options.BuildNamespace == "" || options.RuntimeNamespace == "" {
		return nil, errors.New("workerexec: 适配器、Pod客户端、构建/运行命名空间与节点身份必须显式注入")
	}
	if options.Generation == nil {
		return nil, errors.New("workerexec: 缺少控制面 generation 守卫")
	}
	if options.BuildPollInterval == 0 {
		options.BuildPollInterval = 2 * time.Second
	}
	if options.ObserveInterval == 0 {
		options.ObserveInterval = 5 * time.Second
	}
	if options.HeartbeatInterval == 0 {
		options.HeartbeatInterval = 30 * time.Second
	}
	if options.SourceMaxBytes == 0 {
		options.SourceMaxBytes = 1 << 30
	}
	if options.LogChunkBytes == 0 {
		options.LogChunkBytes = 16 << 10
	}
	if options.BuildPollInterval < 100*time.Millisecond || options.ObserveInterval < 100*time.Millisecond || options.HeartbeatInterval < 0 || options.SourceMaxBytes <= 0 || options.SourceMaxBytes > 2<<30 || options.LogChunkBytes <= 0 || options.LogChunkBytes > 16<<10 {
		return nil, errors.New("workerexec: 轮询间隔、源码上限或日志块大小越界")
	}
	if !manualConcurrencyBounds(options.BuildConcurrency) {
		return nil, fmt.Errorf("workerexec: --build-concurrency 越界（0=自动，1..%d）", buildconcurrency.MaxManualConcurrency)
	}
	for _, root := range []struct{ name, value string }{
		{"BuildWorkspaceRoot", options.BuildWorkspaceRoot},
		{"SourceAuthRoot", options.SourceAuthRoot},
		{"BuildAuthRoot", options.BuildAuthRoot},
	} {
		if root.value != "" && !cleanAbsolutePath(root.value) {
			return nil, fmt.Errorf("workerexec: %s 必须是干净的绝对路径", root.name)
		}
	}
	runtime, err := options.Adapter.Runtime(options.Generation)
	if err != nil {
		return nil, fmt.Errorf("workerexec: 构造运行时通道失败: %w", err)
	}
	var metrics *kube.MetricsCollector
	if options.MetricsEnabled {
		if options.KubeletMetrics == nil {
			return nil, errors.New("workerexec: 启用指标采集必须显式注入Kubelet metrics凭据")
		}
		collector, err := options.Adapter.Metrics(*options.KubeletMetrics)
		if err != nil {
			return nil, fmt.Errorf("workerexec: 构造Kubelet指标采集器失败: %w", err)
		}
		metrics = collector
	}
	executor := &Executor{
		options:             options,
		runtime:             runtime,
		metrics:             metrics,
		metricsHub:          newMetricsHubFromCollector(metrics, options.ObserveInterval),
		buildPool:           NewBuildPool(BuildPoolOptions{Client: options.Client, FallbackAddr: options.BuildKitAddr, DefaultNodeName: options.Node.Name, ManualConcurrency: options.BuildConcurrency}),
		hostBuildExecutions: map[string]*hostBuildExecution{},
	}
	// Startup orphan sweep: at init no builds are active, so leftover attempt-*
	// directories from a crashed worker are safe to remove. Best-effort — never
	// block startup on sweep failures.
	_ = executor.SweepOrphanBuildDirs()
	return executor, nil
}

// newMetricsHubFromCollector builds the shared hub over the concrete kubelet
// collector; a nil collector (metrics disabled) yields a nil hub.
func newMetricsHubFromCollector(metrics *kube.MetricsCollector, interval time.Duration) *metricsHub {
	if metrics == nil {
		return nil
	}
	return newMetricsHub(metrics, interval)
}

// SetLifecycleContext binds the executor's persistent background work (runtime
// collectors) to the worker process lifecycle: collectors started afterwards
// derive from this context, so worker shutdown can cancel them all by binding a
// cancelable root. Call once during worker startup before serving commands;
// rebinding cancels the previously derived tree.
func (e *Executor) SetLifecycleContext(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	derived, cancel := context.WithCancel(ctx)
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	if e.lifecycleCancel != nil {
		e.lifecycleCancel()
	}
	e.lifecycleCtx, e.lifecycleCancel = derived, cancel
}

// lifecycleContext returns the bound worker lifecycle context, or a detached
// background context when no lifecycle was bound (embedded/test use).
func (e *Executor) lifecycleContext() context.Context {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	if e.lifecycleCtx != nil {
		return e.lifecycleCtx
	}
	return context.Background()
}

// cleanAbsolutePath reports whether value is a cleaned absolute path without
// traversal or control characters (the same shape buildrunner enforces for
// per-attempt paths).
func cleanAbsolutePath(value string) bool {
	return filepath.IsAbs(value) && filepath.Clean(value) == value && !strings.ContainsAny(value, "\x00\r\n")
}

// BuildPool returns the worker's shared BuildKit pool (multi-node DaemonSet
// discovery, cache-aware sticky routing, capacity reporting). It is never nil
// after NewExecutor.
func (e *Executor) BuildPool() *BuildPool { return e.buildPool }

// RefreshBuildPool re-discovers BuildKit backends, keeping the previous
// snapshot when discovery fails. The heartbeat calls this before reporting
// cluster machine facts.
func (e *Executor) RefreshBuildPool(ctx context.Context) {
	if e.buildPool != nil {
		e.buildPool.Refresh(ctx)
	}
}

// ReportedBuildCapacity reports the total concurrent build slots across Ready
// BuildKit backends (0 when discovery is empty or all build nodes are disabled).
func (e *Executor) ReportedBuildCapacity() int {
	if e.buildPool == nil {
		return 0
	}
	return e.buildPool.ReportedBuildCapacity()
}

// Build 把构建命令翻译为 kube.BuildTask 并按 RUN/CANCEL/RECONCILE 三种动作执行。
// reconcile 只作提示：同一 attempt 永远复用控制面 StableJobName，kube.Run 先读后建、
// 绝不补跑已确认的 Job，重复安全性由适配器契约保证，Executor 不另起第二个任务。
func (e *Executor) Build(ctx context.Context, command *platformv1.WorkerBuildCommand, reconcile bool, emitter Emitter) error {
	if command == nil || emitter == nil {
		return errors.New("workerexec: 构建命令或发射器为空")
	}
	task, err := e.buildTask(command)
	if err != nil {
		return err
	}
	switch command.Action {
	case "RUN":
		if e.options.Installed.HostBuild {
			return e.runHostBuild(ctx, command, task, emitter)
		}
		// Pod 模式的 Railpack 随 runner 镜像提供，只需配置 digest 钉住的前端镜像；缺失时失败关闭，不创建 Job。
		if task.Method == kube.MethodRailpack && !buildrunner.ValidRailpackFrontendImage(e.options.Installed.RailpackFrontendImage) {
			return e.railpackUnavailable(command, "railpack-unavailable-"+command.StableJobName, emitter)
		}
		if err := e.options.Adapter.BootstrapBuildNamespace(ctx, task.SpaceSlug, task.WorkspaceID); err != nil {
			return err
		}
		return e.runBuild(ctx, command, task, emitter)
	case "CANCEL":
		if e.options.Installed.HostBuild {
			return e.cancelHostBuild(ctx, command, emitter)
		}
		return e.cancelBuild(ctx, command, task, emitter)
	case "RECONCILE":
		if e.options.Installed.HostBuild {
			return e.runHostBuild(ctx, command, task, emitter)
		}
		if err := e.options.Adapter.BootstrapBuildNamespace(ctx, task.SpaceSlug, task.WorkspaceID); err != nil {
			return err
		}
		return e.reconcileBuild(ctx, command, task, emitter)
	default:
		return fmt.Errorf("workerexec: 未知构建动作 %q", command.Action)
	}
}

// railpackUnavailable 在本节点没有配置 Railpack 时失败关闭：用构建日志说明原因，并以明确的错误码结束构建。
// 不创建 Job、不下载源码，也不让这个必然失败的构建在重投中空转。
func (e *Executor) railpackUnavailable(command *platformv1.WorkerBuildCommand, jobUID string, emitter Emitter) error {
	message := "本节点没有配置 Railpack，无法构建没有 Dockerfile 的源码。请在源码中加入 Dockerfile，或请全局管理员为 worker 配置 Railpack（--railpack-frontend-image，宿主构建另需 --railpack-path）。\n"
	if err := emitter.BuildLog(&platformv1.WorkerBuildLog{AttemptId: command.AttemptId, Content: []byte(message)}); err != nil {
		return err
	}
	return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "FAILED", JobUid: jobUID, ErrorCode: "RAILPACK_UNAVAILABLE"})
}

// secretWireVersion 是构建密钥的固定版本标记：wire 协议未携带每个密钥的版本号，
// 固定值保证同一 attempt 的 Job 快照指纹稳定（密钥明文不参与 kube 快照指纹）。
// maxLogChunk 是分块日志的协议上限，与控制面 build 域的 MaxLogChunk 保持一致。
const maxLogChunk = 16 << 10

const secretWireVersion = "wire-v1"

// buildTask 只做字段翻译与本地一致性检查；Kubernetes 安全校验留给 kube 适配器。
// JobName/StableJobName 一律取 command.StableJobName：控制面持久名是事实来源。
func (e *Executor) buildTask(command *platformv1.WorkerBuildCommand) (kube.BuildTask, error) {
	// 构建方式由控制面在受理时冻结；空值与 DOCKERFILE 都是 Dockerfile 构建（kube.BuildTask.Method 为空）。
	method := ""
	switch command.BuildMethod {
	case "", "DOCKERFILE":
	case "RAILPACK":
		method = kube.MethodRailpack
	default:
		return kube.BuildTask{}, fmt.Errorf("workerexec: 未知构建方式 %q", command.BuildMethod)
	}
	task := kube.BuildTask{
		AttemptID:     command.AttemptId,
		JobName:       command.StableJobName,
		StableJobName: command.StableJobName,
		WorkspaceID:   command.WorkspaceId,
		ApplicationID: command.ApplicationId,
		SpaceSlug:     command.SpaceSlug,
		Node:          e.options.Node,
		Platform:      command.Platform,
		Dockerfile:    command.Dockerfile,
		Context:       command.ContextPath,
		Target:        command.Target,
		Method:        method,
		BuildArgs:     command.BuildArgs,
		ImageTag:      command.Repository + ":" + command.Tag,
		JobUID:        types.UID(command.JobUid),
		// JobUid 非空说明控制面 attempt 已持久化该 UID（此前 ACCEPTED 已被确认）；
		// kube 适配器据此在 Job 消失时拒绝补跑。
		Acknowledged: command.JobUid != "",
	}
	if command.SourceGrant != nil {
		task.Source = kube.SourceGrant{
			URI:           command.SourceGrant.Url,
			ArchiveSHA256: command.SourceGrant.Sha256,
			MaxBytes:      e.options.SourceMaxBytes,
			Token:         []byte(command.SourceGrant.Token),
		}
	}
	if command.Registry != nil {
		config, err := dockerConfigJSON(command.Registry)
		if err != nil {
			return kube.BuildTask{}, err
		}
		task.RegistryDockerConfig = config
	}
	for _, secret := range command.Secrets {
		task.Secrets = append(task.Secrets, kube.BuildSecret{ID: secret.Name, Version: secretWireVersion, Value: secret.Value})
	}
	return task, nil
}

// dockerConfigJSON 把控制面下发的一次性仓库凭据转换为固定 auths 形态的
// dockerconfig（kube 适配器与 runner 只接受该形态，禁止凭据 helper）。
// Origin 与仓库 host 由控制面在签发侧强一致，此处再做一次显式核对。
func dockerConfigJSON(credential *platformv1.WorkerRegistryCredential) ([]byte, error) {
	origin, err := url.Parse(credential.GetOrigin())
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || (origin.Path != "" && origin.Path != "/") {
		return nil, errors.New("workerexec: 仓库凭据 Origin 必须是无路径参数的HTTPS地址")
	}
	auth := base64.StdEncoding.EncodeToString([]byte(credential.GetUsername() + ":" + string(credential.GetPassword())))
	// auths 键必须是 host:port 完整形态（origin.Host）：带端口的私有仓库
	// 若只取 Hostname()（丢端口），buildkitd 推送时按 host:port 查凭据必然
	// 落空导致 401（2026-11-13 实机验收缺陷⑤）。
	return json.Marshal(map[string]map[string]map[string]string{
		"auths": {origin.Host: {"auth": auth}},
	})
}

// listManagedBuildPods 按受管标签列出本 attempt 的构建 Pod；只做发现，
// 归属与安全核对由 FollowLogs 对 Job/Pod owner UID 重新验证完成。
func (e *Executor) listManagedBuildPods(ctx context.Context, attemptID string, spaceSlug string) ([]corev1.Pod, error) {
	selector := kube.LabelManaged + "=worker," + kube.LabelAttempt + "=" + attemptID + "," + kube.LabelNodeUID + "=" + string(e.options.Node.UID)
	// 构建命名空间按空间派生（旧命令回退安装配置的固定命名空间）。
	buildNS := e.options.BuildNamespace
	if spaceSlug != "" {
		buildNS = kube.BuildNamespaceFor(spaceSlug)
	}
	pods, err := e.options.Client.CoreV1().Pods(buildNS).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// runBuild 用 kube.BuildTask 启动同一稳定 Job 名的构建（kube.Run 先读后建，
// 已确认的 Job 绝不补跑），发射 ACCEPTED 后转入证据轮询直到终态。
// 终态 Digest 只取 kube 适配器从 build 容器终止消息 metadata 解析出的证据，
// 绝不从日志文本推断；拿不到 UID 运行证据立即失败，不伪造任何事件。
func (e *Executor) runBuild(ctx context.Context, command *platformv1.WorkerBuildCommand, task kube.BuildTask, emitter Emitter) error {
	evidence, err := e.options.Adapter.Run(ctx, task)
	if err != nil {
		return err
	}
	if !evidence.Found || evidence.JobUID == "" {
		return fmt.Errorf("workerexec: Job %s 缺少UID运行证据", task.JobName)
	}
	task.JobUID = evidence.JobUID
	task.Acknowledged = true
	event := &platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "ACCEPTED", JobUid: string(evidence.JobUID)}
	if err := emitter.BuildEvent(event); err != nil {
		return err
	}
	return e.trackBuild(ctx, command, task, emitter, evidence)
}

// trackBuild 轮询构建证据直到终态；日志跟随是尽力而为的旁路，无法排空不得阻断
// 状态事件。ctx 取消立即退出且不发终态，journal 保留已持久化事件，由 RECONCILE
// 重投恢复。
func (e *Executor) trackBuild(ctx context.Context, command *platformv1.WorkerBuildCommand, task kube.BuildTask, emitter Emitter, evidence kube.BuildEvidence) error {
	logCtx, stopLogs := context.WithCancel(ctx)
	defer stopLogs()
	logsDone := make(chan bool, 1)
	go func() {
		drained, err := e.followBuildLogs(logCtx, task, emitter)
		if drained && err == nil {
			logsDone <- true
			return
		}
		logsDone <- false
	}()
	for !evidence.Complete && !evidence.Failed {
		if err := sleepContext(ctx, e.options.BuildPollInterval); err != nil {
			return err
		}
		// 已确认的 Job 只按 UID 恢复只读观察；消失即 ErrJobLost，绝不补跑。
		next, err := e.options.Adapter.Reconcile(ctx, task)
		if err != nil {
			return err
		}
		if next.JobUID != "" {
			task.JobUID = next.JobUID
			task.Acknowledged = true
		}
		if next.Found {
			evidence = next
		}
	}
	// Give the log stream a short drain window so tail chunks enter the
	// journal before the terminal event; a timeout never blocks the terminal
	// report, and the control plane judges log completeness per chunk.
	timer := time.NewTimer(logDrainGrace)
	defer timer.Stop()
	select {
	case <-logsDone:
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		stopLogs()
	}
	return e.emitBuildTerminal(command, evidence, emitter)
}

// logDrainGrace 是终态确认前等待构建日志流自然排空的窗口；Pod 终止后日志
// 排空通常立即完成，超时只让尾部日志晚一点入账，不改变状态证据。
const logDrainGrace = time.Second

// emitBuildTerminal 把 kube 证据映射为终态构建事件：SUCCEEDED 必须携带
// termination metadata 的 Digest；Job 完成但缺少可信 metadata 时按适配器
// 约束拒绝视为成功，如实上报 FAILED。
func (e *Executor) emitBuildTerminal(command *platformv1.WorkerBuildCommand, evidence kube.BuildEvidence, emitter Emitter) error {
	event := &platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, JobUid: string(evidence.JobUID)}
	switch {
	case evidence.Complete && evidence.Digest != "":
		event.Kind = "SUCCEEDED"
		event.Digest = evidence.Digest
	case evidence.Complete:
		event.Kind = "FAILED"
		event.ErrorCode = "ARTIFACT_METADATA_MISSING"
	default:
		event.Kind = "FAILED"
		event.ErrorCode = terminalErrorCode(evidence.Reason)
	}
	return emitter.BuildEvent(event)
}

// cancelBuild 删除稳定 Job 名对应的 Job 并循环确认；只有 kube 适配器返回
// Stopped（Job 与 Pod 均已消失）才发射 STOPPED，不凭删除请求编造终态。
// JobUID 用控制面已持久化的运行证据（command.JobUid），从不发明新 UID。
func (e *Executor) cancelBuild(ctx context.Context, command *platformv1.WorkerBuildCommand, task kube.BuildTask, emitter Emitter) error {
	for {
		stop, err := e.options.Adapter.Cancel(ctx, task)
		if err != nil {
			return err
		}
		if stop.Stopped {
			return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "STOPPED", JobUid: command.JobUid})
		}
		if err := sleepContext(ctx, e.options.BuildPollInterval); err != nil {
			return err
		}
	}
}

// reconcileBuild 按持久化 JobUID 恢复只读观察：绝不创建或补跑 Job。
// 终态证据存在时发射终态事件封存执行，否则报告 RUNNING 让控制面继续调度；
// Job 尚未创建时静默返回，等待 RUN 流程建立，不做任何伪造状态。
func (e *Executor) reconcileBuild(ctx context.Context, command *platformv1.WorkerBuildCommand, task kube.BuildTask, emitter Emitter) error {
	evidence, err := e.options.Adapter.Reconcile(ctx, task)
	if err != nil {
		return err
	}
	if !evidence.Found || evidence.JobUID == "" {
		return nil
	}
	if !evidence.Complete && !evidence.Failed {
		return emitter.BuildEvent(&platformv1.WorkerBuildEvent{AttemptId: command.AttemptId, Kind: "RUNNING", JobUid: string(evidence.JobUID)})
	}
	return e.emitBuildTerminal(command, evidence, emitter)
}

// followBuildLogs 按受管标签发现本 attempt 的构建 Pod 并跟随 build 容器日志，
// 按固定块大小发射；单实例排空后不再重复跟随。跟随失败不影响构建状态。
func (e *Executor) followBuildLogs(ctx context.Context, task kube.BuildTask, emitter Emitter) (bool, error) {
	drained := map[string]bool{}
	for {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		pods, err := e.listManagedBuildPods(ctx, task.AttemptID, task.SpaceSlug)
		if err != nil {
			return false, err
		}
		pod, status := pickBuildContainer(pods)
		if pod == nil {
			if err := sleepContext(ctx, e.options.BuildPollInterval); err != nil {
				return false, err
			}
			continue
		}
		terminated := status.State.Terminated != nil
		key := string(pod.UID) + "/" + strconv.Itoa(int(status.RestartCount))
		if drained[key] {
			if terminated {
				return true, nil
			}
			if err := sleepContext(ctx, e.options.BuildPollInterval); err != nil {
				return false, err
			}
			continue
		}
		followNS := e.options.BuildNamespace
		if task.SpaceSlug != "" {
			followNS = kube.BuildNamespaceFor(task.SpaceSlug)
		}
		stream, err := e.options.Adapter.FollowLogs(ctx, task, kube.LogRequest{Namespace: followNS, PodName: pod.Name, PodUID: pod.UID, Container: "build", RestartCount: status.RestartCount})
		if err != nil {
			return false, err
		}
		err = e.drainLogStream(ctx, stream, task.AttemptID, emitter)
		_ = stream.Close()
		if err != nil {
			return false, err
		}
		drained[key] = true
		if terminated {
			return true, nil
		}
	}
}

// drainLogStream 读取日志流并按 LogChunkBytes 分块发射；块大小不超过
// workerclient.Journal 的单块上限，末尾不足一块时单独发射。
func (e *Executor) drainLogStream(ctx context.Context, stream *kube.LogStream, attemptID string, emitter Emitter) error {
	buffer := make([]byte, e.options.LogChunkBytes)
	pending := []byte{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := stream.Read(buffer)
		if n > 0 {
			pending = append(pending, buffer[:n]...)
			for len(pending) >= e.options.LogChunkBytes {
				chunk := append([]byte(nil), pending[:e.options.LogChunkBytes]...)
				if err := emitter.BuildLog(&platformv1.WorkerBuildLog{AttemptId: attemptID, Content: chunk}); err != nil {
					return err
				}
				pending = pending[e.options.LogChunkBytes:]
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) {
				break
			}
			return readErr
		}
	}
	if len(pending) > 0 {
		return emitter.BuildLog(&platformv1.WorkerBuildLog{AttemptId: attemptID, Content: pending})
	}
	return nil
}

// pickBuildContainer 选择需要跟随日志的 Pod 与 build 容器状态；
// 优先仍在运行的实例，全部终止时取第一个有证据的实例。
func pickBuildContainer(pods []corev1.Pod) (*corev1.Pod, *corev1.ContainerStatus) {
	var fallbackPod *corev1.Pod
	var fallbackStatus *corev1.ContainerStatus
	for i := range pods {
		pod := &pods[i]
		for j := range pod.Status.ContainerStatuses {
			status := &pod.Status.ContainerStatuses[j]
			if status.Name != "build" {
				continue
			}
			if status.State.Terminated == nil {
				return pod, status
			}
			if fallbackPod == nil {
				fallbackPod, fallbackStatus = pod, status
			}
		}
	}
	return fallbackPod, fallbackStatus
}

// terminalErrorCode 把终止原因转成有界错误码；空值与噪声统一回退为
// BUILD_FAILED，控制面错误码约束（无NUL、有限长度）由转换保证。
func terminalErrorCode(reason string) string {
	clean := strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_':
			return r
		default:
			return '_'
		}
	}, reason), "_")
	if clean == "" {
		return "BUILD_FAILED"
	}
	if len(clean) > 128 {
		clean = clean[:128]
	}
	return clean
}

func sleepContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// HandleExecCommand feeds one terminal exec command to the session manager.
// Transient denials are relayed to the caller via an EXIT frame and a nil
// error so the worker control stream stays healthy; only local protocol
// failures return an error.
func (e *Executor) HandleExecCommand(ctx context.Context, command *platformv1.WorkerExecCommand, emit kubeexec.EmitFunc) error {
	if command == nil || emit == nil {
		return errors.New("workerexec: 终端命令或发射器为空")
	}
	if e.options.Exec == nil {
		// Capability disabled on this node: report a terminal exit instead of
		// failing the stream, so the browser sees a clean terminal error.
		return emit(&platformv1.WorkerExecOutput{SessionId: command.SessionId, Kind: "EXIT", ExitCode: -1, ErrorCode: "UNAVAILABLE"})
	}
	if command.Kind == kubeexec.KindOpen {
		if command.EnvironmentSlug != "" && !naming.ValidEnvironmentSlug(command.EnvironmentSlug) {
			return emit(&platformv1.WorkerExecOutput{SessionId: command.SessionId, Kind: kubeexec.KindExit, ExitCode: -1, ErrorCode: kubeexec.CodeForbidden})
		}
		if command.SpaceSlug != "" {
			if !naming.ValidWorkspaceSlug(command.SpaceSlug) {
				return emit(&platformv1.WorkerExecOutput{SessionId: command.SessionId, Kind: kubeexec.KindExit, ExitCode: -1, ErrorCode: kubeexec.CodeForbidden})
			}
			namespace := kube.RuntimeNamespaceForEnv(command.EnvironmentSlug, command.SpaceSlug)
			if !kube.ValidRuntimeNamespace(namespace) {
				return emit(&platformv1.WorkerExecOutput{SessionId: command.SessionId, Kind: kubeexec.KindExit, ExitCode: -1, ErrorCode: kubeexec.CodeForbidden})
			}
		}
	}
	return e.options.Exec.HandleCommand(ctx, command, emit)
}

// CloseExecSessions terminates every live terminal exec session; called on
// worker disconnect and shutdown.
func (e *Executor) CloseExecSessions() {
	if e.options.Exec != nil {
		e.options.Exec.CloseAll()
	}
}
