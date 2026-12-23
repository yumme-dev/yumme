package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"gorm.io/gorm"
	"sigs.k8s.io/yaml"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/catalog"
)

type environment struct {
	db      *gorm.DB
	service *Service
	admin   authorization.Principal
	member  authorization.Principal
}

func setup(t *testing.T) environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	values := []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "member", PasswordHash: "hash"},
	}
	for _, value := range values {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	return environment{
		db:      db,
		service: NewService(db, access),
		admin:   authorization.Principal{UserID: "101", AuthVersion: 1},
		member:  authorization.Principal{UserID: "102", AuthVersion: 1},
	}
}

// customSpecJSON derives a valid custom declarative spec from the redis
// builtin so every field passes ValidateTemplate and the deployability check;
// the category is forced to APP to keep it out of the DATABASE filter below.
func customSpecJSON(t *testing.T, id string) string {
	t.Helper()
	template, ok := catalog.BuiltinByID("redis")
	if !ok {
		t.Fatal("redis builtin missing")
	}
	template.ID = id
	template.Category = catalog.CategoryApp
	template.Name = "Custom " + id
	data, err := catalog.MarshalSpecJSON(template)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// customSpecYAML renders the same spec as YAML so both accepted input formats
// are covered.
func customSpecYAML(t *testing.T, id string) string {
	t.Helper()
	out, err := yaml.JSONToYAML([]byte(customSpecJSON(t, id)))
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func countTemplates(t *testing.T, env environment) int64 {
	t.Helper()
	var total int64
	if err := env.db.Model(&templateRecord{}).Count(&total).Error; err != nil {
		t.Fatal(err)
	}
	return total
}

func auditActions(t *testing.T, env environment) map[string]int64 {
	t.Helper()
	var events []model.AuditEvent
	if err := env.db.Where("object_type = ?", "catalog_template").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	counts := make(map[string]int64)
	for _, event := range events {
		counts[event.Action]++
		if event.ActorID != "101" {
			t.Fatalf("审计操作者应为管理员 101: %+v", event)
		}
		if event.Result != "SUCCESS" {
			t.Fatalf("审计结果应为 SUCCESS: %+v", event)
		}
	}
	return counts
}

// SeedBuiltins must insert all nine builtins once and never overwrite
// operator edits, disables or resets on repeat calls.
func TestSeedBuiltinsIdempotentPreservingOperatorEdits(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if err := env.service.SeedBuiltins(ctx); err != nil {
		t.Fatalf("首次播种: %v", err)
	}
	if total := countTemplates(t, env); total != 9 {
		t.Fatalf("内置模板数量=%d, want 9", total)
	}
	entries, err := env.service.List(ctx, env.admin, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 9 {
		t.Fatalf("管理员列表=%d", len(entries))
	}
	// Stable display order: sort_order = (i+1)*10, first is postgres.
	if entries[0].Slug != "postgres" || entries[0].SortOrder != 10 || entries[len(entries)-1].Slug != "victorialogs" || entries[len(entries)-1].SortOrder != 90 {
		t.Fatalf("播种顺序不对: first=%+v last=%+v", entries[0], entries[len(entries)-1])
	}
	for _, item := range entries {
		if item.Source != SourceBuiltin || !item.Enabled || item.Revision != 1 {
			t.Fatalf("内置行状态不完整: %+v", item)
		}
		if item.Spec.ID != item.Slug || item.SpecJSON == "" {
			t.Fatalf("内置 spec 不完整: %s", item.Slug)
		}
	}
	// Operator edits: disable redis, edit postgres display fields.
	redis, err := env.service.Get(ctx, env.admin, "redis")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = env.service.SetEnabled(ctx, env.admin, "redis", false, redis.Revision); err != nil {
		t.Fatal(err)
	}
	postgres, err := env.service.Get(ctx, env.admin, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	edited, err := env.service.Update(ctx, env.admin, "postgres", customSpecJSON(t, "postgres"), 50, postgres.Revision)
	if err != nil {
		t.Fatal(err)
	}
	// Repeat seeding must leave every operator-edited row untouched.
	if err = env.service.SeedBuiltins(ctx); err != nil {
		t.Fatalf("重复播种: %v", err)
	}
	if total := countTemplates(t, env); total != 9 {
		t.Fatalf("重复播种不应新增行: %d", total)
	}
	still, err := env.service.Get(ctx, env.admin, "redis")
	if err != nil || still.Enabled {
		t.Fatalf("重复播种不应重新启用被停用模板: %+v, %v", still, err)
	}
	after, err := env.service.Get(ctx, env.admin, "postgres")
	if err != nil || after.Revision != edited.Revision || after.Revision != postgres.Revision+1 || after.SortOrder != 50 || after.Spec.Name != edited.Spec.Name {
		t.Fatalf("重复播种不应覆盖运营者编辑: %+v, %v", after, err)
	}
}

// ParseSpecText accepts JSON and YAML, rejects empty/oversized input and
// undeployable specs, and always returns canonical compact JSON.
func TestParseSpecTextFormatsBoundsAndCanonicalJSON(t *testing.T) {
	valid := customSpecJSON(t, "parse-check")
	template, canonical, err := ParseSpecText(valid)
	if err != nil {
		t.Fatalf("JSON 输入: %v", err)
	}
	if template.ID != "parse-check" || len(canonical) == 0 || strings.ContainsAny(string(canonical), "\n\t") {
		t.Fatalf("规范 JSON 输出: %s", canonical)
	}
	// Pretty-printed JSON must canonicalize to the same bytes.
	var value any
	if err = json.Unmarshal([]byte(valid), &value); err != nil {
		t.Fatal(err)
	}
	pretty, _ := json.MarshalIndent(value, "", "  ")
	template2, canonical2, err := ParseSpecText(string(pretty))
	if err != nil || string(canonical2) != string(canonical) || template2.ID != template.ID {
		t.Fatalf("缩进 JSON 应规范化为同一字节: %v", err)
	}
	yamlInput := customSpecYAML(t, "yaml-check")
	template3, _, err := ParseSpecText(yamlInput)
	if err != nil || template3.ID != "yaml-check" {
		t.Fatalf("YAML 输入: %v", err)
	}
	for name, raw := range map[string]string{
		"empty":     "",
		"oversized": strings.Repeat("a", 64<<10+1),
		"invalid":   "{not-json-or-yaml: ][",
		"array":     "[]",
	} {
		if _, _, err = ParseSpecText(raw); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("%s 输入应拒绝为 ErrInvalid: %v", name, err)
		}
	}
	// Structurally valid JSON that fails ValidateTemplate stays ErrInvalid.
	if _, _, err = ParseSpecText(`{"id":"broken"}`); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("不可部署 spec 应拒绝: %v", err)
	}
	// Exactly at the size bound the rejection must be the content, not the
	// length: a spec whose id violates the slug rule fails inside validation.
	prefix, suffix := `{"id":"BAD ID","description":"`, `"}`
	padded := prefix + strings.Repeat("a", MaxSpecTextBytes-len(prefix)-len(suffix)) + suffix
	if len(padded) != MaxSpecTextBytes {
		t.Fatalf("边界输入长度=%d", len(padded))
	}
	if _, _, err = ParseSpecText(padded); err == nil || !errors.Is(err, authorization.ErrInvalid) || !strings.Contains(err.Error(), "模板 ID") || strings.Contains(err.Error(), "1～65536") {
		t.Fatalf("边界大小应进入内容校验: %v", err)
	}
}

// Full admin CRUD closure: create (JSON+YAML), duplicate slug, non-admin
// denial, visibility filtering, optimistic locking, immutable slug, enable
// toggle, delete rules and builtin reset, plus the audit trail.
func TestCatalogCRUDClosureWithAudit(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if err := env.service.SeedBuiltins(ctx); err != nil {
		t.Fatal(err)
	}
	redisEntry, err := env.service.Get(ctx, env.admin, "redis")
	if err != nil {
		t.Fatal(err)
	}
	// Create: JSON with default sort order.
	first, err := env.service.Create(ctx, env.admin, customSpecJSON(t, "team-cache"), true, 0)
	if err != nil {
		t.Fatalf("JSON 创建: %v", err)
	}
	if first.Source != SourceCustom || !first.Enabled || first.Revision != 1 || first.SortOrder != 100 || first.Spec.ID != "team-cache" || first.SpecJSON == "" {
		t.Fatalf("创建视图不完整: %+v", first)
	}
	// Create: YAML with explicit sort order.
	second, err := env.service.Create(ctx, env.admin, customSpecYAML(t, "team-queue"), false, 5)
	if err != nil {
		t.Fatalf("YAML 创建: %v", err)
	}
	if second.Enabled || second.SortOrder != 5 {
		t.Fatalf("YAML 创建视图: %+v", second)
	}
	// Duplicate slug conflicts.
	if _, err = env.service.Create(ctx, env.admin, customSpecJSON(t, "team-cache"), true, 0); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重复 slug 应冲突: %v", err)
	}
	// Non-admin denied everywhere in the mutation surface.
	if _, err = env.service.Create(ctx, env.member, customSpecJSON(t, "member-tpl"), true, 0); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非管理员创建应拒绝: %v", err)
	}
	if _, err = env.service.Update(ctx, env.member, "team-cache", customSpecJSON(t, "team-cache"), 0, 1); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非管理员更新应拒绝: %v", err)
	}
	if _, err = env.service.SetEnabled(ctx, env.member, "team-cache", false, 1); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非管理员启停应拒绝: %v", err)
	}
	if err = env.service.Delete(ctx, env.member, "team-cache", 1); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非管理员删除应拒绝: %v", err)
	}
	if _, err = env.service.ResetBuiltin(ctx, env.member, "redis"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("非管理员重置应拒绝: %v", err)
	}
	// List: disabled entries stay hidden from members even with
	// includeDisabled; admins see everything when they ask.
	listed, err := env.service.List(ctx, env.member, "", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range listed {
		if !item.Enabled {
			t.Fatalf("非管理员列表泄露停用模板: %s", item.Slug)
		}
	}
	if len(listed) != 10 { // 9 enabled builtins + team-cache; team-queue disabled
		t.Fatalf("成员列表=%d", len(listed))
	}
	adminList, err := env.service.List(ctx, env.admin, "", true)
	if err != nil || len(adminList) != 11 {
		t.Fatalf("管理员全量列表=%d, %v", len(adminList), err)
	}
	enabledOnly, err := env.service.List(ctx, env.admin, "", false)
	if err != nil || len(enabledOnly) != 10 {
		t.Fatalf("管理员启用列表=%d, %v", len(enabledOnly), err)
	}
	// Category filter (DATABASE builtins: postgres, redis, mysql).
	database, err := env.service.List(ctx, env.member, catalog.CategoryDatabase, false)
	if err != nil || len(database) != 3 || database[0].Slug != "postgres" || database[1].Slug != "redis" || database[2].Slug != "mysql" {
		t.Fatalf("分类过滤=%d, %v", len(database), err)
	}
	if _, err = env.service.List(ctx, env.member, "NOPE", false); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("未知分类应拒绝: %v", err)
	}
	// Get hides disabled rows from members.
	if _, err = env.service.Get(ctx, env.member, "team-queue"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("成员读取停用模板应 NotFound: %v", err)
	}
	if _, err = env.service.Get(ctx, env.admin, "team-queue"); err != nil {
		t.Fatalf("管理员读取停用模板: %v", err)
	}
	// Update: optimistic revision conflicts, immutable slug.
	if _, err = env.service.Update(ctx, env.admin, "team-cache", customSpecJSON(t, "team-cache"), 20, first.Revision+5); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期 revision 应冲突: %v", err)
	}
	if _, err = env.service.Update(ctx, env.admin, "team-cache", customSpecJSON(t, "other-id"), 20, first.Revision); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("修改模板 ID 应拒绝: %v", err)
	}
	updated, err := env.service.Update(ctx, env.admin, "team-cache", customSpecYAML(t, "team-cache"), 20, first.Revision)
	if err != nil {
		t.Fatalf("更新: %v", err)
	}
	if updated.Revision != first.Revision+1 || updated.SortOrder != 20 || updated.Spec.Name != "Custom team-cache" {
		t.Fatalf("更新视图: %+v", updated)
	}
	// sortOrder <= 0 keeps the stored sort order.
	if _, err = env.service.Update(ctx, env.admin, "team-cache", customSpecJSON(t, "team-cache"), 0, updated.Revision); err != nil {
		t.Fatal(err)
	}
	kept, err := env.service.Get(ctx, env.admin, "team-cache")
	if err != nil || kept.SortOrder != 20 {
		t.Fatalf("省略 sortOrder 不应改动排序: %+v, %v", kept, err)
	}
	// expectedRevision bounds.
	if _, err = env.service.Update(ctx, env.admin, "team-cache", customSpecJSON(t, "team-cache"), 0, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("revision<1 应拒绝: %v", err)
	}
	// SetEnabled toggle bumps revision and audited both directions.
	disabled, err := env.service.SetEnabled(ctx, env.admin, "team-cache", false, kept.Revision)
	if err != nil || disabled.Enabled {
		t.Fatalf("停用: %+v, %v", disabled, err)
	}
	reEnabled, err := env.service.SetEnabled(ctx, env.admin, "team-cache", true, disabled.Revision)
	if err != nil || !reEnabled.Enabled || reEnabled.Revision != disabled.Revision+1 {
		t.Fatalf("启用: %+v, %v", reEnabled, err)
	}
	if _, err = env.service.SetEnabled(ctx, env.admin, "team-cache", false, reEnabled.Revision+1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期启停应冲突: %v", err)
	}
	// Lookup ignores the enabled flag (deployed apps keep rendering).
	if item, found, err := env.service.Lookup(ctx, "team-cache"); err != nil || !found || item.Spec.ID != "team-cache" {
		t.Fatalf("Lookup 停用模板: found=%v, %+v, %v", found, item, err)
	}
	if _, found, err := env.service.Lookup(ctx, "missing-slug"); err != nil || found {
		t.Fatalf("Lookup 未知 slug: found=%v, %v", found, err)
	}
	// Delete: builtin rejected, custom removed with the right revision.
	if err = env.service.Delete(ctx, env.admin, "redis", redisEntry.Revision); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("内置模板删除应拒绝: %v", err)
	}
	if err = env.service.Delete(ctx, env.admin, "team-queue", second.Revision+3); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期删除应冲突: %v", err)
	}
	if err = env.service.Delete(ctx, env.admin, "team-queue", second.Revision); err != nil {
		t.Fatalf("自定义删除: %v", err)
	}
	if _, err = env.service.Get(ctx, env.admin, "team-queue"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("删除后读取: %v", err)
	}
	// ResetBuiltin: restores canonical spec, display fields and enabled.
	if _, err = env.service.ResetBuiltin(ctx, env.admin, "no-such-template"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("重置未知模板: %v", err)
	}
	restored, err := env.service.ResetBuiltin(ctx, env.admin, "redis")
	if err != nil {
		t.Fatalf("重置: %v", err)
	}
	builtin, _ := catalog.BuiltinByID("redis")
	builtinJSON, _ := catalog.MarshalSpecJSON(builtin)
	if !restored.Enabled || restored.Spec.Name != builtin.Name || restored.Spec.Summary != builtin.Summary || restored.Spec.Category != builtin.Category || restored.SpecJSON != string(builtinJSON) {
		t.Fatalf("重置未恢复原始内容: %+v", restored)
	}
	if restored.Revision != redisEntry.Revision+1 {
		t.Fatalf("重置应递增 revision: %+v", restored)
	}
	// Audit closure: every mutation action recorded under catalog_template.
	counts := auditActions(t, env)
	for action, want := range map[string]int64{
		"catalog.template.create":  2,
		"catalog.template.update":  2, // team-cache twice; conflicts and denials record nothing
		"catalog.template.enable":  1,
		"catalog.template.disable": 1,
		"catalog.template.delete":  1,
		"catalog.template.reset":   1,
	} {
		if counts[action] != want {
			t.Fatalf("审计 %s=%d, want %d (counts=%+v)", action, counts[action], want, counts)
		}
	}
}

// Reads run through the authorization kernel: a stale auth version or unknown
// principal is rejected even for read-only catalog access.
func TestReadsRejectStalePrincipals(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if err := env.service.SeedBuiltins(ctx); err != nil {
		t.Fatal(err)
	}
	stale := authorization.Principal{UserID: "101", AuthVersion: 99}
	if _, err := env.service.List(ctx, stale, "", false); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("过期主体列表: %v", err)
	}
	if _, err := env.service.Get(ctx, stale, "postgres"); !errors.Is(err, authorization.ErrUnauthenticated) {
		t.Fatalf("过期主体读取: %v", err)
	}
	if _, _, err := env.service.Lookup(ctx, "postgres"); err != nil {
		t.Fatalf("Lookup 无主体也可用: %v", err)
	}
}
