package workerexec

// 运行日志跟随与基础监控采样是 Deploy 观察循环的尽力而为旁路：
// - 日志按 (pod_uid, "app", restart_count) 流键跟随当前发布的存活 Pod，分块
//   不超过 LogChunkBytes，按观察间隔逐块发射（发射频率不高于 ObserveInterval）；
//   Pod 重启后开新流，同一键排空后不再重复跟随，Pod 消失或 Deploy 结束即停止。
// - 指标在 MetricsEnabled 且显式注入 Kubelet 凭据时才启用：每个观察间隔对
//   Ready 且非 Deleting 的当前发布 Pod 采样一次，CPU 复用 kube.MetricsCollector
//   的同 startup counter 差值，首样本、counter 重置或字段缺测如实跳过不发。
// 所有旁路 goroutine 由观察循环派生的 ctx 驱动，任何失败只丢弃旁路工作，
// 绝不影响 observeLoop 状态机收敛；Seq=0 交给 workerclient.Journal 递增，
// 重连重放按 journal 与控制面两侧的幂等键去重。

import (
	"context"
	"errors"
	"io"
	"math"
	"strconv"
	"sync"
	"time"

	"fmt"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	"os"

	"k8s.io/apimachinery/pkg/types"
)

// runtimeLogChunk 是待发射的运行日志块：流身份在入队时固定，发射节奏由
// 管理循环按观察间隔节流。
type runtimeLogChunk struct {
	podReleaseID string
	podUID       types.UID
	restarts     int32
	content      []byte
}

// streamResult 报告一个跟随流的结局：drained 表示自然排空（该键不再重复跟随），
// 失败或被取消的键留待下一次证据更新重新决定。
type streamResult struct {
	key     string
	drained bool
}

// runtimeTarget 是指标采样目标：仅当前发布且 Ready、非 Deleting 的 Pod。
type runtimeTarget struct {
	podUID types.UID
}

// runtimeSidecar 挂接 observeLoop 生命周期：管理循环负责切换日志跟随流并按
// 观察间隔发射日志块，指标循环独立采样。updates/finished/chunks 均有界，
// followKey/followCancel/drained 只被管理循环访问，target 由互斥锁保护。
type runtimeSidecar struct {
	exec    *Executor
	command *platformv1.WorkerDeploymentCommand
	change  kube.RuntimeChange
	emitter Emitter

	updates  chan kube.RuntimeEvidence
	finished chan streamResult
	chunks   chan runtimeLogChunk
	wg       sync.WaitGroup

	mu     sync.Mutex
	target runtimeTarget

	followKey       string
	followCancel    context.CancelFunc
	drained         map[string]bool
	foundNone       bool
	metricErrLogged map[string]bool
}

func newRuntimeSidecar(exec *Executor, command *platformv1.WorkerDeploymentCommand, change kube.RuntimeChange, emitter Emitter) *runtimeSidecar {
	return &runtimeSidecar{
		exec:     exec,
		command:  command,
		change:   change,
		emitter:  emitter,
		updates:  make(chan kube.RuntimeEvidence, 1),
		finished: make(chan streamResult, 1),
		// 缓冲只吸收一个观察间隔内的读取抖动；通道满时跟随流读取侧背压暂停，
		// kubelet 会继续落盘日志文件，不丢数据。
		chunks:  make(chan runtimeLogChunk, 8),
		drained: map[string]bool{},
	}
}

// start 启动旁路；未启用指标采集时不启动指标循环，保证 MetricsEnabled=false 零发射。
func (s *runtimeSidecar) start(ctx context.Context) {
	s.wg.Add(1)
	go s.run(ctx)
	if s.exec.metricsHub != nil {
		s.wg.Add(1)
		go s.runMetrics(ctx)
	}
}

func (s *runtimeSidecar) wait() { s.wg.Wait() }

// update 投递最新运行证据；通道忙时丢弃，下一次观察循环会再次投递。
func (s *runtimeSidecar) update(evidence kube.RuntimeEvidence) {
	select {
	case s.updates <- evidence:
	default:
	}
}

// run 是旁路管理循环：按最新证据切换跟随流，并按观察间隔逐块发射运行日志。
func (s *runtimeSidecar) run(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.exec.options.ObserveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stopFollower()
			return
		case evidence := <-s.updates:
			s.applyEvidence(ctx, evidence)
		case result := <-s.finished:
			if result.drained {
				s.drained[result.key] = true
			}
			if s.followKey == result.key {
				s.followKey, s.followCancel = "", nil
			}
		case <-ticker.C:
			s.emitLogChunk()
		}
	}
}

// applyEvidence 依据最新证据选择旁路目标。日志优先当前发布，可在新 Pod 出现前
// 继续读取老 Pod；指标只记录当前发布中 Ready 且未删除的 Pod。
func (s *runtimeSidecar) applyEvidence(ctx context.Context, evidence kube.RuntimeEvidence) {
	logPod, metricPod := runtimeTargets(s.command, evidence)
	target := runtimeTarget{}
	if metricPod != nil {
		target = runtimeTarget{podUID: metricPod.UID}
	}
	s.mu.Lock()
	s.target = target
	s.mu.Unlock()

	if logPod == nil {
		// 可运维性：无合格跟随目标时输出一次原因（pod 数与资格），便于节点侧定位旁路静默。
		if s.followKey == "" {
			s.foundNone = true
			fmt.Fprintln(os.Stderr, "worker日志旁路: 本轮无合格跟随目标, pods=", len(evidence.Pods))
		}
		s.stopFollower()
		return
	}
	if s.foundNone {
		s.foundNone = false
		fmt.Fprintln(os.Stderr, "worker日志旁路: 恢复跟随", logPod.Name)
	}
	key := string(logPod.UID) + "/" + strconv.Itoa(int(logPod.Restarts))
	if key == s.followKey {
		return
	}
	s.stopFollower()
	if s.drained[key] {
		return
	}
	s.startFollower(ctx, key, *logPod)
}

// stopFollower 停止当前日志跟随；未发射的待发块按旁路语义直接丢弃。
func (s *runtimeSidecar) stopFollower() {
	if s.followCancel != nil {
		s.followCancel()
	}
	s.followKey, s.followCancel = "", nil
}

// startFollower 为给定流键打开跟随流。FollowLogs 的归属与 restart 一致性校验
// 全部由 kube 适配器完成；打开失败按旁路失败处理，等待下一次证据更新重试。
func (s *runtimeSidecar) startFollower(ctx context.Context, key string, pod kube.PodEvidence) {
	streamCtx, cancel := context.WithCancel(ctx)
	// 命名空间与 change 派生一致（按空间或旧配置回退），保持 FollowLogs 归属校验通过。
	logNS := s.exec.options.RuntimeNamespace
	if s.change.Release.SpaceSlug != "" {
		logNS = kube.RuntimeNamespaceFor(s.change.Release.SpaceSlug)
	}
	stream, err := s.exec.runtime.FollowLogs(streamCtx, s.change, kube.LogRequest{
		Namespace:    logNS,
		PodName:      pod.Name,
		PodUID:       pod.UID,
		PodReleaseID: pod.ReleaseID,
		Container:    "app",
		RestartCount: pod.Restarts,
	})
	if err != nil {
		// 可运维性：跟随流打开失败原样落节点日志（旁路语义不重试不告警）。
		fmt.Fprintln(os.Stderr, "worker日志旁路: 跟随流打开失败:", err)
		cancel()
		return
	}
	s.followKey, s.followCancel = key, cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		drained := s.followRuntimeStream(streamCtx, stream, pod.UID, pod.Restarts, s.emitter)
		select {
		case s.finished <- streamResult{key: key, drained: drained}:
		case <-streamCtx.Done():
		}
	}()
}

// followRuntimeStream 读取跟随流并按 LogChunkBytes 或观察间隔切块入队：
// 单独读协程避免低频日志阻塞在 stream.Read 上导致已到达的半满 buffer 无法按时刷出；
// 排空（EOF）时补发尾块并返回 true；ctx 取消或读取失败丢弃残余并返回 false。
func (s *runtimeSidecar) followRuntimeStream(ctx context.Context, stream *kube.LogStream, podUID types.UID, restarts int32, emitter Emitter) bool {
	chunkSize := s.exec.options.LogChunkBytes
	identity := runtimeLogChunk{podUID: podUID, podReleaseID: stream.PodReleaseID, restarts: restarts}
	buffer := make([]byte, 0, chunkSize)
	emitDirect := func(content []byte) bool {
		// 取消/排空路径的同步尾块：管理循环可能已退出（不再消费 chunks 队列），
		// 残余日志直接经 emitter 发射；失败按旁路语义丢弃。
		value := &platformv1.WorkerRuntimeLog{
			WorkspaceId:   s.command.WorkspaceId,
			ApplicationId: s.command.ApplicationId,
			OperationId:   s.command.OperationId,
			ReleaseId:     s.command.ReleaseId,
			Generation:    s.command.Generation,
			PodUid:        string(identity.podUID),
			PodReleaseId:  identity.podReleaseID,
			Container:     "app",
			RestartCount:  identity.restarts,
			Seq:           0,
			Content:       content,
		}
		return emitter.RuntimeLog(value) == nil
	}
	type readResult struct {
		data []byte
		err  error
	}
	reads := make(chan readResult, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		readBuf := make([]byte, 4096)
		for {
			n, err := stream.Read(readBuf)
			var data []byte
			if n > 0 {
				data = append([]byte(nil), readBuf[:n]...)
			}
			select {
			case reads <- readResult{data: data, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	// 先关闭底层流再等待读协程退出，确保阻塞中的 Read 立即返回，不遗留 goroutine。
	defer func() {
		_ = stream.Close()
		<-readerDone
	}()
	flushInterval := s.exec.options.ObserveInterval
	if flushInterval <= 0 {
		flushInterval = time.Second
	}
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	flushBuffer := func() {
		if len(buffer) == 0 {
			return
		}
		content := append([]byte(nil), buffer...)
		buffer = buffer[:0]
		select {
		case s.chunks <- runtimeLogChunk{podUID: identity.podUID, podReleaseID: identity.podReleaseID, restarts: identity.restarts, content: content}:
		default:
		}
	}
	for {
		select {
		case res := <-reads:
			if len(res.data) > 0 {
				buffer = append(buffer, res.data...)
				for len(buffer) >= chunkSize {
					chunk := append([]byte(nil), buffer[:chunkSize]...)
					select {
					case s.chunks <- runtimeLogChunk{podUID: identity.podUID, podReleaseID: identity.podReleaseID, restarts: identity.restarts, content: chunk}:
						buffer = buffer[chunkSize:]
					case <-ctx.Done():
						return false
					}
				}
			}
			if res.err != nil {
				// 尾块策略：EOF（pod 终止/排空）与取消/超时（部署跟踪结束）都把残余
				// buffer 作为尾块同步发射——Follow=true 的流永不 EOF，若无尾块发射，
				// 快速收敛的部署与低频日志应用将永远凑不满分块阈值而零产出（发现⑨）。
				if errors.Is(res.err, io.EOF) || errors.Is(res.err, context.Canceled) || errors.Is(res.err, context.DeadlineExceeded) {
					if len(buffer) > 0 {
						select {
						case s.chunks <- runtimeLogChunk{podUID: identity.podUID, podReleaseID: identity.podReleaseID, restarts: identity.restarts, content: append([]byte(nil), buffer...)}:
						case <-ctx.Done():
							emitDirect(append([]byte(nil), buffer...))
						}
					}
					return errors.Is(res.err, io.EOF)
				}
				if len(buffer) > 0 {
					emitDirect(append([]byte(nil), buffer...))
				}
				return false
			}
		case <-ticker.C:
			// 定时刷出低频短日志（如应用仅输出启动日志后静默等待请求），避免卡在 Read 阻塞中永不可见。
			flushBuffer()
		case <-ctx.Done():
			if len(buffer) > 0 {
				emitDirect(append([]byte(nil), buffer...))
			}
			return false
		}
	}
}

// emitLogChunk 每个观察间隔最多发射一块运行日志：字段如实取当前命令与运行证据，
// Seq 固定 0 由 journal 按流键递增；发射失败只停止当前跟随（等待下一次证据更新
// 决定是否重试），绝不影响观察循环。
func (s *runtimeSidecar) emitLogChunk() {
	var chunk runtimeLogChunk
	select {
	case chunk = <-s.chunks:
	default:
		return
	}
	value := &platformv1.WorkerRuntimeLog{
		WorkspaceId:   s.command.WorkspaceId,
		ApplicationId: s.command.ApplicationId,
		OperationId:   s.command.OperationId,
		ReleaseId:     s.command.ReleaseId,
		Generation:    s.command.Generation,
		PodUid:        string(chunk.podUID),
		PodReleaseId:  chunk.podReleaseID,
		Container:     "app",
		RestartCount:  chunk.restarts,
		Seq:           0,
		Content:       chunk.content,
	}
	if err := s.emitter.RuntimeLog(value); err != nil {
		fmt.Fprintln(os.Stderr, "worker日志旁路: 发射失败:", err)
		s.stopFollower()
	}
}

// runMetrics reads this release's pod sample from the shared cluster metrics
// hub: the hub performs at most ONE kubelet scrape per observe interval for all
// apps on the node (single-flight), so scrape cost stays O(1) regardless of app
// count, and windowMillis comes from the hub's coherent scrape cadence instead
// of per-sidecar timings. Failures only skip the round; lastSent keeps the
// journal idempotency key (pod_uid, collected_unix_milli) strictly increasing
// per pod, and lastEmittedAt suppresses re-emitting a snapshot the sidecar has
// already sent when an overlapping tick served the same hub snapshot.
func (s *runtimeSidecar) runMetrics(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.exec.options.ObserveInterval)
	defer ticker.Stop()
	lastSent := map[types.UID]int64{}
	var lastEmittedAt time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			target := s.target
			s.mu.Unlock()
			if target.podUID == "" {
				continue
			}
			sample, observedAt, windowMillis, err := s.exec.metricsHub.Sample(ctx, target.podUID)
			if err != nil {
				// 可运维性：指标采集失败按旁路语义静默重试，但把首轮失败落节点日志。
				if _, seen := s.metricErrLogged[err.Error()]; !seen {
					if s.metricErrLogged == nil {
						s.metricErrLogged = map[string]bool{}
					}
					s.metricErrLogged[err.Error()] = true
					fmt.Fprintln(os.Stderr, "worker指标旁路: 采集失败:", err)
				}
				continue
			}
			if s.metricErrLogged != nil {
				for key := range s.metricErrLogged {
					fmt.Fprintln(os.Stderr, "worker指标旁路: 采集恢复")
					delete(s.metricErrLogged, key)
				}
			}
			if observedAt.Equal(lastEmittedAt) {
				continue
			}
			s.emitMetric(sample, windowMillis, lastSent)
			lastEmittedAt = observedAt
		}
	}
}

// emitMetric 只在 CPU 差值与内存同时可得且窗口为正时发射一次采样；
// windowMillis 由共享 metricsHub 提供（两次成功集群抓取的精确间隔，与采集器
// CPU counter 差值窗口一致）；collected_unix_milli 使用 worker 本地时钟
// （服务端只拒时间回退与同键异值）。
func (s *runtimeSidecar) emitMetric(sample kube.MetricSample, windowMillis int64, lastSent map[types.UID]int64) {
	if sample.CPUCores == nil || sample.MemoryWorkingSetBytes == nil || windowMillis <= 0 {
		return
	}
	nanoCores := math.Round(*sample.CPUCores * float64(windowMillis) * 1e6)
	if math.IsNaN(nanoCores) || nanoCores < 0 || nanoCores > math.MaxInt64 {
		return
	}
	collected := time.Now().UnixMilli()
	if last, ok := lastSent[sample.PodUID]; ok && collected <= last {
		collected = last + 1
	}
	lastSent[sample.PodUID] = collected
	// 发射失败只丢弃本次采样：journal 保留已持久化样本，下一轮重新采集。
	_ = s.emitter.RuntimeMetric(&platformv1.WorkerRuntimeMetric{
		WorkspaceId:           s.command.WorkspaceId,
		ApplicationId:         s.command.ApplicationId,
		ReleaseId:             s.command.ReleaseId,
		Generation:            s.command.Generation,
		PodUid:                string(sample.PodUID),
		CpuNanoCores:          int64(nanoCores),
		CpuWindowMillis:       windowMillis,
		MemoryWorkingSetBytes: *sample.MemoryWorkingSetBytes,
		CollectedUnixMilli:    collected,
	})
}

// runtimeTargets 从运行证据中选择旁路目标：就绪的当前发布 Pod 同时作为日志与
// 指标的首选目标；无就绪 Pod 时日志回退到存活（未终止、非 Deleting）的当前
// 发布 Pod，指标保持无目标。选择与 deploymentObservation 的 PodUid 一致，
// 绝不冒充其他发布的证据。
func runtimeTargets(command *platformv1.WorkerDeploymentCommand, evidence kube.RuntimeEvidence) (*kube.PodEvidence, *kube.PodEvidence) {
	var (
		logPod, metricPod, priorPod *kube.PodEvidence
		fallback                    kube.PodEvidence
		hasFallback                 bool
	)
	for i := range evidence.Pods {
		pod := &evidence.Pods[i]
		if pod.ReleaseID == "" || pod.Deleting || pod.Phase == string(corev1.PodSucceeded) || pod.Phase == string(corev1.PodFailed) {
			continue
		}
		if pod.ReleaseID != command.ReleaseId {
			if priorPod == nil {
				priorPod = pod
			}
			continue
		}
		if pod.Ready {
			if metricPod == nil {
				metricPod = pod
			}
			if logPod == nil {
				logPod = pod
			}
			continue
		}
		if !hasFallback {
			fallback, hasFallback = *pod, true
		}
	}
	if logPod == nil {
		logPod = priorPod
		if hasFallback {
			logPod = &fallback
		}
	}
	return logPod, metricPod
}
