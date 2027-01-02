package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

type stubHookDeployments struct {
	Deployments
	target deployment.HookLogTarget
	err    error
}

func (s *stubHookDeployments) ResolveDeploymentHookLogTarget(_ context.Context, _ authorization.Principal, _, _, _ string) (deployment.HookLogTarget, error) {
	return s.target, s.err
}

type stubHookLogReader struct {
	RuntimeLogReader
	resp *platformv1.WorkerRuntimeLogResponse
	err  error
}

func (s *stubHookLogReader) ReadRuntimeLogs(_ context.Context, _ string, _ *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error) {
	return s.resp, s.err
}

func callHookLogsTool(t *testing.T, s scope, args map[string]any) (*sdk.CallToolResult, error) {
	t.Helper()
	server := sdk.NewServer(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	server.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			ctx = withPrincipal(ctx, authorization.Principal{
				UserID: "101", AuthVersion: 1, TokenID: "tok-test", Scopes: authscope.AllBusinessScopes(),
			})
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
		Name:      "deployment_hook_logs",
		Arguments: args,
	})
}

func TestSafeDeploymentIncludesHookFields(t *testing.T) {
	view := safeDeployment(deployment.Result{
		Operation: deployment.Operation{
			ID:          "9020",
			HookState:   deployment.HookStateSucceeded,
			HookJobUID:  "job-uid-99",
			HookJobName: "yh-0123",
		},
	})
	if view.HookState != deployment.HookStateSucceeded || view.HookJobUID != "job-uid-99" || view.HookJobName != "yh-0123" {
		t.Fatalf("safeDeployment omitted hook fields: %+v", view)
	}
}

func TestMCPDeploymentHookLogsTool(t *testing.T) {
	baseTarget := deployment.HookLogTarget{
		WorkspaceID: "201", ApplicationID: "301", OperationID: "9020",
		HookState: deployment.HookStateSucceeded, HookJobUID: "job-uid-99", HookJobName: "yh-0123",
		ClusterID: "1", Namespace: "prod-ws", DeploymentName: "default",
	}
	args := map[string]any{"workspaceId": "201", "applicationId": "301", "operationId": "9020", "tailLines": 50}

	// Success with verified proof and truncation flag.
	deps := &stubHookDeployments{target: baseTarget}
	logs := &stubHookLogReader{resp: &platformv1.WorkerRuntimeLogResponse{
		Content:             []byte("ok\n"),
		Truncated:           true,
		PodName:             "yh-0123-pod",
		PodUid:              "pod-1",
		Container:           "app",
		VerifiedOperationId: 9020,
		VerifiedHookJobUid:  "job-uid-99",
	}}
	res, err := callHookLogsTool(t, scope{services: Services{Deployments: deps, RuntimeLogs: logs}}, args)
	if err != nil || res.IsError {
		t.Fatalf("expected success, got res=%+v err=%v", res, err)
	}
	text := res.Content[0].(*sdk.TextContent).Text
	var view deploymentHookLogsView
	if err := json.Unmarshal([]byte(text), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Available || !view.Truncated || view.Content != "ok\n" || view.JobName != "yh-0123" {
		t.Fatalf("unexpected view: %+v", view)
	}

	// Legacy worker missing proof MUST fail closed without returning content.
	logs.resp = &platformv1.WorkerRuntimeLogResponse{Content: []byte("APP_SECRET"), PodName: "app-0"}
	res, err = callHookLogsTool(t, scope{services: Services{Deployments: deps, RuntimeLogs: logs}}, args)
	if err != nil || !res.IsError {
		t.Fatalf("missing proof must error, got res=%+v err=%v", res, err)
	}
	if txt := res.Content[0].(*sdk.TextContent).Text; strings.Contains(txt, "APP_SECRET") {
		t.Fatalf("missing proof leaked content: %s", txt)
	}

	// Cleaned-up Job returns available=false cleanly.
	logs.resp = &platformv1.WorkerRuntimeLogResponse{ErrorCode: "NOT_FOUND"}
	res, err = callHookLogsTool(t, scope{services: Services{Deployments: deps, RuntimeLogs: logs}}, args)
	if err != nil || res.IsError {
		t.Fatalf("NOT_FOUND should return available=false cleanly, got %+v err=%v", res, err)
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*sdk.TextContent).Text), &view); err != nil || view.Available || view.UnavailableReason == "" {
		t.Fatalf("expected unavailable view, got %+v err=%v", view, err)
	}

	// Empty hook (no hook ran on operation) returns available=false without calling worker.
	deps.target = deployment.HookLogTarget{WorkspaceID: "201", ApplicationID: "301", OperationID: "9020"}
	res, err = callHookLogsTool(t, scope{services: Services{Deployments: deps, RuntimeLogs: logs}}, args)
	if err != nil || res.IsError {
		t.Fatalf("no-hook should return available=false cleanly, got %+v err=%v", res, err)
	}

	// Invalid operation ID (non-numeric, overflow, zero) propagates as MCP tool error.
	deps.err = authorization.ErrInvalid
	for _, badOp := range []string{"not-a-number", "999999999999999999999999", "0"} {
		badArgs := map[string]any{"workspaceId": "201", "applicationId": "301", "operationId": badOp, "tailLines": 50}
		res, err = callHookLogsTool(t, scope{services: Services{Deployments: deps, RuntimeLogs: logs}}, badArgs)
		if err != nil || !res.IsError {
			t.Fatalf("invalid operationId %q must return tool error, got %+v err=%v", badOp, res, err)
		}
	}
	// Permission denied propagates as MCP tool error.
	deps.err = authorization.ErrDenied
	res, err = callHookLogsTool(t, scope{services: Services{Deployments: deps, RuntimeLogs: logs}}, args)
	if err != nil || !res.IsError {
		t.Fatalf("denied error must return tool error, got %+v err=%v", res, err)
	}
}
