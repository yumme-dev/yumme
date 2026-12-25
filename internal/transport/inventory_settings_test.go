package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"testing"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"go.uber.org/zap"
)

// Direct handler checks for the grouped runtime instance setting RPCs:
// unconfigured groups read as empty with revision 0, writes create and bump
// the revision, stale revisions abort, malformed value_json is rejected
// before the domain, and non-admins are denied.
func TestInventoryRuntimeSettingHandlers(t *testing.T) {
	db := testkit.OpenDatabase(t)
	for _, value := range []any{&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}, &model.User{ID: "102", Username: "admin", PasswordHash: "hash"}} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{21}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	h := &InventoryHandler{Service: inventory.NewService(db, access, box), Log: zap.NewNop()}
	root := authorization.Principal{UserID: "101", AuthVersion: 1}
	ctx := authorization.WithPrincipal(context.Background(), root)

	initial, err := h.GetRuntimeSetting(ctx, connect.NewRequest(&platformv1.GetRuntimeSettingRequest{GroupKey: model.SettingGroupRetention}))
	if err != nil {
		t.Fatal(err)
	}
	setting := initial.Msg.GetSetting()
	if setting == nil || setting.GroupKey != model.SettingGroupRetention || setting.ValueJson == "" || setting.Revision != 0 || setting.HasSecrets {
		t.Fatalf("未配置组读取=%#v", setting)
	}

	created, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{GroupKey: model.SettingGroupRetention, ValueJson: `{"retainDays":14}`, ExpectedRevision: 0}))
	if err != nil {
		t.Fatal(err)
	}
	if created.Msg.GetSetting().GetRevision() != 1 || created.Msg.GetSetting().GetValueJson() != `{"retainDays":14}` {
		t.Fatalf("创建响应=%#v", created.Msg.GetSetting())
	}

	// Non-admin writes are denied even though reads would be allowed by the
	// RPC shape; the domain enforces instance admin on both.
	regular := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "102", AuthVersion: 1})
	if _, err := h.UpdateRuntimeSetting(regular, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{GroupKey: model.SettingGroupRetention, ValueJson: `{"retainDays":7}`, ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("非管理员写入=%v", err)
	}

	// Stale optimistic revision aborts; malformed JSON is invalid argument.
	if _, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{GroupKey: model.SettingGroupRetention, ValueJson: `{"retainDays":30}`, ExpectedRevision: 0})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("过期修订=%v", err)
	}
	if _, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{GroupKey: model.SettingGroupRetention, ValueJson: `not-json`, ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("非法value_json=%v", err)
	}
	if _, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{GroupKey: "execution_policy", ValueJson: `{}`, ExpectedRevision: 0})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("已移除的 execution_policy 分组应被拒绝=%v", err)
	}

	// Secret upsert marks has_secrets without echoing values; clearing flips it back.
	withSecret, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{GroupKey: model.SettingGroupRetention, Secrets: map[string]string{"token": "s3cret"}, ExpectedRevision: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if !withSecret.Msg.GetSetting().GetHasSecrets() {
		t.Fatalf("写入密钥后has_secrets应为真=%#v", withSecret.Msg.GetSetting())
	}
	cleared, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{GroupKey: model.SettingGroupRetention, ClearSecrets: true, ExpectedRevision: 2}))
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Msg.GetSetting().GetHasSecrets() {
		t.Fatalf("清除密钥后has_secrets应为假=%#v", cleared.Msg.GetSetting())
	}

	// Unknown group keys are invalid arguments.
	if _, err := h.GetRuntimeSetting(ctx, connect.NewRequest(&platformv1.GetRuntimeSettingRequest{GroupKey: "no-such-group"})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("未知组=%v", err)
	}
}
