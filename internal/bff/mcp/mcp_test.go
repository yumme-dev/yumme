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
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	sigsyaml "sigs.k8s.io/yaml"
)

// 并发主体严格隔离：三个不同主体（管理员 PAT、普通成员 PAT、OAuth 管理员）
// 在同一个共享单例 handler 上交错调用，管理员可用的工具对成员必须始终
// PERMISSION_DENIED；任何一次串号（成员拿到管理员结果或反之）都判定失败。
func TestConcurrentRequestsWithDifferentPrincipalsAreIsolated(t *testing.T) {
	ts, _, _, _, _ := fixture(t, true)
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
		go expectAllowed(admin, "admin", "platform_cluster_list", map[string]any{})
		go expectDenied(member, "member", "platform_cluster_list", map[string]any{})
		go expectAllowed(oauth, "oauth", "platform_cluster_list", map[string]any{})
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
// A new template deployment has no saved revision before its first call.
type newTemplateConfig struct{ fakeConfig }

func (*newTemplateConfig) Get(context.Context, authorization.Principal, string, string) (runtimeconfig.View, error) {
	return runtimeconfig.View{}, nil
}

type catalogFixture struct {
	configs *newTemplateConfig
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
		&model.AccessToken{ID: "9001", UserID: "101", Name: "管理员凭证", TokenHash: strings.Repeat("a", 64), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)},
		&model.AccessToken{ID: "9002", UserID: "102", Name: "成员凭证", TokenHash: strings.Repeat("b", 64), AuthVersion: 1, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, ExpiresAt: time.Now().Add(time.Hour)},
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
		scopes := []string{"workspace", "app"}
		if admin {
			scopes = append(scopes, "platform")
		}
		return authorization.Principal{UserID: userID, AuthVersion: 1, InstanceAdmin: admin, TokenID: tokenID, Scopes: scopes, Audience: "https://public.example/mcp"}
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
	configs := &newTemplateConfig{}
	h, err := NewHTTPHandler(Config{PublicBaseURL: "https://public.example", AuthenticatePAT: patAuth}, Services{
		Identity:       &fakeIdentity{},
		Workspaces:     &fakeWorkspaces{},
		Applications:   &fakeApplications{},
		RuntimeConfigs: configs,
		Deployments:    &fakeDeployments{},
		Inventory:      &fakeInventory{},
		Audit:          &fakeAudit{},
		Catalog:        service,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return catalogFixture{server: ts, service: service, configs: configs}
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

	// Both resource overrides must reach the same staging request as Connect.
	deployed := call(t, admin, "catalog_deploy_template", map[string]any{"workspaceId": "ws_a", "name": "new-cache", "templateId": "team-cache", "idempotencyKey": "deploy-cache", "cpuLimitMilli": 500, "memoryLimitMib": 512})
	if deployed.IsError || !strings.Contains(contentJSON(t, deployed), "QUEUED") {
		t.Fatalf("template deployment failed: %s", contentJSON(t, deployed))
	}
	f.configs.mu.Lock()
	limits := f.configs.saved["env_prod::deploy-cache:cfg"].Resources
	f.configs.mu.Unlock()
	if limits.CPULimitMilli != 500 || limits.MemoryLimitMiB != 512 {
		t.Fatalf("template limits: %+v", limits)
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

// TestMCPMultiEnvironmentToolsAndIsolation verifies the 4 new multi-environment
// MCP tools, env-scoped queries/mutations, and strict per-request principal
// isolation across concurrent callers on the shared singleton server.
func TestMCPMultiEnvironmentToolsAndIsolation(t *testing.T) {
	ts, _, configs, _, _ := fixture(t, true)
	defer ts.Close()

	admin := connectClient(t, ts.URL+ResourcePath, "ym_pat_admin")
	member := connectClient(t, ts.URL+ResourcePath, "ym_pat_member")

	// 1. environment_list is read-only and accessible to any authenticated caller.
	for _, session := range []*sdk.ClientSession{admin, member} {
		res := call(t, session, "environment_list", map[string]any{})
		body := contentJSON(t, res)
		if res.IsError || !strings.Contains(body, `"slug":"prod"`) || !strings.Contains(body, `"slug":"staging"`) {
			t.Fatalf("environment_list failed: %s", body)
		}
	}

	// 2. app_environments_list and app_environment_enable.
	before := call(t, admin, "app_environments_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
	if before.IsError || !strings.Contains(contentJSON(t, before), `"environmentSlug":"prod"`) {
		t.Fatalf("app_environments_list failed: %s", contentJSON(t, before))
	}
	deniedEnable := call(t, member, "app_environment_enable", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"})
	if !deniedEnable.IsError || !strings.Contains(contentJSON(t, deniedEnable), "PERMISSION_DENIED") {
		t.Fatalf("member app_environment_enable must be denied: %s", contentJSON(t, deniedEnable))
	}
	enabled := call(t, admin, "app_environment_enable", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"})
	if enabled.IsError || !strings.Contains(contentJSON(t, enabled), `"environmentSlug":"staging"`) {
		t.Fatalf("app_environment_enable failed: %s", contentJSON(t, enabled))
	}
	after := call(t, admin, "app_environments_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
	if after.IsError || !strings.Contains(contentJSON(t, after), `"environmentSlug":"staging"`) {
		t.Fatalf("app_environments_list missing enabled env: %s", contentJSON(t, after))
	}

	// 3. deployment_promote wires all promote fields and rejects same-env / unauthorized calls.
	promoted := call(t, admin, "deployment_promote", map[string]any{
		"workspaceId":            "ws_a",
		"applicationId":          "app_a",
		"sourceEnvironmentId":    "staging",
		"targetEnvironmentId":    "prod",
		"sourceReleaseId":        "rel_staging",
		"runtimeConfigRevision":  3,
		"expectedPolicyRevision": 5,
		"idempotencyKey":         "promote-key-1",
	})
	promotedJSON := contentJSON(t, promoted)
	if promoted.IsError || !strings.Contains(promotedJSON, `"id":"rel_promoted"`) || !strings.Contains(promotedJSON, `"source":"PROMOTE"`) || !strings.Contains(promotedJSON, `"environmentSlug":"prod"`) {
		t.Fatalf("deployment_promote failed: %s", promotedJSON)
	}
	sameEnv := call(t, admin, "deployment_promote", map[string]any{
		"workspaceId":         "ws_a",
		"applicationId":       "app_a",
		"sourceEnvironmentId": "prod",
		"targetEnvironmentId": "prod",
		"idempotencyKey":      "promote-same-env",
	})
	if !sameEnv.IsError || !strings.Contains(contentJSON(t, sameEnv), "INVALID_ARGUMENT") {
		t.Fatalf("same-env promote must fail: %s", contentJSON(t, sameEnv))
	}

	// 4. Env-scoped queries across runtime_config, deployment, logs, metrics, and execution_resolve.
	cfgStaging := call(t, admin, "runtime_config_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"})
	cfgBody := contentJSON(t, cfgStaging)
	if cfgStaging.IsError || !strings.Contains(cfgBody, `"revision":7`) || !strings.Contains(cfgBody, `"environmentId":"staging"`) || strings.Contains(cfgBody, "do-not-return") {
		t.Fatalf("runtime_config_get with environmentId failed: %s", cfgBody)
	}
	configs.mu.Lock()
	lastCfgEnv := configs.lastEnv
	configs.mu.Unlock()
	if lastCfgEnv != "staging" {
		t.Fatalf("expected runtime_config env staging, got %q", lastCfgEnv)
	}
	statusRes := call(t, admin, "runtime_status", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"})
	if statusRes.IsError || !strings.Contains(contentJSON(t, statusRes), `"environmentSlug":"staging"`) {
		t.Fatalf("runtime_status with environmentId failed: %s", contentJSON(t, statusRes))
	}
	logsRes := call(t, admin, "runtime_logs", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"})
	if logsRes.IsError || !strings.Contains(contentJSON(t, logsRes), "yumme-ws_a-staging") {
		t.Fatalf("runtime_logs with environmentId failed: %s", contentJSON(t, logsRes))
	}
	metricsRes := call(t, admin, "runtime_metrics", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"})
	if metricsRes.IsError || !strings.Contains(contentJSON(t, metricsRes), "env_staging") {
		t.Fatalf("runtime_metrics with environmentId failed: %s", contentJSON(t, metricsRes))
	}
	listRes := call(t, admin, "deployment_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"})
	if listRes.IsError || !strings.Contains(contentJSON(t, listRes), `"id":"rel_staging"`) {
		t.Fatalf("deployment_list with environmentId failed: %s", contentJSON(t, listRes))
	}
	resolveRes := call(t, admin, "execution_resolve", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging", "runtime": true})
	if resolveRes.IsError || !strings.Contains(contentJSON(t, resolveRes), `"environmentSlug":"staging"`) {
		t.Fatalf("execution_resolve with environmentId failed: %s", contentJSON(t, resolveRes))
	}

	// 5. Concurrent principal isolation for deployment_promote and app_environment_enable.
	const rounds = 20
	var wg sync.WaitGroup
	problems := make(chan string, 4*rounds)
	for i := 0; i < rounds; i++ {
		i := i
		wg.Add(4)
		promoteArgs := map[string]any{
			"workspaceId":         "ws_a",
			"applicationId":       "app_a",
			"sourceEnvironmentId": "staging",
			"targetEnvironmentId": "prod",
			"idempotencyKey":      fmt.Sprintf("promote-conc-%d", i),
		}
		enableArgs := map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"}
		go func() {
			defer wg.Done()
			r, err := admin.CallTool(context.Background(), &sdk.CallToolParams{Name: "deployment_promote", Arguments: promoteArgs})
			if err != nil || r.IsError {
				problems <- fmt.Sprintf("admin promote failed: err=%v isError=%v", err, r != nil && r.IsError)
			}
		}()
		go func() {
			defer wg.Done()
			r, err := member.CallTool(context.Background(), &sdk.CallToolParams{Name: "deployment_promote", Arguments: promoteArgs})
			b, _ := json.Marshal(r)
			if err != nil || !r.IsError || !strings.Contains(string(b), "PERMISSION_DENIED") {
				problems <- fmt.Sprintf("member promote must be denied: err=%v body=%s", err, string(b))
			}
		}()
		go func() {
			defer wg.Done()
			r, err := admin.CallTool(context.Background(), &sdk.CallToolParams{Name: "app_environment_enable", Arguments: enableArgs})
			if err != nil || r.IsError {
				problems <- fmt.Sprintf("admin enable failed: err=%v isError=%v", err, r != nil && r.IsError)
			}
		}()
		go func() {
			defer wg.Done()
			r, err := member.CallTool(context.Background(), &sdk.CallToolParams{Name: "app_environment_enable", Arguments: enableArgs})
			b, _ := json.Marshal(r)
			if err != nil || !r.IsError || !strings.Contains(string(b), "PERMISSION_DENIED") {
				problems <- fmt.Sprintf("member enable must be denied: err=%v body=%s", err, string(b))
			}
		}()
	}
	wg.Wait()
	close(problems)
	for problem := range problems {
		t.Error(problem)
	}
}

// TestMCPDeploymentSlotToolsAndForwarding verifies the 4 new application
// deployment-slot management tools (including the delete confirmation gate)
// and that the optional deploymentName / sourceDeploymentName /
// targetDeploymentName arguments reach the slot-scoped domain methods.
func TestMCPDeploymentSlotToolsAndForwarding(t *testing.T) {
	ts, apps, configs, _, deploys := fixture(t, true)
	defer ts.Close()

	admin := connectClient(t, ts.URL+ResourcePath, "ym_pat_admin")
	member := connectClient(t, ts.URL+ResourcePath, "ym_pat_member")

	// 1. app_deployments_list lists both slots and forwards the optional environment.
	listed := call(t, admin, "app_deployments_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
	body := contentJSON(t, listed)
	if listed.IsError || !strings.Contains(body, `"slug":"default"`) || !strings.Contains(body, `"slug":"worker"`) || !strings.Contains(body, `"clusterName":"worker-pool"`) {
		t.Fatalf("app_deployments_list failed: %s", body)
	}
	if apps.lastDeploymentsEnv != "" {
		t.Fatalf("expected blank env forwarded, got %q", apps.lastDeploymentsEnv)
	}
	listedStaging := call(t, admin, "app_deployments_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging"})
	if listedStaging.IsError || apps.lastDeploymentsEnv != "staging" {
		t.Fatalf("app_deployments_list env forwarding failed: %q %s", apps.lastDeploymentsEnv, contentJSON(t, listedStaging))
	}
	// 2. app_deployment_create forwards all inputs; self-clone is rejected below.
	created := call(t, admin, "app_deployment_create", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging",
		"clusterId": "cluster_9", "slug": "canary", "name": "Canary", "description": "金丝雀", "cloneFromDeployment": "worker",
	})
	createdJSON := contentJSON(t, created)
	if created.IsError || !strings.Contains(createdJSON, `"slug":"canary"`) || !strings.Contains(createdJSON, `"name":"Canary"`) {
		t.Fatalf("app_deployment_create failed: %s", createdJSON)
	}
	apps.mu.Lock()
	capturedCreate := apps.lastCreateDeployment
	apps.mu.Unlock()
	if capturedCreate.Slug != "canary" || capturedCreate.Name != "Canary" || capturedCreate.Description != "金丝雀" || capturedCreate.ClusterID != "cluster_9" || capturedCreate.CloneFromDeployment != "worker" || capturedCreate.EnvironmentID != "staging" {
		t.Fatalf("create inputs not forwarded: %+v", capturedCreate)
	}
	deniedCreate := call(t, member, "app_deployment_create", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "slug": "x", "name": "x"})
	if !deniedCreate.IsError || !strings.Contains(contentJSON(t, deniedCreate), "PERMISSION_DENIED") {
		t.Fatalf("member app_deployment_create must be denied: %s", contentJSON(t, deniedCreate))
	}
	selfClone := call(t, admin, "app_deployment_create", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "slug": "same", "name": "Same", "cloneFromDeployment": "same"})
	if !selfClone.IsError || !strings.Contains(contentJSON(t, selfClone), "INVALID_ARGUMENT") {
		t.Fatalf("self clone must be rejected: %s", contentJSON(t, selfClone))
	}

	// 3. app_deployment_update forwards name/description/expectedRevision.
	updated := call(t, admin, "app_deployment_update", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging",
		"deploymentName": "canary", "name": "Canary v2", "description": "更新说明", "expectedRevision": 3,
	})
	updatedJSON := contentJSON(t, updated)
	if updated.IsError || !strings.Contains(updatedJSON, `"name":"Canary v2"`) || !strings.Contains(updatedJSON, `"revision":4`) {
		t.Fatalf("app_deployment_update failed: %s", updatedJSON)
	}
	apps.mu.Lock()
	capturedUpdate := apps.lastUpdateDeployment
	apps.mu.Unlock()
	if capturedUpdate.DeploymentName != "canary" || capturedUpdate.Name != "Canary v2" || capturedUpdate.Description != "更新说明" || capturedUpdate.ExpectedRevision != 3 || capturedUpdate.EnvironmentID != "staging" {
		t.Fatalf("update inputs not forwarded: %+v", capturedUpdate)
	}
	stale := call(t, admin, "app_deployment_update", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "canary", "name": "x", "expectedRevision": 0})
	if !stale.IsError || !strings.Contains(contentJSON(t, stale), "INVALID_ARGUMENT") {
		t.Fatalf("expectedRevision<1 must be rejected: %s", contentJSON(t, stale))
	}

	// 4. app_deployment_delete requires confirmation == deploymentName before calling the domain.
	badConfirm := call(t, admin, "app_deployment_delete", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "canary", "confirmation": "canary-other"})
	if !badConfirm.IsError || !strings.Contains(contentJSON(t, badConfirm), "INVALID_ARGUMENT") {
		t.Fatalf("mismatched confirmation must be rejected: %s", contentJSON(t, badConfirm))
	}
	apps.mu.Lock()
	leaked := apps.lastDeleteSlug
	apps.mu.Unlock()
	if leaked != "" {
		t.Fatalf("delete must not reach the domain on mismatched confirmation, got %q", leaked)
	}
	deleted := call(t, admin, "app_deployment_delete", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging", "deploymentName": "canary", "confirmation": "canary"})
	deletedJSON := contentJSON(t, deleted)
	if deleted.IsError || !strings.Contains(deletedJSON, `"state":"DELETED"`) || !strings.Contains(deletedJSON, `"deploymentName":"canary"`) {
		t.Fatalf("app_deployment_delete failed: %s", deletedJSON)
	}
	pending := call(t, admin, "app_deployment_delete", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging", "deploymentName": "canary", "deleteVolumes": true, "confirmation": "canary"})
	if pending.IsError || !strings.Contains(contentJSON(t, pending), `"state":"PENDING"`) {
		t.Fatalf("deleteVolumes forwarding failed: %s", contentJSON(t, pending))
	}
	apps.mu.Lock()
	deleteEnv, deleteVolumes := apps.lastDeleteEnv, apps.lastDeleteVolumes
	apps.mu.Unlock()
	if deleteEnv != "staging" || !deleteVolumes {
		t.Fatalf("delete env/volumes not forwarded: env=%q volumes=%v", deleteEnv, deleteVolumes)
	}
	deniedDelete := call(t, member, "app_deployment_delete", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "canary", "confirmation": "canary"})
	if !deniedDelete.IsError || !strings.Contains(contentJSON(t, deniedDelete), "PERMISSION_DENIED") {
		t.Fatalf("member app_deployment_delete must be denied: %s", contentJSON(t, deniedDelete))
	}

	// 5. deploymentName forwarding on runtime_config tools.
	cfg := call(t, admin, "runtime_config_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging", "deploymentName": "worker"})
	if cfg.IsError || !strings.Contains(contentJSON(t, cfg), `"revision":7`) {
		t.Fatalf("runtime_config_get with deploymentName failed: %s", contentJSON(t, cfg))
	}
	configs.mu.Lock()
	if configs.lastEnv != "staging" || configs.lastDeploy != "worker" {
		t.Fatalf("runtime_config_get slot not forwarded: env=%q deploy=%q", configs.lastEnv, configs.lastDeploy)
	}
	configs.mu.Unlock()
	cfgRev := call(t, admin, "runtime_config_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker", "revision": 4})
	if cfgRev.IsError || !strings.Contains(contentJSON(t, cfgRev), `"revision":4`) {
		t.Fatalf("runtime_config_get revision+deploymentName failed: %s", contentJSON(t, cfgRev))
	}
	saved := call(t, admin, "runtime_config_save", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker",
		"config": runtimeconfig.Input{Type: "HTTP", Port: 8080, ExpectedRevision: 1, IdempotencyKey: "rc-worker-1"},
	})
	if saved.IsError || !strings.Contains(contentJSON(t, saved), `"revision":1`) {
		t.Fatalf("runtime_config_save with deploymentName failed: %s", contentJSON(t, saved))
	}
	compared := call(t, admin, "runtime_config_compare", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker", "baseRevision": 1, "targetRevision": 2})
	if compared.IsError || !strings.Contains(contentJSON(t, compared), `"Field":"port"`) {
		t.Fatalf("runtime_config_compare with deploymentName failed: %s", contentJSON(t, compared))
	}
	restored := call(t, admin, "runtime_config_restore", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker", "sourceRevision": 1, "expectedRevision": 5, "idempotencyKey": "rc-worker-restore"})
	if restored.IsError || !strings.Contains(contentJSON(t, restored), `"revision":3`) {
		t.Fatalf("runtime_config_restore with deploymentName failed: %s", contentJSON(t, restored))
	}
	configs.mu.Lock()
	if configs.lastDeploy != "worker" {
		t.Fatalf("runtime_config slot not forwarded: %q", configs.lastDeploy)
	}
	configs.mu.Unlock()
	// Blank deploymentName keeps resolving the default slot.
	call(t, admin, "runtime_config_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
	configs.mu.Lock()
	if configs.lastDeploy != "" {
		t.Fatalf("blank deploymentName must stay blank on the wire, got %q", configs.lastDeploy)
	}
	configs.mu.Unlock()

	// 6. deploymentName forwarding on observation and release tools.
	status := call(t, admin, "runtime_status", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker"})
	if status.IsError || !strings.Contains(contentJSON(t, status), `"environmentSlug":"prod"`) {
		t.Fatalf("runtime_status with deploymentName failed: %s", contentJSON(t, status))
	}
	logs := call(t, admin, "runtime_logs", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker"})
	if logs.IsError {
		t.Fatalf("runtime_logs with deploymentName failed: %s", contentJSON(t, logs))
	}
	metrics := call(t, admin, "runtime_metrics", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker"})
	if metrics.IsError || !strings.Contains(contentJSON(t, metrics), `"CPUNanoCores":123`) {
		t.Fatalf("runtime_metrics with deploymentName failed: %s", contentJSON(t, metrics))
	}
	opList := call(t, admin, "deployment_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker"})
	if opList.IsError || !strings.Contains(contentJSON(t, opList), `"id":"rel_prod"`) {
		t.Fatalf("deployment_list with deploymentName failed: %s", contentJSON(t, opList))
	}
	deploys.mu.Lock()
	if deploys.lastDeploy != "worker" {
		deploys.mu.Unlock()
		t.Fatalf("observation slot not forwarded: %q", deploys.lastDeploy)
	}
	deploys.mu.Unlock()

	expected := map[string]any{"generation": 3, "servingReleaseId": "", "configRevision": 2}
	preview := call(t, admin, "deployment_preview", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging", "deploymentName": "worker",
		"imageRef": "ghcr.io/acme/demo:v1", "runtimeConfigRevision": 2, "expectedPolicyRevision": 5, "expected": expected,
	})
	if preview.IsError || !strings.Contains(contentJSON(t, preview), "sha256:abc") {
		t.Fatalf("deployment_preview with deploymentName failed: %s", contentJSON(t, preview))
	}
	release := call(t, admin, "deployment_create", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging", "deploymentName": "worker",
		"artifactId": "", "imageRef": "ghcr.io/acme/demo:v1", "runtimeConfigRevision": 2, "expectedPolicyRevision": 5, "expected": expected, "idempotencyKey": "deploy-worker-1",
	})
	if release.IsError || !strings.Contains(contentJSON(t, release), `"id":"rel_staging"`) {
		t.Fatalf("deployment_create with deploymentName failed: %s", contentJSON(t, release))
	}
	deploys.mu.Lock()
	capturedDeployCreate := deploys.lastCreate
	deploys.mu.Unlock()
	if capturedDeployCreate.DeploymentName != "worker" || capturedDeployCreate.EnvironmentID != "staging" {
		t.Fatalf("deploy slot not forwarded: %+v", capturedDeployCreate)
	}
	rolledBack := call(t, admin, "deployment_rollback", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker", "targetReleaseId": "rel_9",
		"expectedPolicyRevision": 5, "expected": expected, "idempotencyKey": "rb-worker-1",
	})
	if rolledBack.IsError || !strings.Contains(contentJSON(t, rolledBack), `"id":"rel_rb_prod"`) {
		t.Fatalf("deployment_rollback with deploymentName failed: %s", contentJSON(t, rolledBack))
	}
	deploys.mu.Lock()
	capturedRollback := deploys.lastRollback
	deploys.mu.Unlock()
	if capturedRollback.DeploymentName != "worker" || capturedRollback.TargetReleaseID != "rel_9" {
		t.Fatalf("rollback slot not forwarded: %+v", capturedRollback)
	}
	started := call(t, admin, "runtime_start", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "deploymentName": "worker",
		"expected": expected, "idempotencyKey": "start-worker-1",
	})
	if started.IsError || !strings.Contains(contentJSON(t, started), `"action":"START"`) {
		t.Fatalf("runtime_start with deploymentName failed: %s", contentJSON(t, started))
	}
	deploys.mu.Lock()
	capturedChange := deploys.lastChange
	deploys.mu.Unlock()
	if capturedChange.DeploymentName != "worker" {
		t.Fatalf("change slot not forwarded: %+v", capturedChange)
	}

	// 7. deployment_promote forwards sourceDeploymentName / targetDeploymentName.
	promoted := call(t, admin, "deployment_promote", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a",
		"sourceEnvironmentId": "staging", "targetEnvironmentId": "prod",
		"sourceDeploymentName": "default", "targetDeploymentName": "worker",
		"runtimeConfigRevision": 2, "expectedPolicyRevision": 5, "idempotencyKey": "promote-slot-1",
	})
	promotedJSON := contentJSON(t, promoted)
	if promoted.IsError || !strings.Contains(promotedJSON, `"id":"rel_promoted"`) {
		t.Fatalf("deployment_promote with deployment slots failed: %s", promotedJSON)
	}
	deploys.mu.Lock()
	capturedPromote := deploys.lastPromote
	deploys.mu.Unlock()
	if capturedPromote.SourceDeploymentName != "default" || capturedPromote.TargetDeploymentName != "worker" {
		t.Fatalf("promote slots not forwarded: %+v", capturedPromote)
	}
	// Same env + same slot stays rejected; same env cross-slot is allowed by the fake.
	sameSlot := call(t, admin, "deployment_promote", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a",
		"sourceEnvironmentId": "prod", "targetEnvironmentId": "prod",
		"sourceDeploymentName": "worker", "targetDeploymentName": "worker", "idempotencyKey": "promote-same-slot",
	})
	if !sameSlot.IsError || !strings.Contains(contentJSON(t, sameSlot), "INVALID_ARGUMENT") {
		t.Fatalf("same-slot promote must fail: %s", contentJSON(t, sameSlot))
	}
	crossSlot := call(t, admin, "deployment_promote", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a",
		"sourceEnvironmentId": "prod", "targetEnvironmentId": "prod",
		"sourceDeploymentName": "default", "targetDeploymentName": "worker", "idempotencyKey": "promote-cross-slot",
	})
	if crossSlot.IsError || !strings.Contains(contentJSON(t, crossSlot), `"id":"rel_promoted"`) {
		t.Fatalf("same-env cross-slot promote must be allowed: %s", contentJSON(t, crossSlot))
	}
	deniedPromote := call(t, member, "deployment_promote", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a",
		"sourceEnvironmentId": "staging", "targetEnvironmentId": "prod", "idempotencyKey": "promote-member",
	})
	if !deniedPromote.IsError || !strings.Contains(contentJSON(t, deniedPromote), "PERMISSION_DENIED") {
		t.Fatalf("member deployment_promote must be denied: %s", contentJSON(t, deniedPromote))
	}
}

func TestMCPAppConnectionGetScopesDeploymentAndUnpublishedState(t *testing.T) {
	f := openCatalogFixture(t)
	admin := connectClient(t, f.server.URL+ResourcePath, "ym_pat_admin")

	member := connectClient(t, f.server.URL+ResourcePath, "ym_pat_member")
	denied := call(t, member, "app_connection_get", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a",
	})
	if !denied.IsError || !strings.Contains(contentJSON(t, denied), "PERMISSION_DENIED") {
		t.Fatalf("connection without runtime:read must be denied: %s", contentJSON(t, denied))
	}

	// Default slot in staging has ReadyReplicas=1 in fakeApplications.
	defaultRes := call(t, admin, "app_connection_get", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging", "deploymentName": "default",
	})
	defaultBody := contentJSON(t, defaultRes)
	if defaultRes.IsError ||
		!strings.Contains(defaultBody, `"environmentId":"env_staging"`) ||
		!strings.Contains(defaultBody, `"deploymentName":"default"`) ||
		!strings.Contains(defaultBody, `"internalHost":"test-default.staging-alpha.svc.cluster.local"`) ||
		!strings.Contains(defaultBody, `"shortHost":"test-default"`) ||
		!strings.Contains(defaultBody, `"deployed":true`) {
		t.Fatalf("app_connection_get(default) failed: %s", defaultBody)
	}

	// Worker slot in staging is unpublished (no serving release / replicas).
	workerRes := call(t, admin, "app_connection_get", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "staging", "deploymentName": "worker",
	})
	workerBody := contentJSON(t, workerRes)
	if workerRes.IsError ||
		!strings.Contains(workerBody, `"environmentId":"env_staging"`) ||
		!strings.Contains(workerBody, `"deploymentName":"worker"`) ||
		!strings.Contains(workerBody, `"internalHost":"test-worker.staging-alpha.svc.cluster.local"`) ||
		!strings.Contains(workerBody, `"shortHost":"test-worker"`) ||
		!strings.Contains(workerBody, `"deployed":false`) ||
		!strings.Contains(workerBody, `"observedState":"NOT_DEPLOYED"`) ||
		strings.Contains(workerBody, `"connectionUrl"`) ||
		strings.Contains(workerBody, `"fields"`) {
		t.Fatalf("app_connection_get(worker) failed: %s", workerBody)
	}
}
