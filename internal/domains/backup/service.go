package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/cronexpr"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Config wires the backup domain to its collaborators. Store may be nil in
// deployments without object storage (backup operations then fail with
// ErrUnavailable); Catalog is required.
type Config struct {
	DB             *gorm.DB
	Access         *authorization.Access
	Catalog        *catalogdomain.Service
	RuntimeConfigs *runtimeconfig.Service
	Store          objectstore.Store
	Box            *security.SecretBox
}

// Service schedules and executes application database backups and restores.
type Service struct {
	db             *gorm.DB
	access         *authorization.Access
	catalog        *catalogdomain.Service
	runtimeConfigs *runtimeconfig.Service
	store          objectstore.Store
	box            *security.SecretBox
}

// NewService validates the required collaborators and returns the domain
// service. The SecretBox is mandatory: every dispatch carries a signed
// transfer grant.
func NewService(cfg Config) (*Service, error) {
	if cfg.Catalog == nil {
		return nil, errors.New("backup service requires the catalog")
	}
	if cfg.DB == nil {
		return nil, errors.New("backup service requires a database handle")
	}
	if cfg.Access == nil {
		return nil, errors.New("backup service requires the authorization kernel")
	}
	if cfg.Box == nil {
		return nil, errors.New("backup service requires the secret box for transfer grants")
	}
	return &Service{
		db:             cfg.DB,
		access:         cfg.Access,
		catalog:        cfg.Catalog,
		runtimeConfigs: cfg.RuntimeConfigs,
		store:          cfg.Store,
		box:            cfg.Box,
	}, nil
}

// unsupportedReason is returned for every template without a backup
// declaration.
const unsupportedReason = "当前应用不是受支持的数据库模板（仅支持 PostgreSQL / MySQL / Redis）"

func (s *Service) lookupTemplate(ctx context.Context, slug string) (catalog.Template, bool, error) {
	if slug == "" {
		return catalog.Template{}, false, nil
	}
	entry, found, err := s.catalog.Lookup(ctx, slug)
	return entry.Spec, found, err
}

// backupSpecOf extracts the BackupSpec of a supported template.
func backupSpecOf(tmpl catalog.Template) (catalog.BackupSpec, bool) {
	if tmpl.Backup == nil || tmpl.Backup.Engine == "" {
		return catalog.BackupSpec{}, false
	}
	return *tmpl.Backup, true
}

// engineExtension maps a backup engine to the payload file extension of its
// object key.
func engineExtension(engine string) string {
	switch engine {
	case catalog.BackupEnginePostgres:
		return "dump"
	case catalog.BackupEngineMySQL:
		return "sql.gz"
	case catalog.BackupEngineRedis:
		return "redis.gz"
	default:
		return "bin"
	}
}

type target struct {
	ID, EnvironmentID, EnvironmentSlug, Slug, ClusterID, ImageRef string
	RuntimeConfigRevision                                         int64
}

func resolveTarget(tx *gorm.DB, ws, app, id string, enabled bool) (target, error) {
	var t target
	if !store.ValidID(id) {
		return t, authorization.ErrNotFound
	}
	err := tx.Table("application_deployments d").Select("d.id,d.slug,d.environment_id,e.slug AS environment_slug,d.cluster_id").
		Joins("JOIN environments e ON e.id=d.environment_id").
		Where("d.workspace_id = ? AND d.application_id = ? AND d.id = ?", ws, app, id).Take(&t).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return t, authorization.ErrNotFound
	}
	if err != nil {
		return t, err
	}
	if enabled {
		slot, err := inventory.ResolveDeployment(tx, ws, app, t.EnvironmentID, t.Slug, true)
		if err != nil {
			return t, err
		}
		if slot.ID != id {
			return t, authorization.ErrConflict
		}
	}
	return t, nil
}

// A backup utility must use the same image, credentials and cluster as the
// serving release. A newer failed rollout or a draft must never supply them.
func servingTarget(tx *gorm.DB, ws, app, id string) (target, error) {
	t, err := resolveTarget(tx, ws, app, id, true)
	if err != nil {
		return t, err
	}
	var release struct {
		ImageRef              string
		RuntimeConfigRevision int64
	}
	err = tx.Table("application_runtime_states s").Select("r.image_ref,r.runtime_config_revision").
		Joins("JOIN application_releases r ON r.id=s.serving_release_id AND r.deployment_id=s.deployment_id AND r.application_id=s.application_id AND r.workspace_id=s.workspace_id AND r.environment_id=s.environment_id").
		Where("s.workspace_id=? AND s.application_id=? AND s.deployment_id=? AND s.environment_id=? AND s.cluster_id=? AND s.desired_state='RUN' AND s.active_operation_id IS NULL AND r.image_ref<>''", ws, app, id, t.EnvironmentID, t.ClusterID).Take(&release).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return t, fmt.Errorf("%w: 目标部署没有可用的服务版本", authorization.ErrInvalid)
	}
	t.ImageRef, t.RuntimeConfigRevision = release.ImageRef, release.RuntimeConfigRevision
	return t, err
}

func objectKeyFor(ws, app, deploymentID, recordID, engine string) string {
	return fmt.Sprintf("backups/%s/%s/%s/%s.%s", ws, app, deploymentID, recordID, engineExtension(engine))
}

// policyView projects a policy row onto its public view.
func policyView(row policyRecord) PolicyView {
	return PolicyView{
		ID: row.ID, WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID,
		EnvironmentID: row.EnvironmentID, DeploymentID: row.DeploymentID, Engine: row.Engine, Enabled: row.Enabled,
		CronExpr: row.CronExpr, RetentionCount: row.RetentionCount, NextRunAt: row.NextRunAt,
		LastEvaluatedAt: row.LastEvaluatedAt, Revision: row.Revision, UpdatedAt: row.UpdatedAt,
	}
}

// backupView projects a backup row onto its public view.
func backupView(row backupRecord) BackupView {
	var policyID string
	trigger := TriggerManual
	if row.PolicyID != nil {
		policyID = *row.PolicyID
		trigger = TriggerScheduled
	}
	return BackupView{
		ID: row.ID, WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID,
		EnvironmentID: row.EnvironmentID, DeploymentID: row.DeploymentID, PolicyID: policyID, ClusterID: row.ClusterID,
		TriggerType: trigger, Engine: row.Engine, State: row.State,
		ObjectKey: row.ObjectKey, SHA256: row.SHA256, ErrorMessage: row.ErrorMessage,
		SizeBytes: row.SizeBytes, CreatedAt: row.CreatedAt, StartedAt: row.StartedAt,
		FinishedAt: row.FinishedAt,
	}
}

// restoreView projects a restore row onto its public view.
func restoreView(row restoreRecord) RestoreView {
	return RestoreView{
		ID: row.ID, WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID,
		EnvironmentID: row.EnvironmentID, DeploymentID: row.DeploymentID, BackupID: row.BackupID, ClusterID: row.ClusterID,
		Engine: row.Engine, State: row.State, ErrorMessage: row.ErrorMessage,
		CreatedAt: row.CreatedAt, StartedAt: row.StartedAt, FinishedAt: row.FinishedAt,
	}
}

// truncateMessage bounds a stored error message to limit runes so worker
// payloads can never blow up the column or the UI.
func truncateMessage(message string, limit int) string {
	if utf8.RuneCountInString(message) <= limit {
		return message
	}
	runes := []rune(message)
	return string(runes[:limit])
}

// rejectIfBusy fails with ErrBusy while any backup or restore of the
// application in the target deployment is still QUEUED or RUNNING. Callers
// must already serialize concurrent mutations on the applications row lock.
func rejectIfBusy(tx *gorm.DB, applicationID, deploymentID string) error {
	var active int64
	if err := tx.Model(&backupRecord{}).Where("application_id = ? AND deployment_id = ? AND state IN ('QUEUED','RUNNING')", applicationID, deploymentID).Count(&active).Error; err != nil {
		return err
	}
	if active > 0 {
		return ErrBusy
	}
	if err := tx.Model(&restoreRecord{}).Where("application_id = ? AND deployment_id = ? AND state IN ('QUEUED','RUNNING')", applicationID, deploymentID).Count(&active).Error; err != nil {
		return err
	}
	if active > 0 {
		return ErrBusy
	}
	return nil
}

// lockApplication locks the applications row FOR UPDATE so concurrent
// backup/restore creations (and scheduled sweeps) serialize on the same
// single-task guard, mirroring the build domain's acceptance lock.
func lockApplication(tx *gorm.DB, workspaceID, applicationID string) (model.Application, error) {
	var application model.Application
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		First(&application, "id = ? AND workspace_id = ? AND status = ?", applicationID, workspaceID, model.ResourceActive).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return model.Application{}, authorization.ErrNotFound
	}
	return application, err
}

// GetPolicy reports backup support for the application's template and
// the currently configured policy in the specified deployment. Requires
// runtime:read.
func (s *Service) GetPolicy(ctx context.Context, p authorization.Principal, workspaceID, applicationID, deploymentID string) (PolicySupport, error) {
	var out PolicySupport
	err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		application, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeRead)
		if err != nil {
			return err
		}
		if _, err := resolveTarget(tx, workspaceID, applicationID, deploymentID, false); err != nil {
			return err
		}
		tmpl, found, err := s.lookupTemplate(ctx, application.TemplateID)
		if err != nil {
			return err
		}
		spec, supported := backupSpecOf(tmpl)
		if !found || !supported {
			out = PolicySupport{Supported: false, UnsupportedReason: unsupportedReason}
			return nil
		}
		out = PolicySupport{Supported: true, Engine: spec.Engine}
		var row policyRecord
		err = tx.First(&row, "workspace_id = ? AND application_id = ? AND deployment_id = ?", workspaceID, applicationID, deploymentID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		view := policyView(row)
		out.Policy = &view
		return nil
	})
	return out, err
}

// nextRunAfter parses the schedule and returns its first occurrence strictly
// after now; authorization.ErrInvalid when the expression never fires.
func nextRunAfter(expr string, now time.Time) (*time.Time, error) {
	schedule, err := cronexpr.Parse(expr)
	if err != nil {
		return nil, fmt.Errorf("%w: 定时表达式无效: %v", authorization.ErrInvalid, err)
	}
	next := schedule.Next(now.UTC())
	if next.IsZero() {
		return nil, fmt.Errorf("%w: 定时表达式在可预见的未来不会触发", authorization.ErrInvalid)
	}
	return &next, nil
}

// SavePolicy creates or updates the application's backup policy in the
// specified deployment with an optimistic revision lock. Requires runtime:write.
func (s *Service) SavePolicy(ctx context.Context, p authorization.Principal, workspaceID, applicationID, deploymentID string, input SavePolicyInput) (PolicyView, error) {
	var out PolicyView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		application, _, err := s.access.ApplicationWithScope(tx, current, workspaceID, applicationID, authorization.RuntimeWrite, authscope.ScopeAppConfig)
		if err != nil {
			return err
		}
		if _, err := lockApplication(tx, workspaceID, applicationID); err != nil {
			return err
		}
		slot, err := resolveTarget(tx, workspaceID, applicationID, deploymentID, input.Enabled)
		if err != nil {
			return err
		}
		tmpl, found, err := s.lookupTemplate(ctx, application.TemplateID)
		if err != nil {
			return err
		}
		spec, supported := backupSpecOf(tmpl)
		if !found || !supported {
			return ErrUnsupported
		}
		if input.RetentionCount < 1 || input.RetentionCount > 90 {
			return fmt.Errorf("%w: 保留份数必须在 1～90 之间", authorization.ErrInvalid)
		}
		if err := cronexpr.ValidateMinInterval(input.CronExpr, MinBackupInterval); err != nil {
			return fmt.Errorf("%w: 定时表达式无效: %v", authorization.ErrInvalid, err)
		}
		var next *time.Time
		if input.Enabled {
			if next, err = nextRunAfter(input.CronExpr, time.Now()); err != nil {
				return err
			}
		}
		var row policyRecord
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "workspace_id = ? AND application_id = ? AND deployment_id = ?", workspaceID, applicationID, deploymentID).Error
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			if input.ExpectedRevision != 0 {
				return fmt.Errorf("%w: 备份策略已被其他人创建，请刷新后重试", authorization.ErrConflict)
			}
			id, err := store.NextID(tx, "database_backup_policies")
			if err != nil {
				return err
			}
			row = policyRecord{
				ID: id, WorkspaceID: workspaceID, ApplicationID: applicationID,
				EnvironmentID: slot.EnvironmentID, DeploymentID: deploymentID, Engine: spec.Engine, Enabled: input.Enabled,
				CronExpr: input.CronExpr, RetentionCount: input.RetentionCount,
				NextRunAt: next, Revision: 1,
			}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if row.Revision != input.ExpectedRevision {
				return fmt.Errorf("%w: 备份策略已更新，请刷新后重试", authorization.ErrConflict)
			}
			row.Engine = spec.Engine
			row.Enabled = input.Enabled
			row.CronExpr = input.CronExpr
			row.RetentionCount = input.RetentionCount
			row.NextRunAt = next
			row.Revision++
			if err := tx.Save(&row).Error; err != nil {
				return err
			}
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "application.backup.policy.save", "database_backup_policy", row.ID, &workspaceID, &applicationID, map[string]any{"deployment_id": deploymentID}); err != nil {
			return err
		}
		out = policyView(row)
		return nil
	})
	return out, err
}

// CreateBackup queues one manual backup for the application in the
// specified deployment. Requires runtime:write and a configured object store;
// at most one backup or restore may be active per deployment.
func (s *Service) CreateBackup(ctx context.Context, p authorization.Principal, workspaceID, applicationID, deploymentID string) (BackupView, error) {
	var out BackupView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		application, _, err := s.access.ApplicationWithScope(tx, current, workspaceID, applicationID, authorization.RuntimeWrite, authscope.ScopeAppConfig)
		if err != nil {
			return err
		}

		tmpl, found, err := s.lookupTemplate(ctx, application.TemplateID)
		if err != nil {
			return err
		}
		spec, supported := backupSpecOf(tmpl)
		if !found || !supported {
			return ErrUnsupported
		}
		if s.store == nil {
			return ErrUnavailable
		}
		if _, err := lockApplication(tx, workspaceID, applicationID); err != nil {
			return err
		}
		slot, err := servingTarget(tx, workspaceID, applicationID, deploymentID)
		if err != nil {
			return err
		}
		if err := rejectIfBusy(tx, applicationID, deploymentID); err != nil {
			return err
		}
		// The object key embeds the record id, so the id is reserved from the
		// identity sequence before the single INSERT (buildsecret precedent).
		id, err := store.NextID(tx, "database_backups")
		if err != nil {
			return err
		}
		row := backupRecord{
			ID: id, WorkspaceID: workspaceID, ApplicationID: applicationID,
			EnvironmentID: slot.EnvironmentID, DeploymentID: deploymentID, ClusterID: slot.ClusterID, Engine: spec.Engine,
			State: StateQueued, ObjectKey: objectKeyFor(workspaceID, applicationID, deploymentID, id, spec.Engine),
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "application.backup.create", "database_backup", row.ID, &workspaceID, &applicationID, map[string]any{"deployment_id": deploymentID}); err != nil {
			return err
		}
		out = backupView(row)
		return nil
	})
	return out, err
}

// ListBackups returns the application's backups in the specified
// deployment (newest first), excluding DELETED rows. Requires runtime:read.
func (s *Service) ListBackups(ctx context.Context, p authorization.Principal, workspaceID, applicationID, deploymentID string, limit int, cursor string) (BackupPage, error) {
	result := BackupPage{Items: []BackupView{}}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeRead); err != nil {
			return err
		}
		if _, err := resolveTarget(tx, workspaceID, applicationID, deploymentID, false); err != nil {
			return err
		}
		scope := "database-backups:" + workspaceID + ":" + applicationID + ":" + deploymentID
		bound, after, err := store.ParseIDPage(limit, cursor, scope)
		if err != nil {
			return authorization.ErrInvalid
		}
		query := tx.Model(&backupRecord{}).
			Where("workspace_id = ? AND application_id = ? AND deployment_id = ? AND state <> ?", workspaceID, applicationID, deploymentID, StateDeleted)
		if after != "" {
			// Descending cursor: the next page continues strictly below the
			// last returned id (no offset scans).
			query = query.Where("id < ?", after)
		}
		var rows []backupRecord
		if err := query.Order("id DESC").Limit(bound + 1).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > bound {
			result.NextCursor = store.NextCursor(scope, rows[bound-1].ID)
			rows = rows[:bound]
		}
		for _, row := range rows {
			result.Items = append(result.Items, backupView(row))
		}
		return nil
	})
	return result, err
}

// DeleteBackup removes one backup payload in the specified deployment
// from the object store and marks the row DELETED. Active tasks are refused;
// repeated deletion is idempotent. Requires runtime:write.
func (s *Service) DeleteBackup(ctx context.Context, p authorization.Principal, workspaceID, applicationID, deploymentID, backupID string) error {
	if !store.ValidID(backupID) {
		return authorization.ErrInvalid
	}
	var objectKey string
	var actorID string
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.ApplicationWithScope(tx, current, workspaceID, applicationID, authorization.RuntimeWrite, authscope.ScopeAppConfig); err != nil {
			return err
		}
		if _, err := lockApplication(tx, workspaceID, applicationID); err != nil {
			return err
		}
		if _, err := resolveTarget(tx, workspaceID, applicationID, deploymentID, false); err != nil {
			return err
		}
		var row backupRecord
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&row, "id = ? AND workspace_id = ? AND application_id = ? AND deployment_id = ?", backupID, workspaceID, applicationID, deploymentID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return authorization.ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.State == StateDeleted {
			return nil
		}
		if row.State == StateQueued || row.State == StateRunning {
			return ErrBusy
		}
		var active int64
		if err := tx.Model(&restoreRecord{}).Where("backup_id=? AND state IN ('QUEUED','RUNNING')", backupID).Count(&active).Error; err != nil {
			return err
		}
		if active > 0 {
			return ErrBusy
		}
		objectKey = row.ObjectKey
		actorID = current.UserID
		return tx.Model(&backupRecord{}).Where("id = ?", row.ID).
			Updates(map[string]any{"state": StateDeleting}).Error
	})
	if err != nil {
		return err
	}
	if objectKey != "" && s.store != nil {
		// Store.Delete already treats a missing object as success.
		if err := s.store.Delete(ctx, objectKey); err != nil {
			return err
		}
	}
	return s.db.WithContext(store.WithActor(ctx, actorID)).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&backupRecord{}).
			Where("id = ? AND state = ?", backupID, StateDeleting).
			Updates(map[string]any{"state": StateDeleted, "size_bytes": 0})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return nil // another deletion path already finalized the row
		}
		return audit.RecordWithMetadata(tx, actorID, "application.backup.delete", "database_backup", backupID, &workspaceID, &applicationID, map[string]any{"deployment_id": deploymentID})
	})
}

// CreateRestore queues a one-click restore of a succeeded backup within
// the specified deployment after the user typed the application name as
// confirmation. Requires runtime:write.
func (s *Service) CreateRestore(ctx context.Context, p authorization.Principal, workspaceID, applicationID, deploymentID, backupID, confirmation string) (RestoreView, error) {
	if !store.ValidID(backupID) {
		return RestoreView{}, fmt.Errorf("%w: 备份不存在或不可恢复", authorization.ErrInvalid)
	}
	var out RestoreView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		application, _, err := s.access.ApplicationWithScope(tx, current, workspaceID, applicationID, authorization.RuntimeWrite, authscope.ScopeAppConfig)
		if err != nil {
			return err
		}

		if strings.TrimSpace(confirmation) != application.Name {
			return fmt.Errorf("%w: 恢复确认失败：请输入准确的应用名称以确认覆盖当前数据", authorization.ErrInvalid)
		}
		if s.store == nil {
			return ErrUnavailable
		}
		if !store.ValidID(deploymentID) {
			return authorization.ErrNotFound
		}
		if _, err := lockApplication(tx, workspaceID, applicationID); err != nil {
			return err
		}
		var backup backupRecord
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&backup, "id = ? AND workspace_id = ? AND application_id = ? AND deployment_id = ?", backupID, workspaceID, applicationID, deploymentID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && (backup.State != StateSucceeded || backup.ObjectKey == "" || backup.SHA256 == "")) {
			return fmt.Errorf("%w: 备份不存在或尚未完成，无法恢复", authorization.ErrInvalid)
		}
		if err != nil {
			return err
		}
		if err := rejectIfBusy(tx, applicationID, deploymentID); err != nil {
			return err
		}
		slot, err := servingTarget(tx, workspaceID, applicationID, deploymentID)
		if err != nil {
			return err
		}
		if slot.ClusterID != backup.ClusterID || slot.EnvironmentID != backup.EnvironmentID {
			return authorization.ErrConflict
		}
		id, err := store.NextID(tx, "database_restores")
		if err != nil {
			return err
		}
		row := restoreRecord{
			ID: id, WorkspaceID: workspaceID, ApplicationID: applicationID,
			EnvironmentID: slot.EnvironmentID, DeploymentID: deploymentID, BackupID: backup.ID, ClusterID: slot.ClusterID,
			Engine: backup.Engine, State: StateQueued,
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "application.backup.restore", "database_restore", row.ID, &workspaceID, &applicationID, map[string]any{"backup_id": backup.ID, "deployment_id": deploymentID}); err != nil {
			return err
		}
		out = restoreView(row)
		return nil
	})
	return out, err
}

// ListRestores returns the application's restore history in the
// specified deployment (newest first). Requires runtime:read.
func (s *Service) ListRestores(ctx context.Context, p authorization.Principal, workspaceID, applicationID, deploymentID string, limit int, cursor string) (RestorePage, error) {
	result := RestorePage{Items: []RestoreView{}}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeRead); err != nil {
			return err
		}
		if _, err := resolveTarget(tx, workspaceID, applicationID, deploymentID, false); err != nil {
			return err
		}
		scope := "database-restores:" + workspaceID + ":" + applicationID + ":" + deploymentID
		bound, after, err := store.ParseIDPage(limit, cursor, scope)
		if err != nil {
			return authorization.ErrInvalid
		}
		query := tx.Model(&restoreRecord{}).
			Where("workspace_id = ? AND application_id = ? AND deployment_id = ?", workspaceID, applicationID, deploymentID)
		if after != "" {
			query = query.Where("id < ?", after)
		}
		var rows []restoreRecord
		if err := query.Order("id DESC").Limit(bound + 1).Find(&rows).Error; err != nil {
			return err
		}
		if len(rows) > bound {
			result.NextCursor = store.NextCursor(scope, rows[bound-1].ID)
			rows = rows[:bound]
		}
		for _, row := range rows {
			result.Items = append(result.Items, restoreView(row))
		}
		return nil
	})
	return result, err
}

// ScheduleDue advances every enabled policy whose next run is due and queues
// one SCHEDULED backup per policy. Applications that are gone or already
// busy skip backup creation while their schedule still advances. It returns
// the number of created backup rows.
func (s *Service) ScheduleDue(ctx context.Context, now time.Time, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	var candidates []policyRecord
	if err := s.db.WithContext(ctx).
		Where("enabled = TRUE AND next_run_at <= ?", now.UTC()).
		Order("next_run_at, id").Limit(limit).Find(&candidates).Error; err != nil {
		return 0, err
	}
	created := 0
	for _, candidate := range candidates {
		n, err := s.scheduleOne(ctx, candidate, now.UTC())
		if err != nil {
			return created, err
		}
		created += n
	}
	return created, nil
}

// scheduleOne locks one due policy (SKIP LOCKED so concurrent sweepers never
// duplicate work), advances its schedule and queues the backup when the
// application can accept one.
func (s *Service) scheduleOne(ctx context.Context, candidate policyRecord, now time.Time) (int, error) {
	created := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var app model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).Take(&app, "workspace_id=? AND id=?", candidate.WorkspaceID, candidate.ApplicationID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		var row policyRecord
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).First(&row, "id = ? AND application_id = ?", candidate.ID, candidate.ApplicationID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil // deleted between the scan and the lock
		}
		if err != nil {
			return err
		}
		if !row.Enabled || row.NextRunAt == nil || row.NextRunAt.After(now) {
			return nil // claimed by a concurrent sweeper or no longer due
		}
		schedule, err := cronexpr.Parse(row.CronExpr)
		if err != nil {
			// The write path validates every expression, so this only fires
			// on hand-corrupted rows; skip instead of spinning the sweep.
			return nil
		}
		next := schedule.Next(now)
		if next.IsZero() {
			return nil
		}
		if err := tx.Model(&policyRecord{}).Where("id = ?", row.ID).
			Updates(map[string]any{"last_evaluated_at": now, "next_run_at": next}).Error; err != nil {
			return err
		}
		if app.Status != model.ResourceActive || s.store == nil {
			return nil
		}
		if err := rejectIfBusy(tx, row.ApplicationID, row.DeploymentID); err != nil {
			if errors.Is(err, ErrBusy) {
				return nil
			}
			return err
		}
		slot, err := servingTarget(tx, row.WorkspaceID, row.ApplicationID, row.DeploymentID)
		if err != nil {
			// Skip when the deployment cannot currently run a backup so the sweep
			// keeps advancing; the next due run retries.
			if errors.Is(err, authorization.ErrInvalid) || errors.Is(err, authorization.ErrNotFound) || errors.Is(err, authorization.ErrConflict) {
				return nil
			}
			return err
		}
		id, err := store.NextID(tx, "database_backups")
		if err != nil {
			return err
		}
		policyID := row.ID
		backup := backupRecord{
			ID: id, WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID,
			EnvironmentID: slot.EnvironmentID, DeploymentID: row.DeploymentID, PolicyID: &policyID, ClusterID: slot.ClusterID,
			Engine: row.Engine, State: StateQueued,
			ObjectKey: objectKeyFor(row.WorkspaceID, row.ApplicationID, row.DeploymentID, id, row.Engine),
		}
		if err := tx.Create(&backup).Error; err != nil {
			return err
		}
		created = 1
		return audit.RecordWithMetadata(tx, "", "application.backup.create", "database_backup", backup.ID, &row.WorkspaceID, &row.ApplicationID, map[string]any{"deployment_id": row.DeploymentID, "policy_id": row.ID})
	})
	return created, err
}

// claimedTask is one row atomically moved from QUEUED to RUNNING.
type claimedTask struct {
	action  string
	backup  *backupRecord
	restore *restoreRecord
}

// ClaimPending claims up to limit QUEUED backups and restores owned by
// clusterID (FOR UPDATE SKIP LOCKED), marks them RUNNING and materializes one
// dispatch per task. Tasks whose configuration can no longer be materialized (deleted
// application, unconfirmed runtime config, missing template) are marked
// FAILED so they never loop; the remaining dispatches are returned.
func (s *Service) ClaimPending(ctx context.Context, clusterID string, limit int) ([]WorkerDispatch, error) {
	if limit <= 0 {
		return nil, nil
	}
	var claimed []claimedTask
	now := time.Now().UTC()
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var backups []backupRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("cluster_id = ? AND state = ?", clusterID, StateQueued).
			Order("id").Limit(limit).Find(&backups).Error; err != nil {
			return err
		}
		for i := range backups {
			if err := tx.Model(&backupRecord{}).Where("id = ?", backups[i].ID).
				Updates(map[string]any{"state": StateRunning, "started_at": now}).Error; err != nil {
				return err
			}
			backups[i].State = StateRunning
			started := now
			backups[i].StartedAt = &started
			claimed = append(claimed, claimedTask{action: ActionBackup, backup: &backups[i]})
		}
		remaining := limit - len(backups)
		if remaining <= 0 {
			return nil
		}
		var restores []restoreRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).
			Where("cluster_id = ? AND state = ?", clusterID, StateQueued).
			Order("id").Limit(remaining).Find(&restores).Error; err != nil {
			return err
		}
		for i := range restores {
			if err := tx.Model(&restoreRecord{}).Where("id = ?", restores[i].ID).
				Updates(map[string]any{"state": StateRunning, "started_at": now}).Error; err != nil {
				return err
			}
			restores[i].State = StateRunning
			started := now
			restores[i].StartedAt = &started
			claimed = append(claimed, claimedTask{action: ActionRestore, restore: &restores[i]})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	dispatches := make([]WorkerDispatch, 0, len(claimed))
	for _, task := range claimed {
		dispatch, err := s.buildDispatch(ctx, task, now)
		if err != nil {
			s.failClaimed(ctx, task, err.Error())
			continue
		}
		dispatches = append(dispatches, dispatch)
	}
	return dispatches, nil
}

// taskIdentity returns the common coordinates of a claimed task.
func (t claimedTask) taskIdentity() (recordID, workspaceID, applicationID, deploymentID, engine, clusterID string) {
	if t.action == ActionBackup {
		row := *t.backup
		return row.ID, row.WorkspaceID, row.ApplicationID, row.DeploymentID, row.Engine, row.ClusterID
	}
	row := *t.restore
	return row.ID, row.WorkspaceID, row.ApplicationID, row.DeploymentID, row.Engine, row.ClusterID
}

func (s *Service) buildDispatch(ctx context.Context, task claimedTask, now time.Time) (WorkerDispatch, error) {
	recordID, workspaceID, applicationID, deploymentID, engine, clusterID := task.taskIdentity()
	taskID, err := security.NewID("dbtask")
	if err != nil {
		return WorkerDispatch{}, err
	}
	var objectKey, expectedSHA256 string
	var dispatch WorkerDispatch
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		switch task.action {
		case ActionBackup:
			objectKey = task.backup.ObjectKey
		case ActionRestore:
			var backup backupRecord
			err := tx.First(&backup, "id = ? AND workspace_id = ? AND application_id = ? AND deployment_id = ? AND state = ?", task.restore.BackupID, workspaceID, applicationID, deploymentID, StateSucceeded).Error
			if err != nil {
				return fmt.Errorf("加载备份记录失败: %w", err)
			}
			objectKey, expectedSHA256 = backup.ObjectKey, backup.SHA256
		}
		var workspace model.Workspace
		if err := tx.First(&workspace, "id = ?", workspaceID).Error; err != nil {
			return fmt.Errorf("加载工作空间失败: %w", err)
		}
		var application model.Application
		if err := tx.First(&application, "id = ? AND workspace_id = ? AND status = ?", applicationID, workspaceID, model.ResourceActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return errors.New("应用不存在或已删除")
			}
			return err
		}
		slot, err := servingTarget(tx, workspaceID, applicationID, deploymentID)
		if err != nil {
			return fmt.Errorf("加载部署环境失败: %w", err)
		}
		tmpl, found, err := s.lookupTemplate(ctx, application.TemplateID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("应用模板 %q 不存在", application.TemplateID)
		}
		spec, supported := backupSpecOf(tmpl)
		if !supported {
			return fmt.Errorf("应用模板 %q 未声明数据库备份能力", application.TemplateID)
		}
		if s.runtimeConfigs == nil {
			return errors.New("运行配置服务不可用")
		}
		if slot.ClusterID != clusterID || spec.Engine != engine {
			return authorization.ErrConflict
		}
		materialized, err := s.runtimeConfigs.MaterializeForDeploymentSlot(tx, workspaceID, applicationID, slot.EnvironmentID, slot.Slug, slot.RuntimeConfigRevision)
		if err != nil {
			return fmt.Errorf("物化运行配置失败: %w", err)
		}
		token, err := s.signTransferToken(transferClaims{
			Action:        task.action,
			RecordID:      recordID,
			WorkspaceID:   workspaceID,
			ApplicationID: applicationID, DeploymentID: deploymentID,
			ObjectKey:   objectKey,
			ExpiresUnix: now.Add(TransferTokenLifetime).Unix(),
		})
		if err != nil {
			return err
		}
		transferPath := TransferUploadPath
		if task.action == ActionRestore {
			transferPath = TransferDownloadPath
		}
		dispatch = WorkerDispatch{
			TaskID:        taskID,
			RecordID:      recordID,
			Action:        task.action,
			WorkspaceID:   workspaceID,
			ApplicationID: applicationID,
			EnvironmentID: slot.EnvironmentID, DeploymentID: deploymentID,
			EnvironmentSlug: slot.EnvironmentSlug,
			SpaceSlug:       workspace.Slug,
			AppName:         application.Name,
			Engine:          engine,
			ImageRef:        slot.ImageRef,
			TargetHost:      application.Name + "-" + slot.Slug,
			TargetPort:      spec.Port,
			DBUsername:      materialized.Variables[spec.UsernameVar],
			DBPassword:      []byte(materialized.Variables[spec.PasswordVar]),
			DBName:          materialized.Variables[spec.DatabaseVar],
			TransferPath:    transferPath,
			TransferToken:   token,
			ExpectedSHA256:  expectedSHA256,
			DeadlineUnix:    now.Add(StaleTaskTimeout).Unix(),
		}
		return nil
	})
	if err != nil {
		return WorkerDispatch{}, err
	}
	return dispatch, nil
}

// failClaimed marks a claimed task FAILED with a bounded reason so it never
// re-enters the queue. Best-effort: the dispatch loop keeps going.
func (s *Service) failClaimed(ctx context.Context, task claimedTask, reason string) {
	message := truncateMessage(reason, 512)
	_ = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		if task.action == ActionBackup {
			return tx.Model(&backupRecord{}).Where("id = ? AND state = ?", task.backup.ID, StateRunning).
				Updates(map[string]any{"state": StateFailed, "error_message": message, "finished_at": now}).Error
		}
		return tx.Model(&restoreRecord{}).Where("id = ? AND state = ?", task.restore.ID, StateRunning).
			Updates(map[string]any{"state": StateFailed, "error_message": message, "finished_at": now}).Error
	})
}

// backupTerminalStates are the states that make backup completions
// idempotent.
func backupTerminal(state string) bool {
	return state == StateSucceeded || state == StateFailed || state == StateDeleted
}

// CompleteTask applies a worker's terminal report. Completions for unknown
// records, foreign clusters or non-running tasks are rejected; repeated
// completions are accepted and ignored. Successful backups additionally
// trigger best-effort retention pruning outside the completion transaction.
func (s *Service) CompleteTask(ctx context.Context, clusterID string, completion TaskCompletion) error {
	if completion.Action != ActionBackup && completion.Action != ActionRestore {
		return authorization.ErrInvalid
	}
	if !store.ValidID(completion.RecordID) {
		return authorization.ErrInvalid
	}
	pruneWorkspace, pruneApplication, pruneDeploymentID := "", "", ""
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		switch completion.Action {
		case ActionBackup:
			var row backupRecord
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", completion.RecordID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			if err != nil {
				return err
			}
			if row.ClusterID != clusterID {
				return authorization.ErrNotFound
			}
			if backupTerminal(row.State) {
				return nil // idempotent replay
			}
			if row.State != StateRunning {
				return fmt.Errorf("%w: 备份任务不在执行中", authorization.ErrInvalid)
			}
			if completion.OK {
				// UploadTransfer pins size and digest server-side; the worker
				// report wins when it carries observed values.
				size := completion.SizeBytes
				if size == 0 {
					size = row.SizeBytes
				}
				if size <= 0 {
					return fmt.Errorf("%w: 备份结果大小必须大于 0", authorization.ErrInvalid)
				}
				digest := completion.SHA256
				if digest == "" {
					digest = row.SHA256
				}
				if err := tx.Model(&backupRecord{}).Where("id = ?", row.ID).
					Updates(map[string]any{
						"state": StateSucceeded, "finished_at": now,
						"size_bytes": size, "sha256": digest, "error_message": "",
					}).Error; err != nil {
					return err
				}
				pruneWorkspace, pruneApplication, pruneDeploymentID = row.WorkspaceID, row.ApplicationID, row.DeploymentID
				return nil
			}
			return tx.Model(&backupRecord{}).Where("id = ?", row.ID).
				Updates(map[string]any{
					"state": StateFailed, "finished_at": now,
					"error_message": truncateMessage(completion.Message, 512),
				}).Error
		default:
			var row restoreRecord
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", completion.RecordID).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			if err != nil {
				return err
			}
			if row.ClusterID != clusterID {
				return authorization.ErrNotFound
			}
			if row.State == StateSucceeded || row.State == StateFailed {
				return nil // idempotent replay
			}
			if row.State != StateRunning {
				return fmt.Errorf("%w: 恢复任务不在执行中", authorization.ErrInvalid)
			}
			updates := map[string]any{"finished_at": now}
			if completion.OK {
				updates["state"] = StateSucceeded
				updates["error_message"] = ""
			} else {
				updates["state"] = StateFailed
				updates["error_message"] = truncateMessage(completion.Message, 512)
			}
			return tx.Model(&restoreRecord{}).Where("id = ?", row.ID).Updates(updates).Error
		}
	})
	if err != nil {
		return err
	}
	if pruneWorkspace != "" {
		// Retention is a background nicety: never fail the completion over it.
		s.pruneRetention(ctx, pruneWorkspace, pruneApplication, pruneDeploymentID)
	}
	return nil
}

// pruneRetention keeps the newest RetentionCount SUCCEEDED backups of the
// application within the target deployment and removes older ones (object plus
// row bookkeeping). Best-effort: called after a successful backup completion,
// errors are swallowed and repaired by the next completion.
func (s *Service) pruneRetention(ctx context.Context, workspaceID, applicationID, deploymentID string) {
	type staleItem struct {
		id  string
		key string
	}
	var staleItems []staleItem
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if _, err := lockApplication(tx, workspaceID, applicationID); err != nil {
			return err
		}
		if err := rejectIfBusy(tx, applicationID, deploymentID); err != nil {
			return err
		}
		var policy policyRecord
		err := tx.First(&policy, "workspace_id = ? AND application_id = ? AND deployment_id = ?", workspaceID, applicationID, deploymentID).Error
		if err != nil {
			return err // no policy, nothing to enforce
		}
		var rows []backupRecord
		if err := tx.Where("workspace_id = ? AND application_id = ? AND deployment_id = ? AND state = ?", workspaceID, applicationID, deploymentID, StateSucceeded).
			Order("id DESC").Find(&rows).Error; err != nil {
			return err
		}
		keep := int(policy.RetentionCount)
		if keep < 1 || len(rows) <= keep {
			return nil
		}
		ids := make([]string, 0, len(rows)-keep)
		staleItems = make([]staleItem, 0, len(rows)-keep)
		for _, stale := range rows[keep:] {
			ids = append(ids, stale.ID)
			staleItems = append(staleItems, staleItem{id: stale.ID, key: stale.ObjectKey})
		}
		return tx.Model(&backupRecord{}).Where("id IN ? AND state = ?", ids, StateSucceeded).
			Updates(map[string]any{"state": StateDeleting}).Error
	}); err != nil || len(staleItems) == 0 {
		return
	}
	deletedIDs := make([]string, 0, len(staleItems))
	for _, stale := range staleItems {
		if stale.key != "" && s.store != nil {
			if err := s.store.Delete(ctx, stale.key); err != nil {
				continue
			}
		}
		deletedIDs = append(deletedIDs, stale.id)
	}
	if len(deletedIDs) == 0 {
		return
	}
	_ = s.db.WithContext(ctx).Model(&backupRecord{}).
		Where("id IN ? AND state = ?", deletedIDs, StateDeleting).
		Updates(map[string]any{"state": StateDeleted, "size_bytes": 0}).Error
}

// ReconcileStale fails every RUNNING backup or restore that has been running
// longer than StaleTaskTimeout, so a lost worker can never wedge the
// application's single-task slot. It returns the number of failed tasks.
func (s *Service) ReconcileStale(ctx context.Context, now time.Time) (int, error) {
	cutoff := now.Add(-StaleTaskTimeout)
	marked := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&backupRecord{}).
			Where("state = ? AND started_at IS NOT NULL AND started_at < ?", StateRunning, cutoff).
			Updates(map[string]any{"state": StateFailed, "error_message": "任务执行超时", "finished_at": now.UTC()})
		if result.Error != nil {
			return result.Error
		}
		marked += int(result.RowsAffected)
		result = tx.Model(&restoreRecord{}).
			Where("state = ? AND started_at IS NOT NULL AND started_at < ?", StateRunning, cutoff).
			Updates(map[string]any{"state": StateFailed, "error_message": "任务执行超时", "finished_at": now.UTC()})
		if result.Error != nil {
			return result.Error
		}
		marked += int(result.RowsAffected)
		return nil
	})
	return marked, err
}
