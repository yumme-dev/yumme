package deployment

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

type PreviewResult struct {
	Artifact ArtifactSnapshot
	// DeploymentName 是预检目标的部署槽位（归一化 slug，内置槽位为 "default"）。
	DeploymentName        string
	RuntimeConfigRevision int64
	Domains               []string
	TLSStatus             string
}

// prepareRelease validates deployment inputs against current state and resolves
// the release source: either a verified build artifact or, when ImageRef is set,
// a user-supplied image reference plus optional managed registry credential
// (no control-plane network verification; the cluster pulls the image itself).
// The returned snapshot is frozen between acceptance checks and reused verbatim
// when creating the release. All state/config/release lookups are scoped to
// the given deployment slot (deploySlug already normalized).
func (s *Service) prepareRelease(tx *gorm.DB, ws, app string, env envSpec, deploySlug string, in *CreateInput, target string) (releaseRecord, ArtifactSnapshot, runtimeconfig.View, error) {
	var selected releaseRecord
	var snapshot ArtifactSnapshot
	state, err := readState(tx, ws, app, env.ID, deploySlug)
	if err != nil {
		return selected, snapshot, runtimeconfig.View{}, err
	}
	if err := s.checkExpected(tx, ws, app, env.ID, deploySlug, state, in.Expected); err != nil {
		return selected, snapshot, runtimeconfig.View{}, err
	}
	if state.ActiveOperationID != nil {
		return selected, snapshot, runtimeconfig.View{}, authorization.ErrConflict
	}
	if target != "" {
		selected, err = readReleaseInSlot(tx, ws, app, env.ID, deploySlug, target)
		if err != nil {
			return selected, snapshot, runtimeconfig.View{}, err
		}
		var successful int64
		if err := tx.Model(&operationRecord{}).Where("workspace_id = ? AND application_id = ? AND deployment_id = ? AND release_id = ? AND action IN ? AND state = ?", ws, app, selected.DeploymentID, target, []string{Deploy, Rollback, Recovery, Start, Restart}, Succeeded).Count(&successful).Error; err != nil {
			return selected, snapshot, runtimeconfig.View{}, err
		}
		if successful == 0 {
			return selected, snapshot, runtimeconfig.View{}, invalid("只能回滚到已成功的历史发布")
		}
		in.ArtifactID = text(selected.BuildID)
		in.ImageRef = selected.ImageRef
		in.RegistryID = text(selected.RegistryID)
		in.RuntimeConfigRevision = selected.RuntimeConfigRevision
	}
	if in.ImageRef != "" {
		_, repo, digest, err := validateImageRef(in.ImageRef)
		if err != nil {
			return selected, snapshot, runtimeconfig.View{}, err
		}
		// Direct images take their platform from the selected runtime node.
		snapshot = ArtifactSnapshot{WorkspaceID: ws, ApplicationID: app, Repository: repo, Digest: digest, ImageRef: in.ImageRef}
		if in.RegistryID != "" {
			registry, err := resolveDirectImageRegistry(tx, in.RegistryID, repo)
			if err != nil {
				return selected, snapshot, runtimeconfig.View{}, err
			}
			snapshot.RegistryID = registry.ID
		}
		material, err := s.materializeForSlot(tx, ws, app, env.ID, deploySlug, in.RuntimeConfigRevision)
		return selected, snapshot, material.View, err
	}
	artifact, err := s.builds.VerifiedArtifact(tx, ws, app, in.ArtifactID)
	if err != nil {
		return selected, snapshot, runtimeconfig.View{}, err
	}
	snapshot = verifiedArtifactSnapshot(artifact)
	material, err := s.materializeForSlot(tx, ws, app, env.ID, deploySlug, in.RuntimeConfigRevision)
	return selected, snapshot, material.View, err
}

// verifySnapshot verifies build-artifact snapshots through the external
// registry verifier; direct image snapshots are never verified from the
// control plane: tags may be mirrored or private and the cluster resolves the
// reference itself at pull time.
func (s *Service) verifySnapshot(ctx context.Context, snapshot ArtifactSnapshot) error {
	if snapshot.ImageRef != "" {
		return nil
	}
	if s.verifier == nil {
		return ErrVerification
	}
	if err := s.verifier.Verify(ctx, snapshot); err != nil {
		// 保留终态分类，暂时无法读取的仓库仍可重试。
		if errors.Is(err, ErrArtifactInvalid) {
			return err
		}
		return ErrVerification
	}
	return nil
}

// Preview 使用与发布受理相同的检查；仓库核实在事务外，预检不占用运行位置和域名。
// 直接镜像发布跳过控制面核实：预检只解析引用与凭据，不访问镜像仓库。
func (s *Service) Preview(ctx context.Context, p authorization.Principal, ws, app string, in CreateInput, target string) (PreviewResult, error) {
	if in.Expected.Generation < 0 || in.Expected.ConfigRevision < 0 || in.ExpectedPolicyRevision < 1 {
		return PreviewResult{}, authorization.ErrInvalid
	}
	if target == "" && (in.RuntimeConfigRevision < 1 || in.RuntimeConfigRevision != in.Expected.ConfigRevision || (in.ArtifactID == "") == (strings.TrimSpace(in.ImageRef) == "")) {
		return PreviewResult{}, authorization.ErrInvalid
	}
	var snapshot ArtifactSnapshot
	var result PreviewResult
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.ApplicationWithScope(tx, current, ws, app, authorization.DeploymentWrite, authscope.ScopeAppRead); err != nil {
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
		if _, err := inventory.ResolveDeployment(tx, ws, app, env.ID, deploy, true); err != nil {
			return err
		}
		selected, prepared, config, err := s.prepareRelease(tx, ws, app, env, deploy, &in, target)
		if err != nil {
			return err
		}
		state, err := readState(tx, ws, app, env.ID, deploy)
		if err != nil {
			return err
		}
		placement, _, _, nodePlatform, err := s.placement(tx, ws, app, env, deploy, state, in.ExpectedPolicyRevision, config)
		if err != nil {
			return err
		}
		if target != "" && !samePlacement(selected.PlacementSnapshot, placement) {
			return invalid("历史发布运行位置与已固定位置不一致")
		}
		// Same platform gate as acceptance: artifact platforms must match the
		// runtime node; direct images freeze the node's own platform.
		if prepared.ImageRef == "" {
			if prepared.Platform != nodePlatform {
				return fmt.Errorf("%w: 产物平台 %s 与运行节点平台 %s 不一致", ErrArtifactInvalid, prepared.Platform, nodePlatform)
			}
		} else {
			prepared.Platform = nodePlatform
		}
		domains := releaseDomains(config, placement)
		if s.frozenConfigs != nil {
			previewer, ok := s.frozenConfigs.(FrozenEnvPreviewer)
			if !ok {
				return fmt.Errorf("frozen config service cannot preview release environment")
			}
			if target != "" {
				if _, err := previewer.PreviewCopiedReleaseEnv(tx, selected.ID, domains); err != nil {
					return err
				}
			} else {
				if _, err := previewer.PreviewResolvedReleaseEnv(tx, current, ws, app, env.ID, deploy, in.RuntimeConfigRevision, domains); err != nil {
					return err
				}
			}
		} else {
			material, err := s.materializeForSlot(tx, ws, app, env.ID, deploy, in.RuntimeConfigRevision)
			if err != nil {
				return err
			}
			material.View.Domains = domains
			if err := runtimeconfig.ValidateMaterialized(material); err != nil {
				return invalid(err.Error())
			}
		}
		snapshot = prepared
		result = PreviewResult{Artifact: prepared, DeploymentName: deploy, RuntimeConfigRevision: in.RuntimeConfigRevision, Domains: domains}
		result.TLSStatus, err = previewDomainClaims(tx, ws, app, state.DeploymentID, result.Domains)
		return err
	})
	if err != nil {
		return PreviewResult{}, err
	}
	if err := s.verifySnapshot(ctx, snapshot); err != nil {
		return PreviewResult{}, err
	}
	return result, nil
}

func previewDomainClaims(tx *gorm.DB, ws, app, deploymentID string, domains []string) (string, error) {
	if len(domains) == 0 {
		return "NOT_APPLICABLE", nil
	}

	var claims []domainRecord
	if err := tx.Where("domain IN ?", domains).Find(&claims).Error; err != nil {
		return "", err
	}
	status := "BOUND"
	if len(claims) != len(domains) {
		status = "PENDING"
	}
	secret := ""
	for _, claim := range claims {
		if claim.WorkspaceID != ws || claim.ApplicationID != app || claim.DeploymentID != deploymentID {
			return "", fmt.Errorf("%w: 域名 %s 已被其他应用占用", authorization.ErrConflict, claim.Domain)
		}
		if claim.TLSSecretName == "" || (secret != "" && secret != claim.TLSSecretName) {
			status = "PENDING"
		}
		if claim.TLSSecretName != "" {
			secret = claim.TLSSecretName
		}
	}
	return status, nil
}
