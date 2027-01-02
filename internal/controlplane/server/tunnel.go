package server

import (
	"context"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/transport/tunnel"
	"gorm.io/gorm"
)

type tunnelTargets struct {
	db     *gorm.DB
	access *authorization.Access
}

func (t tunnelTargets) ResolveTunnelTarget(ctx context.Context, p authorization.Principal, ws, app, env, slot string, port int32) (tunnel.Target, error) {
	v, err := (terminalTargets{db: t.db, access: t.access}).ResolveTerminalTarget(ctx, p, ws, app, env, slot)
	if err != nil {
		return tunnel.Target{}, err
	}
	return tunnel.Target{ClusterID: v.ClusterID, WorkspaceID: v.WorkspaceID, ApplicationID: v.ApplicationID, SpaceSlug: v.SpaceSlug, AppName: v.AppName, EnvironmentSlug: v.EnvironmentSlug, DeploymentName: v.DeploymentName, Port: port}, nil
}
func (t tunnelTargets) ReauthorizeTunnel(ctx context.Context, p authorization.Principal, target tunnel.Target) error {
	return t.access.Do(ctx, p, false, func(tx *gorm.DB, current authorization.Principal) error {
		if _, _, err := t.access.ApplicationWithScope(tx, current, target.WorkspaceID, target.ApplicationID, authorization.RuntimeWrite, authscope.ScopeAppSecret); err != nil {
			return err
		}
		env, found, err := inventory.ResolveEnvironment(tx, target.EnvironmentSlug)
		if err != nil {
			return err
		}
		if !found {
			return authorization.ErrNotFound
		}
		slot, err := inventory.ResolveDeployment(tx, target.WorkspaceID, target.ApplicationID, env.ID, target.DeploymentName, true)
		if err != nil {
			return err
		}
		var count int64
		err = tx.Table("application_runtime_states").Where("workspace_id = ? AND application_id = ? AND deployment_id = ? AND cluster_id = ?", target.WorkspaceID, target.ApplicationID, slot.ID, target.ClusterID).Count(&count).Error
		if err != nil {
			return err
		}
		if count == 0 {
			return authorization.ErrNotFound
		}
		return nil
	})
}

type tunnelAuditor struct{ db *gorm.DB }

func (a tunnelAuditor) RecordTunnelEvent(ctx context.Context, event string, p authorization.Principal, ws, app, session, reason string) {
	if p.UserID == "" {
		return
	}
	if reason == "" {
		reason = "SUCCESS"
	}
	_ = a.db.WithContext(ctx).Create(&model.AuditEvent{ActorID: p.UserID, Action: event, ObjectType: "application", ObjectID: app, WorkspaceID: &ws, ApplicationID: &app, Result: reason, TraceID: audit.TraceID(ctx)}).Error
}
