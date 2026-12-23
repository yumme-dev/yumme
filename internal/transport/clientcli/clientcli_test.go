package clientcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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
			_, _ = io.WriteString(w, `{"access_token":"oauth-access","token_type":"Bearer","expires_in":3600,"refresh_token":"oauth-refresh"}`)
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
	cmd.SetArgs([]string{"--config-dir", dir, "--server", base, "--allow-local-http", "auth", "login", "--no-browser", "--offline"})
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
	if strings.Contains(out.String(), "oauth-access") || strings.Contains(out.String(), "oauth-refresh") {
		t.Fatal("token leaked")
	}
	s := configStore{dir: dir}
	err = s.update("default", func(p *profile) error { p.TokenExpiry = time.Now().Add(-time.Minute); return nil })
	if err != nil {
		t.Fatal(err)
	}
	app := &clientApp{store: s}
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
			respond(`{"chunks":[{"id":"log_stg"}],"resumeCursor":"c2"}`)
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
