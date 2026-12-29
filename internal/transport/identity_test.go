package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/gob"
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
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/securecookie"
	"github.com/redis/go-redis/v9"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/domains/session"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

func TestIdentityHTTPRealRedisCSRFAndSessionLifecycle(t *testing.T) {
	address := os.Getenv("TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("未设置TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	username := fmt.Sprintf("admin-%x", suffix)
	remoteAddr := fmt.Sprintf("[2001:db8:feed::%x:%x]:5000", suffix[:2], suffix[2:])
	if _, err := service.InitializeAdmin(context.Background(), username, "http-secure-password"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	base := "http://" + server.Listener.Addr().String()
	cookieSecret := []byte("12345678901234567890123456789012")
	csrfKey := []byte("abcdefghijklmnopqrstuvwxzy123456")
	manager, err := session.New(session.Config{RedisAddress: address, PublicBaseURL: base, CookieKey: cookieSecret, CSRFKey: csrfKey, AllowLocalHTTP: true}, service, access)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	path, handler := NewIdentityHandler(service, manager, zap.NewNop())
	mux := http.NewServeMux()
	mux.Handle("/api"+path, http.StripPrefix("/api", handler))
	next := manager.Middleware(mux)
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 共享 Redis 上 15 分钟登录频控会因重复执行撞上 127.0.0.1，改为随机来源地址隔离。
		r.RemoteAddr = remoteAddr
		next.ServeHTTP(w, r)
	})
	server.Start()
	t.Cleanup(server.Close)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	api := platformv1connect.NewIdentityServiceClient(client, base+"/api")
	ctx := context.Background()
	bootstrap, err := client.Get(base + "/auth/csrf")
	if err != nil {
		t.Fatal(err)
	}
	var csrfResult struct {
		CSRFToken string `json:"csrfToken"`
	}
	if err := json.NewDecoder(bootstrap.Body).Decode(&csrfResult); err != nil {
		t.Fatal(err)
	}
	_ = bootstrap.Body.Close()
	initialRequest := connect.NewRequest(&platformv1.GetSessionRequest{})
	initialRequest.Header().Set("X-CSRF-Token", csrfResult.CSRFToken)
	current, err := api.GetSession(ctx, initialRequest)
	if err != nil {
		t.Fatal(err)
	}
	if current.Msg.User != nil || current.Msg.CsrfToken == "" {
		t.Fatal("匿名会话应仅返回CSRF")
	}
	if _, err := api.Login(ctx, connect.NewRequest(&platformv1.LoginRequest{Username: username, Password: "http-secure-password"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("无CSRF登录未拒绝: %v", err)
	}
	login := connect.NewRequest(&platformv1.LoginRequest{Username: username, Password: "http-secure-password"})
	login.Header().Set("X-CSRF-Token", current.Msg.CsrfToken)
	logged, err := api.Login(ctx, login)
	if err != nil {
		t.Fatal(err)
	}
	if logged.Msg.User == nil {
		t.Fatal("登录未返回用户")
	}
	currentReq := connect.NewRequest(&platformv1.GetSessionRequest{})
	currentReq.Header().Set("X-CSRF-Token", current.Msg.CsrfToken)
	current, err = api.GetSession(ctx, currentReq)
	if err != nil {
		t.Fatal(err)
	}
	if current.Msg.User == nil {
		t.Fatal("Cookie会话未持久化")
	}
	u, _ := url.Parse(base)
	var oldCookie *http.Cookie
	for _, cookie := range jar.Cookies(u) {
		if cookie.Name == "yumme_session" {
			oldCookie = cookie
		}
	}
	if oldCookie == nil {
		t.Fatal("缺少会话Cookie")
	}
	// 解码签名后的 Cookie，核对它只指向服务端会话。数字用户 ID 可能恰好出现在编码的随机字节里。
	var sessionID string
	if err := securecookie.DecodeMulti(oldCookie.Name, oldCookie.Value, &sessionID, securecookie.CodecsFromPairs(cookieSecret)...); err != nil {
		t.Fatal(err)
	}
	if len(sessionID) < 32 || sessionID == logged.Msg.User.Id {
		t.Fatal("Cookie 中应仅保存不透明的会话标识")
	}
	rawURL := address
	if !strings.Contains(rawURL, "://") {
		rawURL = "redis://" + rawURL
	}
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	rdb := redis.NewClient(options)
	t.Cleanup(func() { _ = rdb.Close() })
	payload, err := rdb.Get(ctx, "yumme:session:"+sessionID).Bytes()
	if err != nil {
		t.Fatal(err)
	}
	var values map[any]any
	if err := gob.NewDecoder(bytes.NewReader(payload)).Decode(&values); err != nil {
		t.Fatal(err)
	}
	if values["user_id"] != logged.Msg.User.Id {
		t.Fatal("服务端会话未保存用户身份")
	}

	// 对外JSON含未知托管字段时必须明确拒绝，不能静默丢弃。
	request, err := http.NewRequest(http.MethodPost, base+"/api/platform.v1.IdentityService/Login", strings.NewReader(fmt.Sprintf(`{"username":%q,"password":"http-secure-password","nodeId":"override"}`, username)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Connect-Protocol-Version", "1")
	request.Header.Set("X-CSRF-Token", current.Msg.CsrfToken)
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != 400 {
		t.Fatalf("未知字段未拒绝: %d %s", response.StatusCode, body)
	}

	cross, err := http.NewRequest(http.MethodPost, base+"/api/platform.v1.IdentityService/Logout", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	cross.Header.Set("Content-Type", "application/json")
	cross.Header.Set("Origin", "https://evil.test")
	cross.Header.Set("X-CSRF-Token", current.Msg.CsrfToken)
	response, err = client.Do(cross)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatal("跨站写未拒绝")
	}

	// Authorization存在即不借用Cookie，即使Cookie身份有效。
	invalid := connect.NewRequest(&platformv1.GetSessionRequest{})
	invalid.Header().Set("Authorization", "Bearer invalid")
	if _, err := api.GetSession(ctx, invalid); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("无效Bearer借用Cookie: %v", err)
	}

	logout := connect.NewRequest(&platformv1.LogoutRequest{})
	logout.Header().Set("X-CSRF-Token", current.Msg.CsrfToken)
	if _, err := api.Logout(ctx, logout); err != nil {
		t.Fatal(err)
	}
	currentReq = connect.NewRequest(&platformv1.GetSessionRequest{})
	currentReq.Header().Set("X-CSRF-Token", current.Msg.CsrfToken)
	current, err = api.GetSession(ctx, currentReq)
	if err != nil {
		t.Fatal(err)
	}
	if current.Msg.User != nil {
		t.Fatal("退出后仍有身份")
	}
	// 重放退出前Cookie也必须无身份。
	plainClient := &http.Client{}
	replay, _ := http.NewRequest(http.MethodPost, base+"/api/platform.v1.IdentityService/GetSession", strings.NewReader(`{}`))
	replay.Header.Set("Content-Type", "application/json")
	replay.Header.Set("X-CSRF-Token", current.Msg.CsrfToken)
	for _, cookie := range jar.Cookies(u) {
		if cookie.Name == "yumme_csrf" {
			replay.AddCookie(cookie)
		}
	}
	replay.AddCookie(oldCookie)
	response, err = plainClient.Do(replay)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var result map[string]any
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatal(err)
	}
	if result["user"] != nil {
		t.Fatalf("退出旧cookie可重放: %v", result)
	}
}

// totpBrowser is one browser profile: cookie jar, API client, and its bound
// CSRF token for mutating RPCs.
type totpBrowser struct {
	client *http.Client
	api    platformv1connect.IdentityServiceClient
	csrf   string
	// cookies returns a named cookie from this browser's jar (nil if absent).
	cookies func(name string) *http.Cookie
}

func (b totpBrowser) setCSRF(header http.Header) { header.Set("X-CSRF-Token", b.csrf) }

// startTOTPE2E boots the real identity service behind the session middleware
// with TOTP encryption enabled. Per-run random usernames and source addresses
// keep the shared PostgreSQL schema and Redis login rate limit isolated.
func startTOTPE2E(t *testing.T) (*identity.Service, string, string, totpBrowser, totpBrowser) {
	t.Helper()
	address := os.Getenv("TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("未设置TEST_REDIS_ADDR")
	}
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	key, err := security.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(key)
	if err != nil {
		t.Fatal(err)
	}
	service.EnableTOTP(box)
	var suffix [4]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	adminUsername := fmt.Sprintf("totp-admin-%x", suffix)
	remoteAddr := fmt.Sprintf("[2001:db8:beef::%x:%x]:5000", suffix[:2], suffix[2:])
	if _, err := service.InitializeAdmin(context.Background(), adminUsername, "admin-secure-password"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	base := "http://" + server.Listener.Addr().String()
	manager, err := session.New(session.Config{
		RedisAddress: address, PublicBaseURL: base,
		CookieKey:      []byte("12345678901234567890123456789012"),
		CSRFKey:        []byte("abcdefghijklmnopqrstuvwxzy123456"),
		AllowLocalHTTP: true,
	}, service, access)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	path, handler := NewIdentityHandler(service, manager, zap.NewNop())
	mux := http.NewServeMux()
	mux.Handle("/api"+path, http.StripPrefix("/api", handler))
	next := manager.Middleware(mux)
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 共享 Redis 上 15 分钟登录频控会因重复执行撞上 127.0.0.1，改为随机来源地址隔离。
		r.RemoteAddr = remoteAddr
		next.ServeHTTP(w, r)
	})
	server.Start()
	t.Cleanup(server.Close)

	// newBrowser profiles one independent cookie jar and binds its CSRF token.
	newBrowser := func() totpBrowser {
		jar, _ := cookiejar.New(nil)
		client := &http.Client{Jar: jar}
		bootstrap, err := client.Get(base + "/auth/csrf")
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			CSRFToken string `json:"csrfToken"`
		}
		if err := json.NewDecoder(bootstrap.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		_ = bootstrap.Body.Close()
		parsed, _ := url.Parse(base)
		return totpBrowser{
			client: client,
			api:    platformv1connect.NewIdentityServiceClient(client, base+"/api"),
			csrf:   payload.CSRFToken,
			cookies: func(name string) *http.Cookie {
				for _, cookie := range jar.Cookies(parsed) {
					if cookie.Name == name {
						return cookie
					}
				}
				return nil
			},
		}
	}
	return service, base, adminUsername, newBrowser(), newBrowser()
}

// totpE2ECode computes the authenticator code for the current RFC 6238 step.
func totpE2ECode(t *testing.T, secret string) string {
	t.Helper()
	code, err := security.GenerateTOTPCode(secret, time.Now().UTC().Unix()/int64(security.TOTPPeriod))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// totpE2ECodeAt computes the code for an explicit RFC 6238 step.
func totpE2ECodeAt(t *testing.T, secret string, step int64) string {
	t.Helper()
	code, err := security.GenerateTOTPCode(secret, step)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// Full browser flow: enrollment, MFA login with the challenge lifecycle,
// replay rejection, self-service disable, and administrator break-glass reset.
// Bearer tokens must be rejected by every one of the five TOTP RPCs, and the
// password step alone must never set a session cookie for MFA accounts.
func TestIdentityTOTPMFALoginAndSelfServiceLifecycle(t *testing.T) {
	service, base, adminUsername, admin, target := startTOTPE2E(t)
	ctx := context.Background()

	// Provision a normal member account through the real activation flow; a
	// random username keeps the shared Redis account rate limit isolated.
	var memberSuffix [4]byte
	if _, err := rand.Read(memberSuffix[:]); err != nil {
		t.Fatal(err)
	}
	memberUsername := fmt.Sprintf("mfa-member-%x", memberSuffix)
	adminP, err := service.ResolveAdminPrincipal(ctx, adminUsername)
	if err != nil {
		t.Fatal(err)
	}
	created, err := service.CreateUser(ctx, adminP, memberUsername, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.CompletePasswordReset(ctx, created.ActivationToken, "member-secure-password"); err != nil {
		t.Fatal(err)
	}
	targetID := created.User.ID

	// Admin signs in and mints a PAT for the Bearer-rejection assertions.
	adminLogin := connect.NewRequest(&platformv1.LoginRequest{Username: adminUsername, Password: "admin-secure-password"})
	admin.setCSRF(adminLogin.Header())
	if _, err := admin.api.Login(ctx, adminLogin); err != nil {
		t.Fatal(err)
	}
	tokenRequest := connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "bearer-probe", Scopes: []string{"platform:read", "platform:write"}})
	admin.setCSRF(tokenRequest.Header())
	pat, err := admin.api.CreateAccessToken(ctx, tokenRequest)
	if err != nil {
		t.Fatal(err)
	}
	bearerAPI := platformv1connect.NewIdentityServiceClient(&http.Client{}, base+"/api")
	bearer := pat.Msg.Plaintext
	bearerProbes := []struct {
		name string
		call func() error
	}{
		{"VerifyLoginTOTP", func() error {
			request := connect.NewRequest(&platformv1.VerifyLoginTOTPRequest{ChallengeToken: "ym_mfa_probe", Code: "123456"})
			request.Header().Set("Authorization", "Bearer "+bearer)
			_, err := bearerAPI.VerifyLoginTOTP(ctx, request)
			return err
		}},
		{"BeginTOTPSetup", func() error {
			request := connect.NewRequest(&platformv1.BeginTOTPSetupRequest{})
			request.Header().Set("Authorization", "Bearer "+bearer)
			_, err := bearerAPI.BeginTOTPSetup(ctx, request)
			return err
		}},
		{"ConfirmTOTPSetup", func() error {
			request := connect.NewRequest(&platformv1.ConfirmTOTPSetupRequest{Code: "123456"})
			request.Header().Set("Authorization", "Bearer "+bearer)
			_, err := bearerAPI.ConfirmTOTPSetup(ctx, request)
			return err
		}},
		{"DisableTOTP", func() error {
			request := connect.NewRequest(&platformv1.DisableTOTPRequest{Password: "x"})
			request.Header().Set("Authorization", "Bearer "+bearer)
			_, err := bearerAPI.DisableTOTP(ctx, request)
			return err
		}},
		{"ResetUserTOTP", func() error {
			request := connect.NewRequest(&platformv1.ResetUserTOTPRequest{UserId: targetID, Password: "x"})
			request.Header().Set("Authorization", "Bearer "+bearer)
			_, err := bearerAPI.ResetUserTOTP(ctx, request)
			return err
		}},
	}
	for _, probe := range bearerProbes {
		if err := probe.call(); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("Bearer %s 未拒绝: %v", probe.name, err)
		}
	}

	// The member logs in with the password only before 2FA is enabled.
	firstLogin := connect.NewRequest(&platformv1.LoginRequest{Username: created.User.Username, Password: "member-secure-password"})
	target.setCSRF(firstLogin.Header())
	first, err := target.api.Login(ctx, firstLogin)
	if err != nil {
		t.Fatal(err)
	}
	if first.Msg.MfaRequired || first.Msg.User == nil || first.Msg.User.TotpEnabled {
		t.Fatalf("未开启 2FA 的登录结果异常: %+v", first.Msg)
	}

	// Self-service enrollment: begin returns a one-time payload, confirm pins it.
	begin := connect.NewRequest(&platformv1.BeginTOTPSetupRequest{})
	target.setCSRF(begin.Header())
	enrollment, err := target.api.BeginTOTPSetup(ctx, begin)
	if err != nil {
		t.Fatal(err)
	}
	if enrollment.Msg.Secret == "" || !strings.HasPrefix(enrollment.Msg.OtpauthUrl, "otpauth://totp/Yumme:"+created.User.Username+"?") || enrollment.Msg.ExpiresAt == "" {
		t.Fatalf("开启设置返回异常: %+v", enrollment.Msg)
	}
	if !strings.Contains(enrollment.Msg.OtpauthUrl, "secret="+enrollment.Msg.Secret) {
		t.Fatalf("otpauth URI 缺少秘密: %s", enrollment.Msg.OtpauthUrl)
	}
	rebegin := connect.NewRequest(&platformv1.BeginTOTPSetupRequest{})
	target.setCSRF(rebegin.Header())
	rotated, err := target.api.BeginTOTPSetup(ctx, rebegin)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Msg.Secret == enrollment.Msg.Secret {
		t.Fatal("重新开始设置未更换秘密")
	}
	confirm := connect.NewRequest(&platformv1.ConfirmTOTPSetupRequest{Code: "12a456"})
	target.setCSRF(confirm.Header())
	if _, err := target.api.ConfirmTOTPSetup(ctx, confirm); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("非法验证码确认未被拒绝: %v", err)
	}
	confirm = connect.NewRequest(&platformv1.ConfirmTOTPSetupRequest{Code: totpE2ECode(t, rotated.Msg.Secret)})
	target.setCSRF(confirm.Header())
	confirmed, err := target.api.ConfirmTOTPSetup(ctx, confirm)
	if err != nil {
		t.Fatal(err)
	}
	if !confirmed.Msg.User.TotpEnabled || confirmed.Msg.User.Id != targetID {
		t.Fatalf("确认后 2FA 未开启: %+v", confirmed.Msg.User)
	}
	rebegin = connect.NewRequest(&platformv1.BeginTOTPSetupRequest{})
	target.setCSRF(rebegin.Header())
	if _, err := target.api.BeginTOTPSetup(ctx, rebegin); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("已启用账号再次开启设置未被拒绝: %v", err)
	}

	// Logout, then the password step alone must NOT establish a session.
	logout := connect.NewRequest(&platformv1.LogoutRequest{})
	target.setCSRF(logout.Header())
	if _, err := target.api.Logout(ctx, logout); err != nil {
		t.Fatal(err)
	}
	mfaLogin := connect.NewRequest(&platformv1.LoginRequest{Username: created.User.Username, Password: "member-secure-password"})
	target.setCSRF(mfaLogin.Header())
	mfaRequired, err := target.api.Login(ctx, mfaLogin)
	if err != nil {
		t.Fatal(err)
	}
	if !mfaRequired.Msg.MfaRequired || mfaRequired.Msg.ChallengeToken == "" || mfaRequired.Msg.User != nil {
		t.Fatalf("MFA 登录响应异常: %+v", mfaRequired.Msg)
	}
	if target.cookies("yumme_session") != nil {
		t.Fatal("MFA 登录不得设置会话 Cookie")
	}
	challenge := mfaRequired.Msg.ChallengeToken

	// Wrong code: rejected, and still no session cookie.
	wrong := connect.NewRequest(&platformv1.VerifyLoginTOTPRequest{ChallengeToken: challenge, Code: "000000"})
	target.setCSRF(wrong.Header())
	if _, err := target.api.VerifyLoginTOTP(ctx, wrong); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("错误验证码未被拒绝: %v", err)
	}
	if target.cookies("yumme_session") != nil {
		t.Fatal("错误验证码后设置了会话 Cookie")
	}
	// The correct code establishes the session and returns the user.
	// The confirming code pinned its exact step, so the login must consume a
	// fresh code from the following step (still inside the ±1 skew window).
	acceptedCode := totpE2ECodeAt(t, rotated.Msg.Secret, time.Now().UTC().Unix()/int64(security.TOTPPeriod)+1)
	valid := connect.NewRequest(&platformv1.VerifyLoginTOTPRequest{ChallengeToken: challenge, Code: acceptedCode})
	target.setCSRF(valid.Header())
	completed, err := target.api.VerifyLoginTOTP(ctx, valid)
	if err != nil {
		t.Fatal(err)
	}
	if completed.Msg.User == nil || !completed.Msg.User.TotpEnabled || completed.Msg.User.Id != targetID {
		t.Fatalf("二次验证结果异常: %+v", completed.Msg.User)
	}
	if target.cookies("yumme_session") == nil {
		t.Fatal("二次验证成功未设置会话 Cookie")
	}
	sessionRequest := connect.NewRequest(&platformv1.GetSessionRequest{})
	target.setCSRF(sessionRequest.Header())
	sessionState, err := target.api.GetSession(ctx, sessionRequest)
	if err != nil || sessionState.Msg.User == nil || sessionState.Msg.User.Id != targetID {
		t.Fatalf("MFA 会话不可用: %v", err)
	}

	// Replaying the same code string on a fresh challenge is rejected by the
	// persisted last_used_step even inside the cryptographic skew window.
	replayLogin := connect.NewRequest(&platformv1.LoginRequest{Username: created.User.Username, Password: "member-secure-password"})
	target.setCSRF(replayLogin.Header())
	replayChallenge, err := target.api.Login(ctx, replayLogin)
	if err != nil {
		t.Fatal(err)
	}
	replay := connect.NewRequest(&platformv1.VerifyLoginTOTPRequest{ChallengeToken: replayChallenge.Msg.ChallengeToken, Code: acceptedCode})
	target.setCSRF(replay.Header())
	if _, err := target.api.VerifyLoginTOTP(ctx, replay); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("验证码重放未被拒绝: %v", err)
	}
	// The already-consumed challenge can never establish a second session.
	consumedReplay := connect.NewRequest(&platformv1.VerifyLoginTOTPRequest{ChallengeToken: challenge, Code: totpE2ECode(t, rotated.Msg.Secret)})
	target.setCSRF(consumedReplay.Header())
	if _, err := target.api.VerifyLoginTOTP(ctx, consumedReplay); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("已消费挑战重放未被拒绝: %v", err)
	}

	// Self-service disable keeps this tab signed in with the refreshed principal.
	disable := connect.NewRequest(&platformv1.DisableTOTPRequest{Password: "member-secure-password"})
	target.setCSRF(disable.Header())
	disabled, err := target.api.DisableTOTP(ctx, disable)
	if err != nil {
		t.Fatal(err)
	}
	if disabled.Msg.User.TotpEnabled {
		t.Fatalf("关闭后 2FA 仍开启: %+v", disabled.Msg.User)
	}
	sessionRequest = connect.NewRequest(&platformv1.GetSessionRequest{})
	target.setCSRF(sessionRequest.Header())
	if sessionState, err = target.api.GetSession(ctx, sessionRequest); err != nil || sessionState.Msg.User == nil {
		t.Fatalf("关闭后当前会话被登出: %v", err)
	}
	disable = connect.NewRequest(&platformv1.DisableTOTPRequest{Password: "member-secure-password"})
	target.setCSRF(disable.Header())
	if _, err := target.api.DisableTOTP(ctx, disable); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("未启用时关闭未被拒绝: %v", err)
	}

	// Re-enroll, then administrator break-glass reset with the admin's own password.
	rebegin = connect.NewRequest(&platformv1.BeginTOTPSetupRequest{})
	target.setCSRF(rebegin.Header())
	reEnrollment, err := target.api.BeginTOTPSetup(ctx, rebegin)
	if err != nil {
		t.Fatal(err)
	}
	confirm = connect.NewRequest(&platformv1.ConfirmTOTPSetupRequest{Code: totpE2ECode(t, reEnrollment.Msg.Secret)})
	target.setCSRF(confirm.Header())
	if _, err := target.api.ConfirmTOTPSetup(ctx, confirm); err != nil {
		t.Fatal(err)
	}
	wrongPasswordReset := connect.NewRequest(&platformv1.ResetUserTOTPRequest{UserId: targetID, Password: "wrong-admin-password"})
	admin.setCSRF(wrongPasswordReset.Header())
	if _, err := admin.api.ResetUserTOTP(ctx, wrongPasswordReset); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("管理员密码错误未被拒绝: %v", err)
	}
	selfReset := connect.NewRequest(&platformv1.ResetUserTOTPRequest{UserId: adminP.UserID, Password: "admin-secure-password"})
	admin.setCSRF(selfReset.Header())
	if _, err := admin.api.ResetUserTOTP(ctx, selfReset); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("自我重置未被拒绝: %v", err)
	}
	resetRequest := connect.NewRequest(&platformv1.ResetUserTOTPRequest{UserId: targetID, Password: "admin-secure-password"})
	admin.setCSRF(resetRequest.Header())
	reset, err := admin.api.ResetUserTOTP(ctx, resetRequest)
	if err != nil {
		t.Fatal(err)
	}
	// AuthVersion: users start at 1; +1 at activation, +1 at each reset — the
	// self-service disable and the administrator break-glass reset each bump it.
	if reset.Msg.User.TotpEnabled || reset.Msg.User.Id != targetID || reset.Msg.User.AuthVersion != created.User.AuthVersion+3 {
		t.Fatalf("重置结果异常: %+v", reset.Msg.User)
	}
	// The target's old session was revoked by the version bump.
	sessionRequest = connect.NewRequest(&platformv1.GetSessionRequest{})
	target.setCSRF(sessionRequest.Header())
	if sessionState, err = target.api.GetSession(ctx, sessionRequest); err != nil || sessionState.Msg.User != nil {
		t.Fatalf("重置后目标旧会话仍有效: %+v", sessionState.Msg.User)
	}
	// The member logs in again with the password only.
	afterReset := connect.NewRequest(&platformv1.LoginRequest{Username: created.User.Username, Password: "member-secure-password"})
	target.setCSRF(afterReset.Header())
	plainAgain, err := target.api.Login(ctx, afterReset)
	if err != nil {
		t.Fatal(err)
	}
	if plainAgain.Msg.MfaRequired || plainAgain.Msg.User == nil || plainAgain.Msg.User.TotpEnabled {
		t.Fatalf("重置后登录仍要求 2FA: %+v", plainAgain.Msg.User)
	}
}
