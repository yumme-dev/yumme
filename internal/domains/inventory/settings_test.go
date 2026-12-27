package inventory

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

func policyInput(days int32) SettingInput {
	enabled := true
	return SettingInput{AuditRetentionDays: days, OAuthEnabled: &enabled, OAuthOfflineMaxDays: 30}
}

func TestSettingAccess(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if _, err := env.service.GetSetting(ctx, env.admin); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员读取设置=%v", err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.admin, policyInput(30), 0); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员写入设置=%v", err)
	}
}

func TestUpdateSettingCreatesAndCASesRows(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	view, err := env.service.GetSetting(ctx, env.root)
	if err != nil || !view.OAuthEnabled || view.OAuthOfflineMaxDays != 30 || view.Revision != 0 || view.AuditRetentionDays != 90 {
		t.Fatalf("未配置分组视图=%#v,%v", view, err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.root, SettingInput{AuditRetentionDays: 90, OAuthOfflineMaxDays: 30}, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal("missing oauthEnabled accepted")
	}
	for _, limit := range []int32{0, 31} {
		input := policyInput(90)
		input.OAuthOfflineMaxDays = limit
		if _, err := env.service.UpdateSetting(ctx, env.root, input, 0); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatal("invalid offline cap accepted")
		}
	}
	// Creating requires expectedRevision 0.
	if _, err := env.service.UpdateSetting(ctx, env.root, policyInput(30), 5); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("非0期望创建=%v", err)
	}
	created, err := env.service.UpdateSetting(ctx, env.root, policyInput(30), 0)
	if err != nil || created.Revision != 1 || created.AuditRetentionDays != 30 {
		t.Fatalf("创建分组=%#v,%v", created, err)
	}
	// CAS updates.
	if _, err := env.service.UpdateSetting(ctx, env.root, policyInput(60), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.root, policyInput(90), 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期CAS=%v", err)
	}
	for _, val := range []int32{-1, 0, 36501} {
		if _, err := env.service.UpdateSetting(ctx, env.root, policyInput(val), 2); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatal(err)
		}
	}
	updated, err := env.service.GetSetting(ctx, env.root)
	if err != nil || updated.Revision != 2 || updated.AuditRetentionDays != 60 {
		t.Fatalf("读取分组=%#v,%v", updated, err)
	}
	var rows []model.Setting
	if err := env.db.Where("scope_type = ? AND scope_id = 0 AND setting_key IN ?", model.SettingScopeInstance, store.InstancePolicyKeys).Order("setting_key ASC").Find(&rows).Error; err != nil || len(rows) != 3 {
		t.Fatalf("持久行=%#v,%v", rows, err)
	}
	wantValues := map[string]string{
		model.SettingKeyAuditRetentionDays:  "60",
		model.SettingKeyOAuthEnabled:        "true",
		model.SettingKeyOAuthOfflineMaxDays: "30",
	}
	for _, row := range rows {
		if row.Revision != 2 || row.Value != wantValues[row.SettingKey] || row.UpdatedBy != env.root.UserID {
			t.Fatalf("unexpected row: %#v", row)
		}
	}
	var audits []model.AuditEvent
	if err := env.db.Where("action = ?", "instance.setting.update").Find(&audits).Error; err != nil || len(audits) != 2 {
		t.Fatalf("设置审计=%d,%v", len(audits), err)
	}
	last := audits[len(audits)-1]
	if revision, _ := last.Metadata["revision"].(float64); revision != 2 {
		t.Fatalf("审计元数据版本=%v", last.Metadata["revision"])
	}
	if days, _ := last.Metadata["audit_retention_days"].(float64); days != 60 {
		t.Fatalf("审计元数据保留天数=%v", last.Metadata["audit_retention_days"])
	}
	if enabled, ok := last.Metadata["oauth_enabled"].(bool); !ok || !enabled {
		t.Fatalf("审计元数据 OAuth 开关=%v", last.Metadata["oauth_enabled"])
	}
	if maxDays, _ := last.Metadata["oauth_offline_max_days"].(float64); maxDays != 30 {
		t.Fatalf("审计元数据离线上限=%v", last.Metadata["oauth_offline_max_days"])
	}
}

func TestUpdateSettingUpgradesPartialRows(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if err := env.db.Create(&model.Setting{
		ScopeType:  model.SettingScopeInstance,
		ScopeID:    0,
		SettingKey: model.SettingKeyOAuthEnabled,
		Value:      "false",
		Revision:   2,
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Workspace rows must be ignored and left intact by instance policy updates.
	if err := env.db.Create(&model.Setting{
		ScopeType:  model.SettingScopeWorkspace,
		ScopeID:    201,
		SettingKey: model.SettingKeyAuditRetentionDays,
		Value:      "7",
		Revision:   9,
	}).Error; err != nil {
		t.Fatal(err)
	}
	initial, err := env.service.GetSetting(ctx, env.root)
	if err != nil || initial.Revision != 2 || initial.OAuthEnabled || initial.AuditRetentionDays != 90 || initial.OAuthOfflineMaxDays != 30 {
		t.Fatalf("partial read=%#v,%v", initial, err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.root, policyInput(45), 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("stale partial update=%v", err)
	}
	next, err := env.service.UpdateSetting(ctx, env.root, policyInput(45), 2)
	if err != nil || next.Revision != 3 || !next.OAuthEnabled || next.AuditRetentionDays != 45 || next.OAuthOfflineMaxDays != 30 {
		t.Fatalf("upgraded partial=%#v,%v", next, err)
	}
	var count int64
	if err := env.db.Model(&model.Setting{}).Where("scope_type = ? AND scope_id = 0 AND revision = ?", model.SettingScopeInstance, 3).Count(&count).Error; err != nil || count != 3 {
		t.Fatalf("expected 3 instance rows at revision 3, got %d (%v)", count, err)
	}
	var wsRow model.Setting
	if err := env.db.First(&wsRow, "scope_type = ? AND scope_id = ? AND setting_key = ?", model.SettingScopeWorkspace, 201, model.SettingKeyAuditRetentionDays).Error; err != nil || wsRow.Value != "7" || wsRow.Revision != 9 {
		t.Fatalf("workspace row must remain untouched: %#v, %v", wsRow, err)
	}
}
