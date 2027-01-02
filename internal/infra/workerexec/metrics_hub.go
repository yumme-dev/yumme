// Shared cluster-wide metrics hub: one kubelet scrape per observe interval
// serves every runtime sidecar on the node. Per-sidecar Collect() calls made N
// apps cost N full cluster scrapes per interval (O(N×M) amplification), and
// each sidecar computed its CPU rate window from its own scrape timestamps,
// corrupting the rate when scrapes drifted apart. The hub runs Collect() at
// most once per observe interval with single-flight coalescing, keeps the
// coherent cluster snapshot, and derives windowMillis from its own successful
// scrape cadence — exactly the span the collector's CPU counter delta covers —
// so every consumer sees identical, accurate windows.
package workerexec

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/kube"
	"k8s.io/apimachinery/pkg/types"
)

// MetricsSource abstracts the kubelet metrics collector behind the hub so
// tests can inject counting fakes; *kube.MetricsCollector is the production
// implementation.
type MetricsSource interface {
	Collect(ctx context.Context) ([]kube.MetricSample, error)
}

// NodeMetricsSource abstracts the cluster-wide node collector
// (kube.MetricsCollector.CollectNodes) behind the hub. The hub type-asserts
// it once at construction; hubs built over a source that does not implement
// it serve empty node snapshots without error.
type NodeMetricsSource interface {
	CollectNodes(ctx context.Context) ([]kube.NodeMetricSample, error)
}

// SystemMetricsSource abstracts single-pass scraping that yields both user
// application pod samples and whitelisted system component pod samples from
// the same kubelet HTTP responses.
type SystemMetricsSource interface {
	CollectWithSystem(ctx context.Context) ([]kube.MetricSample, []kube.SystemPodMetricSample, error)
}

// Compile-time check: the production collector satisfies all hub sources.
var (
	_ NodeMetricsSource   = (*kube.MetricsCollector)(nil)
	_ SystemMetricsSource = (*kube.MetricsCollector)(nil)
)

const systemMetricsFreshnessWindow = 90 * time.Second

// metricsHub is a single-flight TTL cache over one cluster scrape per observe
// interval.
type metricsHub struct {
	metrics  MetricsSource
	interval time.Duration

	scrapeMu     sync.Mutex // serializes scrapes: at most one flight per interval
	mu           sync.Mutex // guards the cached fields below
	snapshot     map[types.UID]kube.MetricSample
	observedAt   time.Time
	windowMillis int64
	scrapeErr    error
	// lastScrapeAt keys freshness over any attempt so a failing kubelet is not
	// hammered once per consumer; lastSuccessAt keys the CPU window because the
	// collector's counter baseline only advances on successful scrapes.
	lastScrapeAt  time.Time
	lastSuccessAt time.Time

	// System component pod snapshot populated atomically from the same
	// CollectWithSystem pass as snapshot above.
	systemSource        SystemMetricsSource
	systemSnapshot      map[types.UID]kube.SystemPodMetricSample
	systemObservedAt    time.Time
	lastSystemSuccessAt time.Time
	systemScrapeErr     error
	refreshing          atomic.Bool

	// Node snapshot state mirrors the pod state above but is fully independent
	// (own scrape mutex and freshness timestamp) so pod and node scrapes never
	// starve or mask each other. nodeSource is nil when the constructed source
	// does not implement NodeMetricsSource.
	nodeSource       NodeMetricsSource
	nodeScrapeMu     sync.Mutex
	nodeSnapshot     map[types.UID]kube.NodeMetricSample
	nodeObservedAt   time.Time
	nodeLastScrapeAt time.Time
	nodeScrapeErr    error
}

func newMetricsHub(metrics MetricsSource, interval time.Duration) *metricsHub {
	if interval <= 0 {
		interval = time.Second
	}
	nodeSource, _ := metrics.(NodeMetricsSource)
	systemSource, _ := metrics.(SystemMetricsSource)
	return &metricsHub{metrics: metrics, interval: interval, nodeSource: nodeSource, systemSource: systemSource}
}

// isFreshLocked reports whether the cached snapshot (or cached failure) is
// still within the observe interval.
func (h *metricsHub) isFreshLocked() bool {
	return !h.lastScrapeAt.IsZero() && time.Since(h.lastScrapeAt) < h.interval
}

// cachedLocked returns the cached result; the returned map must be treated as
// read-only by callers.
func (h *metricsHub) cachedLocked() (map[types.UID]kube.MetricSample, time.Time, int64, error) {
	return h.snapshot, h.observedAt, h.windowMillis, h.scrapeErr
}

// Latest returns the cluster snapshot, scraping at most once per observe
// interval. Concurrent callers share one Collect() call: the first caller past
// the freshness check performs the scrape while the rest block on scrapeMu and
// then find the snapshot fresh. windowMillis is the exact gap between the last
// two successful scrapes — the same window the collector's CPU counter delta
// spans. On scrape failure the error is cached for the rest of the interval;
// callers skip the round and the next interval retries.
func (h *metricsHub) Latest(ctx context.Context) (map[types.UID]kube.MetricSample, time.Time, int64, error) {
	h.mu.Lock()
	if h.isFreshLocked() {
		snapshot, observedAt, windowMillis, scrapeErr := h.cachedLocked()
		h.mu.Unlock()
		return snapshot, observedAt, windowMillis, scrapeErr
	}
	h.mu.Unlock()
	// Single-flight: wait for any in-flight scrape, then re-check freshness so
	// concurrent callers share the winner's result.
	h.scrapeMu.Lock()
	defer h.scrapeMu.Unlock()
	h.mu.Lock()
	if h.isFreshLocked() {
		snapshot, observedAt, windowMillis, scrapeErr := h.cachedLocked()
		h.mu.Unlock()
		return snapshot, observedAt, windowMillis, scrapeErr
	}
	h.mu.Unlock()

	now := time.Now().UTC()
	var (
		samples    []kube.MetricSample
		sysSamples []kube.SystemPodMetricSample
		err        error
	)
	if h.systemSource != nil {
		samples, sysSamples, err = h.systemSource.CollectWithSystem(ctx)
	} else {
		samples, err = h.metrics.Collect(ctx)
	}
	h.mu.Lock()
	h.lastScrapeAt = now
	if err != nil {
		h.scrapeErr = err
		if h.systemSource != nil {
			h.systemScrapeErr = err
		}
		h.mu.Unlock()
		return nil, time.Time{}, 0, err
	}
	window := int64(0)
	if !h.lastSuccessAt.IsZero() {
		window = now.Sub(h.lastSuccessAt).Milliseconds()
	}
	h.lastSuccessAt = now
	snapshot := make(map[types.UID]kube.MetricSample, len(samples))
	for _, sample := range samples {
		snapshot[sample.PodUID] = sample
	}
	h.snapshot = snapshot
	h.observedAt = now
	h.windowMillis = window
	h.scrapeErr = nil
	if h.systemSource != nil {
		sysSnap := make(map[types.UID]kube.SystemPodMetricSample, len(sysSamples))
		for _, sample := range sysSamples {
			sysSnap[sample.PodUID] = sample
		}
		h.systemSnapshot = sysSnap
		h.systemObservedAt = now
		h.lastSystemSuccessAt = now
		h.systemScrapeErr = nil
	}
	h.mu.Unlock()
	return snapshot, now, window, nil
}

// CachedSystemSnapshot returns the latest cached system component pod metrics
// snapshot without triggering a kubelet scrape. When the latest scrape failed
// or the last successful sample is older than 90s, it returns (nil, zero) so
// callers keep fresh workload/Pod metadata while clearing stale load metrics.
// A nil hub yields (nil, zero). Callers must treat the returned map as read-only.
func (h *metricsHub) CachedSystemSnapshot() (map[types.UID]kube.SystemPodMetricSample, time.Time) {
	if h == nil {
		return nil, time.Time{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.systemScrapeErr != nil || h.lastSystemSuccessAt.IsZero() || time.Since(h.lastSystemSuccessAt) > systemMetricsFreshnessWindow {
		return nil, time.Time{}
	}
	return h.systemSnapshot, h.systemObservedAt
}

// RefreshAsync triggers a non-blocking single-flight Latest() refresh when the
// cached snapshot is stale so heartbeats never block on kubelet scrapes even
// on clusters with zero running user applications.
func (h *metricsHub) RefreshAsync(ctx context.Context) {
	if h == nil {
		return
	}
	h.mu.Lock()
	fresh := h.isFreshLocked()
	h.mu.Unlock()
	if fresh {
		return
	}
	if !h.refreshing.CompareAndSwap(false, true) {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	go func() {
		defer h.refreshing.Store(false)
		refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, _, _, _ = h.Latest(refreshCtx)
	}()
}

// CachedSnapshot returns the latest cached cluster metrics snapshot without
// triggering a kubelet scrape. A nil hub yields (nil, zero). Callers must
// treat the returned map as read-only; it is the same map the hub mutates on
// the next successful scrape, so consumers copy any values they keep.
func (h *metricsHub) CachedSnapshot() (map[types.UID]kube.MetricSample, time.Time) {
	if h == nil {
		return nil, time.Time{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshot, h.observedAt
}

// Sample returns the latest snapshot entry for one pod together with the
// coherent window the CPU rate was computed over. A pod missing from the
// snapshot (not scraped on this pass) yields a zero sample without error.
func (h *metricsHub) Sample(ctx context.Context, podUID types.UID) (kube.MetricSample, time.Time, int64, error) {
	snapshot, observedAt, windowMillis, err := h.Latest(ctx)
	if err != nil {
		return kube.MetricSample{}, time.Time{}, 0, err
	}
	return snapshot[podUID], observedAt, windowMillis, nil
}

// isNodeFreshLocked reports whether the cached node snapshot (or cached
// failure) is still within the observe interval.
func (h *metricsHub) isNodeFreshLocked() bool {
	return !h.nodeLastScrapeAt.IsZero() && time.Since(h.nodeLastScrapeAt) < h.interval
}

// LatestNodes returns the cluster-wide node snapshot keyed by NodeUID,
// scraping at most once per observe interval with the same single-flight
// coalescing as Latest but on its own scrape mutex and freshness timestamp, so
// pod and node collection never starve or mask each other. On scrape failure
// the error is cached for the rest of the interval. When the constructed
// source does not implement NodeMetricsSource it returns (nil, zero, nil).
func (h *metricsHub) LatestNodes(ctx context.Context) (map[types.UID]kube.NodeMetricSample, time.Time, error) {
	if h == nil || h.nodeSource == nil {
		return nil, time.Time{}, nil
	}
	h.mu.Lock()
	if h.isNodeFreshLocked() {
		snapshot, observedAt, scrapeErr := h.nodeSnapshot, h.nodeObservedAt, h.nodeScrapeErr
		h.mu.Unlock()
		return snapshot, observedAt, scrapeErr
	}
	h.mu.Unlock()
	// Single-flight: wait for any in-flight node scrape, then re-check
	// freshness so concurrent callers share the winner's result.
	h.nodeScrapeMu.Lock()
	defer h.nodeScrapeMu.Unlock()
	h.mu.Lock()
	if h.isNodeFreshLocked() {
		snapshot, observedAt, scrapeErr := h.nodeSnapshot, h.nodeObservedAt, h.nodeScrapeErr
		h.mu.Unlock()
		return snapshot, observedAt, scrapeErr
	}
	h.mu.Unlock()

	now := time.Now().UTC()
	samples, err := h.nodeSource.CollectNodes(ctx)
	h.mu.Lock()
	h.nodeLastScrapeAt = now
	if err != nil {
		h.nodeScrapeErr = err
		h.mu.Unlock()
		return nil, time.Time{}, err
	}
	snapshot := make(map[types.UID]kube.NodeMetricSample, len(samples))
	for _, sample := range samples {
		snapshot[sample.NodeUID] = sample
	}
	h.nodeSnapshot = snapshot
	h.nodeObservedAt = now
	h.nodeScrapeErr = nil
	h.mu.Unlock()
	return snapshot, now, nil
}

// CachedNodeSnapshot returns the latest cached node snapshot without
// triggering a scrape. A nil hub yields (nil, zero). Callers must treat the
// returned map as read-only; it is the same map the hub replaces on the next
// successful scrape, so consumers copy any values they keep.
func (h *metricsHub) CachedNodeSnapshot() (map[types.UID]kube.NodeMetricSample, time.Time) {
	if h == nil {
		return nil, time.Time{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.nodeSnapshot, h.nodeObservedAt
}
