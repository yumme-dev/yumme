package mcp

import (
	"context"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	backupdomain "github.com/yumme-dev/yumme/internal/domains/backup"
)

// backup_restore 的确认名必须与应用名完全一致；领域服务按当前应用名复查，
// MCP 只在参数层面要求非空并把原值透传。
type backupPolicyGetInput struct {
	appTarget
	DeploymentID string `json:"deploymentId" jsonschema:"目标部署 ID"`
}

type backupPolicySaveInput struct {
	StorageTargetID string `json:"storageTargetId,omitempty"`
	EncryptionMode  string `json:"encryptionMode,omitempty"`
	appTarget
	DeploymentID     string `json:"deploymentId" jsonschema:"目标部署 ID"`
	Enabled          bool   `json:"enabled" jsonschema:"是否启用定时备份"`
	CronExpr         string `json:"cronExpr" jsonschema:"UTC cron 表达式；两次触发间隔至少 15 分钟"`
	RetentionCount   int32  `json:"retentionCount" jsonschema:"保留的成功备份数量（1-90）"`
	ExpectedRevision int64  `json:"expectedRevision,omitempty" jsonschema:"预期版本号；0 表示首次创建"`
}

type backupCreateInput struct {
	StorageTargetID string `json:"storageTargetId,omitempty"`
	EncryptBackups  *bool  `json:"encryptBackups,omitempty"`
	appTarget
	DeploymentID string `json:"deploymentId" jsonschema:"目标部署 ID"`
}

type backupListInput struct {
	appTarget
	pageInput
	DeploymentID string `json:"deploymentId" jsonschema:"目标部署 ID"`
}

type backupDeleteInput struct {
	appTarget
	DeploymentID string `json:"deploymentId" jsonschema:"目标部署 ID"`
	BackupID     string `json:"backupId" jsonschema:"备份 ID"`
}

type backupRestoreInput struct {
	appTarget
	DeploymentID string `json:"deploymentId" jsonschema:"目标部署 ID"`
	BackupID     string `json:"backupId" jsonschema:"备份 ID"`
	Confirmation string `json:"confirmation" jsonschema:"须与应用名称完全一致以确认覆盖恢复"`
}

type backupRestoreListInput struct {
	appTarget
	pageInput
	DeploymentID string `json:"deploymentId" jsonschema:"目标部署 ID"`
}

// registerBackupTools 把数据库备份/恢复域暴露为 7 个 MCP 工具；服务未装配
// 时不注册假能力。
func registerBackupTools(server *sdk.Server, s scope) {
	if s.services.Backups == nil {
		return
	}
	typedTool(server, "backup_policy_get", "读取应用的数据库备份支持状态与当前定时备份策略（PostgreSQL / MySQL / Redis 模板）。", annotations(true, false, true, false), func(ctx context.Context, in backupPolicyGetInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.DeploymentID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或部署 ID 无效")
		}
		out, err := s.services.Backups.GetPolicy(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.DeploymentID)
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "backup_policy_save", "创建或更新应用的定时备份策略（cron 表达式与保留份数，乐观版本锁）。", annotations(false, true, true, false), func(ctx context.Context, in backupPolicySaveInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.DeploymentID) || in.RetentionCount < 1 || in.CronExpr == "" || in.ExpectedRevision < 0 {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、部署 ID、cron 表达式或保留份数无效")
		}
		if in.EncryptionMode != "" && in.EncryptionMode != "OPTIONAL" && in.EncryptionMode != "REQUIRED" {
			return nil, toolError("INVALID_ARGUMENT", "Invalid encryption mode")
		}
		out, err := s.services.Backups.SavePolicy(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.DeploymentID, backupdomain.SavePolicyInput{Enabled: in.Enabled, CronExpr: in.CronExpr, RetentionCount: in.RetentionCount, ExpectedRevision: in.ExpectedRevision, StorageTargetID: in.StorageTargetID, EncryptBackups: in.EncryptionMode == "REQUIRED"})
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "backup_create", "为应用受理一次手动数据库备份；同一部署同时只允许一个进行中的备份或恢复任务。", annotations(false, false, false, false), func(ctx context.Context, in backupCreateInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.DeploymentID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位或部署 ID 无效")
		}
		out, err := s.services.Backups.CreateBackupWithOptions(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.DeploymentID, backupdomain.CreateBackupInput{StorageTargetID: in.StorageTargetID, EncryptBackups: in.EncryptBackups})
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "backup_list", "分页列出应用的备份记录（新到旧，含状态、大小与校验和；已删除的不返回）。", annotations(true, false, true, false), func(ctx context.Context, in backupListInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.DeploymentID) || !validPage(in.pageInput) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、部署 ID 或分页参数无效")
		}
		out, err := s.services.Backups.ListBackups(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.DeploymentID, in.Limit, in.Cursor)
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "backup_delete", "删除一条已完成且无在途任务的备份并回收对象存储负载；重复删除幂等。", annotations(false, true, true, false), func(ctx context.Context, in backupDeleteInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.DeploymentID) || !validID(in.BackupID) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、部署 ID 或备份 ID 无效")
		}
		if err := s.services.Backups.DeleteBackup(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.DeploymentID, in.BackupID); err != nil {
			return nil, failure(err)
		}
		return map[string]any{"deleted": true, "backupId": in.BackupID}, nil
	})
	typedTool(server, "backup_restore", "用指定备份覆盖恢复应用数据库；会中断当前数据，confirmation 必须与应用名称完全一致。", annotations(false, true, false, false), func(ctx context.Context, in backupRestoreInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.DeploymentID) || !validID(in.BackupID) || in.Confirmation == "" {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、部署 ID、备份 ID 或确认名无效")
		}
		out, err := s.services.Backups.CreateRestore(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.DeploymentID, in.BackupID, in.Confirmation)
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
	typedTool(server, "backup_restore_list", "分页列出应用的数据库恢复记录（新到旧，含状态、引擎与错误信息）。", annotations(true, false, true, false), func(ctx context.Context, in backupRestoreListInput) (any, *sdk.CallToolResult) {
		if !validApp(in.appTarget) || !validID(in.DeploymentID) || !validPage(in.pageInput) {
			return nil, toolError("INVALID_ARGUMENT", "应用定位、部署 ID 或分页参数无效")
		}
		out, err := s.services.Backups.ListRestores(ctx, s.caller(ctx), in.WorkspaceID, in.ApplicationID, in.DeploymentID, in.Limit, in.Cursor)
		if err != nil {
			return nil, failure(err)
		}
		return out, nil
	})
}
