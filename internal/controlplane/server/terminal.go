package server

import (
	"context"
	"errors"

	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/transport/terminal"
	"gorm.io/gorm"
)

// terminalTargets resolves the browser terminal route onto the worker node
// that currently hosts the application: it enforces authorization.RuntimeWrite
// inside the access layer and reads the frozen placement from
// application_runtime_states (node identity columns), plus the workspace slug
// and application name. authorization errors are passed through unchanged so
// the terminal handler maps them onto 401/403/404/503.
type terminalTargets struct {
	db     *gorm.DB
	access *authorization.Access
}

func (t terminalTargets) ResolveTerminalTarget(ctx context.Context, principal authorization.Principal, workspaceID, appID string) (terminal.Target, error) {
	var target terminal.Target
	err := t.access.Do(ctx, principal, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := t.access.Application(tx, current, workspaceID, appID, authorization.RuntimeWrite); err != nil {
			return err
		}
		var row struct {
			NodeID string
			Slug   string
			Name   string
		}
		// application_runtime_states 每个应用一行：冻结的放置列（node_id 非空）即
		// 当前宿主节点；尚未部署的应用没有放置，按 not_found 掩盖存在性。
		err := tx.Table("application_runtime_states").
			Select("application_runtime_states.node_id AS node_id, workspaces.slug AS slug, applications.name AS name").
			Joins("JOIN workspaces ON workspaces.id = application_runtime_states.workspace_id").
			Joins("JOIN applications ON applications.id = application_runtime_states.application_id").
			Where("application_runtime_states.workspace_id = ? AND application_runtime_states.application_id = ? AND application_runtime_states.node_id IS NOT NULL", workspaceID, appID).
			Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) || (err == nil && row.NodeID == "") {
			return authorization.ErrNotFound
		}
		if err != nil {
			return err
		}
		target = terminal.Target{NodeID: row.NodeID, WorkspaceID: workspaceID, ApplicationID: appID, SpaceSlug: row.Slug, AppName: row.Name}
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
