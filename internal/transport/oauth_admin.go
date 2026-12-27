package transport

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"go.uber.org/zap"
)

// OAuthAdminHandler 暴露实例级 OAuth 客户端管理 RPC；server.go 负责路由接线。
type OAuthAdminHandler struct {
	Service *oauth.Service
	Log     *zap.Logger
}

func NewOAuthAdminHandler(service *oauth.Service, log *zap.Logger, opts ...connect.HandlerOption) (string, http.Handler) {
	return platformv1connect.NewOAuthAdminServiceHandler(&OAuthAdminHandler{service, log}, append(opts, connect.WithCodec(StrictJSONCodec{}), connect.WithReadMaxBytes(256<<10), connect.WithInterceptors(ValidationInterceptor()))...)
}

// oauthAdminError 在通用映射之上补充 oauth.ErrClient 语义：管理入口中该错误
// 只表示提交的客户端元数据校验失败（回调地址、范围、资源或字段超限），归 InvalidArgument。
func oauthAdminError(log *zap.Logger, err error) error {
	if errors.Is(err, oauth.ErrClient) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	return RPCError(log, err)
}

func oauthClientMessage(v oauth.ClientView) *platformv1.OAuthClient {
	return &platformv1.OAuthClient{ClientId: v.ID, Name: v.Name, Source: v.Source, RedirectUris: v.RedirectURIs, Scopes: v.Scopes, Resources: v.Resources, Active: v.Active, CreatedAt: timestamp(v.CreatedAt)}
}

func (h *OAuthAdminHandler) RegisterOAuthClient(ctx context.Context, r *connect.Request[platformv1.RegisterOAuthClientRequest]) (*connect.Response[platformv1.RegisterOAuthClientResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, oauthAdminError(h.Log, e)
	}
	v, e := h.Service.RegisterClientView(ctx, p, oauth.ClientInput{ID: r.Msg.ClientId, Name: r.Msg.Name, RedirectURIs: r.Msg.RedirectUris, Scopes: r.Msg.Scopes, Resources: r.Msg.Resources})
	if e != nil {
		return nil, oauthAdminError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.RegisterOAuthClientResponse{Client: oauthClientMessage(v)}), nil
}

func (h *OAuthAdminHandler) ListOAuthClients(ctx context.Context, r *connect.Request[platformv1.ListOAuthClientsRequest]) (*connect.Response[platformv1.ListOAuthClientsResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, oauthAdminError(h.Log, e)
	}
	v, e := h.Service.ListClients(ctx, p, int(r.Msg.Limit), r.Msg.Cursor)
	if e != nil {
		return nil, oauthAdminError(h.Log, e)
	}
	o := &platformv1.ListOAuthClientsResponse{NextCursor: v.NextCursor}
	for _, x := range v.Items {
		o.Clients = append(o.Clients, oauthClientMessage(x))
	}
	return connect.NewResponse(o), nil
}

func (h *OAuthAdminHandler) SetOAuthClientActive(ctx context.Context, r *connect.Request[platformv1.SetOAuthClientActiveRequest]) (*connect.Response[platformv1.SetOAuthClientActiveResponse], error) {
	p, e := authorization.FromContext(ctx)
	if e != nil {
		return nil, oauthAdminError(h.Log, e)
	}
	v, e := h.Service.SetClientActiveView(ctx, p, r.Msg.ClientId, r.Msg.Active)
	if e != nil {
		return nil, oauthAdminError(h.Log, e)
	}
	return connect.NewResponse(&platformv1.SetOAuthClientActiveResponse{Client: oauthClientMessage(v)}), nil
}

func (h *OAuthAdminHandler) BindExternalIdentity(ctx context.Context, r *connect.Request[platformv1.BindExternalIdentityRequest]) (*connect.Response[platformv1.BindExternalIdentityResponse], error) {
	principal, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	providerName := r.Msg.GetProviderName()
	// Convenience fallback: an omitted provider name resolves to the first
	// enabled provider independently of the public OAuth/OIDC login switch so
	// administrators can pre-bind identities while external login is disabled.
	if providerName == "" {
		providers, err := h.Service.ListOIDCProviders(ctx, principal)
		if err != nil {
			return nil, oauthAdminError(h.Log, err)
		}
		for _, provider := range providers {
			if provider.Enabled {
				providerName = provider.Name
				break
			}
		}
		if providerName == "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, oauth.ErrOIDC)
		}
	}
	if err := h.Service.BindExternalIdentity(ctx, principal, providerName, r.Msg.GetSubject(), r.Msg.GetUserId()); err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.BindExternalIdentityResponse{}), nil
}

func oidcProviderMessage(v oauth.OIDCProviderView) *platformv1.OIDCProvider {
	return &platformv1.OIDCProvider{Id: strconv.FormatInt(v.ID, 10), Name: v.Name, DisplayName: v.DisplayName, Issuer: v.Issuer, ClientId: v.ClientID, SecretConfigured: v.SecretConfigured, Scopes: v.Scopes, Enabled: v.Enabled, AutoProvision: v.AutoProvision, CreatedAt: timestamp(v.CreatedAt), UpdatedAt: timestamp(v.UpdatedAt)}
}

func (h *OAuthAdminHandler) ListOIDCProviders(ctx context.Context, _ *connect.Request[platformv1.ListOIDCProvidersRequest]) (*connect.Response[platformv1.ListOIDCProvidersResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	values, err := h.Service.ListOIDCProviders(ctx, p)
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	response := &platformv1.ListOIDCProvidersResponse{Providers: make([]*platformv1.OIDCProvider, 0, len(values))}
	for _, value := range values {
		response.Providers = append(response.Providers, oidcProviderMessage(value))
	}
	return connect.NewResponse(response), nil
}

// ListPublicOIDCProviders is intentionally unauthenticated: the login page
// renders enabled providers before any session exists.
func (h *OAuthAdminHandler) ListPublicOIDCProviders(ctx context.Context, _ *connect.Request[platformv1.ListPublicOIDCProvidersRequest]) (*connect.Response[platformv1.ListPublicOIDCProvidersResponse], error) {
	values, err := h.Service.ListPublicOIDCProviders(ctx)
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	response := &platformv1.ListPublicOIDCProvidersResponse{Providers: make([]*platformv1.PublicOIDCProvider, 0, len(values))}
	for _, value := range values {
		response.Providers = append(response.Providers, &platformv1.PublicOIDCProvider{Name: value.Name, DisplayName: value.DisplayName})
	}
	return connect.NewResponse(response), nil
}

func (h *OAuthAdminHandler) CreateOIDCProvider(ctx context.Context, r *connect.Request[platformv1.CreateOIDCProviderRequest]) (*connect.Response[platformv1.CreateOIDCProviderResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	v, err := h.Service.CreateOIDCProvider(ctx, p, oauth.OIDCProviderInput{Name: r.Msg.Name, DisplayName: r.Msg.DisplayName, Issuer: r.Msg.Issuer, ClientID: r.Msg.ClientId, ClientSecret: r.Msg.ClientSecret, Scopes: r.Msg.Scopes, Enabled: r.Msg.Enabled, AutoProvision: r.Msg.AutoProvision})
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.CreateOIDCProviderResponse{Provider: oidcProviderMessage(v)}), nil
}

func (h *OAuthAdminHandler) UpdateOIDCProvider(ctx context.Context, r *connect.Request[platformv1.UpdateOIDCProviderRequest]) (*connect.Response[platformv1.UpdateOIDCProviderResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	input := oauth.OIDCProviderUpdateInput{}
	// Empty plain strings keep the stored value so consoles can update one
	// field without resending the whole provider (issuer/client_id can never
	// legitimately be empty); only client_secret uses proto presence
	// semantics: nil keeps the stored secret, any set value replaces it.
	if r.Msg.DisplayName != "" {
		input.DisplayName = &r.Msg.DisplayName
	}
	if r.Msg.Issuer != "" {
		input.Issuer = &r.Msg.Issuer
	}
	if r.Msg.ClientId != "" {
		input.ClientID = &r.Msg.ClientId
	}
	input.ClientSecret = r.Msg.ClientSecret
	input.Scopes = r.Msg.Scopes
	input.Enabled = &r.Msg.Enabled
	input.AutoProvision = &r.Msg.AutoProvision
	v, err := h.Service.UpdateOIDCProvider(ctx, p, r.Msg.Id, input)
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.UpdateOIDCProviderResponse{Provider: oidcProviderMessage(v)}), nil
}

func (h *OAuthAdminHandler) DeleteOIDCProvider(ctx context.Context, r *connect.Request[platformv1.DeleteOIDCProviderRequest]) (*connect.Response[platformv1.DeleteOIDCProviderResponse], error) {
	p, err := authorization.FromContext(ctx)
	if err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	if err := h.Service.DeleteOIDCProvider(ctx, p, r.Msg.Id); err != nil {
		return nil, oauthAdminError(h.Log, err)
	}
	return connect.NewResponse(&platformv1.DeleteOIDCProviderResponse{}), nil
}
