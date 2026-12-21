package deployment

import (
	"context"
	"strconv"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"gorm.io/gorm"
)

const (
	// runtimeMetricRetention bounds sample freshness: samples older than the
	// window are rejected at write time; historical retention and pruning are
	// VictoriaMetrics' own downsampling/retention policies' concern.
	runtimeMetricRetention = 24 * time.Hour
	// runtimeMetricMaxFutureSkew 允许采样时间相对数据库时钟的超前偏差，吸收 worker 与数据库的时钟漂移。
	runtimeMetricMaxFutureSkew = 30 * time.Second
	// runtimeMetricQueryLimit 单次监控查询的采样点安全上限；保留窗口本身有界，防止异常数据撑爆响应。
	runtimeMetricQueryLimit = 10000
)

// runtimeLogCursor encodes the last returned entry's ingestion timestamp as a
// bounded decimal UnixNano string; the query-scope binding lives in the store
// cursor envelope produced by store.NextCursor.
func runtimeLogCursor(entry victoria.RuntimeLogEntry) string {
	return strconv.FormatInt(entry.Timestamp.UnixNano(), 10)
}

// splitRuntimeLogCursor decodes a bounded decimal UnixNano cursor value.
func splitRuntimeLogCursor(value string) (time.Time, error) {
	nanos, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return time.Time{}, store.ErrInvalidPage
	}
	return time.Unix(0, nanos).UTC(), nil
}

// windowSince pushes the query window forward to the keyset cursor so the
// store itself skips everything the previous page already returned; the
// inclusive boundary entry is still dropped by the caller-side filter.
func windowSince(filter time.Time, after time.Time) time.Time {
	if after.IsZero() {
		return filter
	}
	if filter.IsZero() || after.After(filter) {
		return after
	}
	return filter
}

// alignRuntimeObservation 校验 worker 标签与当前期望代际、发布及冻结运行位置一致。
// 运行日志/采样沿用的授权模型与 ApplyObservation 相同：只有被放置到该应用的已认证
// worker 可以为它上报；标签必须对齐当前期望代际，旧 Pod 的数据也按当前操作标签上报。
func alignRuntimeObservation(tx *gorm.DB, worker WorkerIdentity, ws, app, operationID, releaseID string, generation int64) error {
	state, err := readState(tx, ws, app)
	if err != nil {
		return err
	}
	if state.Generation != generation || text(state.DesiredReleaseID) != releaseID {
		return ErrStaleObservation
	}
	release, err := readRelease(tx, ws, app, releaseID)
	if err != nil {
		return err
	}
	placement := release.PlacementSnapshot
	if placement.NodeID != worker.NodeID || placement.WorkerID != worker.WorkerID {
		return authorization.ErrDenied
	}
	var node nodeRecord
	if err = tx.First(&node, "id = ?", worker.NodeID).Error; err != nil {
		return err
	}
	if node.ClusterNodeUID != placement.ClusterNodeUID {
		return authorization.ErrDenied
	}
	if operationID == "" {
		return nil
	}
	var op operationRecord
	if err = tx.First(&op, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, operationID).Error; err != nil {
		return missing(err)
	}
	if op.ReleaseID != releaseID || op.Generation != generation {
		return ErrStaleObservation
	}
	return nil
}

// ApplyRuntimeLog persists one container runtime log chunk into the
// VictoriaLogs runtime_log stream via the injected victoria.LogStore.
// Authorization (worker identity, expected generation, frozen placement) and
// the runtime state row stay in one database transaction; the log write
// itself goes to the observability store. Seq must be contiguous within the
// (pod, container, restart) stream: same key and content is an idempotent
// ack, while same-seq content conflicts and gaps/replays return
// SequenceConflictError (wrapping ErrSequence) carrying the next expected seq
// so stateless workers can resync.
func (s *Service) ApplyRuntimeLog(ctx context.Context, worker WorkerIdentity, input RuntimeLogInput) (Ack, error) {
	if input.WorkspaceID == "" || input.ApplicationID == "" || input.Generation < 1 || input.Seq < 1 || input.RestartCount < 0 || input.PodUID == "" || len(input.PodUID) > 64 || input.Container == "" || len(input.Container) > 128 || len(input.OperationID) > 128 || len(input.ReleaseID) > 128 || len(input.PodReleaseID) > 128 || len(input.Content) > workerprotocol.RuntimeLogMaxChunkBytes {
		return Ack{}, authorization.ErrInvalid
	}
	var ack Ack
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		if err := lockApplication(tx, input.WorkspaceID, input.ApplicationID); err != nil {
			return err
		}
		if err := alignRuntimeObservation(tx, worker, input.WorkspaceID, input.ApplicationID, input.OperationID, input.ReleaseID, input.Generation); err != nil {
			return err
		}
		// Chunk attribution: a rolling worker journal reports PodReleaseID to
		// override the default attribution; when it differs from the operation
		// release the referenced release must really exist, so a forged label
		// cannot hang logs on an arbitrary release.
		if input.PodReleaseID != "" && input.PodReleaseID != input.ReleaseID {
			if _, err := readRelease(tx, input.WorkspaceID, input.ApplicationID, input.PodReleaseID); err != nil {
				return err
			}
		}
		return s.appendRuntimeLog(ctx, input, &ack)
	})
	return ack, err
}

// appendRuntimeLog enforces stream contiguity against the victoria store and
// appends the chunk. The stream identity is (pod, container, restart count);
// the highest stored seq decides whether the chunk is a duplicate, a conflict
// or the expected next one. The ingestion timestamp is the control-plane
// clock: workers never self-report times.
func (s *Service) appendRuntimeLog(ctx context.Context, input RuntimeLogInput, ack *Ack) error {
	entries, err := s.logs.QueryRuntimeLogs(ctx, victoria.RuntimeLogQuery{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, PodUID: input.PodUID, Container: input.Container, Limit: victoria.MaxQueryLimit})
	if err != nil {
		return err
	}
	var atSeq *victoria.RuntimeLogEntry
	var latest *victoria.RuntimeLogEntry
	for i := range entries {
		e := &entries[i]
		if e.RestartCount != input.RestartCount {
			continue
		}
		if e.Seq == input.Seq {
			atSeq = e
		}
		if latest == nil || e.Seq > latest.Seq {
			latest = e
		}
	}
	latestSeqValue := int64(0)
	if latest != nil {
		latestSeqValue = latest.Seq
	}
	if atSeq != nil {
		// Same-seq replay: identical content is an idempotent ack, drifted
		// content reports the next seq so the worker can resync its journal.
		if atSeq.Content != string(input.Content) || atSeq.Truncated != input.Truncated || (input.PodReleaseID != "" && atSeq.ReleaseID != input.PodReleaseID) {
			return &SequenceConflictError{ExpectedNextSeq: latestSeqValue + 1}
		}
		*ack = Ack{Seq: input.Seq, Duplicate: true}
		return nil
	}
	if input.Seq != latestSeqValue+1 {
		// Gap or replay of an already-trimmed seq: tell the worker exactly
		// which seq the stream currently expects.
		return &SequenceConflictError{ExpectedNextSeq: latestSeqValue + 1}
	}
	// Stream-level release pinning: a stream never mixes release attribution;
	// a chunk that would move an existing stream to another release conflicts.
	releaseID := input.ReleaseID
	if input.PodReleaseID != "" {
		if latest != nil && latest.ReleaseID != input.PodReleaseID {
			return ErrSequence
		}
		releaseID = input.PodReleaseID
	}
	entry := victoria.RuntimeLogEntry{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, ReleaseID: releaseID, PodUID: input.PodUID, Container: input.Container, RestartCount: input.RestartCount, Seq: input.Seq, Content: string(input.Content), Truncated: input.Truncated, Timestamp: time.Now().UTC()}
	*ack = Ack{Seq: input.Seq}
	return s.logs.WriteRuntimeLog(ctx, entry)
}

// ApplyRuntimeMetric stores one CPU/memory sample in the VictoriaMetrics
// store via the injected victoria.MetricStore. The idempotency key is
// (pod_uid, collected_at millisecond instant): same key with identical sample
// facts is an idempotent ack (ack.Seq carries the collection millisecond time
// for worker journal reconciliation), same key with different facts
// conflicts. Freshness is validated against the database clock; retention
// beyond the freshness window is the metric store's own concern.
func (s *Service) ApplyRuntimeMetric(ctx context.Context, worker WorkerIdentity, input RuntimeMetricInput) (Ack, error) {
	if input.WorkspaceID == "" || input.ApplicationID == "" || input.Generation < 1 || input.ReleaseID == "" || len(input.ReleaseID) > 128 || input.PodUID == "" || len(input.PodUID) > 128 || input.CPUNanoCores < 0 || input.CPUWindowMillis <= 0 || input.MemoryWorkingSetBytes < 0 || input.CollectedAt.IsZero() {
		return Ack{}, authorization.ErrInvalid
	}
	var ack Ack
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		if err := lockApplication(tx, input.WorkspaceID, input.ApplicationID); err != nil {
			return err
		}
		// 采样新鲜度只与数据库时钟比较；过期采样直接拒绝，不落库后再清理。
		var window struct {
			Future  bool
			Expired bool
		}
		// 【数据库专有】?::timestamptz 强转与 make_interval 为 PostgreSQL 专有；MySQL 用 CAST(? AS DATETIME(6)) 与 DATE_SUB/DATE_ADD。
		if err := tx.Raw(`SELECT ?::timestamptz > NOW() + make_interval(secs => ?) AS future, ?::timestamptz < NOW() - make_interval(secs => ?) AS expired`, input.CollectedAt, int64(runtimeMetricMaxFutureSkew/time.Second), input.CollectedAt, int64(runtimeMetricRetention/time.Second)).Scan(&window).Error; err != nil {
			return err
		}
		if window.Future {
			return invalid("采样时间超前于数据库时钟")
		}
		if window.Expired {
			return ErrStaleObservation
		}
		if err := alignRuntimeObservation(tx, worker, input.WorkspaceID, input.ApplicationID, "", input.ReleaseID, input.Generation); err != nil {
			return err
		}
		// Query a ±1ms window (the metric store persists millisecond
		// precision) and match on the exact millisecond key.
		previous, err := s.metrics.QueryRuntimeMetrics(ctx, victoria.RuntimeMetricQuery{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, PodUID: input.PodUID, Since: input.CollectedAt.Add(-time.Millisecond), Until: input.CollectedAt.Add(time.Millisecond), Limit: victoria.MaxQueryLimit})
		if err != nil {
			return err
		}
		for _, old := range previous {
			if old.PodUID != input.PodUID || old.CollectedAt.UnixMilli() != input.CollectedAt.UnixMilli() {
				continue
			}
			if old.ReleaseID != input.ReleaseID || old.Generation != input.Generation || old.CPUNanoCores != input.CPUNanoCores || old.CPUWindowMillis != input.CPUWindowMillis || old.MemoryWorkingSetBytes != input.MemoryWorkingSetBytes {
				return ErrSequence
			}
			// ack.Seq 携带采集毫秒时间，与 worker journal 的采样序号对账。
			ack = Ack{Seq: input.CollectedAt.UnixMilli(), Duplicate: true}
			return nil
		}
		sample := victoria.RuntimeMetricSample{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, ReleaseID: input.ReleaseID, Generation: input.Generation, PodUID: input.PodUID, CPUNanoCores: input.CPUNanoCores, CPUWindowMillis: input.CPUWindowMillis, MemoryWorkingSetBytes: input.MemoryWorkingSetBytes, CollectedAt: input.CollectedAt}
		if err := s.metrics.WriteRuntimeMetric(ctx, sample); err != nil {
			return err
		}
		ack = Ack{Seq: input.CollectedAt.UnixMilli()}
		return nil
	})
	return ack, err
}

// ListRuntimeLogs returns runtime log chunks in ascending ingestion order,
// filterable by release, pod, container, time window and case-sensitive
// content substring. Authorization goes through access.Do + logs:read; the
// cursor is bound to the query scope, and cursors across applications or with
// tampered parameters are rejected. Pagination is a timestamp keyset: the
// cursor carries the last returned entry's UnixNano ingestion time and the
// continuation drops entries at or before it so page boundaries never repeat.
func (s *Service) ListRuntimeLogs(ctx context.Context, p authorization.Principal, ws, app string, filter RuntimeLogQuery) (RuntimeLogPage, error) {
	result := RuntimeLogPage{Items: []RuntimeLog{}}
	if len(filter.PodUID) > 64 || len(filter.Container) > 128 || (filter.ReleaseID != "" && !store.ValidID(filter.ReleaseID)) || !filter.Since.IsZero() && !filter.Until.IsZero() && filter.Until.Before(filter.Since) {
		return result, authorization.ErrInvalid
	}
	scope := "runtime-logs:" + ws + ":" + app + ":" + p.UserID + ":" + p.TokenID + ":" + filter.PodUID + ":" + filter.Container
	if filter.ReleaseID != "" {
		scope += "|release:" + filter.ReleaseID
	}
	if !filter.Since.IsZero() || !filter.Until.IsZero() {
		scope += ":" + filter.Since.UTC().Format(time.RFC3339Nano) + ":" + filter.Until.UTC().Format(time.RFC3339Nano)
	}
	limit, after, err := store.ParsePage(filter.Limit, filter.Cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	var afterTime time.Time
	if after != "" {
		if afterTime, err = splitRuntimeLogCursor(after); err != nil {
			return result, authorization.ErrInvalid
		}
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.LogsRead); err != nil {
			return err
		}
		// The inclusive Since boundary at the cursor re-delivers one already-
		// returned entry; fetch one extra slot so the page still holds
		// limit+1 candidates after the caller-side boundary filter.
		fetchLimit := limit + 1
		if !afterTime.IsZero() {
			fetchLimit = limit + 2
		}
		entries, err := s.logs.QueryRuntimeLogs(ctx, victoria.RuntimeLogQuery{WorkspaceID: ws, ApplicationID: app, ReleaseID: filter.ReleaseID, PodUID: filter.PodUID, Container: filter.Container, Search: filter.Search, Since: windowSince(filter.Since, afterTime), Until: filter.Until, Limit: fetchLimit})
		if err != nil {
			return err
		}
		if !afterTime.IsZero() {
			kept := entries[:0]
			for _, e := range entries {
				if e.Timestamp.After(afterTime) {
					kept = append(kept, e)
				}
			}
			entries = kept
		}
		if len(entries) > limit {
			result.NextCursor = store.NextCursor(scope, runtimeLogCursor(entries[limit-1]))
			entries = entries[:limit]
		}
		result.ResumeCursor = filter.Cursor
		if len(entries) != 0 {
			result.ResumeCursor = store.NextCursor(scope, runtimeLogCursor(entries[len(entries)-1]))
		}
		for _, e := range entries {
			result.Items = append(result.Items, RuntimeLog{WorkspaceID: e.WorkspaceID, ApplicationID: e.ApplicationID, ReleaseID: e.ReleaseID, PodUID: e.PodUID, Container: e.Container, RestartCount: e.RestartCount, Seq: e.Seq, Content: []byte(e.Content), Truncated: e.Truncated, Timestamp: e.Timestamp})
		}
		return nil
	})
	return result, err
}

// ListRuntimeMetrics returns samples in ascending collection order within
// the given window; zero since/until means unbounded. When the window exceeds
// the query cap only the most recent slice is kept, matching the monitoring
// chart semantics of favouring the latest samples.
func (s *Service) ListRuntimeMetrics(ctx context.Context, p authorization.Principal, ws, app string, since, until time.Time) ([]RuntimeMetricSample, error) {
	if !since.IsZero() && !until.IsZero() && until.Before(since) {
		return nil, authorization.ErrInvalid
	}
	var rows []victoria.RuntimeMetricSample
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.RuntimeRead); err != nil {
			return err
		}
		fetched, err := s.metrics.QueryRuntimeMetrics(ctx, victoria.RuntimeMetricQuery{WorkspaceID: ws, ApplicationID: app, Since: since, Until: until, Limit: victoria.MaxQueryLimit})
		if err != nil {
			return err
		}
		if len(fetched) > runtimeMetricQueryLimit {
			fetched = fetched[len(fetched)-runtimeMetricQueryLimit:]
		}
		rows = fetched
		return nil
	})
	if err != nil {
		return nil, err
	}
	result := make([]RuntimeMetricSample, 0, len(rows))
	for _, row := range rows {
		result = append(result, RuntimeMetricSample{WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID, ReleaseID: row.ReleaseID, Generation: row.Generation, PodUID: row.PodUID, CPUNanoCores: row.CPUNanoCores, CPUWindowMillis: row.CPUWindowMillis, MemoryWorkingSetBytes: row.MemoryWorkingSetBytes, CollectedAt: row.CollectedAt})
	}
	return result, nil
}
