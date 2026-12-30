package transport

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"go.uber.org/zap"
)

// StorageTargetHandler 适配存储目标域的 7 个 RPC；授权与审计都收敛在领域服务内，
// 传输层只做错误码映射与视图投影。access_key/secret_key 是只写字段，任何响应
// 都不包含凭据，只有掩码提示。
type StorageTargetHandler struct {
	Service *storage.Service
	Log     *zap.Logger
}

func NewStorageTargetHandler(service *storage.Service, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewStorageTargetServiceHandler(&StorageTargetHandler{Service: service, Log: log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(128<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

// StorageTargetError maps domain failures to Connect codes. A missing builtin
// store is a deployment precondition, so it surfaces as unavailable.
func StorageTargetError(log *zap.Logger, err error) error {
	switch {
	case errors.Is(err, objectstore.ErrUnavailable):
		return connect.NewError(connect.CodeUnavailable, objectstore.ErrUnavailable)
	default:
		return RPCError(log, err)
	}
}

func storageTargetMessage(v storage.Target) *platformv1.StorageTarget {
	return &platformv1.StorageTarget{Id: v.ID, Name: v.Name, Provider: v.Provider, Endpoint: v.Endpoint, Region: v.Region, Bucket: v.Bucket, Prefix: v.Prefix, PathStyle: v.PathStyle, AccessKeyHint: v.AccessKeyHint, EncryptionMode: v.EncryptionMode, Status: v.Status, IsBuiltin: v.IsBuiltin, Revision: v.Revision, VerifiedAt: optionalTimestamp(v.VerifiedAt), VerifiedRevision: v.VerifiedRevision, CreatedAt: timestamp(v.CreatedAt), UpdatedAt: timestamp(v.UpdatedAt)}
}

func storageTargetSummaryMessage(v storage.TargetSummary) *platformv1.StorageTargetSummary {
	return &platformv1.StorageTargetSummary{Id: v.ID, Name: v.Name, Provider: v.Provider, Status: v.Status, IsBuiltin: v.IsBuiltin, EncryptionMode: v.EncryptionMode, AccessKeyHint: v.AccessKeyHint}
}

func (h *StorageTargetHandler) ListStorageTargets(ctx context.Context, _ *connect.Request[platformv1.ListStorageTargetsRequest]) (*connect.Response[platformv1.ListStorageTargetsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	targets, err := h.Service.List(ctx, p)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	response := &platformv1.ListStorageTargetsResponse{}
	for _, target := range targets {
		response.Targets = append(response.Targets, storageTargetMessage(target))
	}
	return connect.NewResponse(response), nil
}

func (h *StorageTargetHandler) GetStorageTarget(ctx context.Context, req *connect.Request[platformv1.GetStorageTargetRequest]) (*connect.Response[platformv1.GetStorageTargetResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	target, err := h.Service.Get(ctx, p, req.Msg.StorageTargetId)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetStorageTargetResponse{Target: storageTargetMessage(target)}), nil
}

func (h *StorageTargetHandler) CreateStorageTarget(ctx context.Context, req *connect.Request[platformv1.CreateStorageTargetRequest]) (*connect.Response[platformv1.CreateStorageTargetResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	target, err := h.Service.Create(ctx, p, storage.CreateInput{Name: req.Msg.Name, Provider: req.Msg.Provider, Endpoint: req.Msg.Endpoint, Region: req.Msg.Region, Bucket: req.Msg.Bucket, Prefix: req.Msg.Prefix, PathStyle: req.Msg.PathStyle, AccessKey: req.Msg.AccessKey, SecretKey: req.Msg.SecretKey, EncryptionMode: req.Msg.EncryptionMode})
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateStorageTargetResponse{Target: storageTargetMessage(target)}), nil
}

func (h *StorageTargetHandler) UpdateStorageTarget(ctx context.Context, req *connect.Request[platformv1.UpdateStorageTargetRequest]) (*connect.Response[platformv1.UpdateStorageTargetResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	input := storage.UpdateInput{Name: req.Msg.Name, Endpoint: req.Msg.Endpoint, Region: req.Msg.Region, Bucket: req.Msg.Bucket, Prefix: req.Msg.Prefix, PathStyle: req.Msg.PathStyle, EncryptionMode: req.Msg.EncryptionMode, Status: req.Msg.Status, ExpectedRevision: req.Msg.ExpectedRevision}
	// The proto fields are optional: set (non-nil) rotates the credential.
	if req.Msg.AccessKey != nil {
		accessKey := *req.Msg.AccessKey
		input.AccessKey = &accessKey
	}
	if req.Msg.SecretKey != nil {
		secretKey := *req.Msg.SecretKey
		input.SecretKey = &secretKey
	}
	target, err := h.Service.Update(ctx, p, req.Msg.StorageTargetId, input)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.UpdateStorageTargetResponse{Target: storageTargetMessage(target)}), nil
}

func (h *StorageTargetHandler) DeleteStorageTarget(ctx context.Context, req *connect.Request[platformv1.DeleteStorageTargetRequest]) (*connect.Response[platformv1.DeleteStorageTargetResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	if err := h.Service.Delete(ctx, p, req.Msg.StorageTargetId, req.Msg.ExpectedRevision); err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeleteStorageTargetResponse{}), nil
}

func (h *StorageTargetHandler) TestStorageTarget(ctx context.Context, req *connect.Request[platformv1.TestStorageTargetRequest]) (*connect.Response[platformv1.TestStorageTargetResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	result, err := h.Service.Test(ctx, p, storage.TestInput{StorageTargetID: req.Msg.StorageTargetId, ExpectedRevision: req.Msg.ExpectedRevision, Provider: req.Msg.Provider, Endpoint: req.Msg.Endpoint, Region: req.Msg.Region, Bucket: req.Msg.Bucket, Prefix: req.Msg.Prefix, PathStyle: req.Msg.PathStyle, AccessKey: req.Msg.AccessKey, SecretKey: req.Msg.SecretKey})
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.TestStorageTargetResponse{Ok: result.OK, Message: result.Message, TestedAt: timestamp(result.TestedAt), VerifiedRevision: result.VerifiedRevision}), nil
}

func (h *StorageTargetHandler) ListAvailableStorageTargets(ctx context.Context, _ *connect.Request[platformv1.ListAvailableStorageTargetsRequest]) (*connect.Response[platformv1.ListAvailableStorageTargetsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	targets, err := h.Service.ListAvailable(ctx, p)
	if err != nil {
		return nil, StorageTargetError(h.Log, err)
	}
	response := &platformv1.ListAvailableStorageTargetsResponse{}
	for _, target := range targets {
		response.Targets = append(response.Targets, storageTargetSummaryMessage(target))
	}
	return connect.NewResponse(response), nil
}
