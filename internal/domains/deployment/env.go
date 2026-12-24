package deployment

import (
	"context"
	"errors"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
)

// appEnvironmentRecord is the minimal local projection of the
// application_environments row needed by deployment address-suffix resolution.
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
	DefaultClusterID    string
	BuildClusterID      string
	RegistryID          string
	RepositoryPrefix    string
	BaseDomain          string
	ResourceDefault     inventory.Resources
	ResourceLimits      inventory.Resources
	AutoRecoveryEnabled bool
	Revision            int64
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

// envSpecFromView maps the inventory EnvironmentView read model onto the
// deployment placement facts; DefaultClusterID is resolved by inventory from
// the environment_clusters M:N association.
func envSpecFromView(view inventory.EnvironmentView) envSpec {
	return envSpec{
		ID:                  view.ID,
		Slug:                view.Slug,
		IsDefault:           view.IsDefault,
		HasRow:              true,
		DefaultClusterID:    view.DefaultClusterID,
		BuildClusterID:      view.BuildClusterID,
		RegistryID:          view.RegistryID,
		RepositoryPrefix:    view.RepositoryPrefix,
		BaseDomain:          view.BaseDomain,
		ResourceDefault:     view.ResourceDefault,
		ResourceLimits:      view.ResourceLimits,
		AutoRecoveryEnabled: view.AutoRecoveryEnabled,
		Revision:            view.Revision,
	}
}

// resolveEnvironment resolves an environment by numeric id or slug. Empty (or
// "0") resolves the default environment (is_default = TRUE), falling back to
// sentinel id "0" / slug "prod" plus inventory.LoadExecutionPolicy when no
// environment row exists yet (inventory.ResolveEnvironment reports the
// sentinel with found = false; placement re-reads the policy in that case).
func resolveEnvironment(tx *gorm.DB, envIDOrSlug string) (envSpec, error) {
	trimmed := strings.TrimSpace(envIDOrSlug)
	if trimmed != envIDOrSlug {
		return envSpec{}, authorization.ErrNotFound
	}
	view, found, err := inventory.ResolveEnvironment(tx, envIDOrSlug)
	if err != nil {
		return envSpec{}, err
	}
	if !found {
		return envSpec{ID: view.ID, Slug: view.Slug, IsDefault: true, HasRow: false}, nil
	}
	return envSpecFromView(view), nil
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
