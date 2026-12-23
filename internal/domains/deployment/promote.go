package deployment

import (
	"context"
	"fmt"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// PromoteDeployment performs a zero-rebuild one-click promotion of an immutable
// release from SourceEnvironmentID into TargetEnvironmentID. The source image
// artifact (build_id/registry_id/repository/digest/image_ref/platform) is copied
// verbatim onto a new release in the target environment (source = "PROMOTE")
// combined with the target environment's confirmed runtime configuration,
// cluster placement, domains, and replica count.
func (s *Service) PromoteDeployment(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, input PromoteInput) (DeployResult, error) {
	if err := validateChange(input.Expected, input.IdempotencyKey); err != nil {
		return DeployResult{}, err
	}
	if input.ExpectedPolicyRevision < 0 || input.RuntimeConfigRevision < 0 {
		return DeployResult{}, authorization.ErrInvalid
	}
	if input.RuntimeConfigRevision > 0 && input.Expected.ConfigRevision > 0 && input.RuntimeConfigRevision != input.Expected.ConfigRevision {
		return DeployResult{}, authorization.ErrInvalid
	}

	var (
		result        DeployResult
		duplicate     bool
		snapshot      ArtifactSnapshot
		sourceRelID   string
		resolvedSrcID string
		resolvedTgtID string
		hash          string
	)

	resolveTargetConfigRevision := func(tx *gorm.DB, targetEnvID string) (int64, error) {
		latestRev, confirmed, err := s.latestConfigRevision(tx, workspaceID, applicationID, targetEnvID)
		if err != nil {
			return 0, err
		}
		if input.Expected.ConfigRevision > 0 && latestRev != input.Expected.ConfigRevision {
			return 0, authorization.ErrConflict
		}
		if input.RuntimeConfigRevision > 0 {
			if input.Expected.ConfigRevision == 0 && latestRev != input.RuntimeConfigRevision {
				return 0, authorization.ErrConflict
			}
			return input.RuntimeConfigRevision, nil
		}
		if latestRev < 1 || !confirmed {
			return 0, invalid("目标环境尚未确认运行配置")
		}
		return latestRev, nil
	}

	loadSourceRelease := func(tx *gorm.DB, sourceEnv envSpec) (releaseRecord, error) {
		if input.SourceReleaseID != "" {
			return readReleaseInEnv(tx, workspaceID, applicationID, sourceEnv.ID, input.SourceReleaseID)
		}
		srcState, err := readState(tx, workspaceID, applicationID, sourceEnv.ID)
		if err != nil {
			return releaseRecord{}, err
		}
		if srcState.ServingReleaseID == nil || *srcState.ServingReleaseID == "" {
			return releaseRecord{}, invalid("源环境尚无运行中的发布版本")
		}
		return readReleaseInEnv(tx, workspaceID, applicationID, sourceEnv.ID, *srcState.ServingReleaseID)
	}

	// Phase 1: read-only authorization, idempotency check, source release
	// resolution, target config/placement/platform validation.
	read := func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.DeploymentWrite); err != nil {
			return err
		}
		sourceEnv, err := resolveEnvironment(tx, input.SourceEnvironmentID)
		if err != nil {
			return err
		}
		targetEnv, err := resolveEnvironment(tx, input.TargetEnvironmentID)
		if err != nil {
			return err
		}
		if sourceEnv.ID == targetEnv.ID {
			return invalid("源环境与目标环境不能相同")
		}
		resolvedSrcID = sourceEnv.ID
		resolvedTgtID = targetEnv.ID
		idempAction := idempotencyActionForEnv(Promote, applicationID, targetEnv)
		hash = deploymentFingerprint(Promote, input, sourceEnv.ID+"->"+targetEnv.ID)
		result, duplicate, err = existing(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash)
		if err != nil || duplicate {
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		targetState, err := readState(tx, workspaceID, applicationID, targetEnv.ID)
		if err != nil {
			return err
		}
		if targetState.Generation != input.Expected.Generation || text(targetState.ServingReleaseID) != input.Expected.ServingReleaseID {
			result, duplicate, err = resolveIdempotentConflict(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash, authorization.ErrConflict)
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		if targetState.ActiveOperationID != nil {
			result, duplicate, err = resolveIdempotentConflict(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash, authorization.ErrConflict)
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		sourceRelease, err := loadSourceRelease(tx, sourceEnv)
		if err != nil {
			return err
		}
		sourceRelID = sourceRelease.ID
		targetConfigRev, err := resolveTargetConfigRevision(tx, targetEnv.ID)
		if err != nil {
			result, duplicate, err = resolveIdempotentConflict(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash, err)
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		material, err := s.materializeForEnv(tx, workspaceID, applicationID, targetEnv.ID, targetConfigRev)
		if err != nil {
			return err
		}
		_, _, _, nodePlatform, err := s.placement(tx, workspaceID, applicationID, targetEnv, targetState, input.ExpectedPolicyRevision, material.View)
		if err != nil {
			return err
		}
		if sourceRelease.Platform != nodePlatform {
			return fmt.Errorf("%w: 源发布平台 %s 与目标环境运行节点平台 %s 不一致", ErrArtifactInvalid, sourceRelease.Platform, nodePlatform)
		}
		snapshot = ArtifactSnapshot{
			ID:            text(sourceRelease.BuildID),
			WorkspaceID:   workspaceID,
			ApplicationID: applicationID,
			RegistryID:    text(sourceRelease.RegistryID),
			Repository:    sourceRelease.Repository,
			Digest:        sourceRelease.Digest,
			Platform:      sourceRelease.Platform,
			ImageRef:      sourceRelease.ImageRef,
		}
		if snapshot.ImageRef == "" {
			if _, err := s.builds.VerifiedArtifact(tx, workspaceID, applicationID, snapshot.ID); err != nil {
				return err
			}
		} else if snapshot.RegistryID != "" {
			if _, err := resolveDirectImageRegistry(tx, snapshot.RegistryID, snapshot.Repository); err != nil {
				return err
			}
		}
		return nil
	}
	if err := s.access.Do(ctx, p, false, read); err != nil {
		return DeployResult{}, err
	}
	if duplicate {
		return result, nil
	}

	// Phase 2: verify immutable build artifact outside database transactions.
	if err := s.verifySnapshot(ctx, snapshot); err != nil {
		return DeployResult{}, err
	}

	// Phase 3: lock application, re-validate under lock, create immutable
	// PROMOTE release and DEPLOY operation in target environment, and audit.
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.DeploymentWrite); err != nil {
			return err
		}
		if err := lockApplication(tx, workspaceID, applicationID); err != nil {
			return err
		}
		sourceEnv, err := resolveEnvironment(tx, input.SourceEnvironmentID)
		if err != nil {
			return err
		}
		targetEnv, err := resolveEnvironment(tx, input.TargetEnvironmentID)
		if err != nil {
			return err
		}
		if sourceEnv.ID == targetEnv.ID {
			return invalid("源环境与目标环境不能相同")
		}
		if sourceEnv.ID != resolvedSrcID || targetEnv.ID != resolvedTgtID {
			return authorization.ErrConflict
		}
		idempAction := idempotencyActionForEnv(Promote, applicationID, targetEnv)
		result, duplicate, err = existing(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash)
		if err != nil || duplicate {
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		targetState, err := readState(tx, workspaceID, applicationID, targetEnv.ID)
		if err != nil {
			return err
		}
		if targetState.Generation != input.Expected.Generation || text(targetState.ServingReleaseID) != input.Expected.ServingReleaseID {
			return authorization.ErrConflict
		}
		if targetState.ActiveOperationID != nil {
			return authorization.ErrConflict
		}
		sourceRelease, err := loadSourceRelease(tx, sourceEnv)
		if err != nil {
			return err
		}
		if sourceRelease.ID != sourceRelID {
			return authorization.ErrConflict
		}
		if snapshot.ImageRef == "" {
			artifact, err := s.builds.VerifiedArtifact(tx, workspaceID, applicationID, snapshot.ID)
			if err != nil {
				return err
			}
			if verifiedArtifactSnapshot(artifact) != snapshot {
				return authorization.ErrConflict
			}
		} else if snapshot.RegistryID != "" {
			if _, err := resolveDirectImageRegistry(tx, snapshot.RegistryID, snapshot.Repository); err != nil {
				return err
			}
		}
		targetConfigRev, err := resolveTargetConfigRevision(tx, targetEnv.ID)
		if err != nil {
			return err
		}
		material, err := s.materializeForEnv(tx, workspaceID, applicationID, targetEnv.ID, targetConfigRev)
		if err != nil {
			return err
		}
		placement, autoRecovery, fresh, nodePlatform, err := s.placement(tx, workspaceID, applicationID, targetEnv, targetState, input.ExpectedPolicyRevision, material.View)
		if err != nil {
			return err
		}
		if sourceRelease.Platform != nodePlatform {
			return fmt.Errorf("%w: 源发布平台 %s 与目标环境运行节点平台 %s 不一致", ErrArtifactInvalid, sourceRelease.Platform, nodePlatform)
		}
		if fresh {
			targetState.NodeID = optional(placement.NodeID)
			targetState.WorkerID = placement.WorkerID
			targetState.ClusterNodeUID = placement.ClusterNodeUID
			targetState.PolicyRevision = &placement.PolicyRevision
			targetState.RuntimeType = placement.RuntimeType
			targetState.DefaultDomain = placement.DefaultDomain
		}
		domains := releaseDomains(material.View, placement)
		if err = claimDomains(tx, workspaceID, applicationID, targetEnv.ID, placement.DefaultDomain, domains); err != nil {
			return err
		}
		release := releaseRecord{
			WorkspaceID:           workspaceID,
			ApplicationID:         applicationID,
			EnvironmentID:         targetEnv.ID,
			BuildID:               sourceRelease.BuildID,
			RuntimeConfigRevision: targetConfigRev,
			RegistryID:            sourceRelease.RegistryID,
			Repository:            sourceRelease.Repository,
			Digest:                sourceRelease.Digest,
			Platform:              sourceRelease.Platform,
			ImageRef:              sourceRelease.ImageRef,
			Replicas:              runtimeconfig.EffectiveReplicas(material.View.Replicas),
			PlacementSnapshot:     placement,
			Domains:               domains,
			PreviousServingID:     targetState.ServingReleaseID,
			Source:                Promote,
			AutoRecoveryEnabled:   autoRecovery,
			CreatedBy:             current.UserID,
		}
		if err = tx.Create(&release).Error; err != nil {
			return err
		}
		op, err := newOperation(tx, &targetState, release, current.UserID, Deploy, idempAction, input.IdempotencyKey, hash, nil)
		if err != nil {
			return err
		}
		if err = audit.RecordWithMetadata(tx, current.UserID, "deployment.promote", "deployment_operation", op.ID, &workspaceID, &applicationID, map[string]any{
			"source_environment_id": sourceEnv.ID,
			"target_environment_id": targetEnv.ID,
			"source_release_id":     sourceRelease.ID,
			"target_release_id":     release.ID,
		}); err != nil {
			return err
		}
		result = DeployResult{
			Release:   releaseViewWithSlug(release, targetEnv.Slug),
			Operation: operationViewWithSlug(op, targetEnv.Slug),
		}
		return nil
	})
	return result, err
}
