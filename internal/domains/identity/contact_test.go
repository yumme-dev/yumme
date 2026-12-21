package identity

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

// enableContacts 给夹具里的服务注入联系方式加密所需的密钥环，并创建实例数据密钥。
func enableContacts(t *testing.T, f fixture) *store.WorkspaceKeyring {
	t.Helper()
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	keys := store.NewWorkspaceKeyring(f.db, box)
	if err := keys.EnsureInstanceKey(context.Background(), model.InstanceKeyAccounts); err != nil {
		t.Fatal(err)
	}
	f.service.EnableContacts(keys)
	return keys
}

func text(value string) *string { return &value }

func rawContact(t *testing.T, f fixture, userID string) (email, phone *string) {
	t.Helper()
	var row struct{ Email, Phone *string }
	if err := f.db.Table("users").Select("email, phone").Where("id = ?", userID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.Email, row.Phone
}

func TestContactIsRejectedUntilKeysAreInjected(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Email: text("viewer@example.invalid")}); !errors.Is(err, ErrContactsDisabled) {
		t.Fatalf("未注入密钥环时写入必须拒绝: %v", err)
	}
	if _, err := f.service.GetContact(ctx, f.viewer); !errors.Is(err, ErrContactsDisabled) {
		t.Fatalf("未注入密钥环时读取必须拒绝: %v", err)
	}
	if email, phone := rawContact(t, f, f.viewer.UserID); email != nil || phone != nil {
		t.Fatal("被拒绝的写入不能留下任何值")
	}
}

func TestSetAndGetContactEncryptsAtRest(t *testing.T) {
	f := setup(t)
	enableContacts(t, f)
	ctx := context.Background()

	view, err := f.service.GetContact(ctx, f.viewer)
	if err != nil || view != (ContactView{}) {
		t.Fatalf("未设置时读出空值: %v %+v", err, view)
	}
	// 写入前规范化：邮箱去空白转小写，手机号去分隔符。
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Email: text("  Viewer@Example.INVALID "), Phone: text("+86 (138) 0013-8000")}); err != nil {
		t.Fatal(err)
	}
	view, err = f.service.GetContact(ctx, f.viewer)
	if err != nil || view.Email != "viewer@example.invalid" || view.Phone != "+8613800138000" {
		t.Fatalf("读取必须得到规范化后的原值: %v %+v", err, view)
	}
	email, phone := rawContact(t, f, f.viewer.UserID)
	for column, value := range map[string]*string{"email": email, "phone": phone} {
		if value == nil || !strings.HasPrefix(*value, "ENC(v2.") {
			t.Fatalf("%s 必须以密文保存: %v", column, value)
		}
		if strings.Contains(*value, "viewer") || strings.Contains(*value, "8613800138000") {
			t.Fatalf("%s 的密文不能含明文", column)
		}
	}

	// 只传一项时，另一项保持不变；指向空串表示清除。
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Email: text("viewer2@example.invalid")}); err != nil {
		t.Fatal(err)
	}
	if view, err = f.service.GetContact(ctx, f.viewer); err != nil || view.Email != "viewer2@example.invalid" || view.Phone != "+8613800138000" {
		t.Fatalf("只更新邮箱时手机号必须不变: %v %+v", err, view)
	}
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Phone: text("")}); err != nil {
		t.Fatal(err)
	}
	if _, phone = rawContact(t, f, f.viewer.UserID); phone != nil {
		t.Fatal("清除手机号必须写 NULL")
	}
	if view, err = f.service.GetContact(ctx, f.viewer); err != nil || view.Email != "viewer2@example.invalid" || view.Phone != "" {
		t.Fatalf("清除后读出空串: %v %+v", err, view)
	}

	// 审计只记录发生了更新，不含内容。
	var events []string
	if err := f.db.Raw(`SELECT to_jsonb(audit_events)::text FROM audit_events WHERE action = 'account.contact.update'`).Scan(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("三次更新必须各有一条审计: %d", len(events))
	}
	for _, event := range events {
		if strings.Contains(event, "viewer") || strings.Contains(event, "8613800138000") {
			t.Fatalf("审计不能含联系方式内容: %s", event)
		}
	}

	// 其他账号读不到别人的联系方式；联系方式列不影响登录与账号列表。
	if view, err = f.service.GetContact(ctx, f.admin); err != nil || view != (ContactView{}) {
		t.Fatalf("管理员读自己的联系方式只能得到自己的: %v %+v", err, view)
	}
	if _, _, err := f.service.Authenticate(ctx, "root-admin", "a-secure-initial-password"); err != nil {
		t.Fatalf("登录不受联系方式列影响: %v", err)
	}
	if users, err := f.service.ListUsers(ctx, f.admin); err != nil || len(users) != 2 {
		t.Fatalf("账号列表不受联系方式列影响: %v %d", err, len(users))
	}
}

func TestContactEmailIsUniqueAcrossAccounts(t *testing.T) {
	f := setup(t)
	enableContacts(t, f)
	ctx := context.Background()
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Email: text("shared@example.invalid")}); err != nil {
		t.Fatal(err)
	}
	// 大小写与空白不同的同一邮箱规范化后相同，被唯一约束拒绝，错误里不带邮箱。
	err := f.service.SetContact(ctx, f.admin, ContactInput{Email: text(" SHARED@example.invalid")})
	if !errors.Is(err, authorization.ErrConflict) || strings.Contains(err.Error(), "shared@") {
		t.Fatalf("重复邮箱必须冲突且不泄露: %v", err)
	}
	if err := f.service.SetContact(ctx, f.admin, ContactInput{Email: text("admin@example.invalid"), Phone: text("+8613800138000")}); err != nil {
		t.Fatal(err)
	}
	// 手机号不要求唯一。
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Phone: text("+8613800138000")}); err != nil {
		t.Fatalf("手机号不要求唯一: %v", err)
	}
	// 释放后别人可以使用。
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Email: text("")}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.SetContact(ctx, f.admin, ContactInput{Email: text("shared@example.invalid")}); err != nil {
		t.Fatalf("释放后的邮箱必须可被其他账号使用: %v", err)
	}
}

func TestContactRejectsInvalidInputAndBearerPrincipals(t *testing.T) {
	f := setup(t)
	enableContacts(t, f)
	ctx := context.Background()
	for _, input := range []ContactInput{
		{},
		{Email: text("not-an-email")},
		{Email: text("a@b@c.invalid")},
		{Email: text("Name <name@example.invalid>")},
		{Email: text(strings.Repeat("a", 250) + "@example.invalid")},
		{Phone: text("13800138000")},
		{Phone: text("+0123456789")},
		{Phone: text("+12345")},
		{Phone: text("+1234567890123456")},
		{Phone: text("+86138abc13800")},
		{Phone: text("+86138+0013800")},
	} {
		if err := f.service.SetContact(ctx, f.viewer, input); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("无效输入 %+v 必须拒绝: %v", input, err)
		}
	}
	if email, phone := rawContact(t, f, f.viewer.UserID); email != nil || phone != nil {
		t.Fatal("被拒绝的输入不能留下任何值")
	}
	// 访问令牌与 OAuth 令牌不能读写个人信息。
	for _, bearer := range []authorization.Principal{
		{UserID: f.viewer.UserID, AuthVersion: 1, TokenID: "1", Audience: "api"},
		{UserID: f.viewer.UserID, AuthVersion: 1, AuthKind: "oauth"},
	} {
		if err := f.service.SetContact(ctx, bearer, ContactInput{Email: text("viewer@example.invalid")}); !errors.Is(err, authorization.ErrDenied) {
			t.Fatalf("令牌写联系方式必须拒绝: %v", err)
		}
		if _, err := f.service.GetContact(ctx, bearer); !errors.Is(err, authorization.ErrDenied) {
			t.Fatalf("令牌读联系方式必须拒绝: %v", err)
		}
	}
	// 账号被停用后会话身份失效，不能再改。
	if err := f.service.SetUserStatus(ctx, f.admin, f.viewer.UserID, model.UserDisabled); err != nil {
		t.Fatal(err)
	}
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Email: text("viewer@example.invalid")}); err == nil {
		t.Fatal("停用账号的旧会话不能修改联系方式")
	}
}

// TestContactReadFailsClosedWithForeignMasterKey 验证实例数据密钥改为 HKDF
// 派生（不落库）后的失败关闭语义：主密钥不匹配的密钥环读取已加密联系方式必须
// 报错，不能返回空值或明文，也不能改动已存密文。
func TestContactReadFailsClosedWithForeignMasterKey(t *testing.T) {
	f := setup(t)
	foreignBox, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	enableContacts(t, f)
	ctx := context.Background()
	if err := f.service.SetContact(ctx, f.viewer, ContactInput{Email: text("viewer@example.invalid")}); err != nil {
		t.Fatal(err)
	}
	before, _ := rawContact(t, f, f.viewer.UserID)
	if before == nil {
		t.Fatal("写入后应存在密文")
	}
	// 换用不同主密钥的密钥环：实例数据密钥由主密钥 HKDF 派生，密钥不匹配时
	// 解密必须失败，不能静默返回空值或明文。
	f.service.EnableContacts(store.NewWorkspaceKeyring(f.db, foreignBox))
	view, err := f.service.GetContact(ctx, f.viewer)
	if err == nil {
		t.Fatalf("主密钥不匹配时读取必须失败: %+v", view)
	}
	if view.Email != "" || view.Phone != "" {
		t.Fatalf("失败的读取不能返回内容: %+v", view)
	}
	if after, _ := rawContact(t, f, f.viewer.UserID); after == nil || *after != *before {
		t.Fatal("失败的读取不能改动已有密文")
	}
}
