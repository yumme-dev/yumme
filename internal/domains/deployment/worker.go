package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ClaimPending 使用短数据库租约重投同一操作；同一 operation ID 的重启标记永不变化。
// STOP 的优先级高于发布，旧命令仍必须在每次写 Kubernetes 前调用 CheckGeneration。
func (s *Service) ClaimPending(ctx context.Context, worker WorkerIdentity) (Dispatch, error) {
	var result Dispatch
	var candidate operationRecord
	var verifiedRelease releaseRecord
	resumed := false
	// 镜像/历史凭据检查在事务外；停止不依赖仓库或旧秘密仍然可读。
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		err := tx.Table("deployment_operations AS o").Select("o.*").Joins("JOIN application_runtime_states st ON st.workspace_id = o.workspace_id AND st.application_id = o.application_id AND st.deployment_id = o.deployment_id").Where("o.state IN ? AND o.next_dispatch_at <= NOW() AND st.cluster_id = ? AND st.worker_id = ?", model.ActiveDeploymentStates(), worker.ClusterID, worker.WorkerID).Order("CASE WHEN o.action = 'STOP' THEN 0 ELSE 1 END, o.next_dispatch_at, o.id").Take(&candidate).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// 无可领取操作时尝试合成观察恢复：worker 重启丢失内存中的运行采集器，
			// 已完成的部署操作不会重投，恢复只能由控制面按停更事实主动下发。
			// 恢复命令不动集群资源，不需要镜像校验与第二段事务。
			resume, resumeErr := s.claimResume(ctx, tx, worker)
			if resumeErr != nil {
				return resumeErr
			}
			result = resume
			resumed = true
			return nil
		}
		if err != nil {
			return err
		}
		verifiedRelease, err = readRelease(tx, candidate.WorkspaceID, candidate.ApplicationID, candidate.ReleaseID)
		if err != nil {
			return err
		}
		// 标记候选：在访问仓库核验之前先把到期时间推后 dispatchMarkSeconds，
		// 核验失败（或进程崩溃）的候选天然不再占队首，同 worker 其余到期任务
		// 继续领取；条件更新保证只有仍到期且活跃的候选被标记，并发竞争输家
		// 在此让路。
		marked := tx.Model(&operationRecord{}).Where("id = ? AND state IN ? AND next_dispatch_at <= NOW()", candidate.ID, model.ActiveDeploymentStates()).Update("next_dispatch_at", store.NowPlusSeconds(tx, dispatchMarkSeconds))
		if marked.Error != nil {
			return marked.Error
		}
		if marked.RowsAffected == 0 {
			return ErrNoPending
		}
		return nil
	}); err != nil {
		return result, err
	}
	if resumed {
		return result, nil
	}
	// 镜像/历史凭据检查在事务外；停止不依赖仓库或旧秘密仍然可读，直接镜像发布
	// 不做控制面到镜像仓库的网络核实（集群侧自行拉取，标签/摘要均可被镜像代理）。
	if candidate.Action != Stop && verifiedRelease.ImageRef == "" {
		if s.verifier == nil {
			return result, ErrVerification
		}
		if err := s.verifier.Verify(ctx, releaseView(verifiedRelease).Artifact); err != nil {
			// 候选已在第一段事务标记：核验失败不再额外处理，到期后由下一轮
			// 重新标记并重试。
			return result, ErrVerification
		}
	}
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		if err := lockApplication(tx, candidate.WorkspaceID, candidate.ApplicationID); err != nil {
			return err
		}
		var op operationRecord
		// 复核改为 dispatch_count CAS：候选已在第一段事务被标记出队，比较到期
		// 时间会永远失配；并发领取者（如网关重连重叠）只有一个能把计数从候选
		// 快照值推进，第二个领取者在此失败。其余守卫（generation/active op/
		// 节点/产物）照旧复核。
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND state IN ? AND dispatch_count = ?", candidate.ID, model.ActiveDeploymentStates(), candidate.DispatchCount).Take(&op).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNoPending
		}
		if err != nil {
			return err
		}
		state, found, err := readStateByDeploymentID(tx, op.WorkspaceID, op.ApplicationID, op.DeploymentID)
		if err != nil {
			return err
		}
		if !found || state.DeploymentID != op.DeploymentID || state.Generation != op.Generation || text(state.ActiveOperationID) != op.ID {
			return ErrNoPending
		}
		release, err := readRelease(tx, op.WorkspaceID, op.ApplicationID, op.ReleaseID)
		if err != nil {
			return err
		}
		var cluster clusterRecord
		if err = tx.First(&cluster, "id = ?", worker.ClusterID).Error; err != nil {
			return err
		}
		if cluster.ClusterUID != release.PlacementSnapshot.ClusterUID {
			return authorization.ErrDenied
		}
		var material runtimeconfig.Materialized
		if op.Action != Stop {
			// 直接镜像发布：引用与凭据已在受理时冻结，不回查构建产物事实。
			if release.ImageRef == "" {
				artifact, err := s.builds.VerifiedArtifact(tx, op.WorkspaceID, op.ApplicationID, text(release.BuildID))
				if err != nil {
					return err
				}
				if verifiedArtifactSnapshot(artifact) != releaseView(verifiedRelease).Artifact {
					return authorization.ErrConflict
				}
			}
			material, err = s.readFrozenOrMaterialize(tx, release)
			if err != nil {
				return err
			}
		} else {
			material.View = runtimeconfig.View{WorkspaceID: op.WorkspaceID, ApplicationID: op.ApplicationID, Revision: release.RuntimeConfigRevision, Type: release.PlacementSnapshot.RuntimeType, Confirmed: true}
		}
		// 默认域名属于冻结发布，不修改已经保存的配置版本。
		material.View.Domains = append([]string{}, release.Domains...)
		var spaceSlug, appName string
		if err := tx.Table("workspaces").Select("slug").Where("id = ?", op.WorkspaceID).Take(&spaceSlug).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.Application{}).Select("name").Where("workspace_id = ? AND id = ?", op.WorkspaceID, op.ApplicationID).Take(&appName).Error; err != nil {
			return err
		}
		envSlug := envSlugByID(tx, op.EnvironmentID)
		if envSlug == "" {
			return authorization.ErrNotFound
		}
		result = Dispatch{WorkspaceID: op.WorkspaceID, ApplicationID: op.ApplicationID, EnvironmentID: op.EnvironmentID, EnvironmentSlug: envSlug, DeploymentID: op.DeploymentID, DeploymentName: naming.NormalizeDeploymentSlug(op.DeploymentName), SpaceSlug: spaceSlug, AppName: appName, OperationID: op.ID, ReleaseID: release.ID, Action: op.Action, Generation: op.Generation, NextEventSeq: op.EventSeq + 1, Placement: release.PlacementSnapshot, Artifact: releaseView(release).Artifact, Config: material, Domains: release.Domains}
		if op.Action == Deploy && material.View.PreDeployHook != nil && material.View.Type != runtimeconfig.TypeCronJob {
			switch op.HookState {
			case HookStateArmed, HookStateRunning:
				result.AuthorizedHookJobUID = op.HookJobUID
				result.SkipPreDeployHook = false
			case HookStateSucceeded:
				result.SkipPreDeployHook = true
			}
		}
		// 入口 TLS 是实例级运行设施的当下事实，不冻结进发布：证书轮换不应要求
		// 重新发布。领取时按 release.Domains 查 application_domain_claims 当前绑定，
		// 全部域名绑定同一非空 Secret 才下发 HTTPS；存在未绑定或绑定不一致时
		// 保持 TLS=nil（失败关闭），入口探测将因缺少 TLS 证据无法收敛，绝不猜证书。
		tls, err := convergeTLS(tx, release.Domains)
		if err != nil {
			return err
		}
		result.TLS = tls
		if op.Action == Restart {
			result.RestartMarker = op.ID
		}
		return tx.Model(&op).Updates(map[string]any{"dispatch_count": gorm.Expr("dispatch_count + 1"), "next_dispatch_at": store.NowPlusSeconds(tx, 15)}).Error
	})
	return result, err
}

const (
	// resumeStaleAfter：观察停更多久才合成恢复命令，取观察间隔的数倍，容忍
	// 网络抖动与单次观察失败；resumeBackoffWindow：同节点同发布的合成退避，
	// 恢复完成前（LastObservedAt 刷新）的周期轮询不重复下发。配置 Redis 时
	// 同一窗口改写为共享键 TTL，多副本互见。
	resumeStaleAfterSeconds = 120
	resumeBackoffWindow     = time.Minute
	// resumeCandidateBatch 是恢复候选的批量：一个正在退避的应用绝不能队首
	// 阻塞同一 worker 其余健康应用的恢复合成，批内跳过退避键取首个可用候选。
	resumeCandidateBatch = 32
	// dispatchMarkSeconds 是领取候选的核验标记窗口：候选在访问仓库前先出队
	// 该窗口，核验成功立即领取（租约覆盖标记），失败或崩溃后按窗口重试。
	dispatchMarkSeconds = 60
)

// resumeBackoffKey is the shared Redis key claiming one stale application's
// observation resume: the SETNX claim is the cross-replica race, so exactly
// one control-plane replica dispatches the resume command per backoff window.
func resumeBackoffKey(clusterID, releaseID string) string {
	return "yumme:deploy:resume-backoff:" + clusterID + ":" + releaseID
}

// claimResume 在无可领取操作时为观察停更的 serving release 合成观察恢复命令
// （Action=RECONCILE）：worker 重启丢失内存中的运行采集器（运行日志/指标），
// 而已完成部署操作不会重投，恢复只能由控制面按停更事实主动下发。worker 收到
// 后不动集群资源，只重建观察循环与采集器，观察经 monitoring 路径续传
// （ApplyObservation：op SUCCEEDED、无在飞操作、DesiredState=RUN）。
// 只排除停止意图（DesiredState != RUN）：停止后的应用不再观察，绝不为它合成。
func (s *Service) claimResume(ctx context.Context, tx *gorm.DB, worker WorkerIdentity) (Dispatch, error) {
	var result Dispatch
	// 取一批候选而非队首单条：正在退避的应用绝不能队首阻塞同一 worker 其余
	// 健康应用的恢复合成（head-of-line blocking）。
	var candidates []struct {
		WorkspaceID, ApplicationID, EnvironmentID, DeploymentID, DeploymentName, ServingReleaseID string
	}
	err := tx.Table("application_runtime_states AS st").
		Select("st.workspace_id, st.application_id, st.environment_id, st.deployment_id, st.deployment_name, st.serving_release_id").
		Where("st.cluster_id = ? AND st.worker_id = ?", worker.ClusterID, worker.WorkerID).
		Where("st.serving_release_id IS NOT NULL").
		Where("st.desired_state = ?", Run).
		Where("st.active_operation_id IS NULL").
		Where("st.last_observed_at IS NULL OR st.last_observed_at < NOW() - (? * INTERVAL '1 second')", resumeStaleAfterSeconds).
		Order("st.last_observed_at ASC NULLS FIRST").
		Limit(resumeCandidateBatch).
		Find(&candidates).Error
	if err != nil {
		return result, err
	}
	if len(candidates) == 0 {
		return result, ErrNoPending
	}
	// 选第一个不在退避窗口内的候选并当场记账：配置 Redis 时以共享键上的
	// SETNX 领取（多副本互见，两副本绝不为同一停更应用重复下发恢复命令），
	// Redis 短暂不可用时整段决策回退本进程映射（与单副本行为一致）。
	chosen := -1
	redisDecided := s.redis != nil
	if redisDecided {
		for i := range candidates {
			redisCtx, cancel := context.WithTimeout(ctx, redisBackoffTimeout)
			claimed, err := s.redis.SetNX(redisCtx, resumeBackoffKey(worker.ClusterID, candidates[i].ServingReleaseID), 1, resumeBackoffWindow).Result()
			cancel()
			if err != nil {
				// Transient Redis error: nothing was claimed on this path, so
				// the whole decision falls back to the in-process map below.
				redisDecided = false
				break
			}
			if claimed {
				chosen = i
				break
			}
		}
	}
	if !redisDecided {
		// 过期退避随手回收（映射不无限泄漏），本地映射承载同一决策。
		now := time.Now()
		s.resumeMu.Lock()
		for key, until := range s.resumeBackoff {
			if now.After(until) {
				delete(s.resumeBackoff, key)
			}
		}
		for i := range candidates {
			key := worker.ClusterID + "|" + candidates[i].ServingReleaseID
			if next, ok := s.resumeBackoff[key]; ok && now.Before(next) {
				continue
			}
			if s.resumeBackoff == nil {
				s.resumeBackoff = map[string]time.Time{}
			}
			s.resumeBackoff[key] = now.Add(resumeBackoffWindow)
			chosen = i
			break
		}
		s.resumeMu.Unlock()
	}
	if chosen < 0 {
		// 全部候选都在退避窗口内：安静返回，等窗口过期后的下一轮。
		return result, ErrNoPending
	}
	candidate := candidates[chosen]
	release, err := readRelease(tx, candidate.WorkspaceID, candidate.ApplicationID, candidate.ServingReleaseID)
	if err != nil {
		return result, err
	}
	placement := release.PlacementSnapshot
	if placement.ClusterID != worker.ClusterID || placement.WorkerID != worker.WorkerID {
		return result, ErrNoPending
	}
	var cluster clusterRecord
	if err := tx.First(&cluster, "id = ?", worker.ClusterID).Error; err != nil {
		return result, err
	}
	if cluster.ClusterUID != placement.ClusterUID {
		return result, ErrNoPending
	}
	// serving 操作即恢复后观察续传的目标操作；绝不为停止意图（STOP serving）
	// 合成——DesiredState 过滤已挡住，这里再按操作事实兜底。
	var op operationRecord
	if err := tx.Where("workspace_id = ? AND application_id = ? AND deployment_id = ? AND release_id = ? AND state = ?", candidate.WorkspaceID, candidate.ApplicationID, candidate.DeploymentID, candidate.ServingReleaseID, Succeeded).Order("created_at DESC").Take(&op).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return result, ErrNoPending
		}
		return result, err
	}
	var activeSlotID string
	if err := tx.Table("application_deployments").Clauses(clause.Locking{Strength: "SHARE"}).
		Select("id").
		Where("workspace_id = ? AND application_id = ? AND id = ? AND status = 'ACTIVE'", candidate.WorkspaceID, candidate.ApplicationID, candidate.DeploymentID).
		Take(&activeSlotID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return result, ErrNoPending
		}
		return result, err
	}
	material, err := s.readFrozenOrMaterialize(tx, release)
	if err != nil {
		return result, err
	}
	// 默认域名属于冻结发布，恢复观察命令同样必须回填 Config.View.Domains 与当前 TLS 绑定，
	// 否则 HTTP 应用在 worker 重启恢复采集时因缺少已分配入口域名被拒绝或丢失 TLS 期望。
	material.View.Domains = append([]string{}, release.Domains...)
	tls, err := convergeTLS(tx, release.Domains)
	if err != nil {
		return result, err
	}
	var spaceSlug, appName string
	if err := tx.Table("workspaces").Select("slug").Where("id = ?", candidate.WorkspaceID).Take(&spaceSlug).Error; err != nil {
		return result, err
	}
	if err := tx.Model(&model.Application{}).Select("name").Where("workspace_id = ? AND id = ?", candidate.WorkspaceID, candidate.ApplicationID).Take(&appName).Error; err != nil {
		return result, err
	}
	envSlug := envSlugByID(tx, candidate.EnvironmentID)
	if envSlug == "" || release.DeploymentID != candidate.DeploymentID {
		return result, authorization.ErrNotFound
	}
	result = Dispatch{WorkspaceID: candidate.WorkspaceID, ApplicationID: candidate.ApplicationID, EnvironmentID: candidate.EnvironmentID, EnvironmentSlug: envSlug, DeploymentID: candidate.DeploymentID, DeploymentName: naming.NormalizeDeploymentSlug(candidate.DeploymentName), SpaceSlug: spaceSlug, AppName: appName, OperationID: op.ID, ReleaseID: release.ID, Action: Reconcile, Generation: op.Generation, NextEventSeq: op.EventSeq + 1, Placement: release.PlacementSnapshot, Artifact: releaseView(release).Artifact, Config: material, Domains: release.Domains, TLS: tls}
	return result, nil
}

func (s *Service) ApplyObservation(ctx context.Context, worker WorkerIdentity, event Observation) (Ack, error) {
	if event.Generation < 1 || event.Seq < 1 || event.CollectedAt.IsZero() || event.CollectedAt.After(time.Now().Add(30*time.Second)) || time.Since(event.CollectedAt) > 5*time.Minute || len(event.DeploymentUID) > 256 || len(event.PodUID) > 256 || len(event.ClusterUID) > 256 || len(event.HookJobUID) > 256 || event.Replicas < 0 || event.ReadyReplicas < 0 || event.Replicas > 1000 || event.ReadyReplicas > 1000 {
		return Ack{}, authorization.ErrInvalid
	}
	switch event.HookPhase {
	case "", HookPhasePrepared, HookPhaseRunning, HookPhaseSucceeded, HookPhaseFailed:
	default:
		return Ack{}, authorization.ErrInvalid
	}
	switch event.Kind {
	case Applying, WaitingReady, "OBSERVED", "STOPPED", "LOST", "FAILED":
	default:
		return Ack{}, authorization.ErrInvalid
	}
	if event.ErrorCode != "" && !safeCode.MatchString(event.ErrorCode) {
		return Ack{}, authorization.ErrInvalid
	}
	hash := fingerprint(event)
	var ack Ack
	// The event entry is captured inside the acceptance transaction and written
	// to the VictoriaLogs stream AFTER the transaction commits (same pattern as
	// build.ApplyEvent): state facts persist first and no application row locks
	// are held during the observability HTTP call.
	var pendingEvent victoria.EventEntry
	emitCaptured := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		if err := lockApplication(tx, event.WorkspaceID, event.ApplicationID); err != nil {
			return err
		}
		var op operationRecord
		if err := tx.First(&op, "workspace_id = ? AND application_id = ? AND id = ?", event.WorkspaceID, event.ApplicationID, event.OperationID).Error; err != nil {
			return missing(err)
		}
		if event.EnvironmentID != "" && event.EnvironmentID != op.EnvironmentID {
			return authorization.ErrDenied
		}
		// The operation pins the deployment. Reject contradictory worker labels.
		if event.DeploymentName != "" && naming.NormalizeDeploymentSlug(event.DeploymentName) != op.DeploymentName {
			return authorization.ErrDenied
		}
		state, found, err := readStateByDeploymentID(tx, event.WorkspaceID, event.ApplicationID, op.DeploymentID)
		if err != nil {
			return err
		}
		release, err := readRelease(tx, event.WorkspaceID, event.ApplicationID, op.ReleaseID)
		if err != nil {
			return err
		}
		placement := release.PlacementSnapshot
		if placement.ClusterID != worker.ClusterID || placement.WorkerID != worker.WorkerID || placement.ClusterUID != event.ClusterUID || op.ReleaseID != event.ReleaseID {
			return authorization.ErrDenied
		}
		var cluster clusterRecord
		if err = tx.First(&cluster, "id = ?", worker.ClusterID).Error; err != nil {
			return err
		}
		if cluster.ClusterUID != placement.ClusterUID {
			return authorization.ErrDenied
		}
		// Reject stale generations before deduplication so replayed successes after stop are ignored.
		if !found || state.DeploymentID != op.DeploymentID || state.Generation != event.Generation || op.Generation != event.Generation || text(state.DesiredReleaseID) != event.ReleaseID || op.State == Superseded {
			return ErrStaleObservation
		}
		// captureEvent freezes the accepted observation into the VictoriaLogs
		// event entry (RefID = operation id). It only captures; the stream write
		// happens after the transaction commits.
		captureEvent := func() error {
			raw, err := json.Marshal(event)
			if err != nil {
				return err
			}
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				return err
			}
			pendingEvent = victoria.EventEntry{Stream: victoria.StreamRuntimeObservation, WorkspaceID: event.WorkspaceID, ApplicationID: event.ApplicationID, EnvironmentID: op.EnvironmentID, DeploymentID: op.DeploymentID, DeploymentName: op.DeploymentName, RefID: op.ID, Seq: event.Seq, Kind: event.Kind, Payload: payload, Timestamp: event.CollectedAt}
			emitCaptured = true
			return nil
		}
		// Deduplication lives on the operation row itself (event_seq +
		// last_event_hash); the runtime_observations table is gone from the
		// schema. Same seq with the same payload hash is an
		// idempotent ack, same seq with drifted content asks the worker to
		// resync, strictly older seqs replay the stored ack unchanged.
		if event.Seq <= op.EventSeq {
			if event.Seq == op.EventSeq && op.LastEventHash != hash {
				return &SequenceConflictError{ExpectedNextSeq: op.EventSeq + 1}
			}
			ack = Ack{Seq: event.Seq, Duplicate: true, State: op.State}
			if event.Seq == op.EventSeq {
				// The accepted delivery committed its state earlier; its
				// post-commit stream write may have failed, so the replayed
				// event re-emits the same entry below to repair the stream
				// (WriteEvent is key-idempotent). Strictly older seqs keep the
				// plain duplicate ack.
				if err := captureEvent(); err != nil {
					return err
				}
			}
			return nil
		}
		monitoring := op.State == Succeeded && state.ActiveOperationID == nil
		if !monitoring && (!slices.Contains(model.ActiveDeploymentStates(), op.State) || text(state.ActiveOperationID) != op.ID) {
			return ErrStaleObservation
		}
		if event.Seq != op.EventSeq+1 {
			// Sequence gap or replay: tell the worker exactly which seq the
			// control plane expects next.
			return &SequenceConflictError{ExpectedNextSeq: op.EventSeq + 1}
		}
		if op.LastObservedAt != nil && event.CollectedAt.Before(*op.LastObservedAt) {
			return ErrStaleObservation
		}
		if event.DeploymentUID != "" {
			if op.DeploymentUID != "" && op.DeploymentUID != event.DeploymentUID {
				return authorization.ErrConflict
			}
			op.DeploymentUID = event.DeploymentUID
		}
		op.EventSeq = event.Seq
		op.LastEventHash = hash
		op.LastObservedAt = &event.CollectedAt
		state.LastObservedAt = &event.CollectedAt
		state.ObservedGeneration = event.Generation
		// Replica observations follow the event: the ready count tracks the
		// worker's report, a proven stop zeroes both counts, and an OBSERVED
		// event re-anchors the desired count to the frozen release.
		if event.Kind == "STOPPED" {
			state.DesiredReplicas = 0
			state.ReadyReplicas = 0
		} else {
			state.ReadyReplicas = event.ReadyReplicas
			if event.Kind == "OBSERVED" {
				state.DesiredReplicas = runtimeconfig.EffectiveReplicas(release.Replicas)
			}
		}
		if monitoring {
			// 历史发布结果保持 SUCCEEDED，后续失联或不健康仅更新运行观察事实。
			ready := observationReady(event, release)
			switch {
			case event.Kind == "LOST":
				state.ObservedState = Unknown
			case op.Action == Stop:
				deploymentUIDOK := event.DeploymentUID != "" || state.ServingReleaseID == nil
				if release.PlacementSnapshot.RuntimeType == runtimeconfig.TypeCronJob {
					if event.Kind == "STOPPED" && event.CorrectGeneration && deploymentUIDOK && event.CronObservation != nil && event.CronObservation.Suspended && event.Replicas == 0 && event.ReadyReplicas == 0 {
						state.ObservedState = Stopped
					} else {
						state.ObservedState = Unknown
					}
				} else if event.Kind == "STOPPED" && event.CorrectGeneration && deploymentUIDOK && event.Replicas == 0 && event.ReadyReplicas == 0 && event.OldPodsGone {
					state.ObservedState = Stopped
				} else {
					state.ObservedState = Unknown
				}
			case !ready:
				state.ObservedState = "UNHEALTHY"
			default:
				// All runtime types (HTTP, TCP, WORKER) converge on ready
				// Kubernetes observation evidence without waiting for a
				// control-plane public HTTPS probe.
				serve(&state, &op)
			}
			if err = tx.Save(&op).Error; err != nil {
				return err
			}
			if err = tx.Save(&state).Error; err != nil {
				return err
			}
			if err := captureEvent(); err != nil {
				return err
			}
			ack = Ack{Seq: event.Seq, State: op.State}
			return nil
		}
		hookFailed := false
		if event.HookPhase != "" && event.Kind != "LOST" && event.Kind != "STOPPED" {
			if op.Action != Deploy {
				return authorization.ErrConflict
			}
			switch event.HookPhase {
			case HookPhasePrepared:
				if event.HookJobUID == "" {
					return authorization.ErrInvalid
				}
				if op.HookState != HookStateNone {
					if op.HookState == HookStateArmed && op.HookJobUID == event.HookJobUID {
						break
					}
					return authorization.ErrConflict
				}
				op.HookState = HookStateArmed
				op.HookJobUID = event.HookJobUID
				op.State = Applying
				if err = tx.Save(&op).Error; err != nil {
					return err
				}
				if err = tx.Model(&op).Update("next_dispatch_at", gorm.Expr("NOW()")).Error; err != nil {
					return err
				}
				if err = tx.Save(&state).Error; err != nil {
					return err
				}
				if err := captureEvent(); err != nil {
					return err
				}
				ack = Ack{Seq: event.Seq, State: op.State}
				return nil
			case HookPhaseRunning:
				if event.HookJobUID == "" || op.HookJobUID != event.HookJobUID || (op.HookState != HookStateArmed && op.HookState != HookStateRunning) {
					return authorization.ErrConflict
				}
				op.HookState = HookStateRunning
				op.State = Applying
				if err = tx.Save(&op).Error; err != nil {
					return err
				}
				if err = tx.Save(&state).Error; err != nil {
					return err
				}
				if err := captureEvent(); err != nil {
					return err
				}
				ack = Ack{Seq: event.Seq, State: op.State}
				return nil
			case HookPhaseSucceeded:
				if event.HookJobUID == "" || op.HookJobUID != event.HookJobUID || (op.HookState != HookStateArmed && op.HookState != HookStateRunning && op.HookState != HookStateSucceeded) {
					return authorization.ErrConflict
				}
				op.HookState = HookStateSucceeded
				op.State = Applying
				if err = tx.Save(&op).Error; err != nil {
					return err
				}
				if err = tx.Save(&state).Error; err != nil {
					return err
				}
				if err := captureEvent(); err != nil {
					return err
				}
				ack = Ack{Seq: event.Seq, State: op.State}
				return nil
			case HookPhaseFailed:
				if op.HookJobUID != "" && event.HookJobUID != "" && event.HookJobUID != op.HookJobUID {
					return authorization.ErrConflict
				}
				hookFailed = true
			}
		}
		switch event.Kind {
		case "LOST":
			notifyLost := op.State != Reconciling
			op.State = Reconciling
			state.ObservedState = Unknown
			if notifyLost {
				if err = notification.EnqueueInTx(tx, notification.Event{
					EventType:     notification.EventDeployFailed,
					WorkspaceID:   op.WorkspaceID,
					ApplicationID: op.ApplicationID,
					ClusterID:     release.PlacementSnapshot.ClusterID,
					DedupKey:      "deploy:" + op.ID + ":LOST",
					Title:         "部署失联",
					Summary:       fmt.Sprintf("部署操作 %s 丢失目标工作负载", op.ID),
					Fields: map[string]string{
						"operation_id":    op.ID,
						"release_id":      op.ReleaseID,
						"deployment_name": op.DeploymentName,
						"action":          op.Action,
						"state":           "LOST",
					},
				}); err != nil {
					return err
				}
			}
		case "FAILED":
			op.ErrorCode = event.ErrorCode
			if isHookErrorCode(op.ErrorCode) {
				hookFailed = true
			}
			if op.ErrorCode == "" {
				if hookFailed {
					op.ErrorCode = HookErrorCodeFailed
				} else {
					op.ErrorCode = "DEPLOYMENT_FAILED"
				}
			}
			if hookFailed {
				if op.HookJobUID != "" && event.HookJobUID != "" && event.HookJobUID != op.HookJobUID {
					return authorization.ErrConflict
				}
				if op.HookJobUID == "" && event.HookJobUID != "" {
					op.HookJobUID = event.HookJobUID
				}
				if op.HookJobUID != "" {
					op.HookState = HookStateFailed
				}
			}
			if err = finish(tx, &state, &op, Failed); err != nil {
				return err
			}
			// 历史服务版本不被失败发布覆盖；当前健康证据不充分，显示 UNKNOWN。
			state.ObservedState = "UNHEALTHY"
			if state.ServingReleaseID != nil {
				state.ObservedState = Unknown
			}
		case "STOPPED":
			deploymentUIDOK := event.DeploymentUID != "" || state.ServingReleaseID == nil
			if release.PlacementSnapshot.RuntimeType == runtimeconfig.TypeCronJob {
				if op.Action != Stop || state.DesiredState != "STOP" || !event.CorrectGeneration || !deploymentUIDOK || event.CronObservation == nil || !event.CronObservation.Suspended || event.Replicas != 0 || event.ReadyReplicas != 0 {
					return invalid("定时任务停止缺少暂停证据")
				}
			} else if op.Action != Stop || state.DesiredState != "STOP" || !event.CorrectGeneration || !deploymentUIDOK || event.Replicas != 0 || event.ReadyReplicas != 0 || !event.OldPodsGone {
				return invalid("停止缺少副本归零或旧实例退出证据")
			}
			state.ObservedState = Stopped
			if err = finish(tx, &state, &op, Succeeded); err != nil {
				return err
			}
		default:
			if hookFailed {
				op.ErrorCode = event.ErrorCode
				if op.ErrorCode == "" {
					op.ErrorCode = HookErrorCodeFailed
				}
				if op.HookJobUID == "" && event.HookJobUID != "" {
					op.HookJobUID = event.HookJobUID
				}
				if op.HookJobUID != "" {
					op.HookState = HookStateFailed
				}
				if err = finish(tx, &state, &op, Failed); err != nil {
					return err
				}
				state.ObservedState = "UNHEALTHY"
				if state.ServingReleaseID != nil {
					state.ObservedState = Unknown
				}
				break
			}
			if op.Action == Stop {
				op.State = Applying
				state.ObservedState = "STOPPING"
				break
			}
			ready := observationReady(event, release)
			if ready {
				serve(&state, &op)
				if err = finish(tx, &state, &op, Succeeded); err != nil {
					return err
				}
			} else {
				op.State = WaitingReady
			}
		}
		if err = tx.Save(&op).Error; err != nil {
			return err
		}
		if err = tx.Save(&state).Error; err != nil {
			return err
		}
		if (event.Kind == "FAILED" || hookFailed) && !hookFailed && !isHookErrorCode(op.ErrorCode) && release.AutoRecoveryEnabled && release.PreviousServingID != nil && (op.Action == Deploy || op.Action == Rollback) {
			if err = tx.SavePoint("auto_recovery").Error; err != nil {
				return err
			}
			recoveryState := state
			if err = s.scheduleRecovery(tx, &recoveryState, op, release); err != nil {
				if rollbackErr := tx.RollbackTo("auto_recovery").Error; rollbackErr != nil {
					return rollbackErr
				}
				const errorClass = "enqueue_failed"
				zap.L().Warn("auto recovery enqueue failed", zap.String("workspace_id", op.WorkspaceID), zap.String("application_id", op.ApplicationID), zap.String("operation_id", op.ID), zap.String("release_id", release.ID), zap.String("error_class", errorClass))
				if auditErr := audit.RecordWithResult(tx, op.CreatedBy, "deployment.recovery.failed", "deployment_operation", op.ID, "FAILED", &op.WorkspaceID, &op.ApplicationID, map[string]any{"source_release_id": release.ID, "error_class": errorClass}); auditErr != nil {
					return auditErr
				}
			} else {
				state = recoveryState
			}
		}
		if err := captureEvent(); err != nil {
			return err
		}
		ack = Ack{Seq: event.Seq, State: op.State}
		return nil
	})
	if err != nil {
		return ack, err
	}
	if emitCaptured {
		// Post-commit stream write: a failure returns ErrPostCommitLogWrite so
		// the worker keeps the entry pending and retries the exact same seq; the
		// state facts above are already committed and the idempotent duplicate
		// replay re-emits the same entry (key-idempotent upsert) to repair the
		// stream. Metrics-only deployments (victoria.ErrNotConfigured) return
		// the committed ack cleanly.
		if err := s.logs.WriteEvent(ctx, pendingEvent); err != nil && !errors.Is(err, victoria.ErrNotConfigured) {
			return ack, fmt.Errorf("%w: %v", ErrPostCommitLogWrite, err)
		}
	}
	return ack, nil
}

// FailOversizeDispatch terminates an active operation whose materialized
// dispatch envelope exceeded the worker stream message limit so it never
// loops every dispatch interval blocking the slot. It intentionally does not
// schedule auto-recovery.
func (s *Service) FailOversizeDispatch(ctx context.Context, worker WorkerIdentity, opID string, generation int64) error {
	if !store.ValidID(opID) || generation < 1 {
		return authorization.ErrInvalid
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := authenticateWorker(tx, worker); err != nil {
			return err
		}
		var target operationRecord
		if err := tx.Select("id", "workspace_id", "application_id").First(&target, "id = ?", opID).Error; err != nil {
			return missing(err)
		}
		if err := lockApplication(tx, target.WorkspaceID, target.ApplicationID); err != nil {
			return err
		}
		var op operationRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&op, "id = ? AND workspace_id = ? AND application_id = ?", opID, target.WorkspaceID, target.ApplicationID).Error; err != nil {
			return missing(err)
		}
		if op.Generation != generation || !slices.Contains(model.ActiveDeploymentStates(), op.State) {
			return nil
		}
		state, found, err := readStateByDeploymentID(tx, op.WorkspaceID, op.ApplicationID, op.DeploymentID)
		if err != nil {
			return err
		}
		if !found || state.DeploymentID != op.DeploymentID || state.Generation != generation || text(state.ActiveOperationID) != op.ID {
			return nil
		}
		release, err := readRelease(tx, op.WorkspaceID, op.ApplicationID, op.ReleaseID)
		if err != nil {
			return err
		}
		if release.PlacementSnapshot.ClusterID != worker.ClusterID || release.PlacementSnapshot.WorkerID != worker.WorkerID {
			return authorization.ErrDenied
		}
		var cluster clusterRecord
		if err := tx.First(&cluster, "id = ?", worker.ClusterID).Error; err != nil {
			return err
		}
		if cluster.ClusterUID != release.PlacementSnapshot.ClusterUID {
			return authorization.ErrDenied
		}
		op.ErrorCode = "DISPATCH_PAYLOAD_TOO_LARGE"
		if err := finishWithAudit(tx, &state, &op, Failed, "FAILED", map[string]any{
			"error_code": op.ErrorCode,
			"release_id": op.ReleaseID,
		}); err != nil {
			return err
		}
		state.ObservedState = "UNHEALTHY"
		if state.ServingReleaseID != nil {
			state.ObservedState = Unknown
		}
		return tx.Save(&state).Error
	})
}

// observationReady requires Kubernetes evidence plus ServiceEndpoints for
// HTTP and TCP deployments: both back a Kubernetes Service whose endpoints
// must exist. Only WORKER (no Service) skips the endpoint check. The replica
// evidence must match the frozen release's replica count (0 normalizes to 1).
func isHookErrorCode(code string) bool {
	return code == HookErrorCodeFailed || code == HookErrorCodeTimeout || code == HookErrorCodeOutcomeUnknown
}

func observationReady(event Observation, release releaseRecord) bool {
	if release.PlacementSnapshot.RuntimeType == runtimeconfig.TypeCronJob {
		return event.Kind == "OBSERVED" && event.CorrectGeneration && event.DeploymentUID != "" && imageDigestObserved(event, release) && event.CronObservation != nil
	}
	want := runtimeconfig.EffectiveReplicas(release.Replicas)
	ready := event.Kind == "OBSERVED" && event.CorrectGeneration && event.DeploymentUID != "" && event.PodUID != "" && imageDigestObserved(event, release) && event.Replicas == want && event.ReadyReplicas == want && event.OldPodsGone
	if release.PlacementSnapshot.RuntimeType != runtimeconfig.TypeWorker {
		ready = ready && event.ServiceEndpoints
	}
	return ready
}

// imageDigestObserved 校验观察摘要与冻结发布一致：构建产物发布要求摘要完全一致；
// 直接镜像发布（image_ref 且未携带摘要）预先无法钉住摘要——引用由集群侧解析，
// 接受任一非空摘要或尚未解析出 imageID 的空值，部署仍能收敛到成功；
// 摘要钉住的直接镜像发布仍要求摘要精确一致。
func imageDigestObserved(event Observation, release releaseRecord) bool {
	if release.ImageRef != "" && release.Digest == "" {
		return true
	}
	return event.Digest == release.Digest
}

// convergeTLS 汇总发布全部域名的当前 TLS 绑定：同一非空 Secret 返回 HTTPS 事实，
// 任一域名未绑定或绑定不一致（含声明行缺失——发布受理时 claimDomains 必然落库，
// 缺失只能是数据异常）都返回 nil。
func convergeTLS(tx *gorm.DB, domains []string) (*DispatchTLS, error) {
	if len(domains) == 0 {
		return nil, nil
	}
	var claims []domainRecord
	if err := tx.Where("domain IN ?", domains).Find(&claims).Error; err != nil {
		return nil, err
	}
	if len(claims) != len(domains) {
		return nil, nil
	}
	secret := ""
	for _, claim := range claims {
		if claim.TLSSecretName == "" {
			return nil, nil
		}
		if secret == "" {
			secret = claim.TLSSecretName
		} else if secret != claim.TLSSecretName {
			return nil, nil
		}
	}
	return &DispatchTLS{HTTPS: true, SecretName: secret}, nil
}

func serve(state *stateRecord, op *operationRecord) {
	state.ServingReleaseID = &op.ReleaseID
	state.ServingGeneration = op.Generation
	state.ObservedState = "RUNNING"
}
func finish(tx *gorm.DB, state *stateRecord, op *operationRecord, result string) error {
	return finishWithAudit(tx, state, op, result, "SUCCESS", nil)
}

func finishWithAudit(tx *gorm.DB, state *stateRecord, op *operationRecord, result, auditResult string, metadata map[string]any) error {
	wasActive := slices.Contains(model.ActiveDeploymentStates(), op.State)
	now := time.Now().UTC()
	op.State = result
	op.FinishedAt = &now
	state.ActiveOperationID = nil
	if err := tx.Save(op).Error; err != nil {
		return err
	}
	if wasActive {
		switch {
		case result == Succeeded && (op.Action == Deploy || op.Action == Rollback || op.Action == Promote):
			if err := notification.EnqueueInTx(tx, notification.Event{
				EventType:     notification.EventDeploySucceeded,
				WorkspaceID:   op.WorkspaceID,
				ApplicationID: op.ApplicationID,
				DedupKey:      "deploy:" + op.ID + ":" + Succeeded,
				Title:         "部署成功",
				Summary:       fmt.Sprintf("部署操作 %s 已成功收敛", op.ID),
				Fields: map[string]string{
					"operation_id":    op.ID,
					"release_id":      op.ReleaseID,
					"deployment_name": op.DeploymentName,
					"action":          op.Action,
					"state":           Succeeded,
				},
			}); err != nil {
				return err
			}
		case result == Failed:
			fields := map[string]string{
				"operation_id":    op.ID,
				"release_id":      op.ReleaseID,
				"deployment_name": op.DeploymentName,
				"action":          op.Action,
				"state":           Failed,
			}
			if op.ErrorCode != "" {
				fields["error_code"] = op.ErrorCode
			}
			if err := notification.EnqueueInTx(tx, notification.Event{
				EventType:     notification.EventDeployFailed,
				WorkspaceID:   op.WorkspaceID,
				ApplicationID: op.ApplicationID,
				DedupKey:      "deploy:" + op.ID + ":" + Failed,
				Title:         "部署失败",
				Summary:       fmt.Sprintf("部署操作 %s 执行失败", op.ID),
				Fields:        fields,
			}); err != nil {
				return err
			}
		}
	}
	return audit.RecordWithResult(tx, op.CreatedBy, "application.deployment."+stringLower(result), "deployment_operation", op.ID, auditResult, &op.WorkspaceID, &op.ApplicationID, metadata)
}
func stringLower(value string) string {
	switch value {
	case Succeeded:
		return "succeeded"
	case Failed:
		return "failed"
	}
	return "changed"
}

// scheduleRecovery 只入队一次恢复意图，仍由 ClaimPending 的不可变配置和外部 verifier 受理检查保护。
// 自动恢复不制造新业务授权；动作继承已受理操作的审计 actor，最多一层，不形成无限循环。
func (s *Service) scheduleRecovery(tx *gorm.DB, state *stateRecord, failed operationRecord, release releaseRecord) error {
	previous, err := readRelease(tx, release.WorkspaceID, release.ApplicationID, text(release.PreviousServingID))
	if err != nil {
		return err
	}
	recovery := previous
	recovery.ID = ""
	recovery.CreatedAt = time.Time{}
	recovery.Source = Recovery
	recovery.RollbackOf = &previous.ID
	recovery.PreviousServingID = state.ServingReleaseID
	recovery.AutoRecoveryEnabled = false
	recovery.CreatedBy = failed.CreatedBy
	if err = tx.Create(&recovery).Error; err != nil {
		return err
	}
	if s.frozenConfigs != nil {
		copier, ok := s.frozenConfigs.(FrozenEnvCopier)
		if !ok {
			return fmt.Errorf("frozen config service cannot copy release environment")
		}
		if err = copier.CopyFrozenReleaseEnv(tx, previous.ID, recovery.ID); err != nil {
			return err
		}
	} else {
		material, err := s.materializeForSlot(tx, recovery.WorkspaceID, recovery.ApplicationID, recovery.EnvironmentID, recovery.DeploymentName, recovery.RuntimeConfigRevision)
		if err != nil {
			return err
		}
		material.View.Domains = append([]string{}, recovery.Domains...)
		if err = runtimeconfig.ValidateMaterialized(material); err != nil {
			return invalid(err.Error())
		}
	}
	idempAction := idempotencyAction(Recovery, recovery.DeploymentID)
	op, err := newOperation(tx, state, recovery, failed.CreatedBy, Recovery, idempAction, "recovery:"+failed.ID, fingerprint([]string{Recovery, failed.ID}), &failed.ID)
	if err != nil {
		return err
	}
	return audit.Record(tx, failed.CreatedBy, "application.deployment.recovery", "deployment_operation", op.ID, &op.WorkspaceID, &op.ApplicationID)
}

// MarkStale 只把过期观察置为 UNKNOWN，不伪造停止或成功，不删除待收敛操作。
func (s *Service) MarkStale(ctx context.Context, cutoff time.Time) error {
	if cutoff.After(time.Now().Add(-30 * time.Second)) {
		return fmt.Errorf("%w: 陈旧阈值过短", authorization.ErrInvalid)
	}
	// 'UNKNOWN' 同样排除：已是 UNKNOWN 的行不随 30s 巡检被一遍遍改写，谓词与
	// idx_runtime_states_stale 部分索引完全对齐。
	return s.db.WithContext(ctx).Model(&stateRecord{}).Where("last_observed_at < ? AND observed_state NOT IN ('STOPPED','NOT_DEPLOYED','UNKNOWN')", cutoff).Update("observed_state", Unknown).Error
}
