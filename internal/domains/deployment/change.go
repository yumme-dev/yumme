package deployment

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Service) Stop(ctx context.Context, p authorization.Principal, ws, app string, in ChangeInput) (Result, error) {
	return s.change(ctx, p, ws, app, in, Stop)
}

// StoppedForArchive 判断应用能否安全归档：从未部署（无运行状态行）或期望状态
// 和实际观察都已停止且无在途操作。查询按 (workspace_id, application_id) 全量
// 扫描，天然覆盖该应用在全部环境、全部部署槽位（default/worker/…）的运行状态
// 行：任何一个槽位仍在运行或有在途操作都会阻止归档。停止失败也会清除在途标记，
// 只有副本归零证据才能支持归档。调用方须持有应用的写授权，方法自身只读运行事实，
// 供应用域归档边界经显式接口依赖。
func (s *Service) StoppedForArchive(tx *gorm.DB, ws, app string) (bool, error) {
	var rows []struct {
		DesiredState      string
		ObservedState     string
		ActiveOperationID *string
	}
	err := tx.Table("application_runtime_states").Select("desired_state, observed_state, active_operation_id").Where("workspace_id = ? AND application_id = ?", ws, app).Find(&rows).Error
	if err != nil {
		return false, err
	}
	if len(rows) == 0 {
		return true, nil
	}
	for _, runtime := range rows {
		if runtime.DesiredState != DesiredStop || runtime.ObservedState != Stopped || runtime.ActiveOperationID != nil {
			return false, nil
		}
	}
	return true, nil
}

// CleanupPlacement 返回默认环境的固定运行位置（若默认环境无记录则回退首条运行状态），
// 包含失败发布留下资源的情形。位置列自 30 表基线起冻结在 application_runtime_states 行上。
func (s *Service) CleanupPlacement(tx *gorm.DB, ws, app string) (string, string, error) {
	defaultEnv, err := resolveEnvironment(tx, "")
	if err != nil {
		return "", "", err
	}
	var state stateRecord
	err = tx.Select("cluster_id, cluster_uid").Where("workspace_id = ? AND application_id = ? AND environment_id = ?", ws, app, defaultEnv.ID).Take(&state).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = tx.Select("cluster_id, cluster_uid").Where("workspace_id = ? AND application_id = ?", ws, app).Order("environment_id ASC").Take(&state).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", nil
		}
	}
	return text(state.ClusterID), state.ClusterUID, err
}

// CleanupPlacementForEnv returns the frozen placement for one specific
// environment of an application.
func (s *Service) CleanupPlacementForEnv(tx *gorm.DB, ws, app, envIDOrSlug string) (string, string, error) {
	env, err := resolveEnvironment(tx, envIDOrSlug)
	if err != nil {
		return "", "", err
	}
	var state stateRecord
	err = tx.Select("cluster_id, cluster_uid").Where("workspace_id = ? AND application_id = ? AND environment_id = ?", ws, app, env.ID).Take(&state).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", nil
	}
	return text(state.ClusterID), state.ClusterUID, err
}
func (s *Service) Start(ctx context.Context, p authorization.Principal, ws, app string, in ChangeInput) (Result, error) {
	return s.change(ctx, p, ws, app, in, Start)
}
func (s *Service) Restart(ctx context.Context, p authorization.Principal, ws, app string, in ChangeInput) (Result, error) {
	return s.change(ctx, p, ws, app, in, Restart)
}
func (s *Service) change(ctx context.Context, p authorization.Principal, ws, app string, in ChangeInput, action string) (Result, error) {
	if err := validateChange(in.Expected, in.IdempotencyKey); err != nil {
		return Result{}, err
	}
	auth := authorization.RuntimeWrite
	if action == Restart {
		auth = authorization.DeploymentWrite
	}
	hash := deploymentFingerprint(action, in, "")
	var result Result
	var selected releaseRecord
	var duplicate bool
	var resolvedEnv envSpec
	var resolvedDeploy string
	prepare := func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, auth); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, in.EnvironmentID)
		if err != nil {
			return err
		}
		deploy, err := normalizeDeployment(in.DeploymentName)
		if err != nil {
			return err
		}
		resolvedEnv = env
		resolvedDeploy = deploy
		idempAction := idempotencyAction(action, app, env, deploy)
		result, duplicate, err = existing(tx, ws, app, current.UserID, idempAction, in.IdempotencyKey, hash)
		if err != nil || duplicate {
			return err
		}
		state, err := readState(tx, ws, app, env.ID, deploy)
		if err != nil {
			return err
		}
		if err = s.checkExpected(tx, ws, app, env.ID, deploy, state, in.Expected); err != nil {
			result, duplicate, err = resolveIdempotentConflict(tx, ws, app, current.UserID, idempAction, in.IdempotencyKey, hash, err)
			return err
		}
		if action != Stop && state.ActiveOperationID != nil {
			result, duplicate, err = resolveIdempotentConflict(tx, ws, app, current.UserID, idempAction, in.IdempotencyKey, hash, authorization.ErrConflict)
			return err
		}
		id := text(state.ServingReleaseID)
		if action == Stop {
			id = text(state.DesiredReleaseID)
		}
		if id == "" {
			id = text(state.DesiredReleaseID)
		}
		if id == "" {
			return invalid("应用尚无可运行的发布")
		}
		selected, err = readReleaseInSlot(tx, ws, app, env.ID, deploy, id)
		if err != nil {
			return err
		}
		if action != Stop {
			// 直接镜像发布没有构建产物事实可查，凭据/引用已在受理时冻结；
			// Restart/Start 不做控制面到镜像仓库的网络核实。
			if text(selected.BuildID) != "" {
				if _, err = s.builds.VerifiedArtifact(tx, ws, app, text(selected.BuildID)); err != nil {
					return err
				}
			}
			_, err = s.materializeForSlot(tx, ws, app, env.ID, deploy, selected.RuntimeConfigRevision)
		}
		return err
	}
	if err := s.access.Do(ctx, p, false, prepare); err != nil {
		return Result{}, err
	}
	if duplicate {
		return result, nil
	}
	verified := selected.ID
	// 直接镜像发布跳过仓库核实：引用与凭据已在受理时冻结，控制面不做网络验证。
	if action != Stop && text(selected.BuildID) != "" {
		if s.verifier == nil {
			return Result{}, ErrVerification
		}
		if err := s.verifier.Verify(ctx, releaseView(selected).Artifact); err != nil {
			return Result{}, ErrVerification
		}
	}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := lockApplication(tx, ws, app); err != nil {
			return err
		}
		if err := prepare(tx, current); err != nil || duplicate {
			return err
		}
		if selected.ID != verified {
			return authorization.ErrConflict
		}
		state, err := readState(tx, ws, app, resolvedEnv.ID, resolvedDeploy)
		if err != nil {
			return err
		}
		if state.ActiveOperationID != nil {
			if action != Stop {
				return authorization.ErrConflict
			}
			now := time.Now().UTC()
			if err = tx.Model(&operationRecord{}).Where("id = ? AND active = TRUE", *state.ActiveOperationID).Updates(map[string]any{"active": false, "state": Superseded, "finished_at": now}).Error; err != nil {
				return err
			}
		}
		idempAction := idempotencyAction(action, app, resolvedEnv, resolvedDeploy)
		op, err := newOperation(tx, &state, selected, current.UserID, action, idempAction, in.IdempotencyKey, hash, nil)
		if err != nil {
			return err
		}
		if err = audit.Record(tx, current.UserID, "application.runtime."+strings.ToLower(action), "deployment_operation", op.ID, &ws, &app); err != nil {
			return err
		}
		result = Result{Release: releaseViewWithSlug(selected, resolvedEnv.Slug), Operation: operationViewWithSlug(op, resolvedEnv.Slug)}
		return nil
	})
	return result, err
}

func (s *Service) Get(ctx context.Context, p authorization.Principal, ws, app, operationID string) (Result, error) {
	var result Result
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.DeploymentRead); err != nil {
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
		slug := envSlugByID(tx, op.EnvironmentID)
		result = Result{Release: releaseViewWithSlug(release, slug), Operation: operationViewWithSlug(op, slug)}
		return nil
	})
	return result, err
}
func (s *Service) List(ctx context.Context, p authorization.Principal, ws, app string, limit int, cursor string) (Page, error) {
	return s.ListForSlot(ctx, p, ws, app, "", naming.DefaultDeploymentSlug, limit, cursor)
}

// ListForEnv lists deployment operations (paired with their release snapshots)
// scoped to the resolved environment's built-in default deployment slot (empty
// = default environment).
func (s *Service) ListForEnv(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug string, limit int, cursor string) (Page, error) {
	return s.ListForSlot(ctx, p, ws, app, envIDOrSlug, naming.DefaultDeploymentSlug, limit, cursor)
}

// ListForSlot lists deployment operations (paired with their release
// snapshots) scoped to one deployment slot of the resolved environment (empty
// env = default environment, empty slug = built-in default slot).
func (s *Service) ListForSlot(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string, limit int, cursor string) (Page, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return Page{Items: []Result{}}, err
	}
	result := Page{Items: []Result{}}
	scope := "deployments:" + ws + ":" + app + ":" + p.UserID + ":" + p.TokenID + ":" + deploy
	if envIDOrSlug != "" {
		scope += ":" + envIDOrSlug
	}
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.DeploymentRead); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		query := tx.Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", ws, app, env.ID, deploy)
		if after != "" {
			query = query.Where("id > ?", after)
		}
		var ops []operationRecord
		if err := query.Order("id ASC").Limit(limit + 1).Find(&ops).Error; err != nil {
			return err
		}
		if len(ops) > limit {
			result.NextCursor = store.NextCursor(scope, ops[limit-1].ID)
			ops = ops[:limit]
		}
		for _, op := range ops {
			release, err := readRelease(tx, ws, app, op.ReleaseID)
			if err != nil {
				return err
			}
			result.Items = append(result.Items, Result{Release: releaseViewWithSlug(release, env.Slug), Operation: operationViewWithSlug(op, env.Slug)})
		}
		return nil
	})
	return result, err
}

// ListReleases lists immutable release snapshots scoped to the resolved
// environment's built-in default deployment slot (empty = default environment).
func (s *Service) ListReleases(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug string, limit int, cursor string) (ReleasePage, error) {
	return s.ListReleasesForSlot(ctx, p, ws, app, envIDOrSlug, naming.DefaultDeploymentSlug, limit, cursor)
}

// ListReleasesForSlot lists immutable release snapshots scoped to one
// deployment slot of the resolved environment (empty env = default
// environment, empty slug = built-in default slot).
func (s *Service) ListReleasesForSlot(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string, limit int, cursor string) (ReleasePage, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return ReleasePage{Items: []ReleaseView{}}, err
	}
	result := ReleasePage{Items: []ReleaseView{}}
	scope := "releases:" + ws + ":" + app + ":" + p.UserID + ":" + p.TokenID + ":" + deploy
	if envIDOrSlug != "" {
		scope += ":" + envIDOrSlug
	}
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.DeploymentRead); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		query := tx.Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", ws, app, env.ID, deploy)
		if after != "" {
			query = query.Where("id > ?", after)
		}
		var releases []releaseRecord
		if err := query.Order("id ASC").Limit(limit + 1).Find(&releases).Error; err != nil {
			return err
		}
		if len(releases) > limit {
			result.NextCursor = store.NextCursor(scope, releases[limit-1].ID)
			releases = releases[:limit]
		}
		for _, rel := range releases {
			result.Items = append(result.Items, releaseViewWithSlug(rel, env.Slug))
		}
		return nil
	})
	return result, err
}

// ListOperations lists deployment operations scoped to the resolved
// environment's built-in default deployment slot (empty = default environment).
func (s *Service) ListOperations(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug string, limit int, cursor string) (OperationPage, error) {
	return s.ListOperationsForSlot(ctx, p, ws, app, envIDOrSlug, naming.DefaultDeploymentSlug, limit, cursor)
}

// ListOperationsForSlot lists deployment operations scoped to one deployment
// slot of the resolved environment (empty env = default environment, empty
// slug = built-in default slot).
func (s *Service) ListOperationsForSlot(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string, limit int, cursor string) (OperationPage, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return OperationPage{Items: []Operation{}}, err
	}
	result := OperationPage{Items: []Operation{}}
	scope := "operations:" + ws + ":" + app + ":" + p.UserID + ":" + p.TokenID + ":" + deploy
	if envIDOrSlug != "" {
		scope += ":" + envIDOrSlug
	}
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.DeploymentRead); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		query := tx.Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", ws, app, env.ID, deploy)
		if after != "" {
			query = query.Where("id > ?", after)
		}
		var ops []operationRecord
		if err := query.Order("id ASC").Limit(limit + 1).Find(&ops).Error; err != nil {
			return err
		}
		if len(ops) > limit {
			result.NextCursor = store.NextCursor(scope, ops[limit-1].ID)
			ops = ops[:limit]
		}
		for _, op := range ops {
			result.Items = append(result.Items, operationViewWithSlug(op, env.Slug))
		}
		return nil
	})
	return result, err
}

func (s *Service) GetStatus(ctx context.Context, p authorization.Principal, ws, app string) (Status, error) {
	return s.GetStatusForSlot(ctx, p, ws, app, "", naming.DefaultDeploymentSlug)
}

// GetStatusForEnv returns the runtime status of an application in the resolved
// environment's built-in default deployment slot (empty = default environment).
func (s *Service) GetStatusForEnv(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug string) (Status, error) {
	return s.GetStatusForSlot(ctx, p, ws, app, envIDOrSlug, naming.DefaultDeploymentSlug)
}

// GetStatusForSlot returns the runtime status of one deployment slot of the
// resolved environment (empty env = default environment, empty slug =
// built-in default slot).
func (s *Service) GetStatusForSlot(ctx context.Context, p authorization.Principal, ws, app, envIDOrSlug, deploymentSlug string) (Status, error) {
	deploy, err := normalizeDeployment(deploymentSlug)
	if err != nil {
		return Status{}, err
	}
	var result Status
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, ws, app, authorization.RuntimeRead); err != nil {
			return err
		}
		env, err := resolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		v, err := readState(tx, ws, app, env.ID, deploy)
		if err != nil {
			return err
		}
		var servingConfigRevision int64
		if v.ServingReleaseID != nil {
			release, err := readRelease(tx, ws, app, *v.ServingReleaseID)
			if err != nil {
				return err
			}
			servingConfigRevision = release.RuntimeConfigRevision
		}
		observed := v.ObservedState
		if v.LastObservedAt != nil && time.Since(*v.LastObservedAt) > 90*time.Second && observed != Stopped {
			observed = Unknown
		}
		result = Status{WorkspaceID: ws, ApplicationID: app, EnvironmentID: env.ID, EnvironmentSlug: env.Slug, DeploymentName: deploy, Generation: v.Generation, DesiredState: v.DesiredState, DesiredReleaseID: text(v.DesiredReleaseID), ServingReleaseID: text(v.ServingReleaseID), ServingGeneration: v.ServingGeneration, ServingConfigRevision: servingConfigRevision, ObservedGeneration: v.ObservedGeneration, ObservedState: observed, DesiredReplicas: v.DesiredReplicas, ReadyReplicas: v.ReadyReplicas, ActiveOperationID: text(v.ActiveOperationID), LastObservedAt: v.LastObservedAt}
		return nil
	})
	return result, err
}

// CheckGeneration 供 worker 的每个 Kubernetes 写操作前调用；不使用长连接授权缓存。
func (s *Service) CheckGeneration(ctx context.Context, worker WorkerIdentity, ws, app, operationID, releaseID string, generation int64, nodeUID string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		var op operationRecord
		if err := tx.First(&op, "id = ? AND workspace_id = ? AND application_id = ?", operationID, ws, app).Error; err != nil {
			return missing(err)
		}
		// 归一化的操作槽位参与状态行定位：default 与 worker 并行部署各查各的状态行。
		state, err := readState(tx, ws, app, op.EnvironmentID, op.DeploymentName)
		if err != nil {
			return err
		}
		if state.Generation != generation || text(state.DesiredReleaseID) != releaseID || op.ReleaseID != releaseID || op.Generation != generation {
			return ErrStaleObservation
		}
		if text(state.ActiveOperationID) != operationID && op.State != Succeeded {
			return ErrStaleObservation
		}
		release, err := readRelease(tx, ws, app, releaseID)
		if err != nil {
			return err
		}
		if release.PlacementSnapshot.ClusterID != worker.ClusterID || release.PlacementSnapshot.WorkerID != worker.WorkerID {
			return authorization.ErrDenied
		}
		var cluster clusterRecord
		if err = tx.First(&cluster, "id = ?", worker.ClusterID).Error; err != nil {
			return err
		}
		if nodeUID == "" || cluster.ClusterUID != nodeUID || nodeUID != release.PlacementSnapshot.ClusterUID {
			return authorization.ErrDenied
		}
		return nil
	})
}

func authenticateWorker(tx *gorm.DB, w WorkerIdentity) error {
	if w.ClusterID == "" || w.WorkerID == "" || w.CertificateSerial == "" || len(w.CertificateSHA256) != 64 {
		return authorization.ErrUnauthenticated
	}
	// 与证书撤销、轮换及节点停用保持 cluster→certificate 的锁顺序，避免死锁。
	var cluster clusterRecord
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).First(&cluster, "id = ? AND worker_id = ? AND status IN ('ACTIVE','DRAINING')", w.ClusterID, w.WorkerID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.ErrUnauthenticated
		}
		return err
	}
	var cert certificateRecord
	err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("serial = ? AND cluster_id = ? AND worker_id = ? AND certificate_sha256 = ? AND revoked_at IS NULL AND not_before <= NOW() AND not_after > NOW()", w.CertificateSerial, w.ClusterID, w.WorkerID, w.CertificateSHA256).Take(&cert).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrUnauthenticated
	}
	return err
}

// AuthenticateWorkerTx 在调用方事务中锁住节点和证书，供发送敏感材料前重新验证身份。
// 调用者仍须持有应用操作锁并校验操作与 release；不能将此函数用作外部认证入口。
func AuthenticateWorkerTx(tx *gorm.DB, worker WorkerIdentity) error {
	if tx == nil {
		return authorization.ErrInvalid
	}
	return authenticateWorker(tx, worker)
}
