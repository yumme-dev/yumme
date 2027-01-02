package transport

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"go.uber.org/zap"
)

// EnrollmentHandler 仅管理登记凭证；证书签发/轮换从独立TLS适配器的真实连接身份取得。
type EnrollmentHandler struct {
	Service *enrollment.Service
	Log     *zap.Logger
}

func NewEnrollmentHandler(service *enrollment.Service, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewEnrollmentServiceHandler(&EnrollmentHandler{service, log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(128<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}
func (h *EnrollmentHandler) CreateClusterRegistration(ctx context.Context, r *connect.Request[platformv1.CreateClusterRegistrationRequest]) (*connect.Response[platformv1.CreateClusterRegistrationResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if h.Service == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群签发CA尚未配置"))
	}
	v, err := h.Service.CreateClusterRegistration(ctx, p, r.Msg.ClusterId)
	if err != nil {
		if errors.Is(err, enrollment.ErrRegistration) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("仅启用状态的集群可生成注册令牌"))
		}
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateClusterRegistrationResponse{Id: v.ID, ClusterId: v.ClusterID, Token: v.Token, ExpiresAt: timestamp(v.ExpiresAt)}), nil
}
func (h *EnrollmentHandler) RevokeWorkerCertificate(ctx context.Context, r *connect.Request[platformv1.RevokeWorkerCertificateRequest]) (*connect.Response[platformv1.RevokeWorkerCertificateResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if h.Service == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("节点签发CA尚未配置"))
	}
	if err := h.Service.RevokeCertificate(ctx, p, r.Msg.Serial); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.RevokeWorkerCertificateResponse{}), nil
}
func (h *EnrollmentHandler) DisableCluster(ctx context.Context, r *connect.Request[platformv1.DisableClusterRequest]) (*connect.Response[platformv1.DisableClusterResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if h.Service == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群签发CA尚未配置"))
	}
	if err := h.Service.DisableCluster(ctx, p, r.Msg.ClusterId); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DisableClusterResponse{}), nil
}
func (h *EnrollmentHandler) EnableCluster(ctx context.Context, r *connect.Request[platformv1.EnableClusterRequest]) (*connect.Response[platformv1.EnableClusterResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if h.Service == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("集群签发CA尚未配置"))
	}
	if err := h.Service.EnableCluster(ctx, p, r.Msg.ClusterId); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.EnableClusterResponse{}), nil
}
