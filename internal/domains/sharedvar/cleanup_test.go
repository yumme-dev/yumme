package sharedvar_test

import (
	"context"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"gorm.io/gorm"
)

// instanceTargets reads one INSTANCE variable's allowlist coordinates.
func instanceTargets(t *testing.T, db *gorm.DB, name string) (string, []string, int64) {
	t.Helper()
	var row struct {
		ConsumerScopeMode string   `gorm:"column:consumer_scope_mode"`
		AllowedTargetIDs  []string `gorm:"column:allowed_target_ids;serializer:json"`
		Revision          int64    `gorm:"column:revision"`
	}
	if err := db.Table("shared_variables").Select("consumer_scope_mode", "allowed_target_ids", "revision").
		Where("scope_type = ? AND name = ?", sharedvar.ScopeInstance, name).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.ConsumerScopeMode, row.AllowedTargetIDs, row.Revision
}

func workspaceVarCount(t *testing.T, db *gorm.DB, scopeID string) int64 {
	t.Helper()
	var count int64
	if err := db.Table("shared_variables").Where("scope_type = ? AND scope_id = ?", sharedvar.ScopeWorkspace, scopeID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	return count
}

func TestCleanupArchivedWorkspaceInTx(t *testing.T) {
	db, service, root, alice, _ := fixture(t)
	ctx := context.Background()

	// The archived workspace owns variables and applications. Stale statuses
	// are applied after the variable rows exist: the allowlist entries were
	// created while every app was ACTIVE (the write path requires it), and
	// apps 302/303 reached ARCHIVED/DELETED afterwards — exactly the state
	// the archive cleanup must sweep.
	if err := db.Create(&model.Application{ID: "303", WorkspaceID: spaceAID, Name: "legacy"}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "WS_VAR", Value: plainValue("v")}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "SEL_WS", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedWorkspaces, AllowedTargetIDs: []string{spaceAID, spaceBID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "SEL_APPS", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA1ID, appA2ID, "303", appB1ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "OTHER_APPS", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appB1ID}}); err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Application{}).Where("id IN ?", []string{appA2ID, "303"}).Updates(map[string]any{"status": model.ResourceArchived}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&model.Application{}).Where("id = ?", "303").Update("status", model.ApplicationDeleted).Error; err != nil {
		t.Fatal(err)
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return service.CleanupArchivedWorkspaceInTx(tx, spaceAID)
	}); err != nil {
		t.Fatal(err)
	}

	// The workspace's own variables are gone.
	if count := workspaceVarCount(t, db, spaceAID); count != 0 {
		t.Fatalf("空间变量残留 = %d", count)
	}
	// SELECTED_WORKSPACES keeps the mode and the untouched sibling target.
	mode, targets, revision := instanceTargets(t, db, "SEL_WS")
	if mode != sharedvar.ConsumerSelectedWorkspaces || len(targets) != 1 || targets[0] != spaceBID || revision != 2 {
		t.Fatalf("SEL_WS = %s %#v %d", mode, targets, revision)
	}
	// SELECTED_APPS drops ALL apps of the workspace (including archived and
	// deleted ones), keeps the mode, bumps the revision.
	mode, targets, revision = instanceTargets(t, db, "SEL_APPS")
	if mode != sharedvar.ConsumerSelectedApps || len(targets) != 1 || targets[0] != appB1ID || revision != 2 {
		t.Fatalf("SEL_APPS = %s %#v %d", mode, targets, revision)
	}
	// Unrelated rows keep their revision.
	_, _, untouched := instanceTargets(t, db, "OTHER_APPS")
	if untouched != 1 {
		t.Fatalf("无关行修订被改动 = %d", untouched)
	}

	// Cleanup is idempotent: a second pass changes nothing.
	if err := db.Transaction(func(tx *gorm.DB) error {
		return service.CleanupArchivedWorkspaceInTx(tx, spaceAID)
	}); err != nil {
		t.Fatal(err)
	}
	mode, targets, revision = instanceTargets(t, db, "SEL_WS")
	if mode != sharedvar.ConsumerSelectedWorkspaces || len(targets) != 1 || revision != 2 {
		t.Fatalf("幂等清理 = %s %#v %d", mode, targets, revision)
	}
}

func TestRemoveApplicationAuthorizationsInTx(t *testing.T) {
	db, service, root, alice, _ := fixture(t)
	ctx := context.Background()

	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "APPS_A", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA1ID, appB1ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "WS_APPS", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA1ID, appA2ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceBID, Name: "OTHER_WS_APPS", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appB1ID}}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "ONLY_APP", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA1ID}}); err != nil {
		t.Fatal(err)
	}

	if err := db.Transaction(func(tx *gorm.DB) error {
		return service.RemoveApplicationAuthorizationsInTx(tx, spaceAID, appA1ID)
	}); err != nil {
		t.Fatal(err)
	}

	mode, targets, revision := instanceTargets(t, db, "APPS_A")
	if mode != sharedvar.ConsumerSelectedApps || len(targets) != 1 || targets[0] != appB1ID || revision != 2 {
		t.Fatalf("APPS_A = %s %#v %d", mode, targets, revision)
	}
	// The workspace's own SELECTED_APPS row of space-a is cleaned too.
	var wsRow struct {
		AllowedTargetIDs []string `gorm:"column:allowed_target_ids;serializer:json"`
		Revision         int64    `gorm:"column:revision"`
	}
	if err := db.Table("shared_variables").Select("allowed_target_ids", "revision").
		Where("scope_type = ? AND scope_id = ? AND name = ?", sharedvar.ScopeWorkspace, spaceAID, "WS_APPS").Take(&wsRow).Error; err != nil {
		t.Fatal(err)
	}
	if len(wsRow.AllowedTargetIDs) != 1 || wsRow.AllowedTargetIDs[0] != appA2ID || wsRow.Revision != 2 {
		t.Fatalf("WS_APPS = %#v %d", wsRow.AllowedTargetIDs, wsRow.Revision)
	}
	// Other workspaces' rows are untouched.
	if err := db.Table("shared_variables").Select("allowed_target_ids", "revision").
		Where("scope_type = ? AND scope_id = ? AND name = ?", sharedvar.ScopeWorkspace, spaceBID, "OTHER_WS_APPS").Take(&wsRow).Error; err != nil {
		t.Fatal(err)
	}
	if len(wsRow.AllowedTargetIDs) != 1 || wsRow.AllowedTargetIDs[0] != appB1ID || wsRow.Revision != 1 {
		t.Fatalf("OTHER_WS_APPS = %#v %d", wsRow.AllowedTargetIDs, wsRow.Revision)
	}
	// The allowlist may empty out completely while keeping SELECTED_APPS.
	mode, targets, revision = instanceTargets(t, db, "ONLY_APP")
	if mode != sharedvar.ConsumerSelectedApps || len(targets) != 0 || revision != 2 {
		t.Fatalf("ONLY_APP = %s %#v %d", mode, targets, revision)
	}
}
