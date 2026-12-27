package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"strings"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

// 直连 handler 验证实例管理 OAuth RPC 的消息映射与错误码；会话层由 identity 测试覆盖。
func TestOAuthAdminHandlers(t *testing.T) {
	db := testkit.OpenDatabase(t)
	rootUser := &model.User{Username: "root", PasswordHash: "hash", InstanceAdmin: true}
	regularUser := &model.User{Username: "admin", PasswordHash: "hash"}
	for _, value := range []*model.User{rootUser, regularUser} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	service, err := oauth.NewService(db, access, ids, oauth.Config{PublicBaseURL: "https://yumme.example", HMACSecret: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	h := &OAuthAdminHandler{Service: service, Log: zap.NewNop()}
	root := authorization.Principal{UserID: rootUser.ID, AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)
	resource := "https://yumme.example/api"
	registered, err := h.RegisterOAuthClient(ctx, connect.NewRequest(&platformv1.RegisterOAuthClientRequest{ClientId: "web-app", Name: "Web 应用", RedirectUris: []string{"https://web.example/callback"}, Scopes: []string{"workspace:read", "app:read"}, Resources: []string{resource}}))
	if err != nil {
		t.Fatal(err)
	}
	client := registered.Msg.GetClient()
	if client == nil || client.ClientId != "web-app" || client.Name != "Web 应用" || client.Source != "MANUAL" || !client.Active || client.CreatedAt == "" || len(client.RedirectUris) != 1 || client.RedirectUris[0] != "https://web.example/callback" || len(client.Scopes) != 2 {
		t.Fatalf("登记响应=%#v", client)
	}
	// 重复 client_id：Aborted；回调非法（http 非回环）：InvalidArgument。
	if _, err := h.RegisterOAuthClient(ctx, connect.NewRequest(&platformv1.RegisterOAuthClientRequest{ClientId: "web-app", Name: "Web 应用", RedirectUris: []string{"https://web.example/callback"}, Resources: []string{resource}})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("重复登记=%v", err)
	}
	if _, err := h.RegisterOAuthClient(ctx, connect.NewRequest(&platformv1.RegisterOAuthClientRequest{ClientId: "bad-app", Name: "坏客户端", RedirectUris: []string{"http://web.example/callback"}, Resources: []string{resource}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("非法回调=%v", err)
	}
	// 测试数据自带 yumme-cli，按协议标识排序为 web-app、yumme-cli。
	first, err := h.ListOAuthClients(ctx, connect.NewRequest(&platformv1.ListOAuthClientsRequest{Limit: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Msg.GetClients()) != 1 || first.Msg.GetClients()[0].GetClientId() != "web-app" || first.Msg.GetNextCursor() == "" {
		t.Fatalf("第一页=%#v cursor=%q", first.Msg.GetClients(), first.Msg.GetNextCursor())
	}
	second, err := h.ListOAuthClients(ctx, connect.NewRequest(&platformv1.ListOAuthClientsRequest{Limit: 10, Cursor: first.Msg.GetNextCursor()}))
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Msg.GetClients()) != 1 || second.Msg.GetClients()[0].GetClientId() != "yumme-cli" || second.Msg.GetNextCursor() != "" {
		t.Fatalf("第二页=%#v cursor=%q", second.Msg.GetClients(), second.Msg.GetNextCursor())
	}
	// 停用返回更新后视图；不存在：NotFound。
	deactivated, err := h.SetOAuthClientActive(ctx, connect.NewRequest(&platformv1.SetOAuthClientActiveRequest{ClientId: "web-app"}))
	if err != nil {
		t.Fatal(err)
	}
	if deactivated.Msg.GetClient().GetClientId() != "web-app" || deactivated.Msg.GetClient().GetActive() {
		t.Fatalf("停用响应=%#v", deactivated.Msg.GetClient())
	}
	if _, err := h.SetOAuthClientActive(ctx, connect.NewRequest(&platformv1.SetOAuthClientActiveRequest{ClientId: "ghost", Active: true})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("停用缺失=%v", err)
	}
	// 非全局管理员三入口全拒：PermissionDenied；未认证：Unauthenticated。
	adminCtx := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: regularUser.ID, AuthVersion: 1})
	registerReq := connect.NewRequest(&platformv1.RegisterOAuthClientRequest{ClientId: "probe", Name: "probe", RedirectUris: []string{"https://probe.example/callback"}, Resources: []string{resource}})
	if _, err := h.RegisterOAuthClient(adminCtx, registerReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("普通用户登记=%v", err)
	}
	if _, err := h.ListOAuthClients(adminCtx, connect.NewRequest(&platformv1.ListOAuthClientsRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("普通用户列表=%v", err)
	}
	if _, err := h.SetOAuthClientActive(adminCtx, connect.NewRequest(&platformv1.SetOAuthClientActiveRequest{ClientId: "web-app", Active: true})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("普通用户停用=%v", err)
	}
	if _, err := h.ListOAuthClients(context.Background(), connect.NewRequest(&platformv1.ListOAuthClientsRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("匿名列表=%v", err)
	}
}

// Direct handler checks for the runtime-editable OIDC provider RPCs: admin
// CRUD with write-only client secrets, presence semantics on update (unset
// keeps the stored secret), hot list for admins and the unauthenticated
// login-page projection with display fields only.
func TestOAuthAdminOIDCProviderHandlers(t *testing.T) {
	db := testkit.OpenDatabase(t)
	rootUser := &model.User{Username: "root", PasswordHash: "hash", InstanceAdmin: true}
	regularUser := &model.User{Username: "member", PasswordHash: "hash"}
	for _, value := range []*model.User{rootUser, regularUser} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{23}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := oauth.NewService(db, access, ids, oauth.Config{PublicBaseURL: "https://yumme.example", HMACSecret: bytes.Repeat([]byte{9}, 32), Box: box})
	if err != nil {
		t.Fatal(err)
	}
	h := &OAuthAdminHandler{Service: service, Log: zap.NewNop()}
	root := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: rootUser.ID, AuthVersion: 1})

	created, err := h.CreateOIDCProvider(root, connect.NewRequest(&platformv1.CreateOIDCProviderRequest{Name: "corp", DisplayName: "Corp SSO", Issuer: "https://sso.example", ClientId: "yumme", ClientSecret: "top-secret", Scopes: []string{"openid", "email"}, Enabled: true, AutoProvision: true}))
	if err != nil {
		t.Fatal(err)
	}
	provider := created.Msg.GetProvider()
	if provider == nil || provider.Id == "" || provider.Name != "corp" || provider.DisplayName != "Corp SSO" || provider.Issuer != "https://sso.example" || provider.ClientId != "yumme" || !provider.Enabled || !provider.AutoProvision || len(provider.Scopes) != 2 {
		t.Fatalf("创建响应=%#v", provider)
	}
	// The secret is write-only: it never appears in any view.
	if strings.Contains(created.Msg.String(), "top-secret") {
		t.Fatalf("创建响应泄漏密钥")
	}

	listed, err := h.ListOIDCProviders(root, connect.NewRequest(&platformv1.ListOIDCProvidersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.Msg.GetProviders()) != 1 || listed.Msg.GetProviders()[0].GetName() != "corp" {
		t.Fatalf("列表=%#v", listed.Msg.GetProviders())
	}

	// The public projection needs no session and only carries display fields.
	public, err := h.ListPublicOIDCProviders(context.Background(), connect.NewRequest(&platformv1.ListPublicOIDCProvidersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(public.Msg.GetProviders()) != 1 || public.Msg.GetProviders()[0].GetName() != "corp" || public.Msg.GetProviders()[0].GetDisplayName() != "Corp SSO" {
		t.Fatalf("公开列表=%#v", public.Msg.GetProviders())
	}

	// Presence semantics: keeping client_secret unset preserves the stored
	// secret, while setting any value (including empty) replaces it.
	updated, err := h.UpdateOIDCProvider(root, connect.NewRequest(&platformv1.UpdateOIDCProviderRequest{Id: provider.Id, DisplayName: "Corp SSO v2", Enabled: false}))
	if err != nil {
		t.Fatal(err)
	}
	if updated.Msg.GetProvider().GetDisplayName() != "Corp SSO v2" || updated.Msg.GetProvider().GetEnabled() {
		t.Fatalf("更新响应=%#v", updated.Msg.GetProvider())
	}
	// A disabled provider disappears from the public login-page list.
	publicAfter, err := h.ListPublicOIDCProviders(context.Background(), connect.NewRequest(&platformv1.ListPublicOIDCProvidersRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if len(publicAfter.Msg.GetProviders()) != 0 {
		t.Fatalf("停用后公开列表=%#v", publicAfter.Msg.GetProviders())
	}
	// Non-admin writes are denied; anonymous CRUD is unauthenticated.
	member := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: regularUser.ID, AuthVersion: 1})
	if _, err := h.CreateOIDCProvider(member, connect.NewRequest(&platformv1.CreateOIDCProviderRequest{Name: "x", DisplayName: "x", Issuer: "https://x.example", ClientId: "x", ClientSecret: "x"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("普通用户创建=%v", err)
	}
	if _, err := h.ListOIDCProviders(context.Background(), connect.NewRequest(&platformv1.ListOIDCProvidersRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("匿名列表=%v", err)
	}
	if _, err := h.DeleteOIDCProvider(root, connect.NewRequest(&platformv1.DeleteOIDCProviderRequest{Id: provider.Id})); err != nil {
		t.Fatal(err)
	}
	if _, err := h.DeleteOIDCProvider(root, connect.NewRequest(&platformv1.DeleteOIDCProviderRequest{Id: provider.Id})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("重复删除=%v", err)
	}
	// BindExternalIdentity falls back to the first enabled provider when the
	// request omits provider_name; with none enabled it fails precondition.
	bindReq := connect.NewRequest(&platformv1.BindExternalIdentityRequest{UserId: rootUser.ID, Subject: "subject-a"})
	if _, err := h.BindExternalIdentity(root, bindReq); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("无可用提供方绑定=%v", err)
	}
	// Even while external OAuth/OIDC login is disabled, admins can still bind
	// identities using the omitted-provider fallback.
	if _, err := h.CreateOIDCProvider(root, connect.NewRequest(&platformv1.CreateOIDCProviderRequest{Name: "corp-off", DisplayName: "Corp Off", Issuer: "https://off.example", ClientId: "off-client", ClientSecret: "secret", Enabled: true})); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_enabled','false')`).Error; err != nil {
		t.Fatal(err)
	}
	publicDisabled, err := h.ListPublicOIDCProviders(context.Background(), connect.NewRequest(&platformv1.ListPublicOIDCProvidersRequest{}))
	if err != nil || len(publicDisabled.Msg.GetProviders()) != 0 {
		t.Fatalf("禁用登录时公开列表应为空=%#v,%v", publicDisabled.Msg.GetProviders(), err)
	}
	if _, err := h.BindExternalIdentity(root, bindReq); err != nil {
		t.Fatalf("禁用登录时管理员省略提供方绑定应成功=%v", err)
	}
}
