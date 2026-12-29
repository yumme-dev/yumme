package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

const adminResetTOTPPassword = "a-secure-initial-password"

// enabledTOTPUser provisions an activated account with a confirmed TOTP
// credential through the real domain flows.
func enabledTOTPUser(t *testing.T, db *gorm.DB, service *identity.Service, admin authorization.Principal, username string) model.User {
	t.Helper()
	created, err := service.CreateUser(context.Background(), admin, username, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CompletePasswordSetup(context.Background(), created.ActivationToken, adminResetTOTPPassword); err != nil {
		t.Fatal(err)
	}
	var user model.User
	if err := db.First(&user, "id = ?", created.User.ID).Error; err != nil {
		t.Fatal(err)
	}
	step := time.Now().UTC().Unix() / int64(security.TOTPPeriod)
	setup, err := service.BeginTOTPSetup(context.Background(), authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion}, "Yumme")
	if err != nil {
		t.Fatal(err)
	}
	code, err := security.GenerateTOTPCode(setup.Secret, step)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ConfirmTOTPSetup(context.Background(), authorization.Principal{UserID: user.ID, AuthVersion: user.AuthVersion}, code); err != nil {
		t.Fatal(err)
	}
	if err := db.First(&user, "id = ?", user.ID).Error; err != nil || !user.TOTPEnabled {
		t.Fatalf("TOTP 未启用: %v %v", user.TOTPEnabled, err)
	}
	return user
}

// RunAdminResetTOTP removes the account's TOTP credential through the real
// identity service, bumps auth_version, and records a NULL-actor audit event
// — without needing the master key, because deleting a row never decrypts.
func TestRunAdminResetTOTPBreakGlass(t *testing.T) {
	db := testkit.OpenDatabase(t)
	ctx := context.Background()
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	adminView, err := service.InitializeAdmin(ctx, "admin", adminResetTOTPPassword)
	if err != nil {
		t.Fatal(err)
	}
	admin := authorization.Principal{UserID: adminView.ID, AuthVersion: 1, InstanceAdmin: true}
	key, err := security.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(key)
	if err != nil {
		t.Fatal(err)
	}
	service.EnableTOTP(box)

	user := enabledTOTPUser(t, db, service, admin, "locked-admin")
	if _, _, mfa, err := service.VerifyCredentials(ctx, "locked-admin", adminResetTOTPPassword); err != nil || !mfa {
		t.Fatalf("重置前应要求二次验证: mfa=%v err=%v", mfa, err)
	}

	// Guard rails before the real reset.
	if _, err := RunAdminResetTOTP(ctx, AdminResetTOTPInput{Username: "   "}); err == nil {
		t.Fatal("空用户名未报错")
	}
	if _, err := runAdminResetTOTPWithDB(ctx, db, AdminResetTOTPInput{Username: ""}); err == nil || !strings.Contains(err.Error(), "--username") {
		t.Fatalf("空用户名未被拒绝: %v", err)
	}
	if _, err := runAdminResetTOTPWithDB(ctx, db, AdminResetTOTPInput{Username: "missing-user"}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未知用户未被拒绝: %v", err)
	}

	// The break-glass reset needs no master key (the service built inside the
	// CLI entry point never receives one) and is case/whitespace tolerant.
	view, err := runAdminResetTOTPWithDB(ctx, db, AdminResetTOTPInput{Username: " Locked-Admin "})
	if err != nil {
		t.Fatal(err)
	}
	if view.TOTPEnabled || view.ID != user.ID || view.AuthVersion != user.AuthVersion+1 {
		t.Fatalf("熔断重置结果异常: %#v", view)
	}
	if _, _, mfa, err := service.VerifyCredentials(ctx, "locked-admin", adminResetTOTPPassword); err != nil || mfa {
		t.Fatalf("重置后登录不应要求二次验证: mfa=%v err=%v", mfa, err)
	}
	var credentials int64
	if err := db.Model(&model.User{}).Table("user_totp_credentials").Where("user_id = ?", user.ID).Count(&credentials).Error; err != nil || credentials != 0 {
		t.Fatalf("凭据行未删除: %d %v", credentials, err)
	}
	// The event is recorded with a NULL actor (system action) and the username.
	var actorID *string
	if err := db.Raw("SELECT actor_id FROM audit_events WHERE action = 'instance.admin.totp.reset' AND object_id = ?", user.ID).Scan(&actorID).Error; err != nil || actorID != nil {
		t.Fatalf("熔断审计操作者应为 NULL: %v %v", actorID, err)
	}
	var metadataUsername string
	if err := db.Raw("SELECT metadata->>'username' FROM audit_events WHERE action = 'instance.admin.totp.reset' AND object_id = ?", user.ID).Scan(&metadataUsername).Error; err != nil || metadataUsername != "locked-admin" {
		t.Fatalf("熔断审计元数据异常: %q %v", metadataUsername, err)
	}
	// A repeat run stays usable for a genuinely locked-out maintainer.
	if _, err := runAdminResetTOTPWithDB(ctx, db, AdminResetTOTPInput{Username: "locked-admin"}); err != nil {
		t.Fatalf("重复熔断重置失败: %v", err)
	}
}

// The cobra command requires --username before doing any work.
func TestAdminResetTOTPCommandRequiresUsername(t *testing.T) {
	cmd := NewAdminResetTOTPCommand()
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "username") {
		t.Fatalf("缺少 --username 未报错: %v", err)
	}
}
