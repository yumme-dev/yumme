package inventory

import (
	"context"
	"errors"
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
	if _, err := env.service.UpdateSetting(ctx, env.root, "bogus_group", map[string]any{}, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("未知分组写入=%v", err)
	}
	// Legacy execution_policy is no longer a valid setting group.
	if _, err := env.service.GetSetting(ctx, env.root, "execution_policy"); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("已移除执行策略读取=%v", err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.root, "execution_policy", map[string]any{"a": 1}, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("已移除执行策略写入=%v", err)
	}
	if _, err := env.service.GetSetting(ctx, env.admin, model.SettingGroupRetention); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员读取设置=%v", err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.admin, model.SettingGroupRetention, map[string]any{"a": 1}, 0); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员写入设置=%v", err)
	}
}

func TestUpdateSettingCreatesAndCASesRows(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	view, err := env.service.GetSetting(ctx, env.root, model.SettingGroupRetention)
	if err != nil || view.GroupKey != model.SettingGroupRetention || view.Revision != 0 || len(view.Value) != 0 {
		t.Fatalf("未配置分组视图=%#v,%v", view, err)
	}
	// Creating requires expectedRevision 0.
	if _, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, map[string]any{"days": float64(30)}, 5); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("非0期望创建=%v", err)
	}
	created, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, map[string]any{"days": float64(30)}, 0)
	if err != nil || created.Revision != 1 || created.Value["days"] != float64(30) {
		t.Fatalf("创建分组=%#v,%v", created, err)
	}
	// CAS updates.
	if _, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, map[string]any{"days": float64(60)}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, map[string]any{"days": float64(90)}, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期CAS=%v", err)
	}
	for _, val := range []map[string]any{nil, {"days": 0.5}, {"days": 36501.0}, {"days": 2.0, "other": true}} {
		if _, err := env.service.UpdateSetting(ctx, env.root, model.SettingGroupRetention, val, 2); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatal(err)
		}
	}
	updated, err := env.service.GetSetting(ctx, env.root, model.SettingGroupRetention)
	if err != nil || updated.Revision != 2 || updated.Value["days"] != float64(60) {
		t.Fatalf("读取分组=%#v,%v", updated, err)
	}
	var row model.InstanceSetting
	if err := env.db.First(&row, "group_key = ?", model.SettingGroupRetention).Error; err != nil || row.Revision != 2 {
		t.Fatalf("持久行=%#v,%v", row, err)
	}
	var audits []model.AuditEvent
	if err := env.db.Where("action = ?", "instance.setting.update").Find(&audits).Error; err != nil || len(audits) != 2 {
		t.Fatalf("设置审计=%d,%v", len(audits), err)
	}
	last := audits[len(audits)-1]
	if last.Metadata["group_key"] != model.SettingGroupRetention {
		t.Fatalf("审计元数据分组=%v", last.Metadata["group_key"])
	}
	if revision, _ := last.Metadata["revision"].(float64); revision != 2 {
		t.Fatalf("审计元数据版本=%v", last.Metadata["revision"])
	}
}
