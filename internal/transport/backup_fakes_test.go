package transport

import (
	"fmt"
	"strconv"

	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"gorm.io/gorm"
)

// backupFakeFrozenEnvs stands in for *runtimeconfig.Service.ReadFrozenReleaseEnv
// (implemented by the sibling shared-vars worker): it resolves the frozen
// release coordinates and materializes the same confirmed revision the legacy
// dynamic path used, so backup claims keep working in transport tests before
// Wave 1C wiring.
type backupFakeFrozenEnvs struct {
	configs *runtimeconfigdomain.Service
}

// ReadFrozenReleaseEnv materializes the environment frozen into one release.
func (f *backupFakeFrozenEnvs) ReadFrozenReleaseEnv(tx *gorm.DB, releaseID int64) (runtimeconfig.Materialized, error) {
	id := strconv.FormatInt(releaseID, 10)
	var release struct {
		WorkspaceID           string
		ApplicationID         string
		EnvironmentID         string
		DeploymentID          string
		RuntimeConfigRevision int64
	}
	if err := tx.Table("application_releases").
		Select("workspace_id, application_id, environment_id, deployment_id, runtime_config_revision").
		Where("id = ?", id).Take(&release).Error; err != nil {
		return runtimeconfig.Materialized{}, fmt.Errorf("加载发布失败: %w", err)
	}
	var deployment struct {
		Slug string
	}
	if err := tx.Table("application_deployments").Select("slug").Where("id = ?", release.DeploymentID).Take(&deployment).Error; err != nil {
		return runtimeconfig.Materialized{}, fmt.Errorf("加载部署失败: %w", err)
	}
	return f.configs.MaterializeForDeploymentSlot(tx, release.WorkspaceID, release.ApplicationID, release.EnvironmentID, deployment.Slug, release.RuntimeConfigRevision)
}
