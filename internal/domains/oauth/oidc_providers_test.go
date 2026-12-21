package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
)

func providerInput(name string) OIDCProviderInput {
	return OIDCProviderInput{Name: name, DisplayName: "团队登录", Issuer: "https://sso.example", ClientID: "oidc-client", ClientSecret: "provider-secret", Enabled: true}
}

// providerAuditCount counts audit facts for one provider object.
func providerAuditCount(t *testing.T, e *environment, action, objectID string) int64 {
	t.Helper()
	var count int64
	if err := e.db.Table("audit_events").Where("action = ? AND object_type = ? AND object_id = ?", action, "oidc_provider", objectID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func TestOIDCProviderCRUDLifecycle(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// 普通成员全流程拒绝；实例级管理仅限全局管理员。
	if _, err := e.service.CreateOIDCProvider(ctx, e.p, providerInput("team")); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("成员创建=%v", err)
	}
	if _, err := e.service.ListOIDCProviders(ctx, e.p); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("成员列表=%v", err)
	}
	if err := e.service.DeleteOIDCProvider(ctx, e.p, "1"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("成员删除=%v", err)
	}

	view, err := e.service.CreateOIDCProvider(ctx, e.root, providerInput("team"))
	if err != nil {
		t.Fatal(err)
	}
	if view.ID < 1 || view.Name != "team" || view.DisplayName != "团队登录" || view.Issuer != "https://sso.example" || view.ClientID != "oidc-client" || !view.Enabled || view.AutoProvision {
		t.Fatalf("创建视图=%+v", view)
	}
	// 缺省 scopes 落默认三件套且包含 openid。
	if len(view.Scopes) != 3 || view.Scopes[0] != "openid" {
		t.Fatalf("默认 scopes=%+v", view.Scopes)
	}

	// 密文落库：ENC(v1.…) 格式、以 provider 名为资源身份可解回原文。
	var row oidcProviderRecord
	if err := e.db.First(&row, "name = ?", "team").Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(row.EncryptedClientSecret, "ENC(v1.") || !strings.HasSuffix(row.EncryptedClientSecret, ")") {
		t.Fatalf("secret 未加密落库: %q", row.EncryptedClientSecret)
	}
	plain, err := e.service.box.DecryptField(row.EncryptedClientSecret, oidcProviderSecretIdentity("team"))
	if err != nil || string(plain) != "provider-secret" {
		t.Fatalf("secret 解密=%q %v", plain, err)
	}
	// 换一个资源身份解密必须失败（密文绑定 provider）。
	if _, err := e.service.box.DecryptField(row.EncryptedClientSecret, oidcProviderSecretIdentity("other")); err == nil {
		t.Fatal("密文未绑定资源身份")
	}

	// 管理员视图绝不包含任何 secret 字段。
	blob, _ := json.Marshal(view)
	if strings.Contains(string(blob), "provider-secret") || strings.Contains(string(blob), "ENC(v1") {
		t.Fatalf("视图泄漏 secret: %s", blob)
	}

	// 重复 name / issuer 冲突可感知。
	if _, err := e.service.CreateOIDCProvider(ctx, e.root, providerInput("team")); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重复 name=%v", err)
	}
	dup := providerInput("mirror")
	dup.Issuer = "https://sso.example"
	if _, err := e.service.CreateOIDCProvider(ctx, e.root, dup); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重复 issuer=%v", err)
	}

	// 输入校验：非法 name、不受信 issuer、缺 openid。
	bad := providerInput("Bad Name")
	if _, err := e.service.CreateOIDCProvider(ctx, e.root, bad); !errors.Is(err, ErrOIDCProvider) {
		t.Fatalf("非法 name=%v", err)
	}
	bad = providerInput("intranet")
	bad.Issuer = "http://10.0.0.1"
	if _, err := e.service.CreateOIDCProvider(ctx, e.root, bad); !errors.Is(err, ErrOIDCProvider) {
		t.Fatalf("内网 issuer=%v", err)
	}
	bad = providerInput("noscope")
	bad.Scopes = []string{"profile"}
	if _, err := e.service.CreateOIDCProvider(ctx, e.root, bad); !errors.Is(err, ErrOIDCProvider) {
		t.Fatalf("缺 openid scope=%v", err)
	}

	// 更新：改显示名与 secret 轮换；新密文可解、旧密文失效。
	newSecret := "rotated-secret"
	updated, err := e.service.UpdateOIDCProvider(ctx, e.root, itoa(view.ID), OIDCProviderUpdateInput{DisplayName: strPtr("统一登录"), ClientSecret: &newSecret, AutoProvision: boolPtr(true)})
	if err != nil || updated.DisplayName != "统一登录" || !updated.AutoProvision {
		t.Fatalf("更新视图=%+v err=%v", updated, err)
	}
	var rotated oidcProviderRecord
	if err := e.db.First(&rotated, "name = ?", "team").Error; err != nil {
		t.Fatal(err)
	}
	if plain, err := e.service.box.DecryptField(rotated.EncryptedClientSecret, oidcProviderSecretIdentity("team")); err != nil || string(plain) != "rotated-secret" {
		t.Fatalf("轮换后解密=%q %v", plain, err)
	}

	// 不存在的 ID：ErrNotFound。
	if _, err := e.service.UpdateOIDCProvider(ctx, e.root, "424242", OIDCProviderUpdateInput{}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("更新缺失=%v", err)
	}

	// 删除后列表为空、重复删除 ErrNotFound、审计齐全。
	if err := e.service.DeleteOIDCProvider(ctx, e.root, itoa(view.ID)); err != nil {
		t.Fatal(err)
	}
	if err := e.service.DeleteOIDCProvider(ctx, e.root, itoa(view.ID)); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("重复删除=%v", err)
	}
	list, err := e.service.ListOIDCProviders(ctx, e.root)
	if err != nil || len(list) != 0 {
		t.Fatalf("删除后列表=%+v %v", list, err)
	}
	for _, action := range []string{"instance.oidc.provider.create", "instance.oidc.provider.update", "instance.oidc.provider.delete"} {
		if got := providerAuditCount(t, e, action, "team"); got != 1 {
			t.Fatalf("%s 审计=%d", action, got)
		}
	}
}

func TestOIDCProviderListViews(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first, err := e.service.CreateOIDCProvider(ctx, e.root, providerInput("alpha"))
	if err != nil {
		t.Fatal(err)
	}
	beta := providerInput("beta")
	beta.Issuer = "https://other-sso.example"
	if _, err := e.service.CreateOIDCProvider(ctx, e.root, beta); err != nil {
		t.Fatal(err)
	} // 公开列表只含 enabled 且只投影 name/displayName。
	publics, err := e.service.ListPublicOIDCProviders(ctx)
	if err != nil || len(publics) != 2 || publics[0].Name != "alpha" || publics[1].Name != "beta" {
		t.Fatalf("公开列表=%+v %v", publics, err)
	}
	blob, _ := json.Marshal(publics)
	if strings.Contains(string(blob), "oidc-client") || strings.Contains(string(blob), "sso.example") {
		t.Fatalf("公开列表泄漏内部字段: %s", blob)
	}
	// 停用后公开列表隐藏，管理员列表仍可见。
	disabled := false
	if _, err := e.service.UpdateOIDCProvider(ctx, e.root, itoa(first.ID), OIDCProviderUpdateInput{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	publics, err = e.service.ListPublicOIDCProviders(ctx)
	if err != nil || len(publics) != 1 || publics[0].Name != "beta" {
		t.Fatalf("停用后公开列表=%+v %v", publics, err)
	}
	list, err := e.service.ListOIDCProviders(ctx, e.root)
	if err != nil || len(list) != 2 {
		t.Fatalf("管理员列表=%+v %v", list, err)
	}
}

func strPtr(value string) *string { return &value }
func boolPtr(value bool) *bool    { return &value }
func itoa(value int64) string     { return strconv.FormatInt(value, 10) }
