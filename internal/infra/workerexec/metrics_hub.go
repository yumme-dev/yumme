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
}

func newMetricsHub(metrics MetricsSource, interval time.Duration) *metricsHub {
	if interval <= 0 {
		interval = time.Second
	}
	return &metricsHub{metrics: metrics, interval: interval}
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
	samples, err := h.metrics.Collect(ctx)
	h.mu.Lock()
	h.lastScrapeAt = now
	if err != nil {
		h.scrapeErr = err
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
	h.mu.Unlock()
	return snapshot, now, window, nil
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
