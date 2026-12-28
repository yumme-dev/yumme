package clientcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
)

type testWorkspace struct {
	platformv1connect.UnimplementedWorkspaceServiceHandler
}

func (testWorkspace) ListWorkspaces(_ context.Context, r *connect.Request[platformv1.ListWorkspacesRequest]) (*connect.Response[platformv1.ListWorkspacesResponse], error) {
	if r.Header().Get("Authorization") != "Bearer sample-secret" || r.Header().Get("Cookie") != "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("bad auth"))
	}
	return connect.NewResponse(&platformv1.ListWorkspacesResponse{Workspaces: []*platformv1.Workspace{{Id: "w1", Name: "space"}}}), nil
}
func runCLI(ctx context.Context, dir, server string, args ...string) (string, string, error) {
	cmd := Command()
	var out, errout bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errout)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs(append([]string{"--config-dir", dir, "--server", server, "--allow-local-http"}, args...))
	err := cmd.ExecuteContext(ctx)
	return out.String(), errout.String(), err
}

// testMemberWorkspace verifies the direct membership commands against the
// regenerated AddWorkspaceMember RPC (invitation flow replacement).
type testMemberWorkspace struct {
	platformv1connect.UnimplementedWorkspaceServiceHandler
}

func (testMemberWorkspace) AddWorkspaceMember(_ context.Context, r *connect.Request[platformv1.AddWorkspaceMemberRequest]) (*connect.Response[platformv1.AddWorkspaceMemberResponse], error) {
	if r.Msg.WorkspaceId != "w1" || r.Msg.Username != "alice" || r.Msg.Role != "admin" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unexpected request"))
	}
	member := &platformv1.WorkspaceMember{UserId: "u9", Username: r.Msg.Username, Role: r.Msg.Role}
	return connect.NewResponse(&platformv1.AddWorkspaceMemberResponse{Member: member}), nil
}

func (testMemberWorkspace) ListWorkspaceMembers(_ context.Context, _ *connect.Request[platformv1.ListWorkspaceMembersRequest]) (*connect.Response[platformv1.ListWorkspaceMembersResponse], error) {
	member := &platformv1.WorkspaceMember{UserId: "u9", Username: "alice", Role: "admin"}
	return connect.NewResponse(&platformv1.ListWorkspaceMembersResponse{Members: []*platformv1.WorkspaceMember{member}}), nil
}

// testing.TempDir 的子目录受 umask 影响可能为 0755，配置目录须由客户端以 0700 创建。
func configDir(t *testing.T) string { t.Helper(); return filepath.Join(t.TempDir(), "config") }

// The member commands call the direct membership RPC with the profile's
// default workspace and print the returned member view.
func TestWorkspaceMemberCommands(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "sample-secret")
	t.Setenv("YUMME_WORKSPACE", "w1")
	path, h := platformv1connect.NewWorkspaceServiceHandler(testMemberWorkspace{})
	mux := http.NewServeMux()
	mux.Handle("/api"+path, http.StripPrefix("/api", h))
	server := httptest.NewServer(mux)
	defer server.Close()
	out, _, err := runCLI(context.Background(), configDir(t), server.URL, "workspace", "member", "add", "alice", "--role", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"username":"alice"`) || !strings.Contains(out, `"role":"admin"`) {
		t.Fatalf("unexpected add output: %s", out)
	}
	out, _, err = runCLI(context.Background(), configDir(t), server.URL, "workspace", "member", "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"alice"`) {
		t.Fatalf("unexpected list output: %s", out)
	}
}
func TestWorkspaceConnectAndTokenIsolation(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "sample-secret")
	path, h := platformv1connect.NewWorkspaceServiceHandler(testWorkspace{})
	mux := http.NewServeMux()
	mux.Handle("/api"+path, http.StripPrefix("/api", h))
	server := httptest.NewServer(mux)
	defer server.Close()
	out, diagnostics, err := runCLI(context.Background(), configDir(t), server.URL, "workspace", "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `"id":"w1"`) || strings.Contains(out, "sample-secret") || strings.Contains(diagnostics, "sample-secret") {
		t.Fatalf("unexpected output: %s %s", out, diagnostics)
	}
}
func TestConfigPermissionsLinksAndOrigin(t *testing.T) {
	dir := configDir(t)
	s := configStore{dir: dir}
	if err := s.update("main", func(p *profile) error { p.Server = "https://example.test"; p.Token = "private"; return nil }); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "main.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("profile mode %v %v", info, err)
	}
	if _, err = s.read("../bad"); err == nil {
		t.Fatal("traversal accepted")
	}
	if err = os.Chmod(filepath.Join(dir, "main.json"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = s.read("main"); err == nil {
		t.Fatal("world-readable accepted")
	}
	if err = os.Chmod(filepath.Join(dir, "main.json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("main.json", filepath.Join(dir, "sym.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = s.read("sym"); err == nil {
		t.Fatal("symlink accepted")
	}
	if err = os.Link(filepath.Join(dir, "main.json"), filepath.Join(dir, "hard.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = s.read("main"); err == nil {
		t.Fatal("hardlink accepted")
	}
	for _, raw := range []string{"http://example.com", "http://127.0.0.2", "https://user:pass@example.com", "https://example.com/path", "https://example.com?token=x"} {
		if _, err := validateServer(raw, true); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"http://127.0.0.1:8080", "http://[::1]:8080", "http://localhost:8080", "https://example.com"} {
		if _, err := validateServer(raw, true); err != nil {
			t.Errorf("rejected %q: %v", raw, err)
		}
	}
	for _, raw := range []string{"https://evil.test/transfer/a", "//evil.test/transfer/a", "/transfer/../evil", "/transfer/a?token=x", "/transfer/%2e%2e/evil"} {
		if _, err := transferURL("https://safe.test", raw); err == nil {
			t.Errorf("accepted transfer %q", raw)
		}
	}
}
func TestAtomicConcurrentProfileUpdates(t *testing.T) {
	s := configStore{dir: configDir(t)}
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.update("main", func(p *profile) error { p.Server = "https://example.test"; p.Workspace += "x"; return nil })
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	p, err := s.read("main")
	if err != nil || len(p.Workspace) != n {
		t.Fatalf("lost write: %q %v", p.Workspace, err)
	}
}

func TestOAuthPKCECallbackAndRotation(t *testing.T) {
	t.Run("default", func(t *testing.T) { testOAuthLogin(t, true, true) })
	t.Run("temporary", func(t *testing.T) { testOAuthLogin(t, false, false, "--no-offline") })
	t.Run("unchecked", func(t *testing.T) { testOAuthLogin(t, true, false) })
}

func testOAuthLogin(t *testing.T, requestOffline, grantOffline bool, flags ...string) {
	var base string
	var refreshes atomic.Int64
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	base = server.URL
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": base, "authorization_endpoint": base + "/oauth/authorize", "token_endpoint": base + "/oauth/token", "code_challenge_methods_supported": []string{"S256"}})
	})
	var challenge string
	mux.HandleFunc("/oauth/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		if r.Form.Get("resource") != base+"/api" || r.Form.Get("client_id") != "yumme-cli" {
			http.Error(w, "bad resource", 400)
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge || r.Form.Get("code") != "test-code" {
				http.Error(w, "pkce", 400)
				return
			}
			if !grantOffline {
				_, _ = io.WriteString(w, `{"access_token":"oauth-access","token_type":"Bearer","expires_in":900}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"oauth-access","token_type":"Bearer","expires_in":3600,"refresh_token":"oauth-refresh","offline_expires_at":"2030-01-01T00:00:00Z","scope":"workspace app offline_access"}`)
		case "refresh_token":
			refreshes.Add(1)
			if r.Form.Get("refresh_token") != "oauth-refresh" {
				http.Error(w, "reuse", 400)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"next-access","token_type":"Bearer","expires_in":3600,"refresh_token":"next-refresh"}`)
		default:
			http.Error(w, "grant", 400)
		}
	})
	var out, diagnostics bytes.Buffer
	cmd := Command()
	cmd.SetOut(&out)
	cmd.SetErr(&diagnostics)
	dir := configDir(t)
	cmd.SetArgs(append([]string{"--config-dir", dir, "--server", base, "--allow-local-http", "auth", "login", "--no-browser"}, flags...))
	// 使用线程安全的管道读取授权 URL，不并发访问 bytes.Buffer。
	reader, writer := io.Pipe()
	cmd.SetErr(writer)
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(context.Background()); _ = writer.Close() }()
	line := make(chan string, 1)
	go func() { b := make([]byte, 8192); n, _ := reader.Read(b); line <- string(b[:n]) }()
	var text string
	select {
	case text = <-line:
	case <-time.After(5 * time.Second):
		t.Fatal("missing authorize URL")
	}
	raw := strings.TrimSpace(strings.TrimPrefix(text, "请在浏览器打开授权地址："))
	authURL, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := authURL.Query()
	wantScope := "workspace app"
	if requestOffline {
		wantScope += " offline_access"
	}
	if q.Get("scope") != wantScope {
		t.Fatalf("scope %q", q.Get("scope"))
	}
	challenge = q.Get("code_challenge")
	if q.Get("code_challenge_method") != "S256" || q.Get("resource") != base+"/api" || q.Get("state") == "" {
		t.Fatalf("bad authorize URL: %s", raw)
	}
	callback, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		t.Fatal(err)
	}
	bad := callback.Query()
	bad.Set("state", "wrong")
	bad.Set("iss", base)
	bad.Set("code", "test-code")
	callback.RawQuery = bad.Encode()
	res, err := http.Get(callback.String())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 400 {
		t.Fatalf("csrf accepted %d", res.StatusCode)
	}
	bad.Set("state", q.Get("state"))
	bad.Set("iss", "https://evil.test")
	callback.RawQuery = bad.Encode()
	res, err = http.Get(callback.String())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 400 {
		t.Fatal("issuer accepted")
	}
	bad.Set("iss", base)
	callback.RawQuery = bad.Encode()
	res, err = http.Get(callback.String())
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "offline_expires_at") != grantOffline {
		t.Fatal("unexpected offline expiry")
	}
	if grantOffline && !strings.Contains(out.String(), `"scopes":["workspace","app","offline_access"]`) {
		t.Fatalf("expected scopes in login output, got %s", out.String())
	}
	if strings.Contains(out.String(), "oauth-access") || strings.Contains(out.String(), "oauth-refresh") {
		t.Fatal("token leaked")
	}
	s := configStore{dir: dir}
	err = s.update("default", func(p *profile) error { p.TokenExpiry = time.Now().Add(-time.Minute); return nil })
	if err != nil {
		t.Fatal(err)
	}
	app := &clientApp{store: s}
	if !grantOffline {
		_, err := app.refreshToken(context.Background(), "default", base)
		if err == nil || !strings.Contains(err.Error(), "OAUTH_EXPIRED") || refreshes.Load() != 0 || !strings.Contains(out.String(), `"offline":false`) {
			t.Fatal("temporary login should require a new authorization")
		}
		return
	}
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := app.refreshToken(context.Background(), "default", base)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if refreshes.Load() != 1 {
		t.Fatalf("refresh count %d", refreshes.Load())
	}
	p, err := s.read("default")
	if err != nil || p.Token != "next-access" || p.RefreshToken != "next-refresh" {
		t.Fatalf("bad rotation %v", err)
	}
}

// TestEnvFlagPropagationAndPromoteAndEnvList verifies --env propagation across
// runtime/deployment/observe/config commands, `yumme promote` flag and RPC
// wiring, and `yumme env list` / `yumme environments`.
func TestEnvFlagPropagationAndPromoteAndEnvList(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "test-env-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")

	var mu sync.Mutex
	seenEnv := map[string]string{}
	var promoteReq map[string]any
	var listEnvCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-env-token" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		name, body, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		mu.Lock()
		if env, ok := body["environmentId"].(string); ok {
			seenEnv[name] = env
		}
		mu.Unlock()
		switch name {
		case "ListEnvironments":
			listEnvCalls.Add(1)
			respond(`{"environments":[{"id":"env_prod","slug":"prod","name":"Production","isDefault":true},{"id":"env_stg","slug":"staging","name":"Staging"}]}`)
		case "GetRuntimeStatus":
			respond(`{"status":{"environmentId":"env_stg","environmentSlug":"staging","generation":"4","servingReleaseId":"rel_stg"}}`)
		case "GetRuntimeLogs":
			respond(`{"content":"bG9nLXN0Zwo=","podName":"app-default-0"}`)
		case "GetRuntimeMetrics":
			respond(`{"samples":[{"id":"met_stg","cpuNanoCores":"250"}]}`)
		case "GetRuntimeConfig":
			respond(`{"config":{"revision":"5","confirmed":true,"environmentId":"env_stg"}}`)
		case "SaveRuntimeConfig":
			respond(`{"config":{"revision":"6","confirmed":true,"environmentId":"env_stg"}}`)
		case "CompareRuntimeConfigs":
			respond(`{"changes":[{"field":"port","operation":"UPDATED"}]}`)
		case "RestoreRuntimeConfig":
			respond(`{"config":{"revision":"7","confirmed":true,"environmentId":"env_stg"}}`)
		case "ListDeployments":
			respond(`{"deployments":[{"release":{"id":"rel_stg","environmentSlug":"staging"},"operation":{"id":"op_stg","state":"SUCCEEDED"}}]}`)
		case "PreviewDeployment":
			respond(`{"imageRef":"ghcr.io/acme/demo:v1","platform":"linux/amd64"}`)
		case "CreateDeployment":
			respond(`{"deployment":{"release":{"id":"rel_stg","environmentSlug":"staging"},"operation":{"id":"op_create","state":"QUEUED"}}}`)
		case "RollbackDeployment":
			respond(`{"deployment":{"release":{"id":"rel_rb","environmentSlug":"staging"},"operation":{"id":"op_rb","state":"QUEUED"}}}`)
		case "ChangeRuntime":
			action, _ := body["action"].(string)
			mu.Lock()
			if env, ok := body["environmentId"].(string); ok {
				seenEnv["ChangeRuntime:"+action] = env
			}
			mu.Unlock()
			respond(`{"deployment":{"release":{"id":"rel_stg"},"operation":{"id":"op_chg","state":"QUEUED"}}}`)
		case "ResolveExecution":
			respond(`{"summary":{"policyRevision":"8","platform":"linux/amd64","ready":true,"environmentSlug":"staging"}}`)
		case "PromoteDeployment":
			mu.Lock()
			promoteReq = body
			mu.Unlock()
			respond(`{"release":{"id":"rel_prod_2","environmentId":"env_prod","environmentSlug":"prod","source":"PROMOTE"},"operation":{"id":"op_promote","environmentSlug":"prod","action":"DEPLOY","state":"QUEUED"}}`)
		default:
			t.Errorf("unexpected RPC %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := configDir(t)
	ctx := context.Background()

	// 1. yumme env list and yumme environments
	for _, args := range [][]string{{"env", "list"}, {"environments"}} {
		out, _, err := runCLI(ctx, dir, server.URL, args...)
		if err != nil || !strings.Contains(out, `"slug":"prod"`) || !strings.Contains(out, `"slug":"staging"`) {
			t.Fatalf("%v failed: out=%s err=%v", args, out, err)
		}
	}
	if listEnvCalls.Load() != 2 {
		t.Fatalf("expected 2 ListEnvironments calls, got %d", listEnvCalls.Load())
	}

	// 2. --env propagation across observe, runtime-config, and deploy subcommands
	expectedFlags := []string{"--expected-generation", "4", "--expected-config-revision", "5", "--expected-serving-release", "rel_stg"}
	policyFlags := append([]string{"--policy-revision", "8"}, expectedFlags...)

	cfgFile := filepath.Join(t.TempDir(), "rc.json")
	if err := os.WriteFile(cfgFile, []byte(`{"type":"HTTP","port":8080,"expected_revision":5}`), 0600); err != nil {
		t.Fatal(err)
	}

	commands := [][]string{
		{"status", "--env", "staging"},
		{"logs", "--env", "staging"},
		{"metrics", "--env", "staging"},
		{"runtime-config", "get", "--env", "staging"},
		{"runtime-config", "save", "--env", "staging", "--file", cfgFile, "--idempotency-key", "rc-save-1"},
		{"runtime-config", "compare", "--env", "staging", "--base", "1", "--target", "2"},
		{"runtime-config", "restore", "--env", "staging", "--source-revision", "1", "--expected-revision", "5", "--idempotency-key", "rc-res-1"},
		{"deploy", "status", "--env", "staging"},
		{"deploy", "list", "--env", "staging"},
		append([]string{"deploy", "preview", "--env", "staging", "--image", "ghcr.io/acme/demo:v1"}, policyFlags...),
		append([]string{"deploy", "create", "--env", "staging", "--image", "ghcr.io/acme/demo:v1", "--runtime-revision", "5", "--idempotency-key", "dep-1"}, policyFlags...),
		append([]string{"deploy", "rollback", "--env", "staging", "rel_prev", "--idempotency-key", "rb-1"}, policyFlags...),
		append([]string{"deploy", "start", "--env", "staging", "--idempotency-key", "st-1"}, expectedFlags...),
		append([]string{"deploy", "stop", "--env", "staging", "--idempotency-key", "sp-1"}, expectedFlags...),
		append([]string{"deploy", "restart", "--env", "staging", "--idempotency-key", "rs-1"}, expectedFlags...),
		{"deploy", "--image", "ghcr.io/acme/demo:v1", "--env", "staging", "--dry-run"},
	}
	for _, args := range commands {
		out, _, err := runCLI(ctx, dir, server.URL, args...)
		if err != nil {
			t.Fatalf("command %v failed: out=%s err=%v", args, out, err)
		}
	}
	for _, rpcName := range []string{
		"GetRuntimeStatus", "GetRuntimeLogs", "GetRuntimeMetrics",
		"GetRuntimeConfig", "SaveRuntimeConfig", "CompareRuntimeConfigs", "RestoreRuntimeConfig",
		"ListDeployments", "PreviewDeployment", "CreateDeployment", "RollbackDeployment",
		"ChangeRuntime:START", "ChangeRuntime:STOP", "ChangeRuntime:RESTART", "ResolveExecution",
	} {
		if got := seenEnv[rpcName]; got != "staging" {
			t.Errorf("RPC %s expected environmentId=staging, got %q", rpcName, got)
		}
	}

	// 3. yumme promote flag & RPC wiring
	out, _, err := runCLI(ctx, dir, server.URL,
		"promote", "-w", "ws_custom", "--app", "app_custom",
		"--from", "staging", "--to", "prod",
		"--release", "rel_stg_1", "--idempotency-key", "promote-cli-1",
	)
	if err != nil {
		t.Fatalf("promote failed: out=%s err=%v", out, err)
	}
	if !strings.Contains(out, `"id":"rel_prod_2"`) || !strings.Contains(out, `"id":"op_promote"`) {
		t.Fatalf("unexpected promote output: %s", out)
	}
	if promoteReq["workspaceId"] != "ws_custom" || promoteReq["applicationId"] != "app_custom" ||
		promoteReq["sourceEnvironmentId"] != "staging" || promoteReq["targetEnvironmentId"] != "prod" ||
		promoteReq["sourceReleaseId"] != "rel_stg_1" || promoteReq["idempotencyKey"] != "promote-cli-1" {
		t.Fatalf("unexpected PromoteDeployment request payload: %v", promoteReq)
	}
	if _, hasExpected := promoteReq["expected"]; !hasExpected {
		t.Fatalf("PromoteDeployment request must include expected message: %v", promoteReq)
	}

	// 4. yumme promote validation errors
	if _, _, err := runCLI(ctx, dir, server.URL, "promote", "-w", "w1", "--app", "a1", "--from", "prod", "--to", "prod"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("same-env promote should fail with exit 2, got %v", err)
	}
	if _, _, err := runCLI(ctx, dir, server.URL, "promote", "-w", "w1", "--app", "a1", "--application", "a2", "--from", "staging", "--to", "prod"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("conflicting --app and --application should fail with exit 2, got %v", err)
	}
}

// TestDeploymentResourceCommands verifies the `yumme deployment` slot
// management group: table/JSON list output and the create/update/delete
// RPC payload wiring.
func TestDeploymentResourceCommands(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "test-dep-res")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")

	var mu sync.Mutex
	var payloads []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-dep-res" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		name, body, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		mu.Lock()
		payloads = append(payloads, map[string]any{"rpc": name, "body": body})
		mu.Unlock()
		switch name {
		case "ListApplicationDeployments":
			respond(`{"deployments":[` +
				`{"id":"dep1","slug":"default","name":"默认部署","clusterId":"c1","clusterName":"cluster-1","status":"ACTIVE","desiredReplicas":"2","readyReplicas":"1","defaultDomain":"app-abc.apps.example.com"},` +
				`{"id":"dep2","slug":"worker","name":"Worker","clusterId":"c2","clusterName":"worker-pool","status":"ACTIVE","internalHost":"worker.internal"}` +
				`]}`)
		case "CreateApplicationDeployment":
			respond(`{"deployment":{"id":"dep3","slug":"canary","name":"Canary","status":"ACTIVE"}}`)
		case "UpdateApplicationDeployment":
			respond(`{"deployment":{"id":"dep1","slug":"default","name":"Canary2","revision":"4"}}`)
		case "DeleteApplicationDeployment":
			respond(`{"state":"PENDING"}`)
		default:
			t.Errorf("unexpected RPC %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := configDir(t)
	ctx := context.Background()

	// 1. table output by default
	out, _, err := runCLI(ctx, dir, server.URL, "deployment", "list")
	if err != nil {
		t.Fatalf("deployment list failed: %v", err)
	}
	for _, want := range []string{"SLUG", "default", "默认部署", "cluster-1", "ACTIVE", "1/2", "app-abc.apps.example.com", "worker", "worker-pool", "worker.internal"} {
		if !strings.Contains(out, want) {
			t.Errorf("deployment list table missing %q in %q", want, out)
		}
	}

	// 2. --env and --json (proto output uses proto field names)
	out, _, err = runCLI(ctx, dir, server.URL, "deployment", "list", "--env", "staging", "--json")
	if err != nil || !strings.Contains(out, `"slug":"worker"`) || !strings.Contains(out, `"default_domain":"app-abc.apps.example.com"`) {
		t.Fatalf("deployment list --json failed: %s, %v", out, err)
	}

	// 3. create forwards slug/name/env/cluster/description/clone-from
	out, _, err = runCLI(ctx, dir, server.URL, "deployment", "create",
		"--slug", "canary", "--name", "Canary", "--env", "staging",
		"--cluster", "cluster_9", "--description", "金丝雀槽位", "--clone-from", "worker")
	if err != nil || !strings.Contains(out, `"slug":"canary"`) || !strings.Contains(out, `"name":"Canary"`) {
		t.Fatalf("deployment create failed: %s, %v", out, err)
	}

	// 4. update forwards slug/name/description/revision
	out, _, err = runCLI(ctx, dir, server.URL, "deployment", "update",
		"--slug", "default", "--name", "Canary2", "--revision", "3", "--env", "staging", "--description", "更新说明")
	if err != nil || !strings.Contains(out, `"name":"Canary2"`) {
		t.Fatalf("deployment update failed: %s, %v", out, err)
	}

	// 5. delete forwards slug/deleteVolumes and prints the returned state
	out, _, err = runCLI(ctx, dir, server.URL, "deployment", "delete", "--slug", "canary", "--env", "staging", "--delete-volumes")
	if err != nil || !strings.Contains(out, `"state":"PENDING"`) {
		t.Fatalf("deployment delete failed: %s, %v", out, err)
	}

	// 6. payload checks across all four calls
	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 5 {
		t.Fatalf("expected 5 RPC calls, got %d", len(payloads))
	}
	if p := payloads[0]; p["rpc"] != "ListApplicationDeployments" {
		t.Fatalf("unexpected first rpc: %v", p)
	} else {
		b := p["body"].(map[string]any)
		// protojson omits blank fields, so a no-env list carries no environmentId key.
		if b["workspaceId"] != "w1" || b["applicationId"] != "a1" || b["environmentId"] != nil {
			t.Fatalf("unexpected list payload: %v", b)
		}
	}
	if p := payloads[2]; p["rpc"] != "CreateApplicationDeployment" {
		t.Fatalf("unexpected rpc order: %v", p["rpc"])
	} else {
		b := p["body"].(map[string]any)
		if b["slug"] != "canary" || b["name"] != "Canary" || b["environmentId"] != "staging" || b["clusterId"] != "cluster_9" || b["description"] != "金丝雀槽位" || b["cloneFromDeployment"] != "worker" {
			t.Fatalf("unexpected create payload: %v", b)
		}
	}
	if p := payloads[3]; p["rpc"] != "UpdateApplicationDeployment" {
		t.Fatalf("unexpected rpc order: %v", p["rpc"])
	} else {
		b := p["body"].(map[string]any)
		if b["deploymentName"] != "default" || b["name"] != "Canary2" || b["description"] != "更新说明" || b["environmentId"] != "staging" || b["expectedRevision"] != "3" {
			t.Fatalf("unexpected update payload: %v", b)
		}
	}
	if p := payloads[4]; p["rpc"] != "DeleteApplicationDeployment" {
		t.Fatalf("unexpected rpc order: %v", p["rpc"])
	} else {
		b := p["body"].(map[string]any)
		if b["deploymentName"] != "canary" || b["environmentId"] != "staging" || b["deleteVolumes"] != true {
			t.Fatalf("unexpected delete payload: %v", b)
		}
	}
}

// TestDeploymentSlotFlagForwardingAndPromoteSlots verifies `--deployment`
// propagation across observe/runtime-config/deploy subcommands and the
// `promote --from-deployment/--to-deployment` slot flags.
func TestDeploymentSlotFlagForwardingAndPromoteSlots(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "test-slot-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")

	var mu sync.Mutex
	seenDeploy := map[string]string{}
	var promoteReq map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-slot-token" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		name, body, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		mu.Lock()
		// protojson omits blank fields; record every call with the observed
		// slot (empty string when no deploymentName was sent).
		deploy, _ := body["deploymentName"].(string)
		seenDeploy[name] = deploy
		if name == "PromoteDeployment" {
			promoteReq = body
		}
		mu.Unlock()
		switch name {
		case "GetRuntimeStatus":
			respond(`{"status":{"environmentSlug":"prod","generation":"4","servingReleaseId":"rel_w"}}`)
		case "GetRuntimeLogs":
			respond(`{"content":"bG9nLXcK","podName":"app-worker-0"}`)
		case "GetRuntimeMetrics":
			respond(`{"samples":[{"id":"m1","cpuNanoCores":"250"}]}`)
		case "GetRuntimeConfig":
			respond(`{"config":{"revision":"5","confirmed":true}}`)
		case "SaveRuntimeConfig":
			respond(`{"config":{"revision":"6","confirmed":true}}`)
		case "CompareRuntimeConfigs":
			respond(`{"changes":[{"field":"port","operation":"UPDATED"}]}`)
		case "RestoreRuntimeConfig":
			respond(`{"config":{"revision":"7","confirmed":true}}`)
		case "ListDeployments":
			respond(`{"deployments":[{"release":{"id":"rel_w","environmentSlug":"prod"},"operation":{"id":"op1","state":"SUCCEEDED"}}]}`)
		case "PreviewDeployment":
			respond(`{"imageRef":"ghcr.io/acme/demo:v1","platform":"linux/amd64"}`)
		case "CreateDeployment":
			respond(`{"deployment":{"release":{"id":"rel_w"},"operation":{"id":"op_create","state":"QUEUED"}}}`)
		case "RollbackDeployment":
			respond(`{"deployment":{"release":{"id":"rel_rb"},"operation":{"id":"op_rb","state":"QUEUED"}}}`)
		case "ChangeRuntime":
			respond(`{"deployment":{"operation":{"id":"op_chg","state":"QUEUED"}}}`)
		case "PromoteDeployment":
			respond(`{"release":{"id":"rel_promoted","source":"PROMOTE"},"operation":{"id":"op_promote","state":"QUEUED"}}`)
		default:
			t.Errorf("unexpected RPC %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := configDir(t)
	ctx := context.Background()
	cfgFile := filepath.Join(t.TempDir(), "rc.json")
	if err := os.WriteFile(cfgFile, []byte(`{"type":"HTTP","port":8080,"expected_revision":5}`), 0600); err != nil {
		t.Fatal(err)
	}

	expectedFlags := []string{"--expected-generation", "4", "--expected-config-revision", "5", "--expected-serving-release", "rel_w"}
	policyFlags := append([]string{"--policy-revision", "8"}, expectedFlags...)
	commands := [][]string{
		{"status", "--deployment", "worker"},
		{"logs", "--deployment", "worker"},
		{"metrics", "--deployment", "worker"},
		{"runtime-config", "get", "--deployment", "worker"},
		{"runtime-config", "save", "--deployment", "worker", "--file", cfgFile, "--idempotency-key", "rc-slot-1"},
		{"runtime-config", "compare", "--deployment", "worker", "--base", "1", "--target", "2"},
		{"runtime-config", "restore", "--deployment", "worker", "--source-revision", "1", "--expected-revision", "5", "--idempotency-key", "rc-slot-2"},
		{"deploy", "status", "--deployment", "worker"},
		{"deploy", "list", "--deployment", "worker"},
		append([]string{"deploy", "preview", "--deployment", "worker", "--image", "ghcr.io/acme/demo:v1"}, policyFlags...),
		append([]string{"deploy", "create", "--deployment", "worker", "--image", "ghcr.io/acme/demo:v1", "--runtime-revision", "5", "--idempotency-key", "dep-slot-1"}, policyFlags...),
		append([]string{"deploy", "rollback", "--deployment", "worker", "rel_prev", "--idempotency-key", "rb-slot-1"}, policyFlags...),
		append([]string{"deploy", "start", "--deployment", "worker", "--idempotency-key", "st-slot-1"}, expectedFlags...),
		append([]string{"deploy", "stop", "--deployment", "worker", "--idempotency-key", "sp-slot-1"}, expectedFlags...),
		append([]string{"deploy", "restart", "--deployment", "worker", "--idempotency-key", "rs-slot-1"}, expectedFlags...),
	}
	for _, args := range commands {
		if _, _, err := runCLI(ctx, dir, server.URL, args...); err != nil {
			t.Fatalf("command %v failed: %v", args, err)
		}
	}
	for _, rpcName := range []string{
		"GetRuntimeStatus", "GetRuntimeLogs", "GetRuntimeMetrics",
		"GetRuntimeConfig", "SaveRuntimeConfig", "CompareRuntimeConfigs", "RestoreRuntimeConfig",
		"ListDeployments", "PreviewDeployment", "CreateDeployment", "RollbackDeployment",
		"ChangeRuntime",
	} {
		if got := seenDeploy[rpcName]; got != "worker" {
			t.Errorf("RPC %s expected deploymentName=worker, got %q", rpcName, got)
		}
	}

	// Promote slot flags land in the RPC payload.
	out, _, err := runCLI(ctx, dir, server.URL,
		"promote", "--from", "staging", "--to", "prod",
		"--from-deployment", "default", "--to-deployment", "canary",
		"--idempotency-key", "promote-slot-cli-1",
	)
	if err != nil || !strings.Contains(out, `"id":"rel_promoted"`) {
		t.Fatalf("promote with slots failed: %s, %v", out, err)
	}
	mu.Lock()
	promote := promoteReq
	mu.Unlock()
	if promote == nil || promote["sourceDeploymentName"] != "default" || promote["targetDeploymentName"] != "canary" {
		t.Fatalf("promote slot flags not forwarded: %v", promote)
	}

	// Blank slot flags stay blank on the wire (default slot).
	if _, _, err := runCLI(ctx, dir, server.URL, "status"); err != nil {
		t.Fatalf("plain status failed: %v", err)
	}
	mu.Lock()
	got := seenDeploy["GetRuntimeStatus"]
	mu.Unlock()
	if got != "" {
		t.Errorf("blank --deployment must stay blank on the wire, got %q", got)
	}
}

func TestOAuthRefreshFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		retry  bool
	}{
		{400, "OAUTH_GRANT_EXPIRED", false},
		{503, "OAUTH_REFRESH_UNAVAILABLE", true},
	} {
		t.Run(tc.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"sensitive details"}`)
			}))
			defer server.Close()
			app := &clientApp{store: configStore{dir: configDir(t)}}
			if err := app.store.update("default", func(p *profile) error {
				p.Server = server.URL
				p.TokenExpiry = time.Now().Add(-time.Minute)
				p.RefreshToken = "test-refresh"
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			_, err := app.refreshToken(context.Background(), "default", server.URL)
			failure, ok := err.(*Error)
			if !ok || failure.Code != tc.code || failure.Retryable != tc.retry || strings.Contains(failure.Message, "sensitive details") {
				t.Fatal("incorrect refresh error")
			}
		})
	}
}

func TestRPCErrorPreservesReadOnlyGuidance(t *testing.T) {
	readOnlyMsg := "当前凭证为只读。请在个人账户「令牌与授权」创建读写令牌，或重新登录并选择读写。"
	err := rpcError(connect.NewError(connect.CodePermissionDenied, errors.New(readOnlyMsg)))
	var cliErr *Error
	if !errors.As(err, &cliErr) || cliErr.Code != "PERMISSION_DENIED" || cliErr.Exit != 4 || cliErr.Message != readOnlyMsg {
		t.Fatalf("expected read-only message to be preserved, got %#v", cliErr)
	}
	generic := rpcError(connect.NewError(connect.CodePermissionDenied, errors.New("forbidden")))
	cliErr = nil
	if !errors.As(generic, &cliErr) || cliErr.Code != "PERMISSION_DENIED" || cliErr.Message != "当前凭据无权执行此操作" {
		t.Fatalf("expected generic permission denied message, got %#v", cliErr)
	}
}

// TestClientCLIPodsCommandsAndMetricsPod covers the `pods` command family
// (list, events, restart) and the `metrics --pod` name-to-UID resolution.
func TestClientCLIPodsCommandsAndMetricsPod(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "test-pods-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")

	var mu sync.Mutex
	var payloads []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-pods-token" {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		name, body, respond := rpcFixture(t, w, r)
		if respond == nil {
			return
		}
		mu.Lock()
		payloads = append(payloads, map[string]any{"rpc": name, "body": body})
		mu.Unlock()
		switch name {
		case "ListRuntimePods":
			respond(`{"pods":[` +
				`{"name":"app-default-0","uid":"pod-uid-0","phase":"Running","ready":true,"restartCount":1,"container":"app","releaseId":"rel-desired","nodeName":"node-a","podIp":"10.0.0.5","image":"nginx:1.27","servingTraffic":true,"isCurrentRelease":true},` +
				`{"name":"app-default-1","uid":"pod-uid-1","phase":"Running","ready":true,"releaseId":"rel-serving"}` +
				`],"clusterId":"c1","clusterName":"cluster-1","workloadName":"app-default","servingReleaseId":"rel-serving","desiredReleaseId":"rel-desired"}`)
		case "ListRuntimePodEvents":
			respond(`{"podName":"app-default-0","podUid":"pod-uid-0","events":[{"type":"Warning","reason":"BackOff","message":"back-off restarting","count":3}],"truncated":true}`)
		case "RestartRuntimePod":
			respond(`{"podName":"app-default-0","podUid":"pod-uid-0"}`)
		case "GetRuntimeMetrics":
			podUID, _ := body["podUid"].(string)
			respond(fmt.Sprintf(`{"samples":[{"podUid":%q,"cpuNanoCores":"250"}]}`, podUID))
		default:
			t.Errorf("unexpected RPC %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	dir := configDir(t)
	ctx := context.Background()

	// 1. pod listing prints the full JSON response without any namespace key.
	out, _, err := runCLI(ctx, dir, server.URL, "pods")
	if err != nil || !strings.Contains(out, `"name":"app-default-0"`) || !strings.Contains(out, `"cluster_name":"cluster-1"`) || !strings.Contains(out, `"is_current_release":true`) || !strings.Contains(out, `"node_name":"node-a"`) || strings.Contains(out, "namespace") {
		t.Fatalf("pods list failed: %s, %v", out, err)
	}

	// 2. events forwards the pod name and limit.
	out, _, err = runCLI(ctx, dir, server.URL, "pods", "events", "app-default-0", "--limit", "5")
	if err != nil || !strings.Contains(out, `"reason":"BackOff"`) || !strings.Contains(out, `"truncated":true`) {
		t.Fatalf("pods events failed: %s, %v", out, err)
	}

	// 3. restart forwards the pod name and optional UID.
	out, _, err = runCLI(ctx, dir, server.URL, "pods", "restart", "app-default-0", "--uid", "pod-uid-0")
	if err != nil || !strings.Contains(out, `"pod_name":"app-default-0"`) || !strings.Contains(out, `"pod_uid":"pod-uid-0"`) {
		t.Fatalf("pods restart failed: %s, %v", out, err)
	}

	// 4. metrics --pod resolves a pod name into its UID.
	out, _, err = runCLI(ctx, dir, server.URL, "metrics", "--pod", "app-default-0")
	if err != nil || !strings.Contains(out, `"pod_uid":"pod-uid-0"`) {
		t.Fatalf("metrics --pod failed: %s, %v", out, err)
	}

	// 5. metrics --pod with an unmatched value passes through as a raw UID.
	out, _, err = runCLI(ctx, dir, server.URL, "metrics", "--pod", "raw-uid-42")
	if err != nil || !strings.Contains(out, `"pod_uid":"raw-uid-42"`) {
		t.Fatalf("metrics --pod passthrough failed: %s, %v", out, err)
	}

	// Payload checks across the seven calls (each `metrics --pod` run first
	// lists pods to resolve the name, so it consumes two RPCs).
	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 7 {
		t.Fatalf("expected 7 RPC calls, got %d", len(payloads))
	}
	if p := payloads[0]; p["rpc"] != "ListRuntimePods" {
		t.Fatalf("unexpected first rpc: %v", p["rpc"])
	} else {
		b := p["body"].(map[string]any)
		if b["workspaceId"] != "w1" || b["applicationId"] != "a1" {
			t.Fatalf("unexpected pods payload: %v", b)
		}
	}
	if p := payloads[1]; p["rpc"] != "ListRuntimePodEvents" {
		t.Fatalf("unexpected rpc: %v", p["rpc"])
	} else {
		b := p["body"].(map[string]any)
		if b["podName"] != "app-default-0" || b["limit"] != float64(5) {
			t.Fatalf("unexpected events payload: %v", b)
		}
	}
	if p := payloads[2]; p["rpc"] != "RestartRuntimePod" {
		t.Fatalf("unexpected rpc: %v", p["rpc"])
	} else {
		b := p["body"].(map[string]any)
		if b["podName"] != "app-default-0" || b["podUid"] != "pod-uid-0" {
			t.Fatalf("unexpected restart payload: %v", b)
		}
	}
	if p := payloads[3]; p["rpc"] != "ListRuntimePods" {
		t.Fatalf("metrics --pod must list pods first, got %v", p["rpc"])
	}
	if p := payloads[4]; p["rpc"] != "GetRuntimeMetrics" {
		t.Fatalf("unexpected rpc: %v", p["rpc"])
	} else {
		b := p["body"].(map[string]any)
		if b["podUid"] != "pod-uid-0" {
			t.Fatalf("metrics --pod must resolve the name to pod-uid-0: %v", b)
		}
	}
	if p := payloads[5]; p["rpc"] != "ListRuntimePods" {
		t.Fatalf("metrics --pod must list pods first, got %v", p["rpc"])
	}
	if p := payloads[6]; p["rpc"] != "GetRuntimeMetrics" {
		t.Fatalf("unexpected rpc: %v", p["rpc"])
	} else {
		b := p["body"].(map[string]any)
		if b["podUid"] != "raw-uid-42" {
			t.Fatalf("unmatched --pod value must pass through: %v", b)
		}
	}
}
