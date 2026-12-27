package inventory

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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
		app, _, err := s.access.Application(tx, current, workspaceID, applicationID, action)
		if err != nil {
			return err
		}
		env, envFound, err := ResolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		result.DeploymentName = deploymentSlug
		if !envFound {
			return notReady(&result, "实例尚未配置部署环境")
		}
		if runtime {
			// Runtime placement is immutable. Only builds can fall back to another cluster.
			slot, err := ResolveDeployment(tx, workspaceID, applicationID, env.ID, deploymentSlug, true)
			if err != nil {
				return err
			}
			result.ClusterID = slot.ClusterID
			result.DefaultDomain = DefaultDomainForEnv(app.Name, slot.AddressSuffix, env)
		}
		return resolveExecution(tx, &result, env, applicationID, expected, runtime)
	})
	return result, err
}

// ResolveBuildInTx rechecks placement under the caller's transaction. The
// scheduler binds a worker later, so the preferred cluster is only a hint.
func ResolveBuildInTx(tx *gorm.DB, app string, env EnvironmentView, expected int64) (ExecutionSummary, error) {
	var result ExecutionSummary
	if expected != env.Revision {
		return result, authorization.ErrConflict
	}
	locked := tx.Clauses(clause.Locking{Strength: "SHARE"}).Session(&gorm.Session{})
	err := resolveExecution(locked, &result, env, app, expected, false)
	return result, err
}

func resolveExecution(tx *gorm.DB, result *ExecutionSummary, env EnvironmentView, applicationID string, expected int64, runtime bool) error {
	result.EnvironmentID, result.EnvironmentSlug = env.ID, env.Slug
	revision := env.Revision
	clusterID := result.ClusterID
	if !runtime {
		clusterID = env.BuildClusterID
		if clusterID == "" {
			clusterID = env.DefaultClusterID
		}
	}
	if expected == 0 {
		expected = revision
	}
	result.PolicyRevision = revision
	result.Platform = platform.Default
	if expected < 1 {
		return notReady(result, "实例尚未配置部署环境")
	}
	if revision != expected {
		return authorization.ErrConflict
	}
	var cluster clusterRecord
	if err := tx.First(&cluster, "id = ?", clusterID).Error; err != nil {
		return missing(err)
	}
	// Use the same ordered fallback for public previews and locked acceptance.
	if !runtime {
		now := time.Now()
		if !buildReady(cluster, now) {
			var pool []clusterRecord
			if err := tx.Where("id <> ? AND status = ? AND build_ready = ?", clusterID, "ACTIVE", true).Order("id").Find(&pool).Error; err != nil {
				return err
			}
			for _, candidate := range pool {
				if buildReady(candidate, now) {
					cluster = candidate
					break
				}
			}
		}
	}
	// The cluster's own OS/arch decides the frozen platform: an arm64
	// cluster resolves linux/arm64 instead of failing or defaulting to amd64.
	resolvedPlatform, platformOK := platform.FromOSArch(cluster.OS, cluster.Arch)
	var registry registryRecord
	if err := tx.First(&registry, "id = ?", env.RegistryID).Error; err != nil {
		return missing(err)
	}
	prefix := strings.Trim(strings.Join([]string{registry.RepositoryPrefix, env.RepositoryPrefix}, "/"), "/")
	repository := strings.TrimPrefix(registry.URL, "https://") + "/"
	if prefix != "" {
		repository += prefix + "/"
	}
	repository += applicationID
	result.Platform = resolvedPlatform
	result.ClusterID, result.ClusterName = cluster.ID, cluster.Name
	result.ImageRepository = repository
	result.ResourceDefault, result.ResourceLimits = env.ResourceDefault, env.ResourceLimits
	result.AutoRecoveryEnabled = env.AutoRecoveryEnabled
	if cluster.Status != "ACTIVE" {
		return notReady(result, "目标集群已停用或正在排空")
	}
	if !platformOK || cluster.ClusterUID == "" {
		return notReady(result, "目标集群尚未通过Linux(amd64/arm64)身份检查")
	}
	if cluster.LastSeen == nil || time.Since(*cluster.LastSeen) > 90*time.Second || cluster.LastSeen.After(time.Now().Add(30*time.Second)) {
		return notReady(result, "目标集群连接状态已过期")
	}
	if runtime {
		if !cluster.RuntimeReady || !cluster.IngressReady || !cluster.MetricsReady {
			return notReady(result, "集群运行、入口或监控能力未就绪")
		}
	} else if !cluster.BuildReady {
		return notReady(result, "集群构建能力未就绪")
	}
	if registry.Status != "ACTIVE" || registry.VerifiedAt == nil || registry.VerifiedRevision == nil || *registry.VerifiedRevision != registry.Revision {
		return notReady(result, "输出仓库尚未验证当前配置的推送与读取权限")
	}
	result.Ready = true
	return nil
}

func buildReady(c clusterRecord, now time.Time) bool {
	_, ok := platform.FromOSArch(c.OS, c.Arch)
	return ok && c.Status == "ACTIVE" && c.BuildReady && c.ClusterUID != "" && c.LastSeen != nil && now.Sub(*c.LastSeen) <= 90*time.Second && !c.LastSeen.After(now.Add(30*time.Second))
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

// DeploymentSlot identifies one lifetime of a deployment. Mutating callers
// hold the application lock while resolving and using this binding.
type DeploymentSlot struct {
	ID, ClusterID, AddressSuffix, Slug, Status, BindingStatus string
}

func ResolveDeployment(tx *gorm.DB, ws, app, env, slug string, requireEnabled bool) (DeploymentSlot, error) {
	var slot DeploymentSlot
	query := tx.Table("application_deployments d").
		Select("d.id,d.slug,d.cluster_id,d.address_suffix,d.status,b.status AS binding_status").
		Joins("JOIN application_environments b ON b.workspace_id = d.workspace_id AND b.application_id = d.application_id AND b.environment_id = d.environment_id").
		Where("d.workspace_id = ? AND d.application_id = ? AND d.environment_id = ? AND d.slug = ?", ws, app, env, naming.NormalizeDeploymentSlug(slug))
	if err := query.Take(&slot).Error; err != nil {
		return slot, missing(err)
	}
	if requireEnabled {
		if slot.Status != "ACTIVE" {
			return slot, invalid("目标部署正在删除中，无法执行此操作")
		}
		if slot.BindingStatus != "ACTIVE" {
			return slot, invalid("该应用已停用目标部署环境")
		}
		bound, err := EnvironmentHasCluster(tx, env, slot.ClusterID)
		if err != nil {
			return slot, err
		}
		if !bound {
			return slot, invalid("目标部署绑定的集群不属于目标环境")
		}
	}
	return slot, nil
}
