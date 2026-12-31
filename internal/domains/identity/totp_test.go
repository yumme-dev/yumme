package identity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	redis "github.com/redis/go-redis/v9"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

const totpTestPassword = "a-totp-user-password"

// totpFixture reuses the plain identity fixture plus an enabled TOTP key box.
type totpFixture struct {
	fixture
	box *security.SecretBox
}

func setupTOTP(t *testing.T) totpFixture {
	t.Helper()
	f := setup(t)
	key, err := security.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(key)
	if err != nil {
		t.Fatal(err)
	}
	f.service.EnableTOTP(box)
	return totpFixture{fixture: f, box: box}
}

// newTOTPUser provisions an activated password account through the real
// activation flow and returns its session principal.
func newTOTPUser(t *testing.T, f totpFixture, username string) (model.User, authorization.Principal) {
	t.Helper()
	created, err := f.service.CreateUser(f.ctx(), f.admin, username, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.CompletePasswordSetup(f.ctx(), created.ActivationToken, totpTestPassword); err != nil {
		t.Fatal(err)
	}
	var user model.User
	if err := f.db.First(&user, "id = ?", created.User.ID).Error; err != nil {
		t.Fatal(err)
	}
	return user, principal(user)
}

func (f fixture) ctx() context.Context { return context.Background() }

// currentTOTPStep mirrors RFC 6238's step computation. Codes generated for the
// step computed just before a domain call stay inside ValidateTOTP's ±1 window
// whether or not a 30s boundary is crossed mid-test, and the matched step is
// always exactly the generated step.
func currentTOTPStep() int64 { return time.Now().UTC().Unix() / int64(security.TOTPPeriod) }

func totpCode(t *testing.T, secret string, step int64) string {
	t.Helper()
	code, err := security.GenerateTOTPCode(secret, step)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func countAuditEvents(t *testing.T, f fixture, action, objectID string) int64 {
	t.Helper()
	var count int64
	if err := f.db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ?", action, objectID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func totpCredentialRow(t *testing.T, f totpFixture, userID string) totpCredential {
	t.Helper()
	var credential totpCredential
	// Reads must carry the key context: the encrypted column fails closed.
	if err := store.WithFieldEncryption(f.db, f.box).First(&credential, "user_id = ?", userID).Error; err != nil {
		t.Fatalf("读取 TOTP 凭据: %v", err)
	}
	return credential
}

func TestTOTPSetupConfirmLifecycle(t *testing.T) {
	f := setupTOTP(t)
	ctx := f.ctx()
	user, p := newTOTPUser(t, f, "totp-user")

	// Without an injected key box every TOTP method fails closed.
	unboxed, err := NewService(f.db, f.access)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unboxed.BeginTOTPSetup(ctx, p, "Yumme"); !errors.Is(err, ErrTOTPDisabled) {
		t.Fatalf("未注入密钥时开启设置未被拒绝: %v", err)
	}
	if _, err := unboxed.ConfirmTOTPSetup(ctx, p, "123456"); !errors.Is(err, ErrTOTPDisabled) {
		t.Fatalf("未注入密钥时确认未被拒绝: %v", err)
	}
	if _, _, err := unboxed.VerifyLoginTOTP(ctx, user.ID, 1, "123456"); !errors.Is(err, ErrTOTPDisabled) {
		t.Fatalf("未注入密钥时验证未被拒绝: %v", err)
	}
	// Bearer credentials never reach the setup RPCs.
	bearer := authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion, TokenID: "501"}
	if _, err := f.service.BeginTOTPSetup(ctx, bearer, "Yumme"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("Bearer 开启设置未被拒绝: %v", err)
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, bearer, "123456"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("Bearer 确认未被拒绝: %v", err)
	}

	// Single-factor logins still write account.login immediately.
	if _, _, mfa, err := f.service.VerifyCredentials(ctx, "totp-user", totpTestPassword); err != nil || mfa {
		t.Fatalf("未开启 2FA 时 mfa 标记错误: mfa=%v err=%v", mfa, err)
	}
	if countAuditEvents(t, f.fixture, "account.login", user.ID) != 1 {
		t.Fatal("单因子登录未记录 account.login")
	}

	// Passwordless accounts cannot enroll (they could never pass DisableTOTP).
	unactivated, err := f.service.CreateUser(ctx, f.admin, "no-password-user", false)
	if err != nil {
		t.Fatal(err)
	}
	passwordless := authorization.Principal{UserID: unactivated.User.ID, AuthVersion: 1}
	if _, err := f.service.BeginTOTPSetup(ctx, passwordless, "Yumme"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("无密码账号开启设置未被拒绝: %v", err)
	}

	// Begin returns the enrollment payload exactly once and advances the
	// credential version when re-begun.
	beginStep := currentTOTPStep()
	setup, err := f.service.BeginTOTPSetup(ctx, p, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	if len(setup.Secret) != 32 || strings.ContainsAny(setup.Secret, "=/+") {
		t.Fatalf("秘密格式异常: %q", setup.Secret)
	}
	if !strings.Contains(setup.OTPAuthURL, "otpauth://totp/Yumme:totp-user?") || !strings.Contains(setup.OTPAuthURL, "secret="+setup.Secret) {
		t.Fatalf("otpauth URI 异常: %s", setup.OTPAuthURL)
	}
	if setup.ExpiresAt.Before(time.Now().Add(9*time.Minute)) || setup.ExpiresAt.After(time.Now().Add(11*time.Minute)) {
		t.Fatalf("过期时间异常: %v", setup.ExpiresAt)
	}
	rebegun, err := f.service.BeginTOTPSetup(ctx, p, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	if rebegun.Secret == setup.Secret {
		t.Fatal("重新开始设置未更换秘密")
	}
	if credential := totpCredentialRow(t, f, user.ID); credential.CredentialVersion != 2 || credential.ConfirmedAt != nil || credential.PendingExpiresAt == nil {
		t.Fatalf("待确认凭据状态异常: version=%d confirmed=%v pending=%v", credential.CredentialVersion, credential.ConfirmedAt, credential.PendingExpiresAt)
	}
	if countAuditEvents(t, f.fixture, "account.totp.setup.begin", user.ID) != 2 {
		t.Fatal("开启设置审计数量异常")
	}
	// The audit must never carry the secret.
	var metadata string
	if err := f.db.Raw("SELECT COALESCE(metadata::text,'') FROM audit_events WHERE action = 'account.totp.setup.begin' AND object_id = ? LIMIT 1", user.ID).Scan(&metadata).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(metadata, setup.Secret) || strings.Contains(metadata, rebegun.Secret) {
		t.Fatal("审计不得包含 TOTP 秘密")
	}

	// Wrong or out-of-window codes cannot confirm.
	if _, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, rebegun.Secret, beginStep-5)); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("错误验证码未被拒绝: %v", err)
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, p, "12a456"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法验证码未被拒绝: %v", err)
	}
	if user.TOTPEnabled {
		t.Fatal("确认失败不应改变用户状态")
	}

	// A code for the just-computed step (±1 window) confirms enrollment.
	confirmStep := currentTOTPStep()
	enabled, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, rebegun.Secret, confirmStep))
	if err != nil {
		t.Fatal(err)
	}
	if !enabled.TOTPEnabled || enabled.ID != user.ID {
		t.Fatalf("确认结果异常: %#v", enabled)
	}
	var row model.User
	if err := f.db.First(&row, "id = ?", user.ID).Error; err != nil || !row.TOTPEnabled {
		t.Fatalf("users.totp_enabled 未开启: %v %v", row.TOTPEnabled, err)
	}
	credential := totpCredentialRow(t, f, user.ID)
	if credential.ConfirmedAt == nil || credential.PendingExpiresAt != nil {
		t.Fatalf("确认后凭据状态异常: confirmed=%v pending=%v", credential.ConfirmedAt, credential.PendingExpiresAt)
	}
	// The confirming code pins its exact step, so it cannot be replayed for login.
	if credential.LastUsedStep != confirmStep {
		t.Fatalf("确认未固定 matchedStep: got %d want %d", credential.LastUsedStep, confirmStep)
	}
	if countAuditEvents(t, f.fixture, "account.totp.enable", user.ID) != 1 {
		t.Fatal("启用审计缺失")
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, rebegun.Secret, confirmStep+1)); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重复确认未被拒绝: %v", err)
	}
	if _, err := f.service.BeginTOTPSetup(ctx, p, "Yumme"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("已启用账号再次开启设置未被拒绝: %v", err)
	}
}

func TestVerifyCredentialsDefersLoginAuditForMFA(t *testing.T) {
	f := setupTOTP(t)
	ctx := f.ctx()
	user, p := newTOTPUser(t, f, "mfa-user")
	beginStep := currentTOTPStep()
	setup, err := f.service.BeginTOTPSetup(ctx, p, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, setup.Secret, beginStep)); err != nil {
		t.Fatal(err)
	}

	// The password step only records the challenge marker.
	view, challengeP, mfa, err := f.service.VerifyCredentials(ctx, "mfa-user", totpTestPassword)
	if err != nil || !mfa {
		t.Fatalf("应要求二次验证: mfa=%v err=%v", mfa, err)
	}
	if view.ID != user.ID || view.TOTPEnabled != true || challengeP.AuthVersion != user.AuthVersion {
		t.Fatalf("密码步返回异常: %#v %#v", view, challengeP)
	}
	if countAuditEvents(t, f.fixture, "account.login", user.ID) != 0 {
		t.Fatal("MFA 登录在 TOTP 成功前不得记录 account.login")
	}
	if countAuditEvents(t, f.fixture, "account.login.mfa-challenge", user.ID) != 1 {
		t.Fatal("MFA 挑战审计缺失")
	}
	if _, _, _, err := f.service.VerifyCredentials(ctx, "mfa-user", "wrong-password"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("错误密码未被拒绝: %v", err)
	}
	// The legacy single-call entry point fails closed for MFA accounts.
	if _, _, err := f.service.Authenticate(ctx, "mfa-user", totpTestPassword); !errors.Is(err, ErrCredentials) {
		t.Fatalf("Authenticate 对 MFA 账号未失败关闭: %v", err)
	}
}

func TestVerifyLoginTOTPReplayAndSkewRejection(t *testing.T) {
	f := setupTOTP(t)
	ctx := f.ctx()
	user, p := newTOTPUser(t, f, "replay-user")
	beginStep := currentTOTPStep()
	setup, err := f.service.BeginTOTPSetup(ctx, p, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, setup.Secret, beginStep)); err != nil {
		t.Fatal(err)
	}
	secret := setup.Secret

	// Wrong code rejected; database untouched.
	if _, _, err := f.service.VerifyLoginTOTP(ctx, user.ID, user.AuthVersion, "000000"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("错误验证码未被拒绝: %v", err)
	}
	if _, _, err := f.service.VerifyLoginTOTP(ctx, user.ID, user.AuthVersion, "12345"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("非法长度验证码未被拒绝: %v", err)
	}
	// Unknown user and stale auth_version both fail closed.
	if _, _, err := f.service.VerifyLoginTOTP(ctx, "999999", user.AuthVersion, totpCode(t, secret, currentTOTPStep())); !errors.Is(err, ErrCredentials) {
		t.Fatalf("未知用户未被拒绝: %v", err)
	}
	if _, _, err := f.service.VerifyLoginTOTP(ctx, user.ID, user.AuthVersion+1, totpCode(t, secret, currentTOTPStep())); !errors.Is(err, ErrCredentials) {
		t.Fatalf("过期 auth_version 未被拒绝: %v", err)
	}

	// A code one window ahead is always inside the ±1 skew window; the exact
	// matched step (not the evaluation step) must be persisted.
	nextStep := currentTOTPStep() + 1
	if _, _, err := f.service.VerifyLoginTOTP(ctx, user.ID, user.AuthVersion, totpCode(t, secret, nextStep)); err != nil {
		t.Fatalf("领先一个窗口的验证码被拒绝: %v", err)
	}
	if credential := totpCredentialRow(t, f, user.ID); credential.LastUsedStep != nextStep {
		t.Fatalf("未持久化精确 matchedStep: got %d want %d", credential.LastUsedStep, nextStep)
	}
	if countAuditEvents(t, f.fixture, "account.login", user.ID) != 1 {
		t.Fatal("TOTP 成功后未记录 account.login")
	}
	var mfaMetadata int64
	if err := f.db.Model(&model.AuditEvent{}).Where("action = ? AND object_id = ? AND metadata->>'mfa' = 'totp'", "account.login", user.ID).Count(&mfaMetadata).Error; err != nil || mfaMetadata != 1 {
		t.Fatalf("account.login 缺少 mfa=totp 元数据: %d %v", mfaMetadata, err)
	}
	// Replaying the same code is rejected by last_used_step even though it is
	// still cryptographically inside the skew window.
	if _, _, err := f.service.VerifyLoginTOTP(ctx, user.ID, user.AuthVersion, totpCode(t, secret, nextStep)); !errors.Is(err, ErrCredentials) {
		t.Fatalf("同窗口重放未被拒绝: %v", err)
	}
	if credential := totpCredentialRow(t, f, user.ID); credential.LastUsedStep != nextStep {
		t.Fatalf("重放尝试改变了 last_used_step: %d", credential.LastUsedStep)
	}
	// A code from two-plus windows back is outside the skew window entirely.
	if _, _, err := f.service.VerifyLoginTOTP(ctx, user.ID, user.AuthVersion, totpCode(t, secret, nextStep-2)); !errors.Is(err, ErrCredentials) {
		t.Fatalf("过期窗口验证码未被拒绝: %v", err)
	}

	// Reset the persisted step far behind to accept the current step fresh.
	if err := f.db.Model(&totpCredential{}).Where("user_id = ?", user.ID).Update("last_used_step", nextStep-100).Error; err != nil {
		t.Fatal(err)
	}
	nowStep := currentTOTPStep()
	if _, _, err := f.service.VerifyLoginTOTP(ctx, user.ID, user.AuthVersion, totpCode(t, secret, nowStep)); err != nil {
		t.Fatalf("当前步验证码被拒绝: %v", err)
	}
	if credential := totpCredentialRow(t, f, user.ID); credential.LastUsedStep != nowStep {
		t.Fatalf("当前步未持久化: got %d want %d", credential.LastUsedStep, nowStep)
	}
	if _, _, err := f.service.VerifyLoginTOTP(ctx, user.ID, user.AuthVersion, totpCode(t, secret, nowStep)); !errors.Is(err, ErrCredentials) {
		t.Fatalf("当前步重放未被拒绝: %v", err)
	}
}

func TestDisableTOTPRequiresPasswordAndBumpsAuthVersion(t *testing.T) {
	f := setupTOTP(t)
	ctx := f.ctx()
	user, p := newTOTPUser(t, f, "disable-user")
	beginStep := currentTOTPStep()
	setup, err := f.service.BeginTOTPSetup(ctx, p, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, setup.Secret, beginStep)); err != nil {
		t.Fatal(err)
	}

	bearer := authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion, TokenID: "502"}
	if _, _, err := f.service.DisableTOTP(ctx, bearer, totpTestPassword); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("Bearer 关闭未被拒绝: %v", err)
	}
	if _, _, err := f.service.DisableTOTP(ctx, p, "wrong-password"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("错误密码关闭未被拒绝: %v", err)
	}
	if credential := totpCredentialRow(t, f, user.ID); credential.ConfirmedAt == nil {
		t.Fatal("失败关闭尝试删除了凭据")
	}

	view, refreshed, err := f.service.DisableTOTP(ctx, p, totpTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	if view.TOTPEnabled || refreshed.AuthVersion != user.AuthVersion+1 {
		t.Fatalf("关闭结果异常: view=%#v principal=%#v", view, refreshed)
	}
	var row model.User
	if err := f.db.First(&row, "id = ?", user.ID).Error; err != nil || row.TOTPEnabled {
		t.Fatalf("users.totp_enabled 未关闭: %v %v", row.TOTPEnabled, err)
	}
	var credentials int64
	if err := f.db.Model(&totpCredential{}).Where("user_id = ?", user.ID).Count(&credentials).Error; err != nil || credentials != 0 {
		t.Fatalf("凭据行未删除: %d %v", credentials, err)
	}
	if countAuditEvents(t, f.fixture, "account.totp.disable", user.ID) != 1 {
		t.Fatal("关闭审计缺失")
	}
	// The pre-disable principal must be invalidated by the version bump while
	// the refreshed principal stays valid.
	if err := f.access.Do(ctx, p, false, func(*gorm.DB, authorization.Principal) error { return nil }); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("旧版本身份未失效: %v", err)
	}
	if err := f.access.Do(ctx, refreshed, false, func(*gorm.DB, authorization.Principal) error { return nil }); err != nil {
		t.Fatalf("新版本身份不可用: %v", err)
	}
	// Disabling again conflicts.
	if _, _, err := f.service.DisableTOTP(ctx, refreshed, totpTestPassword); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("未启用时关闭未被拒绝: %v", err)
	}
}

func TestResetUserTOTPAdminBreakGlass(t *testing.T) {
	f := setupTOTP(t)
	ctx := f.ctx()
	target, targetP := newTOTPUser(t, f, "reset-target")
	beginStep := currentTOTPStep()
	setup, err := f.service.BeginTOTPSetup(ctx, targetP, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, targetP, totpCode(t, setup.Secret, beginStep)); err != nil {
		t.Fatal(err)
	}

	// Guard rails: bearer, non-admin caller, self reset, unknown target.
	bearer := authorization.Principal{UserID: f.admin.UserID, AuthVersion: f.admin.AuthVersion, TokenID: "503"}
	if _, err := f.service.ResetUserTOTP(ctx, bearer, target.ID, "a-secure-initial-password"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("Bearer 重置未被拒绝: %v", err)
	}
	viewerP := authorization.Principal{UserID: "103", AuthVersion: 1}
	if _, err := f.service.ResetUserTOTP(ctx, viewerP, target.ID, "a-secure-initial-password"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非管理员重置未被拒绝: %v", err)
	}
	if _, err := f.service.ResetUserTOTP(ctx, f.admin, f.admin.UserID, "a-secure-initial-password"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("自我重置未被拒绝: %v", err)
	}
	if _, err := f.service.ResetUserTOTP(ctx, f.admin, "999999", "a-secure-initial-password"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未知目标未被拒绝: %v", err)
	}
	if _, err := f.service.ResetUserTOTP(ctx, f.admin, target.ID, "wrong-admin-password"); !errors.Is(err, ErrCredentials) {
		t.Fatalf("管理员密码错误未被拒绝: %v", err)
	}

	// Target without TOTP conflicts.
	plain, _ := newTOTPUser(t, f, "no-totp-target")
	if _, err := f.service.ResetUserTOTP(ctx, f.admin, plain.ID, "a-secure-initial-password"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("未启用目标重置未被拒绝: %v", err)
	}

	// The real reset: admin re-enters their own password.
	view, err := f.service.ResetUserTOTP(ctx, f.admin, target.ID, "a-secure-initial-password")
	if err != nil {
		t.Fatal(err)
	}
	if view.TOTPEnabled || view.AuthVersion != target.AuthVersion+1 {
		t.Fatalf("重置结果异常: %#v", view)
	}
	var row model.User
	if err := f.db.First(&row, "id = ?", target.ID).Error; err != nil || row.TOTPEnabled || row.AuthVersion != target.AuthVersion+1 {
		t.Fatalf("目标账号状态异常: %#v %v", row, err)
	}
	var credentials int64
	if err := f.db.Model(&totpCredential{}).Where("user_id = ?", target.ID).Count(&credentials).Error; err != nil || credentials != 0 {
		t.Fatalf("目标凭据行未删除: %d %v", credentials, err)
	}
	if countAuditEvents(t, f.fixture, "instance.user.totp.reset", target.ID) != 1 {
		t.Fatal("重置审计缺失")
	}
	var resetActor string
	if err := f.db.Raw("SELECT actor_id FROM audit_events WHERE action = 'instance.user.totp.reset' AND object_id = ?", target.ID).Scan(&resetActor).Error; err != nil || resetActor != f.admin.UserID {
		t.Fatalf("重置审计操作者异常: %q %v", resetActor, err)
	}
	var metadataUsername string
	if err := f.db.Raw("SELECT metadata->>'target_username' FROM audit_events WHERE action = 'instance.user.totp.reset' AND object_id = ?", target.ID).Scan(&metadataUsername).Error; err != nil || metadataUsername != "reset-target" {
		t.Fatalf("重置审计元数据异常: %q %v", metadataUsername, err)
	}
	// The administrator's own credential version is untouched (fresh dest:
	// reusing a GORM dest that already carries a primary key would merge it
	// into the WHERE clause).
	var adminRow model.User
	if err := f.db.First(&adminRow, "id = ?", f.admin.UserID).Error; err != nil || adminRow.AuthVersion != f.admin.AuthVersion {
		t.Fatalf("管理员自身 auth_version 被改动: %#v %v", adminRow, err)
	}
	// The target's old principal is invalidated by the bump.
	if err := f.access.Do(ctx, targetP, false, func(*gorm.DB, authorization.Principal) error { return nil }); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("目标旧身份未失效: %v", err)
	}
}

func TestAdminResetTOTPSystemBreakGlass(t *testing.T) {
	f := setupTOTP(t)
	ctx := f.ctx()
	user, p := newTOTPUser(t, f, "sole-admin")
	beginStep := currentTOTPStep()
	setup, err := f.service.BeginTOTPSetup(ctx, p, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, setup.Secret, beginStep)); err != nil {
		t.Fatal(err)
	}

	if _, err := f.service.AdminResetTOTP(ctx, ""); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("空用户名未被拒绝: %v", err)
	}
	if _, err := f.service.AdminResetTOTP(ctx, "missing-user"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未知用户未被拒绝: %v", err)
	}
	// Case and surrounding whitespace are normalized.
	view, err := f.service.AdminResetTOTP(ctx, " Sole-Admin ")
	if err != nil {
		t.Fatal(err)
	}
	if view.TOTPEnabled || view.AuthVersion != user.AuthVersion+1 {
		t.Fatalf("熔断重置结果异常: %#v", view)
	}
	var credentials int64
	if err := f.db.Model(&totpCredential{}).Where("user_id = ?", user.ID).Count(&credentials).Error; err != nil || credentials != 0 {
		t.Fatalf("凭据行未删除: %d %v", credentials, err)
	}
	// The break-glass event is recorded with a NULL actor (system action).
	var actorID *string
	if err := f.db.Raw("SELECT actor_id FROM audit_events WHERE action = 'instance.admin.totp.reset' AND object_id = ?", user.ID).Scan(&actorID).Error; err != nil || actorID != nil {
		t.Fatalf("熔断审计操作者应为 NULL: %v %v", actorID, err)
	}
	var metadataUsername string
	if err := f.db.Raw("SELECT metadata->>'username' FROM audit_events WHERE action = 'instance.admin.totp.reset' AND object_id = ?", user.ID).Scan(&metadataUsername).Error; err != nil || metadataUsername != "sole-admin" {
		t.Fatalf("熔断审计元数据异常: %q %v", metadataUsername, err)
	}
	// Repeat runs stay usable for a genuinely locked-out maintainer.
	if _, err := f.service.AdminResetTOTP(ctx, "sole-admin"); err != nil {
		t.Fatalf("重复熔断重置失败: %v", err)
	}
}

func TestVerifyLoginTOTPConsumeFailureRollsBack(t *testing.T) {
	f := setupTOTP(t)
	ctx := f.ctx()
	user, p := newTOTPUser(t, f, "consume-rollback")
	step := currentTOTPStep()
	setup, err := f.service.BeginTOTPSetup(ctx, p, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, setup.Secret, step)); err != nil {
		t.Fatal(err)
	}
	before := totpCredentialRow(t, f, user.ID).LastUsedStep
	audits := countAuditEvents(t, f.fixture, "account.login", user.ID)
	consumeErr := errors.New("challenge expired")
	_, _, err = f.service.VerifyLoginTOTPWithConsume(ctx, user.ID, user.AuthVersion, totpCode(t, setup.Secret, currentTOTPStep()+1), func(context.Context) error { return consumeErr })
	if !errors.Is(err, consumeErr) {
		t.Fatalf("consume error: %v", err)
	}
	if got := totpCredentialRow(t, f, user.ID).LastUsedStep; got != before {
		t.Fatalf("step changed: %d -> %d", before, got)
	}
	if got := countAuditEvents(t, f.fixture, "account.login", user.ID); got != audits {
		t.Fatalf("audit count changed: %d -> %d", audits, got)
	}
}

func TestLoginTOTPRedisChallengeRollbackAndConcurrency(t *testing.T) {
	addr := os.Getenv("TEST_REDIS_ADDR")
	if addr == "" {
		t.Skip("TEST_REDIS_ADDR is required")
	}
	if !strings.Contains(addr, "://") {
		addr = "redis://" + addr
	}
	opts, err := redis.ParseURL(addr)
	if err != nil {
		t.Fatal(err)
	}
	client := redis.NewClient(opts)
	defer client.Close()
	for _, scenario := range []string{"expired_after_peek", "redis_error", "concurrent_consume"} {
		t.Run(scenario, func(t *testing.T) {
			f := setupTOTP(t)
			ctx := f.ctx()
			user, p := newTOTPUser(t, f, "redis-challenge")
			step := currentTOTPStep()
			setup, err := f.service.BeginTOTPSetup(ctx, p, "Yumme")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.service.ConfirmTOTPSetup(ctx, p, totpCode(t, setup.Secret, step)); err != nil {
				t.Fatal(err)
			}
			before := totpCredentialRow(t, f, user.ID).LastUsedStep
			audits := countAuditEvents(t, f.fixture, "account.login", user.ID)
			key := fmt.Sprintf("yumme:test:mfa:%s:%d", scenario, time.Now().UnixNano())
			defer client.Del(ctx, key)
			if err := client.Set(ctx, key, "challenge", time.Minute).Err(); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Get(ctx, key).Result(); err != nil {
				t.Fatal(err)
			}
			consume := func(ctx context.Context) error {
				value, err := client.GetDel(ctx, key).Result()
				if errors.Is(err, redis.Nil) || value == "" {
					return errors.New("expired challenge")
				}
				return err
			}
			if scenario == "expired_after_peek" {
				if err := client.Del(ctx, key).Err(); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "redis_error" {
				consume = func(ctx context.Context) error {
					closed := redis.NewClient(opts)
					_ = closed.Close()
					return closed.GetDel(ctx, key).Err()
				}
			}
			code := totpCode(t, setup.Secret, currentTOTPStep()+1)
			if scenario == "concurrent_consume" {
				results := make(chan error, 2)
				var ready sync.WaitGroup
				ready.Add(2)
				start := make(chan struct{})
				for i := 0; i < 2; i++ {
					go func() {
						ready.Done()
						<-start
						_, _, err := f.service.VerifyLoginTOTPWithConsume(ctx, user.ID, user.AuthVersion, code, consume)
						results <- err
					}()
				}
				ready.Wait()
				close(start)
				first, second := <-results, <-results
				if (first == nil) == (second == nil) {
					t.Fatalf("two attempts: %v, %v", first, second)
				}
				if got := countAuditEvents(t, f.fixture, "account.login", user.ID); got != audits+1 {
					t.Fatalf("audit count %d", got)
				}
				return
			}
			if _, _, err := f.service.VerifyLoginTOTPWithConsume(ctx, user.ID, user.AuthVersion, code, consume); err == nil {
				t.Fatal("consume must fail")
			}
			if got := totpCredentialRow(t, f, user.ID).LastUsedStep; got != before {
				t.Fatalf("step changed %d to %d", before, got)
			}
			if got := countAuditEvents(t, f.fixture, "account.login", user.ID); got != audits {
				t.Fatalf("audit count %d", got)
			}
		})
	}
}
