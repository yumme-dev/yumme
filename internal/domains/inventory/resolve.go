package inventory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/platform"
	"gorm.io/gorm"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

// ResolveBuild previews the frozen execution digest for a build; it claims no
// task and touches no external network.
func (s *Service) ResolveBuild(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, expectedPolicyRevision int64) (ExecutionSummary, error) {
	return s.resolve(ctx, p, workspaceID, applicationID, expectedPolicyRevision, false)
}

// ResolveRuntime only previews the digest; deployment acceptance must freeze
// the actual run placement inside its own transaction.
func (s *Service) ResolveRuntime(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, expectedPolicyRevision int64) (ExecutionSummary, error) {
	return s.resolve(ctx, p, workspaceID, applicationID, expectedPolicyRevision, true)
}
func (s *Service) resolve(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, expected int64, runtime bool) (ExecutionSummary, error) {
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
		spec, revision, err := LoadExecutionPolicy(tx)
		if errors.Is(err, authorization.ErrNotFound) {
			// The policy row is lazily created by the first instance admin
			// operation; a fresh instance must surface as "not configured"
			// instead of a generic not-found that reads like a permission bug.
			return notReady(&result, "实例尚未配置执行策略")
		}
		if err != nil {
			return err
		}
		if expected == 0 {
			expected = revision
		}
		result.PolicyRevision = revision
		result.Platform = Platform
		if expected < 1 {
			return notReady(&result, "实例尚未配置执行策略")
		}
		if revision != expected {
			return authorization.ErrConflict
		}
		nodeID := spec.BuildNodeID
		if runtime {
			nodeID = spec.RuntimeNodeID
		}
		var node nodeRecord
		if err := tx.First(&node, "id = ?", nodeID).Error; err != nil {
			return missing(err)
		}
		// The node's own OS/arch decides the frozen platform: an arm64 cluster
		// node resolves linux/arm64 instead of failing or defaulting to amd64.
		resolvedPlatform, platformOK := platform.FromOSArch(node.OS, node.Arch)
		var registry registryRecord
		if err := tx.First(&registry, "id = ?", spec.RegistryID).Error; err != nil {
			return missing(err)
		}
		prefix := strings.Trim(strings.Join([]string{registry.RepositoryPrefix, spec.RepositoryPrefix}, "/"), "/")
		repository := strings.TrimPrefix(registry.URL, "https://") + "/"
		if prefix != "" {
			repository += prefix + "/"
		}
		repository += applicationID
		result = ExecutionSummary{PolicyRevision: revision, Platform: resolvedPlatform, NodeID: node.ID, NodeName: node.Name, ImageRepository: repository, ResourceDefault: spec.ResourceDefault, ResourceLimits: spec.ResourceLimits, AutoRecoveryEnabled: spec.AutoRecoveryEnabled}
		if spec.BaseDomain != "" {
			// Default address format: <app name>-<6 char suffix>.<base domain>;
			// the suffix is generated at creation time and never changes.
			result.DefaultDomain = appRow.Name + "-" + appRow.AddressSuffix + "." + spec.BaseDomain
		}
		if node.Status != "ACTIVE" {
			return notReady(&result, "目标节点已停用或正在排空")
		}
		if !platformOK || node.ClusterNodeUID == "" {
			return notReady(&result, "目标节点尚未通过Linux(amd64/arm64)身份检查")
		}
		if node.LastSeen == nil || time.Since(*node.LastSeen) > 90*time.Second || node.LastSeen.After(time.Now().Add(30*time.Second)) {
			return notReady(&result, "目标节点连接状态已过期")
		}
		if runtime {
			if !node.RuntimeReady || !node.IngressReady || !node.MetricsReady {
				return notReady(&result, "节点运行、入口或监控能力未就绪")
			}
		} else if !node.BuildReady {
			return notReady(&result, "节点构建能力未就绪")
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

// CurrentBaseDomain returns the application base domain of the live platform
// policy; an unconfigured instance returns an empty string without error.
func (s *Service) CurrentBaseDomain(ctx context.Context) (string, error) {
	spec, _, err := LoadExecutionPolicy(s.db.WithContext(ctx))
	if errors.Is(err, authorization.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return spec.BaseDomain, nil
}
