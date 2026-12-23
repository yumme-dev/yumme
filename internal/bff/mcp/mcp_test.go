package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	sigsyaml "sigs.k8s.io/yaml"
)

// 并发主体严格隔离：三个不同主体（管理员 PAT、普通成员 PAT、OAuth 管理员）
// 在同一个共享单例 handler 上交错调用，管理员可用的工具对成员必须始终
// PERMISSION_DENIED；任何一次串号（成员拿到管理员结果或反之）都判定失败。
func TestConcurrentRequestsWithDifferentPrincipalsAreIsolated(t *testing.T) {
	ts, _, _, _ := fixture(t, true)
	defer ts.Close()
	admin := connectClient(t, ts.URL+ResourcePath, "ym_pat_admin")
	member := connectClient(t, ts.URL+ResourcePath, "ym_pat_member")
	oauth := connectClient(t, ts.URL+ResourcePath, "oauth_good")

	const rounds = 40
	var wg sync.WaitGroup
	problems := make(chan string, 8*rounds)

	// callSafe 在非测试 goroutine 中调用工具并回传结果（call/contentJSON 的
	// t.Fatalf 只能在测试 goroutine 使用）。
	callSafe := func(session *sdk.ClientSession, name string, args map[string]any) (bool, string, error) {
		result, callErr := session.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
		if callErr != nil {
			return false, "", callErr
		}
		body, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			return false, "", marshalErr
		}
		return result.IsError, string(body), nil
	}

	expectAllowed := func(session *sdk.ClientSession, label, name string, args map[string]any) {
		defer wg.Done()
		isError, body, callErr := callSafe(session, name, args)
		if callErr != nil {
			problems <- fmt.Sprintf("%s %s transport error: %v", label, name, callErr)
			return
		}
		if isError {
			problems <- fmt.Sprintf("%s %s unexpectedly failed: %s", label, name, body)
		}
	}
	expectDenied := func(session *sdk.ClientSession, label, name string, args map[string]any) {
		defer wg.Done()
		isError, body, callErr := callSafe(session, name, args)
		if callErr != nil {
			problems <- fmt.Sprintf("%s %s transport error: %v", label, name, callErr)
			return
		}
		if !isError || !strings.Contains(body, "PERMISSION_DENIED") {
			problems <- fmt.Sprintf("%s %s must be PERMISSION_DENIED, got isError=%v %s", label, name, isError, body)
		}
	}

	for i := 0; i < rounds; i++ {
		wg.Add(6)
		go expectAllowed(admin, "admin", "platform_node_list", map[string]any{})
		go expectDenied(member, "member", "platform_node_list", map[string]any{})
		go expectAllowed(oauth, "oauth", "platform_node_list", map[string]any{})
		memberArgs := map[string]any{"workspaceId": "ws_a", "username": "alice", "role": "member"}
		go expectAllowed(admin, "admin", "workspace_member_add", memberArgs)
		go expectDenied(member, "member", "workspace_member_add", memberArgs)
		go expectAllowed(oauth, "oauth", "workspace_member_add", memberArgs)
	}
	wg.Wait()
	close(problems)
	for problem := range problems {
		t.Error(problem)
	}
}

// catalogFixture 把数据库模板目录域接入共享 MCP 服务器：目录工具经由
// catalogdomain 服务读写真实 PG schema，管理员工具要求实例管理员主体。
type catalogFixture struct {
	server  *httptest.Server
	service *catalogdomain.Service
}

func openCatalogFixture(t *testing.T) catalogFixture {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "member", PasswordHash: "hash"},
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	// 真实目录域会在事务内复核主体与 Bearer 令牌，测试用数字主键令牌行。
	tokens := []any{
		&model.AccessToken{ID: "9001", UserID: "101", Name: "管理员凭证", TokenHash: strings.Repeat("a", 64), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)},
		&model.AccessToken{ID: "9002", UserID: "102", Name: "成员凭证", TokenHash: strings.Repeat("b", 64), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)},
	}
	for _, value := range append(values, tokens...) {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	service := catalogdomain.NewService(db, access)
	if err := service.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}
	principal := func(userID string, admin bool, tokenID string) authorization.Principal {
		return authorization.Principal{UserID: userID, AuthVersion: 1, InstanceAdmin: admin, TokenID: tokenID, Audience: "https://public.example/mcp"}
	}
	patAuth := func(_ context.Context, token, resource string) (authorization.Principal, error) {
		if resource != "https://public.example/mcp" {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		switch token {
		case "ym_pat_admin":
			return principal("101", true, "9001"), nil
		case "ym_pat_member":
			return principal("102", false, "9002"), nil
		default:
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
	}
	h, err := NewHTTPHandler(Config{PublicBaseURL: "https://public.example", AuthenticatePAT: patAuth}, Services{
		Identity:       &fakeIdentity{},
		Workspaces:     &fakeWorkspaces{},
		Applications:   &fakeApplications{},
		RuntimeConfigs: &fakeConfig{},
		Inventory:      &fakeInventory{},
		Audit:          &fakeAudit{},
		Catalog:        service,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return catalogFixture{server: ts, service: service}
}

// 目录工具读取数据库目录：管理员经 catalog_template_create 写入的自定义
// 模板立即出现在 catalog_list_templates；停用后对所有人隐藏，且无法再被
// catalog_deploy_template 部署；管理员工具对成员按 PERMISSION_DENIED 拒绝。
func TestMCPCatalogToolsRoundTripThroughDatabaseCatalog(t *testing.T) {
	f := openCatalogFixture(t)
	admin := connectClient(t, f.server.URL+ResourcePath, "ym_pat_admin")
	member := connectClient(t, f.server.URL+ResourcePath, "ym_pat_member")

	// 成员创建被 PERMISSION_DENIED；管理员从 YAML 创建自定义模板成功。
	denied := call(t, member, "catalog_template_create", map[string]any{"specText": builtinYAMLSpec(t, "member-tpl"), "enabled": true})
	if body := contentJSON(t, denied); !strings.Contains(body, "PERMISSION_DENIED") {
		t.Fatalf("成员创建工具未拒绝: %s", body)
	}
	created := call(t, admin, "catalog_template_create", map[string]any{"specText": builtinYAMLSpec(t, "team-cache"), "enabled": true, "sortOrder": 42})
	if body := contentJSON(t, created); strings.Contains(body, "INVALID") || strings.Contains(body, "PERMISSION_DENIED") {
		t.Fatalf("管理员创建失败: %s", body)
	}

	// 列表：管理员与成员都能看到启用的自定义模板。
	for _, session := range []*sdk.ClientSession{admin, member} {
		listing := call(t, session, "catalog_list_templates", map[string]any{})
		body := contentJSON(t, listing)
		if !strings.Contains(body, "team-cache") || strings.Contains(body, "PERMISSION_DENIED") {
			t.Fatalf("列表缺少数据库自定义模板: %s", body)
		}
		if !strings.Contains(body, `"sortOrder":42`) && !strings.Contains(body, `"revision":1`) {
			t.Fatalf("列表缺少行状态字段: %s", body)
		}
	}

	// 停用后所有人不可见，部署被拒绝。
	listing := call(t, admin, "catalog_template_set_enabled", map[string]any{"templateId": "team-cache", "enabled": false, "expectedRevision": 1})
	if body := contentJSON(t, listing); strings.Contains(body, "INVALID") {
		t.Fatalf("停用失败: %s", body)
	}
	for _, session := range []*sdk.ClientSession{admin, member} {
		body := contentJSON(t, call(t, session, "catalog_list_templates", map[string]any{}))
		if strings.Contains(body, "team-cache") {
			t.Fatalf("停用模板仍在列表: %s", body)
		}
	}
	deploy := call(t, admin, "catalog_deploy_template", map[string]any{"workspaceId": "ws_a", "name": "blocked-app", "templateId": "team-cache", "idempotencyKey": "deploy-blocked"})
	if body := contentJSON(t, deploy); !strings.Contains(body, "INVALID_ARGUMENT") {
		t.Fatalf("停用模板部署未拒绝: %s", body)
	}

	// 乐观锁冲突与内置模板删除拒绝。
	conflict := call(t, admin, "catalog_template_set_enabled", map[string]any{"templateId": "team-cache", "enabled": true, "expectedRevision": 99})
	if body := contentJSON(t, conflict); !strings.Contains(body, "CONFLICT") {
		t.Fatalf("过期 revision 未冲突: %s", body)
	}
	builtinDelete := call(t, admin, "catalog_template_delete", map[string]any{"templateId": "redis", "expectedRevision": 1})
	if body := contentJSON(t, builtinDelete); !strings.Contains(body, "INVALID_ARGUMENT") {
		t.Fatalf("内置模板删除未拒绝: %s", body)
	}

	// 重新启用后列表恢复可见。
	if body := contentJSON(t, call(t, admin, "catalog_template_set_enabled", map[string]any{"templateId": "team-cache", "enabled": true, "expectedRevision": 2})); strings.Contains(body, "INVALID") || strings.Contains(body, "CONFLICT") {
		t.Fatalf("重新启用失败: %s", body)
	}
	body := contentJSON(t, call(t, member, "catalog_list_templates", map[string]any{}))
	if !strings.Contains(body, "team-cache") {
		t.Fatalf("重新启用后列表缺失: %s", body)
	}
}

// builtinYAMLSpec 由内置模板生成合法的 YAML 声明式 spec，避免在 MCP 测试里
// 手写冗长模板。
func builtinYAMLSpec(t *testing.T, id string) string {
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
	out, err := sigsyaml.JSONToYAML(data)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
