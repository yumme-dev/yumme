package application

import (
	"context"
	"errors"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	CleanupPending        = "PENDING"
	CleanupWaitingVolumes = "WAITING_VOLUMES"
	CleanupWaitingBuilds  = "WAITING_BUILDS"
	CleanupFailed         = "FAILED"
	CleanupDeleted        = "DELETED"
	cleanupLeaseSeconds   = 45
)

type cleanupJob struct {
	ID              string    `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID     string    `gorm:"column:workspace_id"`
	ApplicationID   string    `gorm:"column:application_id"`
	DeploymentName  string    `gorm:"column:deployment_name;default:''"`
	ClusterID       string    `gorm:"column:cluster_id"`
	ClusterUID      string    `gorm:"column:cluster_uid"`
	DeleteVolumes   bool      `gorm:"column:delete_volumes"`
	State           string    `gorm:"column:state"`
	ErrorCode       string    `gorm:"column:error_code"`
	LeaseRevision   int64     `gorm:"column:lease_revision"`
	ConnectionEpoch int64     `gorm:"column:connection_epoch"`
	LeaseUntil      time.Time `gorm:"column:lease_until;default:CURRENT_TIMESTAMP"`
	CreatedAt       time.Time `gorm:"column:created_at"`
	UpdatedAt       time.Time `gorm:"column:updated_at"`
	CreatedBy       string    `gorm:"column:created_by;default:null"`
	UpdatedBy       string    `gorm:"column:updated_by;default:null"`
}

func (cleanupJob) TableName() string { return "application_cleanup_jobs" }

type CleanupWorker struct {
	ClusterID, ClusterUID string
	ConnectionEpoch       int64
}

type CleanupLease struct {
	ID       string
	Revision int64
}

type CleanupDispatch struct {
	Lease                                          CleanupLease
	WorkspaceID, ApplicationID, SpaceSlug, AppName string
	DeploymentName, EnvironmentSlug                string
	DeleteVolumes                                  bool
}

type CleanupResult struct {
	Done, HasVolumes bool
	ErrorCode        string
}

// HasPendingCleanup 供工作空间归档使用，防止归档后无法继续确认删卷或重试。
func (s *Service) HasPendingCleanup(tx *gorm.DB, workspaceID string) (bool, error) {
	var count int64
	err := tx.Model(&cleanupJob{}).Where("workspace_id = ? AND state <> ?", workspaceID, CleanupDeleted).Count(&count).Error
	return count > 0, err
}

// ClaimCleanup 只向历史运行位置或构建集群派发，集群重登记后仍须匹配首次核验的集群身份。
func (s *Service) ClaimCleanup(ctx context.Context, w CleanupWorker) (CleanupDispatch, error) {
	var result CleanupDispatch
	if w.ClusterID == "" || w.ClusterUID == "" || w.ConnectionEpoch < 1 {
		return result, authorization.ErrInvalid
	}
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job cleanupJob
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("cluster_id = ? AND state = ? AND lease_until <= CURRENT_TIMESTAMP AND (cluster_uid = '' OR cluster_uid = ?)", w.ClusterID, CleanupPending, w.ClusterUID).
			Order("lease_until, id").Take(&job).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		var row model.Application
		var envSlug string
		if job.DeploymentName == "" {
			if err := tx.Where("workspace_id = ? AND id = ? AND status = ?", job.WorkspaceID, job.ApplicationID, model.ResourceArchived).Take(&row).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Where("workspace_id = ? AND id = ? AND status IN ?", job.WorkspaceID, job.ApplicationID, []string{model.ResourceActive, model.ResourceArchived}).Take(&row).Error; err != nil {
				return err
			}
			var dep appDeploymentRecord
			if err := tx.Where("application_id = ? AND slug = ? AND cluster_id = ? AND status = ?", job.ApplicationID, job.DeploymentName, job.ClusterID, AppDeploymentDeleting).Take(&dep).Error; err != nil {
				return err
			}
			if err := tx.Table("environments").Select("slug").Where("id = ?", dep.EnvironmentID).Take(&envSlug).Error; err != nil {
				return err
			}
		}
		var ws model.Workspace
		if err := tx.Select("slug").Take(&ws, "id = ?", job.WorkspaceID).Error; err != nil {
			return err
		}
		revision := job.LeaseRevision + 1
		if err := tx.Model(&job).Updates(map[string]any{"cluster_uid": w.ClusterUID, "lease_revision": revision, "connection_epoch": w.ConnectionEpoch, "lease_until": store.NowPlusSeconds(tx, cleanupLeaseSeconds)}).Error; err != nil {
			return err
		}
		result = CleanupDispatch{
			Lease:           CleanupLease{ID: job.ID, Revision: revision},
			WorkspaceID:     row.WorkspaceID,
			ApplicationID:   row.ID,
			SpaceSlug:       ws.Slug,
			AppName:         row.Name,
			DeploymentName:  job.DeploymentName,
			EnvironmentSlug: envSlug,
			DeleteVolumes:   job.DeleteVolumes,
		}
		return nil
	})
	return result, err
}

func cleanupLeaseQuery(tx *gorm.DB, w CleanupWorker, lease CleanupLease) *gorm.DB {
	return tx.Where("id = ? AND lease_revision = ? AND cluster_id = ? AND cluster_uid = ? AND connection_epoch = ? AND state = ? AND lease_until > CURRENT_TIMESTAMP", lease.ID, lease.Revision, w.ClusterID, w.ClusterUID, w.ConnectionEpoch, CleanupPending)
}

func cleanupLeaseError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return authorization.ErrConflict
	}
	return err
}

func (s *Service) CheckCleanup(ctx context.Context, w CleanupWorker, lease CleanupLease) error {
	if lease.ID == "" || lease.Revision < 1 || w.ConnectionEpoch < 1 {
		return authorization.ErrInvalid
	}
	var job cleanupJob
	return cleanupLeaseError(cleanupLeaseQuery(s.DB.WithContext(ctx), w, lease).Select("id").Take(&job).Error)
}

func (s *Service) CompleteCleanup(ctx context.Context, w CleanupWorker, lease CleanupLease, result CleanupResult) error {
	if lease.ID == "" || lease.Revision < 1 || w.ConnectionEpoch < 1 || (result.ErrorCode != "" && !validCleanupError(result.ErrorCode)) || (result.ErrorCode != "" && result.Done) {
		return authorization.ErrInvalid
	}
	return s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var job cleanupJob
		if err := cleanupLeaseQuery(tx, w, lease).Take(&job).Error; err != nil {
			return cleanupLeaseError(err)
		}
		// 与管理员重试保持应用行、任务行的加锁顺序，并在持锁后再核对租约。
		var row model.Application
		if job.DeploymentName == "" {
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row, "workspace_id = ? AND id = ? AND status = ?", job.WorkspaceID, job.ApplicationID, model.ResourceArchived).Error; err != nil {
				return cleanupLeaseError(err)
			}
		} else {
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row, "workspace_id = ? AND id = ? AND status IN ?", job.WorkspaceID, job.ApplicationID, []string{model.ResourceActive, model.ResourceArchived}).Error; err != nil {
				return cleanupLeaseError(err)
			}
		}
		if err := cleanupLeaseQuery(tx.Clauses(clause.Locking{Strength: "UPDATE"}), w, lease).Take(&job).Error; err != nil {
			return cleanupLeaseError(err)
		}
		updates := map[string]any{"connection_epoch": 0, "lease_until": store.NowPlusSeconds(tx, 5)}
		switch {
		case result.ErrorCode != "":
			updates["state"], updates["error_code"] = CleanupFailed, result.ErrorCode
			if job.DeploymentName == "" {
				if err := audit.Record(tx, job.CreatedBy, "application.cleanup.failed", "application_cleanup_job", job.ID, &job.WorkspaceID, &job.ApplicationID); err != nil {
					return err
				}
			} else {
				if err := audit.RecordWithMetadata(tx, job.CreatedBy, "application.deployment.cleanup.failed", "application_cleanup_job", job.ID, &job.WorkspaceID, &job.ApplicationID, map[string]any{
					"deployment_slug": job.DeploymentName,
					"error_code":      result.ErrorCode,
				}); err != nil {
					return err
				}
			}
		case result.Done && result.HasVolumes:
			if job.DeleteVolumes {
				return authorization.ErrInvalid
			}
			updates["state"] = CleanupWaitingVolumes
		case result.Done:
			if job.DeploymentName == "" {
				// Terminal completion: mark the application DELETED, record the
				// audit fact, then drop the finished job row in the same
				// transaction — audit_events keeps the history while the jobs
				// table only tracks in-flight cleanup work (requested_by is gone;
				// created_by identifies the originating administrator).
				if err := markDeleted(tx, row, job.CreatedBy); err != nil {
					return err
				}
			} else {
				var dep appDeploymentRecord
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
					Where("application_id = ? AND slug = ? AND cluster_id = ? AND status = ?", job.ApplicationID, job.DeploymentName, job.ClusterID, AppDeploymentDeleting).
					Take(&dep).Error; err != nil {
					return cleanupLeaseError(err)
				}
				if err := tx.Exec("DELETE FROM application_runtime_states WHERE workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", dep.WorkspaceID, dep.ApplicationID, dep.EnvironmentID, dep.Slug).Error; err != nil {
					return err
				}
				if err := tx.Exec("DELETE FROM application_domain_claims WHERE workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", dep.WorkspaceID, dep.ApplicationID, dep.EnvironmentID, dep.Slug).Error; err != nil {
					return err
				}
				if err := tx.Exec("DELETE FROM runtime_config_revisions WHERE workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", dep.WorkspaceID, dep.ApplicationID, dep.EnvironmentID, dep.Slug).Error; err != nil {
					return err
				}
				if err := tx.Delete(&dep).Error; err != nil {
					return err
				}
				if err := audit.RecordWithMetadata(tx, job.CreatedBy, "application.deployment.deleted", "application_deployment", dep.ID, &job.WorkspaceID, &job.ApplicationID, map[string]any{
					"environment_id":  dep.EnvironmentID,
					"cluster_id":      dep.ClusterID,
					"deployment_slug": dep.Slug,
				}); err != nil {
					return err
				}
			}
			deleted := tx.Where("id = ?", job.ID).Delete(&cleanupJob{})
			if deleted.Error != nil {
				return deleted.Error
			}
			if deleted.RowsAffected != 1 {
				return authorization.ErrConflict
			}
			return nil
		}
		return tx.Model(&job).Updates(updates).Error
	})
}

func validCleanupError(code string) bool {
	switch code {
	case "OWNERSHIP_CONFLICT", "PERMISSION_DENIED", "KUBERNETES_UNAVAILABLE":
		return true
	}
	return false
}
