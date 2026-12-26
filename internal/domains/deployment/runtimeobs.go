package deployment

import (
	"context"
	"errors"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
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
				targetEnvID = rel.EnvironmentID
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
	if release.EnvironmentID != targetEnvID || naming.NormalizeDeploymentSlug(release.DeploymentName) != targetDeploy {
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
	if op.ReleaseID != releaseID || op.Generation != generation || op.EnvironmentID != targetEnvID || naming.NormalizeDeploymentSlug(op.DeploymentName) != targetDeploy {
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
		WorkspaceID:           input.WorkspaceID,
		ApplicationID:         input.ApplicationID,
		EnvironmentID:         input.EnvironmentID,
		DeploymentName:        input.DeploymentName,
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
			if state.ObservedState == "NOT_DEPLOYED" {
				target.NotDeployed = true
				return nil
			}
			var slot appDeploymentRecord
			slotErr := tx.Select("cluster_id").Where("application_id = ? AND environment_id = ? AND slug = ?", app, env.ID, deploy).Take(&slot).Error
			if slotErr != nil && !errors.Is(slotErr, gorm.ErrRecordNotFound) {
				return slotErr
			}
			if slotErr == nil && slot.ClusterID != "" {
				clusterID = slot.ClusterID
			}
		}
		if clusterID == "" {
			target.NotDeployed = true
			return nil
		}
		target.ClusterID = clusterID
		return nil
	})
	if err != nil {
		return RuntimeLogTarget{}, err
	}
	return target, nil
}

// ListRuntimeMetrics returns samples in ascending collection order within
// the given window; zero since/until means unbounded. Preserves legacy
// unscoped matching for backward compatibility.
func (s *Service) ListRuntimeMetrics(ctx context.Context, p authorization.Principal, ws, app string, since, until time.Time) ([]RuntimeMetricSample, error) {
	return s.listRuntimeMetrics(ctx, p, ws, app, "", "", since, until)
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
