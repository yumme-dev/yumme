package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ory/fosite"
	goredis "github.com/redis/go-redis/v9"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

const baseURL = "https://yumme.example"
const callbackURL = "http://127.0.0.1:45678/callback"
const verifier = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHijklmn"

const (
	developerID = "11"
	viewerID    = "12"
	adminID     = "13"
	workspaceID = "21"
	appID       = "31"
	otherAppID  = "32"
)

func TestFirstPartyOAuthClientHasIndependentNumericPrimaryKey(t *testing.T) {
	e := setup(t)
	var key int64
	if err := e.db.Raw("SELECT id FROM oauth_clients WHERE client_id = ?", CLIClientID).Row().Scan(&key); err != nil || key < 1 {
		t.Fatalf("客户端自增主键=%d err=%v", key, err)
	}
	client, err := e.service.store.GetClient(context.Background(), CLIClientID)
	if err != nil || client.GetID() != CLIClientID {
		t.Fatalf("按 OAuth 客户端标识读取=%v err=%v", client, err)
	}
}

func TestOAuthSessionRejectsMissingGrant(t *testing.T) {
	e := setup(t)
	req := &fosite.Request{ID: "987654321", Client: &fosite.DefaultClient{ID: CLIClientID}, Session: &session{DefaultSession: fosite.DefaultSession{Subject: e.p.UserID}}}
	if err := e.service.store.CreateAccessTokenSession(context.Background(), "missing-grant", req); !errors.Is(err, fosite.ErrNotFound) {
		t.Fatalf("会话必须由应用检查授权归属: %v", err)
	}
}

type environment struct {
	db              *gorm.DB
	service         *Service
	access          *authorization.Access
	identity        *identity.Service
	p, viewer, root authorization.Principal
}

// newTestRedis returns a Redis client when TEST_REDIS_ADDR is set so the
// whole flow suite exercises the real ephemeral store; without it the suite
// falls back to the in-memory TTL store.
func newTestRedis(t *testing.T) *goredis.Client {
	t.Helper()
	address := os.Getenv("TEST_REDIS_ADDR")
	if address == "" {
		return nil
	}
	client := goredis.NewClient(&goredis.Options{Addr: address})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func newTestBox(t *testing.T) *security.SecretBox {
	t.Helper()
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func setup(t *testing.T) *environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, value := range []any{
		&model.User{ID: developerID, Username: "dev", PasswordHash: "hash"}, &model.User{ID: viewerID, Username: "viewer", PasswordHash: "hash"}, &model.User{ID: adminID, Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.Workspace{ID: workspaceID, Name: "空间", Slug: "space"}, &model.WorkspaceMember{WorkspaceID: workspaceID, UserID: developerID, Role: "member"}, &model.WorkspaceMember{WorkspaceID: workspaceID, UserID: viewerID, Role: "member"},
		&model.Application{ID: appID, WorkspaceID: workspaceID, Name: "app"}, &model.Application{ID: otherAppID, WorkspaceID: workspaceID, Name: "other"}, &model.ApplicationMember{WorkspaceID: workspaceID, ApplicationID: appID, UserID: developerID, Role: "developer"}, &model.ApplicationMember{WorkspaceID: workspaceID, ApplicationID: appID, UserID: viewerID, Role: "viewer"},
	} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(db, access, ids, Config{PublicBaseURL: baseURL, HMACSecret: bytes.Repeat([]byte{7}, 32), Redis: newTestRedis(t), Box: newTestBox(t)})
	if err != nil {
		t.Fatal(err)
	}
	access.SetOAuthVerifier(service.VerifyPrincipal)
	return &environment{db: db, service: service, access: access, identity: ids, p: authorization.Principal{UserID: developerID, AuthVersion: 1}, viewer: authorization.Principal{UserID: viewerID, AuthVersion: 1}, root: authorization.Principal{UserID: adminID, AuthVersion: 1}}
}
func authorizeQuery(resource, scopes string) url.Values {
	hash := sha256.Sum256([]byte(verifier))
	return url.Values{"response_type": {"code"}, "client_id": {CLIClientID}, "redirect_uri": {callbackURL}, "scope": {scopes}, "state": {"high-entropy-user-client-state-12345"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "code_challenge_method": {"S256"}, "resource": {resource}}
}
func request(p authorization.Principal, method, target string, form url.Values) *http.Request {
	var req *http.Request
	if form == nil {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Origin", baseURL)
	if method == http.MethodPost {
		req.Header.Set("X-Yumme-Response-Mode", "manual")
	}
	if p.UserID != "" {
		req = req.WithContext(authorization.WithPrincipal(req.Context(), p))
	}
	return req
}
func (e *environment) code(t *testing.T, p authorization.Principal, resource, scopes string, offline bool, days ...string) string {
	t.Helper()
	first := httptest.NewRecorder()
	e.service.Authorize(first, request(p, "GET", baseURL+"/oauth/authorize?"+authorizeQuery(resource, scopes).Encode(), nil))
	if first.Code != http.StatusSeeOther {
		t.Fatalf("authorize=%d %s", first.Code, first.Body.String())
	}
	viewResponse := httptest.NewRecorder()
	viewURL := strings.Replace(first.Header().Get("Location"), "/authorize?", "/oauth/consent?", 1)
	e.service.Consent(viewResponse, request(p, "GET", baseURL+viewURL, nil))
	if viewResponse.Code != 200 {
		t.Fatalf("consent view=%d %s", viewResponse.Code, viewResponse.Body.String())
	}
	var view ConsentView
	if err := json.Unmarshal(viewResponse.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"request_id": {view.RequestID}, "csrf_token": {view.CSRFToken}, "decision": {"allow"}, "scope": view.DefaultScopes}
	if offline {
		form.Set("offline_access", "true")
		if len(days) > 0 {
			form["offline_days"] = days
		}
	}
	consent := httptest.NewRecorder()
	e.service.Consent(consent, request(p, "POST", baseURL+"/oauth/consent", form))
	if consent.Code != 302 && consent.Code != 303 {
		t.Fatalf("consent=%d %s", consent.Code, consent.Body.String())
	}
	redirect, err := url.Parse(consent.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if redirect.Query().Get("iss") != baseURL || redirect.Query().Get("state") != "high-entropy-user-client-state-12345" || redirect.Query().Get("code") == "" {
		t.Fatalf("callback=%s", redirect)
	}
	return redirect.Query().Get("code")
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
}

func (e *environment) token(t *testing.T, form url.Values) (int, tokenResponse) {
	t.Helper()
	w := httptest.NewRecorder()
	e.service.Token(w, request(authorization.Principal{}, "POST", baseURL+"/oauth/token", form))
	var out tokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("token JSON=%s %v", w.Body.String(), err)
	}
	return w.Code, out
}
func exchange(code, resource string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {CLIClientID}, "redirect_uri": {callbackURL}, "code": {code}, "code_verifier": {verifier}, "resource": {resource}}
}
func refresh(token, resource string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "client_id": {CLIClientID}, "refresh_token": {token}, "resource": {resource}}
}

func TestOAuthSwitchAppliesToIssuedToken(t *testing.T) {
	e := setup(t)
	code := e.code(t, e.p, baseURL+"/api", "workspace app offline_access", true)
	status, tokens := e.token(t, exchange(code, baseURL+"/api"))
	if status != 200 || tokens.AccessToken == "" {
		t.Fatalf("token exchange failed: %d", status)
	}
	if err := e.db.Exec("INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_enabled','false')").Error; err != nil {
		t.Fatal(err)
	}
	authenticate := func() error {
		_, err := e.service.Authenticate(context.Background(), tokens.AccessToken, baseURL+"/api")
		return err
	}
	if err := authenticate(); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("disabled OAuth: %v", err)
	}
	if err := e.db.Exec("UPDATE settings SET value = 'true' WHERE scope_type = 'INSTANCE' AND scope_id = 0 AND setting_key = 'auth.oauth_enabled'").Error; err != nil {
		t.Fatal(err)
	}
	if err := authenticate(); err != nil {
		t.Fatalf("re-enabled OAuth: %v", err)
	}
}

func TestOAuthSwitchBlocksNonOfflineConsent(t *testing.T) {
	e := setup(t)
	first := httptest.NewRecorder()
	e.service.Authorize(first, request(e.p, "GET", baseURL+"/oauth/authorize?"+authorizeQuery(baseURL+"/api", "workspace:read app:read").Encode(), nil))
	if first.Code != http.StatusSeeOther {
		t.Fatalf("authorize=%d %s", first.Code, first.Body.String())
	}
	viewResponse := httptest.NewRecorder()
	viewURL := strings.Replace(first.Header().Get("Location"), "/authorize?", "/oauth/consent?", 1)
	e.service.Consent(viewResponse, request(e.p, "GET", baseURL+viewURL, nil))
	if viewResponse.Code != http.StatusOK {
		t.Fatalf("consent view=%d %s", viewResponse.Code, viewResponse.Body.String())
	}
	var view ConsentView
	if err := json.Unmarshal(viewResponse.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	// Disable OAuth after the consent screen was loaded, before non-offline submission.
	if err := e.db.Exec("INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_enabled','false')").Error; err != nil {
		t.Fatal(err)
	}
	form := url.Values{"request_id": {view.RequestID}, "csrf_token": {view.CSRFToken}, "decision": {"allow"}, "scope": view.DefaultScopes}
	consent := httptest.NewRecorder()
	e.service.Consent(consent, request(e.p, "POST", baseURL+"/oauth/consent", form))
	if consent.Code != http.StatusSeeOther || !strings.Contains(consent.Header().Get("Location"), "error=access_denied") {
		t.Fatalf("disabled OAuth allowed non-offline consent: code=%d location=%q body=%s", consent.Code, consent.Header().Get("Location"), consent.Body.String())
	}
	var grants int64
	if err := e.db.Model(&grantRecord{}).Count(&grants).Error; err != nil || grants != 0 {
		t.Fatalf("expected no grants created, got %d (%v)", grants, err)
	}
	// Authorize itself also fails closed when OAuth is disabled.
	blocked := httptest.NewRecorder()
	e.service.Authorize(blocked, request(e.p, "GET", baseURL+"/oauth/authorize?"+authorizeQuery(baseURL+"/api", "workspace:read app:read").Encode(), nil))
	if blocked.Code != http.StatusNotFound {
		t.Fatalf("disabled authorize=%d want=404", blocked.Code)
	}
}

func TestPKCEAuthorizationPersistenceAndAudience(t *testing.T) {
	e := setup(t)
	code := e.code(t, e.p, baseURL+"/api", "workspace app offline_access", true)
	status, tokens := e.token(t, exchange(code, baseURL+"/api"))
	if status != 200 || tokens.AccessToken == "" || tokens.RefreshToken == "" {
		t.Fatalf("token=%d %+v", status, tokens)
	}
	p, err := e.service.Authenticate(context.Background(), tokens.AccessToken, baseURL+"/api")
	if err != nil || p.UserID != developerID || p.AuthKind != "oauth" {
		t.Fatalf("principal=%+v %v", p, err)
	}
	if _, err := e.service.Authenticate(context.Background(), tokens.AccessToken, baseURL+"/mcp"); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("API token可用于MCP: %v", err)
	}
	restarted, err := NewService(e.db, e.access, e.identity, Config{PublicBaseURL: baseURL, HMACSecret: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	e.access.SetOAuthVerifier(restarted.VerifyPrincipal)
	if _, err := restarted.Authenticate(context.Background(), tokens.AccessToken, baseURL+"/api"); err != nil {
		t.Fatalf("重启失效: %v", err)
	}
	var records []protocolRecord
	if err := e.db.Find(&records).Error; err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if bytes.Contains(record.Payload, []byte(tokens.AccessToken)) || bytes.Contains(record.Payload, []byte(tokens.RefreshToken)) || bytes.Contains(record.Payload, []byte(verifier)) {
			t.Fatal("持久化完整凭证或verifier")
		}
	}
	status, replayed := e.token(t, exchange(code, baseURL+"/api"))
	if status == 200 || replayed.Error == "" {
		t.Fatal("授权码重放成功")
	}
	if _, err := restarted.Authenticate(context.Background(), tokens.AccessToken, baseURL+"/api"); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("code重放未撤销族: %v", err)
	}
}
func TestPKCEAndResourceNegativeCases(t *testing.T) {
	e := setup(t)
	for _, kind := range []string{"缺失verifier", "错误verifier", "resource", "redirect", "scope"} {
		t.Run(kind, func(t *testing.T) {
			code := e.code(t, e.p, baseURL+"/api", "workspace:read app:read", false)
			form := exchange(code, baseURL+"/api")
			switch kind {
			case "缺失verifier":
				form.Del("code_verifier")
			case "错误verifier":
				form.Set("code_verifier", strings.Repeat("z", 60))
			case "resource":
				form.Set("resource", baseURL+"/mcp")
			case "redirect":
				form.Set("redirect_uri", "http://127.0.0.1:45678/other")
			case "scope":
				form.Set("scope", "offline_access")
			}
			status, response := e.token(t, form)
			if status == 200 || response.Error == "" {
				t.Fatalf("负向成功: %d %+v", status, response)
			}
			status, response = e.token(t, exchange(code, baseURL+"/api"))
			if status != 200 || response.AccessToken == "" {
				t.Fatalf("失败污染合法code: %d %+v", status, response)
			}
			if response.RefreshToken != "" {
				t.Fatal("未请求offline也发refresh")
			}
		})
	}
}
func TestRefreshReuseConcurrentFamilyAndNoExpansion(t *testing.T) {
	e := setup(t)
	code := e.code(t, e.p, baseURL+"/api", "workspace app offline_access", true)
	status, first := e.token(t, exchange(code, baseURL+"/api"))
	if status != 200 {
		t.Fatalf("initial %+v", first)
	}
	expanded := refresh(first.RefreshToken, baseURL+"/api")
	expanded.Set("scope", "unknown:scope")
	if status, _ := e.token(t, expanded); status == 200 {
		t.Fatal("refresh扩大scope")
	}
	if status, _ := e.token(t, refresh(first.RefreshToken, baseURL+"/mcp")); status == 200 {
		t.Fatal("refresh扩大resource")
	}
	status, second := e.token(t, refresh(first.RefreshToken, baseURL+"/api"))
	if status != 200 || second.RefreshToken == first.RefreshToken || second.RefreshToken == "" {
		t.Fatalf("rotate=%d %+v", status, second)
	}
	if status, _ := e.token(t, refresh(first.RefreshToken, baseURL+"/api")); status == 200 {
		t.Fatal("refresh重用成功")
	}
	if _, err := e.service.Authenticate(context.Background(), second.AccessToken, baseURL+"/api"); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("重用未全族吊销: %v", err)
	}
	// 新授权的同一刷新并发只能一次成功，重用检测使新值也失效。
	code = e.code(t, e.p, baseURL+"/api", "workspace:read app:read offline_access", true)
	_, initial := e.token(t, exchange(code, baseURL+"/api"))
	start := make(chan struct{})
	out := make(chan int, 2)
	var wait sync.WaitGroup
	for i := 0; i < 2; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			status, _ := e.token(t, refresh(initial.RefreshToken, baseURL+"/api"))
			out <- status
		}()
	}
	close(start)
	wait.Wait()
	close(out)
	good := 0
	for status := range out {
		if status == 200 {
			good++
		}
	}
	if good != 1 {
		t.Fatalf("刷新并发成功次数%d", good)
	}
}
func TestOwnershipRevocationAndCurrentRole(t *testing.T) {
	e := setup(t)
	code := e.code(t, e.p, baseURL+"/api", "workspace:read app:read", false)
	_, tokens := e.token(t, exchange(code, baseURL+"/api"))
	p, err := e.service.Authenticate(context.Background(), tokens.AccessToken, baseURL+"/api")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(&model.ApplicationMember{}).Where("application_id = ? AND user_id = ?", appID, developerID).Update("role", "viewer").Error; err != nil {
		t.Fatal(err)
	}
	err = e.access.Do(context.Background(), p, false, func(tx *gorm.DB, current authorization.Principal) error {
		_, _, err := e.access.Application(tx, current, workspaceID, appID, authorization.BuildWrite)
		return err
	})
	if !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("降级后仍构建:%v", err)
	}
	list, err := e.service.ListConnections(context.Background(), e.p)
	if err != nil || len(list) != 1 {
		t.Fatalf("connections %+v %v", list, err)
	}
	if err := e.service.RevokeConnection(context.Background(), e.root, list[0].ID); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("实例admin可撤别人个人授权:%v", err)
	}
	if err := e.service.RevokeConnection(context.Background(), e.p, list[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.Authenticate(context.Background(), tokens.AccessToken, baseURL+"/api"); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("撤销未即时:%v", err)
	}
}
func TestAuthorizeDoesNotTrustHostOrInvalidCallback(t *testing.T) {
	e := setup(t)
	for _, kind := range []string{"缺PKCE", "plain", "无state", "回调"} {
		query := authorizeQuery(baseURL+"/api", "workspace:read app:read")
		switch kind {
		case "缺PKCE":
			query.Del("code_challenge")
		case "plain":
			query.Set("code_challenge_method", "plain")
		case "无state":
			query.Del("state")
		case "回调":
			query.Set("redirect_uri", "https://attacker.example/callback")
		}
		w := httptest.NewRecorder()
		e.service.Authorize(w, request(e.p, "GET", baseURL+"/oauth/authorize?"+query.Encode(), nil))
		if strings.Contains(w.Header().Get("Location"), "/authorize?") {
			t.Fatalf("接受非法授权%s", kind)
		}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "https://attacker.example/.well-known/oauth-authorization-server", nil)
	e.service.Metadata(w, r)
	if strings.Contains(w.Body.String(), "attacker.example") || !strings.Contains(w.Body.String(), baseURL) {
		t.Fatalf("Host污染元数据:%s", w.Body.String())
	}
	anonymous := httptest.NewRecorder()
	e.service.Authorize(anonymous, request(authorization.Principal{}, "GET", baseURL+"/oauth/authorize?"+authorizeQuery(baseURL+"/api", "workspace:read app:read").Encode(), nil))
	if !strings.HasPrefix(anonymous.Header().Get("Location"), "/login?return_request=") {
		t.Fatalf("未保存登录请求:%s", anonymous.Header().Get("Location"))
	}
}
func TestCIMDNetworkRestrictions(t *testing.T) {
	for _, raw := range []string{"http://client.example/meta", "https://127.0.0.1/client.json", "https://[::1]/client.json", "https://169.254.169.254/latest", "https://10.0.0.1/meta", "https://user:pass@client.example/meta"} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		_, err := fetchCIMD(ctx, raw)
		cancel()
		if err == nil {
			t.Fatalf("允许危险CIMD:%s", raw)
		}
	}
	for _, raw := range []string{"127.0.0.1", "10.2.3.4", "169.254.169.254", "100.64.0.1", "192.0.2.1", "::1", "fc00::1", "2001:db8::1"} {
		if publicIP(net.ParseIP(raw)) {
			t.Fatalf("非公网IP通过:%s", raw)
		}
	}
}

func TestOfflineDaysBounds(t *testing.T) {
	for _, values := range [][]string{{"0"}, {"-1"}, {"31"}, {"1.5"}, {"1", "30"}, {""}, {"99999999999999999999999999"}} {
		if _, err := offlineDays(url.Values{"offline_days": values}, 30); err == nil {
			t.Fatalf("accepted %v", values)
		}
	}
	if _, err := offlineDays(url.Values{"offline_days": {"8"}}, 7); err == nil {
		t.Fatal("exceeded instance cap")
	}
	if n, err := offlineDays(nil, 7); err != nil || n != 7 {
		t.Fatal("missing duration did not use instance cap")
	}
}

func TestConsentOfflineDeadline(t *testing.T) {
	e := setup(t)
	resource := baseURL + "/api"
	if err := e.db.Exec(`INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_offline_max_days','14')`).Error; err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		allow bool
		days  []string
		want  time.Duration
	}{
		{true, []string{"7"}, 7 * 24 * time.Hour}, {true, nil, 14 * 24 * time.Hour}, {false, nil, 15 * time.Minute},
	} {
		code := e.code(t, e.p, resource, "workspace:read app:read offline_access", tc.allow, tc.days...)
		status, tokens := e.token(t, exchange(code, resource))
		if status != 200 || (tokens.RefreshToken != "") != tc.allow {
			t.Fatalf("unexpected token response status=%d, offline=%v", status, tc.allow)
		}
		var grant grantRecord
		if err := e.db.Last(&grant).Error; err != nil {
			t.Fatal(err)
		}
		if grant.ExpiresAt.Sub(grant.CreatedAt) != tc.want {
			t.Fatalf("grant lifetime %v", grant.ExpiresAt.Sub(grant.CreatedAt))
		}
		if !tc.allow {
			continue
		}
		if status, next := e.token(t, refresh(tokens.RefreshToken, resource)); status != 200 || next.RefreshToken == "" {
			t.Fatalf("rotation status %d", status)
		}
		var rotated protocolRecord
		if err := e.db.Where("grant_id = ? AND kind = ? AND active = TRUE", grant.ID, "refresh").Last(&rotated).Error; err != nil {
			t.Fatal(err)
		}
		if !rotated.ExpiresAt.Equal(grant.ExpiresAt) {
			t.Fatalf("rotation changed expiry %v vs %v", rotated.ExpiresAt, grant.ExpiresAt)
		}
	}
}

func (e *environment) codeWithScopes(t *testing.T, p authorization.Principal, resource, requestedScopes string, grantedScopes []string, offline string) (int, string, ConsentView) {
	t.Helper()
	first := httptest.NewRecorder()
	e.service.Authorize(first, request(p, "GET", baseURL+"/oauth/authorize?"+authorizeQuery(resource, requestedScopes).Encode(), nil))
	if first.Code != http.StatusSeeOther {
		t.Fatalf("authorize=%d %s", first.Code, first.Body.String())
	}
	viewResponse := httptest.NewRecorder()
	viewURL := strings.Replace(first.Header().Get("Location"), "/authorize?", "/oauth/consent?", 1)
	e.service.Consent(viewResponse, request(p, "GET", baseURL+viewURL, nil))
	if viewResponse.Code != 200 {
		t.Fatalf("consent view=%d %s", viewResponse.Code, viewResponse.Body.String())
	}
	var view ConsentView
	if err := json.Unmarshal(viewResponse.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"request_id": {view.RequestID}, "csrf_token": {view.CSRFToken}, "decision": {"allow"}, "scope": grantedScopes}
	if offline != "" {
		form.Set("offline_access", offline)
	}
	consent := httptest.NewRecorder()
	e.service.Consent(consent, request(p, "POST", baseURL+"/oauth/consent", form))
	if consent.Code != 302 && consent.Code != 303 {
		return consent.Code, "", view
	}
	redirect, err := url.Parse(consent.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return consent.Code, redirect.Query().Get("code"), view
}

func TestOAuthGrantHierarchicalScopesAndConsentRules(t *testing.T) {
	e := setup(t)
	resource := baseURL + "/api"

	// Non-admin CLI default strips platform and enables offline by default.
	statusCode, code, view := e.codeWithScopes(t, e.p, resource, "workspace app platform offline_access", []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppRead, authscope.ScopeAppDeploy}, "true")
	if statusCode != 303 && statusCode != 302 {
		t.Fatalf("expected redirect, got %d", statusCode)
	}
	if !view.DefaultOffline || authscope.HasPlatformScope(view.AllowedScopes) || !slices.Equal(view.DefaultScopes, []string{authscope.ScopeWorkspace, authscope.ScopeApp}) {
		t.Fatalf("unexpected non-admin consent view: %+v", view)
	}
	status, tokens := e.token(t, exchange(code, resource))
	if status != 200 || tokens.Scope != "workspace:read app:read app:deploy offline_access" {
		t.Fatalf("token response mismatch: status=%d tokens=%+v", status, tokens)
	}
	var grant grantRecord
	if err := e.db.Last(&grant).Error; err != nil {
		t.Fatal(err)
	}
	wantScopes := []string{authscope.ScopeWorkspaceRead, authscope.ScopeAppRead, authscope.ScopeAppDeploy}
	if !slices.Equal(authscope.BusinessScopes(grant.Scopes), wantScopes) {
		t.Fatalf("grant.Scopes=%v want %v", grant.Scopes, wantScopes)
	}
	var auditCount int64
	if err := e.db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ?", "account.oauth.authorize", strconv.FormatInt(grant.ID, 10)).Count(&auditCount).Error; err != nil || auditCount != 1 {
		t.Fatalf("oauth audit mismatch: count=%d err=%v", auditCount, err)
	}
	p, err := e.service.Authenticate(context.Background(), tokens.AccessToken, resource)
	if err != nil || !p.HasScope(authscope.ScopeAppDeploy) || p.HasScope(authscope.ScopeAppConfig) || p.HasScope(authscope.ScopePlatformRead) {
		t.Fatalf("principal mismatch: p=%+v err=%v", p, err)
	}
	status, next := e.token(t, refresh(tokens.RefreshToken, resource))
	if status != 200 || next.Scope != tokens.Scope {
		t.Fatalf("refreshed token mismatch: status=%d next=%+v want=%q", status, next, tokens.Scope)
	}
	refreshedPrincipal, err := e.service.Authenticate(context.Background(), next.AccessToken, resource)
	if err != nil || !slices.Equal(refreshedPrincipal.Scopes, wantScopes) {
		t.Fatalf("refresh changed scopes: p=%+v err=%v want=%v", refreshedPrincipal, err, wantScopes)
	}

	// Refreshing with only offline_access (no business scopes) fails without burning the refresh token.
	zeroBizForm := refresh(next.RefreshToken, resource)
	zeroBizForm.Set("scope", OfflineAccess)
	if st, body := e.token(t, zeroBizForm); st != http.StatusBadRequest || body.Error != "invalid_scope" {
		t.Fatalf("expected invalid_scope for zero business scope refresh, got status=%d body=%+v", st, body)
	}

	// Refreshing with a scope not granted to this grant fails without burning the refresh token.
	expandForm := refresh(next.RefreshToken, resource)
	expandForm.Set("scope", authscope.ScopeAppConfig)
	if st, body := e.token(t, expandForm); st != http.StatusBadRequest || body.Error != "invalid_scope" {
		t.Fatalf("expected invalid_scope for expanded refresh scope, got status=%d body=%+v", st, body)
	}

	// Refreshing with a valid subset succeeds; Principal.Scopes must match the response scope returned by Fosite.
	subsetForm := refresh(next.RefreshToken, resource)
	subsetForm.Set("scope", authscope.ScopeAppRead)
	status, narrowed := e.token(t, subsetForm)
	if status != http.StatusOK || narrowed.AccessToken == "" {
		t.Fatalf("subset refresh failed: status=%d body=%+v", status, narrowed)
	}
	wantNarrowed, err := authscope.Canonicalize(authscope.BusinessScopes(splitScopes(narrowed.Scope)))
	if err != nil {
		t.Fatalf("canonicalize narrowed scope %q: %v", narrowed.Scope, err)
	}
	narrowedPrincipal, err := e.service.Authenticate(context.Background(), narrowed.AccessToken, resource)
	if err != nil || !slices.Equal(narrowedPrincipal.Scopes, wantNarrowed) {
		t.Fatalf("refresh principal mismatch: p=%+v want=%v err=%v", narrowedPrincipal, wantNarrowed, err)
	}

	// Non-admin trying to escalate to platform scope is denied.
	if st, _, _ := e.codeWithScopes(t, e.p, resource, "workspace app", []string{authscope.ScopePlatformRead}, ""); st != 403 {
		t.Fatalf("expected 403 for platform escalation, got %d", st)
	}

	// Invalid offline_access values are rejected strictly.
	for _, badOffline := range []string{"1", "yes"} {
		if st, _, _ := e.codeWithScopes(t, e.p, resource, "workspace app offline_access", []string{authscope.ScopeAppRead}, badOffline); st != 403 {
			t.Fatalf("expected 403 for invalid offline_access=%q, got %d", badOffline, st)
		}
	}

	// Admin consent retains platform scopes when requested.
	st, adminCode, adminView := e.codeWithScopes(t, e.root, resource, "workspace app platform", []string{authscope.ScopePlatformRead}, "")
	if st != 303 && st != 302 || !authscope.HasPlatformScope(adminView.AllowedScopes) {
		t.Fatalf("admin consent failed: status=%d view=%+v", st, adminView)
	}
	status, adminTok := e.token(t, exchange(adminCode, resource))
	if status != 200 || adminTok.Scope != "platform:read" {
		t.Fatalf("admin token mismatch: status=%d tok=%+v", status, adminTok)
	}
}
