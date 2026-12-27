package build

import (
	"context"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
)

// VerifiedArtifact 是已验证产物定位：构建 SUCCEEDED 且产物 VERIFIED 的
// 仓库坐标，部署域据此受理发布并执行镜像核验。ID 是所属构建的 builds.id。
type VerifiedArtifact struct {
	ID            string
	WorkspaceID   string
	ApplicationID string
	RegistryID    string
	Repository    string
	Tag           string
	GitBranch     string
	GitCommitSHA  string
	Digest        string
	Platform      string
}

// AutoDeployCandidate carries the verified artifact and its frozen destination.
type AutoDeployCandidate struct {
	BuildID                   string
	WorkspaceID               string
	ApplicationID             string
	ActorID                   string
	ActorAuthVersion          int64
	DeploymentID              string
	RuntimeConfigRevision     int64
	ExpectedServingRelease    string
	ExpectedRuntimeGeneration *int64
	Artifact                  VerifiedArtifact
}

// AutoDeployCandidates lists unconsumed verified builds with a pinned runtime revision.
func (s *Service) AutoDeployCandidates(ctx context.Context, limit int) ([]AutoDeployCandidate, error) {
	if limit < 1 {
		return nil, authorization.ErrInvalid
	}
	var rows []struct {
		BuildID                   string `gorm:"column:build_id"`
		WorkspaceID               string
		ApplicationID             string
		ActorID                   string
		ActorAuthVersion          int64 `gorm:"column:actor_auth_version"`
		DeploymentID              string
		RuntimeConfigRevision     int64  `gorm:"column:runtime_config_revision"`
		ExpectedServingRelease    string `gorm:"column:expected_serving_release"`
		ExpectedRuntimeGeneration *int64 `gorm:"column:expected_runtime_generation"`
		RegistryID                string `gorm:"column:registry_id"`
		Repository                string
		GitBranch                 string `gorm:"column:git_branch"`
		GitCommitSHA              string `gorm:"column:git_commit_sha"`
		Digest                    string
		Platform                  string
	}
	err := s.db.WithContext(ctx).Table("builds").
		Select("id AS build_id, workspace_id, application_id, deployment_id, actor_id, actor_auth_version, runtime_config_revision, expected_serving_release, expected_runtime_generation, registry_id, repository, git_branch, git_commit_sha, artifact_digest AS digest, platform").
		Where("runtime_config_revision IS NOT NULL AND auto_deploy_handled = FALSE AND state = ? AND artifact_state = 'VERIFIED' AND artifact_verified_at IS NOT NULL", Succeeded).
		Order("created_at, id").
		Limit(limit).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]AutoDeployCandidate, 0, len(rows))
	for _, row := range rows {
		out = append(out, AutoDeployCandidate{
			BuildID:          row.BuildID,
			WorkspaceID:      row.WorkspaceID,
			ApplicationID:    row.ApplicationID,
			ActorID:          row.ActorID,
			ActorAuthVersion: row.ActorAuthVersion,
			DeploymentID:     row.DeploymentID, RuntimeConfigRevision: row.RuntimeConfigRevision,
			ExpectedServingRelease:    row.ExpectedServingRelease,
			ExpectedRuntimeGeneration: row.ExpectedRuntimeGeneration,
			Artifact: VerifiedArtifact{
				ID:            row.BuildID,
				WorkspaceID:   row.WorkspaceID,
				ApplicationID: row.ApplicationID,
				RegistryID:    row.RegistryID,
				Repository:    row.Repository,
				Tag:           naming.ArtifactTag(row.BuildID, row.GitBranch, row.GitCommitSHA),
				GitBranch:     row.GitBranch,
				GitCommitSHA:  row.GitCommitSHA,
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
		GitBranch     string `gorm:"column:git_branch"`
		GitCommitSHA  string `gorm:"column:git_commit_sha"`
		Digest        string
		Platform      string
	}
	err := tx.Table("builds").
		Select("id, workspace_id, application_id, registry_id, repository, git_branch, git_commit_sha, artifact_digest AS digest, platform").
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
		Tag:           naming.ArtifactTag(row.ID, row.GitBranch, row.GitCommitSHA),
		GitBranch:     row.GitBranch,
		GitCommitSHA:  row.GitCommitSHA,
		Digest:        row.Digest,
		Platform:      row.Platform,
	}, nil
}

// MarkAutoDeployHandled ends retries without erasing the original request.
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
