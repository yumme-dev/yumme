package deployment

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

const (
	// autoDeployOverfetch 是候选超取倍数：按创建时间多取数倍候选后在部署域
	// 过滤「已发布 + 退避中」，避免最老的暂态失败候选占满处理名额、饿死后续
	// 有效构建（永久失效候选已被关停，不再进入扫描）。
	autoDeployOverfetch = 4
	// publishRetryBackoff 是仓库暂不可用的内存退避窗口：失败候选在窗口内跳过
	// 扫描处理，不重复访问仓库；重启即清零重新重试，幂等无害。配置 Redis 时
	// 同一窗口改写为共享键 TTL，多副本互见。
	publishRetryBackoff = time.Minute
	// redisBackoffTimeout bounds every Redis round-trip of the backoff paths:
	// these checks sit inside background scans and must never stall them; on
	// timeout the caller falls back to the in-process maps.
	redisBackoffTimeout = 2 * time.Second
)

// publishBackoffKey is the shared Redis key marking one build as inside its
// publish retry backoff window; any replica's scan skips it until the TTL
// expires or a successful publish clears the key.
func publishBackoffKey(buildID string) string {
	return "yumme:deploy:publish-backoff:" + buildID
}

// AutoPublish submits verified artifacts to the deployments pinned at acceptance.
func (s *Service) AutoPublish(ctx context.Context, limit int) (int, error) {
	if limit < 1 || limit > 100 {
		return 0, authorization.ErrInvalid
	}
	candidates, err := s.autoPublishCandidates(ctx, limit)
	if err != nil {
		return 0, err
	}
	published := 0
	var failures []error
	for _, candidate := range candidates {
		done, err := s.autoPublishBuild(ctx, candidate)
		if err != nil {
			failures = append(failures, fmt.Errorf("build %s: %w", candidate.BuildID, err))
			continue
		}
		if done {
			// 成功发布后才清除退避；跳过（含刚写入的暂态退避）必须保留窗口。
			s.clearPublishBackoff(candidate.BuildID)
			published++
		}
	}
	return published, errors.Join(failures...)
}

// autoPublishCandidates 取部署域视角下的待处理候选：构建域提供「已验证」的原始
// 候选（超取），部署域按自身发布事实过滤已发布产物，再按内存退避过滤暂态失败
// 的候选，最后按 limit 截断。
func (s *Service) autoPublishCandidates(ctx context.Context, limit int) ([]build.AutoDeployCandidate, error) {
	fetched, err := s.builds.AutoDeployCandidates(ctx, limit*autoDeployOverfetch)
	if err != nil {
		return nil, err
	}
	if len(fetched) == 0 {
		return nil, nil
	}
	artifacts := make([]string, 0, len(fetched))
	for _, candidate := range fetched {
		artifacts = append(artifacts, candidate.Artifact.ID)
	}
	type publication struct{ BuildID, DeploymentID string }
	var released []publication
	if err := s.db.WithContext(ctx).Table("application_releases").Select("DISTINCT build_id, deployment_id").Where("build_id IN ?", artifacts).Scan(&released).Error; err != nil {
		return nil, err
	}
	publishedArtifacts := make(map[publication]bool, len(released))
	for _, row := range released {
		publishedArtifacts[row] = true
	}
	out := make([]build.AutoDeployCandidate, 0, limit)
	for _, candidate := range fetched {
		if publishedArtifacts[publication{candidate.Artifact.ID, candidate.DeploymentID}] {
			// Already published through any path: flag the build consumed
			// (best-effort) so it leaves the scan permanently instead of
			// filling every fetch window and starving newer candidates.
			_ = s.builds.MarkAutoDeployHandled(ctx, candidate.BuildID)
			continue
		}
		if s.publishDeferred(candidate.BuildID) {
			continue
		}
		out = append(out, candidate)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// autoPublishBuild 受理单个候选。返回 (是否新发布, 错误)；跳过情形返回 (false, nil) 并已审计。
func (s *Service) autoPublishBuild(ctx context.Context, candidate build.AutoDeployCandidate) (bool, error) {

	if candidate.RuntimeConfigRevision < 1 {
		return false, s.auditAutoDeploySkip(ctx, candidate, "missing_runtime_config")
	}
	key := "autodeploy:" + candidate.BuildID
	// 以下预读只用于构造期望条件和具体跳过原因；create 会在自己的事务内重验全部条件。
	db := s.db.WithContext(ctx)
	var target struct{ EnvironmentID, Slug string }
	if err := db.Table("application_deployments").Select("environment_id,slug").Where("workspace_id = ? AND application_id = ? AND id = ?", candidate.WorkspaceID, candidate.ApplicationID, candidate.DeploymentID).Take(&target).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, s.auditAutoDeploySkip(ctx, candidate, "missing_deployment")
		}
		return false, err
	}
	defaultEnv, err := resolveEnvironment(db, target.EnvironmentID)
	if err != nil {
		return false, err
	}
	state, err := readState(db, candidate.WorkspaceID, candidate.ApplicationID, defaultEnv.ID, target.Slug)
	if err != nil {
		return false, err
	}
	if candidate.ExpectedRuntimeGeneration != nil && state.Generation != *candidate.ExpectedRuntimeGeneration {
		return false, s.auditAutoDeploySkip(ctx, candidate, "stale_generation")
	}
	// 构建提交时锁定的 serving 期望与当前不一致说明期间发生过其他发布/回滚，跳过而不是误回滚。
	if text(state.ServingReleaseID) != candidate.ExpectedServingRelease {
		return false, s.auditAutoDeploySkip(ctx, candidate, "serving_mismatch")
	}
	revision, _, err := s.latestConfigRevision(db, candidate.WorkspaceID, candidate.ApplicationID, defaultEnv.ID, target.Slug)
	if err != nil {
		return false, err
	}
	// 受理路径只允许部署最新已确认配置；构建冻结的版本已被新保存的配置取代时跳过。
	if revision != candidate.RuntimeConfigRevision {
		return false, s.auditAutoDeploySkip(ctx, candidate, "stale_config")
	}
	policyRevision := defaultEnv.Revision
	// actor 使用构建提交者身份（含构建时冻结的 AuthVersion）；权限、状态机与凭据校验全部复用 create 路径。
	principal := authorization.Principal{UserID: candidate.ActorID, AuthVersion: candidate.ActorAuthVersion}
	input := CreateInput{DeploymentID: candidate.DeploymentID, EnvironmentID: target.EnvironmentID, ArtifactID: candidate.Artifact.ID, DeploymentName: target.Slug, RuntimeConfigRevision: candidate.RuntimeConfigRevision, ExpectedPolicyRevision: policyRevision, Expected: Expected{Generation: state.Generation, ServingReleaseID: text(state.ServingReleaseID), ConfigRevision: candidate.RuntimeConfigRevision}, IdempotencyKey: key}
	// Idempotency pre-check through the shared idempotency_keys store with the
	// exact acceptance-time fingerprint: an existing key (same-fingerprint
	// replay or fingerprint-drift conflict) means this build already recorded
	// an auto deploy, so the scan skips it without double counting. Either way
	// the build is flagged consumed (best-effort) so it leaves the scan for
	// good instead of starving newer candidates under the fetch limit.
	hash := deploymentFingerprint(Deploy, input, "")
	if _, found, err := store.LookupIdempotencyKey(db, candidate.WorkspaceID, candidate.ActorID, idempotencyAction(Deploy, candidate.DeploymentID), key, hash); err != nil {
		if errors.Is(err, store.ErrIdempotencyConflict) {
			_ = s.builds.MarkAutoDeployHandled(ctx, candidate.BuildID)
			return false, nil
		}
		return false, err
	} else if found {
		_ = s.builds.MarkAutoDeployHandled(ctx, candidate.BuildID)
		return false, nil
	}
	if _, err = s.create(ctx, principal, candidate.WorkspaceID, candidate.ApplicationID, input, "", Deploy); err != nil {
		reason, expected := autoDeploySkipReason(err)
		if !expected {
			return false, err
		}
		if reason == "verification" {
			// 仓库暂不可用属网络暂态：安排内存退避，不在每个扫描周期重复访问仓库；
			// 窗口过后候选重新参与扫描。
			s.deferPublish(candidate.BuildID)
		}
		return false, s.auditAutoDeploySkip(ctx, candidate, reason)
	}
	// The release+operation now exist: flag the build consumed (best-effort)
	// so the next scan stops returning it — successful publishes must never
	// occupy the candidate window forever.
	_ = s.builds.MarkAutoDeployHandled(ctx, candidate.BuildID)
	return true, nil
}

// autoDeploySkipReason 把受理失败归类为审计后缀；第二返回值为 false 表示不该静默跳过的未知错误。
func autoDeploySkipReason(err error) (string, bool) {
	switch {
	case errors.Is(err, authorization.ErrConflict):
		return "conflict", true
	case errors.Is(err, ErrNotReady):
		return "not_ready", true
	case errors.Is(err, ErrArtifactInvalid):
		return "artifact_invalid", true
	case errors.Is(err, ErrVerification):
		return "verification", true
	case errors.Is(err, authorization.ErrInvalid):
		return "invalid", true
	case errors.Is(err, authorization.ErrUnauthenticated), errors.Is(err, authorization.ErrDenied):
		return "actor_forbidden", true
	case errors.Is(err, authorization.ErrNotFound):
		return "missing", true
	}
	return "", false
}

// A serving mismatch can resolve after a rollback. Superseded generations cannot.
var permanentSkipReasons = map[string]bool{
	"missing_runtime_config": true, "missing_deployment": true,
	"stale_config":     true,
	"stale_generation": true,
	"artifact_invalid": true,
	"actor_forbidden":  true,
	"missing":          true,
	"invalid":          true,
}

// Consume permanent skips with the audit record, preserving frozen build inputs.
func (s *Service) auditAutoDeploySkip(ctx context.Context, candidate build.AutoDeployCandidate, reason string) error {
	action := "application.deployment.autodeploy.skip." + reason
	permanent := permanentSkipReasons[reason]
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var seen int64
		if err := tx.Model(&model.AuditEvent{}).Where("actor_id = ? AND action = ? AND object_id = ?", candidate.ActorID, action, candidate.BuildID).Count(&seen).Error; err != nil {
			return err
		}
		if seen > 0 {
			return nil
		}
		if err := audit.Record(tx, candidate.ActorID, action, "build", candidate.BuildID, &candidate.WorkspaceID, &candidate.ApplicationID); err != nil {
			return err
		}
		if permanent {
			return tx.Table("builds").Where("id = ? AND runtime_config_revision IS NOT NULL", candidate.BuildID).Update("auto_deploy_handled", true).Error
		}
		return nil
	})
	if err == nil && permanent {
		s.clearPublishBackoff(candidate.BuildID)
	}
	return err
}

// publishDeferred 报告候选是否处于暂态退避窗口内；窗口由 deferPublish 写入。
// 配置 Redis 时退避窗口以共享键为准（多副本互见），Redis 短暂不可用时回退
// 本进程映射。检查与写入都先回收过期条目：退避映射不随历史候选无限增长。
func (s *Service) publishDeferred(buildID string) bool {
	if s.redis != nil {
		// 无请求上下文的后台扫描路径：每次探测都以 2 秒上界自建上下文，慢 Redis
		// 不拖垮扫描轮；超时按瞬态错误回退本进程映射。
		redisCtx, cancel := context.WithTimeout(context.Background(), redisBackoffTimeout)
		defer cancel()
		exists, err := s.redis.Exists(redisCtx, publishBackoffKey(buildID)).Result()
		if err == nil {
			return exists > 0
		}
		// Transient Redis error: decide from the in-process map below.
	}
	now := time.Now()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	for key, until := range s.publishBackoff {
		if now.After(until) {
			delete(s.publishBackoff, key)
		}
	}
	next, ok := s.publishBackoff[buildID]
	return ok && now.Before(next)
}

func (s *Service) deferPublish(buildID string) {
	if s.redis != nil {
		// 同上：后台路径无请求上下文，2 秒上界自建，瞬态错误回退本进程映射。
		redisCtx, cancel := context.WithTimeout(context.Background(), redisBackoffTimeout)
		defer cancel()
		err := s.redis.Set(redisCtx, publishBackoffKey(buildID), 1, publishRetryBackoff).Err()
		if err == nil {
			return
		}
		// Transient Redis error: keep the backoff locally instead of losing it.
	}
	now := time.Now()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	for key, until := range s.publishBackoff {
		if now.After(until) {
			delete(s.publishBackoff, key)
		}
	}
	if s.publishBackoff == nil {
		s.publishBackoff = map[string]time.Time{}
	}
	s.publishBackoff[buildID] = now.Add(publishRetryBackoff)
}

func (s *Service) clearPublishBackoff(buildID string) {
	if s.redis != nil {
		// Best-effort delete: a leftover key only extends a backoff window the
		// TTL would end anyway, so losing the delete is harmless.
		redisCtx, cancel := context.WithTimeout(context.Background(), redisBackoffTimeout)
		defer cancel()
		_ = s.redis.Del(redisCtx, publishBackoffKey(buildID)).Err()
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	delete(s.publishBackoff, buildID)
}
