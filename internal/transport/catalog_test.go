package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"go.uber.org/zap"
	sigsyaml "sigs.k8s.io/yaml"
)

// catalogTestEnv serves the CatalogHandler backed by the real DB catalog
// domain over an isolated schema. Only the catalog dependency is wired: the
// admin RPC surface, list/get and deploy-time template resolution never touch
// the workspace/application/runtime/deployment services (full deploy wiring
// runs through the controlplane server fixture instead).
func catalogTestEnv(t *testing.T) (platformv1connect.CatalogServiceClient, platformv1connect.CatalogServiceClient, *catalogdomain.Service) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "member", PasswordHash: "hash"},
	}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service := catalogdomain.NewService(db, access)
	if err := service.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, handler := NewCatalogHandler(CatalogDeps{Catalog: service}, zap.NewNop())
	principal := func(p authorization.Principal) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler.ServeHTTP(w, r.WithContext(authorization.WithPrincipal(r.Context(), p)))
		}))
	}
	adminServer := principal(authorization.Principal{UserID: "101", AuthVersion: 1})
	memberServer := principal(authorization.Principal{UserID: "102", AuthVersion: 1})
	t.Cleanup(func() { adminServer.Close(); memberServer.Close() })
	return platformv1connect.NewCatalogServiceClient(adminServer.Client(), adminServer.URL), platformv1connect.NewCatalogServiceClient(memberServer.Client(), memberServer.URL), service
}

// customSpecText derives a valid custom declarative spec from the redis
// builtin; kind selects JSON (with pretty formatting) or YAML.
func customSpecText(t *testing.T, id, kind string) string {
	t.Helper()
	template, ok := catalog.BuiltinByID("redis")
	if !ok {
		t.Fatal("redis builtin missing")
	}
	template.ID = id
	template.Category = catalog.CategoryApp
	template.Name = "Custom " + id
	data, err := catalog.MarshalSpecJSON(template)
	if err != nil {
		t.Fatal(err)
	}
	if kind == "yaml" {
		out, err := sigsyaml.JSONToYAML(data)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatal(err)
	}
	pretty, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(pretty)
}

func TestCatalogAdminRPCRoundTrip(t *testing.T) {
	admin, member, _ := catalogTestEnv(t)
	ctx := context.Background()
	// List: seeded builtins carry the full row state in the proto message.
	listed, err := admin.ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{IncludeDisabled: true}))
	if err != nil || len(listed.Msg.Templates) != 9 {
		t.Fatalf("管理员列表: %v %d", err, len(listed.Msg.GetTemplates()))
	}
	var redisTemplate *platformv1.CatalogTemplate
	for i, template := range listed.Msg.Templates {
		if template.Source != "BUILTIN" || !template.Enabled || template.Revision != 1 || template.SpecJson == "" || template.UpdatedAt == "" || template.SortOrder != int32((i+1)*10) {
			t.Fatalf("内置行状态不完整: %+v", template)
		}
		if template.Id == "redis" {
			redisTemplate = template
		}
	}
	if redisTemplate == nil || redisTemplate.ImageTemplate != "docker.io/library/redis:{{version}}" || redisTemplate.ConnectionTemplate == "" || redisTemplate.BackupEngine != "REDIS" || len(redisTemplate.Command) == 0 || len(redisTemplate.Args) == 0 || redisTemplate.Probe == nil {
		t.Fatalf("redis 模板 proto 字段不完整: %+v", redisTemplate)
	}
	if _, err = admin.ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{Category: "NOPE"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("未知分类未拒绝: %v", err)
	}
	// Get round-trip.
	got, err := admin.GetTemplate(ctx, connect.NewRequest(&platformv1.GetTemplateRequest{TemplateId: "redis"}))
	if err != nil || got.Msg.Template.Id != "redis" || got.Msg.Template.Source != "BUILTIN" {
		t.Fatalf("读取模板: %v %+v", err, got.Msg.GetTemplate())
	}
	if _, err = admin.GetTemplate(ctx, connect.NewRequest(&platformv1.GetTemplateRequest{TemplateId: "missing"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("未知模板: %v", err)
	}
	// Create from pretty-printed JSON.
	created, err := admin.CreateTemplate(ctx, connect.NewRequest(&platformv1.CreateTemplateRequest{SpecText: customSpecText(t, "team-cache", "json"), Enabled: true}))
	if err != nil || created.Msg.Template.Source != "CUSTOM" || !created.Msg.Template.Enabled || created.Msg.Template.Revision != 1 || created.Msg.Template.SortOrder != 100 || created.Msg.Template.SpecJson == "" {
		t.Fatalf("创建: %v %+v", err, created.Msg.GetTemplate())
	}
	// Create from YAML.
	if _, err = admin.CreateTemplate(ctx, connect.NewRequest(&platformv1.CreateTemplateRequest{SpecText: customSpecText(t, "team-queue", "yaml"), Enabled: false, SortOrder: 5})); err != nil {
		t.Fatalf("YAML 创建: %v", err)
	}
	// Duplicate slug conflicts; non-admin denied.
	if _, err = admin.CreateTemplate(ctx, connect.NewRequest(&platformv1.CreateTemplateRequest{SpecText: customSpecText(t, "team-cache", "json")})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("重复 slug: %v", err)
	}
	if _, err = member.CreateTemplate(ctx, connect.NewRequest(&platformv1.CreateTemplateRequest{SpecText: customSpecText(t, "member-tpl", "json")})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("非管理员创建: %v", err)
	}
	// Update: optimistic conflict, immutable slug, happy path.
	if _, err = admin.UpdateTemplate(ctx, connect.NewRequest(&platformv1.UpdateTemplateRequest{TemplateId: "team-cache", SpecText: customSpecText(t, "team-cache", "json"), SortOrder: 20, ExpectedRevision: 7})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("过期更新: %v", err)
	}
	if _, err = admin.UpdateTemplate(ctx, connect.NewRequest(&platformv1.UpdateTemplateRequest{TemplateId: "team-cache", SpecText: customSpecText(t, "other-id", "json"), ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("修改模板 ID: %v", err)
	}
	updated, err := admin.UpdateTemplate(ctx, connect.NewRequest(&platformv1.UpdateTemplateRequest{TemplateId: "team-cache", SpecText: customSpecText(t, "team-cache", "yaml"), SortOrder: 20, ExpectedRevision: 1}))
	if err != nil || updated.Msg.Template.Revision != 2 || updated.Msg.Template.SortOrder != 20 {
		t.Fatalf("更新: %v %+v", err, updated.Msg.GetTemplate())
	}
	// Disable: members stop seeing it even with include_disabled; deploy refuses for admins too.
	disabled, err := admin.SetTemplateEnabled(ctx, connect.NewRequest(&platformv1.SetTemplateEnabledRequest{TemplateId: "team-cache", Enabled: false, ExpectedRevision: updated.Msg.Template.Revision}))
	if err != nil || disabled.Msg.Template.Enabled || disabled.Msg.Template.Revision != 3 {
		t.Fatalf("停用: %v %+v", err, disabled.Msg.GetTemplate())
	}
	memberList, err := member.ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{IncludeDisabled: true}))
	if err != nil || len(memberList.Msg.Templates) != 9 {
		t.Fatalf("成员列表=%d, %v", len(memberList.Msg.GetTemplates()), err)
	}
	adminList, err := admin.ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{IncludeDisabled: true}))
	if err != nil || len(adminList.Msg.Templates) != 11 {
		t.Fatalf("管理员全量列表=%d, %v", len(adminList.Msg.GetTemplates()), err)
	}
	// Deploy: disabled and unknown templates cannot be newly deployed.
	if _, err = admin.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: "201", Name: "blocked-app", TemplateId: "team-cache", IdempotencyKey: "deploy-blocked"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("停用模板部署应拒绝: %v", err)
	}
	if _, err = admin.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: "201", Name: "blocked-app", TemplateId: "missing-tpl", IdempotencyKey: "deploy-missing"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("未知模板部署应拒绝: %v", err)
	}
	// Delete: builtin rejected, custom removed by exact revision.
	if _, err = admin.DeleteTemplate(ctx, connect.NewRequest(&platformv1.DeleteTemplateRequest{TemplateId: "redis", ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("内置模板删除应拒绝: %v", err)
	}
	if _, err = admin.DeleteTemplate(ctx, connect.NewRequest(&platformv1.DeleteTemplateRequest{TemplateId: "team-cache", ExpectedRevision: 9})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("过期删除: %v", err)
	}
	if _, err = admin.DeleteTemplate(ctx, connect.NewRequest(&platformv1.DeleteTemplateRequest{TemplateId: "team-cache", ExpectedRevision: 3})); err != nil {
		t.Fatalf("自定义删除: %v", err)
	}
	if _, err = admin.GetTemplate(ctx, connect.NewRequest(&platformv1.GetTemplateRequest{TemplateId: "team-cache"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("删除后读取: %v", err)
	}
	// Reset restores the canonical builtin definition and re-enables it.
	if _, err = admin.SetTemplateEnabled(ctx, connect.NewRequest(&platformv1.SetTemplateEnabledRequest{TemplateId: "redis", Enabled: false, ExpectedRevision: 1})); err != nil {
		t.Fatal(err)
	}
	reset, err := admin.ResetBuiltinTemplate(ctx, connect.NewRequest(&platformv1.ResetBuiltinTemplateRequest{TemplateId: "redis"}))
	if err != nil || !reset.Msg.Template.Enabled || reset.Msg.Template.Revision != 3 { // seed 1 → disable 2 → reset 3
		t.Fatalf("重置: %v %+v", err, reset.Msg.GetTemplate())
	}
	builtin, _ := catalog.BuiltinByID("redis")
	builtinJSON, _ := catalog.MarshalSpecJSON(builtin)
	if reset.Msg.Template.SpecJson != string(builtinJSON) {
		t.Fatal("重置未恢复规范 spec JSON")
	}
}

// Without the DB-backed catalog wired (isolated handler tests), list/get fall
// back to the builtin registry and admin mutations are unavailable.
func TestCatalogFallbackWithoutCatalogService(t *testing.T) {
	_, handler := NewCatalogHandler(CatalogDeps{}, zap.NewNop())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.WithContext(authorization.WithPrincipal(r.Context(), authorization.Principal{UserID: "101", AuthVersion: 1})))
	}))
	defer server.Close()
	client := platformv1connect.NewCatalogServiceClient(server.Client(), server.URL)
	ctx := context.Background()
	listed, err := client.ListTemplates(ctx, connect.NewRequest(&platformv1.ListTemplatesRequest{}))
	if err != nil || len(listed.Msg.Templates) != 9 {
		t.Fatalf("回退列表: %v %d", err, len(listed.Msg.GetTemplates()))
	}
	got, err := client.GetTemplate(ctx, connect.NewRequest(&platformv1.GetTemplateRequest{TemplateId: "postgres"}))
	if err != nil || got.Msg.Template.Id != "postgres" || got.Msg.Template.Source != "BUILTIN" || got.Msg.Template.SpecJson == "" {
		t.Fatalf("回退读取: %v %+v", err, got.Msg.GetTemplate())
	}
	if _, err = client.CreateTemplate(ctx, connect.NewRequest(&platformv1.CreateTemplateRequest{SpecText: "{}"})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("未装配目录服务应不可用: %v", err)
	}
}
