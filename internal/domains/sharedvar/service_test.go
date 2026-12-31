package sharedvar_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/sharedvar"
	"github.com/yumme-dev/yumme/internal/infra/store"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

const (
	rootUserID  = "101" // instance administrator
	aliceUserID = "102" // workspace administrator of space-a
	bobUserID   = "103" // plain member of space-a
	spaceAID    = "201"
	spaceBID    = "202"
	appA1ID     = "301"
	appA2ID     = "302"
	appB1ID     = "401"
	envProdID   = "10"
)

func newBox(t *testing.T) *security.SecretBox {
	t.Helper()
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return box
}

func fixture(t *testing.T) (*gorm.DB, *sharedvar.Service, authorization.Principal, authorization.Principal, authorization.Principal) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{
		&model.User{ID: rootUserID, Username: "root", PasswordHash: "hash", InstanceAdmin: true, AuthVersion: 1},
		&model.User{ID: aliceUserID, Username: "alice", PasswordHash: "hash", AuthVersion: 1},
		&model.User{ID: bobUserID, Username: "bob", PasswordHash: "hash", AuthVersion: 1},
		&model.Workspace{ID: spaceAID, Name: "甲", Slug: "space-a"},
		&model.Workspace{ID: spaceBID, Name: "乙", Slug: "space-b"},
		&model.WorkspaceMember{WorkspaceID: spaceAID, UserID: aliceUserID, Role: "admin"},
		&model.WorkspaceMember{WorkspaceID: spaceAID, UserID: bobUserID, Role: "member"},
		&model.Application{ID: appA1ID, WorkspaceID: spaceAID, Name: "gateway"},
		&model.Application{ID: appA2ID, WorkspaceID: spaceAID, Name: "sidecar"},
		&model.Application{ID: appB1ID, WorkspaceID: spaceBID, Name: "gateway"},
	}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("INSERT INTO environments(id,slug,name,registry_id,is_default) VALUES(10,'prod','Production',601,TRUE)").Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service := sharedvar.NewService(db, access, newBox(t))
	root := authorization.Principal{UserID: rootUserID, AuthVersion: 1, InstanceAdmin: true}
	alice := authorization.Principal{UserID: aliceUserID, AuthVersion: 1}
	bob := authorization.Principal{UserID: bobUserID, AuthVersion: 1}
	return db, service, root, alice, bob
}

var bearerTokenSequence int

// bearerFor issues a PAT with the given scopes for scope-ceiling tests.
func bearerFor(t *testing.T, db *gorm.DB, userID string, scopes []string) authorization.Principal {
	t.Helper()
	bearerTokenSequence++
	// 64-character unique token hash (sha256-hex shape per the column check).
	tokenHash := fmt.Sprintf("%016x", bearerTokenSequence) + strings.Repeat("c", 48)
	token := model.AccessToken{UserID: userID, Name: "测试令牌", TokenHash: tokenHash, AuthVersion: 1, Scopes: scopes, ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	return authorization.Principal{UserID: userID, AuthVersion: 1, TokenID: token.ID, Scopes: scopes}
}

func plainValue(value string) *string { return &value }

func TestUpsertDefaultsValidationAndBlankAllowlist(t *testing.T) {
	db, service, root, alice, bob := fixture(t)
	ctx := context.Background()

	// Name and scope validation.
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "1BAD", Sensitive: false, Value: plainValue("x")}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非法变量名 = %v", err)
	}
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "OK_NAME", Value: plainValue("x")}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员不能写全局变量 = %v", err)
	}
	if _, err := service.Upsert(ctx, bob, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "OK_NAME", Value: plainValue("x")}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员不能写空间变量 = %v", err)
	}
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "OK_NAME", Sensitive: false, Value: plainValue("x"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA1ID}}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("非敏感变量必须为 ALL 且无目标 = %v", err)
	}
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "OK_NAME", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedWorkspaces}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("WORKSPACE 作用域拒绝 SELECTED_WORKSPACES = %v", err)
	}

	// Non-sensitive: forced ALL + empty allowlist, plaintext returned.
	created, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "SHARED_URL", Value: plainValue("https://example.com")})
	if err != nil {
		t.Fatal(err)
	}
	if created.ConsumerScopeMode != sharedvar.ConsumerAll || len(created.AllowedTargetIDs) != 0 || created.Value != "https://example.com" || created.Revision != 1 {
		t.Fatalf("非敏感默认 = %#v", created)
	}

	// Sensitive create: forced blank allowlist (WORKSPACE → SELECTED_APPS).
	secret, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", Sensitive: true, Value: plainValue("secret-1")})
	if err != nil {
		t.Fatal(err)
	}
	if secret.ConsumerScopeMode != sharedvar.ConsumerSelectedApps || len(secret.AllowedTargetIDs) != 0 || secret.Value != "" || !secret.HasValue {
		t.Fatalf("敏感默认 = %#v", secret)
	}
	var row struct {
		Sensitive      bool
		PlainValue     string
		EncryptedValue *string
	}
	if err := db.Table("shared_variables").Select("sensitive", "plain_value", "encrypted_value").Where("id = ?", secret.ID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if !row.Sensitive || row.PlainValue != "" || row.EncryptedValue == nil || !strings.HasPrefix(*row.EncryptedValue, "ENC(v1.") {
		t.Fatalf("敏感列存储 = %#v", row)
	}

	// INSTANCE sensitive create forces SELECTED_WORKSPACES + [].
	instanceSecret, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_KEY", Sensitive: true, Value: plainValue("global-secret")})
	if err != nil {
		t.Fatal(err)
	}
	if instanceSecret.ConsumerScopeMode != sharedvar.ConsumerSelectedWorkspaces || len(instanceSecret.AllowedTargetIDs) != 0 {
		t.Fatalf("INSTANCE 敏感默认 = %#v", instanceSecret)
	}

	// Deduplicated + sorted targets, explicit mode honored.
	listed, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "PICKY_KEY", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedWorkspaces, AllowedTargetIDs: []string{spaceBID, spaceAID, spaceBID}})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed.AllowedTargetIDs) != 2 || listed.AllowedTargetIDs[0] != spaceAID || listed.AllowedTargetIDs[1] != spaceBID {
		t.Fatalf("目标去重排序 = %#v", listed.AllowedTargetIDs)
	}

	// Sensitive value over 64KiB is rejected before any write.
	big := strings.Repeat("x", 65537)
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "BIG", Sensitive: true, Value: &big}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("超限敏感值 = %v", err)
	}

	// Audit events exist without any values.
	var audits int64
	if err := db.Table("audit_events").Where("action IN ?", []string{"instance.shared_variable.upsert", "workspace.shared_variable.upsert"}).Count(&audits).Error; err != nil || audits != 4 {
		t.Fatalf("审计 = %d %v", audits, err)
	}
	var leaked int64
	if err := db.Table("audit_events").Where("action LIKE '%shared_variable%' AND (metadata::text LIKE ? OR metadata::text LIKE ?)", "%secret%", "%example.com%").Count(&leaked).Error; err != nil || leaked != 0 {
		t.Fatalf("审计泄漏 = %d %v", leaked, err)
	}

	// Bearer scope ceiling: workspace:write without app:secret cannot write
	// sensitive workspace variables.
	limited := bearerFor(t, db, aliceUserID, []string{authscope.ScopeWorkspaceWrite, authscope.ScopeAppConfig})
	if _, err := service.Upsert(ctx, limited, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "NEED_SECRET_SCOPE", Sensitive: true, Value: plainValue("v")}); !errors.Is(err, authorization.ErrDenied) && !isScopeDenied(err) {
		t.Fatalf("缺 app:secret 令牌可写敏感变量: %v", err)
	}
	full := bearerFor(t, db, aliceUserID, []string{authscope.ScopeWorkspaceWrite, authscope.ScopeAppConfig, authscope.ScopeAppSecret})
	if _, err := service.Upsert(ctx, full, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "NEED_SECRET_SCOPE", Sensitive: true, Value: plainValue("v")}); err != nil {
		t.Fatalf("全范围令牌可写敏感变量: %v", err)
	}
}

func isScopeDenied(err error) bool {
	var scopeErr authorization.ScopeDeniedError
	return errors.As(err, &scopeErr)
}

func TestUpsertUpdateValuePreservationAndRevisions(t *testing.T) {
	db, service, _, alice, _ := fixture(t)
	ctx := context.Background()

	secret, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", Sensitive: true, Value: plainValue("secret-1")})
	if err != nil {
		t.Fatal(err)
	}
	ciphertextBefore := readCiphertext(t, db, secret.ID)

	// Value omitted keeps the stored ciphertext untouched.
	updated, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", Sensitive: true, Description: "描述", ExpectedRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.Description != "描述" {
		t.Fatalf("保留更新 = %#v", updated)
	}
	if readCiphertext(t, db, secret.ID) != ciphertextBefore {
		t.Fatal("Value 缺省时密文必须保持不变")
	}

	// Omission keeps sensitivity and the ciphertext, while downgrade needs a value.
	preserved, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", PreserveSensitivity: true, Description: "updated", ExpectedRevision: 2})
	if err != nil || !preserved.Sensitive || readCiphertext(t, db, secret.ID) != ciphertextBefore {
		t.Fatalf("preserved sensitive value: %#v, %v", preserved, err)
	}
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", ExpectedRevision: preserved.Revision}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("downgrade without value: %v", err)
	}
	updated = preserved

	// Wrong expected revision conflicts.
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", Sensitive: true, ExpectedRevision: 1}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期修订 = %v", err)
	}

	// Sensitive empty value: Value set to empty string encrypts a non-nil
	// pointer (serializer:encrypted_null distinguishes nil vs &"").
	emptied, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", Sensitive: true, Value: plainValue(""), ExpectedRevision: updated.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if !emptied.HasValue {
		t.Fatalf("敏感空值必须有 HasValue = %#v", emptied)
	}
	if readCiphertext(t, db, secret.ID) == ciphertextBefore {
		t.Fatal("显式空值必须重写密文")
	}

	// Sensitive → mode omitted keeps the stored authorization.
	authorized, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", Sensitive: true, ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA1ID}, Value: plainValue("secret-2"), ExpectedRevision: emptied.Revision})
	if err != nil {
		t.Fatal(err)
	}
	kept, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "API_KEY", Sensitive: true, ExpectedRevision: authorized.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if kept.ConsumerScopeMode != sharedvar.ConsumerSelectedApps || len(kept.AllowedTargetIDs) != 1 || kept.AllowedTargetIDs[0] != appA1ID {
		t.Fatalf("模式缺省保留授权 = %#v", kept)
	}

	// Plain → sensitive conversion encrypts the existing plaintext when the
	// value is omitted, and forces the blank allowlist default.
	plainVar, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "TOKEN", Value: plainValue("convert-me")})
	if err != nil {
		t.Fatal(err)
	}
	converted, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "TOKEN", Sensitive: true, ExpectedRevision: plainVar.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if converted.Sensitive != true || converted.Value != "" || converted.ConsumerScopeMode != sharedvar.ConsumerSelectedApps || len(converted.AllowedTargetIDs) != 0 {
		t.Fatalf("普通转敏感 = %#v", converted)
	}
	encrypted := readEncryptedRecord(t, db, service, converted.ID)
	if encrypted == nil || *encrypted != "convert-me" {
		t.Fatalf("普通转敏感必须保留原值 = %#v", encrypted)
	}

	// Sensitive → plain conversion replaces the value and clears ciphertext.
	reverted, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "TOKEN", Sensitive: false, Value: plainValue("now-plain"), ExpectedRevision: converted.Revision})
	if err != nil {
		t.Fatal(err)
	}
	if reverted.Sensitive || reverted.Value != "now-plain" || reverted.ConsumerScopeMode != sharedvar.ConsumerAll || readCiphertext(t, db, reverted.ID) != "" {
		t.Fatalf("敏感转普通 = %#v", reverted)
	}

	// Create against an existing natural key with expected_revision = 0 → 409.
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "TOKEN", Value: plainValue("dup")}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("自然键冲突 = %v", err)
	}
}

// readCiphertext reads the raw encrypted_value column without the decryption
// context; NULL maps to the empty string so callers compare values.
func readCiphertext(t *testing.T, db *gorm.DB, id string) string {
	t.Helper()
	var row struct {
		EncryptedValue *string
	}
	if err := db.Table("shared_variables").Select("encrypted_value").Where("id = ?", id).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.EncryptedValue == nil {
		return ""
	}
	return *row.EncryptedValue
}

// testVariableRecord mirrors the encrypted column of shared_variables with
// the exact same resource identity so the external test package can decrypt
// through the serializer.
type testVariableRecord struct {
	ID             string  `gorm:"column:id;primaryKey;autoIncrement"`
	EncryptedValue *string `gorm:"column:encrypted_value;serializer:encrypted_null"`
}

func (r testVariableRecord) EncryptionIdentity(column string) string {
	if r.ID == "" {
		return ""
	}
	return "shared_variable/" + r.ID + "/" + column
}

// readEncryptedRecord decrypts a sensitive value through the serializer
// (identity column scanned first so EncryptionIdentity sees the ID).
func readEncryptedRecord(t *testing.T, db *gorm.DB, service *sharedvar.Service, id string) *string {
	t.Helper()
	_ = service
	var row testVariableRecord
	if err := store.WithFieldEncryption(db, newBox(t)).Table("shared_variables").
		Select("id", "encrypted_value").Where("id = ?", id).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.EncryptedValue
}

func TestUpsertForgedScopeRejected(t *testing.T) {
	db, service, root, alice, _ := fixture(t)
	ctx := context.Background()

	instanceVar, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_KEY", Sensitive: true, Value: plainValue("global-secret")})
	if err != nil {
		t.Fatal(err)
	}
	workspaceVar, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "WS_KEY", Sensitive: true, Value: plainValue("ws-secret")})
	if err != nil {
		t.Fatal(err)
	}

	// By VariableID: the request scope must match the stored real scope.
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{VariableID: instanceVar.ID, ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "GLOBAL_KEY", Sensitive: true, ExpectedRevision: instanceVar.Revision}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("伪造 WORKSPACE 作用域 = %v", err)
	}
	// By natural key: authorization runs against the real INSTANCE scope.
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_KEY", Sensitive: true, ExpectedRevision: instanceVar.Revision}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非全局管理员写全局变量 = %v", err)
	}
	// Workspace admin of another workspace cannot reach space-a rows.
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_KEY", Sensitive: true, Value: plainValue("v2"), ExpectedRevision: instanceVar.Revision}); err != nil {
		t.Fatal(err)
	}
	outsider := bearerFor(t, db, bobUserID, []string{authscope.ScopeWorkspaceWrite, authscope.ScopeAppConfig, authscope.ScopeAppSecret})
	if _, err := service.Upsert(ctx, outsider, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceBID, Name: "GLOBAL_KEY", Sensitive: true, ExpectedRevision: 1}); !errors.Is(err, authorization.ErrNotFound) && !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("他空间管理员伪造更新 = %v", err)
	}

	// Delete forged scope coordinates are rejected before authorization.
	if err := service.Delete(ctx, alice, workspaceVar.ID, sharedvar.ScopeWorkspace, spaceBID, 1); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("伪造删除作用域 = %v", err)
	}
	if err := service.Delete(ctx, alice, instanceVar.ID, sharedvar.ScopeInstance, "", 1); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员删除全局变量 = %v", err)
	}
	if err := service.Delete(ctx, alice, workspaceVar.ID, sharedvar.ScopeWorkspace, spaceAID, 99); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("删除过期修订 = %v", err)
	}
	if err := service.Delete(ctx, alice, workspaceVar.ID, sharedvar.ScopeWorkspace, spaceAID, workspaceVar.Revision); err != nil {
		t.Fatal(err)
	}
	if err := service.Delete(ctx, alice, workspaceVar.ID, sharedvar.ScopeWorkspace, spaceAID, workspaceVar.Revision); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("重复删除 = %v", err)
	}
}

func TestUpsertTargetValidation(t *testing.T) {
	db, service, root, alice, _ := fixture(t)
	ctx := context.Background()

	// SELECTED_APPS on WORKSPACE scope rejects apps of other workspaces.
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "PICKY", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appB1ID}}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("跨空间应用目标 = %v", err)
	}
	// Missing targets fail closed.
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "PICKY", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedWorkspaces, AllowedTargetIDs: []string{"999"}}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("缺失空间目标 = %v", err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "PICKY", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{"999"}}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("缺失应用目标 = %v", err)
	}
	// Archived targets fail closed.
	if err := db.Model(&model.Application{}).Where("id = ?", appA2ID).Update("status", model.ResourceArchived).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "PICKY", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedApps, AllowedTargetIDs: []string{appA1ID, appA2ID}}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("归档应用目标 = %v", err)
	}
	if err := db.Model(&model.Workspace{}).Where("id = ?", spaceBID).Update("status", model.ResourceArchived).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "PICKY", Sensitive: true, Value: plainValue("v"), ConsumerScopeMode: sharedvar.ConsumerSelectedWorkspaces, AllowedTargetIDs: []string{spaceAID, spaceBID}}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("归档空间目标 = %v", err)
	}
	// Missing environment fails closed; the real environment passes.
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, EnvironmentID: "99", Name: "ENV_KEY", Value: plainValue("v")}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("缺失环境 = %v", err)
	}
	created, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, EnvironmentID: envProdID, Name: "ENV_KEY", Value: plainValue("v")})
	if err != nil {
		t.Fatal(err)
	}
	if created.EnvironmentID != envProdID {
		t.Fatalf("环境覆盖 = %#v", created)
	}
}

func TestListRBACFiltersAndPlaintextGuarantee(t *testing.T) {
	_, service, root, alice, bob := fixture(t)
	ctx := context.Background()

	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "PLAIN_VAR", Value: plainValue("plain-value")}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "SECRET_VAR", Sensitive: true, Value: plainValue("secret-value")}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, EnvironmentID: envProdID, Name: "OVERRIDE_VAR", Value: plainValue("override")}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Upsert(ctx, root, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeInstance, Name: "GLOBAL_PLAIN", Value: plainValue("global")}); err != nil {
		t.Fatal(err)
	}

	// INSTANCE list requires the global administrator.
	if _, err := service.List(ctx, alice, sharedvar.ScopeInstance, "", ""); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非管理员列全局变量 = %v", err)
	}
	globals, err := service.List(ctx, root, sharedvar.ScopeInstance, "", "")
	if err != nil || len(globals) != 1 || globals[0].Name != "GLOBAL_PLAIN" {
		t.Fatalf("全局列表 = %#v %v", globals, err)
	}

	// WORKSPACE list requires the workspace administrator.
	if _, err := service.List(ctx, bob, sharedvar.ScopeWorkspace, spaceAID, ""); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员列空间变量 = %v", err)
	}
	variables, err := service.List(ctx, alice, sharedvar.ScopeWorkspace, spaceAID, "")
	if err != nil || len(variables) != 3 {
		t.Fatalf("空间列表 = %#v %v", variables, err)
	}
	for _, v := range variables {
		if v.Sensitive && (v.Value != "" || !v.HasValue) {
			t.Fatalf("敏感明文泄漏 = %#v", v)
		}
	}
	// Environment filter only returns the override row.
	filtered, err := service.List(ctx, alice, sharedvar.ScopeWorkspace, spaceAID, envProdID)
	if err != nil || len(filtered) != 1 || filtered[0].Name != "OVERRIDE_VAR" {
		t.Fatalf("环境过滤 = %#v %v", filtered, err)
	}
	// Cross-workspace admin is rejected (no membership in space-b).
	if _, err := service.List(ctx, alice, sharedvar.ScopeWorkspace, spaceBID, ""); err == nil {
		t.Fatal("他空间列表必须拒绝")
	}
}

func TestDeleteReauthorizesAfterConcurrentSensitivityUpgrade(t *testing.T) {
	db, service, _, alice, _ := fixture(t)
	value := "original"
	row, err := service.Upsert(context.Background(), alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "RACE", Value: &value})
	if err != nil {
		t.Fatal(err)
	}
	limited := bearerFor(t, db, aliceUserID, []string{authscope.ScopeWorkspaceWrite, authscope.ScopeAppConfig})
	ciphertext, err := newBox(t).EncryptField([]byte("upgraded"), "shared_variable/"+row.ID+"/encrypted_value")
	if err != nil {
		t.Fatal(err)
	}
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()
	if err := tx.Exec("UPDATE shared_variables SET sensitive = ?, plain_value = ?, encrypted_value = ?, consumer_scope_mode = ?, allowed_target_ids = ?, revision = ? WHERE id = ?", true, "", ciphertext, sharedvar.ConsumerSelectedApps, "[]", 2, row.ID).Error; err != nil {
		t.Fatal(err)
	}
	locked := make(chan struct{}, 1)
	callback := "test:delete-lock"
	if err := db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "shared_variables" {
			if _, ok := tx.Statement.Clauses["FOR"]; ok {
				select {
				case locked <- struct{}{}:
				default:
				}
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	defer db.Callback().Query().Remove(callback)
	result := make(chan error, 1)
	go func() {
		result <- service.Delete(context.Background(), limited, row.ID, sharedvar.ScopeWorkspace, spaceAID, 2)
	}()
	select {
	case <-locked:
	case <-time.After(10 * time.Second):
		t.Fatal("delete did not reach row lock")
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, authorization.ErrScopeDenied) {
			t.Fatalf("delete after upgrade: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("delete did not finish")
	}
}

func TestPreserveSensitivityRejectsInvalidConsumerPolicy(t *testing.T) {
	_, service, _, alice, _ := fixture(t)
	secret := "secret"
	row, err := service.Upsert(context.Background(), alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "POLICY", Sensitive: true, Value: &secret})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode    string
		targets []string
	}{{sharedvar.ConsumerSelectedWorkspaces, nil}, {"BOGUS", nil}, {sharedvar.ConsumerAll, []string{appA1ID}}} {
		_, err := service.Upsert(context.Background(), alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "POLICY", PreserveSensitivity: true, ConsumerScopeMode: tc.mode, AllowedTargetIDs: tc.targets, ExpectedRevision: row.Revision})
		if !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("%s: %v", tc.mode, err)
		}
	}
	plain, err := service.Upsert(context.Background(), alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "PLAIN_POLICY", Value: &secret})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", sharedvar.ConsumerSelectedApps} {
		_, err := service.Upsert(context.Background(), alice, sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "PLAIN_POLICY", PreserveSensitivity: true, ConsumerScopeMode: mode, AllowedTargetIDs: []string{appA1ID}, ExpectedRevision: plain.Revision})
		if !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("%s: %v", mode, err)
		}
	}
}

func TestOmittedConsumerModeRejectsTargetsWithoutMutation(t *testing.T) {
	db, service, _, alice, _ := fixture(t)
	ctx := context.Background()
	for _, mode := range []string{sharedvar.ConsumerAll, sharedvar.ConsumerSelectedApps} {
		t.Run(mode, func(t *testing.T) {
			secret := "original-secret"
			input := sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: "OMITTED_" + mode, Sensitive: true, Value: &secret, ConsumerScopeMode: mode}
			if mode == sharedvar.ConsumerSelectedApps {
				input.AllowedTargetIDs = []string{appA1ID}
			}
			row, err := service.Upsert(ctx, alice, input)
			if err != nil {
				t.Fatal(err)
			}
			ciphertext := readCiphertext(t, db, row.ID)
			for _, rotate := range []bool{false, true} {
				update := sharedvar.UpsertInput{ScopeType: sharedvar.ScopeWorkspace, ScopeID: spaceAID, Name: input.Name, PreserveSensitivity: true, AllowedTargetIDs: []string{appA1ID}, ExpectedRevision: row.Revision, Description: "changed"}
				if rotate {
					value := "rotated-secret"
					update.Value = &value
				}
				if _, err := service.Upsert(ctx, alice, update); !errors.Is(err, authorization.ErrInvalid) {
					t.Fatalf("rotate=%v: %v", rotate, err)
				}
				var stored struct{ Revision int64 }
				if err := db.Table("shared_variables").Select("revision").Where("id = ?", row.ID).Take(&stored).Error; err != nil {
					t.Fatal(err)
				}
				if stored.Revision != row.Revision || readCiphertext(t, db, row.ID) != ciphertext {
					t.Fatal("rejected update mutated variable")
				}
			}
		})
	}
}
