package deployment

import (
	"context"
	"fmt"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// PromoteDeployment performs a zero-rebuild one-click promotion of an immutable
// release from the (SourceEnvironmentID, SourceDeploymentName) slot into the
// (TargetEnvironmentID, TargetDeploymentName) slot. The source image artifact
// (build_id/registry_id/repository/digest/image_ref/platform) is copied
// verbatim onto a new release in the target slot (source = "PROMOTE") combined
// with the target slot's confirmed runtime configuration, the target slot's
// immutable application_deployments cluster binding, domains, and replica
// count. Empty slugs resolve to "default"; same-environment cross-slot
// promotion is supported, and only the identical (environment, slot) pair is
// rejected.
func (s *Service) PromoteDeployment(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, input PromoteInput) (DeployResult, error) {
	if err := validateChange(input.Expected, input.IdempotencyKey); err != nil {
		return DeployResult{}, err
	}
	srcDeploy, err := normalizeDeployment(input.SourceDeploymentName)
	if err != nil {
		return DeployResult{}, err
	}
	tgtDeploy := srcDeploy
	if strings.TrimSpace(input.TargetDeploymentName) != "" {
		if tgtDeploy, err = normalizeDeployment(input.TargetDeploymentName); err != nil {
			return DeployResult{}, err
		}
	}
	if input.ExpectedPolicyRevision < 0 || input.RuntimeConfigRevision < 0 {
		return DeployResult{}, authorization.ErrInvalid
	}
	if input.RuntimeConfigRevision > 0 && input.Expected.ConfigRevision > 0 && input.RuntimeConfigRevision != input.Expected.ConfigRevision {
		return DeployResult{}, authorization.ErrInvalid
	}

	var (
		result         DeployResult
		duplicate      bool
		snapshot       ArtifactSnapshot
		sourceRelID    string
		resolvedSrcID  string
		resolvedTgtID  string
		resolvedTarget string
		resolvedSrcSl  string
		resolvedTgtSlg string
		hash           string
	)

	resolveTargetConfigRevision := func(tx *gorm.DB, targetEnvID, targetDeploy string) (int64, error) {
		latestRev, confirmed, err := s.latestConfigRevision(tx, workspaceID, applicationID, targetEnvID, targetDeploy)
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

	loadSourceRelease := func(tx *gorm.DB, sourceEnv envSpec, sourceDeploy string) (releaseRecord, error) {
		if input.SourceReleaseID != "" {
			return readReleaseInSlot(tx, workspaceID, applicationID, sourceEnv.ID, sourceDeploy, input.SourceReleaseID)
		}
		srcState, err := readState(tx, workspaceID, applicationID, sourceEnv.ID, sourceDeploy)
		if err != nil {
			return releaseRecord{}, err
		}
		if srcState.ServingReleaseID == nil || *srcState.ServingReleaseID == "" {
			return releaseRecord{}, invalid("源环境尚无运行中的发布版本")
		}
		return readReleaseInSlot(tx, workspaceID, applicationID, sourceEnv.ID, sourceDeploy, *srcState.ServingReleaseID)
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
		if sourceEnv.ID == targetEnv.ID && srcDeploy == tgtDeploy {
			return invalid("源部署与目标部署不能相同")
		}
		resolvedSrcID = sourceEnv.ID
		resolvedTgtID = targetEnv.ID
		resolvedSrcSl = srcDeploy
		resolvedTgtSlg = tgtDeploy
		slot, err := inventory.ResolveDeployment(tx, workspaceID, applicationID, targetEnv.ID, tgtDeploy, true)
		if err != nil {
			return err
		}
		if resolvedTarget != "" && resolvedTarget != slot.ID {
			return authorization.ErrConflict
		}
		resolvedTarget = slot.ID
		idempAction := idempotencyAction(Promote, slot.ID)
		hash = deploymentFingerprint(Promote, input, sourceEnv.ID+":"+srcDeploy+"->"+targetEnv.ID+":"+tgtDeploy)
		result, duplicate, err = existingReadOnly(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash)
		if err != nil || duplicate {
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		targetState, err := readState(tx, workspaceID, applicationID, targetEnv.ID, tgtDeploy)
		if err != nil {
			return err
		}
		if targetState.Generation != input.Expected.Generation || text(targetState.ServingReleaseID) != input.Expected.ServingReleaseID {
			result, duplicate, err = resolveIdempotentConflictReadOnly(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash, authorization.ErrConflict)
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		if targetState.ActiveOperationID != nil {
			result, duplicate, err = resolveIdempotentConflictReadOnly(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash, authorization.ErrConflict)
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		sourceRelease, err := loadSourceRelease(tx, sourceEnv, srcDeploy)
		if err != nil {
			return err
		}
		sourceRelID = sourceRelease.ID
		targetConfigRev, err := resolveTargetConfigRevision(tx, targetEnv.ID, tgtDeploy)
		if err != nil {
			result, duplicate, err = resolveIdempotentConflictReadOnly(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash, err)
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		material, err := s.materializeForSlot(tx, workspaceID, applicationID, targetEnv.ID, tgtDeploy, targetConfigRev)
		if err != nil {
			return err
		}
		placement, _, _, nodePlatform, err := s.placement(tx, workspaceID, applicationID, targetEnv, tgtDeploy, targetState, input.ExpectedPolicyRevision, material.View)
		if err != nil {
			return err
		}
		domains := releaseDomains(material.View, placement)
		if s.frozenConfigs != nil {
			previewer, ok := s.frozenConfigs.(FrozenEnvPreviewer)
			if !ok {
				return fmt.Errorf("frozen config service cannot preview release environment")
			}
			if _, err = previewer.PreviewResolvedReleaseEnv(tx, current, workspaceID, applicationID, targetEnv.ID, tgtDeploy, targetConfigRev, domains); err != nil {
				return err
			}
		} else {
			material.View.Domains = domains
			if err = runtimeconfig.ValidateMaterialized(material); err != nil {
				return invalid(err.Error())
			}
		}
		if sourceRelease.Platform != nodePlatform {
			return fmt.Errorf("%w: 源发布平台 %s 与目标环境运行节点平台 %s 不一致", ErrArtifactInvalid, sourceRelease.Platform, nodePlatform)
		}
		snapshot = releaseView(sourceRelease).Artifact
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
	// PROMOTE release and DEPLOY operation in the target slot, and audit.
	err = s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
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
		if sourceEnv.ID == targetEnv.ID && srcDeploy == tgtDeploy {
			return invalid("源部署与目标部署不能相同")
		}
		if sourceEnv.ID != resolvedSrcID || targetEnv.ID != resolvedTgtID || srcDeploy != resolvedSrcSl || tgtDeploy != resolvedTgtSlg {
			return authorization.ErrConflict
		}
		slot, err := inventory.ResolveDeployment(tx, workspaceID, applicationID, targetEnv.ID, tgtDeploy, true)
		if err != nil {
			return err
		}
		if resolvedTarget != "" && resolvedTarget != slot.ID {
			return authorization.ErrConflict
		}
		resolvedTarget = slot.ID
		idempAction := idempotencyAction(Promote, slot.ID)
		result, duplicate, err = existing(tx, workspaceID, applicationID, current.UserID, idempAction, input.IdempotencyKey, hash)
		if err != nil || duplicate {
			if duplicate {
				result.Replayed = true
			}
			return err
		}
		targetState, err := readState(tx, workspaceID, applicationID, targetEnv.ID, tgtDeploy)
		if err != nil {
			return err
		}
		if targetState.Generation != input.Expected.Generation || text(targetState.ServingReleaseID) != input.Expected.ServingReleaseID {
			return authorization.ErrConflict
		}
		if targetState.ActiveOperationID != nil {
			return authorization.ErrConflict
		}
		sourceRelease, err := loadSourceRelease(tx, sourceEnv, srcDeploy)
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
		targetConfigRev, err := resolveTargetConfigRevision(tx, targetEnv.ID, tgtDeploy)
		if err != nil {
			return err
		}
		material, err := s.materializeForSlot(tx, workspaceID, applicationID, targetEnv.ID, tgtDeploy, targetConfigRev)
		if err != nil {
			return err
		}
		placement, autoRecovery, fresh, nodePlatform, err := s.placement(tx, workspaceID, applicationID, targetEnv, tgtDeploy, targetState, input.ExpectedPolicyRevision, material.View)
		if err != nil {
			return err
		}
		if sourceRelease.Platform != nodePlatform {
			return fmt.Errorf("%w: 源发布平台 %s 与目标环境运行节点平台 %s 不一致", ErrArtifactInvalid, sourceRelease.Platform, nodePlatform)
		}
		if fresh {
			targetState.ClusterID = optional(placement.ClusterID)
			targetState.WorkerID = placement.WorkerID
			targetState.ClusterUID = placement.ClusterUID
			targetState.PolicyRevision = &placement.PolicyRevision
			targetState.RuntimeType = placement.RuntimeType
			targetState.DefaultDomain = placement.DefaultDomain
		}
		domains := releaseDomains(material.View, placement)
		if s.frozenConfigs == nil {
			material.View.Domains = domains
			if err = runtimeconfig.ValidateMaterialized(material); err != nil {
				return invalid(err.Error())
			}
		}
		if err = claimDomains(tx, workspaceID, applicationID, targetEnv.ID, slot.ID, tgtDeploy, placement.DefaultDomain, domains); err != nil {
			return err
		}
		release := releaseRecord{
			WorkspaceID:    workspaceID,
			ApplicationID:  applicationID,
			EnvironmentID:  targetEnv.ID,
			DeploymentName: tgtDeploy, DeploymentID: slot.ID,
			BuildID:               sourceRelease.BuildID,
			RuntimeConfigRevision: targetConfigRev,
			RegistryID:            sourceRelease.RegistryID,
			Repository:            sourceRelease.Repository,
			Digest:                sourceRelease.Digest,
			ArtifactTag:           sourceRelease.ArtifactTag,
			GitBranch:             sourceRelease.GitBranch,
			GitCommitSHA:          sourceRelease.GitCommitSHA,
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
		if s.frozenConfigs != nil {
			if _, err = s.frozenConfigs.ResolveAndFreezeWithPrincipal(tx, current, release.ID, workspaceID, applicationID, targetEnv.ID, tgtDeploy, targetConfigRev); err != nil {
				return err
			}
		}
		op, err := newOperation(tx, &targetState, release, current.UserID, Deploy, idempAction, input.IdempotencyKey, hash, nil)
		if err != nil {
			return err
		}
		if err = audit.RecordWithMetadata(tx, current.UserID, "deployment.promote", "deployment_operation", op.ID, &workspaceID, &applicationID, map[string]any{
			"source_environment_id":  sourceEnv.ID,
			"target_environment_id":  targetEnv.ID,
			"source_deployment_name": srcDeploy,
			"target_deployment_name": tgtDeploy,
			"source_release_id":      sourceRelease.ID,
			"target_release_id":      release.ID,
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
