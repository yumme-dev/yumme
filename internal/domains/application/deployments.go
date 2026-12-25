package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	AppDeploymentActive          = "ACTIVE"
	AppDeploymentDeleting        = "DELETING"
	defaultDeploymentDisplayName = "默认部署"
	deploymentNameMaxRunes       = 64
	deploymentDescMaxRunes       = 2000
	addressSuffixRetryLimit      = 5
)

type appDeploymentRecord struct {
	ID            string    `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID   string    `gorm:"column:workspace_id"`
	ApplicationID string    `gorm:"column:application_id"`
	EnvironmentID string    `gorm:"column:environment_id"`
	ClusterID     string    `gorm:"column:cluster_id"`
	Slug          string    `gorm:"column:slug"`
	Name          string    `gorm:"column:name"`
	Description   string    `gorm:"column:description;default:''"`
	AddressSuffix string    `gorm:"column:address_suffix"`
	Status        string    `gorm:"column:status;default:ACTIVE"`
	Revision      int64     `gorm:"column:revision;default:1"`
	CreatedAt     time.Time `gorm:"column:created_at"`
	UpdatedAt     time.Time `gorm:"column:updated_at"`
	CreatedBy     string    `gorm:"column:created_by;default:null"`
	UpdatedBy     string    `gorm:"column:updated_by;default:null"`
}

func (appDeploymentRecord) TableName() string { return "application_deployments" }

func deploymentConflict(err error) error {
	var pgError *pgconn.PgError
	if errors.As(err, &pgError) && pgError.Code == "23505" {
		return fmt.Errorf("%w: 该环境下已存在同名部署", authorization.ErrConflict)
	}
	return err
}

func validateDeploymentName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > deploymentNameMaxRunes {
		return "", fmt.Errorf("%w: 部署名称需要1～64字符", authorization.ErrInvalid)
	}
	return name, nil
}

func validateDeploymentDescription(description string) (string, error) {
	description = strings.TrimSpace(description)
	if !utf8.ValidString(description) || utf8.RuneCountInString(description) > deploymentDescMaxRunes {
		return "", fmt.Errorf("%w: 部署说明最长2000字符", authorization.ErrInvalid)
	}
	return description, nil
}

// ensureDefaultDeployment idempotently creates the built-in "default" slot
// row for (applicationID, envID) when absent. Callers serialize on the
// application (or workspace) row inside the same transaction.
func ensureDefaultDeployment(tx *gorm.DB, workspaceID, applicationID, envID, clusterID, addressSuffix, actorID string) (appDeploymentRecord, error) {
	var existing appDeploymentRecord
	err := tx.Where("application_id = ? AND environment_id = ? AND slug = ?", applicationID, envID, naming.DefaultDeploymentSlug).
		Take(&existing).Error
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return appDeploymentRecord{}, err
	}
	row := appDeploymentRecord{
		WorkspaceID:   workspaceID,
		ApplicationID: applicationID,
		EnvironmentID: envID,
		ClusterID:     clusterID,
		Slug:          naming.DefaultDeploymentSlug,
		Name:          defaultDeploymentDisplayName,
		AddressSuffix: addressSuffix,
		Status:        AppDeploymentActive,
		Revision:      1,
		CreatedBy:     actorID,
		UpdatedBy:     actorID,
	}
	if err := tx.Create(&row).Error; err != nil {
		return appDeploymentRecord{}, err
	}
	return row, nil
}

// uniqueDeploymentAddressSuffix generates a 6-char suffix that does not
// collide with any existing deployment of (applicationID, envID).
func uniqueDeploymentAddressSuffix(tx *gorm.DB, applicationID, envID string) (string, error) {
	var existing []string
	if err := tx.Model(&appDeploymentRecord{}).
		Where("application_id = ? AND environment_id = ?", applicationID, envID).
		Pluck("address_suffix", &existing).Error; err != nil {
		return "", err
	}
	used := make(map[string]struct{}, len(existing))
	for _, s := range existing {
		used[s] = struct{}{}
	}
	for range addressSuffixRetryLimit {
		candidate, err := generateAddressSuffix()
		if err != nil {
			return "", err
		}
		if _, taken := used[candidate]; !taken {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%w: 生成部署地址后缀冲突，请重试", authorization.ErrConflict)
}

func enrichAppDeployments(tx *gorm.DB, workspaceID, applicationID, appName, spaceSlug string, env inventory.EnvironmentView, rows []appDeploymentRecord) ([]AppDeploymentView, error) {
	result := make([]AppDeploymentView, 0, len(rows))
	if len(rows) == 0 {
		return result, nil
	}

	clusterIDSet := make(map[string]struct{}, len(rows))
	clusterIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.ClusterID == "" {
			continue
		}
		if _, seen := clusterIDSet[row.ClusterID]; !seen {
			clusterIDSet[row.ClusterID] = struct{}{}
			clusterIDs = append(clusterIDs, row.ClusterID)
		}
	}
	clusterNames := make(map[string]string, len(clusterIDs))
	if len(clusterIDs) > 0 {
		var clusterRows []struct {
			ID   string `gorm:"column:id"`
			Name string `gorm:"column:name"`
		}
		if err := tx.Table("clusters").Select("id, name").Where("id IN ?", clusterIDs).Find(&clusterRows).Error; err != nil {
			return nil, err
		}
		for _, c := range clusterRows {
			clusterNames[c.ID] = c.Name
		}
	}

	envIDs := []string{env.ID}
	if env.IsDefault && env.ID != "0" {
		envIDs = append(envIDs, "0")
	}

	type runtimeStateRow struct {
		EnvironmentID    string  `gorm:"column:environment_id"`
		DeploymentName   string  `gorm:"column:deployment_name"`
		ObservedState    string  `gorm:"column:observed_state"`
		ServingReleaseID *string `gorm:"column:serving_release_id"`
		DesiredReplicas  int32   `gorm:"column:desired_replicas"`
		ReadyReplicas    int32   `gorm:"column:ready_replicas"`
	}
	var stateRows []runtimeStateRow
	if err := tx.Table("application_runtime_states").
		Select("environment_id, deployment_name, observed_state, serving_release_id, desired_replicas, ready_replicas").
		Where("workspace_id = ? AND application_id = ? AND environment_id IN ?", workspaceID, applicationID, envIDs).
		Find(&stateRows).Error; err != nil {
		return nil, err
	}
	statesBySlot := make(map[string]runtimeStateRow, len(stateRows))
	for _, st := range stateRows {
		if existing, ok := statesBySlot[st.DeploymentName]; !ok || (existing.EnvironmentID == "0" && st.EnvironmentID == env.ID) {
			statesBySlot[st.DeploymentName] = st
		}
	}

	type latestConfigRow struct {
		EnvironmentID  string `gorm:"column:environment_id"`
		DeploymentName string `gorm:"column:deployment_name"`
		Revision       int64  `gorm:"column:revision"`
		Confirmed      bool   `gorm:"column:confirmed"`
	}
	var configRows []latestConfigRow
	if err := tx.Raw(`
		SELECT r.environment_id, r.deployment_name, r.revision, r.confirmed
		FROM runtime_config_revisions r
		INNER JOIN (
			SELECT environment_id, deployment_name, MAX(revision) AS max_rev
			FROM runtime_config_revisions
			WHERE workspace_id = ? AND application_id = ? AND environment_id IN ?
			GROUP BY environment_id, deployment_name
		) m ON r.environment_id = m.environment_id AND r.deployment_name = m.deployment_name AND r.revision = m.max_rev
		WHERE r.workspace_id = ? AND r.application_id = ? AND r.environment_id IN ?
	`, workspaceID, applicationID, envIDs, workspaceID, applicationID, envIDs).Scan(&configRows).Error; err != nil {
		return nil, err
	}
	configsBySlot := make(map[string]latestConfigRow, len(configRows))
	for _, cfg := range configRows {
		if existing, ok := configsBySlot[cfg.DeploymentName]; !ok || (existing.EnvironmentID == "0" && cfg.EnvironmentID == env.ID) {
			configsBySlot[cfg.DeploymentName] = cfg
		}
	}

	type activeOpRow struct {
		EnvironmentID  string `gorm:"column:environment_id"`
		DeploymentName string `gorm:"column:deployment_name"`
		State          string `gorm:"column:state"`
	}
	var opRows []activeOpRow
	if err := tx.Table("deployment_operations").
		Select("environment_id, deployment_name, state").
		Where("workspace_id = ? AND application_id = ? AND environment_id IN ? AND active = ?", workspaceID, applicationID, envIDs, true).
		Find(&opRows).Error; err != nil {
		return nil, err
	}
	opsBySlot := make(map[string]activeOpRow, len(opRows))
	for _, op := range opRows {
		if existing, ok := opsBySlot[op.DeploymentName]; !ok || (existing.EnvironmentID == "0" && op.EnvironmentID == env.ID) {
			opsBySlot[op.DeploymentName] = op
		}
	}

	for _, row := range rows {
		clusterName := clusterNames[row.ClusterID]
		if clusterName == "" && row.ClusterID == env.DefaultClusterID {
			clusterName = env.DefaultClusterName
		}
		view := AppDeploymentView{
			ID:              row.ID,
			WorkspaceID:     row.WorkspaceID,
			ApplicationID:   row.ApplicationID,
			EnvironmentID:   env.ID,
			EnvironmentSlug: env.Slug,
			ClusterID:       row.ClusterID,
			ClusterName:     clusterName,
			Slug:            row.Slug,
			Name:            row.Name,
			Description:     row.Description,
			AddressSuffix:   row.AddressSuffix,
			DefaultDomain:   inventory.DefaultDomainForEnv(appName, row.AddressSuffix, env),
			InternalHost:    catalog.InternalHostFor(appName, row.Slug, env.Slug, spaceSlug),
			Status:          row.Status,
			ObservedState:   "NOT_DEPLOYED",
			Revision:        row.Revision,
			CreatedAt:       row.CreatedAt,
			UpdatedAt:       row.UpdatedAt,
		}
		if st, ok := statesBySlot[row.Slug]; ok {
			view.ObservedState = st.ObservedState
			if st.ServingReleaseID != nil {
				view.ServingReleaseID = *st.ServingReleaseID
			}
			view.DesiredReplicas = st.DesiredReplicas
			view.ReadyReplicas = st.ReadyReplicas
		}
		if cfg, ok := configsBySlot[row.Slug]; ok {
			view.LatestConfigRevision = cfg.Revision
			view.LatestConfigConfirmed = cfg.Confirmed
		}
		if op, ok := opsBySlot[row.Slug]; ok {
			view.ActiveOperationState = op.State
		}
		result = append(result, view)
	}
	return result, nil
}

// ListDeployments returns all deployment slots of an application in one
// environment, ordered with the built-in "default" slot first followed by ID
// ascending, enriched with cluster name, runtime state, latest config revision,
// and active operation state. Requires authorization.ApplicationRead.
func (s *Service) ListDeployments(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string) ([]AppDeploymentView, error) {
	result := make([]AppDeploymentView, 0)
	err := s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		app, _, err := s.Access.Application(tx, current, workspaceID, applicationID, authorization.ApplicationRead)
		if err != nil {
			return err
		}
		var ws model.Workspace
		if err := tx.Select("id, slug").First(&ws, "id = ?", workspaceID).Error; err != nil {
			return err
		}
		env, found, err := inventory.ResolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}

		var rows []appDeploymentRecord
		if err := tx.Where("workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, env.ID).
			Order("CASE WHEN slug = 'default' THEN 0 ELSE 1 END, id ASC").
			Find(&rows).Error; err != nil {
			return err
		}

		hasDefault := false
		for _, row := range rows {
			if row.Slug == naming.DefaultDeploymentSlug {
				hasDefault = true
				break
			}
		}
		if !hasDefault {
			suffix := app.AddressSuffix
			var appEnv appEnvironmentRecord
			if err := tx.Where("application_id = ? AND environment_id = ?", applicationID, env.ID).Take(&appEnv).Error; err == nil {
				suffix = appEnv.AddressSuffix
			} else if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			synthetic := appDeploymentRecord{
				WorkspaceID:   workspaceID,
				ApplicationID: applicationID,
				EnvironmentID: env.ID,
				ClusterID:     env.DefaultClusterID,
				Slug:          naming.DefaultDeploymentSlug,
				Name:          defaultDeploymentDisplayName,
				AddressSuffix: suffix,
				Status:        AppDeploymentActive,
				Revision:      1,
				CreatedAt:     app.CreatedAt,
				UpdatedAt:     app.UpdatedAt,
			}
			rows = append([]appDeploymentRecord{synthetic}, rows...)
		}

		enriched, err := enrichAppDeployments(tx, workspaceID, applicationID, app.Name, ws.Slug, env, rows)
		if err != nil {
			return err
		}
		result = enriched
		return nil
	})
	return result, err
}

// CreateDeployment creates a new immutable deployment slot for an application
// inside a target environment and bound cluster, optionally cloning the latest
// runtime config revision from an existing deployment in the same environment.
// Requires authorization.DeploymentWrite.
func (s *Service) CreateDeployment(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, input CreateDeploymentInput) (AppDeploymentView, error) {
	slug := strings.TrimSpace(input.Slug)
	if !naming.ValidDeploymentSlug(slug) {
		return AppDeploymentView{}, fmt.Errorf("%w: 部署标识需为小写字母开头、最长20位的小写字母数字中划线", authorization.ErrInvalid)
	}
	name, err := validateDeploymentName(input.Name)
	if err != nil {
		return AppDeploymentView{}, err
	}
	description, err := validateDeploymentDescription(input.Description)
	if err != nil {
		return AppDeploymentView{}, err
	}
	cloneFrom := strings.TrimSpace(input.CloneFromDeployment)
	if cloneFrom != "" {
		if !naming.ValidDeploymentSlug(cloneFrom) {
			return AppDeploymentView{}, fmt.Errorf("%w: 克隆来源部署标识无效", authorization.ErrInvalid)
		}
		if cloneFrom == slug {
			return AppDeploymentView{}, fmt.Errorf("%w: 不能从自身克隆配置", authorization.ErrInvalid)
		}
	}

	var result AppDeploymentView
	err = s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.Access.Application(tx, current, workspaceID, applicationID, authorization.DeploymentWrite); err != nil {
			return err
		}
		var app model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Take(&app, "workspace_id = ? AND id = ? AND status = ?", workspaceID, applicationID, model.ResourceActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		var ws model.Workspace
		if err := tx.Select("id, slug").First(&ws, "id = ?", workspaceID).Error; err != nil {
			return err
		}
		env, found, err := inventory.ResolveEnvironment(tx, input.EnvironmentID)
		if err != nil {
			return err
		}
		if !found {
			return authorization.ErrNotFound
		}

		var appEnv appEnvironmentRecord
		err = tx.Where("application_id = ? AND environment_id = ?", applicationID, env.ID).Take(&appEnv).Error
		switch {
		case err == nil:
			if appEnv.Status == AppEnvironmentDisabled {
				return fmt.Errorf("%w: 目标环境已停用，请先启用环境", authorization.ErrInvalid)
			}
			if env.IsDefault && env.DefaultClusterID != "" {
				if _, err := ensureDefaultDeployment(tx, workspaceID, applicationID, env.ID, env.DefaultClusterID, appEnv.AddressSuffix, current.UserID); err != nil {
					return err
				}
			}
		case errors.Is(err, gorm.ErrRecordNotFound):
			if !env.IsDefault {
				return fmt.Errorf("%w: 请先为应用启用目标部署环境", authorization.ErrInvalid)
			}
			appEnv = appEnvironmentRecord{
				WorkspaceID:   workspaceID,
				ApplicationID: applicationID,
				EnvironmentID: env.ID,
				AddressSuffix: app.AddressSuffix,
				Status:        AppEnvironmentActive,
			}
			if err := tx.Create(&appEnv).Error; err != nil {
				return err
			}
			if env.DefaultClusterID != "" {
				if _, err := ensureDefaultDeployment(tx, workspaceID, applicationID, env.ID, env.DefaultClusterID, appEnv.AddressSuffix, current.UserID); err != nil {
					return err
				}
			}
		default:
			return err
		}

		clusterID := strings.TrimSpace(input.ClusterID)
		if clusterID == "" {
			clusterID = env.DefaultClusterID
		}
		if clusterID == "" || !store.ValidID(clusterID) {
			return fmt.Errorf("%w: 所选集群未绑定到目标环境", authorization.ErrInvalid)
		}
		bound, err := inventory.EnvironmentHasCluster(tx, env.ID, clusterID)
		if err != nil {
			return err
		}
		if !bound {
			return fmt.Errorf("%w: 所选集群未绑定到目标环境", authorization.ErrInvalid)
		}
		var clusterStatus string
		if err := tx.Table("clusters").Select("status").Where("id = ?", clusterID).Take(&clusterStatus).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("%w: 所选集群不存在", authorization.ErrInvalid)
			}
			return err
		}
		if clusterStatus != model.ResourceActive {
			return fmt.Errorf("%w: 所选集群不可用", authorization.ErrInvalid)
		}

		if cloneFrom != "" && cloneFrom != naming.DefaultDeploymentSlug {
			var srcCount int64
			if err := tx.Model(&appDeploymentRecord{}).
				Where("application_id = ? AND environment_id = ? AND slug = ? AND status = ?", applicationID, env.ID, cloneFrom, AppDeploymentActive).
				Count(&srcCount).Error; err != nil {
				return err
			}
			if srcCount == 0 {
				return fmt.Errorf("%w: 克隆来源部署不存在", authorization.ErrNotFound)
			}
		}

		suffix, err := uniqueDeploymentAddressSuffix(tx, applicationID, env.ID)
		if err != nil {
			return err
		}
		row := appDeploymentRecord{
			WorkspaceID:   workspaceID,
			ApplicationID: applicationID,
			EnvironmentID: env.ID,
			ClusterID:     clusterID,
			Slug:          slug,
			Name:          name,
			Description:   description,
			AddressSuffix: suffix,
			Status:        AppDeploymentActive,
			Revision:      1,
			CreatedBy:     current.UserID,
			UpdatedBy:     current.UserID,
		}
		if err := tx.Create(&row).Error; err != nil {
			return deploymentConflict(err)
		}

		if cloneFrom != "" {
			if s.Configs == nil {
				return errors.New("application: config cloner is not configured")
			}
			if _, err := s.Configs.CloneLatestToDeployment(tx, workspaceID, applicationID, env.ID, cloneFrom, slug, current.UserID); err != nil {
				return err
			}
		}

		if err := audit.RecordWithMetadata(tx, current.UserID, "application.deployment.create", "application_deployment", row.ID, &workspaceID, &applicationID, map[string]any{
			"environment_id":   env.ID,
			"environment_slug": env.Slug,
			"cluster_id":       clusterID,
			"deployment_slug":  slug,
			"clone_from":       cloneFrom,
		}); err != nil {
			return err
		}

		enriched, err := enrichAppDeployments(tx, workspaceID, applicationID, app.Name, ws.Slug, env, []appDeploymentRecord{row})
		if err != nil {
			return err
		}
		result = enriched[0]
		return nil
	})
	return result, err
}

// UpdateDeployment updates only the mutable display name and description of a
// deployment slot using optimistic concurrency control (environment_id,
// cluster_id, and slug are immutable). Requires authorization.DeploymentWrite.
func (s *Service) UpdateDeployment(ctx context.Context, p authorization.Principal, workspaceID, applicationID string, input UpdateDeploymentInput) (AppDeploymentView, error) {
	name, err := validateDeploymentName(input.Name)
	if err != nil {
		return AppDeploymentView{}, err
	}
	description, err := validateDeploymentDescription(input.Description)
	if err != nil {
		return AppDeploymentView{}, err
	}
	if input.ExpectedRevision < 1 {
		return AppDeploymentView{}, authorization.ErrInvalid
	}
	slug := naming.NormalizeDeploymentSlug(input.DeploymentName)
	if !naming.ValidDeploymentSlug(slug) {
		return AppDeploymentView{}, fmt.Errorf("%w: 部署标识无效", authorization.ErrInvalid)
	}

	var result AppDeploymentView
	err = s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.Access.Application(tx, current, workspaceID, applicationID, authorization.DeploymentWrite); err != nil {
			return err
		}
		var app model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Take(&app, "workspace_id = ? AND id = ? AND status = ?", workspaceID, applicationID, model.ResourceActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		var ws model.Workspace
		if err := tx.Select("id, slug").First(&ws, "id = ?", workspaceID).Error; err != nil {
			return err
		}
		env, found, err := inventory.ResolveEnvironment(tx, input.EnvironmentID)
		if err != nil {
			return err
		}
		if !found {
			return authorization.ErrNotFound
		}

		var row appDeploymentRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND slug = ?", workspaceID, applicationID, env.ID, slug).
			Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		if row.Status != AppDeploymentActive || row.Revision != input.ExpectedRevision {
			return authorization.ErrConflict
		}

		updated := tx.Model(&appDeploymentRecord{}).
			Where("id = ? AND revision = ? AND status = ?", row.ID, input.ExpectedRevision, AppDeploymentActive).
			Updates(map[string]any{
				"name":        name,
				"description": description,
				"revision":    gorm.Expr("revision + 1"),
				"updated_by":  current.UserID,
			})
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return authorization.ErrConflict
		}
		if err := tx.First(&row, "id = ?", row.ID).Error; err != nil {
			return err
		}

		if err := audit.RecordWithMetadata(tx, current.UserID, "application.deployment.update", "application_deployment", row.ID, &workspaceID, &applicationID, map[string]any{
			"environment_id":   env.ID,
			"environment_slug": env.Slug,
			"deployment_slug":  slug,
			"revision":         row.Revision,
		}); err != nil {
			return err
		}

		enriched, err := enrichAppDeployments(tx, workspaceID, applicationID, app.Name, ws.Slug, env, []appDeploymentRecord{row})
		if err != nil {
			return err
		}
		result = enriched[0]
		return nil
	})
	return result, err
}

// DeleteDeployment deletes a non-default deployment slot. Never-deployed slots
// are removed immediately (returning CleanupDeleted); previously deployed slots
// transition to DELETING and enqueue a per-deployment cleanup job on their
// immutable cluster (returning CleanupPending). Requires
// authorization.DeploymentWrite.
func (s *Service) DeleteDeployment(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug, deploymentSlug string, deleteVolumes bool) (string, error) {
	slug := naming.NormalizeDeploymentSlug(deploymentSlug)
	if slug == naming.DefaultDeploymentSlug {
		return "", fmt.Errorf("%w: 默认部署不可删除", authorization.ErrInvalid)
	}
	if !naming.ValidDeploymentSlug(slug) {
		return "", fmt.Errorf("%w: 部署标识无效", authorization.ErrInvalid)
	}

	var state string
	err := s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.Access.Application(tx, current, workspaceID, applicationID, authorization.DeploymentWrite); err != nil {
			return err
		}
		var app model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Take(&app, "workspace_id = ? AND id = ? AND status = ?", workspaceID, applicationID, model.ResourceActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}
		env, found, err := inventory.ResolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		if !found {
			return authorization.ErrNotFound
		}

		var row appDeploymentRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND slug = ?", workspaceID, applicationID, env.ID, slug).
			Take(&row).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}

		var activeOpCount int64
		if err := tx.Table("deployment_operations").
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ? AND active = ?", workspaceID, applicationID, env.ID, slug, true).
			Count(&activeOpCount).Error; err != nil {
			return err
		}
		if activeOpCount > 0 {
			return fmt.Errorf("%w: 该部署有进行中的操作，请等待完成后再删除", authorization.ErrConflict)
		}

		type slotRuntimeState struct {
			ObservedState string `gorm:"column:observed_state"`
			ClusterUID    string `gorm:"column:cluster_uid"`
		}
		var st slotRuntimeState
		stateErr := tx.Table("application_runtime_states").
			Select("observed_state, cluster_uid").
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", workspaceID, applicationID, env.ID, slug).
			Take(&st).Error
		hasState := stateErr == nil
		if stateErr != nil && !errors.Is(stateErr, gorm.ErrRecordNotFound) {
			return stateErr
		}
		if hasState && st.ObservedState != "NOT_DEPLOYED" && st.ObservedState != "STOPPED" {
			return fmt.Errorf("%w: 请先停止该部署后再删除", authorization.ErrConflict)
		}

		needsCleanup := hasState && (st.ClusterUID != "" || st.ObservedState == "STOPPED")
		if !needsCleanup {
			if err := tx.Exec("DELETE FROM application_domain_claims WHERE workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", workspaceID, applicationID, env.ID, slug).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM runtime_config_revisions WHERE workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", workspaceID, applicationID, env.ID, slug).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM application_runtime_states WHERE workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", workspaceID, applicationID, env.ID, slug).Error; err != nil {
				return err
			}
			if err := tx.Delete(&row).Error; err != nil {
				return err
			}
			state = CleanupDeleted
			return audit.RecordWithMetadata(tx, current.UserID, "application.deployment.delete", "application_deployment", row.ID, &workspaceID, &applicationID, map[string]any{
				"environment_id":   env.ID,
				"environment_slug": env.Slug,
				"cluster_id":       row.ClusterID,
				"deployment_slug":  slug,
				"state":            CleanupDeleted,
			})
		}

		if row.Status != AppDeploymentDeleting {
			if err := tx.Model(&appDeploymentRecord{}).
				Where("id = ?", row.ID).
				Updates(map[string]any{
					"status":     AppDeploymentDeleting,
					"updated_by": current.UserID,
				}).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec("DELETE FROM application_domain_claims WHERE workspace_id = ? AND application_id = ? AND environment_id = ? AND deployment_name = ?", workspaceID, applicationID, env.ID, slug).Error; err != nil {
			return err
		}

		var job cleanupJob
		jobErr := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("workspace_id = ? AND application_id = ? AND deployment_name = ?", workspaceID, applicationID, slug).
			Take(&job).Error
		if jobErr != nil && !errors.Is(jobErr, gorm.ErrRecordNotFound) {
			return jobErr
		}
		if job.ID != "" {
			switch {
			case job.State == CleanupPending:
				state = CleanupPending
				return nil
			case (job.State == CleanupWaitingVolumes && deleteVolumes) || job.State == CleanupFailed:
				if err := tx.Model(&job).Updates(map[string]any{
					"state":            CleanupPending,
					"delete_volumes":   deleteVolumes,
					"error_code":       "",
					"connection_epoch": 0,
					"lease_until":      gorm.Expr("CURRENT_TIMESTAMP"),
					"updated_by":       current.UserID,
				}).Error; err != nil {
					return err
				}
				state = CleanupPending
			default:
				state = job.State
				return nil
			}
		} else {
			job = cleanupJob{
				WorkspaceID:    workspaceID,
				ApplicationID:  applicationID,
				DeploymentName: slug,
				ClusterID:      row.ClusterID,
				ClusterUID:     st.ClusterUID,
				DeleteVolumes:  deleteVolumes,
				State:          CleanupPending,
				CreatedBy:      current.UserID,
				UpdatedBy:      current.UserID,
			}
			if err := tx.Create(&job).Error; err != nil {
				return err
			}
			state = CleanupPending
		}

		return audit.RecordWithMetadata(tx, current.UserID, "application.deployment.delete", "application_deployment", row.ID, &workspaceID, &applicationID, map[string]any{
			"environment_id":   env.ID,
			"environment_slug": env.Slug,
			"cluster_id":       row.ClusterID,
			"deployment_slug":  slug,
			"delete_volumes":   deleteVolumes,
			"state":            state,
		})
	})
	return state, err
}
