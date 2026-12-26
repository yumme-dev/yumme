package deployment

import (
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
)

// envSpec holds the resolved placement and policy parameters for a deployment
// environment.
type envSpec struct {
	ID                  string
	Slug                string
	IsDefault           bool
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

// normalizeDeployment resolves a blank deployment slug to the built-in
// "default" slot and rejects slugs outside the shared name pattern.
func normalizeDeployment(slug string) (string, error) {
	deploy := naming.NormalizeDeploymentSlug(slug)
	if !naming.ValidDeploymentSlug(deploy) {
		return "", invalid("部署标识无效")
	}
	return deploy, nil
}

// envSpecFromView maps the inventory EnvironmentView read model onto the
// deployment placement facts; DefaultClusterID is resolved by inventory from
// the environment_clusters M:N association.
func envSpecFromView(view inventory.EnvironmentView) envSpec {
	return envSpec{
		ID:                  view.ID,
		Slug:                view.Slug,
		IsDefault:           view.IsDefault,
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

// resolveEnvironment resolves an environment by numeric id or slug. Empty
// resolves the default environment (is_default = TRUE). Returns
// authorization.ErrNotFound when no matching environment is configured.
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
		return envSpec{}, authorization.ErrNotFound
	}
	return envSpecFromView(view), nil
}

func envSlugByID(tx *gorm.DB, envID string) string {
	var slug string
	if err := tx.Table("environments").Select("slug").Where("id = ?", envID).Take(&slug).Error; err != nil {
		return ""
	}
	return slug
}
