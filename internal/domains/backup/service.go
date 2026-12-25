package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/cronexpr"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// Config wires the backup domain to its collaborators. Store may be nil in
// deployments without object storage (backup operations then fail with
// ErrUnavailable); Catalog nil falls back to the built-in template registry.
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

// lookupTemplate resolves the application's template spec through the catalog
// domain, falling back to the built-in registry when the catalog service is
// not wired. found=false covers unknown slugs.
func (s *Service) lookupTemplate(ctx context.Context, templateID string) (catalog.Template, bool, error) {
	templateID = strings.TrimSpace(templateID)
	if templateID == "" {
		return catalog.Template{}, false, nil
	}
	if s.catalog != nil {
		entry, found, err := s.catalog.Lookup(ctx, templateID)
		if err != nil {
			return catalog.Template{}, false, err
		}
		if found {
			return entry.Spec, true, nil
		}
		return catalog.Template{}, false, nil
	}
	tmpl, found := catalog.Get(templateID)
	return tmpl, found, nil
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

// resolveEnv resolves an environment identifier (numeric ID or slug) against
// the environments table, returning (id, slug, defaultClusterID) where the
// default cluster comes from the M:N environment_clusters join table. An empty
// string or "0" resolves the built-in default environment, falling back to
// ("0", naming.DefaultEnvironmentSlug, "") when no environment row exists yet.
func resolveEnv(tx *gorm.DB, envIDOrSlug string) (id, slug, defaultClusterID string, err error) {
	envIDOrSlug = strings.TrimSpace(envIDOrSlug)
	var row struct {
		ID               string `gorm:"column:id"`
		Slug             string `gorm:"column:slug"`
		DefaultClusterID string `gorm:"column:default_cluster_id"`
	}
	if envIDOrSlug == "" || envIDOrSlug == "0" {
		err = tx.Table("environments e").
			Select("e.id, e.slug, ec.cluster_id AS default_cluster_id").
			Joins("LEFT JOIN environment_clusters ec ON ec.environment_id = e.id AND ec.is_default = TRUE").
			Where("e.is_default = ?", true).Limit(1).Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "0", naming.DefaultEnvironmentSlug, "", nil
		}
		if err != nil {
			return "", "", "", err
		}
		return row.ID, row.Slug, row.DefaultClusterID, nil
	}
	query := tx.Table("environments e").
		Select("e.id, e.slug, ec.cluster_id AS default_cluster_id").
		Joins("LEFT JOIN environment_clusters ec ON ec.environment_id = e.id AND ec.is_default = TRUE")
	if store.ValidID(envIDOrSlug) {
		query = query.Where("e.id = ?", envIDOrSlug)
	} else {
		query = query.Where("e.slug = ?", envIDOrSlug)
	}
	err = query.Limit(1).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", "", "", authorization.ErrNotFound
	}
	if err != nil {
		return "", "", "", err
	}
	return row.ID, row.Slug, row.DefaultClusterID, nil
}

// objectKeyFor builds the object-store key of one backup payload. Non-default
// environments embed environment_id so backups across environments never collide.
func objectKeyFor(workspaceID, applicationID, environmentID, recordID, engine string) string {
	if environmentID != "" && environmentID != "0" {
		return fmt.Sprintf("backups/%s/%s/%s/%s.%s", workspaceID, applicationID, environmentID, recordID, engineExtension(engine))
	}
	return fmt.Sprintf("backups/%s/%s/%s.%s", workspaceID, applicationID, recordID, engineExtension(engine))
}

// policyView projects a policy row onto its public view.
func policyView(row policyRecord) PolicyView {
	return PolicyView{
		ID: row.ID, WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID,
		EnvironmentID: row.EnvironmentID, Engine: row.Engine, Enabled: row.Enabled,
		CronExpr: row.CronExpr, RetentionCount: row.RetentionCount, NextRunAt: row.NextRunAt,
		LastRunAt: row.LastRunAt, Revision: row.Revision, UpdatedAt: row.UpdatedAt,
	}
}

// backupView projects a backup row onto its public view.
func backupView(row backupRecord) BackupView {
	var policyID string
	if row.PolicyID != nil {
		policyID = *row.PolicyID
	}
	return BackupView{
		ID: row.ID, WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID,
		EnvironmentID: row.EnvironmentID, PolicyID: policyID, ClusterID: row.ClusterID,
		TriggerType: row.TriggerType, Engine: row.Engine, State: row.State,
		ObjectKey: row.ObjectKey, SHA256: row.SHA256, ErrorMessage: row.ErrorMessage,
		SizeBytes: row.SizeBytes, CreatedAt: row.CreatedAt, StartedAt: row.StartedAt,
		FinishedAt: row.FinishedAt,
	}
}

// restoreView projects a restore row onto its public view.
func restoreView(row restoreRecord) RestoreView {
	return RestoreView{
		ID: row.ID, WorkspaceID: row.WorkspaceID, ApplicationID: row.ApplicationID,
		EnvironmentID: row.EnvironmentID, BackupID: row.BackupID, ClusterID: row.ClusterID,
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
// application in the target environment is still QUEUED or RUNNING. Callers
// must already serialize concurrent mutations on the applications row lock.
func rejectIfBusy(tx *gorm.DB, applicationID, envID string) error {
	var active int64
	if err := tx.Model(&backupRecord{}).Where("application_id = ? AND environment_id = ? AND state IN ('QUEUED','RUNNING')", applicationID, envID).Count(&active).Error; err != nil {
		return err
	}
	if active > 0 {
		return ErrBusy
	}
	if err := tx.Model(&restoreRecord{}).Where("application_id = ? AND environment_id = ? AND state IN ('QUEUED','RUNNING')", applicationID, envID).Count(&active).Error; err != nil {
		return err
	}
	if active > 0 {
		return ErrBusy
	}
	return nil
}

// placementSnapshot is the minimal placement_snapshot projection used to
// recover the frozen cluster of the latest release. The JSON key matches the
// deployment domain's Placement.ClusterID serialization.
type placementSnapshot struct {
	ClusterID string `json:"clusterId"`
}

type releasePlacementRow struct {
	Placement placementSnapshot `gorm:"column:placement_snapshot;type:jsonb;serializer:json"`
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

// resolveClusterID finds where the application runs in the target environment:
// the frozen runtime-state cluster for (application_id, environment_id) first,
// then the latest release's placement snapshot in that environment, then the
// environment's default cluster from environment_clusters, and finally the
// default environment's default cluster when no environment row matched.
// authorization.ErrInvalid means no runtime cluster has ever been configured.
func resolveClusterID(tx *gorm.DB, workspaceID, applicationID, envID, envDefaultClusterID string) (string, error) {
	var state struct {
		ClusterID *string `gorm:"column:cluster_id"`
	}
	err := tx.Table("application_runtime_states").Select("cluster_id").
		Where("workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, envID).Take(&state).Error
	if err == nil && state.ClusterID != nil && *state.ClusterID != "" {
		return *state.ClusterID, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	var release releasePlacementRow
	err = tx.Table("application_releases").Select("placement_snapshot").
		Where("workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, envID).
		Order("id DESC").Limit(1).Take(&release).Error
	if err == nil && release.Placement.ClusterID != "" {
		return release.Placement.ClusterID, nil
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	if envDefaultClusterID != "" && envDefaultClusterID != "0" {
		return envDefaultClusterID, nil
	}
	env, err := inventory.ResolveDefaultEnvironment(tx)
	if errors.Is(err, authorization.ErrNotFound) || (err == nil && env.DefaultClusterID == "") {
		return "", fmt.Errorf("%w: 尚未配置运行集群，无法执行数据库备份任务", authorization.ErrInvalid)
	}
	if err != nil {
		return "", err
	}
	return env.DefaultClusterID, nil
}

// GetPolicy reports backup support for the application's template and the
// currently configured policy in the default environment. Requires runtime:read.
func (s *Service) GetPolicy(ctx context.Context, p authorization.Principal, workspaceID, applicationID string) (PolicySupport, error) {
	return s.GetPolicyForEnv(ctx, p, workspaceID, applicationID, "")
}

// GetPolicyForEnv reports backup support for the application's template and
// the currently configured policy in the specified environment. Requires
// runtime:read.
func (s *Service) GetPolicyForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string) (PolicySupport, error) {
	var out PolicySupport
	err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		application, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeRead)
		if err != nil {
			return err
		}
		envID, _, _, err := resolveEnv(tx, envIDOrSlug)
		if err != nil {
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
		err = tx.First(&row, "workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, envID).Error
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

// SavePolicy creates or updates the application's backup policy in the default
// environment with an optimistic revision lock. Requires runtime:write.
func (s *Service) SavePolicy(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, input SavePolicyInput) (PolicyView, error) {
	return s.SavePolicyForEnv(ctx, p, workspaceID, applicationID, "", input)
}

// SavePolicyForEnv creates or updates the application's backup policy in the
// specified environment with an optimistic revision lock. Requires runtime:write.
func (s *Service) SavePolicyForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string, input SavePolicyInput) (PolicyView, error) {
	var out PolicyView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		application, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeWrite)
		if err != nil {
			return err
		}
		envID, _, _, err := resolveEnv(tx, envIDOrSlug)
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
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, envID).Error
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
				EnvironmentID: envID, Engine: spec.Engine, Enabled: input.Enabled,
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
		if err := audit.Record(tx, current.UserID, "application.backup.policy.save", "database_backup_policy", row.ID, &workspaceID, &applicationID); err != nil {
			return err
		}
		out = policyView(row)
		return nil
	})
	return out, err
}

// CreateBackup queues one manual backup for the application in the default
// environment. Requires runtime:write and a configured object store.
func (s *Service) CreateBackup(ctx context.Context, p authorization.Principal, workspaceID, applicationID string) (BackupView, error) {
	return s.CreateBackupForEnv(ctx, p, workspaceID, applicationID, "")
}

// CreateBackupForEnv queues one manual backup for the application in the
// specified environment. Requires runtime:write and a configured object store;
// at most one backup or restore may be active per (application, environment).
func (s *Service) CreateBackupForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string) (BackupView, error) {
	var out BackupView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		application, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeWrite)
		if err != nil {
			return err
		}
		envID, _, envDefaultClusterID, err := resolveEnv(tx, envIDOrSlug)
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
		clusterID, err := resolveClusterID(tx, workspaceID, applicationID, envID, envDefaultClusterID)
		if err != nil {
			return err
		}
		if err := rejectIfBusy(tx, applicationID, envID); err != nil {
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
			EnvironmentID: envID, ClusterID: clusterID, TriggerType: TriggerManual, Engine: spec.Engine,
			State: StateQueued, ObjectKey: objectKeyFor(workspaceID, applicationID, envID, id, spec.Engine),
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		if err := audit.Record(tx, current.UserID, "application.backup.create", "database_backup", row.ID, &workspaceID, &applicationID); err != nil {
			return err
		}
		out = backupView(row)
		return nil
	})
	return out, err
}

// ListBackups returns the application's backups in the default environment
// (newest first), excluding rows already removed by retention or deletion.
func (s *Service) ListBackups(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, limit int, cursor string) (BackupPage, error) {
	return s.ListBackupsForEnv(ctx, p, workspaceID, applicationID, "", limit, cursor)
}

// ListBackupsForEnv returns the application's backups in the specified
// environment (newest first), excluding DELETED rows. Requires runtime:read.
func (s *Service) ListBackupsForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string, limit int, cursor string) (BackupPage, error) {
	result := BackupPage{Items: []BackupView{}}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeRead); err != nil {
			return err
		}
		envID, _, _, err := resolveEnv(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		scope := "database-backups:" + workspaceID + ":" + applicationID + ":" + envID
		bound, after, err := store.ParseIDPage(limit, cursor, scope)
		if err != nil {
			return authorization.ErrInvalid
		}
		query := tx.Model(&backupRecord{}).
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND state <> ?", workspaceID, applicationID, envID, StateDeleted)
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

// DeleteBackup removes one backup payload in the default environment from the
// object store and marks the row DELETED. Requires runtime:write.
func (s *Service) DeleteBackup(ctx context.Context, p authorization.Principal, workspaceID, applicationID, backupID string) error {
	return s.DeleteBackupForEnv(ctx, p, workspaceID, applicationID, "", backupID)
}

// DeleteBackupForEnv removes one backup payload in the specified environment
// from the object store and marks the row DELETED. Active tasks are refused;
// repeated deletion is idempotent. Requires runtime:write.
func (s *Service) DeleteBackupForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, backupID string) error {
	if !store.ValidID(backupID) {
		return authorization.ErrInvalid
	}
	var objectKey string
	var actorID string
	err := s.access.Authorize(ctx, p, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeWrite); err != nil {
			return err
		}
		envID, _, _, err := resolveEnv(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		var row backupRecord
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			First(&row, "id = ? AND workspace_id = ? AND application_id = ? AND environment_id = ?", backupID, workspaceID, applicationID, envID).Error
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
		return audit.Record(tx, actorID, "application.backup.delete", "database_backup", backupID, &workspaceID, &applicationID)
	})
}

// CreateRestore queues a one-click restore of a succeeded backup in the
// default environment after confirming the application name. Requires runtime:write.
func (s *Service) CreateRestore(ctx context.Context, p authorization.Principal, workspaceID, applicationID, backupID, confirmation string) (RestoreView, error) {
	return s.CreateRestoreForEnv(ctx, p, workspaceID, applicationID, "", backupID, confirmation)
}

// CreateRestoreForEnv queues a one-click restore of a succeeded backup within
// the specified environment after the user typed the application name as
// confirmation. Requires runtime:write.
func (s *Service) CreateRestoreForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, backupID, confirmation string) (RestoreView, error) {
	if !store.ValidID(backupID) {
		return RestoreView{}, fmt.Errorf("%w: 备份不存在或不可恢复", authorization.ErrInvalid)
	}
	var out RestoreView
	err := s.access.Do(ctx, p, true, func(tx *gorm.DB, current authorization.Principal) error {
		application, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeWrite)
		if err != nil {
			return err
		}
		envID, _, envDefaultClusterID, err := resolveEnv(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		if strings.TrimSpace(confirmation) != application.Name {
			return fmt.Errorf("%w: 恢复确认失败：请输入准确的应用名称以确认覆盖当前数据", authorization.ErrInvalid)
		}
		var backup backupRecord
		err = tx.First(&backup, "id = ? AND workspace_id = ? AND application_id = ? AND environment_id = ?", backupID, workspaceID, applicationID, envID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && (backup.State != StateSucceeded || backup.ObjectKey == "" || backup.SHA256 == "")) {
			return fmt.Errorf("%w: 备份不存在或尚未完成，无法恢复", authorization.ErrInvalid)
		}
		if err != nil {
			return err
		}
		if _, err := lockApplication(tx, workspaceID, applicationID); err != nil {
			return err
		}
		if err := rejectIfBusy(tx, applicationID, envID); err != nil {
			return err
		}
		clusterID := backup.ClusterID
		if clusterID == "" {
			if clusterID, err = resolveClusterID(tx, workspaceID, applicationID, envID, envDefaultClusterID); err != nil {
				return err
			}
		}
		id, err := store.NextID(tx, "database_restores")
		if err != nil {
			return err
		}
		row := restoreRecord{
			ID: id, WorkspaceID: workspaceID, ApplicationID: applicationID,
			EnvironmentID: envID, BackupID: backup.ID, ClusterID: clusterID,
			Engine: backup.Engine, State: StateQueued,
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "application.backup.restore", "database_restore", row.ID, &workspaceID, &applicationID, map[string]any{"backup_id": backup.ID}); err != nil {
			return err
		}
		out = restoreView(row)
		return nil
	})
	return out, err
}

// ListRestores returns the application's restore history in the default
// environment (newest first). Requires runtime:read.
func (s *Service) ListRestores(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, limit int, cursor string) (RestorePage, error) {
	return s.ListRestoresForEnv(ctx, p, workspaceID, applicationID, "", limit, cursor)
}

// ListRestoresForEnv returns the application's restore history in the
// specified environment (newest first). Requires runtime:read.
func (s *Service) ListRestoresForEnv(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string, limit int, cursor string) (RestorePage, error) {
	result := RestorePage{Items: []RestoreView{}}
	err := s.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.access.Application(tx, current, workspaceID, applicationID, authorization.RuntimeRead); err != nil {
			return err
		}
		envID, _, _, err := resolveEnv(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		scope := "database-restores:" + workspaceID + ":" + applicationID + ":" + envID
		bound, after, err := store.ParseIDPage(limit, cursor, scope)
		if err != nil {
			return authorization.ErrInvalid
		}
		query := tx.Model(&restoreRecord{}).
			Where("workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, envID)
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
		n, err := s.scheduleOne(ctx, candidate.ID, now.UTC())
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
func (s *Service) scheduleOne(ctx context.Context, policyID string, now time.Time) (int, error) {
	created := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row policyRecord
		err := tx.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"}).First(&row, "id = ?", policyID).Error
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
			Updates(map[string]any{"last_run_at": now, "next_run_at": next}).Error; err != nil {
			return err
		}
		if _, err := lockApplication(tx, row.WorkspaceID, row.ApplicationID); err != nil {
			if errors.Is(err, authorization.ErrNotFound) {
				return nil // application deleted; the schedule still advanced
			}
			return err
		}
		envID, _, envDefaultClusterID, err := resolveEnv(tx, row.EnvironmentID)
		if err != nil {
			if errors.Is(err, authorization.ErrNotFound) {
				return nil // environment deleted; the schedule still advanced
			}
			return err
		}
		if err := rejectIfBusy(tx, row.ApplicationID, envID); err != nil {
			if errors.Is(err, ErrBusy) {
				return nil
			}
			return err
		}
		clusterID, err := resolveClusterID(tx, row.WorkspaceID, row.ApplicationID, envID, envDefaultClusterID)
		if err != nil {
			// No runtime cluster configured: skip creation instead of failing
			// the whole sweep; the next due run retries.
			if errors.Is(err, authorization.ErrInvalid) {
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
			EnvironmentID: envID, PolicyID: &policyID, ClusterID: clusterID, TriggerType: TriggerScheduled,
			Engine: row.Engine, State: StateQueued,
			ObjectKey: objectKeyFor(row.WorkspaceID, row.ApplicationID, envID, id, row.Engine),
		}
		if err := tx.Create(&backup).Error; err != nil {
			return err
		}
		created = 1
		return nil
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
func (t claimedTask) taskIdentity() (recordID, workspaceID, applicationID, environmentID, engine, clusterID string) {
	if t.action == ActionBackup {
		row := *t.backup
		return row.ID, row.WorkspaceID, row.ApplicationID, row.EnvironmentID, row.Engine, row.ClusterID
	}
	row := *t.restore
	return row.ID, row.WorkspaceID, row.ApplicationID, row.EnvironmentID, row.Engine, row.ClusterID
}

// engineDefaults are the fallback image references when neither the latest
// release nor the template provides one.
var engineDefaults = map[string]string{
	catalog.BackupEnginePostgres: "docker.io/library/postgres:18-alpine",
	catalog.BackupEngineMySQL:    "docker.io/library/mysql:8.4",
	catalog.BackupEngineRedis:    "docker.io/library/redis:8-alpine",
}

// templateImageRef renders the template's image ({{version}} substituted with
// the default version) and falls back to the engine default.
func templateImageRef(tmpl catalog.Template, engine string) string {
	version := tmpl.DefaultVersion
	if tmpl.ImageTemplate != "" && version != "" {
		return strings.ReplaceAll(tmpl.ImageTemplate, "{{version}}", version)
	}
	if ref, ok := engineDefaults[engine]; ok {
		return ref
	}
	return ""
}

// latestReleaseImageRef returns the application's newest release image in the
// target environment when one exists and carries an image_ref.
func latestReleaseImageRef(tx *gorm.DB, workspaceID, applicationID, envID string) (string, error) {
	var row struct {
		ImageRef string `gorm:"column:image_ref"`
	}
	err := tx.Table("application_releases").Select("image_ref").
		Where("workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, envID).
		Order("id DESC").Limit(1).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return row.ImageRef, nil
}

// buildDispatch materializes one claimed task into a worker dispatch,
// including the signed transfer grant and the database credentials from the
// latest confirmed runtime configuration in the task's environment.
func (s *Service) buildDispatch(ctx context.Context, task claimedTask, now time.Time) (WorkerDispatch, error) {
	recordID, workspaceID, applicationID, taskEnvID, engine, _ := task.taskIdentity()
	taskID, err := security.NewID("dbtask")
	if err != nil {
		return WorkerDispatch{}, err
	}
	var objectKey, expectedSHA256 string
	switch task.action {
	case ActionBackup:
		objectKey = task.backup.ObjectKey
	case ActionRestore:
		var backup backupRecord
		err := s.db.WithContext(ctx).First(&backup, "id = ?", task.restore.BackupID).Error
		if err != nil {
			return WorkerDispatch{}, fmt.Errorf("加载备份记录失败: %w", err)
		}
		objectKey, expectedSHA256 = backup.ObjectKey, backup.SHA256
	}
	var dispatch WorkerDispatch
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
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
		envID, envSlug, _, err := resolveEnv(tx, taskEnvID)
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
		revision, confirmed, err := s.runtimeConfigs.LatestRevisionForSlot(tx, workspaceID, applicationID, envID, "")
		if err != nil {
			return fmt.Errorf("加载运行配置失败: %w", err)
		}
		if !confirmed || revision <= 0 {
			return errors.New("运行配置尚未确认，无法执行数据库备份任务")
		}
		materialized, err := s.runtimeConfigs.MaterializeForDeploymentSlot(tx, workspaceID, applicationID, envID, "", revision)
		if err != nil {
			return fmt.Errorf("物化运行配置失败: %w", err)
		}
		imageRef, err := latestReleaseImageRef(tx, workspaceID, applicationID, envID)
		if err != nil {
			return err
		}
		if imageRef == "" {
			imageRef = templateImageRef(tmpl, engine)
		}
		token, err := s.signTransferToken(transferClaims{
			Action:        task.action,
			RecordID:      recordID,
			WorkspaceID:   workspaceID,
			ApplicationID: applicationID,
			ObjectKey:     objectKey,
			ExpiresUnix:   now.Add(TransferTokenLifetime).Unix(),
		})
		if err != nil {
			return err
		}
		transferPath := TransferUploadPath
		if task.action == ActionRestore {
			transferPath = TransferDownloadPath
		}
		dispatch = WorkerDispatch{
			TaskID:          taskID,
			RecordID:        recordID,
			Action:          task.action,
			WorkspaceID:     workspaceID,
			ApplicationID:   applicationID,
			EnvironmentID:   envID,
			EnvironmentSlug: envSlug,
			SpaceSlug:       workspace.Slug,
			AppName:         application.Name,
			Engine:          engine,
			ImageRef:        imageRef,
			TargetHost:      application.Name + "-default",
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
	pruneWorkspace, pruneApplication, pruneEnvID := "", "", ""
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
				pruneWorkspace, pruneApplication, pruneEnvID = row.WorkspaceID, row.ApplicationID, row.EnvironmentID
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
		s.pruneRetention(ctx, pruneWorkspace, pruneApplication, pruneEnvID)
	}
	return nil
}

// pruneRetention keeps the newest RetentionCount SUCCEEDED backups of the
// application within the target environment and removes older ones (object plus
// row bookkeeping). Best-effort: called after a successful backup completion,
// errors are swallowed and repaired by the next completion.
func (s *Service) pruneRetention(ctx context.Context, workspaceID, applicationID, environmentID string) {
	_ = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var policy policyRecord
		err := tx.First(&policy, "workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, environmentID).Error
		if err != nil {
			return err // no policy, nothing to enforce
		}
		var rows []backupRecord
		if err := tx.Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND state = ?", workspaceID, applicationID, environmentID, StateSucceeded).
			Order("id DESC").Find(&rows).Error; err != nil {
			return err
		}
		keep := int(policy.RetentionCount)
		if keep < 1 || len(rows) <= keep {
			return nil
		}
		for _, stale := range rows[keep:] {
			if stale.ObjectKey != "" && s.store != nil {
				_ = s.store.Delete(ctx, stale.ObjectKey)
			}
			if err := tx.Model(&backupRecord{}).Where("id = ? AND state = ?", stale.ID, StateSucceeded).
				Updates(map[string]any{"state": StateDeleted, "size_bytes": 0}).Error; err != nil {
				return err
			}
		}
		return nil
	})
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
