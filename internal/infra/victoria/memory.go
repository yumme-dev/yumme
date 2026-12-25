package victoria

import (
	"context"
	"strings"
	"sync"
)

// defaultMemoryCap is the per-kind entry cap used when NewMemoryStore receives
// a non-positive cap.
const defaultMemoryCap = 10000

// MemoryStore is a bounded, thread-safe in-process implementation of both
// LogStore and MetricStore. It is used for unit/integration tests and as a
// dev/fallback store when external VictoriaLogs/VictoriaMetrics services are
// not configured.
//
// Writes are deduplicated idempotently on the same keys the domain kernel
// uses: (attempt_id, seq) for build logs, (workspace_id, application_id,
// pod_uid, container, restart_count, seq) for runtime logs, (stream, ref_id,
// seq) for events and (pod_uid, collected_at) for metric samples. Re-writing a
// key replaces the stored entry in place (identical content stays
// idempotent, conflicting content is last-writer-wins). When a kind grows
// beyond its cap, the oldest entries are trimmed.
type MemoryStore struct {
	mu          sync.RWMutex
	maxPerKind  int
	buildLogs   []BuildLogEntry
	runtimeLogs []RuntimeLogEntry
	events      []EventEntry
	metrics     []RuntimeMetricSample
}

// NewMemoryStore returns an empty MemoryStore. A non-positive
// maxEntriesPerKind falls back to defaultMemoryCap (10000) entries per kind.
func NewMemoryStore(maxEntriesPerKind int) *MemoryStore {
	if maxEntriesPerKind <= 0 {
		maxEntriesPerKind = defaultMemoryCap
	}
	return &MemoryStore{maxPerKind: maxEntriesPerKind}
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

func sameRuntimeLogKey(a, b RuntimeLogEntry) bool {
	return a.WorkspaceID == b.WorkspaceID &&
		a.ApplicationID == b.ApplicationID &&
		a.EnvironmentID == b.EnvironmentID &&
		a.DeploymentName == b.DeploymentName &&
		a.PodUID == b.PodUID &&
		a.Container == b.Container &&
		a.RestartCount == b.RestartCount &&
		a.Seq == b.Seq
}

func sameEventKey(a, b EventEntry) bool {
	return a.Stream == b.Stream && a.RefID == b.RefID && a.Seq == b.Seq
}

func sameMetricKey(a, b RuntimeMetricSample) bool {
	// Samples are stored with millisecond precision (see Client), so the
	// idempotency key uses the same granularity.
	return a.EnvironmentID == b.EnvironmentID && a.DeploymentName == b.DeploymentName && a.PodUID == b.PodUID && a.CollectedAt.UnixMilli() == b.CollectedAt.UnixMilli()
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

// WriteRuntimeLog implements LogStore.
func (s *MemoryStore) WriteRuntimeLog(_ context.Context, entries ...RuntimeLogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		replaced := false
		for i := range s.runtimeLogs {
			if sameRuntimeLogKey(s.runtimeLogs[i], e) {
				s.runtimeLogs[i] = e
				replaced = true
				break
			}
		}
		if !replaced {
			s.runtimeLogs = append(s.runtimeLogs, e)
		}
	}
	s.runtimeLogs = trimEntries(s.runtimeLogs, s.maxPerKind)
	return nil
}

// QueryRuntimeLogs implements LogStore. Every non-empty filter is applied;
// Search matches entries whose content contains it as a substring; Since and
// Until bound the timestamp inclusively.
func (s *MemoryStore) QueryRuntimeLogs(_ context.Context, q RuntimeLogQuery) ([]RuntimeLogEntry, error) {
	if q.WorkspaceID == "" || q.ApplicationID == "" {
		return nil, ErrMissingScope
	}
	limit := clampLimit(q.Limit)
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]RuntimeLogEntry, 0, len(s.runtimeLogs))
	for _, e := range s.runtimeLogs {
		if e.WorkspaceID != q.WorkspaceID || e.ApplicationID != q.ApplicationID {
			continue
		}
		if q.EnvironmentID != "" && e.EnvironmentID != q.EnvironmentID {
			continue
		}
		if q.DeploymentName != "" && e.DeploymentName != q.DeploymentName {
			continue
		}
		if q.ReleaseID != "" && e.ReleaseID != q.ReleaseID {
			continue
		}
		if q.PodUID != "" && e.PodUID != q.PodUID {
			continue
		}
		if q.Container != "" && e.Container != q.Container {
			continue
		}
		if !q.Since.IsZero() && e.Timestamp.Before(q.Since) {
			continue
		}
		if !q.Until.IsZero() && e.Timestamp.After(q.Until) {
			continue
		}
		if q.Search != "" && !strings.Contains(e.Content, q.Search) {
			continue
		}
		out = append(out, e)
	}
	sortRuntimeLogs(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// LatestRuntimeLog implements LogStore. It returns the entry with the highest
// Seq for the exact (workspace, application, pod, container, restart_count)
// stream, or (nil, nil) when the stream has no stored entries. The returned
// pointer references a copy, never the stored entry. It delegates to the
// unscoped variant of LatestRuntimeLogForSlot.
func (s *MemoryStore) LatestRuntimeLog(ctx context.Context, workspaceID, applicationID, podUID, container string, restartCount int32) (*RuntimeLogEntry, error) {
	return s.LatestRuntimeLogForEnv(ctx, workspaceID, applicationID, "", podUID, container, restartCount)
}

// LatestRuntimeLogForEnv narrows LatestRuntimeLog to a single deployment
// environment when environmentID is non-empty; empty environmentID preserves
// legacy unscoped matching. It delegates to LatestRuntimeLogForSlot without a
// deployment filter.
func (s *MemoryStore) LatestRuntimeLogForEnv(ctx context.Context, workspaceID, applicationID, environmentID, podUID, container string, restartCount int32) (*RuntimeLogEntry, error) {
	return s.LatestRuntimeLogForSlot(ctx, workspaceID, applicationID, environmentID, "", podUID, container, restartCount)
}

// LatestRuntimeLogForSlot narrows LatestRuntimeLog to one deployment slot:
// non-empty environmentID and deploymentName each add an exact filter, empty
// values preserve legacy unscoped matching.
func (s *MemoryStore) LatestRuntimeLogForSlot(_ context.Context, workspaceID, applicationID, environmentID, deploymentName, podUID, container string, restartCount int32) (*RuntimeLogEntry, error) {
	if workspaceID == "" || applicationID == "" || podUID == "" || container == "" {
		return nil, ErrMissingScope
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best *RuntimeLogEntry
	for i := range s.runtimeLogs {
		e := &s.runtimeLogs[i]
		if e.WorkspaceID != workspaceID || e.ApplicationID != applicationID ||
			e.PodUID != podUID || e.Container != container || e.RestartCount != restartCount {
			continue
		}
		if environmentID != "" && e.EnvironmentID != environmentID {
			continue
		}
		if deploymentName != "" && e.DeploymentName != deploymentName {
			continue
		}
		if best == nil || e.Seq > best.Seq {
			copied := *e
			best = &copied
		}
	}
	return best, nil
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

// WriteRuntimeMetric implements MetricStore.
func (s *MemoryStore) WriteRuntimeMetric(_ context.Context, samples ...RuntimeMetricSample) error {
	if len(samples) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sample := range samples {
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
		out = append(out, sample)
	}
	sortMetrics(out)
	if len(out) > limit {
		// Keep the newest limit samples; the ascending order is preserved.
		out = out[len(out)-limit:]
	}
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
