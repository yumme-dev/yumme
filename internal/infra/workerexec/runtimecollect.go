package workerexec

// Runtime log following and basic metric sampling are best-effort sidecars of
// the Deploy observe loop:
// - Logs follow every live pod of the current release, one stream per
//   (pod_uid, "app", restart_count) key, up to maxRuntimeFollowers concurrent
//   followers; chunks are bounded by LogChunkBytes and emitted at most at the
//   observe interval cadence. A pod restart opens a new stream, a drained key
//   is never re-followed, and disappearing pods or the end of Deploy stop the
//   matching followers. During rolling updates, when no current-release pod
//   exists yet, followers fall back to the previous release's live pods so
//   logs never go dark.
// - Metrics are enabled only when MetricsEnabled is set and kubelet
//   credentials are explicitly injected: each observe interval samples every
//   Ready, non-Deleting pod of the current release from the single shared
//   metrics-hub snapshot (zero extra kubelet scrapes), reusing the
//   kube.MetricsCollector startup-counter deltas; the first sample, counter
//   resets, or missing fields are truthfully skipped.
// All sidecar goroutines are driven by a ctx derived from the observe loop;
// any failure only discards sidecar work and never affects observeLoop state
// convergence; Seq=0 is delegated to workerclient.Journal, and redelivery
// replay deduplicates on both the journal and the control plane.

import (
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	"fmt"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	corev1 "k8s.io/api/core/v1"
	"os"

	"k8s.io/apimachinery/pkg/types"
)

// maxRuntimeFollowers caps concurrent log followers and metric targets per
// release: the runtimeconfig contract allows at most 16 replicas, so 16 is
// also the natural ceiling for per-pod sidecar work.
const maxRuntimeFollowers = 16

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

// runtimeSidecar attaches to the observeLoop lifecycle: the management loop
// reconciles the follower set against the latest evidence and emits log
// chunks at the observe interval, while the metrics loop samples every Ready
// target from the shared hub snapshot. updates/finished/chunks are bounded;
// followers/drained/foundNone/metricErrLogged are owned by the management
// loop goroutine only; targets is guarded by the mutex for the metrics loop.
type runtimeSidecar struct {
	exec    *Executor
	command *platformv1.WorkerDeploymentCommand
	change  kube.RuntimeChange
	emitter Emitter

	updates  chan kube.RuntimeEvidence
	finished chan streamResult
	chunks   chan runtimeLogChunk
	wg       sync.WaitGroup

	mu      sync.Mutex
	targets []runtimeTarget

	followers       map[string]context.CancelFunc
	drained         map[string]bool
	foundNone       bool
	metricErrLogged map[string]bool
}

func newRuntimeSidecar(exec *Executor, command *platformv1.WorkerDeploymentCommand, change kube.RuntimeChange, emitter Emitter) *runtimeSidecar {
	return &runtimeSidecar{
		exec:    exec,
		command: command,
		change:  change,
		emitter: emitter,
		updates: make(chan kube.RuntimeEvidence, 1),
		// Concurrent followers must never deadlock while exiting: the finished
		// buffer absorbs every follower reporting at once during reconciliation.
		finished: make(chan streamResult, maxRuntimeFollowers),
		// The chunk buffer only smooths read jitter within one observe interval;
		// when it fills, follower read sides back-pressure and kubelet keeps
		// buffering log files, no data loss.
		chunks:    make(chan runtimeLogChunk, 32),
		followers: map[string]context.CancelFunc{},
		drained:   map[string]bool{},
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

// run is the sidecar management loop: reconcile followers against the latest
// evidence, and emit queued log chunks at the observe interval.
func (s *runtimeSidecar) run(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.exec.options.ObserveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.stopAllFollowers()
			return
		case evidence := <-s.updates:
			s.applyEvidence(ctx, evidence)
		case result := <-s.finished:
			if result.drained {
				s.drained[result.key] = true
			}
			// Cancel the per-follower context even on natural drain so finished
			// streams never leak their contexts; the stream is already closed.
			if cancel, active := s.followers[result.key]; active {
				cancel()
				delete(s.followers, result.key)
			}
		case <-ticker.C:
			s.emitLogChunks()
		}
	}
}

// applyEvidence reconciles the sidecar with the latest runtime evidence: log
// followers track every live current-release pod (falling back to previous
// release pods during rolling updates), and metric targets record every
// Ready, non-Deleting current-release pod.
func (s *runtimeSidecar) applyEvidence(ctx context.Context, evidence kube.RuntimeEvidence) {
	logPods, metricPods := runtimeTargets(s.command, evidence)
	targets := make([]runtimeTarget, 0, len(metricPods))
	for i := range metricPods {
		targets = append(targets, runtimeTarget{podUID: metricPods[i].UID})
	}
	s.mu.Lock()
	s.targets = targets
	s.mu.Unlock()

	if len(logPods) == 0 {
		// Operability: when no eligible follow target exists, log the reason
		// once (pod count and eligibility) to make sidecar silence locatable.
		if len(s.followers) == 0 {
			s.foundNone = true
			fmt.Fprintln(os.Stderr, "worker日志旁路: 本轮无合格跟随目标, pods=", len(evidence.Pods))
		}
		s.stopAllFollowers()
		return
	}
	if s.foundNone {
		s.foundNone = false
		fmt.Fprintln(os.Stderr, "worker日志旁路: 恢复跟随", logPods[0].Name)
	}
	desired := make(map[string]bool, len(logPods))
	podsByKey := make(map[string]kube.PodEvidence, len(logPods))
	for _, pod := range logPods {
		key := followerKey(pod.UID, pod.Restarts)
		desired[key] = true
		podsByKey[key] = pod
	}
	// Stop followers whose stream keys are no longer desired (pod exited,
	// restarted, or the rolling update moved on); drained keys never restart.
	for key, cancel := range s.followers {
		if !desired[key] {
			cancel()
			delete(s.followers, key)
		}
	}
	for key := range desired {
		if _, active := s.followers[key]; active {
			continue
		}
		if s.drained[key] {
			continue
		}
		if len(s.followers) >= maxRuntimeFollowers {
			break
		}
		s.startFollower(ctx, key, podsByKey[key])
	}
}

// followerKey is the stream identity of one container instance: pod UID plus
// its current restart count.
func followerKey(podUID types.UID, restarts int32) string {
	return string(podUID) + "/" + strconv.Itoa(int(restarts))
}

// stopAllFollowers stops every active log follower; pending unemitted chunks
// are discarded per best-effort sidecar semantics.
func (s *runtimeSidecar) stopAllFollowers() {
	for key, cancel := range s.followers {
		cancel()
		delete(s.followers, key)
	}
}

// startFollower opens a follow stream for the given stream key. FollowLogs
// ownership and restart consistency checks all happen in the kube adapter;
// open failures are best-effort sidecar failures and wait for the next
// evidence update to retry.
func (s *runtimeSidecar) startFollower(ctx context.Context, key string, pod kube.PodEvidence) {
	streamCtx, cancel := context.WithCancel(ctx)
	// The namespace derives from the change's environment and space slugs (or
	// legacy fallback) so FollowLogs ownership checks pass.
	logNS := s.exec.options.RuntimeNamespace
	if s.change.Release.SpaceSlug != "" {
		logNS = kube.RuntimeNamespaceForEnv(s.change.Release.EnvironmentSlug, s.change.Release.SpaceSlug)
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
		// Operability: follow stream open failures land in the node log as-is
		// (sidecar semantics: no retry, no alert).
		fmt.Fprintln(os.Stderr, "worker日志旁路: 跟随流打开失败:", err)
		cancel()
		return
	}
	s.followers[key] = cancel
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
			WorkspaceId:    s.command.WorkspaceId,
			ApplicationId:  s.command.ApplicationId,
			OperationId:    s.command.OperationId,
			ReleaseId:      s.command.ReleaseId,
			Generation:     s.command.Generation,
			PodUid:         string(identity.podUID),
			PodReleaseId:   identity.podReleaseID,
			Container:      "app",
			RestartCount:   identity.restarts,
			Seq:            0,
			Content:        content,
			EnvironmentId:  s.command.EnvironmentId,
			DeploymentName: naming.NormalizeDeploymentSlug(s.command.DeploymentName),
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

// emitLogChunks drains up to max(1, len(s.followers)) (capped at
// maxRuntimeFollowers) queued chunks each observe interval so multi-pod log
// streams all make progress instead of one pod starving the others. Fields
// come truthfully from the current command and runtime evidence; Seq is fixed
// 0 and incremented by the journal per stream key. An emit failure stops only
// the failed follower (the next evidence update decides whether to retry);
// it never affects the observe loop.
func (s *runtimeSidecar) emitLogChunks() {
	budget := len(s.followers)
	if budget < 1 {
		budget = 1
	}
	if budget > maxRuntimeFollowers {
		budget = maxRuntimeFollowers
	}
	for i := 0; i < budget; i++ {
		var chunk runtimeLogChunk
		select {
		case chunk = <-s.chunks:
		default:
			return
		}
		value := &platformv1.WorkerRuntimeLog{
			WorkspaceId:    s.command.WorkspaceId,
			ApplicationId:  s.command.ApplicationId,
			OperationId:    s.command.OperationId,
			ReleaseId:      s.command.ReleaseId,
			Generation:     s.command.Generation,
			PodUid:         string(chunk.podUID),
			PodReleaseId:   chunk.podReleaseID,
			Container:      "app",
			RestartCount:   chunk.restarts,
			Seq:            0,
			Content:        chunk.content,
			EnvironmentId:  s.command.EnvironmentId,
			DeploymentName: naming.NormalizeDeploymentSlug(s.command.DeploymentName),
		}
		if err := s.emitter.RuntimeLog(value); err != nil {
			fmt.Fprintln(os.Stderr, "worker日志旁路: 发射失败:", err)
			if cancel, active := s.followers[followerKey(chunk.podUID, chunk.restarts)]; active {
				cancel()
				delete(s.followers, followerKey(chunk.podUID, chunk.restarts))
			}
		}
	}
}

// runMetrics emits one metric sample per Ready target pod of this release
// from the shared cluster metrics hub: the hub performs at most ONE kubelet
// scrape per observe interval for the whole node (single-flight), so scrape
// cost stays O(1) regardless of app or replica count, and windowMillis comes
// from the hub's coherent scrape cadence instead of per-sidecar timings.
// Failures only skip the round; lastSent keys the journal idempotency key
// (pod_uid, collected_unix_milli) strictly increasing PER POD, so emitting
// pod A never suppresses pod B in the same snapshot, and lastEmittedAt
// suppresses re-emitting a hub snapshot an overlapping tick has already sent.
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
			targets := slices.Clone(s.targets)
			s.mu.Unlock()
			if len(targets) == 0 {
				continue
			}
			// One shared cluster snapshot per round: zero extra kubelet scrapes
			// no matter how many replicas this release runs.
			snapshot, observedAt, windowMillis, err := s.exec.metricsHub.Latest(ctx)
			if err != nil {
				// Operability: metric collection failures silently retry per
				// sidecar semantics, but the first failure lands in the node log.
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
			lastEmittedAt = observedAt
			for _, target := range targets {
				sample, ok := snapshot[target.podUID]
				if !ok {
					// Pod missing from this scrape pass: truthfully skip.
					continue
				}
				s.emitMetric(sample, windowMillis, lastSent)
			}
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
		EnvironmentId:         s.command.EnvironmentId,
		DeploymentName:        naming.NormalizeDeploymentSlug(s.command.DeploymentName),
	})
}

// runtimeTargets selects sidecar targets from runtime evidence. Log pods are
// every live (non-terminal, non-deleting) pod of the current release — ready
// or not — so logs stream through the whole rollout; when the current release
// has no live pod yet (initial rollout window), they fall back to the previous
// release's live pods so logs never go dark, capped at maxRuntimeFollowers.
// Metric pods are only the Ready, non-Deleting pods of the current release.
// Selection never fakes another release's evidence, matching the PodUid
// reporting in deploymentObservation.
func runtimeTargets(command *platformv1.WorkerDeploymentCommand, evidence kube.RuntimeEvidence) ([]kube.PodEvidence, []kube.PodEvidence) {
	var logPods, metricPods, priorPods []kube.PodEvidence
	for i := range evidence.Pods {
		pod := &evidence.Pods[i]
		if pod.ReleaseID == "" || pod.Deleting || pod.Phase == string(corev1.PodSucceeded) || pod.Phase == string(corev1.PodFailed) {
			continue
		}
		if pod.ReleaseID != command.ReleaseId {
			if len(priorPods) < maxRuntimeFollowers {
				priorPods = append(priorPods, *pod)
			}
			continue
		}
		if pod.Ready && len(metricPods) < maxRuntimeFollowers {
			metricPods = append(metricPods, *pod)
		}
		if len(logPods) < maxRuntimeFollowers {
			logPods = append(logPods, *pod)
		}
	}
	if len(logPods) == 0 {
		logPods = priorPods
	}
	return logPods, metricPods
}
