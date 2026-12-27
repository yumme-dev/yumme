package oauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

type fakeIdP struct {
	server                 *httptest.Server
	key                    *rsa.PrivateKey
	mu                     sync.Mutex
	nonce, challenge, mode string
	username               string
	exchanges              int
	discoveryUnavailable   atomic.Bool
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &fakeIdP{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		if idp.discoveryUnavailable.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": idp.server.URL, "authorization_endpoint": idp.server.URL + "/authorize", "token_endpoint": idp.server.URL + "/token", "jwks_uri": idp.server.URL + "/keys", "response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /keys", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &idp.key.PublicKey, KeyID: "kid", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil {
			http.Error(w, "bad", 400)
			return
		}
		idp.mu.Lock()
		nonce, challenge, mode, username := idp.nonce, idp.challenge, idp.mode, idp.username
		idp.exchanges++
		idp.mu.Unlock()
		hash := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if r.Form.Get("code") != "provider-code" || base64.RawURLEncoding.EncodeToString(hash[:]) != challenge {
			http.Error(w, "invalid grant", 400)
			return
		}
		signerKey := idp.key
		if mode == "signature" {
			var err error
			signerKey, err = rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				http.Error(w, "key error", 500)
				return
			}
		}
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: signerKey}, (&jose.SignerOptions{}).WithHeader("kid", "kid"))
		if err != nil {
			http.Error(w, "signer", 500)
			return
		}
		issuer, audience, subject := idp.server.URL, "oidc-client", "subject-a"
		expiry := time.Now().Add(time.Hour)
		switch mode {
		case "issuer":
			issuer = "https://wrong.example"
		case "audience":
			audience = "wrong-client"
		case "nonce":
			nonce = "wrong-nonce"
		case "expired":
			expiry = time.Now().Add(-time.Hour)
		case "unbound":
			subject = "unbound-subject"
		}
		claims := map[string]any{"iss": issuer, "aud": audience, "sub": subject, "exp": expiry.Unix(), "iat": time.Now().Unix(), "nonce": nonce, "email": "dev@example.com", "email_verified": true}
		if username != "" {
			claims["preferred_username"] = username
		}
		token, err := jwt.Signed(signer).Claims(claims).Serialize()
		if err != nil {
			http.Error(w, "jwt", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "external-idp-access-never-platform-token", "token_type": "Bearer", "id_token": token, "expires_in": 3600})
	})
	idp.server = httptest.NewServer(mux)
	t.Cleanup(idp.server.Close)
	return idp
}

// oidcService builds a second service over the same environment with loopback
// allowed and registers the fake IdP as a runtime-editable oidc_providers row
// through CreateOIDCProvider (never through the removed static config map).
func (e *environment) oidcService(t *testing.T, idp *fakeIdP) *Service {
	t.Helper()
	return e.oidcServiceAutoProvision(t, idp, false)
}

func (e *environment) oidcServiceAutoProvision(t *testing.T, idp *fakeIdP, autoProvision bool) *Service {
	t.Helper()
	service, err := NewService(e.db, e.access, e.identity, Config{PublicBaseURL: baseURL, HMACSecret: []byte(strings.Repeat("x", 32)), AllowInsecureLoopback: true, Redis: newTestRedis(t), Box: newTestBox(t)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateOIDCProvider(context.Background(), e.root, OIDCProviderInput{Name: "team", DisplayName: "Team IdP", Issuer: idp.server.URL, ClientID: "oidc-client", ClientSecret: "provider-secret", Enabled: true, AutoProvision: autoProvision}); err != nil {
		t.Fatal(err)
	}
	return service
}
func startFake(t *testing.T, service *Service, idp *fakeIdP, mode string) (string, string) {
	t.Helper()
	binding := strings.Repeat("browser-binding-random-", 3)
	start, err := service.StartOIDC(context.Background(), "team", binding)
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(start.URL)
	if err != nil {
		t.Fatal(err)
	}
	query := target.Query()
	if query.Get("code_challenge_method") != "S256" || query.Get("nonce") == "" || query.Get("state") == "" {
		t.Fatalf("OIDC缺少安全参数:%s", target)
	}
	if !strings.HasPrefix(start.URL, idp.server.URL+"/authorize") {
		t.Fatalf("授权端点未指向当前身份源:%s", target)
	}
	idp.mu.Lock()
	idp.nonce = query.Get("nonce")
	idp.challenge = query.Get("code_challenge")
	idp.mode = mode
	idp.mu.Unlock()
	return query.Get("state"), binding
}
func TestOIDCIssuerSubjectBindingAndReplay(t *testing.T) {
	e := setup(t)
	idp := newFakeIdP(t)
	service := e.oidcService(t, idp)
	if err := service.BindExternalIdentity(context.Background(), e.p, "team", "subject-a", developerID); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通人可绑定身份:%v", err)
	}
	if err := service.BindExternalIdentity(context.Background(), e.root, "team", "subject-a", developerID); err != nil {
		t.Fatal(err)
	}
	if err := service.BindExternalIdentity(context.Background(), e.root, "team", "subject-a", viewerID); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("绑定可转移:%v", err)
	}
	// 绑定行携带 oidc_providers 主键，client secret 以 ENC(v1.…) 加密落库。
	var boundRow oidcBindingRecord
	if err := e.db.First(&boundRow, "issuer = ? AND subject = ?", idp.server.URL, "subject-a").Error; err != nil {
		t.Fatal(err)
	}
	var providerRow oidcProviderRecord
	if err := e.db.First(&providerRow, "name = ?", "team").Error; err != nil {
		t.Fatal(err)
	}
	if boundRow.ProviderID == nil || *boundRow.ProviderID != providerRow.ID {
		t.Fatalf("绑定缺少 provider_id: %+v", boundRow)
	}
	if !strings.HasPrefix(providerRow.EncryptedClientSecret, "ENC(v1.") {
		t.Fatalf("client secret 未加密落库: %q", providerRow.EncryptedClientSecret)
	}
	state, binding := startFake(t, service, idp, "")
	p, err := service.CompleteOIDC(context.Background(), "team", state, "provider-code", binding)
	if err != nil || p.UserID != developerID || p.IsBearer() {
		t.Fatalf("OIDC返回身份:%+v %v", p, err)
	}
	if _, err := service.CompleteOIDC(context.Background(), "team", state, "provider-code", binding); !errors.Is(err, ErrOIDC) {
		t.Fatalf("OIDC state可重放:%v", err)
	}
	// 登录状态是单次消费：验证后已从 ephemeral 存储原子移除，PKCE verifier 不再存在。
	raw, err := service.ephemeral.get(context.Background(), oidcLoginKey(state))
	if err != nil || raw != "" {
		t.Fatalf("OIDC state 未被消费: %v %q", err, raw)
	}
}

func TestOIDCDiscoveryOutageDoesNotPreventServiceStartup(t *testing.T) {
	e := setup(t)
	idp := newFakeIdP(t)
	idp.discoveryUnavailable.Store(true)
	service := e.oidcService(t, idp)
	ctx := context.Background()
	if err := service.BindExternalIdentity(ctx, e.root, "team", "subject-a", developerID); err != nil {
		t.Fatalf("身份源不可用时无法绑定已知身份：%v", err)
	}
	if _, err := service.StartOIDC(ctx, "team", strings.Repeat("a", 32)); !errors.Is(err, ErrOIDC) {
		t.Fatalf("身份源不可用时启动了团队登录：%v", err)
	}
	idp.discoveryUnavailable.Store(false)
	state, binding := startFake(t, service, idp, "")
	p, err := service.CompleteOIDC(ctx, "team", state, "provider-code", binding)
	if err != nil || p.UserID != developerID {
		t.Fatalf("身份源恢复后未能登录：%+v，%v", p, err)
	}
}

func TestOIDCNegativeSignatureClaimsAndBrowserBinding(t *testing.T) {
	e := setup(t)
	idp := newFakeIdP(t)
	service := e.oidcService(t, idp)
	if err := service.BindExternalIdentity(context.Background(), e.root, "team", "subject-a", developerID); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"issuer", "audience", "nonce", "signature", "expired", "unbound"} {
		t.Run(mode, func(t *testing.T) {
			state, binding := startFake(t, service, idp, mode)
			if _, err := service.CompleteOIDC(context.Background(), "team", state, "provider-code", binding); !errors.Is(err, ErrOIDC) {
				t.Fatalf("无效OIDC通过:%v", err)
			}
		})
	}
	state, binding := startFake(t, service, idp, "")
	if _, err := service.CompleteOIDC(context.Background(), "team", state, "provider-code", strings.Repeat("other-browser", 4)); !errors.Is(err, ErrOIDC) {
		t.Fatalf("未绑定浏览器通过:%v", err)
	}
	// 错误 browser binding 不消费 state：同一 state 用正确 binding 仍可完成。
	if _, err := service.CompleteOIDC(context.Background(), "team", state, "provider-code", binding); err != nil {
		t.Fatalf("错binding污染合法state:%v", err)
	}
	// 同email的未绑定subject绝不能自动合并到现有dev，用户数量保持不变。
	var count int64
	if err := e.db.Table("users").Count(&count).Error; err != nil || count != 3 {
		t.Fatalf("外部自动建用户:%d %v", count, err)
	}
}
func TestOIDCConcurrentSingleConsumption(t *testing.T) {
	e := setup(t)
	idp := newFakeIdP(t)
	service := e.oidcService(t, idp)
	if err := service.BindExternalIdentity(context.Background(), e.root, "team", "subject-a", developerID); err != nil {
		t.Fatal(err)
	}
	state, binding := startFake(t, service, idp, "")
	start := make(chan struct{})
	out := make(chan error, 2)
	var wait sync.WaitGroup
	for i := 0; i < 2; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, err := service.CompleteOIDC(context.Background(), "team", state, "provider-code", binding)
			out <- err
		}()
	}
	close(start)
	wait.Wait()
	close(out)
	good := 0
	for err := range out {
		if err == nil {
			good++
		} else if !errors.Is(err, ErrOIDC) {
			t.Fatal(err)
		}
	}
	idp.mu.Lock()
	calls := idp.exchanges
	idp.mu.Unlock()
	if good != 1 || calls != 1 {
		t.Fatalf("state并发成功=%d provider exchange=%d", good, calls)
	}
}

// 编辑或停用 oidc_providers 行立即生效：updated_at 变化使 discovery 缓存失效，
// 下一次请求重新发现身份源，无需重启。
func TestOIDCProviderEditAndDisableTakeEffectWithoutRestart(t *testing.T) {
	e := setup(t)
	idp := newFakeIdP(t)
	other := newFakeIdP(t)
	service := e.oidcService(t, idp)
	ctx := context.Background()
	if err := service.BindExternalIdentity(ctx, e.root, "team", "subject-a", developerID); err != nil {
		t.Fatal(err)
	}
	var providerRow oidcProviderRecord
	if err := e.db.First(&providerRow, "name = ?", "team").Error; err != nil {
		t.Fatal(err)
	}
	// 把 issuer 改为第二个身份源：授权端点立即切换且完成登录走新身份源。
	// 新 issuer 下的 subject 尚未绑定，先显式绑定再登录。
	issuer := other.server.URL
	if _, err := service.UpdateOIDCProvider(ctx, e.root, strconv.FormatInt(providerRow.ID, 10), OIDCProviderUpdateInput{Issuer: &issuer}); err != nil {
		t.Fatal(err)
	}
	if err := service.BindExternalIdentity(ctx, e.root, "team", "subject-a", developerID); err != nil {
		t.Fatal(err)
	}
	state, binding := startFake(t, service, other, "")
	if _, err := service.CompleteOIDC(ctx, "team", state, "provider-code", binding); err != nil {
		t.Fatalf("编辑后的身份源登录失败:%v", err)
	}
	// 停用后 StartOIDC 立即失败，公开列表不再展示。
	disabled := false
	if _, err := service.UpdateOIDCProvider(ctx, e.root, strconv.FormatInt(providerRow.ID, 10), OIDCProviderUpdateInput{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.StartOIDC(ctx, "team", strings.Repeat("b", 32)); !errors.Is(err, ErrOIDC) {
		t.Fatalf("停用后仍可发起登录:%v", err)
	}
	publics, err := service.ListPublicOIDCProviders(ctx)
	if err != nil || len(publics) != 0 {
		t.Fatalf("停用后公开列表=%+v %v", publics, err)
	}
	enabled := true
	if _, err := service.UpdateOIDCProvider(ctx, e.root, strconv.FormatInt(providerRow.ID, 10), OIDCProviderUpdateInput{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.StartOIDC(ctx, "team", strings.Repeat("c", 32)); err != nil {
		t.Fatalf("重新启用后无法登录:%v", err)
	}
}

// JIT 自动开通：未绑定身份在 provider.AutoProvision 时创建本地账号（无密码、
// 绑定行带 provider_id、审计记录），同一身份二次登录复用同一账号。
func TestOIDCJITAutoProvisioning(t *testing.T) {
	e := setup(t)
	idp := newFakeIdP(t)
	idp.username = "external.dev"
	service := e.oidcServiceAutoProvision(t, idp, true)
	ctx := context.Background()
	state, binding := startFake(t, service, idp, "unbound")
	p, err := service.CompleteOIDC(ctx, "team", state, "provider-code", binding)
	if err != nil || p.UserID == "" || p.IsBearer() {
		t.Fatalf("JIT 自动开通失败:%+v %v", p, err)
	}
	var user model.User
	if err := e.db.First(&user, "id = ?", p.UserID).Error; err != nil {
		t.Fatal(err)
	}
	if user.Username != "external.dev" || user.Status != model.UserActive || user.InstanceAdmin {
		t.Fatalf("JIT 账号=%+v", user)
	}
	// password_hash 必须是 SQL NULL：该账号没有本地密码。
	if user.PasswordHash != "" {
		t.Fatalf("JIT 账号不应有本地密码: %q", user.PasswordHash)
	}
	var raw struct{ PasswordHash *string }
	if err := e.db.Table("users").Select("password_hash").Where("id = ?", p.UserID).Take(&raw).Error; err != nil || raw.PasswordHash != nil {
		t.Fatalf("password_hash 未落 NULL: %+v %v", raw.PasswordHash, err)
	}
	// 绑定行指向 provider 与新账号。
	var providerRow oidcProviderRecord
	if err := e.db.First(&providerRow, "name = ?", "team").Error; err != nil {
		t.Fatal(err)
	}
	var boundRow oidcBindingRecord
	if err := e.db.First(&boundRow, "issuer = ? AND subject = ?", idp.server.URL, "unbound-subject").Error; err != nil {
		t.Fatal(err)
	}
	if boundRow.ProviderID == nil || *boundRow.ProviderID != providerRow.ID || strconv.FormatInt(boundRow.UserID, 10) != p.UserID {
		t.Fatalf("JIT 绑定行=%+v user=%s", boundRow, p.UserID)
	}
	// 审计：account.oidc.provision。
	var provisionAudit int64
	if err := e.db.Table("audit_events").Where("action = ? AND object_id = ?", "account.oidc.provision", p.UserID).Count(&provisionAudit).Error; err != nil || provisionAudit != 1 {
		t.Fatalf("JIT 审计=%d %v", provisionAudit, err)
	}
	// 二次登录复用同一账号，不重复建户。
	state2, binding2 := startFake(t, service, idp, "unbound")
	p2, err := service.CompleteOIDC(ctx, "team", state2, "provider-code", binding2)
	if err != nil || p2.UserID != p.UserID {
		t.Fatalf("二次 JIT 登录=%+v %v", p2, err)
	}
	var count int64
	if err := e.db.Table("users").Count(&count).Error; err != nil || count != 4 {
		t.Fatalf("用户数=%d %v", count, err)
	}
	// IdP 验证过的 email 以 ENC(v2.…) 加密落库，并可用实例密钥解回。
	var rawEmail struct{ Email *string }
	if err := e.db.Table("users").Select("email").Where("id = ?", p.UserID).Take(&rawEmail).Error; err != nil || rawEmail.Email == nil || !strings.HasPrefix(*rawEmail.Email, "ENC(v2.") {
		t.Fatalf("JIT email 未加密落库: %+v %v", rawEmail.Email, err)
	}
	var contact model.UserContact
	if err := store.WithFieldEncryption(e.db, service.box, service.keys).First(&contact, "id = ?", p.UserID).Error; err != nil || contact.Email != "dev@example.com" {
		t.Fatalf("JIT email 读取=%+v %v", contact.Email, err)
	}
}

// 关闭 JIT 时未绑定身份拒绝登录，用户数量不变；邮箱本地部分与现有用户冲突时
// 用户名追加随机后缀，绝不静默合并账号。
func TestOIDCJITDisabledAndUsernameCollision(t *testing.T) {
	e := setup(t)
	idp := newFakeIdP(t)
	service := e.oidcService(t, idp) // AutoProvision 默认关闭
	ctx := context.Background()
	state, binding := startFake(t, service, idp, "unbound")
	if _, err := service.CompleteOIDC(ctx, "team", state, "provider-code", binding); !errors.Is(err, ErrOIDC) {
		t.Fatalf("未绑定身份在关闭 JIT 时登录成功:%v", err)
	}
	var count int64
	if err := e.db.Table("users").Count(&count).Error; err != nil || count != 3 {
		t.Fatalf("用户数=%d %v", count, err)
	}
	// 开启 JIT：email dev@example.com 的本地部分 dev 已被现有用户占用。
	// 通过 UpdateOIDCProvider 在原 provider 上热改 AutoProvision，无需重启。
	var providerRow oidcProviderRecord
	if err := e.db.First(&providerRow, "name = ?", "team").Error; err != nil {
		t.Fatal(err)
	}
	auto := true
	if _, err := service.UpdateOIDCProvider(ctx, e.root, strconv.FormatInt(providerRow.ID, 10), OIDCProviderUpdateInput{AutoProvision: &auto}); err != nil {
		t.Fatal(err)
	}
	state2, binding2 := startFake(t, service, idp, "unbound")
	p, err := service.CompleteOIDC(ctx, "team", state2, "provider-code", binding2)
	if err != nil || p.UserID == developerID {
		t.Fatalf("冲突用户名未去重:%+v %v", p, err)
	}
	var user model.User
	if err := e.db.First(&user, "id = ?", p.UserID).Error; err != nil || !oidcUsernamePattern.MatchString(user.Username) || !strings.HasPrefix(user.Username, "dev-") {
		t.Fatalf("冲突用户名=%+v %v", user.Username, err)
	}
}

func TestOIDCUsernameDerivation(t *testing.T) {
	cases := map[string]string{
		"external.dev":    "external.dev",
		"  Dev User ":     "dev_user",
		"dev@example.com": "dev",
		"99panic":         "u99panic",
		"__":              "user",
		"ünïcode":         "n_code",
		"a":               "a",
	}
	for input, want := range cases {
		parts := strings.SplitN(input, "@", 2)
		email := ""
		if len(parts) == 2 {
			email = input
			input = parts[0]
		}
		if got := deriveOIDCUsername(input, email, "subject"); got != want {
			t.Fatalf("deriveOIDCUsername(%q,%q)=%q want %q", input, email, got, want)
		}
	}
	// 长输入截断后仍是合法用户名，且带后缀时不超过长度上限。
	long := deriveOIDCUsername(strings.Repeat("x", 200), "", "subject")
	if !oidcUsernamePattern.MatchString(long) {
		t.Fatalf("长用户名=%q", long)
	}
}

func TestOIDCDisabledBlocksStartAndComplete(t *testing.T) {
	e := setup(t)
	idp := newFakeIdP(t)
	service := e.oidcServiceAutoProvision(t, idp, true)
	ctx := context.Background()
	state, binding := startFake(t, service, idp, "unbound")
	// Disable OAuth/OIDC mid-flight after authorization started.
	if err := e.db.Exec("INSERT INTO settings(scope_type,scope_id,setting_key,value) VALUES ('INSTANCE',0,'auth.oauth_enabled','false')").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.StartOIDC(ctx, "team", strings.Repeat("b", 40)); !errors.Is(err, ErrOIDC) {
		t.Fatalf("disabled StartOIDC=%v want ErrOIDC", err)
	}
	if _, err := service.CompleteOIDC(ctx, "team", state, "provider-code", binding); !errors.Is(err, ErrOIDC) {
		t.Fatalf("disabled CompleteOIDC=%v want ErrOIDC", err)
	}
	var users int64
	if err := e.db.Model(&model.User{}).Count(&users).Error; err != nil || users != 3 {
		t.Fatalf("disabled OIDC must not JIT-provision users: count=%d err=%v", users, err)
	}
	var audits int64
	if err := e.db.Model(&model.AuditEvent{}).Where("action IN ?", []string{"account.oidc.login", "account.oidc.provision"}).Count(&audits).Error; err != nil || audits != 0 {
		t.Fatalf("disabled OIDC must not record login/provision audits: count=%d err=%v", audits, err)
	}
}
