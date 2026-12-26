package application

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	AppEnvironmentActive   = "ACTIVE"
	AppEnvironmentDisabled = "DISABLED"
)

type appEnvironmentRecord struct {
	ID            string    `gorm:"column:id;primaryKey;autoIncrement"`
	WorkspaceID   string    `gorm:"column:workspace_id"`
	ApplicationID string    `gorm:"column:application_id"`
	EnvironmentID string    `gorm:"column:environment_id"`
	Status        string    `gorm:"column:status;default:ACTIVE"`
	CreatedAt     time.Time `gorm:"column:created_at"`
	UpdatedAt     time.Time `gorm:"column:updated_at"`
	CreatedBy     string    `gorm:"column:created_by;default:null"`
	UpdatedBy     string    `gorm:"column:updated_by;default:null"`
}

func (appEnvironmentRecord) TableName() string { return "application_environments" }

// generateAddressSuffix produces a 6-character lowercase alphanumeric suffix
// starting with a letter, matching ck_application_deployments_suffix.
func generateAddressSuffix() (string, error) {
	suffixBytes := make([]byte, 6)
	if _, err := rand.Read(suffixBytes); err != nil {
		return "", err
	}
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	buf := make([]byte, 6)
	buf[0] = alphabet[int(suffixBytes[0])%26]
	for i := 1; i < 6; i++ {
		buf[i] = alphabet[int(suffixBytes[i])%len(alphabet)]
	}
	return string(buf), nil
}

type appEnvSeed struct {
	Env           inventory.EnvironmentView
	DeploymentID  string
	AddressSuffix string
	Status        string
}

func enrichAppEnvironments(tx *gorm.DB, workspaceID, applicationID, appName, spaceSlug string, seeds []appEnvSeed) ([]AppEnvironmentView, error) {
	result := make([]AppEnvironmentView, 0, len(seeds))
	if len(seeds) == 0 {
		return result, nil
	}

	deploymentIDs := make([]string, 0, len(seeds))
	for _, seed := range seeds {
		if seed.DeploymentID != "" {
			deploymentIDs = append(deploymentIDs, seed.DeploymentID)
		}
	}

	type runtimeStateRow struct {
		DeploymentID     string  `gorm:"column:deployment_id"`
		DefaultDomain    string  `gorm:"column:default_domain"`
		ObservedState    string  `gorm:"column:observed_state"`
		ServingReleaseID *string `gorm:"column:serving_release_id"`
		DesiredReplicas  int32   `gorm:"column:desired_replicas"`
		ReadyReplicas    int32   `gorm:"column:ready_replicas"`
	}
	statesByDeployment := make(map[string]runtimeStateRow, len(deploymentIDs))
	if len(deploymentIDs) > 0 {
		var stateRows []runtimeStateRow
		if err := tx.Table("application_runtime_states").
			Select("deployment_id, default_domain, observed_state, serving_release_id, desired_replicas, ready_replicas").
			Where("workspace_id = ? AND application_id = ? AND deployment_id IN ?", workspaceID, applicationID, deploymentIDs).
			Find(&stateRows).Error; err != nil {
			return nil, err
		}
		for _, st := range stateRows {
			statesByDeployment[st.DeploymentID] = st
		}
	}

	type latestConfigRow struct {
		DeploymentID string `gorm:"column:deployment_id"`
		Revision     int64  `gorm:"column:revision"`
		Confirmed    bool   `gorm:"column:confirmed"`
		RuntimeType  string `gorm:"column:runtime_type"`
	}
	configsByDeployment := make(map[string]latestConfigRow, len(deploymentIDs))
	if len(deploymentIDs) > 0 {
		var configRows []latestConfigRow
		if err := tx.Raw(`
			SELECT r.deployment_id, r.revision, r.confirmed, COALESCE(r.spec->>'type', '') AS runtime_type
			FROM runtime_config_revisions r
			INNER JOIN (
				SELECT deployment_id, MAX(revision) AS max_rev
				FROM runtime_config_revisions
				WHERE workspace_id = ? AND application_id = ? AND deployment_id IN ?
				GROUP BY deployment_id
			) m ON r.deployment_id = m.deployment_id AND r.revision = m.max_rev
			WHERE r.workspace_id = ? AND r.application_id = ? AND r.deployment_id IN ?
		`, workspaceID, applicationID, deploymentIDs, workspaceID, applicationID, deploymentIDs).Scan(&configRows).Error; err != nil {
			return nil, err
		}
		for _, cfg := range configRows {
			configsByDeployment[cfg.DeploymentID] = cfg
		}
	}

	type activeOpRow struct {
		DeploymentID string `gorm:"column:deployment_id"`
		State        string `gorm:"column:state"`
	}
	opsByDeployment := make(map[string]activeOpRow, len(deploymentIDs))
	if len(deploymentIDs) > 0 {
		var opRows []activeOpRow
		if err := tx.Table("deployment_operations").
			Select("deployment_id, state").
			Where("workspace_id = ? AND application_id = ? AND deployment_id IN ? AND state IN ?", workspaceID, applicationID, deploymentIDs, model.ActiveDeploymentStates()).
			Find(&opRows).Error; err != nil {
			return nil, err
		}
		for _, op := range opRows {
			opsByDeployment[op.DeploymentID] = op
		}
	}

	for _, seed := range seeds {
		env := seed.Env
		cfg, hasCfg := configsByDeployment[seed.DeploymentID]
		// Only HTTP or unconfigured (default HTTP) environments expose a public default domain.
		defaultDomain := ""
		if !hasCfg || (cfg.RuntimeType != "TCP" && cfg.RuntimeType != "WORKER") {
			defaultDomain = inventory.DefaultDomainForEnv(appName, seed.AddressSuffix, env)
		}
		view := AppEnvironmentView{
			EnvironmentID:   env.ID,
			EnvironmentSlug: env.Slug,
			EnvironmentName: env.Name,
			ClusterID:       env.DefaultClusterID,
			ClusterName:     env.DefaultClusterName,
			AddressSuffix:   seed.AddressSuffix,
			DefaultDomain:   defaultDomain,
			InternalHost:    catalog.InternalHostForEnv(appName, env.Slug, spaceSlug),
			Status:          seed.Status,
			ObservedState:   "NOT_DEPLOYED",
			IsDefault:       env.IsDefault,
		}

		if st, ok := statesByDeployment[seed.DeploymentID]; ok {
			if st.DefaultDomain != "" {
				view.DefaultDomain = st.DefaultDomain
			}
			view.ObservedState = st.ObservedState
			if st.ServingReleaseID != nil {
				view.ServingReleaseID = *st.ServingReleaseID
			}
			view.DesiredReplicas = st.DesiredReplicas
			view.ReadyReplicas = st.ReadyReplicas
		}

		if hasCfg {
			view.LatestConfigRevision = cfg.Revision
			view.LatestConfigConfirmed = cfg.Confirmed
		}

		if op, ok := opsByDeployment[seed.DeploymentID]; ok {
			view.ActiveOperationState = op.State
		}

		result = append(result, view)
	}
	return result, nil
}

// ListEnvironments returns all environments bound to the application ordered by
// environments.sort_order ASC, environments.id ASC, enriched with runtime
// state, latest config revision, and active deployment operation state.
func (s *Service) ListEnvironments(ctx context.Context, p authorization.Principal, workspaceID, applicationID string) ([]AppEnvironmentView, error) {
	result := make([]AppEnvironmentView, 0)
	err := s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		app, _, err := s.Access.Application(tx, current, workspaceID, applicationID, authorization.ApplicationRead)
		if err != nil {
			return err
		}
		var ws model.Workspace
		if err := tx.Select("id, slug").First(&ws, "id = ?", workspaceID).Error; err != nil {
			return err
		}
		type joinedRow struct {
			EnvironmentID   string `gorm:"column:environment_id"`
			EnvironmentSlug string `gorm:"column:environment_slug"`
			EnvironmentName string `gorm:"column:environment_name"`
			DeploymentID    string `gorm:"column:deployment_id"`
			ClusterID       string `gorm:"column:cluster_id"`
			ClusterName     string `gorm:"column:cluster_name"`
			BaseDomain      string `gorm:"column:base_domain"`
			IsDefault       bool   `gorm:"column:is_default"`
			AddressSuffix   string `gorm:"column:address_suffix"`
			Status          string `gorm:"column:status"`
		}
		var rows []joinedRow
		if err := tx.Table("application_environments ae").
			Select(`
				ae.environment_id AS environment_id,
				e.slug AS environment_slug,
				e.name AS environment_name,
				d.id AS deployment_id,
				d.cluster_id AS cluster_id,
				COALESCE(n.name, '') AS cluster_name,
				e.base_domain AS base_domain,
				e.is_default AS is_default,
				d.address_suffix AS address_suffix,
				ae.status AS status
			`).
			Joins("INNER JOIN environments e ON e.id = ae.environment_id").
			Joins("JOIN application_deployments d ON d.application_id=ae.application_id AND d.environment_id=e.id AND d.slug='default'").
			Joins("LEFT JOIN clusters n ON n.id = d.cluster_id").
			Where("ae.workspace_id = ? AND ae.application_id = ?", workspaceID, applicationID).
			Order("e.sort_order ASC, e.id ASC").
			Find(&rows).Error; err != nil {
			return err
		}

		seeds := make([]appEnvSeed, 0, len(rows)+1)
		for _, row := range rows {
			seeds = append(seeds, appEnvSeed{
				Env: inventory.EnvironmentView{
					ID:                 row.EnvironmentID,
					Slug:               row.EnvironmentSlug,
					Name:               row.EnvironmentName,
					DefaultClusterID:   row.ClusterID,
					DefaultClusterName: row.ClusterName,
					BaseDomain:         row.BaseDomain,
					IsDefault:          row.IsDefault,
				},
				DeploymentID:  row.DeploymentID,
				AddressSuffix: row.AddressSuffix,
				Status:        row.Status,
			})
		}
		enriched, err := enrichAppEnvironments(tx, workspaceID, applicationID, app.Name, ws.Slug, seeds)
		if err != nil {
			return err
		}
		result = enriched
		return nil
	})
	return result, err
}

// EnableEnvironment creates or reactivates the binding and its real default deployment.
func (s *Service) EnableEnvironment(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string) (AppEnvironmentView, error) {
	var result AppEnvironmentView
	err := s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.Access.Application(tx, current, workspaceID, applicationID, authorization.DeploymentWrite); err != nil {
			return err
		}
		// Serialize environment bindings per application on the application row.
		var app model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&app, "workspace_id = ? AND id = ? AND status = ?", workspaceID, applicationID, model.ResourceActive).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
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
			return authorization.ErrNotFound
		}

		var binding appEnvironmentRecord
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("application_id = ? AND environment_id = ?", applicationID, env.ID).
			Take(&binding).Error
		switch {
		case err == nil:
			if binding.Status != AppEnvironmentActive {
				if err := tx.Model(&appEnvironmentRecord{}).
					Where("id = ?", binding.ID).
					Update("status", AppEnvironmentActive).Error; err != nil {
					return err
				}
				binding.Status = AppEnvironmentActive
			}
		case errors.Is(err, gorm.ErrRecordNotFound):
			binding = appEnvironmentRecord{
				WorkspaceID:   workspaceID,
				ApplicationID: applicationID,
				EnvironmentID: env.ID,
				Status:        AppEnvironmentActive,
			}
			if err := tx.Create(&binding).Error; err != nil {
				return err
			}
		default:
			return err
		}

		if env.DefaultClusterID == "" {
			return authorization.ErrConflict
		}
		slot, err := ensureDefaultDeployment(tx, workspaceID, applicationID, env.ID, env.DefaultClusterID, current.UserID)
		if err != nil {
			return err
		}
		if slot.ClusterID != env.DefaultClusterID {
			if err := tx.Table("clusters").Select("name").Where("id=?", slot.ClusterID).Take(&env.DefaultClusterName).Error; err != nil {
				return err
			}
			env.DefaultClusterID = slot.ClusterID
		}
		if err := audit.RecordWithMetadata(tx, current.UserID, "application.environment.enable", "application_environment", env.ID, &workspaceID, &applicationID, map[string]any{
			"environment_id":   env.ID,
			"environment_slug": env.Slug,
		}); err != nil {
			return err
		}

		enriched, err := enrichAppEnvironments(tx, workspaceID, applicationID, app.Name, ws.Slug, []appEnvSeed{{
			Env:           env,
			DeploymentID:  slot.ID,
			AddressSuffix: slot.AddressSuffix,
			Status:        binding.Status,
		}})
		if err != nil {
			return err
		}
		result = enriched[0]
		return nil
	})
	return result, err
}

// DisableEnvironment marks a non-default application environment binding as
// DISABLED while preserving its suffix reservation. It refuses to disable the
// default environment or any environment with an active deployment or
// non-stopped runtime state. Requires authorization.DeploymentWrite.
func (s *Service) DisableEnvironment(ctx context.Context, p authorization.Principal, workspaceID, applicationID, envIDOrSlug string) error {
	return s.Access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := s.Access.Application(tx, current, workspaceID, applicationID, authorization.DeploymentWrite); err != nil {
			return err
		}
		var app model.Application
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&app, "workspace_id = ? AND id = ? AND status = ?", workspaceID, applicationID, model.ResourceActive).Error; err != nil {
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
		if env.IsDefault {
			return fmt.Errorf("%w: 不能停用默认环境", authorization.ErrInvalid)
		}

		var binding appEnvironmentRecord
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("workspace_id = ? AND application_id = ? AND environment_id = ?", workspaceID, applicationID, env.ID).
			Take(&binding).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return authorization.ErrNotFound
			}
			return err
		}

		var extraDeployCount int64
		if err := tx.Model(&appDeploymentRecord{}).
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND slug <> ?", workspaceID, applicationID, env.ID, naming.DefaultDeploymentSlug).
			Count(&extraDeployCount).Error; err != nil {
			return err
		}
		if extraDeployCount > 0 {
			return fmt.Errorf("%w: 请先删除该环境下的附加部署后再停用环境", authorization.ErrConflict)
		}

		var activeStateCount int64
		if err := tx.Table("application_runtime_states").
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND observed_state NOT IN ('NOT_DEPLOYED', 'STOPPED')", workspaceID, applicationID, env.ID).
			Count(&activeStateCount).Error; err != nil {
			return err
		}
		if activeStateCount > 0 {
			return fmt.Errorf("%w: 该环境仍有运行中的部署，请先停止后再停用环境", authorization.ErrConflict)
		}

		var defaultSlot appDeploymentRecord
		defaultErr := tx.Select("id").
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND slug = ?", workspaceID, applicationID, env.ID, naming.DefaultDeploymentSlug).
			Take(&defaultSlot).Error
		if defaultErr != nil && !errors.Is(defaultErr, gorm.ErrRecordNotFound) {
			return defaultErr
		}
		if defaultSlot.ID != "" {
			if err := checkDatabaseTasks(tx, applicationID, defaultSlot.ID); err != nil {
				return err
			}
		}

		var activeOpCount int64
		if err := tx.Table("deployment_operations").
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND state IN ?", workspaceID, applicationID, env.ID, model.ActiveDeploymentStates()).
			Count(&activeOpCount).Error; err != nil {
			return err
		}
		if activeOpCount > 0 {
			return fmt.Errorf("%w: 该环境有正在进行的部署操作，请等待完成或停止后再停用环境", authorization.ErrConflict)
		}

		if err := tx.Model(&appEnvironmentRecord{}).
			Where("id = ?", binding.ID).
			Update("status", AppEnvironmentDisabled).Error; err != nil {
			return err
		}

		return audit.RecordWithMetadata(tx, current.UserID, "application.environment.disable", "application_environment", env.ID, &workspaceID, &applicationID, map[string]any{
			"environment_id":   env.ID,
			"environment_slug": env.Slug,
		})
	})
}
