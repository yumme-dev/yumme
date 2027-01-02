package deployment

import (
	"context"
	"errors"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/naming"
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

// Resolve the deployment from the immutable release before accepting a sample.
func alignRuntimeObservation(tx *gorm.DB, worker WorkerIdentity, in RuntimeMetricInput) (releaseRecord, error) {
	release, err := readRelease(tx, in.WorkspaceID, in.ApplicationID, in.ReleaseID)
	if err != nil {
		return release, err
	}
	if in.EnvironmentID != "" && in.EnvironmentID != release.EnvironmentID || in.DeploymentName != "" && in.DeploymentName != release.DeploymentName {
		return release, authorization.ErrDenied
	}
	state, found, err := readStateByDeploymentID(tx, in.WorkspaceID, in.ApplicationID, release.DeploymentID)
	if err != nil {
		return release, err
	}
	if !found || state.DeploymentID != release.DeploymentID || state.Generation != in.Generation || text(state.DesiredReleaseID) != release.ID {
		return release, ErrStaleObservation
	}
	placement := release.PlacementSnapshot
	if placement.ClusterID != worker.ClusterID || placement.WorkerID != worker.WorkerID {
		return release, authorization.ErrDenied
	}
	var cluster clusterRecord
	if err := tx.First(&cluster, "id = ?", worker.ClusterID).Error; err != nil {
		return release, err
	}
	if cluster.ClusterUID != placement.ClusterUID {
		return release, authorization.ErrDenied
	}
	return release, nil
}

// readApplication verifies the application exists and is active WITHOUT a
// FOR UPDATE row lock: the observability ingestion paths never mutate the
// application row, so they must not serialize against deployments on it.
func readApplication(tx *gorm.DB, ws, app string) error {
	var value model.Application
	return missing(tx.First(&value, "workspace_id = ? AND id = ? AND status = ?", ws, app, model.ResourceActive).Error)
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
func negativeOptionalMetric(values ...*int64) bool {
	for _, value := range values {
		if value != nil && *value < 0 {
			return true
		}
	}
	return false
}

func optionalInt64Equal(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *Service) ApplyRuntimeMetric(ctx context.Context, worker WorkerIdentity, input RuntimeMetricInput) (Ack, error) {
	if input.WorkspaceID == "" || input.ApplicationID == "" || input.Generation < 1 || input.ReleaseID == "" || len(input.ReleaseID) > 128 || input.PodUID == "" || len(input.PodUID) > 128 || input.CPUNanoCores < 0 || input.CPUWindowMillis <= 0 || input.MemoryWorkingSetBytes < 0 || negativeOptionalMetric(input.NetworkRxBytesPerSec, input.NetworkTxBytesPerSec, input.DiskReadBytesPerSec, input.DiskWriteBytesPerSec) || input.CollectedAt.IsZero() {
		return Ack{}, authorization.ErrInvalid
	}
	// Phase 1: short read-only authorization transaction — no FOR UPDATE; the
	// sample's clock freshness only compares against the database clock.
	var deploymentID string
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
		release, err := alignRuntimeObservation(tx, worker, input)
		if err != nil {
			return err
		}
		input.EnvironmentID = release.EnvironmentID
		input.DeploymentName = release.DeploymentName
		deploymentID = release.DeploymentID
		return nil
	}); err != nil {
		return Ack{}, err
	}
	// Phase 2: dedup decision and the observability write, completely outside
	// any PG transaction.
	return s.appendRuntimeMetric(ctx, deploymentID, input)
}

// appendRuntimeMetric decides sample idempotency against the bounded
// per-service sample cache and writes the sample outside any PG transaction,
// under the key's stripe lock so concurrent samples of one key cannot race
// the dedup decision. A cold key falls back to the ±1ms window query (the
// metric store persists millisecond precision) exactly once, then caches the
// decided facts.
func (s *Service) appendRuntimeMetric(ctx context.Context, deploymentID string, input RuntimeMetricInput) (Ack, error) {
	key := runtimeMetricKey{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, EnvironmentID: input.EnvironmentID, DeploymentID: deploymentID, PodUID: input.PodUID, CollectedAtMillis: input.CollectedAt.UnixMilli()}
	facts := runtimeMetricFacts{ReleaseID: input.ReleaseID, Generation: input.Generation, CPUNanoCores: input.CPUNanoCores, CPUWindowMillis: input.CPUWindowMillis, MemoryWorkingSetBytes: input.MemoryWorkingSetBytes}
	stripe := &s.metricStripes[observabilityStripeIndex(key.WorkspaceID+"\x00"+key.ApplicationID+"\x00"+key.EnvironmentID+"\x00"+key.DeploymentID+"\x00"+key.PodUID, uint32(key.CollectedAtMillis))]
	stripe.mu.Lock()
	defer stripe.mu.Unlock()
	if cached, ok := metricSampleLoad(stripe, key); ok {
		if cached != facts {
			return Ack{}, ErrSequence
		}
		// ack.Seq 携带采集毫秒时间，与 worker journal 的采样序号对账。
		return Ack{Seq: key.CollectedAtMillis, Duplicate: true}, nil
	}
	previous, err := s.metrics.QueryRuntimeMetrics(ctx, victoria.RuntimeMetricQuery{WorkspaceID: input.WorkspaceID, ApplicationID: input.ApplicationID, EnvironmentID: input.EnvironmentID, DeploymentID: deploymentID, DeploymentName: input.DeploymentName, PodUID: input.PodUID, Since: input.CollectedAt.Add(-time.Millisecond), Until: input.CollectedAt.Add(time.Millisecond), Limit: victoria.MaxQueryLimit})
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
		if stored != facts ||
			!optionalInt64Equal(old.NetworkRxBytesPerSec, input.NetworkRxBytesPerSec) ||
			!optionalInt64Equal(old.NetworkTxBytesPerSec, input.NetworkTxBytesPerSec) ||
			!optionalInt64Equal(old.DiskReadBytesPerSec, input.DiskReadBytesPerSec) ||
			!optionalInt64Equal(old.DiskWriteBytesPerSec, input.DiskWriteBytesPerSec) {
			return Ack{}, ErrSequence
		}
		return Ack{Seq: key.CollectedAtMillis, Duplicate: true}, nil
	}
	sample := victoria.RuntimeMetricSample{
		WorkspaceID:    input.WorkspaceID,
		ApplicationID:  input.ApplicationID,
		EnvironmentID:  input.EnvironmentID,
		DeploymentName: input.DeploymentName, DeploymentID: deploymentID,
		ReleaseID:             input.ReleaseID,
		Generation:            input.Generation,
		PodUID:                input.PodUID,
		CPUNanoCores:          input.CPUNanoCores,
		CPUWindowMillis:       input.CPUWindowMillis,
		MemoryWorkingSetBytes: input.MemoryWorkingSetBytes,
		NetworkRxBytesPerSec:  input.NetworkRxBytesPerSec,
		NetworkTxBytesPerSec:  input.NetworkTxBytesPerSec,
		DiskReadBytesPerSec:   input.DiskReadBytesPerSec,
		DiskWriteBytesPerSec:  input.DiskWriteBytesPerSec,
		CollectedAt:           input.CollectedAt,
	}
	if err := s.metrics.WriteRuntimeMetric(ctx, sample); err != nil {
		return Ack{}, err
	}
	metricSampleStore(stripe, key, facts)
	return Ack{Seq: key.CollectedAtMillis}, nil
}

// ResolveRuntimeLogTarget authorizes LogsRead on the application and resolves
// the target cluster, Kubernetes namespace, and workload name required to fetch
// runtime container logs on demand from a connected worker.
func (s *Service) ResolveRuntimeLogTarget(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string) (RuntimeLogTarget, error) {
	return s.resolveRuntimeTarget(ctx, p, ws, app, envIDOrSlug, deploymentSlug, authorization.LogsRead)
}

// ResolveRuntimePodTarget authorizes RuntimeRead on the application and
// resolves the target cluster, Kubernetes namespace, and workload name required
// to list live runtime pods without demanding logs:read.
func (s *Service) ResolveRuntimePodTarget(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string) (RuntimeLogTarget, error) {
	return s.resolveRuntimeTarget(ctx, p, ws, app, envIDOrSlug, deploymentSlug, authorization.RuntimeRead)
}

// ResolveRuntimePodRestartTarget authorizes DeploymentWrite on the application
// (matching full deployment restart) and resolves the restart target. An
// ACTIVE slot is additionally required: slots being deleted must not accept
// single-pod restarts.
func (s *Service) ResolveRuntimePodRestartTarget(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string) (RuntimeLogTarget, error) {
	target, err := s.resolveRuntimeTarget(ctx, p, ws, app, envIDOrSlug, deploymentSlug, authorization.DeploymentWrite)
	if err != nil || target.NotDeployed {
		return target, err
	}
	// Verify the deployment slot is still ACTIVE in a short follow-up
	// transaction; requireEnabled=false resolves the row so the caller owns
	// the specific user-facing message.
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, _ authorization.Principal) error {
		slot, err := inventory.ResolveDeployment(tx, ws, app, target.EnvironmentID, target.DeploymentName, false)
		if err != nil {
			return err
		}
		if slot.Status != "ACTIVE" {
			return invalid("目标部署正在删除中，无法重启实例")
		}
		return nil
	})
	if err != nil {
		return RuntimeLogTarget{}, err
	}
	return target, nil
}

// RecordRuntimePodRestartAudit re-authorizes DeploymentWrite and records the
// single-pod restart audit event with slot and pod identity metadata. It runs
// after the worker accepted the restart so the audit trail reflects facts.
func (s *Service) RecordRuntimePodRestartAudit(ctx context.Context, p authorization.Principal, target RuntimeLogTarget, podName, podUID string) error {
	ws, app := target.WorkspaceID, target.ApplicationID
	return s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.DeploymentWrite); err != nil {
			return err
		}
		return audit.RecordWithMetadata(tx, current.UserID, "application.runtime.pod_restart", "runtime_pod", podName, &ws, &app, map[string]any{
			"environment_id":   target.EnvironmentID,
			"environment_slug": target.EnvironmentSlug,
			"deployment_name":  target.DeploymentName,
			"pod_name":         podName,
			"pod_uid":          podUID,
		})
	})
}

func (s *Service) resolveRuntimeTarget(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string, action authorization.Action) (RuntimeLogTarget, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return RuntimeLogTarget{}, err
	}
	target := RuntimeLogTarget{
		WorkspaceID:    ws,
		ApplicationID:  app,
		DeploymentName: deploy,
	}
	err = s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		appRow, _, err := s.access.Application(tx, current, ws, app, action)
		if err != nil {
			return err
		}
		var spaceSlug string
		if err := tx.Table("workspaces").Select("slug").Where("id = ?", ws).Take(&spaceSlug).Error; err != nil {
			return missing(err)
		}
		env, err := resolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			if envIDOrSlug == "" && errors.Is(err, authorization.ErrNotFound) {
				target.NotDeployed = true
				return nil
			}
			return err
		}
		target.EnvironmentID = env.ID
		target.EnvironmentSlug = env.Slug
		target.Namespace = naming.RuntimeNamespace(env.Slug, spaceSlug)
		target.WorkloadName = appRow.Name + "-" + deploy
		state, err := readState(tx, ws, app, env.ID, deploy)
		if err != nil {
			return err
		}
		clusterID := text(state.ClusterID)
		if clusterID == "" {
			target.NotDeployed = true
			return nil
		}
		target.ClusterID = clusterID
		// Cluster display name is best-effort: a missing clusters row never
		// blocks observation resolution.
		var clusterName string
		if err := tx.Table("clusters").Select("name").Where("id = ?", clusterID).Take(&clusterName).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		}
		target.ClusterName = clusterName
		target.ServingReleaseID = text(state.ServingReleaseID)
		target.DesiredReleaseID = text(state.DesiredReleaseID)
		target.RuntimeType = state.RuntimeType
		return nil
	})
	if err != nil {
		return RuntimeLogTarget{}, err
	}
	return target, nil
}

// ListRuntimeMetrics reads the default deployment of the default environment.
func (s *Service) ListRuntimeMetrics(ctx context.Context, p authorization.Principal, ws, app string, since, until time.Time) ([]RuntimeMetricSample, error) {
	return s.listRuntimeMetrics(ctx, p, ws, app, "", "", "", since, until)
}

// ListRuntimeMetricsForSlot returns runtime metric samples scoped to one
// deployment slot of envIDOrSlug (empty env = default environment, empty slug
// = built-in default slot).
func (s *Service) ListRuntimeMetricsForSlot(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string, since, until time.Time) ([]RuntimeMetricSample, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return nil, err
	}
	return s.listRuntimeMetrics(ctx, p, ws, app, envIDOrSlug, deploy, "", since, until)
}

// ListRuntimeMetricsForPod drills the deployment slot metrics down to one pod
// identified by podUID. An oversized podUID is rejected up front so the
// metric store never receives an unbounded label.
func (s *Service) ListRuntimeMetricsForPod(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug, podUID string, since, until time.Time) ([]RuntimeMetricSample, error) {
	if len(podUID) > 128 {
		return nil, authorization.ErrInvalid
	}
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return nil, err
	}
	return s.listRuntimeMetrics(ctx, p, ws, app, envIDOrSlug, deploy, podUID, since, until)
}

func (s *Service) listRuntimeMetrics(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deployName, podUID string, since, until time.Time) ([]RuntimeMetricSample, error) {
	if !since.IsZero() && !until.IsZero() && until.Before(since) {
		return nil, authorization.ErrInvalid
	}
	// Phase 1: authorization only — Access.mu and the PG transaction are
	// released before the observability HTTP call.
	var victoriaEnvID, deploymentID string
	if err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.RuntimeRead); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, envIDOrSlug)
		if envIDOrSlug == "" && errors.Is(err, authorization.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		slot, err := inventory.ResolveDeployment(tx, ws, app, env.ID, deployName, false)
		if err != nil {
			return err
		}
		victoriaEnvID, deploymentID = env.ID, slot.ID
		return nil
	}); err != nil {
		return nil, err
	}
	if deploymentID == "" {
		return nil, nil
	}
	// Phase 2: outside Access.mu and any PG transaction.
	fetched, err := s.metrics.QueryRuntimeMetrics(ctx, victoria.RuntimeMetricQuery{WorkspaceID: ws, ApplicationID: app, EnvironmentID: victoriaEnvID, DeploymentID: deploymentID, DeploymentName: naming.NormalizeDeploymentSlug(deployName), PodUID: podUID, Since: since, Until: until, Limit: victoria.MaxQueryLimit})
	if err != nil {
		return nil, err
	}
	if len(fetched) > runtimeMetricQueryLimit {
		fetched = fetched[len(fetched)-runtimeMetricQueryLimit:]
	}
	result := make([]RuntimeMetricSample, 0, len(fetched))
	for _, row := range fetched {
		result = append(result, RuntimeMetricSample{
			WorkspaceID:           row.WorkspaceID,
			ApplicationID:         row.ApplicationID,
			EnvironmentID:         row.EnvironmentID,
			DeploymentName:        row.DeploymentName,
			ReleaseID:             row.ReleaseID,
			Generation:            row.Generation,
			PodUID:                row.PodUID,
			CPUNanoCores:          row.CPUNanoCores,
			CPUWindowMillis:       row.CPUWindowMillis,
			MemoryWorkingSetBytes: row.MemoryWorkingSetBytes,
			NetworkRxBytesPerSec:  row.NetworkRxBytesPerSec,
			NetworkTxBytesPerSec:  row.NetworkTxBytesPerSec,
			DiskReadBytesPerSec:   row.DiskReadBytesPerSec,
			DiskWriteBytesPerSec:  row.DiskWriteBytesPerSec,
			CollectedAt:           row.CollectedAt,
		})
	}
	return result, nil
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
	var victoriaEnvID, deploymentID string
	if err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.RuntimeRead); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, envIDOrSlug)
		if envIDOrSlug == "" && errors.Is(err, authorization.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		slot, err := inventory.ResolveDeployment(tx, ws, app, env.ID, deploy, false)
		if err != nil {
			return err
		}
		victoriaEnvID, deploymentID = env.ID, slot.ID
		return nil
	}); err != nil {
		return nil, err
	}
	if deploymentID == "" {
		return nil, nil
	}
	return s.logs.QueryEvents(ctx, victoria.EventQuery{
		Stream:        victoria.StreamRuntimeObservation,
		WorkspaceID:   ws,
		ApplicationID: app,
		EnvironmentID: victoriaEnvID, DeploymentID: deploymentID,
		DeploymentName: deploy,
		RefID:          operationID,
		Limit:          limit,
	})
}

// ResolveDeploymentHookLogTarget authorizes LogsRead on the application and
// resolves the cluster, runtime namespace, and deterministic pre-deploy hook
// Job identity for one deployment operation. Raw hook logs never persist in
// the database; callers read them on demand from the cluster worker.
func (s *Service) ResolveDeploymentHookLogTarget(ctx context.Context, p authorization.Principal, ws, app, operationID string) (HookLogTarget, error) {
	if !store.ValidID(operationID) {
		return HookLogTarget{}, authorization.ErrInvalid
	}
	var target HookLogTarget
	err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.LogsRead); err != nil {
			return err
		}
		var op operationRecord
		if err := tx.First(&op, "workspace_id = ? AND application_id = ? AND id = ?", ws, app, operationID).Error; err != nil {
			return missing(err)
		}
		release, err := readRelease(tx, ws, app, op.ReleaseID)
		if err != nil {
			return err
		}
		spaceSlug, err := workspace.ResolveSlug(tx, ws)
		if err != nil {
			return err
		}
		if op.EnvironmentID == "" {
			return authorization.ErrNotFound
		}
		envView, found, err := inventory.ResolveEnvironment(tx, op.EnvironmentID)
		if err != nil {
			return err
		}
		if !found || envView.Slug == "" {
			return authorization.ErrNotFound
		}
		envSlug := envView.Slug
		deploymentName := naming.NormalizeDeploymentSlug(op.DeploymentName)
		hookJobName := ""
		if op.HookState != "" || op.HookJobUID != "" {
			hookJobName = naming.PreDeployHookJobName(op.WorkspaceID, op.ApplicationID, deploymentName, op.ID, op.Generation)
		}
		target = HookLogTarget{
			WorkspaceID:     op.WorkspaceID,
			ApplicationID:   op.ApplicationID,
			EnvironmentID:   op.EnvironmentID,
			EnvironmentSlug: envSlug,
			DeploymentName:  deploymentName,
			OperationID:     op.ID,
			Generation:      op.Generation,
			HookState:       op.HookState,
			HookJobUID:      op.HookJobUID,
			HookJobName:     hookJobName,
			ClusterID:       release.PlacementSnapshot.ClusterID,
			Namespace:       naming.RuntimeNamespace(envSlug, spaceSlug),
		}
		return nil
	})
	if err != nil {
		return HookLogTarget{}, err
	}
	return target, nil
}
