package application

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Service) ListArchived(ctx context.Context, p authorization.Principal, ws string, limit int, cursor string) (Page, error) {
	result := Page{Items: []View{}}
	scope := "archived-applications:" + ws + ":" + p.UserID
	limit, after, err := store.ParseIDPage(limit, cursor, scope)
	if err != nil {
		return result, authorization.ErrInvalid
	}
	// Read-only listing: a shared (non-exclusive) Access lock avoids queueing
	// behind exclusive permission mutations; no auth/membership fact changes here.
	err = s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.Access.RequireWorkspaceAdminRead(tx, current, ws); err != nil {
			return err
		}
		if !current.HasScope(authscope.ScopeAppRead) {
			return authorization.ScopeDeniedError{Required: authscope.ScopeAppRead}
		}
		var rows []model.Application
		query := tx.Where("workspace_id = ? AND status = ?", ws, model.ResourceArchived)
		if after != "" {
			query = query.Where("id > ?", after)
		}
		if err := query.Order("id ASC").Limit(limit + 1).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > limit {
			result.NextCursor = store.NextCursor(scope, rows[limit-1].ID)
			rows = rows[:limit]
		}
		for _, row := range rows {
			value := s.view(row, "", current)
			var job cleanupJob
			err := tx.Where("workspace_id = ? AND application_id = ? AND deployment_id IS NULL", ws, row.ID).Order("CASE WHEN state = 'FAILED' THEN 1 WHEN state = 'WAITING_VOLUMES' THEN 2 ELSE 3 END, id").Take(&job).Error
			switch {
			case err == nil:
				value.DeletionState = job.State
				value.DeletionError = job.ErrorCode
				value.DeletingVolumes = job.DeleteVolumes
			case errors.Is(err, gorm.ErrRecordNotFound):
				_, targetErr := s.cleanupTargets(tx, ws, row.ID)
				if errors.Is(targetErr, authorization.ErrConflict) {
					value.DeletionState = CleanupWaitingBuilds
				} else if targetErr != nil {
					return targetErr
				} else {
					value.DeletionReady = true
				}
			default:
				return err
			}
			result.Items = append(result.Items, value)
		}
		return nil
	})
	return result, err
}

func (s *Service) cleanupTargets(tx *gorm.DB, ws, id string) (map[string]string, error) {
	clusters, err := s.Builds.CleanupBuildClusters(tx, ws, id)
	if err != nil {
		return nil, err
	}
	targets, err := s.Runtimes.CleanupPlacements(tx, ws, id)
	if err != nil {
		return nil, err
	}
	if targets == nil {
		targets = make(map[string]string)
	}
	for _, cluster := range clusters {
		if _, ok := targets[cluster]; !ok {
			targets[cluster] = ""
		}
	}
	return targets, nil
}

// Delete 直接删除无需资源清理的应用，或受理保留持久卷的清理任务。
func (s *Service) Delete(ctx context.Context, p authorization.Principal, ws, id string, expectedRevision int64) (string, error) {
	return s.requestDeletion(ctx, p, ws, id, expectedRevision, false, "")
}

func (s *Service) DeleteVolumes(ctx context.Context, p authorization.Principal, ws, id string, expectedRevision int64, confirmation string) (string, error) {
	return s.requestDeletion(ctx, p, ws, id, expectedRevision, true, confirmation)
}

func (s *Service) requestDeletion(ctx context.Context, p authorization.Principal, ws, id string, expectedRevision int64, volumes bool, confirmation string) (string, error) {
	if id == "" || expectedRevision < 1 {
		return "", authorization.ErrInvalid
	}
	var state string
	err := s.Access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if err := s.Access.RequireWorkspaceAdminScope(tx, current, ws, authscope.ScopeAppManage); err != nil {
			return err
		}
		// 与空间归档在同一行上串行，防止开始清理后失去人工确认入口。
		var space model.Workspace
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Take(&space, "id = ? AND status = ?", ws, model.ResourceActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		var row model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&row, "workspace_id = ? AND id = ?", ws, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if volumes && confirmation != row.Name {
			return fmt.Errorf("%w: 请输入准确的应用名称以确认删除持久卷", authorization.ErrInvalid)
		}
		if row.Status == model.ApplicationDeleted && row.Revision-1 == expectedRevision {
			state = CleanupDeleted
			return nil
		}
		if row.Status != model.ResourceArchived || row.Revision != expectedRevision {
			return authorization.ErrConflict
		}
		if err := checkBackupRecords(tx, id, ""); err != nil {
			return err
		}
		var jobs []cleanupJob
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("workspace_id = ? AND application_id = ?", ws, id).Order("id").Find(&jobs).Error; err != nil {
			return err
		}
		if len(jobs) > 0 {
			state = CleanupPending
			matched := false
			for _, job := range jobs {
				if job.DeploymentID != nil {
					return authorization.ErrConflict
				}
				if job.State == CleanupPending && job.DeleteVolumes == volumes {
					matched = true
				}
				retry := job.State == CleanupFailed && job.DeleteVolumes == volumes
				if !retry && !(volumes && job.State == CleanupWaitingVolumes) {
					if job.State == CleanupFailed {
						state = CleanupFailed
					} else if job.State == CleanupWaitingVolumes && state != CleanupFailed {
						state = CleanupWaitingVolumes
					}
					continue
				}
				matched = true
				if err := tx.Model(&job).Updates(map[string]any{"state": CleanupPending, "delete_volumes": volumes, "updated_by": current.UserID, "error_code": "", "connection_epoch": 0, "lease_until": gorm.Expr("CURRENT_TIMESTAMP")}).Error; err != nil {
					return err
				}
				if err := recordCleanupRequest(tx, job, current.UserID, volumes); err != nil {
					return err
				}
			}
			if volumes && !matched {
				return authorization.ErrConflict
			}
			return nil
		}
		if volumes {
			return authorization.ErrConflict
		}
		targets, err := s.cleanupTargets(tx, ws, id)
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			state = CleanupDeleted
			return s.markDeleted(tx, row, current.UserID)
		}
		for _, cluster := range slices.Sorted(maps.Keys(targets)) {
			uid := targets[cluster]
			job := cleanupJob{WorkspaceID: ws, ApplicationID: id, ClusterID: cluster, ClusterUID: uid, CreatedBy: current.UserID, State: CleanupPending}
			if err := tx.Create(&job).Error; err != nil {
				return err
			}
			if err := recordCleanupRequest(tx, job, current.UserID, false); err != nil {
				return err
			}
		}
		state = CleanupPending
		return nil
	})
	return state, err
}

func recordCleanupRequest(tx *gorm.DB, job cleanupJob, actor string, volumes bool) error {
	action := "application.cleanup.request"
	if volumes {
		action = "application.cleanup.volumes.request"
	}
	return audit.Record(tx, actor, action, "application_cleanup_job", job.ID, &job.WorkspaceID, &job.ApplicationID)
}

// markDeleted marks the application DELETED, removes its child tables and
// strips its entries from every shared-variable consumer allowlist inside the
// caller's transaction, all before the audit event. The caller already holds
// the applications row lock (deletion request and async cleanup completion
// share this path), so the shared-variable cleanup keeps the strict
// workspaces → applications → shared_variables lock order.
func (s *Service) markDeleted(tx *gorm.DB, row model.Application, actor string) error {
	if err := tx.Model(&row).Updates(map[string]any{"status": model.ApplicationDeleted, "revision": row.Revision + 1}).Error; err != nil {
		return err
	}
	for _, table := range []string{"application_domain_claims", "application_runtime_states", "runtime_config_revisions", "database_backup_policies", "application_deployments", "application_environments"} {
		if err := tx.Exec("DELETE FROM "+table+" WHERE workspace_id = ? AND application_id = ?", row.WorkspaceID, row.ID).Error; err != nil {
			return err
		}
	}
	if s.SharedVariableCleanup != nil {
		if err := s.SharedVariableCleanup.RemoveApplicationAuthorizationsInTx(tx, row.WorkspaceID, row.ID); err != nil {
			return err
		}
	}
	return audit.Record(tx, actor, "application.delete", "application", row.ID, &row.WorkspaceID, &row.ID)
}
