package transport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/backup"
	"go.uber.org/zap"
)

// BackupHandler 适配数据库备份域的 7 个 RPC；授权与审计都收敛在领域服务内，
// 传输层只做错误码映射与视图投影。下载路径只在备份 SUCCEEDED 后下发，
// 交给 /transfer 用户路由鉴权后流式取回。
type BackupHandler struct {
	Service *backup.Service
	Log     *zap.Logger
}

func NewBackupHandler(service *backup.Service, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewBackupServiceHandler(&BackupHandler{service, log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(128<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

// BackupError 把备份域错误映射为 Connect 错误码：不支持模板与对象存储缺失
// 都是调用方可以先检查的前置条件，占用冲突按 aborted 语义返回。
func BackupError(log *zap.Logger, err error) error {
	switch {
	case errors.Is(err, backup.ErrUnsupported):
		return connect.NewError(connect.CodeFailedPrecondition, backup.ErrUnsupported)
	case errors.Is(err, backup.ErrBusy):
		return connect.NewError(connect.CodeAborted, backup.ErrBusy)
	case errors.Is(err, backup.ErrUnavailable):
		return connect.NewError(connect.CodeUnavailable, backup.ErrUnavailable)
	default:
		return RPCError(log, err)
	}
}

// optionalID dereferences a nullable frozen id (SQL NULL = built-in store)
// into the empty string the API contract uses for the built-in target.
func optionalID(id *string) string {
	if id == nil {
		return ""
	}
	return *id
}

func backupPolicyMessage(v backup.PolicyView) *platformv1.BackupPolicy {
	return &platformv1.BackupPolicy{Id: v.ID, WorkspaceId: v.WorkspaceID, ApplicationId: v.ApplicationID, EnvironmentId: v.EnvironmentID, DeploymentId: v.DeploymentID, Engine: v.Engine, Enabled: v.Enabled, CronExpr: v.CronExpr, RetentionCount: v.RetentionCount, StorageTargetId: optionalID(v.StorageTargetID), StorageTargetName: v.StorageTargetName, EncryptBackups: v.EncryptBackups, NextRunAt: optionalTimestamp(v.NextRunAt), LastEvaluatedAt: optionalTimestamp(v.LastEvaluatedAt), Revision: v.Revision, UpdatedAt: timestamp(v.UpdatedAt)}
}

func backupRecordMessage(v backup.BackupView) *platformv1.BackupRecord {
	message := &platformv1.BackupRecord{Id: v.ID, WorkspaceId: v.WorkspaceID, ApplicationId: v.ApplicationID, EnvironmentId: v.EnvironmentID, DeploymentId: v.DeploymentID, PolicyId: v.PolicyID, TriggerType: v.TriggerType, Engine: v.Engine, State: v.State, SizeBytes: v.SizeBytes, Sha256: v.SHA256, ErrorMessage: v.ErrorMessage, StorageTargetId: optionalID(v.StorageTargetID), StorageTargetName: v.StorageTargetName, IsEncrypted: v.IsEncrypted, EncryptionVersion: v.EncryptionVersion, CiphertextSizeBytes: v.CiphertextSizeBytes, CreatedAt: timestamp(v.CreatedAt), StartedAt: optionalTimestamp(v.StartedAt), FinishedAt: optionalTimestamp(v.FinishedAt)}
	// 下载路径只对已成功的备份成立；进行中或已删除的记录没有可下载负载。
	if v.State == backup.StateSucceeded {
		message.DownloadPath = fmt.Sprintf("/transfer/w/%s/apps/%s/deployments/%s/backups/%s", v.WorkspaceID, v.ApplicationID, v.DeploymentID, v.ID)
	}
	return message
}

func restoreRecordMessage(v backup.RestoreView) *platformv1.RestoreRecord {
	return &platformv1.RestoreRecord{Id: v.ID, WorkspaceId: v.WorkspaceID, ApplicationId: v.ApplicationID, EnvironmentId: v.EnvironmentID, DeploymentId: v.DeploymentID, BackupId: v.BackupID, Engine: v.Engine, State: v.State, ErrorMessage: v.ErrorMessage, CreatedAt: timestamp(v.CreatedAt), StartedAt: optionalTimestamp(v.StartedAt), FinishedAt: optionalTimestamp(v.FinishedAt)}
}

func (h *BackupHandler) GetBackupPolicy(ctx context.Context, req *connect.Request[platformv1.GetBackupPolicyRequest]) (*connect.Response[platformv1.GetBackupPolicyResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	v, err := h.Service.GetPolicy(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.DeploymentId)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	response := &platformv1.GetBackupPolicyResponse{Supported: v.Supported, Engine: v.Engine, UnsupportedReason: v.UnsupportedReason}
	if v.Policy != nil {
		response.Policy = backupPolicyMessage(*v.Policy)
	}
	return connect.NewResponse(response), nil
}

func (h *BackupHandler) SaveBackupPolicy(ctx context.Context, req *connect.Request[platformv1.SaveBackupPolicyRequest]) (*connect.Response[platformv1.SaveBackupPolicyResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	v, err := h.Service.SavePolicy(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.DeploymentId, backup.SavePolicyInput{Enabled: req.Msg.Enabled, CronExpr: req.Msg.CronExpr, RetentionCount: req.Msg.RetentionCount, StorageTargetID: req.Msg.StorageTargetId, EncryptBackups: req.Msg.EncryptBackups, ExpectedRevision: req.Msg.ExpectedRevision})
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.SaveBackupPolicyResponse{Policy: backupPolicyMessage(v)}), nil
}

func (h *BackupHandler) CreateBackup(ctx context.Context, req *connect.Request[platformv1.CreateBackupRequest]) (*connect.Response[platformv1.CreateBackupResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	v, err := h.Service.CreateBackupWithOptions(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.DeploymentId, backup.CreateBackupInput{StorageTargetID: req.Msg.StorageTargetId, EncryptBackups: req.Msg.EncryptBackups})
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateBackupResponse{Backup: backupRecordMessage(v)}), nil
}

func (h *BackupHandler) ListBackups(ctx context.Context, req *connect.Request[platformv1.ListBackupsRequest]) (*connect.Response[platformv1.ListBackupsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	page, err := h.Service.ListBackups(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.DeploymentId, int(req.Msg.Limit), req.Msg.Cursor)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	response := &platformv1.ListBackupsResponse{NextCursor: page.NextCursor}
	for _, item := range page.Items {
		response.Backups = append(response.Backups, backupRecordMessage(item))
	}
	return connect.NewResponse(response), nil
}

func (h *BackupHandler) DeleteBackup(ctx context.Context, req *connect.Request[platformv1.DeleteBackupRequest]) (*connect.Response[platformv1.DeleteBackupResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	if err := h.Service.DeleteBackup(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.DeploymentId, req.Msg.BackupId); err != nil {
		return nil, BackupError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeleteBackupResponse{}), nil
}

func (h *BackupHandler) CreateRestore(ctx context.Context, req *connect.Request[platformv1.CreateRestoreRequest]) (*connect.Response[platformv1.CreateRestoreResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	v, err := h.Service.CreateRestore(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.DeploymentId, req.Msg.BackupId, req.Msg.Confirmation)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateRestoreResponse{Restore: restoreRecordMessage(v)}), nil
}

func (h *BackupHandler) ListRestores(ctx context.Context, req *connect.Request[platformv1.ListRestoresRequest]) (*connect.Response[platformv1.ListRestoresResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	page, err := h.Service.ListRestores(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.DeploymentId, int(req.Msg.Limit), req.Msg.Cursor)
	if err != nil {
		return nil, BackupError(h.Log, err)
	}
	response := &platformv1.ListRestoresResponse{NextCursor: page.NextCursor}
	for _, item := range page.Items {
		response.Restores = append(response.Restores, restoreRecordMessage(item))
	}
	return connect.NewResponse(response), nil
}

// backupDeadline 是一次备份负载传输的绝对读写截止；dump 体积可达 GiB 量级，
// 慢速链路不能被业务入口的 30s 超时截断（/transfer 入口已豁免整体超时）。
const backupDeadline = 25 * time.Minute
