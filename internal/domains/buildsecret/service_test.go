package buildsecret

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

type environment struct {
	db                                  *gorm.DB
	service                             *Service
	root, maintainer, developer, viewer authorization.Principal
}

func setup(t *testing.T) environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}, &model.User{ID: "102", Username: "maintainer", PasswordHash: "hash"}, &model.User{ID: "103", Username: "developer", PasswordHash: "hash"}, &model.User{ID: "104", Username: "viewer", PasswordHash: "hash"}, &model.Workspace{ID: "201", Name: "空间", Slug: "space"}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "101", Role: "admin"}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: "member"}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: "member"}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "104", Role: "member"}, &model.Application{ID: "301", WorkspaceID: "201", Name: "one"}, &model.Application{ID: "302", WorkspaceID: "201", Name: "two"}, &model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "102", Role: "maintainer"}, &model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "103", Role: "developer"}, &model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "104", Role: "viewer"}}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{12}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return environment{db: db, service: NewService(db, access, box), root: authorization.Principal{UserID: "101", AuthVersion: 1}, maintainer: authorization.Principal{UserID: "102", AuthVersion: 1}, developer: authorization.Principal{UserID: "103", AuthVersion: 1}, viewer: authorization.Principal{UserID: "104", AuthVersion: 1}}
}

func TestMetadataPermissionsValueBoundsAndEncryption(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	for _, principal := range []authorization.Principal{env.developer, env.viewer} {
		if _, err := env.service.Create(ctx, principal, "201", "301", CreateInput{Name: "TOKEN", Value: "secret"}); !errors.Is(err, authorization.ErrNotFound) {
			t.Fatalf("非maintainer管理=%v", err)
		}
	}
	for _, input := range []CreateInput{{Name: "bad/name", Value: "secret"}, {Name: "TOKEN", Value: ""}, {Name: "TOKEN", Value: strings.Repeat("x", MaxValueBytes+1)}} {
		if _, err := env.service.Create(ctx, env.root, "201", "301", input); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("非法输入=%v", err)
		}
	}
	value, err := env.service.Create(ctx, env.maintainer, "201", "301", CreateInput{Name: "NPM_TOKEN", Purpose: "私有依赖", Value: "never-print-me"})
	if err != nil {
		t.Fatal(err)
	}
	if !value.Configured || value.Status != "ACTIVE" {
		t.Fatal(value)
	}
	if _, err := env.service.Create(ctx, env.root, "201", "301", CreateInput{Name: "NPM_TOKEN", Value: "duplicate"}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("同应用重名=%v", err)
	}
	if _, err := env.service.Create(ctx, env.root, "201", "302", CreateInput{Name: "NPM_TOKEN", Value: "different-app"}); err != nil {
		t.Fatal(err)
	}
	page, err := env.service.List(ctx, env.maintainer, "201", "301", 20, "")
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("元数据列表=%#v,%v", page, err)
	}
	data, _ := json.Marshal(page)
	if strings.Contains(string(data), "never-print-me") || strings.Contains(string(data), "encrypted") {
		t.Fatal("元数据泄漏秘密")
	}
	var encrypted string
	if err := env.db.Raw(`SELECT encrypted_value FROM application_build_secrets WHERE id = ?`, value.ID).Row().Scan(&encrypted); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(encrypted, "ENC(v1.") || !strings.HasSuffix(encrypted, ")") || strings.Contains(encrypted, "never-print-me") {
		t.Fatal("数据库必须保存 ENC(v1.……) 密文")
	}
	var events []model.AuditEvent
	if err := env.db.Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	data, _ = json.Marshal(events)
	if strings.Contains(string(data), "never-print-me") {
		t.Fatal("审计明文")
	}
	materials, err := env.service.Materialize(env.db, "201", "301", []Ref{{SecretID: value.ID}})
	if err != nil || string(materials[value.ID]) != "never-print-me" {
		t.Fatalf("材料化解密=%v,%v", materials, err)
	}
	material := Material{Name: "NPM_TOKEN", Value: []byte(materials[value.ID])}
	material.Clear()
	if material.Value != nil {
		t.Fatal("秘密未清理")
	}
	if _, err := env.service.Get(ctx, env.viewer, "201", "301", value.ID); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("viewer读管理元数据=%v", err)
	}
}

func TestResolveIsApplicationBoundAndMaterializeFollowsCurrentRow(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	one, err := env.service.Create(ctx, env.root, "201", "301", CreateInput{Name: "TOKEN", Value: "value-one"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := env.service.Create(ctx, env.root, "201", "302", CreateInput{Name: "TOKEN", Value: "other-secret"})
	if err != nil {
		t.Fatal(err)
	}
	var frozen []Ref
	if err := env.db.Transaction(func(tx *gorm.DB) error {
		var err error
		frozen, err = env.service.Resolve(tx, "201", "301", []Ref{{SecretID: one.ID}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(frozen) != 1 || frozen[0].Name != "TOKEN" || frozen[0].SecretID != one.ID {
		t.Fatal(frozen)
	}
	if _, err := env.service.Resolve(env.db, "201", "301", []Ref{{SecretID: other.ID}}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("跨应用引用=%v", err)
	}
	if _, err := env.service.Resolve(env.db, "201", "301", []Ref{{SecretID: one.ID, Name: "evil"}}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("伪造挂载名=%v", err)
	}
	if _, err := env.service.Replace(ctx, env.root, "201", "301", one.ID, ReplaceInput{Value: "value-two"}); err != nil {
		t.Fatal(err)
	}
	materials, err := env.service.Materialize(env.db, "201", "301", frozen)
	if err != nil || materials[one.ID] != "value-two" {
		t.Fatalf("替换后材料化应跟随当前行=%v,%v", materials, err)
	}
	if _, err := env.service.Materialize(env.db, "201", "302", frozen); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("跨应用解密=%v", err)
	}
	if err := env.service.Deactivate(ctx, env.root, "201", "301", one.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.Resolve(env.db, "201", "301", []Ref{{SecretID: one.ID}}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("禁用密钥新构建引用=%v", err)
	}
	// 已受理构建的材料化不检查 ACTIVE：禁用不抹除在途构建输入。
	materials, err = env.service.Materialize(env.db, "201", "301", frozen)
	if err != nil || materials[one.ID] != "value-two" {
		t.Fatalf("禁用抹除已冻结任务输入=%v,%v", materials, err)
	}
	if err := env.service.Deactivate(ctx, env.root, "201", "301", one.ID); err != nil {
		t.Fatalf("重复停用应幂等=%v", err)
	}
}

func TestPATMatchesUserRoleForSecretManagement(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	adminToken := model.AccessToken{Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, ID: "501", UserID: "101", Name: "管理员凭证", TokenHash: strings.Repeat("a", 64), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}
	if err := env.db.Create(&adminToken).Error; err != nil {
		t.Fatal(err)
	}
	adminBearer := authorization.Principal{UserID: "101", AuthVersion: 1, TokenID: adminToken.ID}
	if _, err := env.service.Create(ctx, adminBearer, "201", "301", CreateInput{Name: "TOKEN", Value: "secret"}); err != nil {
		t.Fatalf("管理员 PAT 创建密钥失败=%v", err)
	}
	if page, err := env.service.List(ctx, adminBearer, "201", "301", 20, ""); err != nil || len(page.Items) != 1 {
		t.Fatalf("管理员 PAT 列出密钥失败=%#v,%v", page, err)
	}
	devToken := model.AccessToken{Scopes: []string{authscope.ScopeWorkspace, authscope.ScopeApp}, ID: "502", UserID: env.developer.UserID, Name: "开发者凭证", TokenHash: strings.Repeat("b", 64), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}
	if err := env.db.Create(&devToken).Error; err != nil {
		t.Fatal(err)
	}
	devBearer := authorization.Principal{UserID: env.developer.UserID, AuthVersion: 1, TokenID: devToken.ID}
	if _, err := env.service.Create(ctx, devBearer, "201", "301", CreateInput{Name: "BLOCKED", Value: "secret"}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("开发者 PAT 不应有密钥管理权=%v", err)
	}
}

// Concurrent in-place replacements serialize on the row lock; both succeed
// and the final row decrypts to exactly one of the written values.
func TestConcurrentReplacementKeepsRowConsistent(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	value, err := env.service.Create(ctx, env.root, "201", "301", CreateInput{Name: "TOKEN", Value: "one"})
	if err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(env.db)
	if err != nil {
		t.Fatal(err)
	}
	other := NewService(env.db, access, env.service.box)
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, item := range []struct {
		service *Service
		value   string
	}{{env.service, "replacement-a"}, {other, "replacement-b"}} {
		workers.Add(1)
		go func(service *Service, replacement string) {
			defer workers.Done()
			<-start
			_, err := service.Replace(ctx, env.root, "201", "301", value.ID, ReplaceInput{Value: replacement})
			results <- err
		}(item.service, item.value)
	}
	close(start)
	workers.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatalf("行锁串行的替换不应失败=%v", err)
		}
	}
	materials, err := env.service.Materialize(env.db, "201", "301", []Ref{{SecretID: value.ID}})
	if err != nil {
		t.Fatal(err)
	}
	final := materials[value.ID]
	if final != "replacement-a" && final != "replacement-b" {
		t.Fatalf("终值必须是两次替换之一=%q", final)
	}
}

func TestAuditFailureRollsBackReplacement(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	value, err := env.service.Create(ctx, env.root, "201", "301", CreateInput{Name: "TOKEN", Value: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.db.Exec(`ALTER TABLE audit_events ADD CONSTRAINT test_reject_secret_replace CHECK (action <> 'application.build-secret.replace')`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.Replace(ctx, env.root, "201", "301", value.ID, ReplaceInput{Value: "uncommitted"}); err == nil {
		t.Fatal("审计失败未回滚")
	}
	current, err := env.service.Get(ctx, env.root, "201", "301", value.ID)
	if err != nil {
		t.Fatal(err)
	}
	materials, err := env.service.Materialize(env.db, "201", "301", []Ref{{SecretID: value.ID}})
	if err != nil || materials[value.ID] != "one" {
		t.Fatalf("替换未回滚=%v,%v", materials, err)
	}
	_ = current
}
