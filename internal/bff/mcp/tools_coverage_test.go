package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	backupdomain "github.com/yumme-dev/yumme/internal/domains/backup"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/buildsecret"
	catalogdomain "github.com/yumme-dev/yumme/internal/domains/catalog"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/domains/gitsource"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/domains/source"
	"github.com/yumme-dev/yumme/internal/domains/storage"
	"github.com/yumme-dev/yumme/internal/infra/sourcearchive"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

type fakeBuildSecrets struct{}

func (*fakeBuildSecrets) List(context.Context, authorization.Principal, string, string, int, string) (buildsecret.Page, error) {
	return buildsecret.Page{Items: []buildsecret.View{{ID: "sec_1", Name: "NPM_TOKEN", Status: "ACTIVE", Configured: true}}}, nil
}
func (*fakeBuildSecrets) Create(_ context.Context, _ authorization.Principal, _, _ string, in buildsecret.CreateInput) (buildsecret.View, error) {
	return buildsecret.View{ID: "sec_2", Name: in.Name, Purpose: in.Purpose, Status: "ACTIVE", Configured: true}, nil
}
func (*fakeBuildSecrets) Replace(_ context.Context, _ authorization.Principal, _, _, id string, _ buildsecret.ReplaceInput) (buildsecret.View, error) {
	return buildsecret.View{ID: id, Name: "NPM_TOKEN", Status: "ACTIVE", Configured: true}, nil
}
func (*fakeBuildSecrets) Deactivate(context.Context, authorization.Principal, string, string, string) error {
	return nil
}

type fakeGitSources struct {
	source       *gitsource.GitSource
	triggered    string
	saved        gitsource.SaveInput
	saveCalls    int
	deleteCalls  int
	rotateCalls  int
	saveSecret   string
	rotateSecret string
}

func (f *fakeGitSources) Get(context.Context, authorization.Principal, string, string) (*gitsource.GitSource, error) {
	return f.source, nil
}
func (f *fakeGitSources) Save(_ context.Context, _ authorization.Principal, ws, app string, in gitsource.SaveInput) (gitsource.GitSource, string, error) {
	f.saved = in
	f.saveCalls++
	out := gitsource.GitSource{WorkspaceID: ws, ApplicationID: app, RepoURL: in.RepoURL, Branch: in.Branch, AuthType: in.AuthType, Username: in.Username, HasToken: in.Token != nil, AutoDeploy: in.AutoDeploy, WebhookEnabled: in.WebhookEnabled}
	return out, f.saveSecret, nil
}
func (f *fakeGitSources) Delete(_ context.Context, _ authorization.Principal, _, _ string) error {
	f.deleteCalls++
	return nil
}
func (f *fakeGitSources) RotateWebhookSecret(_ context.Context, _ authorization.Principal, ws, app string) (gitsource.GitSource, string, error) {
	f.rotateCalls++
	return gitsource.GitSource{WorkspaceID: ws, ApplicationID: app, WebhookEnabled: true}, f.rotateSecret, nil
}
func (f *fakeGitSources) RecordTrigger(_ context.Context, _, _, sha string) error {
	f.triggered = sha
	return nil
}

type fakeEnrollment struct{}

func (*fakeEnrollment) CreateClusterRegistration(_ context.Context, _ authorization.Principal, clusterID string) (enrollment.RegistrationView, error) {
	return enrollment.RegistrationView{ID: "reg_1", ClusterID: clusterID, Token: "tok_once", ExpiresAt: time.Now().Add(time.Hour)}, nil
}
func (*fakeEnrollment) RevokeCertificate(context.Context, authorization.Principal, string) error {
	return nil
}
func (*fakeEnrollment) DisableCluster(context.Context, authorization.Principal, string) error {
	return nil
}
func (*fakeEnrollment) EnableCluster(context.Context, authorization.Principal, string) error {
	return nil
}

type fakeOAuthAdmin struct {
	boundProvider, boundSubject, boundUser string
}

func (*fakeOAuthAdmin) ListClients(context.Context, authorization.Principal, int, string) (oauth.ClientPage, error) {
	return oauth.ClientPage{Items: []oauth.ClientView{{ID: "yumme-cli", Name: "CLI", Active: true}}}, nil
}
func (*fakeOAuthAdmin) RegisterClientView(_ context.Context, _ authorization.Principal, in oauth.ClientInput) (oauth.ClientView, error) {
	return oauth.ClientView{ID: in.ID, Name: in.Name, RedirectURIs: in.RedirectURIs, Active: true}, nil
}
func (*fakeOAuthAdmin) SetClientActiveView(_ context.Context, _ authorization.Principal, id string, active bool) (oauth.ClientView, error) {
	return oauth.ClientView{ID: id, Active: active}, nil
}
func (f *fakeOAuthAdmin) BindExternalIdentity(_ context.Context, _ authorization.Principal, providerName, subject, userID string) error {
	if providerName == "ghost" {
		return authorization.ErrInvalid
	}
	f.boundProvider, f.boundSubject, f.boundUser = providerName, subject, userID
	return nil
}

func TestFailureErrorMappingAndHelpers(t *testing.T) {
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"unauthenticated", authorization.ErrUnauthenticated, "UNAUTHENTICATED"},
		{"scope_denied", authorization.ScopeDeniedError{Required: authscope.ScopeAppDeploy}, "PERMISSION_DENIED"},
		{"denied", authorization.ErrDenied, "PERMISSION_DENIED"},
		{"not_found", authorization.ErrNotFound, "NOT_FOUND"},
		{"conflict", authorization.ErrConflict, "CONFLICT"},
		{"invalid", authorization.ErrInvalid, "INVALID_ARGUMENT"},
		{"invalid_scope", authscope.ErrInvalidScope, "INVALID_ARGUMENT"},
		{"oauth_client", oauth.ErrClient, "INVALID_ARGUMENT"},
		{"source_content", source.ErrContent, "INVALID_ARGUMENT"},
		{"archive_path", sourcearchive.ErrInvalidPath, "INVALID_ARGUMENT"},
		{"archive_limit", sourcearchive.ErrLimit, "RESOURCE_EXHAUSTED"},
		{"backup_unsupported", backupdomain.ErrUnsupported, "FAILED_PRECONDITION"},
		{"backup_busy", backupdomain.ErrBusy, "CONFLICT"},
		{"backup_unavailable", backupdomain.ErrUnavailable, "UNAVAILABLE"},
		{"source_unavailable", source.ErrUnavailable, "UNAVAILABLE"},
		{"source_expired", source.ErrExpired, "SOURCE_EXPIRED"},
		{"build_source_expired", build.ErrSourceExpired, "SOURCE_EXPIRED"},
		{"source_not_ready", source.ErrNotReady, "SOURCE_NOT_READY"},
		{"build_source_invalid", build.ErrSourceInvalid, "SOURCE_NOT_READY"},
		{"inventory_not_ready", inventory.ErrNotReady, "NOT_READY"},
		{"deployment_not_ready", deployment.ErrNotReady, "NOT_READY"},
		{"deployment_verification", deployment.ErrVerification, "VERIFICATION_FAILED"},
		{"build_verification", build.ErrVerification, "VERIFICATION_FAILED"},
		{"canceled", context.Canceled, "REQUEST_INTERRUPTED"},
		{"deadline", context.DeadlineExceeded, "REQUEST_INTERRUPTED"},
		{"internal", errors.New("boom"), "INTERNAL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := failure(tc.err)
			if !res.IsError {
				t.Fatal("expected IsError=true")
			}
			body := contentJSON(t, res)
			if !strings.Contains(body, `"`+tc.code+`"`) {
				t.Fatalf("failure(%v) = %s, want code %s", tc.err, body, tc.code)
			}
		})
	}

	if parsed, ok := parseOptionalTime(""); !ok || !parsed.IsZero() {
		t.Fatalf("empty parseOptionalTime = (%v, %v)", parsed, ok)
	}
	if parsed, ok := parseOptionalTime("2026-01-02T03:04:05Z"); !ok || parsed.Year() != 2026 {
		t.Fatalf("valid parseOptionalTime = (%v, %v)", parsed, ok)
	}
	if _, ok := parseOptionalTime("not-a-timestamp"); ok {
		t.Fatal("invalid timestamp must fail parseOptionalTime")
	}
}

func TestTypedToolRejectsNonBearerPrincipal(t *testing.T) {
	cases := []struct {
		name      string
		principal *authorization.Principal
		wantOK    bool
	}{
		{name: "missing_principal"},
		{name: "session_non_bearer", principal: &authorization.Principal{UserID: "u1", AuthVersion: 1}},
		{name: "empty_user_id", principal: &authorization.Principal{TokenID: "tok_1"}},
		{name: "valid_bearer", principal: &authorization.Principal{UserID: "u1", AuthVersion: 1, TokenID: "tok_1"}, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
			if tc.principal != nil {
				p := *tc.principal
				srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
					return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
						return next(withPrincipal(ctx, p), method, req)
					}
				})
			}
			called := false
			typedTool(srv, "probe", "probe", annotations(true, false, true, false), func(context.Context, emptyInput) (any, *sdk.CallToolResult) {
				called = true
				return map[string]any{"ok": true}, nil
			})
			st, ct := sdk.NewInMemoryTransports()
			serverSess, err := srv.Connect(context.Background(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer serverSess.Close()
			client := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "1"}, nil)
			clientSess, err := client.Connect(context.Background(), ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer clientSess.Close()

			res, err := clientSess.CallTool(context.Background(), &sdk.CallToolParams{Name: "probe", Arguments: map[string]any{}})
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantOK {
				if !called || res.IsError {
					t.Fatalf("expected valid bearer pass-through, called=%v res=%s", called, contentJSON(t, res))
				}
				return
			}
			if called || !res.IsError || !strings.Contains(contentJSON(t, res), "UNAUTHENTICATED") {
				t.Fatalf("expected UNAUTHENTICATED without calling callback, called=%v res=%s", called, contentJSON(t, res))
			}
		})
	}
}

func TestMCPAllRemainingToolsWithFakes(t *testing.T) {
	db := testkit.OpenDatabase(t)
	if err := db.Create(&model.User{ID: "701", Username: "cov-admin", PasswordHash: "hash", InstanceAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.AccessToken{ID: "711", UserID: "701", Name: "cov-pat", TokenHash: strings.Repeat("d", 64), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	catSvc := catalogdomain.NewService(db, access)
	if err := catSvc.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}

	gitFake := &fakeGitSources{saveSecret: "whsec_initial_once", rotateSecret: "whsec_rotated_once"}
	const baseURL = "https://mcp-cov.example"
	const resource = baseURL + ResourcePath
	patAuth := func(_ context.Context, token, res string) (authorization.Principal, error) {
		if token != "ym_pat_cov" || res != resource {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		return authorization.Principal{UserID: "701", AuthVersion: 1, InstanceAdmin: true, TokenID: "711", Scopes: authscope.AllBusinessScopes(), Audience: resource}, nil
	}
	apps := &fakeApplications{}
	oauthFake := &fakeOAuthAdmin{}
	h, err := NewHTTPHandler(Config{PublicBaseURL: baseURL, AuthenticatePAT: patAuth}, Services{
		Identity:       &fakeIdentity{},
		Workspaces:     &fakeWorkspaces{},
		Applications:   apps,
		BuildSecrets:   &fakeBuildSecrets{},
		RuntimeConfigs: &fakeConfig{},
		Sources:        &fakeSources{},
		Builds:         &fakeBuild{},
		Deployments:    &fakeDeployments{},
		RuntimeLogs:    &fakeRuntimeLogs{},
		GitSources:     gitFake,
		Inventory:      &fakeInventory{},
		Enrollment:     &fakeEnrollment{},
		Audit:          &fakeAudit{},
		OAuthAdmin:     oauthFake,
		OIDCProviders:  &fakeOIDCProviders{},
		Catalog:        catSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	session := connectClient(t, ts.URL+ResourcePath, "ym_pat_cov")

	// 1. Valid calls exercising every previously uncalled tool.
	okCases := []struct {
		tool string
		args map[string]any
	}{
		{"workspace_get", map[string]any{"workspaceId": "ws_a"}},
		{"workspace_get", map[string]any{"slug": "alpha"}},
		{"workspace_archive", map[string]any{"workspaceId": "ws_a", "expectedRevision": 1}},
		{"workspace_member_list", map[string]any{"workspaceId": "ws_a"}},
		{"workspace_member_set_role", map[string]any{"workspaceId": "ws_a", "userId": "user_1", "role": "admin"}},
		{"workspace_member_remove", map[string]any{"workspaceId": "ws_a", "userId": "user_1"}},
		{"app_update", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "description": "desc", "expectedRevision": 1}},
		{"app_archive", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expectedRevision": 1}},
		{"app_delete", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expectedRevision": 1}},
		{"app_delete_volumes", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expectedRevision": 1, "confirmationName": "test"}},
		{"app_member_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
		{"app_member_set", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "userId": "user_1", "role": "maintainer"}},
		{"app_member_remove", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "userId": "user_1"}},
		{"build_secret_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
		{"build_secret_create", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "name": "TOKEN", "value": "secret"}},
		{"build_secret_replace", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "secretId": "sec_1", "value": "new"}},
		{"build_secret_deactivate", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "secretId": "sec_1"}},
		{"build_config_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
		{"build_preview", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "sourceSnapshotId": "src_1", "configRevision": 1, "expectedPolicyRevision": 5}},
		{"build_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "buildId": "bld_1"}},
		{"build_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
		{"build_artifact_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "buildId": "bld_1"}},
		{"deployment_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "operationId": "op_1"}},
		{"runtime_stop", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expected": map[string]any{"generation": 4, "servingReleaseId": "rel_prod", "configRevision": 2}, "idempotencyKey": "stop-1"}},
		{"runtime_start", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expected": map[string]any{"generation": 4, "servingReleaseId": "rel_prod", "configRevision": 2}, "idempotencyKey": "start-1"}},
		{"runtime_restart", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expected": map[string]any{"generation": 4, "servingReleaseId": "rel_prod", "configRevision": 2}, "idempotencyKey": "restart-1"}},
		{"platform_user_list", map[string]any{}},
		{"platform_user_set_status", map[string]any{"userId": "user_1", "status": "DISABLED"}},
		{"platform_user_set_admin", map[string]any{"userId": "user_1", "instanceAdmin": true}},
		{"platform_user_password_reset", map[string]any{"userId": "user_1"}},
		{"platform_cluster_get", map[string]any{"clusterId": "cluster_1"}},
		{"platform_cluster_update", map[string]any{"clusterId": "cluster_1", "name": "c1", "status": "ACTIVE", "capacity": 2, "expectedRevision": 1}},
		{"platform_cluster_registration_create", map[string]any{"clusterId": "cluster_1"}},
		{"platform_cluster_disable", map[string]any{"clusterId": "cluster_1"}},
		{"platform_cluster_enable", map[string]any{"clusterId": "cluster_1"}},
		{"platform_worker_cert_revoke", map[string]any{"serial": "abc123"}},
		{"platform_registry_list", map[string]any{}},
		{"platform_registry_get", map[string]any{"registryId": "reg_1"}},
		{"platform_registry_update", map[string]any{"registryId": "reg_1", "name": "r1", "url": "https://r.example", "status": "ACTIVE", "expectedRevision": 1}},
		{"platform_registry_verify", map[string]any{"registryId": "reg_1", "expectedRevision": 1}},
		{"platform_domain_tls_get", map[string]any{"domain": "app.example.com"}},
		{"platform_domain_tls_set", map[string]any{"domain": "app.example.com", "tlsSecretName": "tls-secret"}},
		{"platform_oauth_client_list", map[string]any{}},
		{"platform_oauth_client_register", map[string]any{"clientId": "cli-2", "name": "CLI 2", "redirectUris": []string{"https://cb.example/ok"}, "resources": []string{baseURL + "/api"}}},
		{"platform_oauth_client_set_active", map[string]any{"clientId": "cli-2", "active": false}},
		{"git_source_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
		{"app_environment_disable", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "env_staging"}},
		{"git_source_save", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "repoUrl": "https://git.example/repo.git", "branch": "main", "authType": "TOKEN", "username": "bot", "token": "tok_123", "autoDeploy": true, "webhookEnabled": true}},
		{"git_source_rotate_webhook_secret", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
		{"git_source_delete", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
		{"source_snapshot_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "readyOnly": true}},
		{"platform_environment_create", map[string]any{"slug": "dev", "name": "开发", "clusterIds": []string{"cluster_1"}, "defaultClusterId": "cluster_1", "registryId": "reg_1", "autoRecoveryEnabled": true, "sortOrder": 5}},
		{"platform_environment_update", map[string]any{"environmentId": "env_dev", "name": "开发2", "clusterIds": []string{"cluster_1"}, "defaultClusterId": "cluster_1", "registryId": "reg_1", "expectedRevision": 1}},
		{"platform_environment_delete", map[string]any{"environmentId": "env_dev"}},
		{"platform_environment_set_default", map[string]any{"environmentId": "env_staging"}},
		{"platform_external_identity_bind", map[string]any{"providerName": "corp", "subject": "sub-123", "userId": "user_1"}},
		{"catalog_template_get", map[string]any{"templateId": "postgres"}},
		{"catalog_template_reset_builtin", map[string]any{"templateId": "postgres"}},
	}
	for _, tc := range okCases {
		t.Run("ok/"+tc.tool, func(t *testing.T) {
			res := call(t, session, tc.tool, tc.args)
			if res.IsError {
				t.Fatalf("%s unexpectedly failed: %s", tc.tool, contentJSON(t, res))
			}
		})
	}

	// New non-platform-ops tools: recorded happy paths and secret handling.
	if apps.lastDisabledEnv != "env_staging" {
		t.Fatalf("app_environment_disable 未透传环境: %q", apps.lastDisabledEnv)
	}
	// webhookSecret returns exactly once on save/rotate responses.
	saveRes := call(t, session, "git_source_save", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "repoUrl": "https://git.example/repo.git", "branch": "main", "authType": "TOKEN", "username": "bot", "token": "tok_123", "autoDeploy": true, "webhookEnabled": true})
	if saveRes.IsError || !strings.Contains(contentJSON(t, saveRes), `"webhookSecret":"whsec_initial_once"`) {
		t.Fatalf("git_source_save webhookSecret = %s", contentJSON(t, saveRes))
	}
	rotateRes := call(t, session, "git_source_rotate_webhook_secret", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"})
	if rotateRes.IsError || !strings.Contains(contentJSON(t, rotateRes), `"webhookSecret":"whsec_rotated_once"`) {
		t.Fatalf("git_source_rotate_webhook_secret webhookSecret = %s", contentJSON(t, rotateRes))
	}
	if gitFake.saveCalls != 2 || gitFake.rotateCalls != 2 || gitFake.deleteCalls != 1 {
		t.Fatalf("git source write tools call counts = save:%d rotate:%d delete:%d", gitFake.saveCalls, gitFake.rotateCalls, gitFake.deleteCalls)
	}
	if gitFake.saved.RepoURL != "https://git.example/repo.git" || gitFake.saved.AuthType != "TOKEN" || gitFake.saved.Token == nil || *gitFake.saved.Token != "tok_123" {
		t.Fatalf("git_source_save 输入绑定错误: %+v", gitFake.saved)
	}
	if oauthFake.boundProvider != "corp" || oauthFake.boundSubject != "sub-123" || oauthFake.boundUser != "user_1" {
		t.Fatalf("platform_external_identity_bind 输入绑定错误: %+v", oauthFake)
	}
	// Security redlines must never be registered; the Wave 1C platform_ops
	// tools register only when Services.PlatformOps is wired, which this fake
	// based server intentionally leaves nil (covered positively in
	// platform_ops_test.go).
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]bool{}
	for _, tool := range list.Tools {
		registered[tool.Name] = true
		lower := strings.ToLower(tool.Name)
		for _, forbidden := range []string{"totp", "reset_totp", "connection_reveal", "reveal_application_connection"} {
			if strings.Contains(lower, forbidden) {
				t.Errorf("forbidden tool: %s", tool.Name)
			}
		}
		if tool.Name == "build_create" || tool.Name == "build_retry" || tool.Name == "git_build_trigger" {
			data, err := json.Marshal(tool.InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			lowerSchema := strings.ToLower(string(data))
			if strings.Contains(lowerSchema, "registryid") || strings.Contains(lowerSchema, "registry_id") {
				t.Errorf("registry override in %s schema: %s", tool.Name, data)
			}
		}

	}
	for _, name := range []string{
		// Browser/account security redlines.
		"app_connection_reveal", "login", "logout", "change_password", "complete_password_reset",
		"access_token_list", "access_token_create", "access_token_revoke",
		"totp_verify_login", "totp_begin_setup", "totp_confirm_setup", "totp_disable", "totp_reset",
		"worker_gateway", "oidc_public_provider_list",
		// platform_ops tools require a wired Services.PlatformOps; nil here
		// keeps them unregistered (positive-path coverage: platform_ops_test.go).
		"platform_machine_list", "platform_machine_build_configure", "platform_system_component_list",
		"platform_system_component_logs", "platform_build_cache_prune", "platform_upgrade_check", "platform_upgrade_trigger",
	} {
		if registered[name] {
			t.Errorf("安全红线工具 %s 不应注册", name)
		}
	}

	// Git build trigger: not configured -> NOT_FOUND, then configured with branch/commitSHA -> success.
	if res := call(t, session, "git_build_trigger", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expectedPolicyRevision": 1}); !res.IsError || !strings.Contains(contentJSON(t, res), "NOT_FOUND") {
		t.Fatalf("unconfigured git_build_trigger = %s, want NOT_FOUND", contentJSON(t, res))
	}
	gitFake.source = &gitsource.GitSource{RepoURL: "https://git.example/repo.git", Branch: "main"}
	res := call(t, session, "git_build_trigger", map[string]any{
		"workspaceId": "ws_a", "applicationId": "app_a",
		"branch": "release", "commitSha": "0123456789abcdef0123456789abcdef01234567",
		"autoDeploy": true, "runtimeConfigRevision": 2, "expectedPolicyRevision": 5,
	})
	if res.IsError || gitFake.triggered != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("configured git_build_trigger failed: triggered=%q res=%s", gitFake.triggered, contentJSON(t, res))
	}
	if res := call(t, session, "git_source_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}); res.IsError || !strings.Contains(contentJSON(t, res), "repo.git") {
		t.Fatalf("configured git_source_get failed: %s", contentJSON(t, res))
	} else if getBody := contentJSON(t, res); strings.Contains(getBody, "webhookSecret") || strings.Contains(getBody, "whsec_") || strings.Contains(getBody, "tok_123") {
		t.Fatalf("git_source_get leaked secrets: %s", getBody)
	}

	// New tool domain-error mapping through fakes / real catalog service.
	if res := call(t, session, "app_environment_disable", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": "env_missing"}); !res.IsError || !strings.Contains(contentJSON(t, res), "NOT_FOUND") {
		t.Fatalf("app_environment_disable missing env = %s, want NOT_FOUND", contentJSON(t, res))
	}
	if res := call(t, session, "platform_environment_delete", map[string]any{"environmentId": "env_referenced"}); !res.IsError || !strings.Contains(contentJSON(t, res), "CONFLICT") {
		t.Fatalf("platform_environment_delete referenced env = %s, want CONFLICT", contentJSON(t, res))
	}
	if res := call(t, session, "platform_external_identity_bind", map[string]any{"providerName": "ghost", "subject": "s", "userId": "user_1"}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("platform_external_identity_bind unknown provider = %s, want INVALID_ARGUMENT", contentJSON(t, res))
	}
	if res := call(t, session, "catalog_template_get", map[string]any{"templateId": "no-such-tpl"}); !res.IsError || !strings.Contains(contentJSON(t, res), "NOT_FOUND") {
		t.Fatalf("catalog_template_get unknown = %s, want NOT_FOUND", contentJSON(t, res))
	}
	if res := call(t, session, "catalog_template_reset_builtin", map[string]any{"templateId": "cov-tpl"}); !res.IsError || !strings.Contains(contentJSON(t, res), "NOT_FOUND") {
		t.Fatalf("catalog_template_reset_builtin custom template = %s, want NOT_FOUND", contentJSON(t, res))
	}
	reset := call(t, session, "catalog_template_reset_builtin", map[string]any{"templateId": "postgres"})
	if reset.IsError || !strings.Contains(contentJSON(t, reset), "\"enabled\":true") {
		t.Fatalf("catalog_template_reset_builtin postgres = %s", contentJSON(t, reset))
	}

	// catalog_template_update against real DB catalog (create -> update -> stale conflict -> delete).
	created := call(t, session, "catalog_template_create", map[string]any{"specText": builtinYAMLSpec(t, "cov-tpl"), "enabled": true, "sortOrder": 10})
	if created.IsError {
		t.Fatalf("catalog_template_create failed: %s", contentJSON(t, created))
	}
	updated := call(t, session, "catalog_template_update", map[string]any{"templateId": "cov-tpl", "specText": builtinYAMLSpec(t, "cov-tpl"), "sortOrder": 20, "expectedRevision": 1})
	if updated.IsError {
		t.Fatalf("catalog_template_update failed: %s", contentJSON(t, updated))
	}
	if bad := call(t, session, "catalog_template_update", map[string]any{"templateId": "cov-tpl", "specText": builtinYAMLSpec(t, "cov-tpl"), "expectedRevision": 99}); !bad.IsError || !strings.Contains(contentJSON(t, bad), "CONFLICT") {
		t.Fatalf("stale catalog_template_update = %s, want CONFLICT", contentJSON(t, bad))
	}

	// 2. Invalid-argument guard coverage across tool handlers.
	badCases := []struct {
		tool string
		args map[string]any
	}{
		{"workspace_get", map[string]any{}},
		{"workspace_get", map[string]any{"workspaceId": "bad id!"}},
		{"workspace_archive", map[string]any{"workspaceId": "ws_a", "expectedRevision": 0}},
		{"workspace_member_list", map[string]any{"workspaceId": "bad id!"}},
		{"workspace_member_set_role", map[string]any{"workspaceId": "ws_a", "userId": "bad id!", "role": "admin"}},
		{"workspace_member_remove", map[string]any{"workspaceId": "ws_a", "userId": "bad id!"}},
		{"app_update", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "description": "x", "expectedRevision": 0}},
		{"app_archive", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expectedRevision": 0}},
		{"app_delete", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expectedRevision": 0}},
		{"app_delete_volumes", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expectedRevision": 1, "confirmationName": ""}},
		{"app_member_list", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"app_member_set", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "userId": "bad id!", "role": "viewer"}},
		{"app_member_remove", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "userId": "bad id!"}},
		{"build_secret_list", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"build_secret_create", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a", "name": "K", "value": "V"}},
		{"build_secret_replace", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "secretId": "bad id!", "value": "x"}},
		{"build_secret_deactivate", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "secretId": "bad id!"}},
		{"build_config_get", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"build_preview", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "sourceSnapshotId": "bad id!", "configRevision": 1, "expectedPolicyRevision": 1}},
		{"build_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "buildId": "bad id!"}},
		{"build_list", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"build_artifact_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "buildId": "bad id!"}},
		{"build_logs", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "buildId": "bld_1", "limit": 200}},
		{"git_source_get", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"git_build_trigger", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expectedPolicyRevision": 0}},
		{"git_build_trigger", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "branch": "bad branch!", "expectedPolicyRevision": 1}},
		{"git_build_trigger", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "commitSha": "not-a-sha", "expectedPolicyRevision": 1}},
		{"git_build_trigger", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "autoDeploy": true, "expectedPolicyRevision": 1}},
		{"deployment_get", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "operationId": "bad id!"}},
		{"runtime_stop", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "expected": map[string]any{"generation": -1, "servingReleaseId": "", "configRevision": 0}, "idempotencyKey": "k"}},
		{"deployment_preview", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a", "expectedPolicyRevision": 1, "expected": map[string]any{"generation": 0, "servingReleaseId": "", "configRevision": 0}}},
		{"deployment_list", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"deployment_rollback", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "targetReleaseId": "bad id!", "expectedPolicyRevision": 1, "expected": map[string]any{"generation": 0, "servingReleaseId": "", "configRevision": 0}, "idempotencyKey": "rb-bad"}},
		{"deployment_promote", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "sourceEnvironmentId": "prod", "targetEnvironmentId": "prod", "idempotencyKey": "pr-bad"}},
		{"runtime_logs", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"runtime_metrics", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "since": "bad-time"}},
		{"runtime_metrics", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podUid": strings.Repeat("u", 129)}},
		{"runtime_pods", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"runtime_pod_events", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "../evil"}},
		{"runtime_pod_events", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "app_a-default-0", "limit": -1}},
		{"runtime_pod_restart", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a", "podName": "app_a-default-0"}},
		{"runtime_pod_restart", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "bad pod!"}},
		{"runtime_pod_restart", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "podName": "app_a-default-0", "podUid": strings.Repeat("u", 129)}},
		{"platform_cluster_get", map[string]any{"clusterId": "bad id!"}},
		{"platform_cluster_update", map[string]any{"clusterId": "cluster_1", "name": "c", "status": "ACTIVE", "capacity": 1, "expectedRevision": 0}},
		{"platform_cluster_registration_create", map[string]any{"clusterId": "bad id!"}},
		{"platform_cluster_disable", map[string]any{"clusterId": "bad id!"}},
		{"platform_cluster_enable", map[string]any{"clusterId": "bad id!"}},
		{"platform_registry_list", map[string]any{"limit": 999}},
		{"platform_registry_get", map[string]any{"registryId": "bad id!"}},
		{"platform_registry_update", map[string]any{"registryId": "reg_1", "name": "r", "url": "https://r", "status": "ACTIVE", "expectedRevision": 0}},
		{"platform_registry_verify", map[string]any{"registryId": "reg_1", "expectedRevision": 0}},
		{"platform_user_set_status", map[string]any{"userId": "bad id!", "status": "ACTIVE"}},
		{"platform_user_set_admin", map[string]any{"userId": "bad id!", "instanceAdmin": true}},
		{"platform_user_password_reset", map[string]any{"userId": "bad id!"}},
		{"platform_oauth_client_list", map[string]any{"limit": 999}},
		{"app_environment_disable", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a", "environmentId": "env_staging"}},
		{"app_environment_disable", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "environmentId": ""}},
		{"git_source_save", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a", "repoUrl": "https://git.example/repo.git", "branch": "main", "authType": "NONE"}},
		{"git_source_delete", map[string]any{"workspaceId": "ws_a", "applicationId": "bad id!"}},
		{"git_source_rotate_webhook_secret", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}},
		{"source_snapshot_list", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "limit": 999}},
		{"platform_environment_create", map[string]any{"slug": "", "name": "n", "clusterIds": []string{"cluster_1"}, "defaultClusterId": "cluster_1", "registryId": "reg_1"}},
		{"platform_environment_update", map[string]any{"environmentId": "bad id!", "name": "n", "clusterIds": []string{"cluster_1"}, "defaultClusterId": "cluster_1", "registryId": "reg_1", "expectedRevision": 0}},
		{"platform_environment_update", map[string]any{"environmentId": "env_dev", "name": "", "clusterIds": []string{"cluster_1"}, "defaultClusterId": "cluster_1", "registryId": "reg_1", "expectedRevision": 1}},
		{"platform_environment_delete", map[string]any{"environmentId": "bad id!"}},
		{"platform_environment_set_default", map[string]any{"environmentId": "bad id!"}},
		{"platform_external_identity_bind", map[string]any{"providerName": "", "subject": "s", "userId": "user_1"}},
		{"platform_external_identity_bind", map[string]any{"providerName": "corp", "subject": "s", "userId": "bad id!"}},
		{"catalog_template_get", map[string]any{"templateId": ""}},
		{"catalog_template_reset_builtin", map[string]any{"templateId": ""}},
		{"catalog_template_update", map[string]any{"templateId": "cov-tpl", "specText": "", "expectedRevision": 1}},
		{"build_config_save", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a", "expectedRevision": 0, "config": map[string]any{"dockerfile": "Dockerfile", "context": "."}}},
		{"build_create", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "sourceSnapshotId": "src_1", "configRevision": 1, "expectedPolicyRevision": 1, "idempotencyKey": ""}},
		{"build_retry", map[string]any{"buildId": "bad id!", "input": map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "sourceSnapshotId": "src_1", "configRevision": 1, "expectedPolicyRevision": 1, "idempotencyKey": "rk1"}}},
		{"build_retry", map[string]any{"buildId": "bld_1", "input": map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "sourceSnapshotId": "src_1", "configRevision": 1, "expectedPolicyRevision": 1, "idempotencyKey": ""}}},
	}
	for _, tc := range badCases {
		t.Run("invalid/"+tc.tool, func(t *testing.T) {
			res := call(t, session, tc.tool, tc.args)
			if !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
				t.Fatalf("%s invalid args expected INVALID_ARGUMENT, got %s", tc.tool, contentJSON(t, res))
			}
		})
	}
	// Exercise validateBase edge cases and MCP HTTP error guards.
	if _, err := validateBase("http://public.example", false); err == nil {
		t.Fatal("non-loopback HTTP base URL must be rejected")
	}
	if _, err := validateBase("https://public.example/subpath", false); err == nil {
		t.Fatal("base URL with subpath must be rejected")
	}
	if base, err := validateBase("http://127.0.0.1:8080", true); err != nil || base != "http://127.0.0.1:8080" {
		t.Fatalf("loopback HTTP base URL = (%q, %v)", base, err)
	}
	if res := call(t, session, "runtime_config_get", map[string]any{"workspaceId": "bad id!", "applicationId": "app_a"}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("runtime_config_get invalid args = %s", contentJSON(t, res))
	}
	if res := call(t, session, "runtime_config_compare", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "baseRevision": 0, "targetRevision": 1}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("runtime_config_compare invalid args = %s", contentJSON(t, res))
	}
	if res := call(t, session, "runtime_config_restore", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "sourceRevision": 0, "expectedRevision": 1, "idempotencyKey": "k"}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("runtime_config_restore invalid args = %s", contentJSON(t, res))
	}
	// Exercise buildInput.valid autoDeploy & ExpectedRuntimeGeneration branches and safeArtifact non-nil path.
	gen := int64(2)
	if (buildInput{appTarget: appTarget{"ws_a", "app_a"}, SourceSnapshotID: "src_1", ConfigRevision: 1, ExpectedPolicyRevision: 1, AutoDeploy: true, RuntimeConfigRevision: 2, ExpectedRuntimeGeneration: &gen}).valid(false) != true {
		t.Fatal("valid autoDeploy buildInput unexpectedly rejected")
	}
	if (buildInput{appTarget: appTarget{"ws_a", "app_a"}, SourceSnapshotID: "src_1", ConfigRevision: 1, ExpectedPolicyRevision: 1, AutoDeploy: false, ExpectedRuntimeGeneration: &gen}).valid(false) != false {
		t.Fatal("ExpectedRuntimeGeneration without autoDeploy must be rejected")
	}
	if (buildInput{appTarget: appTarget{"ws_a", "app_a"}, SourceSnapshotID: "src_1", ConfigRevision: 1, ExpectedPolicyRevision: 1, AutoDeploy: false, RuntimeConfigRevision: 1}).valid(false) != false {
		t.Fatal("RuntimeConfigRevision without autoDeploy must be rejected")
	}
	if art := safeArtifact(&build.Artifact{ID: "art_1", Repository: "repo", Digest: "sha256:abc", Platform: "linux/amd64", State: "VERIFIED"}); art == nil || art.ID != "art_1" {
		t.Fatalf("safeArtifact = %+v", art)
	}
	if validateArtifactOrImage("", "", "") {
		t.Fatal("validateArtifactOrImage must reject empty artifact and image")
	}
	if validateArtifactOrImage("art_1", "img:1", "") {
		t.Fatal("validateArtifactOrImage must reject both artifact and image")
	}
	if validateArtifactOrImage("", "", "reg_1") {
		t.Fatal("validateArtifactOrImage must reject registry without image")
	}
	if !validateArtifactOrImage("", "nginx:1.27", "reg_1") {
		t.Fatal("validateArtifactOrImage must accept image with valid registry")
	}
	if _, ok := parseOptionalTime("2026-12-27T01:02:03.456Z"); !ok {
		t.Fatal("expected fractional RFC3339 timestamp to parse")
	}
}

func TestMCPBackupToolsCoverage(t *testing.T) {
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{41}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	catSvc := catalogdomain.NewService(db, access)
	if err := catSvc.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	backupSvc, err := backupdomain.NewService(backupdomain.Config{
		DB:             db,
		Access:         access,
		Catalog:        catSvc,
		RuntimeConfigs: cfgSvc,
		Store:          testkit.NewMemoryObjectStore(),
		Box:            box,
	})
	if err != nil {
		t.Fatal(err)
	}

	user := &model.User{ID: "801", Username: "bk-admin", PasswordHash: "hash", InstanceAdmin: true}
	token := &model.AccessToken{ID: "811", UserID: user.ID, Name: "bk-pat", TokenHash: strings.Repeat("e", 64), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)}
	ws := &model.Workspace{ID: "821", Name: "BK Space", Slug: "bk-space"}
	app := &model.Application{ID: "831", WorkspaceID: ws.ID, Name: "bk-app", DeployMode: model.DeployModeSource}
	for _, row := range []any{user, token, ws, app} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	const baseURL = "https://mcp-bk.example"
	const resource = baseURL + ResourcePath
	patAuth := func(_ context.Context, tok, res string) (authorization.Principal, error) {
		if tok != "ym_pat_bk" || res != resource {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		return authorization.Principal{UserID: user.ID, AuthVersion: 1, InstanceAdmin: true, TokenID: token.ID, Scopes: authscope.AllBusinessScopes(), Audience: resource}, nil
	}
	h, err := NewHTTPHandler(Config{PublicBaseURL: baseURL, AuthenticatePAT: patAuth}, Services{
		Backups: backupSvc,
		Catalog: catSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	session := connectClient(t, ts.URL+ResourcePath, "ym_pat_bk")

	// Invalid-argument paths across all 6 backup tools.
	invalid := []struct {
		tool string
		args map[string]any
	}{
		{"backup_policy_get", map[string]any{"workspaceId": "bad id!", "applicationId": app.ID, "deploymentId": "1"}},
		{"backup_policy_save", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "1", "enabled": true, "cronExpr": "", "retentionCount": 0}},
		{"backup_create", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "bad id!"}},
		{"backup_list", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "1", "limit": 999}},
		{"backup_delete", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "1", "backupId": "bad id!"}},
		{"backup_restore", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "1", "backupId": "1", "confirmation": ""}},
		{"backup_restore_list", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "1", "limit": 999}},
	}
	for _, tc := range invalid {
		res := call(t, session, tc.tool, tc.args)
		if !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
			t.Fatalf("%s invalid args expected INVALID_ARGUMENT, got %s", tc.tool, contentJSON(t, res))
		}
	}

	// Real-service calls against an unsupported SOURCE app cleanly surface domain errors.
	getPol := call(t, session, "backup_policy_get", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "999"})
	if getPol.IsError {
		// Depending on deployment lookup, either supported=false or NOT_FOUND is valid.
		if !strings.Contains(contentJSON(t, getPol), "NOT_FOUND") {
			t.Fatalf("unexpected backup_policy_get error: %s", contentJSON(t, getPol))
		}
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"backup_policy_save", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "999", "enabled": true, "cronExpr": "0 3 * * *", "retentionCount": 7, "expectedRevision": 0}},
		{"backup_create", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "999"}},
		{"backup_list", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "999"}},
		{"backup_delete", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "999", "backupId": "888"}},
		{"backup_restore", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "999", "backupId": "888", "confirmation": "bk-app"}},
		{"backup_restore_list", map[string]any{"workspaceId": ws.ID, "applicationId": app.ID, "deploymentId": "999"}},
	} {
		res := call(t, session, tc.tool, tc.args)
		if !res.IsError {
			t.Fatalf("%s expected domain error on missing/unsupported deployment, got %s", tc.tool, contentJSON(t, res))
		}
	}
}

func (f *fakeDeployments) TriggerCronJob(context.Context, authorization.Principal, string, string, string, string, string) (deployment.Operation, error) {
	return deployment.Operation{}, nil
}
func (f *fakeInventory) DeleteRegistry(context.Context, authorization.Principal, string, int64) error {
	return nil
}
func (f *fakeInventory) QueryClusterNodeMetrics(context.Context, authorization.Principal, victoria.NodeMetricStore, string, string, string) ([]victoria.NodeMetricSample, error) {
	return nil, nil
}

type fakeStorageTargets struct{}

func (*fakeStorageTargets) List(context.Context, authorization.Principal) ([]storage.Target, error) {
	return []storage.Target{{ID: "12", AccessKeyHint: "...1234"}}, nil
}
func (*fakeStorageTargets) Get(context.Context, authorization.Principal, string) (storage.Target, error) {
	return storage.Target{ID: "12"}, nil
}
func (*fakeStorageTargets) Create(context.Context, authorization.Principal, storage.CreateInput) (storage.Target, error) {
	return storage.Target{ID: "12"}, nil
}
func (*fakeStorageTargets) Update(context.Context, authorization.Principal, string, storage.UpdateInput) (storage.Target, error) {
	return storage.Target{ID: "12"}, nil
}
func (*fakeStorageTargets) Delete(context.Context, authorization.Principal, string, int64) error {
	return nil
}
func (*fakeStorageTargets) Test(context.Context, authorization.Principal, storage.TestInput) (storage.TestResult, error) {
	return storage.TestResult{OK: true}, nil
}

type fakeSharedVariables struct{ inputs chan sharedvar.UpsertInput }

func (*fakeSharedVariables) List(context.Context, authorization.Principal, string, string, string) ([]sharedvar.VariableView, error) {
	return []sharedvar.VariableView{{Sensitive: true, Value: "secret-value"}}, nil
}
func (f *fakeSharedVariables) Upsert(_ context.Context, _ authorization.Principal, in sharedvar.UpsertInput) (sharedvar.VariableView, error) {
	if f.inputs != nil {
		f.inputs <- in
	}
	return sharedvar.VariableView{Sensitive: true, Value: "secret-value"}, nil
}
func (*fakeSharedVariables) Delete(context.Context, authorization.Principal, string, string, string, int64) error {
	return nil
}
func (*fakeSharedVariables) PreviewResolvedVariables(context.Context, authorization.Principal, string, string, string, string) (sharedvar.PreviewView, error) {
	return sharedvar.PreviewView{Items: []sharedvar.PreviewItem{{Sensitive: true, PlainValue: "secret-value"}}}, nil
}

func TestNewMCPToolsAndMasking(t *testing.T) {
	auth := func(_ context.Context, _, audience string) (authorization.Principal, error) {
		return authorization.Principal{UserID: "101", AuthVersion: 1, InstanceAdmin: true, TokenID: "9001", Scopes: authscope.AllBusinessScopes(), Audience: audience}, nil
	}
	handler, err := NewHTTPHandler(Config{PublicBaseURL: "https://public.example", AuthenticatePAT: auth}, Services{StorageTargets: &fakeStorageTargets{}, SharedVariables: &fakeSharedVariables{}, Inventory: &fakeInventory{}, Deployments: &fakeDeployments{}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	session := connectClient(t, ts.URL+ResourcePath, "ym_pat_test")
	cases := []struct {
		name string
		args map[string]any
	}{
		{"storage_target_list", map[string]any{}}, {"storage_target_get", map[string]any{"storageTargetId": "12"}},
		{"storage_target_create", map[string]any{"name": "a", "provider": "S3", "endpoint": "https://example.com", "bucket": "b", "accessKey": "secret-value", "secretKey": "secret-value"}},
		{"storage_target_update", map[string]any{"storageTargetId": "12", "name": "a", "endpoint": "https://example.com", "bucket": "b", "status": "ACTIVE", "expectedRevision": 1, "secretKey": "secret-value"}},
		{"storage_target_delete", map[string]any{"storageTargetId": "12", "expectedRevision": 1}}, {"storage_target_test", map[string]any{"storageTargetId": "12"}},
		{"shared_variable_list", map[string]any{"scopeType": "INSTANCE"}}, {"shared_variable_upsert", map[string]any{"scopeType": "INSTANCE", "name": "A", "sensitive": true, "value": "secret-value"}},
		{"shared_variable_delete", map[string]any{"scopeType": "INSTANCE", "variableId": "12", "expectedRevision": 1}}, {"shared_variable_preview", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a"}},
		{"platform_registry_delete", map[string]any{"registryId": "12", "expectedRevision": 1}}, {"deployment_cron_trigger", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "idempotencyKey": "abc"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := call(t, session, tc.name, tc.args)
			body := contentJSON(t, res)
			if res.IsError || strings.Contains(body, "secret-value") {
				t.Fatalf("unexpected response: %s", body)
			}
		})
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{{"storage_target_get", map[string]any{"storageTargetId": "!"}}, {"shared_variable_delete", map[string]any{"scopeType": "INSTANCE", "variableId": "12", "expectedRevision": 0}}, {"platform_cluster_node_metrics", map[string]any{"clusterId": "12"}}} {
		if res := call(t, session, tc.name, tc.args); !res.IsError {
			t.Errorf("%s should fail", tc.name)
		}
	}
}

func TestMCPSharedVariableSensitivityPresence(t *testing.T) {
	auth := func(_ context.Context, _, audience string) (authorization.Principal, error) {
		return authorization.Principal{UserID: "101", AuthVersion: 1, InstanceAdmin: true, TokenID: "9001", Scopes: authscope.AllBusinessScopes(), Audience: audience}, nil
	}
	fake := &fakeSharedVariables{inputs: make(chan sharedvar.UpsertInput, 3)}
	handler, err := NewHTTPHandler(Config{PublicBaseURL: "https://public.example", AuthenticatePAT: auth}, Services{SharedVariables: fake})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	session := connectClient(t, ts.URL+ResourcePath, "ym_pat_test")
	for _, tc := range []struct {
		args                map[string]any
		preserve, sensitive bool
		value               *string
	}{
		{map[string]any{"scopeType": "INSTANCE", "name": "A"}, true, false, nil},
		{map[string]any{"scopeType": "INSTANCE", "name": "A", "sensitive": false}, false, false, nil},
		{map[string]any{"scopeType": "INSTANCE", "name": "A", "sensitive": false, "value": ""}, false, false, new(string)},
	} {
		if res := call(t, session, "shared_variable_upsert", tc.args); res.IsError {
			t.Fatalf("tool error: %s", contentJSON(t, res))
		}
		in := <-fake.inputs
		if in.PreserveSensitivity != tc.preserve || in.Sensitive != tc.sensitive || (in.Value == nil) != (tc.value == nil) {
			t.Fatalf("wrong input: %#v", in)
		}
	}
}

type metricsInventory struct{ *fakeInventory }

func (f *metricsInventory) QueryClusterNodeMetrics(ctx context.Context, _ authorization.Principal, store victoria.NodeMetricStore, cluster, machine, window string) ([]victoria.NodeMetricSample, error) {
	return store.QueryNodeMetrics(ctx, victoria.NodeMetricQuery{ClusterID: cluster, MachineName: machine})
}

func TestMCPBoundaryGuardsAndOptions(t *testing.T) {
	auth := func(_ context.Context, _, audience string) (authorization.Principal, error) {
		return authorization.Principal{UserID: "101", AuthVersion: 1, InstanceAdmin: true, TokenID: "9001", Scopes: authscope.AllBusinessScopes(), Audience: audience}, nil
	}
	store := victoria.NewMemoryStore(10)
	if err := store.WriteNodeMetric(context.Background(), victoria.NodeMetricSample{ClusterID: "12", MachineUID: "node-uid", MachineName: "node-one", SampledAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	db := testkit.OpenDatabase(t)
	for _, row := range []any{&model.User{ID: "101", Username: "boundary-root", PasswordHash: "hash", InstanceAdmin: true}, &model.AccessToken{ID: "9001", UserID: "101", Name: "boundary", TokenHash: strings.Repeat("f", 64), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)}, &model.Workspace{ID: "201", Name: "Boundary", Slug: "boundary"}, &model.Application{ID: "301", WorkspaceID: "201", Name: "database", DeployMode: "TEMPLATE", TemplateID: "postgres"}} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	catalog := catalogdomain.NewService(db, access)
	if err := catalog.SeedBuiltins(context.Background()); err != nil {
		t.Fatal(err)
	}
	inventoryService := inventory.NewService(db, access, box)
	principal := authorization.Principal{UserID: "101", AuthVersion: 1}
	cluster, err := inventoryService.CreateCluster(context.Background(), principal, inventory.ClusterInput{Name: "cluster", WorkerID: "worker", Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := inventoryService.CreateRegistry(context.Background(), principal, inventory.RegistryInput{Name: "registry", URL: "https://registry.example.com", RepositoryPrefix: "tenant", Username: "robot", Password: "password"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = inventoryService.CreateEnvironment(context.Background(), principal, inventory.CreateEnvironmentInput{Slug: "prod", Name: "prod", ClusterIDs: []string{cluster.ID}, DefaultClusterID: cluster.ID, BuildClusterID: cluster.ID, RegistryID: registry.ID, BaseDomain: "apps.example.com", ResourceDefault: inventory.Resources{CPUMillis: 100, MemoryMiB: 128}, ResourceLimits: inventory.Resources{CPUMillis: 2000, MemoryMiB: 2048}, IsDefault: true})
	if err != nil {
		t.Fatal(err)
	}
	testkit.SeedDeployments(t, db)
	dep := testkit.DeploymentID(t, db, "301", "", "default")
	testkit.SeedServingDatabase(t, db, dep)
	if err := db.Exec(`INSERT INTO storage_targets (id,name,provider,endpoint,bucket,encrypted_credentials,encryption_mode,status) VALUES (?,?,?,?,?,?,?,?)`, "401", "external", "S3", "https://s3.example.com", "bucket-one", "ENC(v1."+strings.Repeat("A", 40)+")", "OPTIONAL", "ACTIVE").Error; err != nil {
		t.Fatal(err)
	}
	configService := runtimeconfigdomain.NewService(db, access, box)
	backups, err := backupdomain.NewService(backupdomain.Config{DB: db, Access: access, Catalog: catalog, RuntimeConfigs: configService, Store: testkit.NewMemoryObjectStore(), Box: box})
	if err != nil {
		t.Fatal(err)
	}
	configs := &fakeConfig{}
	handler, err := NewHTTPHandler(Config{PublicBaseURL: "https://public.example", AuthenticatePAT: auth}, Services{Inventory: &metricsInventory{&fakeInventory{}}, NodeMetrics: store, RuntimeConfigs: configs, Backups: backups})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	session := connectClient(t, ts.URL+ResourcePath, "ym_pat_test")
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if strings.HasPrefix(tool.Name, "storage_target_") || strings.HasPrefix(tool.Name, "shared_variable_") || tool.Name == "deployment_cron_trigger" {
			t.Errorf("unexpected tool %s", tool.Name)
		}
	}
	policy := call(t, session, "backup_policy_save", map[string]any{"workspaceId": "201", "applicationId": "301", "deploymentId": dep, "enabled": false, "cronExpr": "0 2 * * *", "retentionCount": 1, "storageTargetId": "401", "encryptBackups": true})
	if policy.IsError {
		t.Fatalf("policy: %s", contentJSON(t, policy))
	}
	created := call(t, session, "backup_create", map[string]any{"workspaceId": "201", "applicationId": "301", "deploymentId": dep, "storageTargetId": "401", "encryptBackups": true})
	if created.IsError {
		t.Fatalf("backup: %s", contentJSON(t, created))
	}
	for _, table := range []string{"database_backup_policies", "database_backups"} {
		var row struct {
			StorageTargetID string
			EncryptBackups  bool
			IsEncrypted     bool
		}
		if err := db.Table(table).Select("*").Take(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.StorageTargetID != "401" || (table == "database_backup_policies" && !row.EncryptBackups) || (table == "database_backups" && !row.IsEncrypted) {
			t.Fatalf("%s options: %+v", table, row)
		}
	}
	result := call(t, session, "platform_cluster_node_metrics", map[string]any{"clusterId": "12"})
	if result.IsError || !strings.Contains(contentJSON(t, result), "node-one") {
		t.Fatalf("metrics: %s", contentJSON(t, result))
	}
	result = call(t, session, "platform_cluster_node_metrics", map[string]any{"clusterId": "bad id!"})
	if !result.IsError || !strings.Contains(contentJSON(t, result), "INVALID_ARGUMENT") {
		t.Fatalf("invalid metrics: %s", contentJSON(t, result))
	}
	cfg := runtimeconfig.DefaultInput()
	cfg.Type = "CRONJOB"
	cfg.Cron = &runtimeconfig.CronSchedule{Schedule: "*/5 * * * *"}
	cfg.IdempotencyKey = "cron-test"
	result = call(t, session, "runtime_config_save", map[string]any{"workspaceId": "ws_a", "applicationId": "app_a", "config": cfg})
	if result.IsError {
		t.Fatalf("cron save: %s", contentJSON(t, result))
	}
	saved := configs.saved["env_prod::cron-test"]
	if saved.Type != "CRONJOB" || saved.Cron == nil || saved.Cron.Schedule != "*/5 * * * *" {
		t.Fatalf("cron not forwarded: %+v", saved)
	}
}
