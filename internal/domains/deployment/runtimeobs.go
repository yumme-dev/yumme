package deployment

import (
	"context"
	"strconv"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/naming"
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
// Returns the resolved environment_id and deployment_name of the target
// release/state so Victoria writes carry the exact slot tags.
func alignRuntimeObservation(tx *gorm.DB, worker WorkerIdentity, ws, app, envID, deploymentName, operationID, releaseID string, generation int64) (string, string, error) {
	targetEnvID := ""
	if envID != "" {
		env, err := resolveEnvironment(tx, envID)
		if err != nil {
			return "", "", err
		}
		targetEnvID = env.ID
	}
	// 部署槽位事实优先取目标 release 冻结的槽位（无论环境如何解析得到）；
	// release 不可读时回退 worker 标签（归一化，空标签为内置 default 槽位）。
	targetDeploy := ""
	if releaseID != "" {
		var rel releaseRecord
		if err := tx.Select("environment_id, deployment_name").First(&rel, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, releaseID).Error; err == nil {
			if targetEnvID == "" {
				targetEnvID = normalizeEnvID(rel.EnvironmentID)
			}
			targetDeploy = naming.NormalizeDeploymentSlug(rel.DeploymentName)
		}
	}
	if targetEnvID == "" {
		env, err := resolveEnvironment(tx, "")
		if err != nil {
			return "", "", err
		}
		targetEnvID = env.ID
	}
	if targetDeploy == "" {
		targetDeploy = naming.NormalizeDeploymentSlug(deploymentName)
	}
	// 非空 worker 标签必须与目标槽位一致：伪造标签不能把日志/采样挂到别的部署。
	if deploymentName != "" && naming.NormalizeDeploymentSlug(deploymentName) != targetDeploy {
		return "", "", authorization.ErrDenied
	}
	state, err := readState(tx, ws, app, targetEnvID, targetDeploy)
	if err != nil {
		return "", "", err
	}
	if state.Generation != generation || text(state.DesiredReleaseID) != releaseID {
		return "", "", ErrStaleObservation
	}
	release, err := readRelease(tx, ws, app, releaseID)
	if err != nil {
		return "", "", err
	}
	if normalizeEnvID(release.EnvironmentID) != targetEnvID || naming.NormalizeDeploymentSlug(release.DeploymentName) != targetDeploy {
		return "", "", authorization.ErrDenied
	}
	placement := release.PlacementSnapshot
	if placement.ClusterID != worker.ClusterID || placement.WorkerID != worker.WorkerID {
		return "", "", authorization.ErrDenied
	}
	var cluster clusterRecord
	if err = tx.First(&cluster, "id = ?", worker.ClusterID).Error; err != nil {
		return "", "", err
	}
	if cluster.ClusterUID != placement.ClusterUID {
		return "", "", authorization.ErrDenied
	}
	if operationID == "" {
		return targetEnvID, targetDeploy, nil
	}
	var op operationRecord
	if err = tx.First(&op, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, operationID).Error; err != nil {
		return "", "", missing(err)
	}
	if op.ReleaseID != releaseID || op.Generation != generation || normalizeEnvID(op.EnvironmentID) != targetEnvID || naming.NormalizeDeploymentSlug(op.DeploymentName) != targetDeploy {
		return "", "", ErrStaleObservation
	}
	return targetEnvID, targetDeploy, nil
}

// readApplication verifies the application exists and is active WITHOUT a
// FOR UPDATE row lock: the observability ingestion paths never mutate the
// application row, so they must not serialize against deployments on it.
func readApplication(tx *gorm.DB, ws, app string) error {
	var value model.Application
	return missing(tx.First(&value, "workspace_id = ? AND id = ? AND status = ?", ws, app, model.ResourceActive).Error)
}

// ApplyRuntimeLog persists one container runtime log chunk into the
// VictoriaLogs runtime_log stream via the injected victoria.LogStore.
// Authorization (worker identity, active application, expected generation,
// frozen placement) runs in a short read-only transaction without any
// FOR UPDATE row lock; the contiguity decision and the log write itself run
// completely outside the database transaction against the bounded per-service
// stream cache, so observability HTTP latency never holds application locks.
// Seq must be contiguous within the (pod, container, restart) stream: the
// same seq with the same content is an idempotent ack, while drifted content,
// gaps and replays return SequenceConflictError (wrapping ErrSequence)
// carrying the next expected seq so stateless workers can resync.
func (s *Service) ApplyRuntimeLog(ctx context.Context, worker WorkerIdentity, input RuntimeLogInput) (Ack, error) {
	if input.WorkspaceID == "" || input.ApplicationID == "" || input.Generation < 1 || input.Seq < 1 || input.RestartCount < 0 || input.PodUID == "" || len(input.PodUID) > 64 || input.Container == "" || len(input.Container) > 128 || len(input.OperationID) > 128 || len(input.ReleaseID) > 128 || len(input.PodReleaseID) > 128 || len(input.Content) > workerprotocol.RuntimeLogMaxChunkBytes {
		return Ack{}, authorization.ErrInvalid
	}
	// Phase 1: short read-only authorization transaction — the application row
	// is verified to exist and be active without FOR UPDATE, so ingestion never
	// serializes against deployments on the same row.
	var resolvedEnvID, resolvedDeploy string
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		if err := readApplication(tx, input.WorkspaceID, input.ApplicationID); err != nil {
			return err
		}
		envID, deploy, err := alignRuntimeObservation(tx, worker, input.WorkspaceID, input.ApplicationID, input.EnvironmentID, input.DeploymentName, input.OperationID, input.ReleaseID, input.Generation)
		if err != nil {
			return err
		}
		resolvedEnvID = envID
		resolvedDeploy = deploy
		// Chunk attribution: a rolling worker journal reports PodReleaseID to
		// override the default attribution; when it differs from the operation
		// release the referenced release must really exist, so a forged label
		// cannot hang logs on an arbitrary release.
		if input.PodReleaseID != "" && input.PodReleaseID != input.ReleaseID {
			if _, err := readReleaseInSlot(tx, input.WorkspaceID, input.ApplicationID, envID, deploy, input.PodReleaseID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return Ack{}, err
	}
	input.EnvironmentID = resolvedEnvID
	input.DeploymentName = resolvedDeploy
	// Phase 2: contiguity decision and the observability write, completely
	// outside any PG transaction.
	return s.appendRuntimeLog(ctx, input)
}

// driftedChunk reports whether a replayed chunk conflicts with the stored
// chunk at the same seq: different body, different truncation flag, or a
// different release attribution when the worker labels one.
func driftedChunk(stored logChunkFacts, input RuntimeLogInput, contentHash string) bool {
	if stored.hash != contentHash || stored.truncated != input.Truncated {
		return true
	}
	return input.PodReleaseID != "" && stored.releaseID != input.PodReleaseID
}

// appendRuntimeLog enforces stream contiguity against the bounded per-service
// stream cache and appends the chunk. The stream identity is (pod, container,
// restart count); the cached tail seq decides whether the chunk is a
// duplicate, a conflict or the expected next one. A cold cache seeds the tail
// from LatestRuntimeLog — a single-tail query, never a full-stream scan.
// Everything here runs outside any PG transaction, under the stream's stripe
// lock so concurrent chunks of one stream cannot race on the tail while
// unrelated streams keep ingesting in parallel. The ingestion timestamp is
// the control-plane clock: workers never self-report times.
func (s *Service) appendRuntimeLog(ctx context.Context, input RuntimeLogInput) (Ack, error) {
	key := logStreamKey{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, EnvironmentID: input.EnvironmentID, DeploymentName: input.DeploymentName, PodUID: input.PodUID, Container: input.Container, RestartCount: input.RestartCount}
	contentHash := contentFingerprint(input.Content)
	stripe := &s.logStripes[observabilityStripeIndex(key.WorkspaceID+"\x00"+key.ApplicationID+"\x00"+key.EnvironmentID+"\x00"+key.DeploymentName+"\x00"+key.PodUID+"\x00"+key.Container, uint32(key.RestartCount))]
	stripe.mu.Lock()
	defer stripe.mu.Unlock()
	state, err := s.logStreamStateFor(ctx, stripe, key)
	if err != nil {
		return Ack{}, err
	}
	if input.Seq == state.lastSeq {
		// Same-seq replay: identical content is an idempotent ack, drifted
		// content reports the next seq so the worker can resync its journal.
		if driftedChunk(logChunkFacts{seq: state.lastSeq, hash: state.lastHash, releaseID: state.releaseID, truncated: state.lastTruncated}, input, contentHash) {
			return Ack{}, &SequenceConflictError{ExpectedNextSeq: state.lastSeq + 1}
		}
		return Ack{Seq: input.Seq, Duplicate: true}, nil
	}
	if input.Seq < state.lastSeq {
		// Replay of an older seq: decide from the bounded recent-chunk ring;
		// only a replay outside the cached ring falls back to a victoria tail
		// scan on this rare path — the sequential happy path never queries.
		for _, stored := range state.replay {
			if stored.seq != input.Seq {
				continue
			}
			if driftedChunk(stored, input, contentHash) {
				return Ack{}, &SequenceConflictError{ExpectedNextSeq: state.lastSeq + 1}
			}
			return Ack{Seq: input.Seq, Duplicate: true}, nil
		}
		stored, err := s.historicalRuntimeChunk(ctx, input)
		if err != nil {
			return Ack{}, err
		}
		if stored == nil || driftedChunk(logChunkFacts{seq: stored.Seq, hash: contentFingerprint([]byte(stored.Content)), releaseID: stored.ReleaseID, truncated: stored.Truncated}, input, contentHash) {
			return Ack{}, &SequenceConflictError{ExpectedNextSeq: state.lastSeq + 1}
		}
		return Ack{Seq: input.Seq, Duplicate: true}, nil
	}
	if input.Seq != state.lastSeq+1 {
		// Gap or replay of an already-trimmed seq: tell the worker exactly
		// which seq the stream currently expects.
		return Ack{}, &SequenceConflictError{ExpectedNextSeq: state.lastSeq + 1}
	}
	// Stream-level release pinning: a stream never mixes release attribution;
	// a chunk that would move an existing stream to another release conflicts.
	releaseID := input.ReleaseID
	if input.PodReleaseID != "" {
		if state.releaseID != "" && state.releaseID != input.PodReleaseID {
			return Ack{}, ErrSequence
		}
		releaseID = input.PodReleaseID
	}
	entry := victoria.RuntimeLogEntry{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, EnvironmentID: input.EnvironmentID, DeploymentName: input.DeploymentName, ReleaseID: releaseID, PodUID: input.PodUID, Container: input.Container, RestartCount: input.RestartCount, Seq: input.Seq, Content: string(input.Content), Truncated: input.Truncated, Timestamp: time.Now().UTC()}
	if err := s.logs.WriteRuntimeLog(ctx, entry); err != nil {
		return Ack{}, err
	}
	// Cached tail advances only after a successful write.
	state.lastSeq = input.Seq
	state.lastHash = contentHash
	state.lastTruncated = input.Truncated
	state.releaseID = releaseID
	state.replay = append(state.replay, logChunkFacts{seq: input.Seq, hash: contentHash, releaseID: releaseID, truncated: input.Truncated})
	if len(state.replay) > runtimeLogReplayWindow {
		state.replay = state.replay[len(state.replay)-runtimeLogReplayWindow:]
	}
	return Ack{Seq: input.Seq}, nil
}

// historicalRuntimeChunk resolves one older seq from the victoria store on
// the rare out-of-order replay path (a journal replay after a cache
// eviction); the sequential happy path never reaches here.
func (s *Service) historicalRuntimeChunk(ctx context.Context, input RuntimeLogInput) (*victoria.RuntimeLogEntry, error) {
	entries, err := s.logs.QueryRuntimeLogs(ctx, victoria.RuntimeLogQuery{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, EnvironmentID: input.EnvironmentID, DeploymentName: input.DeploymentName, PodUID: input.PodUID, Container: input.Container, Limit: victoria.MaxQueryLimit})
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].RestartCount == input.RestartCount && entries[i].Seq == input.Seq {
			return &entries[i], nil
		}
	}
	return nil, nil
}

// ApplyRuntimeMetric stores one CPU/memory sample in the VictoriaMetrics
// store via the injected victoria.MetricStore. The idempotency key is
// (pod_uid, collected_at millisecond instant): same key with identical sample
// facts is an idempotent ack (ack.Seq carries the collection millisecond time
// for worker journal reconciliation), same key with different facts
// conflicts. Freshness is validated against the database clock inside a short
// read-only transaction (no FOR UPDATE row locks); the dedup decision against
// the bounded per-service sample cache and the write itself run outside any
// database transaction, so observability HTTP latency never holds application
// locks. Retention beyond the freshness window is the metric store's own
// concern.
func (s *Service) ApplyRuntimeMetric(ctx context.Context, worker WorkerIdentity, input RuntimeMetricInput) (Ack, error) {
	if input.WorkspaceID == "" || input.ApplicationID == "" || input.Generation < 1 || input.ReleaseID == "" || len(input.ReleaseID) > 128 || input.PodUID == "" || len(input.PodUID) > 128 || input.CPUNanoCores < 0 || input.CPUWindowMillis <= 0 || input.MemoryWorkingSetBytes < 0 || input.CollectedAt.IsZero() {
		return Ack{}, authorization.ErrInvalid
	}
	// Phase 1: short read-only authorization transaction — no FOR UPDATE; the
	// sample's clock freshness only compares against the database clock.
	var resolvedEnvID, resolvedDeploy string
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		if err := readApplication(tx, input.WorkspaceID, input.ApplicationID); err != nil {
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
		envID, deploy, err := alignRuntimeObservation(tx, worker, input.WorkspaceID, input.ApplicationID, input.EnvironmentID, input.DeploymentName, "", input.ReleaseID, input.Generation)
		if err != nil {
			return err
		}
		resolvedEnvID = envID
		resolvedDeploy = deploy
		return nil
	}); err != nil {
		return Ack{}, err
	}
	input.EnvironmentID = resolvedEnvID
	input.DeploymentName = resolvedDeploy
	// Phase 2: dedup decision and the observability write, completely outside
	// any PG transaction.
	return s.appendRuntimeMetric(ctx, input)
}

// appendRuntimeMetric decides sample idempotency against the bounded
// per-service sample cache and writes the sample outside any PG transaction,
// under the key's stripe lock so concurrent samples of one key cannot race
// the dedup decision. A cold key falls back to the ±1ms window query (the
// metric store persists millisecond precision) exactly once, then caches the
// decided facts.
func (s *Service) appendRuntimeMetric(ctx context.Context, input RuntimeMetricInput) (Ack, error) {
	key := runtimeMetricKey{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, EnvironmentID: input.EnvironmentID, DeploymentName: input.DeploymentName, PodUID: input.PodUID, CollectedAtMillis: input.CollectedAt.UnixMilli()}
	facts := runtimeMetricFacts{ReleaseID: input.ReleaseID, Generation: input.Generation, CPUNanoCores: input.CPUNanoCores, CPUWindowMillis: input.CPUWindowMillis, MemoryWorkingSetBytes: input.MemoryWorkingSetBytes}
	stripe := &s.metricStripes[observabilityStripeIndex(key.WorkspaceID+"\x00"+key.ApplicationID+"\x00"+key.EnvironmentID+"\x00"+key.DeploymentName+"\x00"+key.PodUID, uint32(key.CollectedAtMillis))]
	stripe.mu.Lock()
	defer stripe.mu.Unlock()
	if cached, ok := metricSampleLoad(stripe, key); ok {
		if cached != facts {
			return Ack{}, ErrSequence
		}
		// ack.Seq 携带采集毫秒时间，与 worker journal 的采样序号对账。
		return Ack{Seq: key.CollectedAtMillis, Duplicate: true}, nil
	}
	previous, err := s.metrics.QueryRuntimeMetrics(ctx, victoria.RuntimeMetricQuery{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, EnvironmentID: input.EnvironmentID, DeploymentName: input.DeploymentName, PodUID: input.PodUID, Since: input.CollectedAt.Add(-time.Millisecond), Until: input.CollectedAt.Add(time.Millisecond), Limit: victoria.MaxQueryLimit})
	if err != nil {
		return Ack{}, err
	}
	for _, old := range previous {
		if old.PodUID != input.PodUID || old.CollectedAt.UnixMilli() != key.CollectedAtMillis {
			continue
		}
		stored := runtimeMetricFacts{ReleaseID: old.ReleaseID, Generation: old.Generation, CPUNanoCores: old.CPUNanoCores, CPUWindowMillis: old.CPUWindowMillis, MemoryWorkingSetBytes: old.MemoryWorkingSetBytes}
		// Cache the decided facts either way so replays never re-query.
		metricSampleStore(stripe, key, stored)
		if stored != facts {
			return Ack{}, ErrSequence
		}
		return Ack{Seq: key.CollectedAtMillis, Duplicate: true}, nil
	}
	sample := victoria.RuntimeMetricSample{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, EnvironmentID: input.EnvironmentID, DeploymentName: input.DeploymentName, ReleaseID: input.ReleaseID, Generation: input.Generation, PodUID: input.PodUID, CPUNanoCores: input.CPUNanoCores, CPUWindowMillis: input.CPUWindowMillis, MemoryWorkingSetBytes: input.MemoryWorkingSetBytes, CollectedAt: input.CollectedAt}
	if err := s.metrics.WriteRuntimeMetric(ctx, sample); err != nil {
		return Ack{}, err
	}
	metricSampleStore(stripe, key, facts)
	return Ack{Seq: key.CollectedAtMillis}, nil
}

// ListRuntimeLogs returns runtime log chunks in ascending ingestion order,
// filterable by environment, deployment slot, release, pod, container, time
// window and case-sensitive content substring. Empty EnvironmentID and
// DeploymentName preserve legacy unscoped matching for backward compatibility.
func (s *Service) ListRuntimeLogs(ctx context.Context, p authorization.Principal, ws, app string, filter RuntimeLogQuery) (RuntimeLogPage, error) {
	return s.listRuntimeLogs(ctx, p, ws, app, filter.EnvironmentID, filter.DeploymentName, filter)
}

// ListRuntimeLogsForEnv returns runtime log chunks scoped to envIDOrSlug's
// built-in default deployment slot (empty = default environment).
func (s *Service) ListRuntimeLogsForEnv(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug string, filter RuntimeLogQuery) (RuntimeLogPage, error) {
	if envIDOrSlug == "" && filter.EnvironmentID != "" {
		envIDOrSlug = filter.EnvironmentID
	}
	return s.ListRuntimeLogsForSlot(ctx, p, ws, app, envIDOrSlug, naming.DefaultDeploymentSlug, filter)
}

// ListRuntimeLogsForSlot returns runtime log chunks scoped to one deployment
// slot of envIDOrSlug (empty env = default environment, empty slug = built-in
// default slot).
func (s *Service) ListRuntimeLogsForSlot(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string, filter RuntimeLogQuery) (RuntimeLogPage, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return RuntimeLogPage{Items: []RuntimeLog{}}, err
	}
	if envIDOrSlug == "" && filter.EnvironmentID != "" {
		envIDOrSlug = filter.EnvironmentID
	}
	return s.listRuntimeLogs(ctx, p, ws, app, envIDOrSlug, deploy, filter)
}

func (s *Service) listRuntimeLogs(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deployName string, filter RuntimeLogQuery) (RuntimeLogPage, error) {
	result := RuntimeLogPage{Items: []RuntimeLog{}}
	if len(filter.PodUID) > 64 || len(filter.Container) > 128 || (filter.ReleaseID != "" && !store.ValidID(filter.ReleaseID)) || !filter.Since.IsZero() && !filter.Until.IsZero() && filter.Until.Before(filter.Since) {
		return result, authorization.ErrInvalid
	}
	// Phase 1: authorization (and environment resolution when env-scoped) —
	// Access.mu and the PG transaction are released before any VictoriaLogs call.
	var victoriaEnvID string
	if err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.LogsRead); err != nil {
			return err
		}
		if envIDOrSlug != "" {
			env, err := resolveEnvironment(tx, envIDOrSlug)
			if err != nil {
				return err
			}
			victoriaEnvID = env.ID
		}
		return nil
	}); err != nil {
		return result, err
	}
	victoriaDeploy := ""
	if deployName != "" {
		victoriaDeploy = naming.NormalizeDeploymentSlug(deployName)
	}
	scope := "runtime-logs:" + ws + ":" + app + ":" + p.UserID + ":" + p.TokenID + ":" + filter.PodUID + ":" + filter.Container
	if victoriaEnvID != "" {
		scope += "|env:" + victoriaEnvID
	}
	if victoriaDeploy != "" {
		scope += "|deploy:" + victoriaDeploy
	}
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
	// Phase 2: outside Access.mu and any PG transaction.
	// The inclusive Since boundary at the cursor re-delivers one already-
	// returned entry; fetch one extra slot so the page still holds limit+1
	// candidates after the caller-side boundary filter.
	fetchLimit := limit + 1
	if !afterTime.IsZero() {
		fetchLimit = limit + 2
	}
	entries, err := s.logs.QueryRuntimeLogs(ctx, victoria.RuntimeLogQuery{WorkspaceID: ws, ApplicationID: app, EnvironmentID: victoriaEnvID, DeploymentName: victoriaDeploy, ReleaseID: filter.ReleaseID, PodUID: filter.PodUID, Container: filter.Container, Search: filter.Search, Since: windowSince(filter.Since, afterTime), Until: filter.Until, Limit: fetchLimit})
	if err != nil {
		return result, err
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
		result.Items = append(result.Items, RuntimeLog{WorkspaceID: e.WorkspaceID, ApplicationID: e.ApplicationID, EnvironmentID: e.EnvironmentID, DeploymentName: e.DeploymentName, ReleaseID: e.ReleaseID, PodUID: e.PodUID, Container: e.Container, RestartCount: e.RestartCount, Seq: e.Seq, Content: []byte(e.Content), Truncated: e.Truncated, Timestamp: e.Timestamp})
	}
	return result, nil
}

// ListRuntimeMetrics returns samples in ascending collection order within
// the given window; zero since/until means unbounded. Preserves legacy
// unscoped matching for backward compatibility.
func (s *Service) ListRuntimeMetrics(ctx context.Context, p authorization.Principal, ws, app string, since, until time.Time) ([]RuntimeMetricSample, error) {
	return s.listRuntimeMetrics(ctx, p, ws, app, "", "", since, until)
}

// ListRuntimeMetricsForEnv returns runtime metric samples scoped to
// envIDOrSlug's built-in default deployment slot (empty = default environment).
func (s *Service) ListRuntimeMetricsForEnv(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug string, since, until time.Time) ([]RuntimeMetricSample, error) {
	return s.ListRuntimeMetricsForSlot(ctx, p, ws, app, envIDOrSlug, naming.DefaultDeploymentSlug, since, until)
}

// ListRuntimeMetricsForSlot returns runtime metric samples scoped to one
// deployment slot of envIDOrSlug (empty env = default environment, empty slug
// = built-in default slot).
func (s *Service) ListRuntimeMetricsForSlot(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string, since, until time.Time) ([]RuntimeMetricSample, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return nil, err
	}
	return s.listRuntimeMetrics(ctx, p, ws, app, envIDOrSlug, deploy, since, until)
}

func (s *Service) listRuntimeMetrics(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deployName string, since, until time.Time) ([]RuntimeMetricSample, error) {
	if !since.IsZero() && !until.IsZero() && until.Before(since) {
		return nil, authorization.ErrInvalid
	}
	// Phase 1: authorization only — Access.mu and the PG transaction are
	// released before the observability HTTP call.
	var victoriaEnvID string
	if err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.RuntimeRead); err != nil {
			return err
		}
		if envIDOrSlug != "" {
			env, err := resolveEnvironment(tx, envIDOrSlug)
			if err != nil {
				return err
			}
			victoriaEnvID = env.ID
		}
		return nil
	}); err != nil {
		return nil, err
	}
	victoriaDeploy := ""
	if deployName != "" {
		victoriaDeploy = naming.NormalizeDeploymentSlug(deployName)
	}
	// Phase 2: outside Access.mu and any PG transaction.
	fetched, err := s.metrics.QueryRuntimeMetrics(ctx, victoria.RuntimeMetricQuery{WorkspaceID: ws, ApplicationID: app, EnvironmentID: victoriaEnvID, DeploymentName: victoriaDeploy, Since: since, Until: until, Limit: victoria.MaxQueryLimit})
	if err != nil {
		return nil, err
	}
	if len(fetched) > runtimeMetricQueryLimit {
		fetched = fetched[len(fetched)-runtimeMetricQueryLimit:]
	}
	result := make([]RuntimeMetricSample, 0, len(fetched))
	for _, row := range fetched {
		result = append(result, RuntimeMetricSample{WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID, EnvironmentID: row.EnvironmentID, DeploymentName: row.DeploymentName, ReleaseID: row.ReleaseID, Generation: row.Generation, PodUID: row.PodUID, CPUNanoCores: row.CPUNanoCores, CPUWindowMillis: row.CPUWindowMillis, MemoryWorkingSetBytes: row.MemoryWorkingSetBytes, CollectedAt: row.CollectedAt})
	}
	return result, nil
}

// ListRuntimeEventsForEnv returns runtime observation events from VictoriaLogs
// scoped to envIDOrSlug's built-in default deployment slot (empty = default
// environment) and optionally narrowed to one operationID.
func (s *Service) ListRuntimeEventsForEnv(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, operationID string, limit int) ([]victoria.EventEntry, error) {
	return s.ListRuntimeEventsForSlot(ctx, p, ws, app, envIDOrSlug, naming.DefaultDeploymentSlug, operationID, limit)
}

// ListRuntimeEventsForSlot returns runtime observation events from VictoriaLogs
// scoped to one deployment slot of envIDOrSlug (empty env = default
// environment, empty slug = built-in default slot) and optionally narrowed to
// one operationID.
func (s *Service) ListRuntimeEventsForSlot(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug, operationID string, limit int) ([]victoria.EventEntry, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return nil, err
	}
	var victoriaEnvID string
	if err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.RuntimeRead); err != nil {
			return err
		}
		if envIDOrSlug != "" {
			env, err := resolveEnvironment(tx, envIDOrSlug)
			if err != nil {
				return err
			}
			victoriaEnvID = env.ID
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.logs.QueryEvents(ctx, victoria.EventQuery{
		Stream:         victoria.StreamRuntimeObservation,
		WorkspaceID:    ws,
		ApplicationID:  app,
		EnvironmentID:  victoriaEnvID,
		DeploymentName: deploy,
		RefID:          operationID,
		Limit:          limit,
	})
}
