package transport

import (
	"context"
	"net/http"
	"strconv"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"go.uber.org/zap"
)

// NotificationHandler 适配通知中心域的 7 个 RPC；授权与审计都收敛在领域服务
// 内，传输层只做错误码映射与视图投影。渠道配置只在创建/更新/测试时进入控制
// 面，任何读取路径只返回脱敏后的 ConfigSummary。
type NotificationHandler struct {
	Service *notification.Service
	Log     *zap.Logger
}

func NewNotificationHandler(service *notification.Service, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewNotificationServiceHandler(&NotificationHandler{Service: service, Log: log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(128<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

func notificationChannelMessage(v notification.ChannelView) *platformv1.NotificationChannel {
	return &platformv1.NotificationChannel{
		Id: strconv.FormatInt(v.ID, 10), Name: v.Name, ChannelType: v.ChannelType,
		Enabled: v.Enabled, ScopeMode: v.ScopeMode,
		Events: notificationStringList(v.Events), WorkspaceIds: notificationStringList(v.WorkspaceIDs),
		ConfigSummary: v.ConfigSummary, Revision: v.Revision,
		CreatedAt: timestamp(v.CreatedAt), UpdatedAt: timestamp(v.UpdatedAt),
	}
}

func notificationDeliveryMessage(v notification.DeliveryView) *platformv1.NotificationDelivery {
	return &platformv1.NotificationDelivery{
		Id: strconv.FormatInt(v.ID, 10), ChannelId: strconv.FormatInt(v.ChannelID, 10),
		EventType: v.EventType, WorkspaceId: v.WorkspaceID, ApplicationId: v.ApplicationID, ClusterId: v.ClusterID,
		State: v.State, AttemptCount: v.AttemptCount, LastError: v.LastError,
		SentAt: optionalTimestamp(v.SentAt), CreatedAt: timestamp(v.CreatedAt),
	}
}

// notificationStringList keeps proto repeated fields non-nil for stable
// JSON encoding.
func notificationStringList(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func (h *NotificationHandler) ListNotificationChannels(ctx context.Context, _ *connect.Request[platformv1.ListNotificationChannelsRequest]) (*connect.Response[platformv1.ListNotificationChannelsResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	channels, err := h.Service.ListChannels(ctx, p)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	response := &platformv1.ListNotificationChannelsResponse{}
	for _, channel := range channels {
		response.Channels = append(response.Channels, notificationChannelMessage(channel))
	}
	return connect.NewResponse(response), nil
}

func (h *NotificationHandler) GetNotificationChannel(ctx context.Context, req *connect.Request[platformv1.GetNotificationChannelRequest]) (*connect.Response[platformv1.GetNotificationChannelResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	channel, err := h.Service.GetChannel(ctx, p, req.Msg.ChannelId)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.GetNotificationChannelResponse{Channel: notificationChannelMessage(channel)}), nil
}

func (h *NotificationHandler) CreateNotificationChannel(ctx context.Context, req *connect.Request[platformv1.CreateNotificationChannelRequest]) (*connect.Response[platformv1.CreateNotificationChannelResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	channel, err := h.Service.CreateChannel(ctx, p, notification.CreateChannelInput{
		Name: req.Msg.Name, ChannelType: req.Msg.ChannelType, Enabled: req.Msg.Enabled,
		ScopeMode: req.Msg.ScopeMode, Events: req.Msg.Events, WorkspaceIDs: req.Msg.WorkspaceIds,
		ConfigJSON: req.Msg.ConfigJson,
	})
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateNotificationChannelResponse{Channel: notificationChannelMessage(channel)}), nil
}

func (h *NotificationHandler) UpdateNotificationChannel(ctx context.Context, req *connect.Request[platformv1.UpdateNotificationChannelRequest]) (*connect.Response[platformv1.UpdateNotificationChannelResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	channel, err := h.Service.UpdateChannel(ctx, p, req.Msg.ChannelId, notification.UpdateChannelInput{
		Name: req.Msg.Name, Enabled: req.Msg.Enabled, ScopeMode: req.Msg.ScopeMode,
		Events: req.Msg.Events, WorkspaceIDs: req.Msg.WorkspaceIds, ConfigJSON: req.Msg.ConfigJson,
		ExpectedRevision: req.Msg.ExpectedRevision,
	})
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.UpdateNotificationChannelResponse{Channel: notificationChannelMessage(channel)}), nil
}

func (h *NotificationHandler) DeleteNotificationChannel(ctx context.Context, req *connect.Request[platformv1.DeleteNotificationChannelRequest]) (*connect.Response[platformv1.DeleteNotificationChannelResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	if err := h.Service.DeleteChannel(ctx, p, req.Msg.ChannelId); err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeleteNotificationChannelResponse{}), nil
}

func (h *NotificationHandler) TestNotificationChannel(ctx context.Context, req *connect.Request[platformv1.TestNotificationChannelRequest]) (*connect.Response[platformv1.TestNotificationChannelResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	result, err := h.Service.TestChannel(ctx, p, req.Msg.ChannelId, req.Msg.ChannelType, req.Msg.ConfigJson, req.Msg.ExpectedRevision)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.TestNotificationChannelResponse{Ok: result.OK, Message: result.Message, TestedAt: timestamp(result.TestedAt)}), nil
}

func (h *NotificationHandler) ListNotificationDeliveries(ctx context.Context, req *connect.Request[platformv1.ListNotificationDeliveriesRequest]) (*connect.Response[platformv1.ListNotificationDeliveriesResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	page, err := h.Service.ListDeliveries(ctx, p, req.Msg.ChannelId, int(req.Msg.Limit), req.Msg.Cursor)
	if err != nil {
		return nil, RPCError(h.Log, err)
	}
	response := &platformv1.ListNotificationDeliveriesResponse{NextCursor: page.NextCursor}
	for _, delivery := range page.Items {
		response.Deliveries = append(response.Deliveries, notificationDeliveryMessage(delivery))
	}
	return connect.NewResponse(response), nil
}
