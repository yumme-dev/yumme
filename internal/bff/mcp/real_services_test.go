package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/application"
	"github.com/yumme-dev/yumme/internal/domains/audit"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/workspace"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

type noopRuntimeGuard struct{}

func (noopRuntimeGuard) StoppedForArchive(*gorm.DB, string, string) (bool, error) {
	return true, nil
}
func (noopRuntimeGuard) CleanupPlacements(*gorm.DB, string, string) (map[string]string, error) {
	return map[string]string{}, nil
}

type noopBuildHistory struct{}

func (noopBuildHistory) CleanupBuildClusters(*gorm.DB, string, string) ([]string, error) {
	return nil, nil
}

func decodeToolJSON(t *testing.T, res *sdk.CallToolResult) map[string]any {
	t.Helper()
	var envelope struct {
		StructuredContent map[string]any `json:"structuredContent"`
	}
	raw := contentJSON(t, res)
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatalf("failed to decode tool envelope %q: %v", raw, err)
	}
	if envelope.StructuredContent != nil {
		return envelope.StructuredContent
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("failed to decode tool JSON %q: %v", raw, err)
	}
	return out
}

// TestMCPWithRealDomainServices wires real PostgreSQL-backed domain services
// into the MCP HTTP handler (no domain fakes) and verifies end-to-end tool
// mutations, scope/role enforcement, revision conflicts, and audit persistence.
func TestMCPWithRealDomainServices(t *testing.T) {
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{31}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	idSvc, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	wsSvc := workspace.NewService(db, access)
	appSvc := application.NewService(db, access, noopRuntimeGuard{}, noopBuildHistory{})
	invSvc := inventory.NewService(db, access, box)
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	catSvc := catalogdomain.NewService(db, access)
	if err := catSvc.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}
	auditSvc := audit.NewService(access)

	admin := &model.User{ID: "501", Username: "mcp-admin", PasswordHash: "hash", InstanceAdmin: true}
	member := &model.User{ID: "502", Username: "mcp-member", PasswordHash: "hash"}
	for _, u := range []*model.User{admin, member} {
		if err := db.Create(u).Error; err != nil {
			t.Fatal(err)
		}
	}
	tokens := []*model.AccessToken{
		{ID: "601", UserID: admin.ID, Name: "admin-full", TokenHash: strings.Repeat("a", 64), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)},
		{ID: "602", UserID: admin.ID, Name: "admin-ro", TokenHash: strings.Repeat("b", 64), AuthVersion: 1, Scopes: authscope.DefaultReadOnlyScopes(), ExpiresAt: time.Now().Add(time.Hour)},
		{ID: "603", UserID: member.ID, Name: "member-full", TokenHash: strings.Repeat("c", 64), AuthVersion: 1, Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, ExpiresAt: time.Now().Add(time.Hour)},
	}
	for _, tok := range tokens {
		if err := db.Create(tok).Error; err != nil {
			t.Fatal(err)
		}
	}

	const baseURL = "https://mcp-real.example"
	const resource = baseURL + ResourcePath
	patAuth := func(_ context.Context, token, res string) (authorization.Principal, error) {
		if res != resource {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		switch token {
		case "ym_pat_admin_full":
			return authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true, TokenID: "601", Scopes: authscope.AllBusinessScopes(), Audience: resource}, nil
		case "ym_pat_admin_ro":
			return authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true, TokenID: "602", Scopes: authscope.DefaultReadOnlyScopes(), Audience: resource}, nil
		case "ym_pat_member":
			return authorization.Principal{UserID: member.ID, AuthVersion: 1, TokenID: "603", Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, Audience: resource}, nil
		default:
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
	}

	h, err := NewHTTPHandler(Config{PublicBaseURL: baseURL, AuthenticatePAT: patAuth}, Services{
		Identity:       idSvc,
		Workspaces:     wsSvc,
		Applications:   appSvc,
		RuntimeConfigs: cfgSvc,
		Inventory:      invSvc,
		Audit:          auditSvc,
		Catalog:        catSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()

	adminClient := connectClient(t, ts.URL+ResourcePath, "ym_pat_admin_full")
	roClient := connectClient(t, ts.URL+ResourcePath, "ym_pat_admin_ro")
	memberClient := connectClient(t, ts.URL+ResourcePath, "ym_pat_member")

	// Workspace create -> list -> update.
	wsCreated := call(t, adminClient, "workspace_create", map[string]any{"name": "Real WS", "slug": "real-ws", "description": "mcp real"})
	if wsCreated.IsError {
		t.Fatalf("workspace_create failed: %s", contentJSON(t, wsCreated))
	}
	wsID, _ := decodeToolJSON(t, wsCreated)["ID"].(string)
	if wsID == "" {
		wsID, _ = decodeToolJSON(t, wsCreated)["id"].(string)
	}
	if wsID == "" {
		t.Fatalf("workspace_create missing id: %s", contentJSON(t, wsCreated))
	}
	if body := contentJSON(t, call(t, adminClient, "workspace_list", map[string]any{})); !strings.Contains(body, "real-ws") {
		t.Fatalf("workspace_list missing real-ws: %s", body)
	}
	wsUpdated := call(t, adminClient, "workspace_update", map[string]any{"workspaceId": wsID, "name": "Real WS v2", "expectedRevision": 1})
	if wsUpdated.IsError || !strings.Contains(contentJSON(t, wsUpdated), "Real WS v2") {
		t.Fatalf("workspace_update failed: %s", contentJSON(t, wsUpdated))
	}

	// Read-only PAT cannot mutate workspaces.
	if roWrite := call(t, roClient, "workspace_create", map[string]any{"name": "Denied", "slug": "denied-ws"}); !roWrite.IsError || !strings.Contains(contentJSON(t, roWrite), "PERMISSION_DENIED") {
		t.Fatalf("read-only PAT workspace_create must be denied: %s", contentJSON(t, roWrite))
	}

	// Application create -> list -> get.
	appCreated := call(t, adminClient, "app_create", map[string]any{"workspaceId": wsID, "name": "real-app", "idempotencyKey": "real-app-k1"})
	if appCreated.IsError {
		t.Fatalf("app_create failed: %s", contentJSON(t, appCreated))
	}
	if body := contentJSON(t, call(t, adminClient, "app_list", map[string]any{"workspaceId": wsID})); !strings.Contains(body, "real-app") {
		t.Fatalf("app_list missing real-app: %s", body)
	}
	if body := contentJSON(t, call(t, adminClient, "app_get", map[string]any{"workspaceId": wsID, "applicationName": "real-app"})); !strings.Contains(body, "real-app") {
		t.Fatalf("app_get missing real-app: %s", body)
	}

	// Runtime settings get -> update -> stale revision conflict -> permission guards.
	settingInit := call(t, adminClient, "runtime_setting_get", map[string]any{})
	if settingInit.IsError || !strings.Contains(contentJSON(t, settingInit), `"auditRetentionDays":90`) {
		t.Fatalf("runtime_setting_get initial failed: %s", contentJSON(t, settingInit))
	}
	settingUpd := call(t, adminClient, "runtime_setting_update", map[string]any{
		"oauthEnabled":        false,
		"oauthOfflineMaxDays": 7,
		"auditRetentionDays":  180,
		"expectedRevision":    0,
	})
	if settingUpd.IsError || !strings.Contains(contentJSON(t, settingUpd), `"auditRetentionDays":180`) {
		t.Fatalf("runtime_setting_update failed: %s", contentJSON(t, settingUpd))
	}
	if conflict := call(t, adminClient, "runtime_setting_update", map[string]any{
		"oauthEnabled":        true,
		"oauthOfflineMaxDays": 30,
		"auditRetentionDays":  90,
		"expectedRevision":    0,
	}); !conflict.IsError || !strings.Contains(contentJSON(t, conflict), "CONFLICT") {
		t.Fatalf("stale runtime_setting_update must conflict: %s", contentJSON(t, conflict))
	}
	if roSetting := call(t, roClient, "runtime_setting_get", map[string]any{}); !roSetting.IsError || !strings.Contains(contentJSON(t, roSetting), "PERMISSION_DENIED") {
		t.Fatalf("read-only PAT without platform:read must be denied: %s", contentJSON(t, roSetting))
	}
	if memSetting := call(t, memberClient, "runtime_setting_update", map[string]any{
		"oauthEnabled": true, "oauthOfflineMaxDays": 30, "auditRetentionDays": 90, "expectedRevision": 1,
	}); !memSetting.IsError || !strings.Contains(contentJSON(t, memSetting), "PERMISSION_DENIED") {
		t.Fatalf("non-admin runtime_setting_update must be denied: %s", contentJSON(t, memSetting))
	}

	// Cluster and registry create/list, plus environment_list after domain environment creation.
	clusterCreated := call(t, adminClient, "platform_cluster_create", map[string]any{"name": "Real Cluster", "workerId": "real-worker-1", "capacity": 2})
	if clusterCreated.IsError {
		t.Fatalf("platform_cluster_create failed: %s", contentJSON(t, clusterCreated))
	}
	clusterID, _ := decodeToolJSON(t, clusterCreated)["id"].(string)
	if clusterID == "" {
		t.Fatalf("platform_cluster_create missing id: %s", contentJSON(t, clusterCreated))
	}
	if body := contentJSON(t, call(t, adminClient, "platform_cluster_list", map[string]any{})); !strings.Contains(body, "real-worker-1") {
		t.Fatalf("platform_cluster_list missing cluster: %s", body)
	}
	regCreated := call(t, adminClient, "platform_registry_create", map[string]any{"name": "Real Reg", "url": "https://registry.example.com", "repositoryPrefix": "real-apps"})
	if regCreated.IsError {
		t.Fatalf("platform_registry_create failed: %s", contentJSON(t, regCreated))
	}
	regID, _ := decodeToolJSON(t, regCreated)["id"].(string)
	if regID == "" {
		t.Fatalf("platform_registry_create missing id: %s", contentJSON(t, regCreated))
	}
	adminSession := authorization.Principal{UserID: admin.ID, AuthVersion: 1, InstanceAdmin: true}
	if _, err := invSvc.CreateEnvironment(context.Background(), adminSession, inventory.CreateEnvironmentInput{
		Slug: "prod", Name: "Production", DefaultClusterID: clusterID, ClusterIDs: []string{clusterID}, RegistryID: regID, IsDefault: true,
	}); err != nil {
		t.Fatalf("CreateEnvironment failed: %v", err)
	}
	if body := contentJSON(t, call(t, adminClient, "environment_list", map[string]any{})); !strings.Contains(body, "Production") {
		t.Fatalf("environment_list missing Production: %s", body)
	}

	// Verify real audit records were persisted for MCP mutations.
	auditBody := contentJSON(t, call(t, adminClient, "audit_list", map[string]any{"limit": 50}))
	for _, action := range []string{"workspace.create", "workspace.update", "application.create", "instance.setting.update"} {
		if !strings.Contains(auditBody, action) {
			t.Fatalf("audit_list missing action %q: %s", action, auditBody)
		}
	}
}
