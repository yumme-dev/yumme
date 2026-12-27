package inventory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

// claimFixture fixes two occupied application_domain_claims rows, simulating
// the occupation facts written by deployment acceptance.
func claimFixture(t *testing.T, env testEnvironment) {
	t.Helper()
	for _, domain := range []string{"app.example.com", "extra.example.com"} {
		if err := env.db.Exec(`INSERT INTO application_domain_claims (domain, workspace_id, application_id, is_default, environment_id, deployment_id) VALUES (?, '201', '301', FALSE, 10, 1)`, domain).Error; err != nil {
			t.Fatal(err)
		}
	}
}

// Domain certificate binding is instance-level platform management; workspace
// admins, members, and PATs must never replace certificate facts.
func TestDomainTLSSetRequiresInstanceAdmin(t *testing.T) {
	env := setup(t)
	claimFixture(t, env)
	ctx := context.Background()
	if _, err := env.service.SetDomainTLSSecret(ctx, env.admin, "app.example.com", "wildcard-example"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员绑定证书=%v", err)
	}
	if _, err := env.service.SetDomainTLSSecret(ctx, env.viewer, "app.example.com", "wildcard-example"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员绑定证书=%v", err)
	}
	if _, err := env.service.GetDomainTLSSecret(ctx, env.viewer, "app.example.com"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员读取绑定=%v", err)
	}
	token := model.AccessToken{ID: "501", UserID: "101", Name: "管理员凭证", TokenHash: strings.Repeat("ab", 32), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)}
	if err := env.db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	bearer := authorization.Principal{UserID: "101", AuthVersion: 1, TokenID: "501"}
	if _, err := env.service.SetDomainTLSSecret(ctx, bearer, "app.example.com", "pat-secret"); err != nil {
		t.Fatalf("全局管理员 PAT 绑定证书失败=%v", err)
	}
	nonAdminToken := model.AccessToken{ID: "502", UserID: env.admin.UserID, Name: "空间管理员凭证", TokenHash: strings.Repeat("cd", 32), AuthVersion: 1, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, ExpiresAt: time.Now().Add(time.Hour)}
	if err := env.db.Create(&nonAdminToken).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.SetDomainTLSSecret(ctx, authorization.Principal{UserID: env.admin.UserID, AuthVersion: 1, TokenID: "502"}, "app.example.com", ""); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非全局管理员 PAT 越权绑定证书=%v", err)
	}
}

func TestDomainTLSSetValidatesClaimAndSecret(t *testing.T) {
	env := setup(t)
	claimFixture(t, env)
	ctx := context.Background()
	// The domain claim must exist; binding an unoccupied domain fails closed.
	if _, err := env.service.SetDomainTLSSecret(ctx, env.root, "ghost.example.com", "wildcard-example"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未占用域名绑定=%v", err)
	}
	if _, err := env.service.GetDomainTLSSecret(ctx, env.root, "ghost.example.com"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未占用域名查询=%v", err)
	}
	// Secret names follow the same DNS1123 subdomain rule as kube.Runtime
	// Ingress.Spec.TLS assembly.
	for _, bad := range []string{"带 空格", "UPPER-CASE", "secret/name", "secret_name", "-leading", "-"} {
		if _, err := env.service.SetDomainTLSSecret(ctx, env.root, "app.example.com", bad); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("非法Secret名 %q = %v", bad, err)
		}
	}
	// Binding succeeds and lands an audit fact.
	bound, err := env.service.SetDomainTLSSecret(ctx, env.root, "app.example.com", "wildcard-example")
	if err != nil {
		t.Fatal(err)
	}
	if bound.Domain != "app.example.com" || bound.SecretName != "wildcard-example" || bound.WorkspaceID != "201" {
		t.Fatalf("绑定视图=%#v", bound)
	}
	// Spaces are trimmed and repeated settings overwrite the old value.
	updated, err := env.service.SetDomainTLSSecret(ctx, env.root, "  app.example.com  ", " rotated-secret ")
	if err != nil || updated.SecretName != "rotated-secret" {
		t.Fatalf("覆盖绑定=%#v,%v", updated, err)
	}
	// Get returns the current binding read-only.
	got, err := env.service.GetDomainTLSSecret(ctx, env.root, "app.example.com")
	if err != nil || got.SecretName != "rotated-secret" {
		t.Fatalf("读取绑定=%#v,%v", got, err)
	}
	// Unbound domains return an empty secret without error.
	other, err := env.service.GetDomainTLSSecret(ctx, env.root, "extra.example.com")
	if err != nil || other.SecretName != "" {
		t.Fatalf("未绑定读取=%#v,%v", other, err)
	}
	actions := auditActions(env, "app.example.com")
	if !actions["instance.domain.tls.set"] {
		t.Fatalf("缺少绑定审计=%v", actions)
	}
}

// Unbinding is idempotent: repeated empty submissions still succeed with an
// empty view; only the binding column is cleared, claims and secrets stay.
func TestDomainTLSUnbindIsIdempotent(t *testing.T) {
	env := setup(t)
	claimFixture(t, env)
	ctx := context.Background()
	if _, err := env.service.SetDomainTLSSecret(ctx, env.root, "app.example.com", "wildcard-example"); err != nil {
		t.Fatal(err)
	}
	first, err := env.service.SetDomainTLSSecret(ctx, env.root, "app.example.com", "")
	if err != nil || first.SecretName != "" {
		t.Fatalf("解除绑定=%#v,%v", first, err)
	}
	again, err := env.service.SetDomainTLSSecret(ctx, env.root, "app.example.com", "")
	if err != nil || again.SecretName != "" || again.Domain != "app.example.com" {
		t.Fatalf("重复解除不幂等=%#v,%v", again, err)
	}
	var stored domainClaimRecord
	if err := env.db.First(&stored, "domain = ?", "app.example.com").Error; err != nil {
		t.Fatal(err)
	}
	if stored.TLSSecretName != "" || stored.WorkspaceID != "201" || stored.ApplicationID != "301" {
		t.Fatalf("解除后声明被破坏=%#v", stored)
	}
}
