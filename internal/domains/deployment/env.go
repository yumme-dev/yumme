package deployment

import (
	"context"
	"errors"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
)

// appDeploymentRecord is the minimal local projection of the
// application_deployments row: one deployment slot's immutable
// (environment_id, cluster_id) binding plus its own address suffix.
type appDeploymentRecord struct {
	ID            string `gorm:"column:id"`
	ApplicationID string `gorm:"column:application_id"`
	EnvironmentID string `gorm:"column:environment_id"`
	ClusterID     string `gorm:"column:cluster_id"`
	Slug          string `gorm:"column:slug"`
	AddressSuffix string `gorm:"column:address_suffix"`
	Status        string `gorm:"column:status"`
}

func (appDeploymentRecord) TableName() string { return "application_deployments" }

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
// allowing deployment-slot-scoped cold tail lookup for runtime log contiguity.
// Both victoria.Client and victoria.MemoryStore implement it.
type slotLatestRuntimeLogStore interface {
	LatestRuntimeLogForSlot(ctx context.Context, workspaceID, applicationID, environmentID, deploymentName, podUID, container string, restartCount int32) (*victoria.RuntimeLogEntry, error)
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

// resolveDeploymentSlot resolves one deployment slot's immutable placement
// facts: the bound cluster and the slot's own address suffix.
//
// When the environment row exists, the application_deployments binding is
// authoritative: a found row returns its (cluster_id, address_suffix) pair —
// the immutable (environment_id, cluster_id) contract — after rejecting rows
// already being deleted. A missing row is the built-in "default" slot only
// when slug == "default", falling back to the environment's default cluster
// and the application_environments/applications suffix chain so applications
// without seeded deployment rows keep working; any other slug has no slot and
// reports ErrNotFound. Without an environment row (legacy single-policy
// instance) only the default slot exists and placement stays policy-driven
// (empty clusterID, application-level suffix).
func resolveDeploymentSlot(tx *gorm.DB, appID string, env envSpec, deploySlug, appDefaultSuffix string) (string, string, error) {
	deploy, err := normalizeDeployment(deploySlug)
	if err != nil {
		return "", "", err
	}
	if !env.HasRow {
		if deploy != naming.DefaultDeploymentSlug {
			return "", "", authorization.ErrNotFound
		}
		return "", appDefaultSuffix, nil
	}
	var row appDeploymentRecord
	err = tx.Where("application_id = ? AND environment_id = ? AND slug = ?", appID, env.ID, deploy).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if deploy != naming.DefaultDeploymentSlug {
			return "", "", authorization.ErrNotFound
		}
		suffix, err := resolveAppEnvSuffix(tx, appID, env.ID, appDefaultSuffix)
		if err != nil {
			return "", "", err
		}
		return env.DefaultClusterID, suffix, nil
	}
	if err != nil {
		return "", "", err
	}
	if row.Status != "ACTIVE" {
		return "", "", invalid("目标部署正在删除中，无法执行此操作")
	}
	return row.ClusterID, row.AddressSuffix, nil
}

// requireDeploymentSlot validates early that the target deployment slot exists
// and is ACTIVE (fail-closed) so callers surface ErrNotFound/「正在删除」 instead
// of a generic expectation conflict from deeper state checks. The full slot
// resolution (including the environment_clusters binding) still runs in
// placement under lock.
func requireDeploymentSlot(tx *gorm.DB, appID string, env envSpec, deploySlug string) error {
	var appSuffix string
	if err := tx.Model(&model.Application{}).Select("address_suffix").Where("id = ?", appID).Take(&appSuffix).Error; err != nil {
		return missing(err)
	}
	_, _, err := resolveDeploymentSlot(tx, appID, env, deploySlug, appSuffix)
	return err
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
