package inventory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"gorm.io/gorm"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

// ResolveBuild previews the frozen execution digest for a build in the default
// environment; it claims no task and touches no external network.
func (s *Service) ResolveBuild(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, expectedPolicyRevision int64) (ExecutionSummary, error) {
	return s.ResolveBuildForEnv(ctx, p, workspaceID, applicationID, "", expectedPolicyRevision)
}

// ResolveBuildForEnv previews the frozen execution digest for a build targeting
// a specific environment (by ID or slug; empty selects the default environment).
func (s *Service) ResolveBuildForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string, expectedPolicyRevision int64) (ExecutionSummary, error) {
	return s.resolve(ctx, p, workspaceID, applicationID, envIDOrSlug, "", expectedPolicyRevision, false)
}

// ResolveRuntime only previews the digest in the default environment and
// built-in default deployment slot; deployment acceptance must freeze the
// actual run placement inside its own transaction.
func (s *Service) ResolveRuntime(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, expectedPolicyRevision int64) (ExecutionSummary, error) {
	return s.ResolveRuntimeForSlot(ctx, p, workspaceID, applicationID, "", naming.DefaultDeploymentSlug, expectedPolicyRevision)
}

// ResolveRuntimeForSlot previews the frozen runtime execution digest for one
// deployment slot (environment by ID or slug; empty selects the default
// environment). The slot's immutable application_deployments binding decides
// the target cluster and its own address suffix; an unknown non-default slot
// returns authorization.ErrNotFound.
func (s *Service) ResolveRuntimeForSlot(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string, expectedPolicyRevision int64) (ExecutionSummary, error) {
	deploymentSlug = naming.NormalizeDeploymentSlug(deploymentSlug)
	if !naming.ValidDeploymentSlug(deploymentSlug) {
		return ExecutionSummary{}, authorization.ErrInvalid
	}
	return s.resolve(ctx, p, workspaceID, applicationID, envIDOrSlug, deploymentSlug, expectedPolicyRevision, true)
}

func (s *Service) resolve(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string, expected int64, runtime bool) (ExecutionSummary, error) {
	var result ExecutionSummary
	if expected < 0 {
		return result, authorization.ErrInvalid
	}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		action := authorization.BuildRead
		if runtime {
			action = authorization.ConfigRead
		}
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, action); err != nil {
			return err
		}
		// The default address needs the application name and its immutable
		// address suffix.
		var appRow model.Application
		if err := tx.First(&appRow, "workspace_id = ? AND id = ?", workspaceID, applicationID).Error; err != nil {
			return err
		}
		env, envFound, err := ResolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		deploymentName := ""
		if runtime {
			deploymentName = deploymentSlug
			result.DeploymentName = deploymentName
		}
		if !envFound {
			return notReady(&result, "实例尚未配置部署环境")
		}
		result.EnvironmentID = env.ID
		result.EnvironmentSlug = env.Slug

		revision := env.Revision
		clusterID := env.DefaultClusterID
		if !runtime && env.BuildClusterID != "" {
			clusterID = env.BuildClusterID
		}
		registryID := env.RegistryID
		repoPrefix := env.RepositoryPrefix
		resourceDefault := env.ResourceDefault
		resourceLimits := env.ResourceLimits
		autoRecoveryEnabled := env.AutoRecoveryEnabled
		domainEnv := env
		addressSuffix := appRow.AddressSuffix

		// Prefer the environment-specific address suffix when bound.
		var appEnv struct {
			AddressSuffix string `gorm:"column:address_suffix"`
		}
		if err := tx.Table("application_environments").
			Select("address_suffix").
			Where("application_id = ? AND environment_id = ?", applicationID, env.ID).
			Take(&appEnv).Error; err == nil && appEnv.AddressSuffix != "" {
			addressSuffix = appEnv.AddressSuffix
		} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if runtime {
			// The deployment slot's immutable binding decides cluster and
			// address suffix; a missing built-in default slot falls back to
			// the environment defaults so apps without seeded deployments
			// still resolve cleanly.
			var slot struct {
				ClusterID     string `gorm:"column:cluster_id"`
				AddressSuffix string `gorm:"column:address_suffix"`
			}
			err := tx.Table("application_deployments").
				Select("cluster_id, address_suffix").
				Where("application_id = ? AND environment_id = ? AND slug = ?", applicationID, env.ID, deploymentSlug).
				Take(&slot).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				if deploymentSlug != naming.DefaultDeploymentSlug {
					return authorization.ErrNotFound
				}
			} else if err != nil {
				return err
			} else {
				clusterID = slot.ClusterID
				addressSuffix = slot.AddressSuffix
			}
		}

		if expected == 0 {
			expected = revision
		}
		result.PolicyRevision = revision
		result.Platform = Platform
		if expected < 1 {
			return notReady(&result, "实例尚未配置部署环境")
		}
		if revision != expected {
			return authorization.ErrConflict
		}
		var cluster clusterRecord
		if err := tx.First(&cluster, "id = ?", clusterID).Error; err != nil {
			return missing(err)
		}
		// The cluster's own OS/arch decides the frozen platform: an arm64
		// cluster resolves linux/arm64 instead of failing or defaulting to amd64.
		resolvedPlatform, platformOK := platform.FromOSArch(cluster.OS, cluster.Arch)
		var registry registryRecord
		if err := tx.First(&registry, "id = ?", registryID).Error; err != nil {
			return missing(err)
		}
		prefix := strings.Trim(strings.Join([]string{registry.RepositoryPrefix, repoPrefix}, "/"), "/")
		repository := strings.TrimPrefix(registry.URL, "https://") + "/"
		if prefix != "" {
			repository += prefix + "/"
		}
		repository += applicationID
		result = ExecutionSummary{
			PolicyRevision:      revision,
			Platform:            resolvedPlatform,
			ClusterID:           cluster.ID,
			ClusterName:         cluster.Name,
			ImageRepository:     repository,
			DefaultDomain:       DefaultDomainForEnv(appRow.Name, addressSuffix, domainEnv),
			ResourceDefault:     resourceDefault,
			ResourceLimits:      resourceLimits,
			AutoRecoveryEnabled: autoRecoveryEnabled,
			EnvironmentID:       env.ID,
			EnvironmentSlug:     env.Slug,
			DeploymentName:      deploymentName,
		}
		if cluster.Status != "ACTIVE" {
			return notReady(&result, "目标集群已停用或正在排空")
		}
		if !platformOK || cluster.ClusterUID == "" {
			return notReady(&result, "目标集群尚未通过Linux(amd64/arm64)身份检查")
		}
		if cluster.LastSeen == nil || time.Since(*cluster.LastSeen) > 90*time.Second || cluster.LastSeen.After(time.Now().Add(30*time.Second)) {
			return notReady(&result, "目标集群连接状态已过期")
		}
		if runtime {
			if !cluster.RuntimeReady || !cluster.IngressReady || !cluster.MetricsReady {
				return notReady(&result, "集群运行、入口或监控能力未就绪")
			}
		} else if !cluster.BuildReady {
			return notReady(&result, "集群构建能力未就绪")
		}
		if registry.Status != "ACTIVE" || registry.VerifiedAt == nil || registry.VerifiedRevision == nil || *registry.VerifiedRevision != registry.Revision {
			return notReady(&result, "输出仓库尚未验证当前配置的推送与读取权限")
		}
		result.Ready = true
		return nil
	})
	return result, err
}
func notReady(result *ExecutionSummary, reason string) error {
	result.Reason = reason
	return fmt.Errorf("%w: %s", ErrNotReady, reason)
}

// CurrentBaseDomain returns the application base domain of the current default
// environment; an unconfigured instance returns "" without error.
func (s *Service) CurrentBaseDomain(ctx context.Context) (string, error) {
	env, found, err := ResolveEnvironment(s.db.WithContext(ctx), "")
	if err != nil {
		return "", err
	}
	if !found {
		return "", nil
	}
	return env.BaseDomain, nil
}
