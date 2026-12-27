package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/naming"
	"github.com/yumme-dev/yumme/internal/transport/terminal"
	"gorm.io/gorm"
)

// terminalTargets resolves the browser terminal route onto the cluster that
// currently hosts the application in the target environment and deployment
// slot: it enforces authorization.RuntimeWrite inside the access layer,
// resolves the environment (default when envIDOrSlug is empty) and the
// deployment (default when deploymentSlug is empty), and reads the frozen
// placement from application_runtime_states (cluster identity columns), plus
// the workspace slug and application name. authorization errors are passed
// through unchanged so the terminal handler maps them onto 401/403/404/503.
type terminalTargets struct {
	db     *gorm.DB
	access *authorization.Access
}

func (t terminalTargets) ResolveTerminalTarget(ctx context.Context, principal authorization.Principal, workspaceID, appID, envIDOrSlug, deploymentSlug string) (terminal.Target, error) {
	var target terminal.Target
	err := t.access.Do(ctx, principal, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := t.access.ApplicationWithScope(tx, current, workspaceID, appID, authorization.RuntimeWrite, authscope.ScopeAppSecret); err != nil {
			return err
		}
		env, found, err := inventory.ResolveEnvironment(tx, envIDOrSlug)
		if err != nil {
			return err
		}
		if !found {
			return authorization.ErrNotFound
		}
		deployName := naming.NormalizeDeploymentSlug(deploymentSlug)
		if !naming.ValidDeploymentSlug(deployName) {
			return fmt.Errorf("%w: 部署标识无效", authorization.ErrInvalid)
		}
		slot, err := inventory.ResolveDeployment(tx, workspaceID, appID, env.ID, deployName, true)
		if err != nil {
			return err
		}
		var row struct {
			ClusterID string
			Slug      string
			Name      string
		}
		// application_runtime_states carries one row per deployment_id: the
		// frozen cluster_id owns that slot; undeployed slots return not_found
		// to avoid leaking resource existence.
		query := tx.Table("application_runtime_states").
			Select("application_runtime_states.cluster_id AS cluster_id, workspaces.slug AS slug, applications.name AS name").
			Joins("JOIN workspaces ON workspaces.id = application_runtime_states.workspace_id").
			Joins("JOIN applications ON applications.id = application_runtime_states.application_id").
			Where("application_runtime_states.workspace_id = ? AND application_runtime_states.application_id = ? AND application_runtime_states.deployment_id = ? AND application_runtime_states.cluster_id IS NOT NULL", workspaceID, appID, slot.ID)
		err = query.Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && row.ClusterID == "") {
			return authorization.ErrNotFound
		}
		if err != nil {
			return err
		}
		target = terminal.Target{
			ClusterID:       row.ClusterID,
			WorkspaceID:     workspaceID,
			ApplicationID:   appID,
			SpaceSlug:       row.Slug,
			AppName:         row.Name,
			EnvironmentSlug: env.Slug,
			DeploymentName:  deployName,
		}
		return nil
	})
	if err != nil {
		return terminal.Target{}, err
	}
	return target, nil
}

// terminalAuditor records application.terminal audit events for every terminal
// session outcome. Audit writes are best-effort: the session has already ended,
// so a failed insert is logged by the database layer and never surfaces to the
// browser, and no secret material ever reaches this callback.
type terminalAuditor struct {
	db *gorm.DB
}

func (a terminalAuditor) RecordTerminalSession(ctx context.Context, principal authorization.Principal, workspaceID, appID, result string) {
	// audit_events.actor_id is BIGINT NOT NULL; pre-authentication rejections have no actor ID.
	if principal.UserID == "" {
		return
	}
	workspace, application := workspaceID, appID
	_ = a.db.WithContext(ctx).Create(&model.AuditEvent{
		ActorID: principal.UserID, Action: "application.terminal", ObjectType: "application", ObjectID: appID,
		WorkspaceID: &workspace, ApplicationID: &application, Result: result, TraceID: audit.TraceID(ctx),
	}).Error
}

var _ terminal.TargetResolver = terminalTargets{}
var _ terminal.Auditor = terminalAuditor{}
