package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
)

// 真正的 HTTP 适配、登录会话、OAuth 协议和业务授权共同运行；PG schema 独立隔离。
// 这个测试不执行 Kubernetes 或公网 HTTPS。
func TestOAuthHTTPAndMCPWiring(t *testing.T) {
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis == "" {
		t.Skip("未设置 TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	web := httptest.NewUnstartedServer(nil)
	base := "http://" + web.Listener.Addr().String()
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	product, err := openWithDatabase(context.Background(), db, Config{RedisAddress: redis, PublicBaseURL: base, SessionKey: key(71), CSRFKey: key(72), MasterKey: key(73), OAuthKey: key(74), SourceStore: testkit.NewMemoryObjectStore(), AllowLocalHTTP: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = product.Close() })
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	username := fmt.Sprintf("oauthadmin-%x", suffix)
	remoteAddr := fmt.Sprintf("[2001:db8:feed::%x:%x]:5000", suffix[:2], suffix[2:])
	admin, err := product.Identity.InitializeAdmin(context.Background(), username, "oauth-integration-password")
	if err != nil {
		t.Fatal(err)
	}
	web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remoteAddr
		product.Handler.ServeHTTP(w, r)
	})
	web.Start()
	t.Cleanup(web.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(base + "/auth/csrf")
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap struct {
		CSRF string `json:"csrfToken"`
	}
	if err = json.NewDecoder(response.Body).Decode(&bootstrap); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	csrf := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("X-CSRF-Token", bootstrap.CSRF)
			return next(ctx, r)
		}
	}))
	identity := platformv1connect.NewIdentityServiceClient(client, base+"/api", csrf)
	if _, err = identity.Login(context.Background(), connect.NewRequest(&platformv1.LoginRequest{Username: username, Password: "oauth-integration-password"})); err != nil {
		t.Fatal(err)
	}
	spaces := platformv1connect.NewWorkspaceServiceClient(client, base+"/api", csrf)
	ws, err := spaces.CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "OAuth 空间", Slug: "oauth-integration"}))
	if err != nil {
		t.Fatal(err)
	}
	apps := platformv1connect.NewApplicationServiceClient(client, base+"/api", csrf)
	app, err := apps.CreateApplication(context.Background(), connect.NewRequest(&platformv1.CreateApplicationRequest{WorkspaceId: ws.Msg.Workspace.Id, Name: "oauth-app", IdempotencyKey: "create-oauth-app"}))
	if err != nil {
		t.Fatal(err)
	}
	appID, workspaceID := app.Msg.Application.Id, ws.Msg.Workspace.Id
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHijklmn"
	hash := sha256.Sum256([]byte(verifier))
	callback := "http://127.0.0.1:45678/callback"
	login := func(clientID, resource, scope string) string {
		t.Helper()
		query := url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {callback}, "scope": {scope}, "state": {"integration-long-random-state-12345"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "code_challenge_method": {"S256"}, "resource": {resource}}
		res, err := client.Get(base + "/oauth/authorize?" + query.Encode())
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(res.Header.Get("Location"), "/authorize?request_id=") {
			t.Fatalf("授权跳转: %d %q", res.StatusCode, res.Header.Get("Location"))
		}
		location, _ := url.Parse(res.Header.Get("Location"))
		res, err = client.Get(base + "/oauth/consent?request_id=" + url.QueryEscape(location.Query().Get("request_id")))
		if err != nil {
			t.Fatal(err)
		}
		var view oauth.ConsentView
		if err = json.NewDecoder(res.Body).Decode(&view); err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusOK || view.FormCSRFToken == "" || view.CSRFToken == "" {
			t.Fatalf("同意数据: %d %+v", res.StatusCode, view)
		}
		form := url.Values{"request_id": {view.RequestID}, "csrf_token": {view.CSRFToken}, "decision": {"allow"}, "scope": view.DefaultScopes}
		makeConsent := func(withHeader bool) *http.Response {
			r, _ := http.NewRequest(http.MethodPost, base+"/oauth/consent", strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", base)
			r.Header.Set("X-CSRF-Token", view.FormCSRFToken)
			if withHeader {
				r.Header.Set("X-Yumme-Response-Mode", "manual")
			}
			result, e := client.Do(r)
			if e != nil {
				t.Fatal(e)
			}
			return result
		}
		res = makeConsent(false)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("未显式请求手动跳转: %d", res.StatusCode)
		}
		res = makeConsent(true)
		var decision struct {
			Redirect string `json:"redirect"`
		}
		if err = json.NewDecoder(res.Body).Decode(&decision); err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		redirect, err := url.Parse(decision.Redirect)
		if err != nil || res.StatusCode != 200 || redirect.Scheme+"://"+redirect.Host+redirect.Path != callback || redirect.Query().Get("iss") != base {
			t.Fatalf("授权回调: %d %q %v", res.StatusCode, decision.Redirect, err)
		}
		form = url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {redirect.Query().Get("code")}, "redirect_uri": {callback}, "code_verifier": {verifier}, "resource": {resource}}
		res, err = client.PostForm(base+"/oauth/token", form)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var token struct {
			Access string `json:"access_token"`
		}
		if err = json.NewDecoder(res.Body).Decode(&token); err != nil || res.StatusCode != 200 || token.Access == "" {
			t.Fatalf("兑换令牌: %d %+v %v", res.StatusCode, token, err)
		}
		return token.Access
	}
	token := login("yumme-cli", base+"/api", "workspace app platform")
	bearer := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("Authorization", "Bearer "+token)
			return next(ctx, r)
		}
	}))
	oauthApps := platformv1connect.NewApplicationServiceClient(http.DefaultClient, base+"/api", bearer)
	if _, err = oauthApps.GetApplication(context.Background(), connect.NewRequest(&platformv1.GetApplicationRequest{WorkspaceId: workspaceID, ApplicationId: appID})); err != nil {
		t.Fatalf("OAuth API 访问: %v", err)
	}
	oauthRuntime := platformv1connect.NewDeploymentServiceClient(http.DefaultClient, base+"/api", bearer)
	if _, err := oauthRuntime.GetRuntimeLogs(context.Background(), connect.NewRequest(&platformv1.GetRuntimeLogsRequest{WorkspaceId: workspaceID, ApplicationId: appID})); err != nil {
		t.Fatalf("OAuth API 读取运行日志: %v", err)
	}
	if _, err := oauthRuntime.GetRuntimeMetrics(context.Background(), connect.NewRequest(&platformv1.GetRuntimeMetricsRequest{WorkspaceId: workspaceID, ApplicationId: appID})); err != nil {
		t.Fatalf("OAuth API 读取运行指标: %v", err)
	}
	resource := base + "/mcp"
	request, _ := http.NewRequest(http.MethodPost, resource, strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/json")
	res, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("API token 跨资源访问 MCP: %d", res.StatusCode)
	}
	principal := authorization.Principal{UserID: admin.ID, AuthVersion: admin.AuthVersion}
	if err = product.OAuth.RegisterClient(context.Background(), principal, oauth.ClientInput{ID: "mcp-test", Name: "集成 MCP", RedirectURIs: []string{callback}, Scopes: []string{"workspace", "app", "platform"}, Resources: []string{resource}}); err != nil {
		t.Fatal(err)
	}
	mcpToken := login("mcp-test", resource, "workspace:read app:read")
	pat, err := identity.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "mcp-pat"}))
	if err != nil {
		t.Fatal(err)
	}
	for _, cred := range []string{mcpToken, pat.Msg.Plaintext} {
		request, _ = http.NewRequest(http.MethodPost, resource, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
		request.Header.Set("Authorization", "Bearer "+cred)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		res, err = client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if res.StatusCode != 200 || !bytes.Contains(data, []byte(`"yumme"`)) {
			t.Fatalf("MCP initialize: %d %s", res.StatusCode, data)
		}
		for tool, field := range map[string]string{"runtime_logs": "pods", "runtime_metrics": "samples"} {
			body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": map[string]any{"workspaceId": workspaceID, "applicationId": appID}}})
			req, _ := http.NewRequest(http.MethodPost, resource, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+cred)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			result, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !bytes.Contains(result, []byte(`"`+field+`"`)) || bytes.Contains(result, []byte(`"isError":true`)) {
				t.Fatalf("MCP %s: %d %s", tool, resp.StatusCode, result)
			}
		}
	}
	connections, err := product.OAuth.ListConnections(context.Background(), principal)
	if err != nil || len(connections) != 2 {
		t.Fatalf("查询连接: %+v %v", connections, err)
	}
	listResponse, err := client.Get(base + "/oauth/connections")
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Connections []oauth.Connection `json:"connections"`
	}
	if err = json.NewDecoder(listResponse.Body).Decode(&listed); err != nil || listResponse.StatusCode != http.StatusOK || len(listed.Connections) != 2 {
		t.Fatalf("HTTP 个人连接: %d %+v %v", listResponse.StatusCode, listed, err)
	}
	_ = listResponse.Body.Close()
	for _, connection := range connections {
		body, _ := json.Marshal(map[string]string{"id": connection.ID})
		req, _ := http.NewRequest(http.MethodPost, base+"/oauth/connections/revoke", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", base)
		req.Header.Set("X-CSRF-Token", bootstrap.CSRF)
		res, err = client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != http.StatusNoContent {
			t.Fatalf("撤销连接: %d", res.StatusCode)
		}
	}
	if _, err = oauthApps.GetApplication(context.Background(), connect.NewRequest(&platformv1.GetApplicationRequest{WorkspaceId: workspaceID, ApplicationId: appID})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("撤销后的 OAuth 仍可访问: %v", err)
	}
}

func TestReadOnlyAndReadWriteCredentialsEndToEnd(t *testing.T) {
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis == "" {
		t.Skip("未设置 TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	web := httptest.NewUnstartedServer(nil)
	base := "http://" + web.Listener.Addr().String()
	key := func(b byte) string { return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, 32)) }
	product, err := openWithDatabase(context.Background(), db, Config{
		RedisAddress: redis, PublicBaseURL: base, SessionKey: key(81), CSRFKey: key(82), MasterKey: key(83), OAuthKey: key(84),
		SourceStore: testkit.NewMemoryObjectStore(), AllowLocalHTTP: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = product.Close() })
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	username := fmt.Sprintf("permadmin-%x", suffix)
	remoteAddr := fmt.Sprintf("[2001:db8:cafe::%x:%x]:5000", suffix[:2], suffix[2:])
	admin, err := product.Identity.InitializeAdmin(context.Background(), username, "perm-integration-password")
	if err != nil {
		t.Fatal(err)
	}
	web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remoteAddr
		product.Handler.ServeHTTP(w, r)
	})
	web.Start()
	t.Cleanup(web.Close)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	csrfResp, err := client.Get(base + "/auth/csrf")
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap struct {
		CSRF string `json:"csrfToken"`
	}
	if err = json.NewDecoder(csrfResp.Body).Decode(&bootstrap); err != nil {
		t.Fatal(err)
	}
	_ = csrfResp.Body.Close()
	csrf := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("X-CSRF-Token", bootstrap.CSRF)
			return next(ctx, r)
		}
	}))
	ids := platformv1connect.NewIdentityServiceClient(client, base+"/api", csrf)
	if _, err = ids.Login(context.Background(), connect.NewRequest(&platformv1.LoginRequest{Username: username, Password: "perm-integration-password"})); err != nil {
		t.Fatal(err)
	}
	spaces := platformv1connect.NewWorkspaceServiceClient(client, base+"/api", csrf)
	ws, err := spaces.CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "Perm 空间", Slug: "perm-space"}))
	if err != nil {
		t.Fatal(err)
	}
	apps := platformv1connect.NewApplicationServiceClient(client, base+"/api", csrf)
	app, err := apps.CreateApplication(context.Background(), connect.NewRequest(&platformv1.CreateApplicationRequest{WorkspaceId: ws.Msg.Workspace.Id, Name: "perm-app", IdempotencyKey: "perm-app-1"}))
	if err != nil {
		t.Fatal(err)
	}
	workspaceID, appID := ws.Msg.Workspace.Id, app.Msg.Application.Id

	callback := "http://127.0.0.1:45679/callback"
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHijklmn"
	hash := sha256.Sum256([]byte(verifier))
	mcpResource := base + "/mcp"
	principal := authorization.Principal{UserID: admin.ID, AuthVersion: admin.AuthVersion}
	if err = product.OAuth.RegisterClient(context.Background(), principal, oauth.ClientInput{
		ID: "mcp-perm", Name: "Perm MCP", RedirectURIs: []string{callback}, Scopes: []string{"workspace", "app", "platform"}, Resources: []string{mcpResource},
	}); err != nil {
		t.Fatal(err)
	}
	issueOAuth := func(clientID, resource string, scopes []string) string {
		t.Helper()
		query := url.Values{
			"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {callback}, "scope": {strings.Join(scopes, " ")},
			"state": {"perm-state-123456789012345"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])},
			"code_challenge_method": {"S256"}, "resource": {resource},
		}
		res, err := client.Get(base + "/oauth/authorize?" + query.Encode())
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		loc, _ := url.Parse(res.Header.Get("Location"))
		res, err = client.Get(base + "/oauth/consent?request_id=" + url.QueryEscape(loc.Query().Get("request_id")))
		if err != nil {
			t.Fatal(err)
		}
		var view oauth.ConsentView
		if err = json.NewDecoder(res.Body).Decode(&view); err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		form := url.Values{"request_id": {view.RequestID}, "csrf_token": {view.CSRFToken}, "decision": {"allow"}, "scope": scopes}
		r, _ := http.NewRequest(http.MethodPost, base+"/oauth/consent", strings.NewReader(form.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", base)
		r.Header.Set("X-CSRF-Token", view.FormCSRFToken)
		r.Header.Set("X-Yumme-Response-Mode", "manual")
		res, err = client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		var decision struct {
			Redirect string `json:"redirect"`
		}
		if err = json.NewDecoder(res.Body).Decode(&decision); err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		redirect, err := url.Parse(decision.Redirect)
		if err != nil {
			t.Fatal(err)
		}
		tokenForm := url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {redirect.Query().Get("code")}, "redirect_uri": {callback}, "code_verifier": {verifier}, "resource": {resource}}
		res, err = client.PostForm(base+"/oauth/token", tokenForm)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var tok struct {
			Access string `json:"access_token"`
			Scope  string `json:"scope"`
		}
		if err = json.NewDecoder(res.Body).Decode(&tok); err != nil || res.StatusCode != 200 || tok.Scope != strings.Join(scopes, " ") {
			t.Fatalf("unexpected oauth token: status=%d tok=%+v want=%v err=%v", res.StatusCode, tok, scopes, err)
		}
		return tok.Access
	}
	bearerOpt := func(tok string) connect.ClientOption {
		return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
				r.Header().Set("Authorization", "Bearer "+tok)
				return next(ctx, r)
			}
		}))
	}
	callMCP := func(tok, tool string, args map[string]any) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
		req, _ := http.NewRequest(http.MethodPost, mcpResource, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}

	// Default read-only OAuth tokens for /api and /mcp.
	roAPIOAuth := issueOAuth("yumme-cli", base+"/api", []string{"workspace:read", "app:read"})
	roMCPOAuth := issueOAuth("mcp-perm", mcpResource, []string{"workspace:read", "app:read"})
	roOpt := bearerOpt(roAPIOAuth)
	if _, err = platformv1connect.NewApplicationServiceClient(http.DefaultClient, base+"/api", roOpt).GetApplication(context.Background(), connect.NewRequest(&platformv1.GetApplicationRequest{WorkspaceId: workspaceID, ApplicationId: appID})); err != nil {
		t.Fatalf("read-only OAuth GetApplication failed: %v", err)
	}
	if _, err = platformv1connect.NewWorkspaceServiceClient(http.DefaultClient, base+"/api", roOpt).ListWorkspaces(context.Background(), connect.NewRequest(&platformv1.ListWorkspacesRequest{})); err != nil {
		t.Fatalf("read-only OAuth ListWorkspaces failed: %v", err)
	}
	for name, err := range map[string]error{
		"ListUsers": func() error {
			_, e := platformv1connect.NewIdentityServiceClient(http.DefaultClient, base+"/api", roOpt).ListUsers(context.Background(), connect.NewRequest(&platformv1.ListUsersRequest{}))
			return e
		}(),
		"CreateWorkspace": func() error {
			_, e := platformv1connect.NewWorkspaceServiceClient(http.DefaultClient, base+"/api", roOpt).CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "X", Slug: "ro-denied-ws"}))
			return e
		}(),
		"CreateUser": func() error {
			_, e := platformv1connect.NewIdentityServiceClient(http.DefaultClient, base+"/api", roOpt).CreateUser(context.Background(), connect.NewRequest(&platformv1.CreateUserRequest{Username: "ro-denied-user"}))
			return e
		}(),
		"RevealApplicationConnection": func() error {
			_, e := platformv1connect.NewCatalogServiceClient(http.DefaultClient, base+"/api", roOpt).RevealApplicationConnection(context.Background(), connect.NewRequest(&platformv1.RevealApplicationConnectionRequest{WorkspaceId: workspaceID, ApplicationId: appID}))
			return e
		}(),
	} {
		if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "缺少所需权限") {
			t.Fatalf("read-only OAuth %s expected permission_denied with scope message, got %v", name, err)
		}
	}
	if code, body := callMCP(roMCPOAuth, "runtime_logs", map[string]any{"workspaceId": workspaceID, "applicationId": appID}); code != 200 || strings.Contains(body, `"isError":true`) {
		t.Fatalf("read-only OAuth MCP runtime_logs failed: %d %s", code, body)
	}
	if code, body := callMCP(roMCPOAuth, "workspace_create", map[string]any{"name": "Denied", "slug": "ro-mcp-denied"}); code != 200 || !strings.Contains(body, "PERMISSION_DENIED") || !strings.Contains(body, "缺少所需权限") {
		t.Fatalf("read-only OAuth MCP workspace_create not denied: %d %s", code, body)
	}

	// Business-only OAuth token (workspace, app) still cannot call platform:write.
	devAPIOAuth := issueOAuth("yumme-cli", base+"/api", []string{"workspace", "app"})
	if _, err = platformv1connect.NewWorkspaceServiceClient(http.DefaultClient, base+"/api", bearerOpt(devAPIOAuth)).CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "No Platform", Slug: "dev-denied-ws"})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "platform:write") {
		t.Fatalf("business-only OAuth CreateWorkspace should require platform:write, got %v", err)
	}

	// Full admin OAuth tokens for /api and /mcp.
	rwAPIOAuth := issueOAuth("yumme-cli", base+"/api", []string{"workspace", "app", "platform"})
	rwMCPOAuth := issueOAuth("mcp-perm", mcpResource, []string{"workspace", "app", "platform"})
	if _, err = platformv1connect.NewIdentityServiceClient(http.DefaultClient, base+"/api", bearerOpt(rwAPIOAuth)).ListUsers(context.Background(), connect.NewRequest(&platformv1.ListUsersRequest{})); err != nil {
		t.Fatalf("full OAuth ListUsers failed: %v", err)
	}
	if _, err = platformv1connect.NewWorkspaceServiceClient(http.DefaultClient, base+"/api", bearerOpt(rwAPIOAuth)).CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "RW OAuth API", Slug: "rw-oauth-api"})); err != nil {
		t.Fatalf("full OAuth CreateWorkspace failed: %v", err)
	}
	if code, body := callMCP(rwMCPOAuth, "workspace_create", map[string]any{"name": "RW OAuth MCP", "slug": "rw-oauth-mcp"}); code != 200 || strings.Contains(body, `"isError":true`) {
		t.Fatalf("full OAuth MCP workspace_create failed: %d %s", code, body)
	}

	// Default read-only PAT.
	roPAT, err := ids.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "ro-pat"}))
	if err != nil {
		t.Fatal(err)
	}
	if len(roPAT.Msg.Token.Scopes) != 2 || roPAT.Msg.Token.Scopes[0] != "workspace:read" || roPAT.Msg.Token.Scopes[1] != "app:read" {
		t.Fatalf("default PAT should be read-only, got %v", roPAT.Msg.Token.Scopes)
	}
	roPATOpt := bearerOpt(roPAT.Msg.Plaintext)
	if _, err = platformv1connect.NewWorkspaceServiceClient(http.DefaultClient, base+"/api", roPATOpt).ListWorkspaces(context.Background(), connect.NewRequest(&platformv1.ListWorkspacesRequest{})); err != nil {
		t.Fatalf("read-only PAT ListWorkspaces failed: %v", err)
	}
	if _, err = platformv1connect.NewWorkspaceServiceClient(http.DefaultClient, base+"/api", roPATOpt).CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "PAT Denied", Slug: "ro-pat-denied"})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "缺少所需权限") {
		t.Fatalf("read-only PAT CreateWorkspace expected permission_denied, got %v", err)
	}
	if code, body := callMCP(roPAT.Msg.Plaintext, "runtime_logs", map[string]any{"workspaceId": workspaceID, "applicationId": appID}); code != 200 || strings.Contains(body, `"isError":true`) {
		t.Fatalf("read-only PAT MCP runtime_logs failed: %d %s", code, body)
	}
	if code, body := callMCP(roPAT.Msg.Plaintext, "workspace_create", map[string]any{"name": "PAT MCP Denied", "slug": "ro-pat-mcp-denied"}); code != 200 || !strings.Contains(body, "PERMISSION_DENIED") || !strings.Contains(body, "缺少所需权限") {
		t.Fatalf("read-only PAT MCP workspace_create not denied: %d %s", code, body)
	}

	// Business-only PAT still cannot create workspaces or users.
	devPAT, err := ids.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "dev-pat", Scopes: []string{"workspace", "app"}}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = platformv1connect.NewIdentityServiceClient(http.DefaultClient, base+"/api", bearerOpt(devPAT.Msg.Plaintext)).CreateUser(context.Background(), connect.NewRequest(&platformv1.CreateUserRequest{Username: "dev-denied-user"})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "platform:write") {
		t.Fatalf("business-only PAT CreateUser should require platform:write, got %v", err)
	}

	// Full admin PAT.
	rwPAT, err := ids.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "rw-pat", Scopes: []string{"workspace", "app", "platform"}}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = platformv1connect.NewIdentityServiceClient(http.DefaultClient, base+"/api", bearerOpt(rwPAT.Msg.Plaintext)).ListUsers(context.Background(), connect.NewRequest(&platformv1.ListUsersRequest{})); err != nil {
		t.Fatalf("full PAT ListUsers failed: %v", err)
	}
	if _, err = platformv1connect.NewWorkspaceServiceClient(http.DefaultClient, base+"/api", bearerOpt(rwPAT.Msg.Plaintext)).CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "RW PAT API", Slug: "rw-pat-api"})); err != nil {
		t.Fatalf("full PAT CreateWorkspace failed: %v", err)
	}
	if code, body := callMCP(rwPAT.Msg.Plaintext, "workspace_create", map[string]any{"name": "RW PAT MCP", "slug": "rw-pat-mcp"}); code != 200 || strings.Contains(body, `"isError":true`) {
		t.Fatalf("full PAT MCP workspace_create failed: %d %s", code, body)
	}
}
