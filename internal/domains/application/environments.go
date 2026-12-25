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
	AddressSuffix string    `gorm:"column:address_suffix"`
	Status        string    `gorm:"column:status;default:ACTIVE"`
	CreatedAt     time.Time `gorm:"column:created_at"`
	UpdatedAt     time.Time `gorm:"column:updated_at"`
	CreatedBy     string    `gorm:"column:created_by;default:null"`
	UpdatedBy     string    `gorm:"column:updated_by;default:null"`
}

func (appEnvironmentRecord) TableName() string { return "application_environments" }

// generateAddressSuffix produces a 6-character lowercase alphanumeric suffix
// starting with a letter, matching ck_application_environments_suffix.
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
	AddressSuffix string
	Status        string
}

func enrichAppEnvironments(tx *gorm.DB, workspaceID, applicationID, appName, spaceSlug string, seeds []appEnvSeed) ([]AppEnvironmentView, error) {
	result := make([]AppEnvironmentView, 0, len(seeds))
	if len(seeds) == 0 {
		return result, nil
	}

	type runtimeStateRow struct {
		EnvironmentID    string  `gorm:"column:environment_id"`
		ObservedState    string  `gorm:"column:observed_state"`
		ServingReleaseID *string `gorm:"column:serving_release_id"`
		DesiredReplicas  int32   `gorm:"column:desired_replicas"`
		ReadyReplicas    int32   `gorm:"column:ready_replicas"`
	}
	var stateRows []runtimeStateRow
	if err := tx.Table("application_runtime_states").
		Select("environment_id, observed_state, serving_release_id, desired_replicas, ready_replicas").
		Where("workspace_id = ? AND application_id = ? AND deployment_name = ?", workspaceID, applicationID, naming.DefaultDeploymentSlug).
		Find(&stateRows).Error; err != nil {
		return nil, err
	}
	statesByEnv := make(map[string]runtimeStateRow, len(stateRows))
	for _, st := range stateRows {
		statesByEnv[st.EnvironmentID] = st
	}

	type latestConfigRow struct {
		EnvironmentID string `gorm:"column:environment_id"`
		Revision      int64  `gorm:"column:revision"`
		Confirmed     bool   `gorm:"column:confirmed"`
	}
	var configRows []latestConfigRow
	if err := tx.Raw(`
		SELECT r.environment_id, r.revision, r.confirmed
		FROM runtime_config_revisions r
		INNER JOIN (
			SELECT environment_id, MAX(revision) AS max_rev
			FROM runtime_config_revisions
			WHERE workspace_id = ? AND application_id = ? AND deployment_name = ?
			GROUP BY environment_id
		) m ON r.environment_id = m.environment_id AND r.revision = m.max_rev
		WHERE r.workspace_id = ? AND r.application_id = ? AND r.deployment_name = ?
	`, workspaceID, applicationID, naming.DefaultDeploymentSlug, workspaceID, applicationID, naming.DefaultDeploymentSlug).Scan(&configRows).Error; err != nil {
		return nil, err
	}
	configsByEnv := make(map[string]latestConfigRow, len(configRows))
	for _, cfg := range configRows {
		configsByEnv[cfg.EnvironmentID] = cfg
	}

	type activeOpRow struct {
		EnvironmentID string `gorm:"column:environment_id"`
		State         string `gorm:"column:state"`
	}
	var opRows []activeOpRow
	if err := tx.Table("deployment_operations").
		Select("environment_id, state").
		Where("workspace_id = ? AND application_id = ? AND deployment_name = ? AND active = ?", workspaceID, applicationID, naming.DefaultDeploymentSlug, true).
		Find(&opRows).Error; err != nil {
		return nil, err
	}
	opsByEnv := make(map[string]activeOpRow, len(opRows))
	for _, op := range opRows {
		opsByEnv[op.EnvironmentID] = op
	}

	for _, seed := range seeds {
		env := seed.Env
		view := AppEnvironmentView{
			EnvironmentID:   env.ID,
			EnvironmentSlug: env.Slug,
			EnvironmentName: env.Name,
			ClusterID:       env.DefaultClusterID,
			ClusterName:     env.DefaultClusterName,
			AddressSuffix:   seed.AddressSuffix,
			DefaultDomain:   inventory.DefaultDomainForEnv(appName, seed.AddressSuffix, env),
			InternalHost:    catalog.InternalHostForEnv(appName, env.Slug, spaceSlug),
			Status:          seed.Status,
			ObservedState:   "NOT_DEPLOYED",
			IsDefault:       env.IsDefault,
		}

		if st, ok := statesByEnv[env.ID]; ok {
			view.ObservedState = st.ObservedState
			if st.ServingReleaseID != nil {
				view.ServingReleaseID = *st.ServingReleaseID
			}
			view.DesiredReplicas = st.DesiredReplicas
			view.ReadyReplicas = st.ReadyReplicas
		} else if env.IsDefault {
			if st, ok := statesByEnv["0"]; ok {
				view.ObservedState = st.ObservedState
				if st.ServingReleaseID != nil {
					view.ServingReleaseID = *st.ServingReleaseID
				}
				view.DesiredReplicas = st.DesiredReplicas
				view.ReadyReplicas = st.ReadyReplicas
			}
		}

		if cfg, ok := configsByEnv[env.ID]; ok {
			view.LatestConfigRevision = cfg.Revision
			view.LatestConfigConfirmed = cfg.Confirmed
		} else if env.IsDefault {
			if cfg, ok := configsByEnv["0"]; ok {
				view.LatestConfigRevision = cfg.Revision
				view.LatestConfigConfirmed = cfg.Confirmed
			}
		}

		if op, ok := opsByEnv[env.ID]; ok {
			view.ActiveOperationState = op.State
		} else if env.IsDefault {
			if op, ok := opsByEnv["0"]; ok {
				view.ActiveOperationState = op.State
			}
		}

		result = append(result, view)
	}
	return result, nil
}

// ListEnvironments returns all environments bound to the application ordered by
// environments.sort_order ASC, environments.id ASC, enriched with runtime
// state, latest config revision, and active deployment operation state. If the
// application was created before a default environment existed and a default
// environment now exists, a synthetic default entry is included.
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
				ec.cluster_id AS cluster_id,
				COALESCE(n.name, '') AS cluster_name,
				e.base_domain AS base_domain,
				e.is_default AS is_default,
				ae.address_suffix AS address_suffix,
				ae.status AS status
			`).
			Joins("INNER JOIN environments e ON e.id = ae.environment_id").
			// The environment's default runtime cluster lives in the M:N
			// environment_clusters join table (is_default = TRUE exactly once).
			Joins("LEFT JOIN environment_clusters ec ON ec.environment_id = e.id AND ec.is_default = TRUE").
			Joins("LEFT JOIN clusters n ON n.id = ec.cluster_id").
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
				AddressSuffix: row.AddressSuffix,
				Status:        row.Status,
			})
		}
		if len(seeds) == 0 {
			defaultEnv, found, err := inventory.ResolveEnvironment(tx, "")
			if err != nil {
				return err
			}
			if found {
				seeds = append(seeds, appEnvSeed{
					Env:           defaultEnv,
					AddressSuffix: app.AddressSuffix,
					Status:        AppEnvironmentActive,
				})
			}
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

// EnableEnvironment activates a deployment environment for the application,
// creating its application_environments binding (with a fresh 6-char suffix
// for non-default environments or the application's suffix for the default
// environment) or re-activating a previously disabled row while preserving its
// frozen suffix. Requires authorization.DeploymentWrite.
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
			suffix := app.AddressSuffix
			if !env.IsDefault {
				suffix, err = generateAddressSuffix()
				if err != nil {
					return err
				}
			}
			binding = appEnvironmentRecord{
				WorkspaceID:   workspaceID,
				ApplicationID: applicationID,
				EnvironmentID: env.ID,
				AddressSuffix: suffix,
				Status:        AppEnvironmentActive,
			}
			if err := tx.Create(&binding).Error; err != nil {
				return err
			}
		default:
			return err
		}

		if env.DefaultClusterID != "" {
			if _, err := ensureDefaultDeployment(tx, workspaceID, applicationID, env.ID, env.DefaultClusterID, binding.AddressSuffix, current.UserID); err != nil {
				return err
			}
		}

		if err := audit.RecordWithMetadata(tx, current.UserID, "application.environment.enable", "application_environment", env.ID, &workspaceID, &applicationID, map[string]any{
			"environment_id":   env.ID,
			"environment_slug": env.Slug,
		}); err != nil {
			return err
		}

		enriched, err := enrichAppEnvironments(tx, workspaceID, applicationID, app.Name, ws.Slug, []appEnvSeed{{
			Env:           env,
			AddressSuffix: binding.AddressSuffix,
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

		var activeOpCount int64
		if err := tx.Table("deployment_operations").
			Where("workspace_id = ? AND application_id = ? AND environment_id = ? AND active = ?", workspaceID, applicationID, env.ID, true).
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
