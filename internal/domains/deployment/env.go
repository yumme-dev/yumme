package deployment

import (
	"context"
	"errors"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// environmentRecord is the minimal local projection of the environments table
// needed by deployment placement, dispatch, and promote without creating a
// compile-time dependency on concurrent inventory changes.
type environmentRecord struct {
	ID                       string  `gorm:"column:id;primaryKey"`
	Slug                     string  `gorm:"column:slug"`
	Name                     string  `gorm:"column:name"`
	ClusterNodeID            string  `gorm:"column:cluster_node_id"`
	BuildNodeID              *string `gorm:"column:build_node_id"`
	RegistryID               string  `gorm:"column:registry_id"`
	RepositoryPrefix         string  `gorm:"column:repository_prefix"`
	BaseDomain               string  `gorm:"column:base_domain"`
	ResourceDefaultCPUMillis int64   `gorm:"column:resource_default_cpu_millis"`
	ResourceDefaultMemoryMiB int64   `gorm:"column:resource_default_memory_mib"`
	ResourceLimitCPUMillis   int64   `gorm:"column:resource_limit_cpu_millis"`
	ResourceLimitMemoryMiB   int64   `gorm:"column:resource_limit_memory_mib"`
	AutoRecoveryEnabled      bool    `gorm:"column:auto_recovery_enabled"`
	IsDefault                bool    `gorm:"column:is_default"`
	Revision                 int64   `gorm:"column:revision"`
}

func (environmentRecord) TableName() string { return "environments" }

type appEnvironmentRecord struct {
	ApplicationID string `gorm:"column:application_id"`
	EnvironmentID string `gorm:"column:environment_id"`
	AddressSuffix string `gorm:"column:address_suffix"`
	Status        string `gorm:"column:status"`
}

func (appEnvironmentRecord) TableName() string { return "application_environments" }

// envSpec holds the resolved placement and policy parameters for a deployment
// environment. When HasRow is false, the instance has no explicit environments
// rows yet and falls back to the built-in sentinel id "0" / slug "prod" backed
// by inventory.LoadExecutionPolicy.
type envSpec struct {
	ID                  string
	Slug                string
	IsDefault           bool
	HasRow              bool
	ClusterNodeID       string
	BuildNodeID         string
	RegistryID          string
	RepositoryPrefix    string
	BaseDomain          string
	ResourceDefault     inventory.Resources
	ResourceLimits      inventory.Resources
	AutoRecoveryEnabled bool
	Revision            int64
}

// envRuntimeConfigs is an optional extension of RuntimeConfigs implemented by
// environment-aware runtimeconfig.Service. Checked via type assertion so
// legacy mocks implementing only RuntimeConfigs continue to compile and work.
type envRuntimeConfigs interface {
	LatestRevisionForEnv(tx *gorm.DB, workspaceID, applicationID, envID string) (revision int64, confirmed bool, err error)
	MaterializeForDeploymentEnv(tx *gorm.DB, workspaceID, applicationID, envID string, revision int64) (runtimeconfig.Materialized, error)
}

// envLatestRuntimeLogStore is an optional extension of victoria.LogStore
// allowing environment-scoped cold tail lookup for runtime log contiguity.
type envLatestRuntimeLogStore interface {
	LatestRuntimeLogForEnv(ctx context.Context, workspaceID, applicationID, environmentID, podUID, container string, restartCount int32) (*victoria.RuntimeLogEntry, error)
}

func normalizeEnvID(envID string) string {
	if envID == "" {
		return "0"
	}
	return envID
}

func envSpecFromRow(row environmentRecord) envSpec {
	return envSpec{
		ID:                  row.ID,
		Slug:                row.Slug,
		IsDefault:           row.IsDefault,
		HasRow:              true,
		ClusterNodeID:       row.ClusterNodeID,
		BuildNodeID:         text(row.BuildNodeID),
		RegistryID:          row.RegistryID,
		RepositoryPrefix:    row.RepositoryPrefix,
		BaseDomain:          row.BaseDomain,
		ResourceDefault:     inventory.Resources{CPUMillis: row.ResourceDefaultCPUMillis, MemoryMiB: row.ResourceDefaultMemoryMiB},
		ResourceLimits:      inventory.Resources{CPUMillis: row.ResourceLimitCPUMillis, MemoryMiB: row.ResourceLimitMemoryMiB},
		AutoRecoveryEnabled: row.AutoRecoveryEnabled,
		Revision:            row.Revision,
	}
}

// resolveEnvironment resolves an environment by numeric id or slug. Empty (or
// "0") resolves the default environment (is_default = TRUE), falling back to
// sentinel id "0" / slug "prod" plus inventory.LoadExecutionPolicy when no
// environment row exists yet.
func resolveEnvironment(tx *gorm.DB, envIDOrSlug string) (envSpec, error) {
	trimmed := strings.TrimSpace(envIDOrSlug)
	if trimmed != envIDOrSlug {
		return envSpec{}, authorization.ErrNotFound
	}
	var row environmentRecord
	if envIDOrSlug == "" || envIDOrSlug == "0" {
		err := tx.Where("is_default = TRUE").First(&row).Error
		if err == nil {
			return envSpecFromRow(row), nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return envSpec{}, err
		}
		spec := envSpec{
			ID:        "0",
			Slug:      naming.DefaultEnvironmentSlug,
			IsDefault: true,
			HasRow:    false,
		}
		policy, rev, policyErr := inventory.LoadExecutionPolicy(tx)
		if policyErr == nil {
			spec.ClusterNodeID = policy.RuntimeNodeID
			spec.BuildNodeID = policy.BuildNodeID
			spec.RegistryID = policy.RegistryID
			spec.RepositoryPrefix = policy.RepositoryPrefix
			spec.BaseDomain = policy.BaseDomain
			spec.ResourceDefault = policy.ResourceDefault
			spec.ResourceLimits = policy.ResourceLimits
			spec.AutoRecoveryEnabled = policy.AutoRecoveryEnabled
			spec.Revision = rev
		} else if !errors.Is(policyErr, authorization.ErrNotFound) && !errors.Is(policyErr, gorm.ErrRecordNotFound) {
			return envSpec{}, policyErr
		}
		return spec, nil
	}
	var err error
	if store.ValidID(envIDOrSlug) {
		err = tx.Where("id = ?", envIDOrSlug).First(&row).Error
	} else {
		err = tx.Where("slug = ?", envIDOrSlug).First(&row).Error
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return envSpec{}, authorization.ErrNotFound
	}
	if err != nil {
		return envSpec{}, err
	}
	return envSpecFromRow(row), nil
}

// envSlugByID returns the slug for a stored environment_id, defaulting to
// "prod" for the sentinel id "0" or when the row is absent.
func envSlugByID(tx *gorm.DB, envID string) string {
	if envID == "" || envID == "0" {
		return naming.DefaultEnvironmentSlug
	}
	var slug string
	if err := tx.Table("environments").Select("slug").Where("id = ?", envID).Take(&slug).Error; err != nil || slug == "" {
		return naming.DefaultEnvironmentSlug
	}
	return slug
}

// resolveAppEnvSuffix looks up an application's per-environment address suffix
// in application_environments. If a DISABLED row exists, deployment is refused;
// if an ACTIVE row exists, its suffix overrides the application-level suffix.
func resolveAppEnvSuffix(tx *gorm.DB, appID, envID, defaultSuffix string) (string, error) {
	if envID == "" || envID == "0" {
		return defaultSuffix, nil
	}
	var row appEnvironmentRecord
	err := tx.Where("application_id = ? AND environment_id = ?", appID, envID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return defaultSuffix, nil
	}
	if err != nil {
		return "", err
	}
	if row.Status == "DISABLED" {
		return "", invalid("该应用已停用目标部署环境")
	}
	if row.AddressSuffix != "" {
		return row.AddressSuffix, nil
	}
	return defaultSuffix, nil
}
