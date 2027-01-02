package server

// Wave 1C（v0.4.0）装配接线集成测试：全部走真实 openWithDatabase 装配（真实
// PostgreSQL + Redis + 内存对象存储），覆盖空间归档事务清理与失败回滚、归档
// 与并发写入的竞态不变量、应用删除（立即与异步）对共享变量授权表的清理、
// 共享变量占用环境的删除拒绝、零预言机敏感变量预览、备份冻结发布环境接线、
// OpenAPI 3.1.0 文档路由、通知 outbox 投递、仓库删除守卫，以及经同一装配
// platformops 服务的多集群平台运维（ConnectRPC 与 MCP 同源实例）。

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/domains/notification"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"gorm.io/gorm"
)

// v040Resolver answers every hostname with the loopback address so the
// compiled netguard policy exercises its resolver-validated allowlist path
// against httptest webhook receivers.
type v040Resolver struct{}

func (v040Resolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
}

// v040LoopbackPolicy un-blocks the loopback range (plus plain HTTP) for the
// notification and storage purposes only, so assembled webhook channels can
// deliver to httptest targets. Registry and SMTP stay fail-closed on purpose.
func v040LoopbackPolicy() *netguard.Policy {
	loopback := netip.MustParsePrefix("127.0.0.0/8")
	hosts := []string{"127.0.0.1", "localhost"}
	return netguard.NewPolicy(&netguard.Config{
		Allowlists: map[netguard.Purpose]netguard.Allowlist{
			netguard.PurposeNotification: {PrivateHosts: hosts, PrivateCIDRs: []netip.Prefix{loopback}, AllowHTTP: true},
			netguard.PurposeStorage:      {PrivateHosts: hosts, PrivateCIDRs: []netip.Prefix{loopback}, AllowHTTP: true},
		},
		Resolver: v040Resolver{},
	})
}

// v040Bootstrap carries the assembled server plus the logged-in admin surface.
// It always creates one workspace + application (like openWiringFixture) so
// seedExecutionFixture can be reused unchanged.
type v040Bootstrap struct {
	product   *Server
	base      string
	client    *http.Client
	csrf      connect.ClientOption
	csrfToken string
	masterKey string
	admin     authorization.Principal
	ws, app   string
}

// openV040Bootstrap assembles the production server (loopback net policy,
// optional worker CA), initializes the instance admin and starts the real
// HTTP surface with the bootstrap admin logged in.
func openV040Bootstrap(t *testing.T, withWorkerCA bool, mutate func(*Config)) v040Bootstrap {
	t.Helper()
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis == "" {
		t.Skip("未设置TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	web := httptest.NewUnstartedServer(nil)
	base := "http://" + web.Listener.Addr().String()
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{byte(67)}, 32))
	config := Config{RedisAddress: redis, PublicBaseURL: base, MasterKey: key, SourceStore: testkit.NewMemoryObjectStore(), AllowLocalHTTP: true, NetPolicy: v040LoopbackPolicy()}
	if err := db.Exec(`INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_enabled','false')`).Error; err != nil {
		t.Fatal(err)
	}
	if withWorkerCA {
		caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "v040-worker-ca"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
		der, err := x509.CreateCertificate(rand.Reader, template, template, &caKey.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(caKey)
		if err != nil {
			t.Fatal(err)
		}
		directory := t.TempDir()
		caPath, keyPath := filepath.Join(directory, "ca.pem"), filepath.Join(directory, "ca-key.pem")
		if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
			t.Fatal(err)
		}
		config.WorkerCACertificatePath, config.WorkerCAPrivateKeyPath = caPath, keyPath
	}
	if mutate != nil {
		mutate(&config)
	}
	product, err := openWithDatabase(context.Background(), db, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = product.Close() })
	var suffix [4]byte
	if _, err = rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	username := fmt.Sprintf("v040-%x", suffix)
	remoteAddr := fmt.Sprintf("[2001:db8:v040::%x:%x]:5000", suffix[:2], suffix[2:])
	admin, err := product.Identity.InitializeAdmin(context.Background(), username, "safe-integration-password")
	if err != nil {
		t.Fatal(err)
	}
	web.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = remoteAddr
		product.Handler.ServeHTTP(w, r)
	})
	web.Start()
	t.Cleanup(web.Close)
	client, csrf := v040Login(t, base, username, "safe-integration-password")
	bootstrap := v040Bootstrap{
		product: product, base: base, client: client, csrf: csrf,
		csrfToken: v040CSRFToken(t, client, base), masterKey: key,
		admin: authorization.Principal{UserID: admin.ID, AuthVersion: admin.AuthVersion, InstanceAdmin: true},
	}
	workspaces := platformv1connect.NewWorkspaceServiceClient(client, base+"/api", csrf)
	createdSpace, err := workspaces.CreateWorkspace(context.Background(), connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: "v040空间", Slug: "v040space"}))
	if err != nil {
		t.Fatal(err)
	}
	applications := platformv1connect.NewApplicationServiceClient(client, base+"/api", csrf)
	createdApp, err := applications.CreateApplication(context.Background(), connect.NewRequest(&platformv1.CreateApplicationRequest{WorkspaceId: createdSpace.Msg.Workspace.Id, Name: "v040-app", IdempotencyKey: "create-v040"}))
	if err != nil {
		t.Fatal(err)
	}
	bootstrap.ws, bootstrap.app = createdSpace.Msg.Workspace.Id, createdApp.Msg.Application.Id
	return bootstrap
}

// v040Login opens a fresh cookie session for one account and returns the
// client plus its CSRF interceptor.
func v040Login(t *testing.T, base, username, password string) (*http.Client, connect.ClientOption) {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	csrf := v040CSRFInterceptor(client, base)
	identity := platformv1connect.NewIdentityServiceClient(client, base+"/api", csrf)
	if _, err := identity.Login(context.Background(), connect.NewRequest(&platformv1.LoginRequest{Username: username, Password: password})); err != nil {
		t.Fatal(err)
	}
	return client, csrf
}

// v040CSRFToken re-reads the current CSRF token for raw HTTP calls.
func v040CSRFToken(t *testing.T, client *http.Client, base string) string {
	t.Helper()
	response, err := client.Get(base + "/auth/csrf")
	if err != nil {
		t.Fatal(err)
	}
	var bootstrap struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err = json.NewDecoder(response.Body).Decode(&bootstrap); err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	return bootstrap.CSRFToken
}

// v040CSRFInterceptor mirrors testCSRFInterceptor for arbitrary clients.
func v040CSRFInterceptor(client *http.Client, base string) connect.ClientOption {
	request, _ := http.NewRequest(http.MethodGet, base+"/auth/csrf", nil)
	response, err := client.Do(request)
	if err != nil {
		return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
			return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
				return next(ctx, r)
			}
		}))
	}
	var bootstrap struct {
		CSRFToken string `json:"csrfToken"`
	}
	_ = json.NewDecoder(response.Body).Decode(&bootstrap)
	_ = response.Body.Close()
	return connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			r.Header().Set("X-CSRF-Token", bootstrap.CSRFToken)
			return next(ctx, r)
		}
	}))
}

// v040Fixture bridges the bootstrap into the shared wiringFixture shape so
// seedExecutionFixture can be reused unchanged.
func (b v040Bootstrap) fixture() wiringFixture {
	return wiringFixture{product: b.product, base: b.base, client: b.client, csrf: b.csrf, csrfToken: b.csrfToken, masterKey: b.masterKey, ws: b.ws, app: b.app}
}

// v040VariableRow is the minimal shared_variables projection the assertions
// read back from the assembled database.
type v040VariableRow struct {
	ID                string   `gorm:"column:id"`
	ScopeType         string   `gorm:"column:scope_type"`
	ScopeID           int64    `gorm:"column:scope_id"`
	EnvironmentID     int64    `gorm:"column:environment_id"`
	Name              string   `gorm:"column:name"`
	Sensitive         bool     `gorm:"column:sensitive"`
	ConsumerScopeMode string   `gorm:"column:consumer_scope_mode"`
	AllowedTargetIDs  []string `gorm:"column:allowed_target_ids;serializer:json;type:jsonb"`
	Revision          int64    `gorm:"column:revision"`
}

func (v040VariableRow) TableName() string { return "shared_variables" }

// v040ChannelRow is the minimal notification_channels projection for cleanup
// assertions.
type v040ChannelRow struct {
	ID           int64    `gorm:"column:id"`
	ScopeMode    string   `gorm:"column:scope_mode"`
	WorkspaceIDs []string `gorm:"column:workspace_ids;serializer:json;type:jsonb"`
	Revision     int64    `gorm:"column:revision"`
}

func (v040ChannelRow) TableName() string { return "notification_channels" }

func v040Variable(t *testing.T, db *gorm.DB, name string) v040VariableRow {
	t.Helper()
	var row v040VariableRow
	if err := db.Where("name = ?", name).Order("id ASC").Take(&row).Error; err != nil {
		t.Fatalf("读取共享变量 %s: %v", name, err)
	}
	return row
}

func v040AllowlistContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

// —— 1. OpenAPI 3.1.0 文档路由 ——

func TestV040OpenAPIDocumentWiring(t *testing.T) {
	b := openV040Bootstrap(t, true, nil)
	// GET：200 + application/json + 强 ETag。
	response, err := b.client.Get(b.base + "/api/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/openapi.json = %d", response.StatusCode)
	}
	if got := response.Header.Get("Content-Type"); !strings.Contains(got, "application/json") {
		t.Fatalf("Content-Type = %q", got)
	}
	etag := response.Header.Get("ETag")
	sum := sha256.Sum256(body)
	if etag != `"`+hex.EncodeToString(sum[:])+`"` {
		t.Fatalf("unexpected SHA-256 ETag: %q", etag)
	}
	if etag == "" {
		t.Fatal("缺少 ETag")
	}
	var document struct {
		OpenAPI string `json:"openapi"`
		Info    struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
		Servers []struct {
			URL string `json:"url"`
		} `json:"servers"`
		Paths map[string]json.RawMessage `json:"paths"`
	}
	if err = json.Unmarshal(body, &document); err != nil {
		t.Fatalf("文档不是合法 JSON: %v", err)
	}
	if document.OpenAPI != "3.1.0" {
		t.Fatalf("openapi = %q", document.OpenAPI)
	}
	if document.Info.Title != "Yumme Platform API" || document.Info.Version == "" {
		t.Fatalf("info = %+v", document.Info)
	}
	if len(document.Servers) != 1 || document.Servers[0].URL != b.base {
		t.Fatalf("servers = %+v", document.Servers)
	}
	serverURL := strings.TrimRight(document.Servers[0].URL, "/")
	joined := string(body)
	for _, service := range []string{"NotificationService", "StorageTargetService", "SharedVariableService", "InventoryService", "RuntimeConfigService", "BuildSecretService", "IdentityService", "BackupService", "SourceService", "DeploymentService", "OAuthAdminService", "GitSourceService", "WorkspaceService", "ApplicationService", "EnrollmentService", "AuditService", "CatalogService", "BuildService"} {
		if !strings.Contains(joined, service) {
			t.Fatalf("文档缺少服务 %s", service)
		}
	}
	if strings.Contains(joined, "WorkerGateway") {
		t.Fatal("文档不得包含 WorkerGateway")
	}
	// 关键非 Connect 端点也要出现在 ExtraRoutes 文档里。
	uploadPath := "/transfer/w/{workspace}/apps/{app}/uploads/{upload}"
	backupPath := "/transfer/w/{workspace}/apps/{app}/deployments/{deployment}/backups/{backup}"
	terminalPath := "/ws/workspaces/{workspace}/apps/{app}/terminal"
	tunnelPath := "/ws/workspaces/{workspace}/apps/{app}/tunnel"
	for _, path := range []string{"/api/openapi.json", uploadPath, backupPath, terminalPath, tunnelPath, "/mcp", "/auth/csrf", "/auth/oidc/status", "/auth/oidc/start", "/webhooks/git/{token}", "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-authorization-server"} {
		if _, ok := document.Paths[path]; !ok {
			t.Fatalf("文档缺少关键端点 %s", path)
		}
	}
	var contract map[string]any
	if err := json.Unmarshal(body, &contract); err != nil {
		t.Fatal(err)
	}
	components := contract["components"].(map[string]any)
	schemes := components["securitySchemes"].(map[string]any)
	if got := schemes["sessionCookie"].(map[string]any)["name"]; got != "yumme_session" {
		t.Fatalf("cookie name = %v", got)
	}
	// Dual-auth routes must advertise both sessionCookie and bearerAuth.
	for _, tc := range []struct {
		path   string
		method string
	}{
		{uploadPath, "put"},
		{backupPath, "get"},
		{terminalPath, "get"},
		{tunnelPath, "get"},
	} {
		var item map[string]struct {
			Security []map[string][]string `json:"security"`
		}
		if err := json.Unmarshal(document.Paths[tc.path], &item); err != nil {
			t.Fatal(err)
		}
		security := item[tc.method].Security
		hasCookie, hasBearer := false, false
		for _, entry := range security {
			if _, ok := entry["sessionCookie"]; ok {
				hasCookie = true
			}
			if _, ok := entry["bearerAuth"]; ok {
				hasBearer = true
			}
		}
		if !hasCookie || !hasBearer || len(security) != 2 {
			t.Fatalf("%s %s security = %v, want sessionCookie + bearerAuth", strings.ToUpper(tc.method), tc.path, security)
		}
	}
	var tunnel struct {
		Get struct {
			Parameters []struct {
				Name     string `json:"name"`
				In       string `json:"in"`
				Required bool   `json:"required"`
			} `json:"parameters"`
		} `json:"get"`
	}
	if err := json.Unmarshal(document.Paths[tunnelPath], &tunnel); err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, p := range tunnel.Get.Parameters {
		if p.In == "query" {
			if p.Name == "port" && p.Required {
				found[p.Name] = true
			}
			if (p.Name == "deployment" || p.Name == "env" || p.Name == "environment_id") && !p.Required {
				found[p.Name] = true
			}
		}
	}
	if !found["port"] || !found["deployment"] || !found["env"] || !found["environment_id"] {
		t.Fatalf("tunnel parameters = %+v", tunnel.Get.Parameters)
	}
	// Verify explicit anonymous and optional-auth RPC security declarations.
	rawSecurity := func(docPath string) string {
		t.Helper()
		var op struct {
			Post struct {
				Security json.RawMessage `json:"security"`
			} `json:"post"`
		}
		raw, ok := document.Paths[docPath]
		if !ok {
			t.Fatalf("missing path %s in OpenAPI document", docPath)
		}
		if err := json.Unmarshal(raw, &op); err != nil {
			t.Fatal(err)
		}
		return string(op.Post.Security)
	}
	publicOIDCPath := "/api/platform.v1.OAuthAdminService/ListPublicOIDCProviders"
	if got := rawSecurity(publicOIDCPath); got != "[]" {
		t.Fatalf("%s security = %q, want []", publicOIDCPath, got)
	}
	getSessionPath := "/api/platform.v1.IdentityService/GetSession"
	if got := rawSecurity(getSessionPath); got != `[{},{"bearerAuth":[]},{"sessionCookie":[]}]` {
		t.Fatalf("%s security = %q, want [{},{\"bearerAuth\":[]},{\"sessionCookie\":[]}]", getSessionPath, got)
	}
	sessionOnlyMethods := []string{"BeginTOTPSetup", "ConfirmTOTPSetup", "DisableTOTP", "ResetUserTOTP", "CreateAccessToken", "ListAccessTokens", "RevokeAccessToken", "ChangePassword", "Logout"}
	anonAuthMethods := []string{"Login", "CompletePasswordReset", "VerifyLoginTOTP"}
	for _, method := range append(append([]string{}, anonAuthMethods...), sessionOnlyMethods...) {
		docPath := "/api/platform.v1.IdentityService/" + method
		var operation struct {
			Post struct {
				Security []map[string][]string `json:"security"`
			} `json:"post"`
		}
		if err := json.Unmarshal(document.Paths[docPath], &operation); err != nil {
			t.Fatal(err)
		}
		security := operation.Post.Security
		if method == "Login" || method == "CompletePasswordReset" || method == "VerifyLoginTOTP" {
			if rawSecurity(docPath) != "[]" {
				t.Fatalf("%s security = %s, want []", method, rawSecurity(docPath))
			}
			continue
		}
		if len(security) != 1 {
			t.Fatalf("%s security = %v", method, security)
		}
		if _, ok := security[0]["sessionCookie"]; !ok {
			t.Fatalf("%s security = %v", method, security)
		}
	}
	identity := platformv1connect.NewIdentityServiceClient(b.client, b.base+"/api", b.csrf)
	fullPAT, err := identity.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "openapi-contract-full", Scopes: []string{"workspace", "app", "app:secret", "platform"}}))
	if err != nil {
		t.Fatal(err)
	}
	lowPAT, err := identity.CreateAccessToken(context.Background(), connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "openapi-contract-low", Scopes: []string{"workspace:read"}}))
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	anonymous := &http.Client{Jar: jar}
	anonymousCSRF := v040CSRFToken(t, anonymous, b.base)
	requestRPC := func(docPath string, client *http.Client, bearerToken string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, serverURL+docPath, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		csrf := b.csrfToken
		if client == anonymous {
			csrf = anonymousCSRF
		}
		req.Header.Set("X-CSRF-Token", csrf)
		if bearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+bearerToken)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	// Anonymous 200 for GetSession and ListPublicOIDCProviders.
	for _, docPath := range []string{getSessionPath, publicOIDCPath} {
		if status := requestRPC(docPath, anonymous, ""); status != http.StatusOK {
			t.Errorf("anonymous %s: got %d, want 200", docPath, status)
		}
	}
	// Anonymous Login / VerifyLoginTOTP / CompletePasswordReset must be reachable.
	for _, method := range anonAuthMethods {
		docPath := "/api/platform.v1.IdentityService/" + method
		if status := requestRPC(docPath, anonymous, ""); status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusInternalServerError {
			t.Errorf("anonymous %s: %d", docPath, status)
		}
	}
	// All 9 session-only RPCs reject Bearer with 403.
	for _, method := range sessionOnlyMethods {
		docPath := "/api/platform.v1.IdentityService/" + method
		if status := requestRPC(docPath, anonymous, fullPAT.Msg.Plaintext); status != http.StatusForbidden {
			t.Errorf("bearer %s: got %d, want 403", docPath, status)
		}
	}
	const sessionPath = "/api/platform.v1.IdentityService/ListAccessTokens"
	if status := requestRPC(sessionPath, b.client, ""); status != http.StatusOK {
		t.Errorf("cookie %s: %d", sessionPath, status)
	}
	const sharedPath = "/api/platform.v1.WorkspaceService/ListWorkspaces"
	if _, ok := document.Paths[sharedPath]; !ok {
		t.Fatalf("missing %s", sharedPath)
	}
	var shared struct {
		Post struct {
			Security []map[string][]string `json:"security"`
		} `json:"post"`
	}
	if err := json.Unmarshal(document.Paths[sharedPath], &shared); err != nil {
		t.Fatal(err)
	}
	if len(shared.Post.Security) != 2 {
		t.Fatalf("shared security: %v", shared.Post.Security)
	}
	for _, tc := range []struct {
		client *http.Client
		token  string
	}{{b.client, ""}, {anonymous, fullPAT.Msg.Plaintext}} {
		if status := requestRPC(sharedPath, tc.client, tc.token); status != http.StatusOK {
			t.Errorf("shared auth bearer=%v: %d", tc.token != "", status)
		}
	}
	// Discriminative dual-auth matrix across upload, backup download, terminal WS, and tunnel WS.
	doRoute := func(method, docPath, bodyContent string, client *http.Client, bearerToken string) int {
		t.Helper()
		var bodyReader io.Reader
		if bodyContent != "" {
			bodyReader = strings.NewReader(bodyContent)
		}
		req, err := http.NewRequest(method, serverURL+docPath, bodyReader)
		if err != nil {
			t.Fatal(err)
		}
		if method == http.MethodPut {
			req.Header.Set("Content-Type", "application/gzip")
		}
		csrf := b.csrfToken
		if client == anonymous {
			csrf = anonymousCSRF
		}
		req.Header.Set("X-CSRF-Token", csrf)
		if bearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+bearerToken)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}
	assertReachesHandler := func(label string, status int) {
		t.Helper()
		switch status {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed:
			t.Errorf("%s: got %d, expected handler status (not 401/403/404/405)", label, status)
		}
	}
	// Seed a source upload per credential and a runtime deployment target so
	// full-scope Bearer and Cookie requests pass auth/scope and reach the real
	// handlers with discriminative non-401/403/404/405 status codes.
	sourcesClient := platformv1connect.NewSourceServiceClient(b.client, b.base+"/api", b.csrf)
	uploadPayload := "not-gzip"
	uploadDigest := sha256.Sum256([]byte(uploadPayload))
	uploadSHA := hex.EncodeToString(uploadDigest[:])
	bearerUpload, err := sourcesClient.CreateSourceUpload(context.Background(), connect.NewRequest(&platformv1.CreateSourceUploadRequest{WorkspaceId: b.ws, ApplicationId: b.app, Size: int64(len(uploadPayload)), Sha256: uploadSHA}))
	if err != nil {
		t.Fatal(err)
	}
	cookieUpload, err := sourcesClient.CreateSourceUpload(context.Background(), connect.NewRequest(&platformv1.CreateSourceUploadRequest{WorkspaceId: b.ws, ApplicationId: b.app, Size: int64(len(uploadPayload)), Sha256: uploadSHA}))
	if err != nil {
		t.Fatal(err)
	}
	contractCluster, err := b.product.Inventory.CreateCluster(context.Background(), b.admin, inventory.ClusterInput{Name: "contract-cluster", WorkerID: "contract-worker", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	var contractEnvID string
	if err := b.product.DB.Raw(`INSERT INTO environments (slug, name, is_default, build_cluster_id, registry_id, base_domain, sort_order) VALUES ('contract', 'contract', false, ?, 1, 'contract.example.com', 99) RETURNING id`, contractCluster.ID).Scan(&contractEnvID).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.product.DB.Exec(`INSERT INTO application_environments (workspace_id, application_id, environment_id) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, b.ws, b.app, contractEnvID).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.product.DB.Exec(`INSERT INTO application_deployments (workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix) VALUES (?, ?, ?, ?, 'default', 'Default', 'cc0001') ON CONFLICT DO NOTHING`, b.ws, b.app, contractEnvID, contractCluster.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.product.DB.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, desired_state, observed_state) VALUES (?, ?, ?, (SELECT id FROM application_deployments WHERE application_id=? AND environment_id=? AND slug='default' ORDER BY id LIMIT 1), 'default', ?, 'contract-worker', 'uid-contract', 1, 'HTTP', 'contract.apps.example.com', 'RUN', 'RUNNING') ON CONFLICT (deployment_id) DO NOTHING`, b.ws, b.app, contractEnvID, b.app, contractEnvID, contractCluster.ID).Error; err != nil {
		t.Fatal(err)
	}
	// Build concrete paths from the OpenAPI path templates.
	uploadBearerConcrete := strings.NewReplacer("{workspace}", b.ws, "{app}", b.app, "{upload}", bearerUpload.Msg.Upload.Id).Replace(uploadPath)
	uploadCookieConcrete := strings.NewReplacer("{workspace}", b.ws, "{app}", b.app, "{upload}", cookieUpload.Msg.Upload.Id).Replace(uploadPath)
	backupConcrete := strings.NewReplacer("{workspace}", b.ws, "{app}", b.app, "{deployment}", "invalid-id", "{backup}", "invalid-id").Replace(backupPath)
	terminalConcrete := strings.NewReplacer("{workspace}", b.ws, "{app}", b.app).Replace(terminalPath) + "?env=contract&deployment=default"
	tunnelConcrete := strings.NewReplacer("{workspace}", b.ws, "{app}", b.app).Replace(tunnelPath) + "?port=5432&env=contract&deployment=default"
	matrix := []struct {
		name       string
		method     string
		bearerPath string
		cookiePath string
		body       string
	}{
		{"upload", http.MethodPut, uploadBearerConcrete, uploadCookieConcrete, "not-gzip"},
		{"backup-download", http.MethodGet, backupConcrete, backupConcrete, ""},
		{"terminal-ws", http.MethodGet, terminalConcrete, terminalConcrete, ""},
		{"tunnel-ws", http.MethodGet, tunnelConcrete, tunnelConcrete, ""},
	}
	for _, tc := range matrix {
		if status := doRoute(tc.method, tc.bearerPath, tc.body, anonymous, ""); status != http.StatusUnauthorized {
			t.Errorf("%s anonymous: got %d, want 401", tc.name, status)
		}
		if status := doRoute(tc.method, tc.bearerPath, tc.body, anonymous, lowPAT.Msg.Plaintext); status != http.StatusForbidden {
			t.Errorf("%s low-scope bearer: got %d, want 403", tc.name, status)
		}
		bearerStatus := doRoute(tc.method, tc.bearerPath, tc.body, anonymous, fullPAT.Msg.Plaintext)
		assertReachesHandler(tc.name+" full-scope bearer", bearerStatus)
		cookieStatus := doRoute(tc.method, tc.cookiePath, tc.body, b.client, "")
		assertReachesHandler(tc.name+" cookie", cookieStatus)
		if bearerStatus != cookieStatus {
			t.Errorf("%s: bearer status %d != cookie status %d", tc.name, bearerStatus, cookieStatus)
		}
	}
	// 条件请求：If-None-Match 命中 ETag → 304。
	request, _ := http.NewRequest(http.MethodGet, b.base+"/api/openapi.json", nil)
	request.Header.Set("If-None-Match", etag)
	notModified, err := b.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = notModified.Body.Close()
	if notModified.StatusCode != http.StatusNotModified {
		t.Fatalf("If-None-Match = %d", notModified.StatusCode)
	}
	// HEAD 与 GET 同路由。
	headRequest, _ := http.NewRequest(http.MethodHead, b.base+"/api/openapi.json", nil)
	head, err := b.client.Do(headRequest)
	if err != nil {
		t.Fatal(err)
	}
	headBody, err := io.ReadAll(head.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = head.Body.Close()
	if len(headBody) != 0 {
		t.Fatal("HEAD returned a body")
	}
	if head.StatusCode != http.StatusOK || head.Header.Get("ETag") == "" {
		t.Fatalf("HEAD /api/openapi.json = %d etag=%q", head.StatusCode, head.Header.Get("ETag"))
	}
}

// —— 1b. VictoriaLogs / VictoriaMetrics 部分配置独立回退 ——

func TestV040VictoriaPartialURLFallback(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(stub.Close)

	t.Run("only metrics URL falls back logs to memory", func(t *testing.T) {
		b := openV040Bootstrap(t, false, func(cfg *Config) {
			cfg.VictoriaMetricsURL = stub.URL
			cfg.VictoriaLogsURL = ""
		})
		// Insert a minimal build row so ReadBuildLogs reaches logStore instead of stopping at not_found.
		var buildID string
		if err := b.product.DB.Raw(`
			INSERT INTO builds (
				workspace_id, application_id, actor_id, actor_auth_version,
				source_type, git_repo_url, config_revision, config_snapshot,
				policy_revision, registry_id, repository, platform,
				state, deadline_at
			)
			VALUES (?, ?, ?, ?, 'GIT', 'https://example.com/repo.git', 0, '{}'::jsonb, 1, 1, 'registry.example/app', 'linux/amd64', 'FAILED', now() + interval '10 minutes')
			RETURNING id
		`, b.ws, b.app, b.admin.UserID, b.admin.AuthVersion).Scan(&buildID).Error; err != nil {
			t.Fatalf("insert build fixture: %v", err)
		}
		builds := platformv1connect.NewBuildServiceClient(b.client, b.base+"/api", b.csrf)
		if _, err := builds.ReadBuildLogs(context.Background(), connect.NewRequest(&platformv1.ReadBuildLogsRequest{
			WorkspaceId:   b.ws,
			ApplicationId: b.app,
			BuildId:       buildID,
		})); err != nil {
			t.Fatalf("ReadBuildLogs failed with partial VictoriaMetricsURL: %v", err)
		}
	})

	t.Run("only logs URL falls back metrics and node metrics to memory", func(t *testing.T) {
		b := openV040Bootstrap(t, false, func(cfg *Config) {
			cfg.VictoriaLogsURL = stub.URL
			cfg.VictoriaMetricsURL = ""
		})
		inv := platformv1connect.NewInventoryServiceClient(b.client, b.base+"/api", b.csrf)
		cluster, err := b.product.Inventory.CreateCluster(context.Background(), b.admin, inventory.ClusterInput{
			Name:     "partial-vm-cluster",
			WorkerID: "partial-vm-worker",
			Capacity: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := inv.GetClusterNodeMetrics(context.Background(), connect.NewRequest(&platformv1.GetClusterNodeMetricsRequest{
			ClusterId:   cluster.ID,
			MachineName: "node-1",
			Window:      "1h",
		}))
		if err != nil {
			t.Fatalf("GetClusterNodeMetrics failed with partial VictoriaLogsURL: %v", err)
		}
		if resp.Msg == nil {
			t.Fatal("nil GetClusterNodeMetrics response")
		}
	})
}

// —— 2. 空间归档的事务性清理 ——

func TestV040WorkspaceArchiveTransactionalCleanup(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin
	workspaces := platformv1connect.NewWorkspaceServiceClient(b.client, b.base+"/api", b.csrf)
	applications := platformv1connect.NewApplicationServiceClient(b.client, b.base+"/api", b.csrf)

	// 种子：INSTANCE 敏感变量（SELECTED_WORKSPACES 白名单）、INSTANCE 应用白名单
	// 变量（SELECTED_APPS）、WORKSPACE 私有变量，以及 SELECTED_WORKSPACES 通知渠道。
	secret := "v040-secret-value"
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "V040_WSSEL", Sensitive: true, Value: &secret, ConsumerScopeMode: sharedvar.ConsumerSelectedWorkspaces, AllowedTargetIDs: []string{b.ws}}); err != nil {
		t.Fatal(err)
	}
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "V040_APPSEL", Sensitive: true, Value: &secret, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{b.app}}); err != nil {
		t.Fatal(err)
	}
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: b.ws, Name: "V040_WSVAR", Value: &secret}); err != nil {
		t.Fatal(err)
	}
	channel, err := product.Notifications.CreateChannel(ctx, p, notification.CreateChannelInput{Name: "v040归档渠道", ChannelType: notification.TypeWebhook, Enabled: true, ScopeMode: notification.ScopeSelected, Events: []string{notification.EventDeploySucceeded}, WorkspaceIDs: []string{b.ws}, ConfigJSON: `{"url":"https://hooks.internal.example/ingest","secret":"hook-secret"}`})
	if err != nil {
		t.Fatal(err)
	}
	beforeVarWS := v040Variable(t, db, "V040_WSSEL")
	beforeVarApp := v040Variable(t, db, "V040_APPSEL")
	var beforeChannel v040ChannelRow
	if err = db.Where("id = ?", channel.ID).Take(&beforeChannel).Error; err != nil {
		t.Fatal(err)
	}

	// 先归档再删除应用（无运行位置 → 立即删除），随后归档空间。
	listed, err := applications.ListApplications(ctx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: b.ws}))
	if err != nil {
		t.Fatal(err)
	}
	appRevision := listed.Msg.Applications[0].Revision
	if _, err = applications.ArchiveApplication(ctx, connect.NewRequest(&platformv1.ArchiveApplicationRequest{WorkspaceId: b.ws, ApplicationId: b.app, ExpectedRevision: appRevision})); err != nil {
		t.Fatal(err)
	}
	deleted, err := applications.DeleteApplication(ctx, connect.NewRequest(&platformv1.DeleteApplicationRequest{WorkspaceId: b.ws, ApplicationId: b.app, ExpectedRevision: appRevision + 1}))
	if err != nil || deleted.Msg.State != "DELETED" {
		t.Fatalf("立即删除应用: %v state=%q", err, deleted.Msg.State)
	}
	if _, err = workspaces.ArchiveWorkspace(ctx, connect.NewRequest(&platformv1.ArchiveWorkspaceRequest{WorkspaceId: b.ws, ExpectedRevision: 1})); err != nil {
		t.Fatal(err)
	}

	// WORKSPACE 作用域行已删除。
	var workspaceRows int64
	if err = db.Model(&v040VariableRow{}).Where("scope_type = ? AND scope_id = ?", sharedvar.ScopeWorkspace, b.ws).Count(&workspaceRows).Error; err != nil {
		t.Fatal(err)
	}
	if workspaceRows != 0 {
		t.Fatalf("归档空间仍有 %d 行 WORKSPACE 共享变量", workspaceRows)
	}
	// INSTANCE SELECTED_WORKSPACES：白名单摘除该空间，模式保留、revision 前进。
	afterVarWS := v040Variable(t, db, "V040_WSSEL")
	if afterVarWS.ConsumerScopeMode != sharedvar.ConsumerSelectedWorkspaces {
		t.Fatalf("消费模式被改写: %q", afterVarWS.ConsumerScopeMode)
	}
	if v040AllowlistContains(afterVarWS.AllowedTargetIDs, b.ws) {
		t.Fatalf("归档空间仍在 SELECTED_WORKSPACES 白名单: %v", afterVarWS.AllowedTargetIDs)
	}
	if afterVarWS.Revision <= beforeVarWS.Revision {
		t.Fatalf("SELECTED_WORKSPACES 行 revision 未前进: %d -> %d", beforeVarWS.Revision, afterVarWS.Revision)
	}
	// INSTANCE SELECTED_APPS：白名单摘除该应用（归档空间会连同其全部应用清理）。
	afterVarApp := v040Variable(t, db, "V040_APPSEL")
	if v040AllowlistContains(afterVarApp.AllowedTargetIDs, b.app) {
		t.Fatalf("已删应用仍在 SELECTED_APPS 白名单: %v", afterVarApp.AllowedTargetIDs)
	}
	if afterVarApp.Revision <= beforeVarApp.Revision {
		t.Fatalf("SELECTED_APPS 行 revision 未前进: %d -> %d", beforeVarApp.Revision, afterVarApp.Revision)
	}
	// 通知渠道：模式保留、白名单摘除、revision 前进。
	var afterChannel v040ChannelRow
	if err = db.Where("id = ?", channel.ID).Take(&afterChannel).Error; err != nil {
		t.Fatal(err)
	}
	if afterChannel.ScopeMode != notification.ScopeSelected {
		t.Fatalf("渠道模式被改写: %q", afterChannel.ScopeMode)
	}
	if v040AllowlistContains(afterChannel.WorkspaceIDs, b.ws) {
		t.Fatalf("归档空间仍在渠道白名单: %v", afterChannel.WorkspaceIDs)
	}
	if afterChannel.Revision <= beforeChannel.Revision {
		t.Fatalf("渠道 revision 未前进: %d -> %d", beforeChannel.Revision, afterChannel.Revision)
	}
}

// —— 3. 清理钩子失败时归档整体回滚 ——

func TestV040WorkspaceArchiveRollbackOnCleanupFailure(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin
	workspaces := platformv1connect.NewWorkspaceServiceClient(b.client, b.base+"/api", b.csrf)
	applications := platformv1connect.NewApplicationServiceClient(b.client, b.base+"/api", b.csrf)

	value := "rollback-value"
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: b.ws, Name: "V040_ROLLBACK", Value: &value}); err != nil {
		t.Fatal(err)
	}
	if _, err := product.Notifications.CreateChannel(ctx, p, notification.CreateChannelInput{Name: "v040回滚渠道", ChannelType: notification.TypeWebhook, Enabled: true, ScopeMode: notification.ScopeSelected, Events: []string{notification.EventDeploySucceeded}, WorkspaceIDs: []string{b.ws}, ConfigJSON: `{"url":"https://hooks.internal.example/ingest"}`}); err != nil {
		t.Fatal(err)
	}
	listed, err := applications.ListApplications(ctx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: b.ws}))
	if err != nil {
		t.Fatal(err)
	}
	appRevision := listed.Msg.Applications[0].Revision
	if _, err = applications.ArchiveApplication(ctx, connect.NewRequest(&platformv1.ArchiveApplicationRequest{WorkspaceId: b.ws, ApplicationId: b.app, ExpectedRevision: appRevision})); err != nil {
		t.Fatal(err)
	}
	if _, err = applications.DeleteApplication(ctx, connect.NewRequest(&platformv1.DeleteApplicationRequest{WorkspaceId: b.ws, ApplicationId: b.app, ExpectedRevision: appRevision + 1})); err != nil {
		t.Fatal(err)
	}
	before := v040Variable(t, db, "V040_ROLLBACK")

	// 通知清理钩子执行到一半必然失败：渠道行上的 UPDATE 触发器抛异常。
	if err = db.Exec(`CREATE FUNCTION v040_fail_channel_update() RETURNS trigger AS $func$ BEGIN RAISE EXCEPTION 'v040: 强制清理失败'; END $func$ LANGUAGE plpgsql`).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Exec(`CREATE TRIGGER v040_fail_channel BEFORE UPDATE ON notification_channels FOR EACH ROW EXECUTE FUNCTION v040_fail_channel_update()`).Error; err != nil {
		t.Fatal(err)
	}
	_, archiveErr := workspaces.ArchiveWorkspace(ctx, connect.NewRequest(&platformv1.ArchiveWorkspaceRequest{WorkspaceId: b.ws, ExpectedRevision: 1}))
	if err = db.Exec(`DROP TRIGGER IF EXISTS v040_fail_channel ON notification_channels`).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Exec(`DROP FUNCTION IF EXISTS v040_fail_channel_update()`).Error; err != nil {
		t.Fatal(err)
	}
	if archiveErr == nil {
		t.Fatal("清理钩子失败后归档竟然成功")
	}

	// 全量回滚：空间仍 ACTIVE、revision 未动、变量与渠道白名单原样保留。
	var workspace struct {
		Status   string `gorm:"column:status"`
		Revision int64  `gorm:"column:revision"`
	}
	if err = db.Table("workspaces").Select("status", "revision").Where("id = ?", b.ws).Take(&workspace).Error; err != nil {
		t.Fatal(err)
	}
	if workspace.Status != "ACTIVE" || workspace.Revision != 1 {
		t.Fatalf("归档未回滚: %+v", workspace)
	}
	after := v040Variable(t, db, "V040_ROLLBACK")
	if after.ID != before.ID || after.Revision != before.Revision {
		t.Fatalf("共享变量清理未回滚: before=%+v after=%+v", before, after)
	}
	var channels []v040ChannelRow
	if err = db.Where("TRUE").Order("id ASC").Find(&channels).Error; err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range channels {
		if v040AllowlistContains(row.WorkspaceIDs, b.ws) {
			found = true
		}
	}
	if !found {
		t.Fatalf("通知渠道清理未回滚: %+v", channels)
	}
	var archivedAudits int64
	if err = db.Table("audit_events").Where("action = ? AND object_id = ?", "workspace.archive", b.ws).Count(&archivedAudits).Error; err != nil {
		t.Fatal(err)
	}
	if archivedAudits != 0 {
		t.Fatalf("失败归档仍写了审计事件: %d", archivedAudits)
	}
}

// —— 4. 归档 vs 共享变量写入 / 渠道创建 的并发竞态 ——

func TestV040ArchiveVsWriterRace(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin
	workspaces := platformv1connect.NewWorkspaceServiceClient(b.client, b.base+"/api", b.csrf)

	for round := 0; round < 6; round++ {
		created, err := workspaces.CreateWorkspace(ctx, connect.NewRequest(&platformv1.CreateWorkspaceRequest{Name: fmt.Sprintf("竞态空间%d", round), Slug: fmt.Sprintf("v040race%d", round)}))
		if err != nil {
			t.Fatal(err)
		}
		wsID := created.Msg.Workspace.Id
		value := fmt.Sprintf("race-%d", round)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				// 归档提交前成功、提交后必然冲突：两个写入口都走同一个
				// workspace 行锁 + ACTIVE 校验。
				_, _ = product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: wsID, Name: "V040_RACE", Value: &value})
				_, _ = product.Notifications.CreateChannel(ctx, p, notification.CreateChannelInput{Name: fmt.Sprintf("竞态渠道%d", round), ChannelType: notification.TypeWebhook, Enabled: true, ScopeMode: notification.ScopeSelected, Events: []string{notification.EventDeploySucceeded}, WorkspaceIDs: []string{wsID}, ConfigJSON: `{"url":"https://hooks.internal.example/ingest"}`})
			}
		}()
		// 归档与写入并发：锁冲突即重试，直至提交成功。
		var archiveErr error
		for attempt := 0; attempt < 200; attempt++ {
			_, archiveErr = workspaces.ArchiveWorkspace(ctx, connect.NewRequest(&platformv1.ArchiveWorkspaceRequest{WorkspaceId: wsID, ExpectedRevision: 1}))
			if archiveErr == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(stop)
		wg.Wait()
		if archiveErr != nil {
			t.Fatalf("第 %d 轮归档始终冲突: %v", round, archiveErr)
		}
		// 不变量：归档提交后，任何活跃白名单/订阅都不再引用该空间。
		var workspaceVars int64
		if err = db.Model(&v040VariableRow{}).Where("scope_type = ? AND scope_id = ?", sharedvar.ScopeWorkspace, wsID).Count(&workspaceVars).Error; err != nil {
			t.Fatal(err)
		}
		if workspaceVars != 0 {
			t.Fatalf("第 %d 轮：归档后仍有 %d 行 WORKSPACE 变量", round, workspaceVars)
		}
		var referencing int64
		if err = db.Raw(`SELECT COUNT(*) FROM notification_channels WHERE workspace_ids @> to_jsonb(ARRAY[?]::text[])`, wsID).Scan(&referencing).Error; err != nil {
			t.Fatal(err)
		}
		if referencing != 0 {
			t.Fatalf("第 %d 轮：%d 个渠道仍订阅归档空间", round, referencing)
		}
		var staleAllowlist int64
		if err = db.Raw(`SELECT COUNT(*) FROM shared_variables WHERE consumer_scope_mode = 'SELECTED_WORKSPACES' AND allowed_target_ids @> to_jsonb(ARRAY[?]::text[])`, wsID).Scan(&staleAllowlist).Error; err != nil {
			t.Fatal(err)
		}
		if staleAllowlist != 0 {
			t.Fatalf("第 %d 轮：%d 行 INSTANCE 白名单仍含归档空间", round, staleAllowlist)
		}
	}
}

// —— 5. 应用删除（立即路径）清理 INSTANCE / WORKSPACE 共享变量白名单 ——

func TestV040ApplicationDeleteImmediateCleansAllowlists(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin
	applications := platformv1connect.NewApplicationServiceClient(b.client, b.base+"/api", b.csrf)

	value := "allowlist-value"
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "V040_DEL_INST", Sensitive: true, Value: &value, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{b.app}}); err != nil {
		t.Fatal(err)
	}
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: b.ws, Name: "V040_DEL_WS", Sensitive: true, Value: &value, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{b.app}}); err != nil {
		t.Fatal(err)
	}
	listed, err := applications.ListApplications(ctx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: b.ws}))
	if err != nil {
		t.Fatal(err)
	}
	revision := listed.Msg.Applications[0].Revision
	if _, err = applications.ArchiveApplication(ctx, connect.NewRequest(&platformv1.ArchiveApplicationRequest{WorkspaceId: b.ws, ApplicationId: b.app, ExpectedRevision: revision})); err != nil {
		t.Fatal(err)
	}
	deleted, err := applications.DeleteApplication(ctx, connect.NewRequest(&platformv1.DeleteApplicationRequest{WorkspaceId: b.ws, ApplicationId: b.app, ExpectedRevision: revision + 1}))
	if err != nil || deleted.Msg.State != "DELETED" {
		t.Fatalf("立即删除: %v state=%q", err, deleted.Msg.State)
	}
	// 立即路径在同一事务内摘除两层白名单。
	for _, name := range []string{"V040_DEL_INST", "V040_DEL_WS"} {
		row := v040Variable(t, db, name)
		if v040AllowlistContains(row.AllowedTargetIDs, b.app) {
			t.Fatalf("%s 仍含已删应用: %v", name, row.AllowedTargetIDs)
		}
	}
}

// —— 6. 共享变量占用环境时删除环境被拒绝 ——

func TestV040DeleteEnvironmentRefusedWhenReferencedBySharedVariables(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin
	clusterID := seedExecutionFixture(t, b.fixture(), true)
	var registryID string
	if err := db.Raw("SELECT id FROM registries WHERE verified_at IS NOT NULL ORDER BY id LIMIT 1").Scan(&registryID).Error; err != nil || registryID == "" {
		t.Fatalf("读取已验证仓库: %v %q", err, registryID)
	}
	inventoryClient := platformv1connect.NewInventoryServiceClient(b.client, b.base+"/api", b.csrf)
	staging, err := inventoryClient.CreateEnvironment(ctx, connect.NewRequest(&platformv1.CreateEnvironmentRequest{Slug: "v040staging", Name: "v040预发", ClusterIds: []string{clusterID}, DefaultClusterId: clusterID, BuildClusterId: clusterID, RegistryId: registryID, BaseDomain: "staging.example.com", SortOrder: 20}))
	if err != nil {
		t.Fatal(err)
	}
	envID := staging.Msg.Environment.Id

	value := "env-value"
	view, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, EnvironmentID: envID, Name: "V040_ENVVAR", Value: &value})
	if err != nil {
		t.Fatal(err)
	}
	if _, delErr := inventoryClient.DeleteEnvironment(ctx, connect.NewRequest(&platformv1.DeleteEnvironmentRequest{EnvironmentId: envID})); connect.CodeOf(delErr) != connect.CodeFailedPrecondition {
		t.Fatalf("被共享变量引用的环境删除 = %v", delErr)
	}
	// 删除占用变量后环境可删。
	if err = product.SharedVariables.Delete(ctx, p, view.ID, sharedvar.ScopeInstance, "", view.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = inventoryClient.DeleteEnvironment(ctx, connect.NewRequest(&platformv1.DeleteEnvironmentRequest{EnvironmentId: envID})); err != nil {
		t.Fatalf("解除引用后删除环境: %v", err)
	}
}

// —— 7. 零预言机敏感变量预览（真实共享变量 + 运行配置跨接线，经 ConnectRPC）——

func TestV040SensitivePreviewZeroOracle(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin
	seedExecutionFixture(t, b.fixture(), true)

	secret := "zero-oracle-secret"
	// 授权的敏感变量：应用在白名单内（值不可见，只报告存在）。
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "V040_VISIBLE_SECRET", Sensitive: true, Value: &secret, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{b.app}}); err != nil {
		t.Fatal(err)
	}
	// 隐藏的敏感变量：白名单为空 → 对该应用不可见。
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "V040_HIDDEN_SECRET", Sensitive: true, Value: &secret, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{}}); err != nil {
		t.Fatal(err)
	}
	plain := "plain-value"
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: b.ws, Name: "V040_PREVIEW_PLAIN", Value: &plain}); err != nil {
		t.Fatal(err)
	}

	sharedVariables := platformv1connect.NewSharedVariableServiceClient(b.client, b.base+"/api", b.csrf)
	withHidden, err := sharedVariables.PreviewResolvedVariables(ctx, connect.NewRequest(&platformv1.PreviewResolvedVariablesRequest{WorkspaceId: b.ws, ApplicationId: b.app}))
	if err != nil {
		t.Fatal(err)
	}
	hiddenJSON, _ := json.Marshal(withHidden.Msg)
	if strings.Contains(string(hiddenJSON), secret) {
		t.Fatal("预览泄露敏感明文")
	}
	visibleAuthorized, hiddenAbsent := false, true
	for _, item := range withHidden.Msg.Variables {
		if item.Name == "V040_VISIBLE_SECRET" {
			visibleAuthorized = true
			if item.PlainValue != "" || !item.Sensitive {
				t.Fatalf("授权敏感项应隐藏值且标记敏感: %+v", item)
			}
		}
		if item.Name == "V040_HIDDEN_SECRET" {
			hiddenAbsent = false
		}
	}
	if !visibleAuthorized || !hiddenAbsent {
		t.Fatalf("授权敏感项应在场、隐藏敏感项应缺席: %+v", withHidden.Msg.Variables)
	}

	// 零预言机：删除隐藏变量后，同一应用的预览输出必须逐字节一致。
	var hiddenRow v040VariableRow
	if err = db.Where("name = ?", "V040_HIDDEN_SECRET").Take(&hiddenRow).Error; err != nil {
		t.Fatal(err)
	}
	if err = product.SharedVariables.Delete(ctx, p, hiddenRow.ID, sharedvar.ScopeInstance, "", hiddenRow.Revision); err != nil {
		t.Fatal(err)
	}
	withoutHidden, err := sharedVariables.PreviewResolvedVariables(ctx, connect.NewRequest(&platformv1.PreviewResolvedVariablesRequest{WorkspaceId: b.ws, ApplicationId: b.app}))
	if err != nil {
		t.Fatal(err)
	}
	withoutJSON, _ := json.Marshal(withoutHidden.Msg)
	if !bytes.Equal(hiddenJSON, withoutJSON) {
		t.Fatalf("预览存在隐藏变量预言机：\nwith=%s\nwithout=%s", hiddenJSON, withoutJSON)
	}
}

// —— 8. 备份冻结发布环境接线：fail-closed 认领 + 同配置版本快照隔离 ——

func TestV040BackupFrozenEnvWiring(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin
	clusterID := seedExecutionFixture(t, b.fixture(), true)
	var envID int64
	if err := db.Raw(`SELECT id FROM environments WHERE slug = 'prod'`).Scan(&envID).Error; err != nil || envID == 0 {
		t.Fatalf("读取 prod 环境: %v %d", err, envID)
	}
	deploymentID := testkit.DeploymentID(t, db, b.app, "", "default")

	// 同一 config_revision 的两个发布：冻结快照彼此隔离。
	insertRelease := func(releaseID, revision int64) {
		t.Helper()
		if err := db.Exec(`INSERT INTO application_releases (id, workspace_id, application_id, environment_id, deployment_id, deployment_name, runtime_config_revision, platform, placement_snapshot, domains, image_ref, source) VALUES (?, ?, ?, ?, ?, 'default', ?, 'IMAGE', '{}'::jsonb, '[]'::jsonb, 'registry.example.com/team/app:v1', 'DEPLOY')`, releaseID, b.ws, b.app, envID, deploymentID, revision).Error; err != nil {
			t.Fatal(err)
		}
	}
	freeze := func(releaseID int64) {
		t.Helper()
		if err := db.Transaction(func(tx *gorm.DB) error {
			_, err := product.RuntimeConfigs.ResolveAndFreezeWithPrincipal(tx, p, fmt.Sprintf("%d", releaseID), b.ws, b.app, fmt.Sprintf("%d", envID), "default", 1)
			return err
		}); err != nil {
			t.Fatalf("冻结发布 %d: %v", releaseID, err)
		}
	}
	readFrozenVariables := func(t *testing.T, releaseID int64) map[string]string {
		t.Helper()
		var variables map[string]string
		if err := db.Transaction(func(tx *gorm.DB) error {
			materialized, err := product.RuntimeConfigs.ReadFrozenReleaseEnv(tx, releaseID)
			if err != nil {
				return err
			}
			variables = materialized.Variables
			return nil
		}); err != nil {
			t.Fatalf("读取发布 %d 冻结环境: %v", releaseID, err)
		}
		return variables
	}

	value1 := "frozen-v1"
	firstUpsert, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "V040_FROZEN", Value: &value1})
	if err != nil {
		t.Fatal(err)
	}
	insertRelease(7001, 1)
	freeze(7001)
	value2 := "frozen-v2"
	if _, err := product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "V040_FROZEN", Value: &value2, ExpectedRevision: firstUpsert.Revision}); err != nil {
		t.Fatal(err)
	}
	insertRelease(7002, 1)
	freeze(7002)

	first := readFrozenVariables(t, 7001)
	second := readFrozenVariables(t, 7002)
	if first["V040_FROZEN"] != value1 || second["V040_FROZEN"] != value2 {
		t.Fatalf("同一 config_revision 的冻结快照串味: r1=%q r2=%q", first["V040_FROZEN"], second["V040_FROZEN"])
	}

	// 缺失冻结快照的发布：备份认领必须 fail-closed（任务 FAILED，不派发）。
	catalogs := platformv1connect.NewCatalogServiceClient(b.client, b.base+"/api", b.csrf)
	deployed, err := catalogs.DeployTemplate(ctx, connect.NewRequest(&platformv1.DeployTemplateRequest{WorkspaceId: b.ws, Name: "v040-orders-postgres", TemplateId: "postgres", IdempotencyKey: "v040-backup-frozen"}))
	if err != nil {
		t.Fatalf("postgres 模板部署: %v", err)
	}
	pgApp := deployed.Msg.Application.Id
	pgDeployment := testkit.DeploymentID(t, db, pgApp, "", "default")
	var pgEnvID int64
	if err = db.Raw(`SELECT environment_id FROM application_deployments WHERE id = ?`, pgDeployment).Scan(&pgEnvID).Error; err != nil || pgEnvID == 0 {
		t.Fatalf("读取 postgres 部署环境: %v %d", err, pgEnvID)
	}
	var pgRevision int64
	if err = db.Raw(`SELECT COALESCE(MAX(revision),1) FROM runtime_config_revisions WHERE workspace_id = ? AND application_id = ? AND deployment_id = ?`, b.ws, pgApp, pgDeployment).Scan(&pgRevision).Error; err != nil || pgRevision == 0 {
		t.Fatalf("读取 postgres 应用配置版本: %v %d", err, pgRevision)
	}
	if err = db.Exec(`INSERT INTO application_releases (id, workspace_id, application_id, environment_id, deployment_id, deployment_name, runtime_config_revision, platform, placement_snapshot, domains, image_ref, source) VALUES (7003, ?, ?, ?, ?, 'default', ?, 'IMAGE', '{}'::jsonb, '[]'::jsonb, 'registry.example.com/team/orders:v1', 'DEPLOY')`, b.ws, pgApp, pgEnvID, pgDeployment, pgRevision).Error; err != nil {
		t.Fatal(err)
	}
	// 部署受理不落运行位置；补一行指向无快照发布的服务位置。
	if err = db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, serving_release_id, desired_state) VALUES (?, ?, ?, ?, 'default', ?, 'v040-worker', 'uid-pg', 1, 'HTTP', 'pg.apps.example.com', 7003, 'RUN') ON CONFLICT (deployment_id) DO UPDATE SET cluster_id=EXCLUDED.cluster_id, worker_id=EXCLUDED.worker_id, cluster_uid=EXCLUDED.cluster_uid, policy_revision=EXCLUDED.policy_revision, runtime_type='HTTP', default_domain=EXCLUDED.default_domain, serving_release_id=7003, desired_state='RUN', active_operation_id=NULL`, b.ws, pgApp, pgEnvID, pgDeployment, clusterID).Error; err != nil {
		t.Fatal(err)
	}
	backups := platformv1connect.NewBackupServiceClient(b.client, b.base+"/api", b.csrf)
	created, err := backups.CreateBackup(ctx, connect.NewRequest(&platformv1.CreateBackupRequest{WorkspaceId: b.ws, ApplicationId: pgApp, DeploymentId: pgDeployment, StorageTargetId: "builtin"}))
	if err != nil {
		t.Fatalf("内置存储目标创建备份: %v", err)
	}
	dispatches, err := product.Backups.ClaimPending(ctx, clusterID, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(dispatches) != 0 {
		t.Fatalf("缺快照的备份不得派发: %+v", dispatches)
	}
	var failed struct {
		State        string `gorm:"column:state"`
		ErrorMessage string `gorm:"column:error_message"`
	}
	if err = db.Table("database_backups").Select("state", "error_message").Where("id = ?", created.Msg.Backup.Id).Take(&failed).Error; err != nil {
		t.Fatal(err)
	}
	if failed.State != "FAILED" || !strings.Contains(failed.ErrorMessage, "冻结") {
		t.Fatalf("缺快照备份未 fail-closed: %+v", failed)
	}
}

// —— 9. 通知 outbox 投递（装配的 notification.dispatch 通路）——

func TestV040NotificationOutboxDispatchDelivery(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin

	var payload []byte
	var signature string
	var deliveries int32
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 8192))
		if atomic.AddInt32(&deliveries, 1) == 1 {
			payload = body
			signature = r.Header.Get("X-Yumme-Signature-256")
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(webhook.Close)

	channel, err := product.Notifications.CreateChannel(ctx, p, notification.CreateChannelInput{Name: "v040出站渠道", ChannelType: notification.TypeWebhook, Enabled: true, ScopeMode: notification.ScopeAll, Events: []string{notification.EventDeploySucceeded, notification.EventBuildFailed}, ConfigJSON: fmt.Sprintf(`{"url":%q,"secret":"outbox-hmac-secret"}`, webhook.URL)})
	if err != nil {
		t.Fatal(err)
	}
	// 同一 dedup 键重复入队只产生一条投递。
	for i := 0; i < 2; i++ {
		if err = db.Transaction(func(tx *gorm.DB) error {
			return notification.EnqueueInTx(tx, notification.Event{EventType: notification.EventDeploySucceeded, DedupKey: "v040-outbox-key", Title: "部署成功", Summary: "v040 outbox", Fields: map[string]string{"app": "v040"}})
		}); err != nil {
			t.Fatal(err)
		}
	}
	var pending int64
	if err = db.Table("notification_deliveries").Where("channel_id = ?", channel.ID).Count(&pending).Error; err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("dedup 失效: %d 行投递", pending)
	}
	processed, err := product.Notifications.DispatchBatch(ctx, "srv-v040-outbox", 20)
	if err != nil {
		t.Fatal(err)
	}
	if processed != 1 {
		t.Fatalf("DispatchBatch 处理数 = %d", processed)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && atomic.LoadInt32(&deliveries) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if atomic.LoadInt32(&deliveries) != 1 {
		t.Fatalf("webhook 未收到投递: %d", atomic.LoadInt32(&deliveries))
	}
	var received map[string]any
	if err = json.Unmarshal(payload, &received); err != nil {
		t.Fatalf("投递负载不是 JSON: %v", err)
	}
	if received["event"] != notification.EventDeploySucceeded {
		t.Fatalf("投递负载事件 = %v", received["event"])
	}
	mac := hmac.New(sha256.New, []byte("outbox-hmac-secret"))
	mac.Write(payload)
	if signature != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("HMAC 签名不匹配: %q", signature)
	}
	var delivery struct {
		State string `gorm:"column:state"`
	}
	if err = db.Table("notification_deliveries").Select("state").Where("channel_id = ?", channel.ID).Take(&delivery).Error; err != nil {
		t.Fatal(err)
	}
	if delivery.State != "SUCCEEDED" {
		t.Fatalf("投递状态 = %q", delivery.State)
	}
}

// —— 10. 仓库删除守卫接线 ——

func TestV040RegistryDeleteGuardWiring(t *testing.T) {
	b := openV040Bootstrap(t, false, nil)
	ctx := context.Background()
	inventories := platformv1connect.NewInventoryServiceClient(b.client, b.base+"/api", b.csrf)
	created, err := inventories.CreateRegistry(ctx, connect.NewRequest(&platformv1.CreateRegistryRequest{Name: "v040仓库", Url: "https://registry.example.com", Username: "robot", Password: "registry-password"}))
	if err != nil {
		t.Fatal(err)
	}
	registryID, revision := created.Msg.Registry.Id, created.Msg.Registry.Revision
	// 先更新一次抬高 revision（更新是合法的乐观锁路径），再用旧 revision 验证守卫。
	updated, err := inventories.UpdateRegistry(ctx, connect.NewRequest(&platformv1.UpdateRegistryRequest{RegistryId: registryID, Name: "v040仓库-改名", Url: "https://registry.example.com", Status: "ACTIVE", ExpectedRevision: revision}))
	if err != nil {
		t.Fatal(err)
	}
	revision = updated.Msg.Registry.Revision
	// 旧 revision 拒绝删除（乐观锁冲突，ErrConflict → CodeAborted）。
	if _, err = inventories.DeleteRegistry(ctx, connect.NewRequest(&platformv1.DeleteRegistryRequest{RegistryId: registryID, ExpectedRevision: revision - 1})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("过期 revision 删除 = %v", err)
	}
	if _, err = inventories.DeleteRegistry(ctx, connect.NewRequest(&platformv1.DeleteRegistryRequest{RegistryId: registryID, ExpectedRevision: revision})); err != nil {
		t.Fatalf("守卫删除: %v", err)
	}
	if _, err = inventories.DeleteRegistry(ctx, connect.NewRequest(&platformv1.DeleteRegistryRequest{RegistryId: registryID, ExpectedRevision: revision})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("重复删除 = %v", err)
	}
}

// —— 11. 多集群平台运维：worker mTLS 会话驱动的节点指标、异步应用删除、
// ConnectRPC 与 MCP 同源 platformops ——

// v040WorkerSession owns the receive side of a live worker stream, records
// relayed control commands and answers them like a compliant worker. When
// expected_node_uid no longer matches the live node UID it rejects with the
// CONFLICT error code (typed FAILED_PRECONDITION on the RPC surface).
type v040WorkerSession struct {
	stream  *connect.BidiStreamForClient[platformv1.WorkerEnvelope, platformv1.ControlEnvelope]
	sendMu  sync.Mutex
	nodeUID string

	cleanups   []*platformv1.WorkerCleanupLease
	buildConfs []*platformv1.WorkerMachineBuildConfigRequest
	prunes     []*platformv1.WorkerBuildCachePruneRequest
	mu         sync.Mutex
}

func (s *v040WorkerSession) send(envelope *platformv1.WorkerEnvelope) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.stream.Send(envelope)
}

func (s *v040WorkerSession) recorded() ([]*platformv1.WorkerCleanupLease, []*platformv1.WorkerMachineBuildConfigRequest, []*platformv1.WorkerBuildCachePruneRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*platformv1.WorkerCleanupLease(nil), s.cleanups...), append([]*platformv1.WorkerMachineBuildConfigRequest(nil), s.buildConfs...), append([]*platformv1.WorkerBuildCachePruneRequest(nil), s.prunes...)
}

// run answers control commands until the stream dies.
func (s *v040WorkerSession) run() {
	for {
		message, err := s.stream.Receive()
		if err != nil {
			return
		}
		switch {
		case message.GetApplicationCleanup() != nil:
			command := message.GetApplicationCleanup()
			lease := command.GetLease()
			s.mu.Lock()
			s.cleanups = append(s.cleanups, lease)
			s.mu.Unlock()
			_ = s.send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_ApplicationCleanupResult{ApplicationCleanupResult: &platformv1.WorkerCleanupResult{Lease: lease, Done: true}}})
		case message.GetMachineBuildConfigRequest() != nil:
			request := message.GetMachineBuildConfigRequest()
			s.mu.Lock()
			s.buildConfs = append(s.buildConfs, request)
			s.mu.Unlock()
			response := &platformv1.WorkerMachineBuildConfigResponse{RequestId: request.RequestId}
			if request.ExpectedNodeUid != "" && request.ExpectedNodeUid != s.nodeUID {
				response.ErrorCode = "CONFLICT"
				response.Message = "节点 UID 已变化"
			} else {
				snapshot := &platformv1.ClusterMachine{Name: request.MachineName, BuildRole: request.BuildRole}
				if request.ConcurrencyMode == "MANUAL" {
					snapshot.BuildConcurrencyOverride = request.ManualConcurrency
				}
				response.Machine = snapshot
			}
			_ = s.send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_MachineBuildConfigResponse{MachineBuildConfigResponse: response}})
		case message.GetBuildCachePruneRequest() != nil:
			request := message.GetBuildCachePruneRequest()
			s.mu.Lock()
			s.prunes = append(s.prunes, request)
			s.mu.Unlock()
			response := &platformv1.WorkerBuildCachePruneResponse{RequestId: request.RequestId}
			if request.ExpectedNodeUid != "" && request.ExpectedNodeUid != s.nodeUID {
				response.ErrorCode = "CONFLICT"
				response.Message = "节点 UID 已变化"
			} else {
				response.Results = []*platformv1.BuildCachePruneTarget{{MachineName: request.MachineName, Ok: true, ReclaimedBytes: 4096}}
				response.TotalReclaimedBytes = 4096
			}
			_ = s.send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildCachePruneResponse{BuildCachePruneResponse: response}})
		}
	}
}

// v040QualifiedWorker performs the full mTLS registration + hello +
// nonce-qualification ceremony against the assembled server and returns the
// live session whose receive loop answers relayed control commands.
func v040QualifiedWorker(t *testing.T, b v040Bootstrap, clusterID, workerID, nodeUID string, withCleanup bool) (*v040WorkerSession, func()) {
	t.Helper()
	ctx := context.Background()
	product := b.product
	registration, err := product.Enrollment.CreateClusterRegistration(ctx, b.admin, clusterID)
	if err != nil {
		t.Fatal(err)
	}
	serverTLS, err := product.WorkerTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	https := httptest.NewUnstartedServer(product.WorkerHandler)
	https.EnableHTTP2 = true
	https.TLS = serverTLS
	https.StartTLS()
	t.Cleanup(https.Close)
	httpClient := https.Client()
	workerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	requestDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "v040-worker"}}, workerKey)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(workerCertificateRequest{Token: registration.Token, CSR: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: requestDER}))})
	response, err := httpClient.Post(https.URL+"/worker/register", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	var issued workerCertificateResponse
	err = json.NewDecoder(response.Body).Decode(&issued)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("worker 登记 = %d %v", response.StatusCode, err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(workerKey)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.X509KeyPair([]byte(issued.Certificate), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}))
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := httpClient.Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.Certificates = []tls.Certificate{certificate}
	transport := &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true}
	t.Cleanup(func() { transport.CloseIdleConnections() })
	rpc := platformv1connect.NewWorkerGatewayClient(&http.Client{Transport: transport}, https.URL, connect.WithGRPC())
	streamCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	stream := rpc.Connect(streamCtx)
	session := &v040WorkerSession{stream: stream, nodeUID: nodeUID}
	session.sendMu.Lock()
	err = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Hello{Hello: &platformv1.WorkerHello{NodeId: clusterID, WorkerId: workerID, Version: "v040-test", ApplicationCleanup: withCleanup}}})
	session.sendMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	welcome, err := stream.Receive()
	if err != nil || welcome.GetWelcome() == nil {
		t.Fatalf("mTLS 握手: %+v %v", welcome, err)
	}
	if err = session.send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Qualification{Qualification: &platformv1.WorkerQualification{Nonce: welcome.GetWelcome().QualificationNonce, ClusterNodeUid: nodeUID, Os: "linux", Arch: "amd64", Build: true, Runtime: true, Ingress: true, Metrics: true}}}); err != nil {
		t.Fatal(err)
	}
	ack, err := stream.Receive()
	if err != nil || ack.GetAck() == nil || ack.GetAck().State != "VERIFIED" {
		t.Fatalf("nonce 资格核验: %+v %v", ack, err)
	}
	done := make(chan struct{})
	go func() {
		session.run()
		close(done)
	}()
	return session, func() {
		cancel()
		<-done
	}
}

// v040Usage builds a structurally valid ClusterMachineUsage with a fresh
// RFC3339 timestamp (mirrors the workergateway fixture contract).
func v040Usage() *platformv1.ClusterMachineUsage {
	return &platformv1.ClusterMachineUsage{CpuUtilization: 41.5, MemoryUsedBytes: 1000, MemoryCapacityBytes: 8000, DiskUsedBytes: 200, DiskCapacityBytes: 16000, NetworkRxBytesPerSec: 11, NetworkTxBytesPerSec: 22, SampledAt: time.Now().UTC().Format(time.RFC3339)}
}

func TestV040WorkerSessionPlatformOpsNodeMetricsAndAsyncCleanup(t *testing.T) {
	b := openV040Bootstrap(t, true, nil)
	ctx := context.Background()
	product, db, p := b.product, b.product.DB, b.admin
	inventories := platformv1connect.NewInventoryServiceClient(b.client, b.base+"/api", b.csrf)

	cluster, err := product.Inventory.CreateCluster(ctx, p, inventory.ClusterInput{Name: "v040集群", WorkerID: "v040-worker", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	const nodeUID = "uid-v040-node"
	session, stopWorker := v040QualifiedWorker(t, b, cluster.ID, "v040-worker", nodeUID, true)
	defer stopWorker()

	// 心跳上报机器清单（含合法 usage）→ ListClusterMachines 经装配 platformops。
	if err = session.send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Heartbeat{Heartbeat: &platformv1.WorkerHeartbeat{ClusterNodeUid: nodeUID, Os: "linux", Arch: "amd64", ClusterMachines: &platformv1.ClusterMachinesReport{Machines: []*platformv1.ClusterMachine{{Uid: "uid-node-1", Name: "node-1", Os: "linux", Arch: "amd64", Usage: v040Usage()}}}}}}); err != nil {
		t.Fatal(err)
	}
	var listed *connect.Response[platformv1.ListClusterMachinesResponse]
	for attempt := 0; attempt < 50; attempt++ {
		listed, err = inventories.ListClusterMachines(ctx, connect.NewRequest(&platformv1.ListClusterMachinesRequest{ClusterId: cluster.ID}))
		if err != nil {
			t.Fatal(err)
		}
		if len(listed.Msg.Machines) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || len(listed.Msg.Machines) != 1 || listed.Msg.Machines[0].Name != "node-1" {
		t.Fatalf("多集群机器清单: %v %+v", err, listed.Msg)
	}

	// 合格 worker 的节点指标批次入库 → GetClusterNodeMetrics 返回趋势点。
	if err = session.send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_NodeMetricBatch{NodeMetricBatch: &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: nodeUID, Samples: []*platformv1.WorkerNodeMetricSample{{MachineUid: "uid-node-1", MachineName: "node-1", Usage: v040Usage()}}}}}); err != nil {
		t.Fatal(err)
	}
	var metrics *connect.Response[platformv1.GetClusterNodeMetricsResponse]
	for attempt := 0; attempt < 50; attempt++ {
		metrics, err = inventories.GetClusterNodeMetrics(ctx, connect.NewRequest(&platformv1.GetClusterNodeMetricsRequest{ClusterId: cluster.ID, MachineName: "node-1"}))
		if err != nil {
			t.Fatal(err)
		}
		if len(metrics.Msg.Points) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil || len(metrics.Msg.Points) != 1 || metrics.Msg.Points[0].CpuUtilization != 41.5 || metrics.Msg.Points[0].MemoryUsedBytes != 1000 {
		t.Fatalf("节点指标趋势: %v %+v", err, metrics.Msg.Points)
	}

	// ConfigureClusterMachineBuild：显式 cluster_id + expected_node_uid 乐观锁，
	// worker 确认后返回快照并写审计。
	configured, err := inventories.ConfigureClusterMachineBuild(ctx, connect.NewRequest(&platformv1.ConfigureClusterMachineBuildRequest{ClusterId: cluster.ID, MachineName: "node-1", BuildRole: "DEDICATED", ConcurrencyMode: "MANUAL", ManualConcurrency: 4, ExpectedNodeUid: nodeUID}))
	if err != nil {
		t.Fatalf("构建配置下发: %v", err)
	}
	if configured.Msg.Machine == nil || configured.Msg.Machine.Name != "node-1" || configured.Msg.Machine.BuildRole != "DEDICATED" {
		t.Fatalf("构建配置回执 = %+v", configured.Msg.Machine)
	}
	// 过期 expected_node_uid：worker 拒绝 → FAILED_PRECONDITION，且不写审计。
	if _, err = inventories.ConfigureClusterMachineBuild(ctx, connect.NewRequest(&platformv1.ConfigureClusterMachineBuildRequest{ClusterId: cluster.ID, MachineName: "node-1", BuildRole: "SHARED", ConcurrencyMode: "AUTO", ExpectedNodeUid: "uid-stale"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("过期 node_uid 配置 = %v", err)
	}
	var buildAudits int64
	if err = db.Table("audit_events").Where("action = ?", "instance.machine.build_config").Count(&buildAudits).Error; err != nil {
		t.Fatal(err)
	}
	if buildAudits != 1 {
		t.Fatalf("worker 确认的构建配置审计数 = %d", buildAudits)
	}
	cleanups, buildConfs, prunes := session.recorded()
	if len(cleanups) != 0 {
		t.Fatalf("过早收到清理命令: %+v", cleanups)
	}
	if len(buildConfs) != 2 || buildConfs[0].ExpectedNodeUid != nodeUID || buildConfs[1].ExpectedNodeUid != "uid-stale" {
		t.Fatalf("expected_node_uid 未透传: %+v", buildConfs)
	}

	// PruneBuildCache 经同一中继，worker 确认后写审计。
	pruned, err := inventories.PruneBuildCache(ctx, connect.NewRequest(&platformv1.PruneBuildCacheRequest{ClusterId: cluster.ID, MachineName: "node-1"}))
	if err != nil {
		t.Fatalf("缓存清理: %v", err)
	}
	if pruned.Msg.TotalReclaimedBytes != 4096 {
		t.Fatalf("缓存清理回执 = %+v", pruned.Msg)
	}

	// 异步应用删除：运行位置产生清理任务 → worker 认领并确认 → 应用删除且
	// INSTANCE SELECTED_APPS 白名单清理。先补齐环境（运行位置需要环境外键）。
	registry, err := product.Inventory.CreateRegistry(ctx, p, inventory.RegistryInput{Name: "v040异步仓库", URL: "https://registry.example.com", Username: "robot", Password: "registry-password"})
	if err != nil {
		t.Fatal(err)
	}
	environment, err := product.Inventory.CreateEnvironment(ctx, p, inventory.CreateEnvironmentInput{Slug: "v040async", Name: "v040异步环境", ClusterIDs: []string{cluster.ID}, DefaultClusterID: cluster.ID, BuildClusterID: cluster.ID, RegistryID: registry.ID, BaseDomain: "async.example.com", SortOrder: 20})
	if err != nil {
		t.Fatal(err)
	}
	applications := platformv1connect.NewApplicationServiceClient(b.client, b.base+"/api", b.csrf)
	createdApp, err := applications.CreateApplication(ctx, connect.NewRequest(&platformv1.CreateApplicationRequest{WorkspaceId: b.ws, Name: "v040-async-app", IdempotencyKey: "v040-async"}))
	if err != nil {
		t.Fatal(err)
	}
	asyncApp := createdApp.Msg.Application.Id
	if err = db.Exec(`INSERT INTO application_environments (workspace_id, application_id, environment_id) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, b.ws, asyncApp, environment.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Exec(`INSERT INTO application_deployments (workspace_id, application_id, environment_id, cluster_id, slug, name, address_suffix) VALUES (?, ?, ?, ?, 'default', 'Default', 'aa0001') ON CONFLICT DO NOTHING`, b.ws, asyncApp, environment.ID, cluster.ID).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Exec(`INSERT INTO application_runtime_states (workspace_id, application_id, environment_id, deployment_id, deployment_name, cluster_id, worker_id, cluster_uid, policy_revision, runtime_type, default_domain, desired_state, observed_state) VALUES (?, ?, ?, (SELECT id FROM application_deployments WHERE application_id=? AND slug='default' ORDER BY id LIMIT 1), 'default', ?, 'v040-worker', ?, 1, 'HTTP', 'async.apps.example.com', 'STOP', 'STOPPED') ON CONFLICT (deployment_id) DO UPDATE SET cluster_id=EXCLUDED.cluster_id, cluster_uid=EXCLUDED.cluster_uid, policy_revision=EXCLUDED.policy_revision, worker_id=EXCLUDED.worker_id, runtime_type='HTTP', default_domain=EXCLUDED.default_domain`, b.ws, asyncApp, environment.ID, asyncApp, cluster.ID, nodeUID).Error; err != nil {
		t.Fatal(err)
	}
	value := "async-allowlist"
	if _, err = product.SharedVariables.Upsert(ctx, p, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "V040_ASYNC_APPSEL", Sensitive: true, Value: &value, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{asyncApp}}); err != nil {
		t.Fatal(err)
	}
	listedApps, err := applications.ListApplications(ctx, connect.NewRequest(&platformv1.ListApplicationsRequest{WorkspaceId: b.ws}))
	if err != nil {
		t.Fatal(err)
	}
	var asyncRevision int64
	for _, app := range listedApps.Msg.Applications {
		if app.Id == asyncApp {
			asyncRevision = app.Revision
		}
	}
	if asyncRevision == 0 {
		t.Fatal("未找到异步删除测试应用")
	}
	if _, err = applications.ArchiveApplication(ctx, connect.NewRequest(&platformv1.ArchiveApplicationRequest{WorkspaceId: b.ws, ApplicationId: asyncApp, ExpectedRevision: asyncRevision})); err != nil {
		t.Fatal(err)
	}
	deleted, err := applications.DeleteApplication(ctx, connect.NewRequest(&platformv1.DeleteApplicationRequest{WorkspaceId: b.ws, ApplicationId: asyncApp, ExpectedRevision: asyncRevision + 1}))
	if err != nil || deleted.Msg.State != "PENDING" {
		t.Fatalf("异步删除受理: %v state=%q", err, deleted.Msg.State)
	}
	// worker 调度周期（默认 5s）内认领清理任务；等待应用行落到 DELETED。
	status := ""
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if err = db.Raw(`SELECT status FROM applications WHERE id = ?`, asyncApp).Scan(&status).Error; err != nil {
			t.Fatal(err)
		}
		if status == "DELETED" {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if status != "DELETED" {
		cleanups, _, _ = session.recorded()
		t.Fatalf("异步清理未完成: status=%q cleanups=%+v", status, cleanups)
	}
	cleanups, _, _ = session.recorded()
	if len(cleanups) != 1 || cleanups[0].ClusterNodeUid != nodeUID {
		t.Fatalf("清理租约 = %+v", cleanups)
	}
	row := v040Variable(t, db, "V040_ASYNC_APPSEL")
	if v040AllowlistContains(row.AllowedTargetIDs, asyncApp) {
		t.Fatalf("异步删除后 SELECTED_APPS 仍含应用: %v", row.AllowedTargetIDs)
	}

	// MCP：同一 platformops 服务实例的工具面。PAT 带 platform 作用域。
	identity := platformv1connect.NewIdentityServiceClient(b.client, b.base+"/api", b.csrf)
	pat, err := identity.CreateAccessToken(ctx, connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "v040-platform", Scopes: []string{"platform"}}))
	if err != nil {
		t.Fatal(err)
	}
	mcpClient := sdk.NewClient(&sdk.Implementation{Name: "v040-test", Version: "1"}, nil)
	mcpSession, err := mcpClient.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: b.base + "/mcp", HTTPClient: &http.Client{Transport: v040AuthTransport{token: pat.Msg.Plaintext, base: http.DefaultTransport}}, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatalf("MCP 连接: %v", err)
	}
	t.Cleanup(func() { _ = mcpSession.Close() })

	machineList, err := mcpSession.CallTool(ctx, &sdk.CallToolParams{Name: "platform_machine_list", Arguments: map[string]any{"clusterId": cluster.ID}})
	if err != nil || machineList.IsError {
		t.Fatalf("platform_machine_list: %v %+v", err, machineList)
	}
	machineJSON, _ := json.Marshal(machineList)
	if !strings.Contains(string(machineJSON), "node-1") {
		t.Fatalf("MCP 机器清单缺 node-1: %s", machineJSON)
	}
	mcpConfigure, err := mcpSession.CallTool(ctx, &sdk.CallToolParams{Name: "platform_machine_build_configure", Arguments: map[string]any{"clusterId": cluster.ID, "machineName": "node-1", "buildRole": "SHARED", "concurrencyMode": "AUTO", "expectedNodeUid": nodeUID}})
	if err != nil || mcpConfigure.IsError {
		t.Fatalf("platform_machine_build_configure: %v %+v", err, mcpConfigure)
	}
	mcpPrune, err := mcpSession.CallTool(ctx, &sdk.CallToolParams{Name: "platform_build_cache_prune", Arguments: map[string]any{"clusterId": cluster.ID, "machineName": "node-1"}})
	if err != nil || mcpPrune.IsError {
		t.Fatalf("platform_build_cache_prune: %v %+v", err, mcpPrune)
	}
	mcpCheck, err := mcpSession.CallTool(ctx, &sdk.CallToolParams{Name: "platform_upgrade_check", Arguments: map[string]any{}})
	if err != nil || mcpCheck.IsError {
		t.Fatalf("platform_upgrade_check: %v %+v", err, mcpCheck)
	}
	// MCP 工具与 ConnectRPC 共用同一 platformops 服务与同一 worker 会话：
	// 命令全部到达同一条 mTLS 流。
	_, buildConfs, prunes = session.recorded()
	if len(buildConfs) != 3 || buildConfs[2].BuildRole != "SHARED" {
		t.Fatalf("MCP 构建配置未走同一 worker 会话: %+v", buildConfs)
	}
	if len(prunes) != 2 {
		t.Fatalf("MCP 缓存清理未走同一 worker 会话: %+v", prunes)
	}

	// 无 worker 的第二集群：显式 cluster_id 解析成功但中继不可达 → 软原因/失败。
	second, err := product.Inventory.CreateCluster(ctx, p, inventory.ClusterInput{Name: "v040离线集群", WorkerID: "v040-idle-worker", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	idleList, err := inventories.ListClusterMachines(ctx, connect.NewRequest(&platformv1.ListClusterMachinesRequest{ClusterId: second.ID}))
	if err != nil || idleList.Msg.Reason == "" {
		t.Fatalf("离线集群机器清单 = %+v %v", idleList.Msg, err)
	}
	if _, err = inventories.PruneBuildCache(ctx, connect.NewRequest(&platformv1.PruneBuildCacheRequest{ClusterId: second.ID, MachineName: "node-1"})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("离线集群缓存清理 = %v", err)
	}
}

// v040AuthTransport adds a Bearer PAT header for the MCP streamable client.
type v040AuthTransport struct {
	token string
	base  http.RoundTripper
}

func (t v040AuthTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	clone := request.Clone(request.Context())
	clone.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(clone)
}
