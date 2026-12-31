package transport

import (
	"context"
	"net/http"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"go.uber.org/zap"
)

// SharedVariableHandler 适配统一共享变量域的 4 个 RPC；授权、锁序与审计都收
// 敛在领域服务内，传输层只做错误码映射与视图投影。敏感值只进不出：任何读
// 路径（列表与预览）都不返回敏感明文，仅通过 HasValue / Sensitive 标记事实。
type SharedVariableHandler struct {
	Service *sharedvar.Service
	Log     *zap.Logger
}

func NewSharedVariableHandler(service *sharedvar.Service, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewSharedVariableServiceHandler(&SharedVariableHandler{Service: service, Log: log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(128<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

func sharedVariableMessage(v sharedvar.VariableView) *platformv1.SharedVariable {
	return &platformv1.SharedVariable{
		Id: v.ID, ScopeType: v.ScopeType, ScopeId: v.ScopeID,
		EnvironmentId: v.EnvironmentID, Name: v.Name, Sensitive: v.Sensitive,
		// Write-only guarantee: sensitive values never carry plaintext.
		Value:             v.Value,
		HasValue:          v.HasValue,
		ConsumerScopeMode: v.ConsumerScopeMode,
		AllowedTargetIds:  nonEmptyStrings(v.AllowedTargetIDs),
		Description:       v.Description, Revision: v.Revision,
		CreatedAt: timestamp(v.CreatedAt), UpdatedAt: timestamp(v.UpdatedAt),
	}
}

func nonEmptyStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func (h *SharedVariableHandler) ListSharedVariables(ctx context.Context, req *connect.Request[platformv1.ListSharedVariablesRequest]) (*connect.Response[platformv1.ListSharedVariablesResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	variables, err := h.Service.List(ctx, p, req.Msg.ScopeType, req.Msg.ScopeId, req.Msg.EnvironmentId)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	response := &platformv1.ListSharedVariablesResponse{Variables: []*platformv1.SharedVariable{}}
	for _, variable := range variables {
		response.Variables = append(response.Variables, sharedVariableMessage(variable))
	}
	return connect.NewResponse(response), nil
}

func (h *SharedVariableHandler) UpsertSharedVariable(ctx context.Context, req *connect.Request[platformv1.UpsertSharedVariableRequest]) (*connect.Response[platformv1.UpsertSharedVariableResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	variable, err := h.Service.Upsert(ctx, p, sharedvar.UpsertInput{
		VariableID: req.Msg.VariableId, ScopeType: req.Msg.ScopeType, ScopeID: req.Msg.ScopeId,
		EnvironmentID: req.Msg.EnvironmentId, Name: req.Msg.Name, Sensitive: req.Msg.GetSensitive(), PreserveSensitivity: req.Msg.Sensitive == nil,
		Value: req.Msg.Value, ConsumerScopeMode: req.Msg.ConsumerScopeMode,
		AllowedTargetIDs: req.Msg.AllowedTargetIds, Description: req.Msg.Description,
		ExpectedRevision: req.Msg.ExpectedRevision,
	})
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.UpsertSharedVariableResponse{Variable: sharedVariableMessage(variable)}), nil
}

func (h *SharedVariableHandler) DeleteSharedVariable(ctx context.Context, req *connect.Request[platformv1.DeleteSharedVariableRequest]) (*connect.Response[platformv1.DeleteSharedVariableResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Service.Delete(ctx, p, req.Msg.VariableId, req.Msg.ScopeType, req.Msg.ScopeId, req.Msg.ExpectedRevision); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeleteSharedVariableResponse{}), nil
}

func (h *SharedVariableHandler) PreviewResolvedVariables(ctx context.Context, req *connect.Request[platformv1.PreviewResolvedVariablesRequest]) (*connect.Response[platformv1.PreviewResolvedVariablesResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	preview, err := h.Service.PreviewResolvedVariables(ctx, p, req.Msg.WorkspaceId, req.Msg.ApplicationId, req.Msg.EnvironmentId, req.Msg.DeploymentName)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	response := &platformv1.PreviewResolvedVariablesResponse{
		Variables:  []*platformv1.SharedVariablePreviewItem{},
		TotalCount: preview.TotalCount,
		Errors:     nonEmptyStrings(preview.Errors),
	}
	for _, item := range preview.Items {
		response.Variables = append(response.Variables, &platformv1.SharedVariablePreviewItem{
			Name: item.Name, SourceScope: item.SourceScope,
			SourceEnvironmentId: item.SourceEnvironmentID,
			Sensitive:           item.Sensitive,
			// Sensitive plaintext is never returned, not even for winners.
			PlainValue: item.PlainValue,
			ShadowedBy: item.ShadowedBy, Authorized: item.Authorized,
		})
	}
	return connect.NewResponse(response), nil
}
