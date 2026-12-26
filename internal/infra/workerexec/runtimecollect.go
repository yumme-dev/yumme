package workerexec

// Basic metric sampling is a best-effort sidecar of the persistent runtime
// collector:
// - Metrics are enabled only when MetricsEnabled is set and kubelet
//   credentials are explicitly injected: each observe interval samples every
//   Ready, non-Deleting pod of the current release from the single shared
//   metrics-hub snapshot (zero extra kubelet scrapes), reusing the
//   kube.MetricsCollector startup-counter deltas; the first sample, counter
//   resets, or missing fields are truthfully skipped.
// The metrics goroutine is driven by a ctx derived from the collector
// lifecycle; any failure only discards sidecar work and never affects runtime
// observation state convergence.

import (
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// maxRuntimeTargets caps metric targets per release: the runtimeconfig
// contract allows at most 16 replicas, so 16 is the natural ceiling for
// per-pod sidecar sampling.
const maxRuntimeTargets = 16

// runtimeTarget identifies a metric sampling target: only current-release
// pods that are Ready and non-Deleting.
type runtimeTarget struct {
	podUID types.UID
}

// runtimeSidecar attaches to the collector lifecycle and samples every Ready
// target pod from the shared metrics-hub snapshot. targets is guarded by mu.
type runtimeSidecar struct {
	exec    *Executor
	command *platformv1.WorkerDeploymentCommand
	change  kube.RuntimeChange
	emitter Emitter

	wg sync.WaitGroup

	mu              sync.Mutex
	targets         []runtimeTarget
	metricErrLogged map[string]bool
}

func newRuntimeSidecar(exec *Executor, command *platformv1.WorkerDeploymentCommand, change kube.RuntimeChange, emitter Emitter) *runtimeSidecar {
	return &runtimeSidecar{
		exec:    exec,
		command: command,
		change:  change,
		emitter: emitter,
	}
}

// start launches the metrics loop when metrics collection is enabled; when
// MetricsEnabled=false no goroutine starts and zero metrics are emitted.
func (s *runtimeSidecar) start(ctx context.Context) {
	if s.exec.metricsHub != nil {
		s.wg.Add(1)
		go s.runMetrics(ctx)
	}
}

func (s *runtimeSidecar) wait() { s.wg.Wait() }

// update refreshes the Ready metric targets from the latest runtime evidence.
func (s *runtimeSidecar) update(evidence kube.RuntimeEvidence) {
	metricPods := runtimeMetricTargets(s.command, evidence)
	targets := make([]runtimeTarget, 0, len(metricPods))
	for i := range metricPods {
		targets = append(targets, runtimeTarget{podUID: metricPods[i].UID})
	}
	s.mu.Lock()
	s.targets = targets
	s.mu.Unlock()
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

// emitMetric emits one sample only when both CPU delta and memory are present
// and windowMillis is positive; collected_unix_milli uses the worker clock and
// is strictly incremented per pod UID.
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
	// Best-effort emission: a failed emit drops only this sample.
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
		NetworkRxBytesPerSec:  sample.NetworkRxBytesPerSec,
		NetworkTxBytesPerSec:  sample.NetworkTxBytesPerSec,
		DiskReadBytesPerSec:   sample.DiskReadBytesPerSec,
		DiskWriteBytesPerSec:  sample.DiskWriteBytesPerSec,
	})
}

// runtimeMetricTargets selects only Ready, non-Deleting, non-terminal pods of
// the current release, capped at maxRuntimeTargets. Selection never fakes
// another release's evidence.
func runtimeMetricTargets(command *platformv1.WorkerDeploymentCommand, evidence kube.RuntimeEvidence) []kube.PodEvidence {
	var metricPods []kube.PodEvidence
	for i := range evidence.Pods {
		pod := &evidence.Pods[i]
		if pod.ReleaseID == "" || pod.ReleaseID != command.ReleaseId || pod.Deleting || !pod.Ready || pod.Phase == string(corev1.PodSucceeded) || pod.Phase == string(corev1.PodFailed) {
			continue
		}
		if len(metricPods) < maxRuntimeTargets {
			metricPods = append(metricPods, *pod)
		}
	}
	return metricPods
}
