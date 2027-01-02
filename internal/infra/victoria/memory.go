package victoria

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"
)

// defaultMemoryCap is the per-kind entry cap used when NewMemoryStore receives
// a non-positive cap.
const defaultMemoryCap = 10000

// MemoryStore is a bounded, thread-safe in-process implementation of both
// LogStore and MetricStore (plus NodeMetricStore for cluster node samples). It
// is used for unit/integration tests and as a dev/fallback store when external
// VictoriaLogs/VictoriaMetrics services are not configured.
//
// Writes are deduplicated idempotently on the same keys the domain kernel
// uses: (attempt_id, seq) for build logs, (stream, ref_id, seq) for events,
// (environment_id, deployment_id, deployment_name, pod_uid, collected_at) for
// metric samples and (cluster_id, machine_uid, machine_name, sampled_at) for
// node metric samples. Re-writing a key replaces the
// stored entry in place (identical content stays idempotent, conflicting
// content is last-writer-wins). When a kind grows beyond its cap, the oldest
// entries are trimmed.
type MemoryStore struct {
	mu              sync.RWMutex
	maxPerKind      int
	buildLogs       []BuildLogEntry
	events          []EventEntry
	metrics         []RuntimeMetricSample
	nodeMetrics     map[nodeMetricKey]*nodeMetricSeries
	nodeMetricFlat  []NodeMetricSample
	explicitNodeCap bool
}

const nodeMetricMaxNodes = 512
const nodeMetricRawCapacity = 360
const nodeMetricRollupCapacity = 673

type nodeMetricKey struct{ cluster, uid, name string }
type nodeMetricSeries struct {
	raw      []NodeMetricSample
	rawIndex map[int64]int
	next     int
	rollups  map[int64]rollupBucket
	latest   time.Time
}

type rollupBucket struct {
	first, last NodeMetricSample
	hasLast     bool
}

// NewMemoryStore returns an empty MemoryStore. A non-positive
// maxEntriesPerKind falls back to defaultMemoryCap (10000) entries per kind.
func NewMemoryStore(maxEntriesPerKind int) *MemoryStore {
	explicit := maxEntriesPerKind > 0
	if maxEntriesPerKind <= 0 {
		maxEntriesPerKind = defaultMemoryCap
	}
	return &MemoryStore{maxPerKind: maxEntriesPerKind, explicitNodeCap: explicit}
}

// trim keeps at most max recent entries, dropping the oldest ones. The
// in-place copy tolerates the overlapping ranges because append/copy use
// memmove semantics.
func trimEntries[T any](entries []T, max int) []T {
	if max > 0 && len(entries) > max {
		return append(entries[:0], entries[len(entries)-max:]...)
	}
	return entries
}

// ---------- Deduplication keys ----------

func sameBuildLogKey(a, b BuildLogEntry) bool {
	return a.AttemptID == b.AttemptID && a.Seq == b.Seq
}

func sameEventKey(a, b EventEntry) bool {
	return a.Stream == b.Stream && a.RefID == b.RefID && a.Seq == b.Seq
}

func sameMetricKey(a, b RuntimeMetricSample) bool {
	// Samples are stored with millisecond precision (see Client), so the
	// idempotency key uses the same granularity.
	return a.EnvironmentID == b.EnvironmentID && a.DeploymentID == b.DeploymentID && a.DeploymentName == b.DeploymentName && a.PodUID == b.PodUID && a.CollectedAt.UnixMilli() == b.CollectedAt.UnixMilli()
}

func sameNodeMetricKey(a, b NodeMetricSample) bool {
	// Node samples are stored with millisecond precision like runtime samples
	// (see Client), so the idempotency key uses the same granularity.
	return a.ClusterID == b.ClusterID && a.MachineUID == b.MachineUID && a.MachineName == b.MachineName && a.SampledAt.UnixMilli() == b.SampledAt.UnixMilli()
}

// ---------- LogStore ----------

// WriteBuildLog implements LogStore.
func (s *MemoryStore) WriteBuildLog(_ context.Context, entries ...BuildLogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		replaced := false
		for i := range s.buildLogs {
			if sameBuildLogKey(s.buildLogs[i], e) {
				s.buildLogs[i] = e
				replaced = true
				break
			}
		}
		if !replaced {
			s.buildLogs = append(s.buildLogs, e)
		}
	}
	s.buildLogs = trimEntries(s.buildLogs, s.maxPerKind)
	return nil
}

// QueryBuildLogs implements LogStore. It returns entries scoped to the
// workspace/application pair with Seq > AfterSeq, optionally narrowed to one
// build, sorted ascending by (Timestamp, Seq) and truncated to Limit.
func (s *MemoryStore) QueryBuildLogs(_ context.Context, q BuildLogQuery) ([]BuildLogEntry, error) {
	if q.WorkspaceID == "" || q.ApplicationID == "" {
		return nil, ErrMissingScope
	}
	limit := clampLimit(q.Limit)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]BuildLogEntry, 0, len(s.buildLogs))
	for _, e := range s.buildLogs {
		if e.WorkspaceID != q.WorkspaceID || e.ApplicationID != q.ApplicationID {
			continue
		}
		if q.BuildID != "" && e.BuildID != q.BuildID {
			continue
		}
		if e.Seq <= q.AfterSeq {
			continue
		}
		out = append(out, e)
	}
	sortBuildLogs(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// WriteEvent implements LogStore. Event streams are validated for parity with
// Client.WriteEvent so both implementations enforce the same contract.
func (s *MemoryStore) WriteEvent(_ context.Context, entries ...EventEntry) error {
	if len(entries) == 0 {
		return nil
	}
	for _, e := range entries {
		if e.Stream != StreamBuildEvent && e.Stream != StreamRuntimeObservation {
			return ErrInvalidStream
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		// Keep stored payloads decoupled from caller-owned maps.
		e.Payload = copyPayload(e.Payload)
		replaced := false
		for i := range s.events {
			if sameEventKey(s.events[i], e) {
				s.events[i] = e
				replaced = true
				break
			}
		}
		if !replaced {
			s.events = append(s.events, e)
		}
	}
	s.events = trimEntries(s.events, s.maxPerKind)
	return nil
}

// QueryEvents implements LogStore. An empty Stream matches both event
// streams; RefID narrows the result to one attempt or operation when set.
func (s *MemoryStore) QueryEvents(_ context.Context, q EventQuery) ([]EventEntry, error) {
	if q.WorkspaceID == "" || q.ApplicationID == "" {
		return nil, ErrMissingScope
	}
	if q.Stream != "" && q.Stream != StreamBuildEvent && q.Stream != StreamRuntimeObservation {
		return nil, ErrInvalidStream
	}
	limit := clampLimit(q.Limit)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]EventEntry, 0, len(s.events))
	for _, e := range s.events {
		if e.WorkspaceID != q.WorkspaceID || e.ApplicationID != q.ApplicationID {
			continue
		}
		if q.EnvironmentID != "" && e.EnvironmentID != q.EnvironmentID {
			continue
		}
		if q.DeploymentID != "" && q.DeploymentID != e.DeploymentID {
			continue
		}
		if q.DeploymentName != "" && e.DeploymentName != q.DeploymentName {
			continue
		}
		if q.Stream != "" && e.Stream != q.Stream {
			continue
		}
		if q.RefID != "" && e.RefID != q.RefID {
			continue
		}
		e.Payload = copyPayload(e.Payload)
		out = append(out, e)
	}
	sortEvents(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// ---------- MetricStore ----------

// cloneMetricSample copies optional pointer fields so callers cannot mutate
// stored samples in place.
func cloneMetricSample(s RuntimeMetricSample) RuntimeMetricSample {
	cloneInt64 := func(p *int64) *int64 {
		if p == nil {
			return nil
		}
		v := *p
		return &v
	}
	s.NetworkRxBytesPerSec = cloneInt64(s.NetworkRxBytesPerSec)
	s.NetworkTxBytesPerSec = cloneInt64(s.NetworkTxBytesPerSec)
	s.DiskReadBytesPerSec = cloneInt64(s.DiskReadBytesPerSec)
	s.DiskWriteBytesPerSec = cloneInt64(s.DiskWriteBytesPerSec)
	return s
}

// WriteRuntimeMetric implements MetricStore.
func (s *MemoryStore) WriteRuntimeMetric(_ context.Context, samples ...RuntimeMetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sample := range samples {
		sample = cloneMetricSample(sample)
		replaced := false
		for i := range s.metrics {
			if sameMetricKey(s.metrics[i], sample) {
				s.metrics[i] = sample
				replaced = true
				break
			}
		}
		if !replaced {
			s.metrics = append(s.metrics, sample)
		}
	}
	s.metrics = trimEntries(s.metrics, s.maxPerKind)
	return nil
}

// QueryRuntimeMetrics implements MetricStore. Every non-empty filter is
// applied; Since and Until bound CollectedAt inclusively; Step is accepted but
// ignored so callers always receive exact raw samples, sorted ascending by
// (CollectedAt, PodUID) and truncated to the newest Limit samples, matching
// the Client tail semantics.
func (s *MemoryStore) QueryRuntimeMetrics(_ context.Context, q RuntimeMetricQuery) ([]RuntimeMetricSample, error) {
	if q.WorkspaceID == "" || q.ApplicationID == "" {
		return nil, ErrMissingScope
	}
	limit := clampLimit(q.Limit)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]RuntimeMetricSample, 0, len(s.metrics))
	for _, sample := range s.metrics {
		if sample.WorkspaceID != q.WorkspaceID || sample.ApplicationID != q.ApplicationID {
			continue
		}
		if q.EnvironmentID != "" && sample.EnvironmentID != q.EnvironmentID {
			continue
		}
		if q.DeploymentID != "" && q.DeploymentID != sample.DeploymentID {
			continue
		}
		if q.DeploymentName != "" && sample.DeploymentName != q.DeploymentName {
			continue
		}
		if q.ReleaseID != "" && sample.ReleaseID != q.ReleaseID {
			continue
		}
		if q.PodUID != "" && sample.PodUID != q.PodUID {
			continue
		}
		if !q.Since.IsZero() && sample.CollectedAt.Before(q.Since) {
			continue
		}
		if !q.Until.IsZero() && sample.CollectedAt.After(q.Until) {
			continue
		}
		out = append(out, cloneMetricSample(sample))
	}
	sortMetrics(out)
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

// sortNodeMetrics orders node samples ascending by (SampledAt, MachineName,
// MachineUID) — the stable ordering shared by MemoryStore and Client queries.
func sortNodeMetrics(samples []NodeMetricSample) {
	slices.SortStableFunc(samples, func(a, b NodeMetricSample) int {
		return cmp.Or(
			a.SampledAt.Compare(b.SampledAt),
			strings.Compare(a.MachineName, b.MachineName),
			strings.Compare(a.MachineUID, b.MachineUID),
		)
	})
}

// ---------- NodeMetricStore ----------

// WriteNodeMetric implements NodeMetricStore. Validation matches
// Client.WriteNodeMetric so both implementations enforce the same contract.
func (s *MemoryStore) WriteNodeMetric(_ context.Context, samples ...NodeMetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	for i := range samples {
		if err := validateNodeMetricSample(samples[i]); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.explicitNodeCap {
		for _, sample := range samples {
			found := false
			for i := range s.nodeMetricFlat {
				if sameNodeMetricKey(s.nodeMetricFlat[i], sample) {
					s.nodeMetricFlat[i] = sample
					found = true
					break
				}
			}
			if !found {
				s.nodeMetricFlat = append(s.nodeMetricFlat, sample)
			}
		}
		s.nodeMetricFlat = trimEntries(s.nodeMetricFlat, s.maxPerKind)
		return nil
	}
	if s.nodeMetrics == nil {
		s.nodeMetrics = make(map[nodeMetricKey]*nodeMetricSeries)
	}
	for _, sample := range samples {
		key := nodeMetricKey{sample.ClusterID, sample.MachineUID, sample.MachineName}
		series := s.nodeMetrics[key]
		if series == nil {
			if len(s.nodeMetrics) >= nodeMetricMaxNodes {
				var oldest nodeMetricKey
				var oldestTime time.Time
				for k, v := range s.nodeMetrics {
					if oldestTime.IsZero() || v.latest.Before(oldestTime) {
						oldest, oldestTime = k, v.latest
					}
				}
				delete(s.nodeMetrics, oldest)
			}
			series = &nodeMetricSeries{rawIndex: make(map[int64]int), rollups: make(map[int64]rollupBucket)}
			s.nodeMetrics[key] = series
		}
		previousBucket := series.latest.Unix() / 900
		if sample.SampledAt.After(series.latest) {
			series.latest = sample.SampledAt
		}
		stamp := sample.SampledAt.UnixMilli()
		if i, ok := series.rawIndex[stamp]; ok {
			series.raw[i] = sample
		} else if len(series.raw) < nodeMetricRawCapacity {
			series.rawIndex[stamp] = len(series.raw)
			series.raw = append(series.raw, sample)
		} else {
			delete(series.rawIndex, series.raw[series.next].SampledAt.UnixMilli())
			series.raw[series.next] = sample
			series.rawIndex[stamp] = series.next
			series.next = (series.next + 1) % nodeMetricRawCapacity
		}
		bucket := sample.SampledAt.Unix() / 900
		cutoff := series.latest.Unix()/900 - nodeMetricRollupCapacity + 1
		if bucket >= cutoff {
			old, ok := series.rollups[bucket]
			if !ok {
				old.first = sample
			} else if sample.SampledAt.Before(old.first.SampledAt) {
				if !old.hasLast {
					old.last = old.first
					old.hasLast = true
				}
				old.first = sample
			} else if sample.SampledAt.Equal(old.first.SampledAt) {
				old.first = sample
			} else if !old.hasLast || !sample.SampledAt.Before(old.last.SampledAt) {
				old.last = sample
				old.hasLast = true
			}
			series.rollups[bucket] = old
		}
		if series.latest.Unix()/900 != previousBucket {
			for b := range series.rollups {
				if b < cutoff {
					delete(series.rollups, b)
				}
			}
		}
	}

	return nil
}

// QueryNodeMetrics implements NodeMetricStore. It requires a non-empty
// ClusterID, applies the optional MachineName filter and the inclusive
// Since/Until window, sorts ascending by (SampledAt, MachineName, MachineUID)
// and truncates to the newest Limit samples, matching the Client tail
// semantics.
func (s *MemoryStore) QueryNodeMetrics(_ context.Context, q NodeMetricQuery) ([]NodeMetricSample, error) {
	if q.ClusterID == "" {
		return nil, ErrMissingClusterScope
	}
	limit := clampLimit(q.Limit)
	if limit > 1000 {
		limit = 1000
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]NodeMetricSample, 0)
	if s.explicitNodeCap {
		for _, sample := range s.nodeMetricFlat {
			if sample.ClusterID == q.ClusterID && (q.MachineName == "" || sample.MachineName == q.MachineName) && (q.Since.IsZero() || !sample.SampledAt.Before(q.Since)) && (q.Until.IsZero() || !sample.SampledAt.After(q.Until)) {
				out = append(out, sample)
			}
		}
		sortNodeMetrics(out)
		return downsampleNodeMetrics(out, q.Since, q.Until, limit), nil
	}
	for key, series := range s.nodeMetrics {
		if key.cluster != q.ClusterID || (q.MachineName != "" && key.name != q.MachineName) {
			continue
		}
		seen := make(map[int64]bool)
		appendSample := func(sample NodeMetricSample) {
			if (!q.Since.IsZero() && sample.SampledAt.Before(q.Since)) || (!q.Until.IsZero() && sample.SampledAt.After(q.Until)) {
				return
			}
			stamp := sample.SampledAt.UnixMilli()
			if !seen[stamp] {
				seen[stamp] = true
				out = append(out, sample)
			}
		}
		for _, sample := range series.raw {
			appendSample(sample)
		}
		for _, bucket := range series.rollups {
			appendSample(bucket.first)
			if bucket.hasLast {
				appendSample(bucket.last)
			}
		}
	}

	sortNodeMetrics(out)
	out = downsampleNodeMetrics(out, q.Since, q.Until, limit)
	return out, nil
}

// copyPayload duplicates an event payload map so stored and returned entries
// never share mutable state with callers.
func copyPayload(payload map[string]any) map[string]any {
	if payload == nil {
		return nil
	}
	out := make(map[string]any, len(payload))
	for k, v := range payload {
		out[k] = v
	}
	return out
}

// downsampleNodeMetrics selects one real sample per time bucket without filling gaps.
func downsampleNodeMetrics(samples []NodeMetricSample, since, until time.Time, limit int) []NodeMetricSample {
	if len(samples) <= limit {
		return samples
	}
	if limit <= 0 {
		return nil
	}
	if since.IsZero() {
		since = samples[0].SampledAt
	}
	if until.IsZero() {
		until = samples[len(samples)-1].SampledAt
	}
	groups := make(map[string][]NodeMetricSample)
	keys := make([]string, 0)
	for _, sample := range samples {
		key := "uid:" + sample.MachineUID
		if sample.MachineUID == "" {
			key = "name:" + sample.MachineName
		}
		if _, ok := groups[key]; !ok {
			keys = append(keys, key)
		}
		groups[key] = append(groups[key], sample)
	}
	slices.Sort(keys)
	if len(keys) > limit {
		keys = keys[:limit]
	}
	perNode := max(1, limit/len(keys))
	span := until.Sub(since)
	out := make([]NodeMetricSample, 0, limit)
	for _, key := range keys {
		group := groups[key]
		if len(group) <= perNode {
			out = append(out, group...)
			continue
		}
		if perNode == 1 || span <= 0 {
			out = append(out, group[0])
			continue
		}
		start := len(out)
		lastBucket := -1
		for _, sample := range group {
			bucket := int(float64(sample.SampledAt.Sub(since)) / float64(span) * float64(perNode-1))
			bucket = max(0, min(perNode-1, bucket))
			if bucket != lastBucket {
				out = append(out, sample)
				lastBucket = bucket
			} else if bucket != 0 && len(out) > start {
				out[len(out)-1] = sample
			}
		}
	}
	sortNodeMetrics(out)
	return out
}
