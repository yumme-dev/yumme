package transport

import (
	"context"
	"encoding/json"
	"net/http"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"go.uber.org/zap"
)

// UsernameResolver 批量按用户 ID 查询可读用户名，供审计记录只读展示。
type UsernameResolver interface {
	ResolveUsernames(ctx context.Context, userIDs []string) (map[string]string, error)
}

type AuditHandler struct {
	service   *audit.Service
	usernames UsernameResolver
	log       *zap.Logger
}

func NewAuditHandler(service *audit.Service, usernames UsernameResolver, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewAuditServiceHandler(&AuditHandler{service: service, usernames: usernames, log: log},
		append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(256<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

func (h *AuditHandler) ListAuditEvents(ctx context.Context, req *connect.Request[platformv1.ListAuditEventsRequest]) (*connect.Response[platformv1.ListAuditEventsResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, RPCError(h.log, err)
	}
	page, err := h.service.ListFiltered(ctx, principal, audit.ListFilter{
		WorkspaceID: req.Msg.WorkspaceId,
		Limit:       int(req.Msg.Limit),
		Cursor:      req.Msg.Cursor,
		Action:      req.Msg.Action,
		Result:      req.Msg.Result,
		Actor:       req.Msg.Actor,
		TraceID:     req.Msg.TraceId,
	})
	if err != nil {
		return nil, RPCError(h.log, err)
	}
	var names map[string]string
	if h.usernames != nil && len(page.Events) > 0 {
		ids := make([]string, 0, len(page.Events))
		for _, event := range page.Events {
			if event.ActorID != "" {
				ids = append(ids, event.ActorID)
			}
		}
		if len(ids) > 0 {
			names, err = h.usernames.ResolveUsernames(ctx, ids)
			if err != nil {
				return nil, RPCError(h.log, err)
			}
		}
	}
	response := &platformv1.ListAuditEventsResponse{NextCursor: page.NextCursor}
	for _, event := range page.Events {
		item := &platformv1.AuditEvent{
			Id: event.ID, ActorId: event.ActorID, ActorUsername: names[event.ActorID], Action: event.Action, ObjectType: event.ObjectType,
			ObjectId: event.ObjectID, Result: event.Result, TraceId: event.TraceID, CreatedAt: timestamp(event.CreatedAt),
		}
		if event.WorkspaceID != nil {
			item.WorkspaceId = *event.WorkspaceID
		}
		if event.ApplicationID != nil {
			item.ApplicationId = *event.ApplicationID
		}
		// Structured writer metadata serializes to the JSON object string the
		// API contract exposes; nil metadata stays empty.
		if len(event.Metadata) > 0 {
			if raw, err := json.Marshal(event.Metadata); err == nil {
				item.MetadataJson = string(raw)
			}
		}
		response.Events = append(response.Events, item)
	}
	return connect.NewResponse(response), nil
}
