package inventory

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

func TestSettingGroupsValidateAccessAndUnknownKeys(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if _, err := env.service.GetSetting(ctx, env.root, "bogus_group"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("未知分组=%v", err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.root, "bogus_group", map[string]any{}, nil, false, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("未知分组写入=%v", err)
	}
	// Legacy execution_policy is no longer a valid setting group.
	if _, err := env.service.GetSetting(ctx, env.root, "execution_policy"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("已移除执行策略读取=%v", err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.root, "execution_policy", map[string]any{"a": 1}, nil, false, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("已移除执行策略写入=%v", err)
	}
	if _, err := env.service.GetSetting(ctx, env.admin, model.SettingGroupGeneral); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员读取设置=%v", err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.admin, model.SettingGroupGeneral, map[string]any{"a": 1}, nil, false, 0); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员写入设置=%v", err)
	}
}

func TestUpdateSettingCreatesAndCASesRows(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	view, err := env.service.GetSetting(ctx, env.root, model.SettingGroupRetention)
	if err != nil || view.GroupKey != model.SettingGroupRetention || view.Revision != 0 || view.HasSecrets || len(view.Value) != 0 {
		t.Fatalf("未配置分组视图=%#v,%v", view, err)
	}
	// Creating requires expectedRevision 0.
	if _, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, map[string]any{"days": float64(30)}, nil, false, 5); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("非0期望创建=%v", err)
	}
	created, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, map[string]any{"days": float64(30)}, nil, false, 0)
	if err != nil || created.Revision != 1 || created.Value["days"] != float64(30) {
		t.Fatalf("创建分组=%#v,%v", created, err)
	}
	// CAS updates.
	if _, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, map[string]any{"days": float64(60)}, nil, false, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, map[string]any{"days": float64(90)}, nil, false, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期CAS=%v", err)
	}
	// value=nil keeps the current value.
	kept, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, nil, nil, false, 2)
	if err != nil || kept.Revision != 3 || kept.Value["days"] != float64(60) {
		t.Fatalf("nil保留原值=%#v,%v", kept, err)
	}
	updated, err := env.service.GetSetting(ctx, env.root, model.SettingGroupRetention)
	if err != nil || updated.Revision != 3 || updated.Value["days"] != float64(60) {
		t.Fatalf("读取分组=%#v,%v", updated, err)
	}
	var row model.InstanceSetting
	if err := env.db.First(&row, "group_key = ?", model.SettingGroupRetention).Error; err != nil || row.Revision != 3 {
		t.Fatalf("持久行=%#v,%v", row, err)
	}
	var audits []model.AuditEvent
	if err := env.db.Where("action = ?", "instance.setting.update").Find(&audits).Error; err != nil || len(audits) != 3 {
		t.Fatalf("设置审计=%d,%v", len(audits), err)
	}
	last := audits[len(audits)-1]
	if last.Metadata["group_key"] != model.SettingGroupRetention {
		t.Fatalf("审计元数据分组=%v", last.Metadata["group_key"])
	}
	if revision, _ := last.Metadata["revision"].(float64); revision != 3 {
		t.Fatalf("审计元数据版本=%v", last.Metadata["revision"])
	}
}

func TestSettingSecretsEncryptedAndClearable(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	view, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupSecurity, nil, map[string]string{"smtpToken": "super-secret-token"}, false, 0)
	if err != nil || !view.HasSecrets || view.Revision != 1 {
		t.Fatalf("写入密钥=%#v,%v", view, err)
	}
	var row model.InstanceSetting
	if err := env.db.First(&row, "group_key = ?", model.SettingGroupSecurity).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row.EncryptedSecrets, "super-secret-token") || !strings.HasPrefix(row.EncryptedSecrets, "ENC(v1.") {
		t.Fatalf("密钥未按ENC(v1)密文存储=%q", row.EncryptedSecrets)
	}
	plaintext, err := env.box.DecryptField(row.EncryptedSecrets, settingSecretsIdentity(model.SettingGroupSecurity))
	if err != nil || !strings.Contains(string(plaintext), "super-secret-token") {
		t.Fatalf("密文解密=%q,%v", plaintext, err)
	}
	if _, err := env.box.DecryptField(row.EncryptedSecrets, settingSecretsIdentity(model.SettingGroupRetention)); err == nil {
		t.Fatal("跨分组密文应认证失败")
	}
	read, err := env.service.GetSetting(ctx, env.root, model.SettingGroupSecurity)
	if err != nil || !read.HasSecrets || strings.Contains(mustJSON(t, read), "super-secret-token") {
		t.Fatalf("读取泄漏密钥=%#v,%v", read, err)
	}
	// Rotation replaces the secret map; the value stays untouched.
	rotated, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupSecurity, nil, map[string]string{"smtpToken": "rotated-token"}, false, 1)
	if err != nil || !rotated.HasSecrets || rotated.Revision != 2 {
		t.Fatalf("轮换密钥=%#v,%v", rotated, err)
	}
	var rotatedRow model.InstanceSetting
	if err := env.db.First(&rotatedRow, "group_key = ?", model.SettingGroupSecurity).Error; err != nil {
		t.Fatal(err)
	}
	plaintext, err = env.box.DecryptField(rotatedRow.EncryptedSecrets, settingSecretsIdentity(model.SettingGroupSecurity))
	if err != nil || !strings.Contains(string(plaintext), "rotated-token") || strings.Contains(string(plaintext), "super-secret-token") {
		t.Fatalf("轮换密文=%q,%v", plaintext, err)
	}
	// clearSecrets wipes the map and conflicts with providing new secrets.
	if _, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupSecurity, nil, map[string]string{"a": "b"}, true, 2); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("清除与替换并存=%v", err)
	}
	cleared, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupSecurity, nil, nil, true, 2)
	if err != nil || cleared.HasSecrets || cleared.Revision != 3 {
		t.Fatalf("清除密钥=%#v,%v", cleared, err)
	}
	var clearedRow model.InstanceSetting
	if err := env.db.First(&clearedRow, "group_key = ?", model.SettingGroupSecurity).Error; err != nil || clearedRow.EncryptedSecrets != "" {
		t.Fatalf("清除后密文=%q,%v", clearedRow.EncryptedSecrets, err)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
