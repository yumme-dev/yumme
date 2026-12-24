package inventory

import (
	"context"
	"net"
	"regexp"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

var domainLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func normalizeDomain(value string) (string, error) {
	value = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
	if value == "" {
		return "", nil
	}
	if len(value) > 253 || net.ParseIP(value) != nil || !strings.Contains(value, ".") {
		return "", invalid("根域名需要合法DNS名称")
	}
	for _, label := range strings.Split(value, ".") {
		if !domainLabel.MatchString(label) {
			return "", invalid("根域名需要ASCII DNS名称，国际域名请先转punycode")
		}
	}
	return value, nil
}
func validResources(defaults, limits Resources) bool {
	return defaults.CPUMillis > 0 && defaults.MemoryMiB > 0 && limits.CPUMillis >= defaults.CPUMillis && limits.MemoryMiB >= defaults.MemoryMiB && limits.CPUMillis <= 1000000 && limits.MemoryMiB <= 1048576
}

func policyView(spec ExecutionPolicySpec, row model.InstanceSetting) PolicyView {
	return PolicyView{Revision: row.Revision, BuildClusterID: spec.BuildClusterID, RuntimeClusterID: spec.RuntimeClusterID, RegistryID: spec.RegistryID, RepositoryPrefix: spec.RepositoryPrefix, BaseDomain: spec.BaseDomain, ResourceDefault: spec.ResourceDefault, ResourceLimits: spec.ResourceLimits, AutoRecoveryEnabled: spec.AutoRecoveryEnabled, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
}

// SavePolicy replaces the execution policy group in instance_settings under
// the row's optimistic revision. ExpectedRevision 0 creates the group (the
// platform has never been configured), any other value must match the current
// revision; historical revisions are no longer retained.
func (s *Service) SavePolicy(ctx context.Context, p authorization.Principal, input PolicyInput) (PolicyView, error) {
	if input.ExpectedRevision < 0 || input.BuildClusterID == "" || input.RuntimeClusterID == "" || input.RegistryID == "" || !validResources(input.ResourceDefault, input.ResourceLimits) {
		return PolicyView{}, authorization.ErrInvalid
	}
	if err := validatePrefix(input.RepositoryPrefix); err != nil {
		return PolicyView{}, err
	}
	domain, err := normalizeDomain(input.BaseDomain)
	if err != nil {
		return PolicyView{}, err
	}
	var result PolicyView
	err = s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		// Association checks happen before any write: the policy may only
		// reference existing clusters and registries (no database foreign keys).
		for _, id := range []string{input.BuildClusterID, input.RuntimeClusterID} {
			var cluster clusterRecord
			if err := tx.First(&cluster, "id = ?", id).Error; err != nil {
				return missing(err)
			}
		}
		var registry registryRecord
		if err := tx.First(&registry, "id = ?", input.RegistryID).Error; err != nil {
			return missing(err)
		}
		spec := ExecutionPolicySpec{BuildClusterID: input.BuildClusterID, RuntimeClusterID: input.RuntimeClusterID, RegistryID: input.RegistryID, RepositoryPrefix: input.RepositoryPrefix, BaseDomain: domain, ResourceDefault: input.ResourceDefault, ResourceLimits: input.ResourceLimits, AutoRecoveryEnabled: input.AutoRecoveryEnabled}
		value, err := policyValue(spec)
		if err != nil {
			return err
		}
		row, exists, err := lockSettingRow(tx, model.SettingGroupExecutionPolicy)
		if err != nil {
			return err
		}
		if exists {
			if row.Revision != input.ExpectedRevision {
				return authorization.ErrConflict
			}
			updated := tx.Model(&model.InstanceSetting{}).Where("group_key = ? AND revision = ?", model.SettingGroupExecutionPolicy, row.Revision).Updates(map[string]any{"value": value, "revision": gorm.Expr("revision + 1")})
			if updated.Error != nil {
				return conflicting(updated.Error)
			}
			if updated.RowsAffected != 1 {
				return authorization.ErrConflict
			}
		} else {
			if input.ExpectedRevision != 0 {
				return authorization.ErrConflict
			}
			row = model.InstanceSetting{GroupKey: model.SettingGroupExecutionPolicy, Value: value}
			if err := tx.Create(&row).Error; err != nil {
				return conflicting(err)
			}
		}
		if err := tx.First(&row, "group_key = ?", model.SettingGroupExecutionPolicy).Error; err != nil {
			return err
		}
		if err := syncDefaultEnvironmentFromPolicy(tx, spec); err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "instance.policy.save", "instance_setting", model.SettingGroupExecutionPolicy, nil, nil, map[string]any{"group_key": model.SettingGroupExecutionPolicy, "revision": row.Revision}); err != nil {
			return err
		}
		result = policyView(spec, row)
		return nil
	})
	return result, err
}

// GetPolicy returns the current execution policy. Revision 0 (or the current
// revision) returns the live view; a stale revision means the caller's cached
// view is outdated and yields authorization.ErrConflict because only the
// latest policy is retained.
func (s *Service) GetPolicy(ctx context.Context, p authorization.Principal, revision int64) (PolicyView, error) {
	var result PolicyView
	if revision < 0 {
		return result, authorization.ErrInvalid
	}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.access.RequireInstance(current); err != nil {
			return err
		}
		var row model.InstanceSetting
		if err := tx.First(&row, "group_key = ?", model.SettingGroupExecutionPolicy).Error; err != nil {
			return missing(err)
		}
		if revision != 0 && revision != row.Revision {
			return authorization.ErrConflict
		}
		spec, err := decodePolicyValue(row.Value)
		if err != nil {
			return err
		}
		result = policyView(spec, row)
		return nil
	})
	return result, err
}
