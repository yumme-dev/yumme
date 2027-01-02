package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	runtimeconfigdomain "github.com/yumme-dev/yumme/internal/domains/runtimeconfig"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

func callDeploymentToolWithPrincipal(t *testing.T, s scope, principal authorization.Principal, toolName string, args map[string]any) (*sdk.CallToolResult, error) {
	t.Helper()
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			ctx = withPrincipal(ctx, principal)
			return next(ctx, method, req)
		}
	})
	registerDeploymentTools(server, s)
	client := sdk.NewClient(&sdk.Implementation{Name: "test-client", Version: "1"}, nil)
	serverTransport, clientTransport := sdk.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cs.Close() }()
	return cs.CallTool(ctx, &sdk.CallToolParams{
		Name:      toolName,
		Arguments: args,
	})
}

func TestMCPDeploymentGetRealServiceErrorCodes(t *testing.T) {
	db := testkit.OpenDatabase(t)
	for _, row := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.AccessToken{ID: "601", UserID: "101", Name: "get-test", TokenHash: strings.Repeat("b", 64), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)},
		&model.Workspace{ID: "201", Name: "Alpha", Slug: "alpha"},
		&model.Application{ID: "301", WorkspaceID: "201", Name: "web", DeployMode: "IMAGE"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec(`INSERT INTO registries (id, name, url, repository_prefix, status) VALUES (401, 'reg', 'https://registry.example.com', 'apps', 'ACTIVE')`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO environments (id, slug, name, registry_id, is_default) VALUES (501, 'prod', 'Prod', 401, true)`).Error; err != nil {
		t.Fatal(err)
	}
	// Seed a real release and deployment operation so the happy path is verified end-to-end.
	if err := db.Exec(`
		INSERT INTO application_releases (id, workspace_id, application_id, environment_id, deployment_id, deployment_name, runtime_config_revision, image_ref, platform, placement_snapshot, domains, source, replicas, auto_recovery_enabled)
		VALUES (701, 201, 301, 501, 1, 'default', 1, 'nginx:1.27', 'linux/amd64', '{"cluster_id":"1","worker_id":"w1","cluster_uid":"u1","policy_revision":1,"runtime_type":"HTTP","default_domain":"web.example.com"}'::jsonb, '["web.example.com"]'::jsonb, 'DEPLOY', 1, false)
	`).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`
		INSERT INTO deployment_operations (id, workspace_id, application_id, environment_id, deployment_id, deployment_name, release_id, generation, action, state)
		VALUES (801, 201, 301, 501, 1, 'default', 701, 1, 'DEPLOY', 'SUCCEEDED')
	`).Error; err != nil {
		t.Fatal(err)
	}

	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	cfgSvc := runtimeconfigdomain.NewService(db, access, box)
	buildSvc := build.NewService(db, access, cfgSvc)
	deploySvc := deployment.NewService(db, access, cfgSvc, buildSvc, noopHookDeployVerifier{})
	principal := authorization.Principal{
		UserID: "101", AuthVersion: 1, TokenID: "601", Scopes: authscope.AllBusinessScopes(),
	}

	for _, tc := range []struct {
		operationID string
		wantCode    string
	}{
		{"abc", "INVALID_ARGUMENT"},
		{"999999999999999999999999", "INVALID_ARGUMENT"},
		{"0", "INVALID_ARGUMENT"},
		{"-1", "INVALID_ARGUMENT"},
		{"01", "INVALID_ARGUMENT"},
		{"999999", "NOT_FOUND"},
	} {
		res, err := callDeploymentToolWithPrincipal(t, scope{services: Services{Deployments: deploySvc}}, principal, "deployment_get", map[string]any{
			"workspaceId": "201", "applicationId": "301", "operationId": tc.operationID,
		})
		if err != nil || !res.IsError {
			t.Fatalf("operationId=%q: expected tool error, got res=%+v err=%v", tc.operationID, res, err)
		}
		var payload struct {
			Code string `json:"code"`
		}
		raw := res.Content[0].(*sdk.TextContent).Text
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("operationId=%q: invalid error JSON %q: %v", tc.operationID, raw, err)
		}
		if payload.Code != tc.wantCode {
			t.Fatalf("operationId=%q: top-level error code = %q, want %q (raw=%s)", tc.operationID, payload.Code, tc.wantCode, raw)
		}
	}

	// Valid existing operation ID succeeds cleanly.
	res, err := callDeploymentToolWithPrincipal(t, scope{services: Services{Deployments: deploySvc}}, principal, "deployment_get", map[string]any{
		"workspaceId": "201", "applicationId": "301", "operationId": "801",
	})
	if err != nil || res.IsError {
		t.Fatalf("valid operationId=801: expected success, got res=%+v err=%v", res, err)
	}
	var view deploymentView
	if err := json.Unmarshal([]byte(res.Content[0].(*sdk.TextContent).Text), &view); err != nil {
		t.Fatalf("valid operationId=801: unmarshal view: %v", err)
	}
	if view.OperationID != "801" || view.Release.ID != "701" || view.EnvironmentSlug != "prod" {
		t.Fatalf("valid operationId=801: unexpected view %+v", view)
	}
}
