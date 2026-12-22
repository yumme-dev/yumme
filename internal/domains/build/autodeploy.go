package build

import (
	"context"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"gorm.io/gorm"
)

// 本文件是构建域提供给部署域的产物事实：已验证产物定位与自动发布候选。
// 这些是构建域自身事实的导出视图（只读，不承载任何可写语义），部署域经
// 消费方接口依赖（deployment.BuildFacts），直接查询 builds 行上的产物列；
// 30 表基线没有独立的 build_artifacts 表。

// VerifiedArtifact 是已验证产物定位：构建 SUCCEEDED 且产物 VERIFIED 的
// 仓库坐标，部署域据此受理发布并执行镜像核验。ID 是所属构建的 builds.id。
type VerifiedArtifact struct {
	ID            string
	WorkspaceID   string
	ApplicationID string
	RegistryID    string
	Repository    string
	Digest        string
	Platform      string
}

// AutoDeployCandidate 是一条自动发布候选：auto_deploy 构建已成功且产物
// VERIFIED，携带构建时冻结的发布期望；候选是否已有发布由部署域按自身
// 事实过滤，本视图不做该判定。
type AutoDeployCandidate struct {
	BuildID                   string
	WorkspaceID               string
	ApplicationID             string
	ActorID                   string
	ActorAuthVersion          int64
	RuntimeConfigRevision     int64
	ExpectedServingRelease    string
	ExpectedRuntimeGeneration *int64
	Artifact                  VerifiedArtifact
}

// AutoDeployCandidates 返回最多 limit 条自动发布候选（auto_deploy=TRUE、未被
// 消费、构建 SUCCEEDED、产物 VERIFIED 且 verified_at 非空），按 (created_at, id)
// 升序；调用方传入自己的 ctx，查询不经授权（调用方为控制面后台循环或装配方）。
// 已消费的候选由 MarkAutoDeployHandled 置位 auto_deploy_handled 后不再返回，
// 避免成功发布被反复重复受理（64 条上限下的发布饥饿）。
func (s *Service) AutoDeployCandidates(ctx context.Context, limit int) ([]AutoDeployCandidate, error) {
	if limit < 1 {
		return nil, authorization.ErrInvalid
	}
	var rows []struct {
		BuildID                   string `gorm:"column:build_id"`
		WorkspaceID               string
		ApplicationID             string
		ActorID                   string
		ActorAuthVersion          int64  `gorm:"column:actor_auth_version"`
		RuntimeConfigRevision     int64  `gorm:"column:runtime_config_revision"`
		ExpectedServingRelease    string `gorm:"column:expected_serving_release"`
		ExpectedRuntimeGeneration *int64 `gorm:"column:expected_runtime_generation"`
		RegistryID                string `gorm:"column:registry_id"`
		Repository                string
		Digest                    string
		Platform                  string
	}
	err := s.db.WithContext(ctx).Table("builds").
		Select("id AS build_id, workspace_id, application_id, actor_id, actor_auth_version, runtime_config_revision, expected_serving_release, expected_runtime_generation, registry_id, repository, artifact_digest AS digest, platform").
		Where("auto_deploy = TRUE AND auto_deploy_handled = FALSE AND state = ? AND artifact_state = 'VERIFIED' AND artifact_verified_at IS NOT NULL", Succeeded).
		Order("created_at, id").
		Limit(limit).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]AutoDeployCandidate, 0, len(rows))
	for _, row := range rows {
		out = append(out, AutoDeployCandidate{
			BuildID:                   row.BuildID,
			WorkspaceID:               row.WorkspaceID,
			ApplicationID:             row.ApplicationID,
			ActorID:                   row.ActorID,
			ActorAuthVersion:          row.ActorAuthVersion,
			RuntimeConfigRevision:     row.RuntimeConfigRevision,
			ExpectedServingRelease:    row.ExpectedServingRelease,
			ExpectedRuntimeGeneration: row.ExpectedRuntimeGeneration,
			Artifact: VerifiedArtifact{
				ID:            row.BuildID,
				WorkspaceID:   row.WorkspaceID,
				ApplicationID: row.ApplicationID,
				RegistryID:    row.RegistryID,
				Repository:    row.Repository,
				Digest:        row.Digest,
				Platform:      row.Platform,
			},
		})
	}
	return out, nil
}

// VerifiedArtifact 读取单个已验证产物：要求产物 VERIFIED 且所属构建
// SUCCEEDED，条件与发布受理一致；buildID 即 builds.id，调用方传入自己的
// 事务，由其负责授权。
func (s *Service) VerifiedArtifact(tx *gorm.DB, workspaceID, applicationID, buildID string) (VerifiedArtifact, error) {
	var row struct {
		ID            string `gorm:"column:id"`
		WorkspaceID   string
		ApplicationID string
		RegistryID    string `gorm:"column:registry_id"`
		Repository    string
		Digest        string
		Platform      string
	}
	err := tx.Table("builds").
		Select("id, workspace_id, application_id, registry_id, repository, artifact_digest AS digest, platform").
		Where("workspace_id = ? AND application_id = ? AND id = ? AND state = ? AND artifact_state = 'VERIFIED' AND artifact_verified_at IS NOT NULL", workspaceID, applicationID, buildID, Succeeded).
		Take(&row).Error
	if err != nil {
		return VerifiedArtifact{}, missing(err)
	}
	return VerifiedArtifact{
		ID:            row.ID,
		WorkspaceID:   row.WorkspaceID,
		ApplicationID: row.ApplicationID,
		RegistryID:    row.RegistryID,
		Repository:    row.Repository,
		Digest:        row.Digest,
		Platform:      row.Platform,
	}, nil
}

// MarkAutoDeployHandled flags one auto-deploy build as consumed so
// AutoDeployCandidates stops returning it, preventing successful publishes
// from being re-accepted forever and starving newer candidates under the
// scan limit. auto_deploy itself stays untouched so build history preserves
// whether auto-deploy was requested. Runs outside any authorization
// transaction: the caller is the control-plane auto-deploy loop, which
// already resolved the candidate from build facts.
func (s *Service) MarkAutoDeployHandled(ctx context.Context, buildID string) error {
	result := s.db.WithContext(ctx).Model(&buildRecord{}).
		Where("id = ?", buildID).
		Update("auto_deploy_handled", true)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return missing(gorm.ErrRecordNotFound)
	}
	return nil
}
