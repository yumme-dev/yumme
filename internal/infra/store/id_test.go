package store

import (
	"strconv"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/store/model"
)

// TestDatabaseAllocatesPrimaryID 验证自增主键与原业务键唯一性。
func TestDatabaseAllocatesPrimaryID(t *testing.T) {
	db := openIsolatedStore(t)
	workspace := model.Workspace{Name: "主键验证", Slug: "identity-verify", Status: "ACTIVE", CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	if err := db.Create(&workspace).Error; err != nil {
		t.Fatal(err)
	}
	user := model.User{Username: "identity-verify", PasswordHash: "x", Status: model.UserActive, AuthVersion: 1}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	row := model.IdempotencyKey{WorkspaceID: workspace.ID, ActorID: user.ID, Action: "runtime.config.save:1", Key: "config-first", Fingerprint: fingerprint("config-first"), ResultID: "1", CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{workspace.ID, user.ID, row.ID} {
		if n, err := strconv.ParseInt(id, 10, 64); err != nil || n < 1 {
			t.Fatalf("数据库未生成正整数主键: %q", id)
		}
	}
	var found model.IdempotencyKey
	if err := db.First(&found, "workspace_id = ? AND actor_id = ? AND action = ? AND key = ?", row.WorkspaceID, row.ActorID, row.Action, row.Key).Error; err != nil {
		t.Fatalf("按业务键查询未命中: %v", err)
	}
	if found.ID != row.ID {
		t.Fatalf("业务键命中行与写入 id 不一致: %q vs %q", found.ID, row.ID)
	}
	// 唯一约束保留：同业务键重复插入必须被拒绝（id 不同、业务键相同）。
	dup := model.IdempotencyKey{WorkspaceID: row.WorkspaceID, ActorID: row.ActorID, Action: row.Action, Key: row.Key, Fingerprint: fingerprint("config-second"), ResultID: "1", CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}
	if err := db.Create(&dup).Error; err == nil {
		t.Fatal("同业务键重复插入未被业务键 UNIQUE 拒绝")
	}
}
