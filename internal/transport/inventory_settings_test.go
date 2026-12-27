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

	initial, err := h.GetRuntimeSetting(ctx, connect.NewRequest(&platformv1.GetRuntimeSettingRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	setting := initial.Msg.GetSetting()
	if setting == nil || setting.AuditRetentionDays != 90 || setting.Revision != 0 {
		t.Fatalf("未配置组读取=%#v", setting)
	}

	enabled := true
	created, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{OauthEnabled: &enabled, OauthOfflineMaxDays: 15, AuditRetentionDays: 14, ExpectedRevision: 0}))
	if err != nil {
		t.Fatal(err)
	}
	if created.Msg.GetSetting().GetRevision() != 1 || created.Msg.GetSetting().GetAuditRetentionDays() != 14 {
		t.Fatalf("创建响应=%#v", created.Msg.GetSetting())
	}

	// Non-admin writes are denied even though reads would be allowed by the
	// RPC shape; the domain enforces instance admin on both.
	regular := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "102", AuthVersion: 1})
	if _, err := h.UpdateRuntimeSetting(regular, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{OauthEnabled: &enabled, OauthOfflineMaxDays: 15, AuditRetentionDays: 7, ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("非管理员写入=%v", err)
	}

	// Stale optimistic revision aborts; out-of-range retention is invalid argument.
	if _, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{OauthEnabled: &enabled, OauthOfflineMaxDays: 15, AuditRetentionDays: 30, ExpectedRevision: 0})); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatalf("过期修订=%v", err)
	}
	if _, err := h.UpdateRuntimeSetting(ctx, connect.NewRequest(&platformv1.UpdateRuntimeSettingRequest{OauthEnabled: &enabled, OauthOfflineMaxDays: 15, AuditRetentionDays: 36501, ExpectedRevision: 1})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("超出保留天数范围=%v", err)
	}
}
