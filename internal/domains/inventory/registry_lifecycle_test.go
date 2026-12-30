package inventory

import (
	"context"
	"errors"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"gorm.io/gorm"
)

func mustExec(t *testing.T, db *gorm.DB, sql string, args ...any) {
	t.Helper()
	if err := db.Exec(sql, args...).Error; err != nil {
		t.Fatal(err)
	}
}

// TestRegistryProviderAndCacheModeValidation covers provider/cache-mode
// defaults on create, the allowed value sets, and provider immutability on
// update (empty cache mode keeps the stored value).
func TestRegistryProviderAndCacheModeValidation(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	custom, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "自定义", URL: "https://r1.example.com", RepositoryPrefix: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if custom.Provider != "CUSTOM" || custom.IsBuiltin || custom.CacheMode != "off" {
		t.Fatalf("省略字段默认值错误=%#v", custom)
	}
	builtin, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "内置", URL: "https://r2.example.com", RepositoryPrefix: "b", Provider: "BUILTIN"})
	if err != nil {
		t.Fatal(err)
	}
	if builtin.Provider != "BUILTIN" || !builtin.IsBuiltin || builtin.CacheMode != "off" {
		t.Fatalf("BUILTIN 未固化 is_builtin=%#v", builtin)
	}
	hub, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "DockerHub", URL: "https://r3.example.com", RepositoryPrefix: "c", Provider: "DOCKER_HUB", CacheMode: "max"})
	if err != nil {
		t.Fatal(err)
	}
	if hub.Provider != "DOCKER_HUB" || hub.IsBuiltin || hub.CacheMode != "max" {
		t.Fatalf("显式字段未保存=%#v", hub)
	}
	for _, provider := range []string{"NPM", "builtin", "docker_hub"} {
		if _, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "错误", URL: "https://bad.example.com", RepositoryPrefix: "x", Provider: provider}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("非法仓库类型 %q = %v", provider, err)
		}
	}
	for _, mode := range []string{"MIN", "full", "registry"} {
		if _, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "错误", URL: "https://bad.example.com", RepositoryPrefix: "x", CacheMode: mode}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("非法缓存模式 %q = %v", mode, err)
		}
	}

	// Provider 身份在更新时不可变；缓存模式空值保留、非空值合法才更新。
	if _, err := env.service.UpdateRegistry(ctx, env.root, hub.ID, UpdateRegistryInput{Name: "hub", URL: hub.URL, RepositoryPrefix: hub.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 1, Provider: "GHCR"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("修改仓库类型=%v", err)
	}
	if _, err := env.service.UpdateRegistry(ctx, env.root, builtin.ID, UpdateRegistryInput{Name: "内置", URL: builtin.URL, RepositoryPrefix: builtin.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 1, Provider: "CUSTOM"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("BUILTIN 改为 CUSTOM=%v", err)
	}
	updated, err := env.service.UpdateRegistry(ctx, env.root, hub.ID, UpdateRegistryInput{Name: "hub", URL: hub.URL, RepositoryPrefix: hub.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 1, Provider: "DOCKER_HUB", CacheMode: "min"})
	if err != nil || updated.CacheMode != "min" || updated.Provider != "DOCKER_HUB" || updated.IsBuiltin {
		t.Fatalf("同类型更新+缓存模式=%#v,%v", updated, err)
	}
	kept, err := env.service.UpdateRegistry(ctx, env.root, hub.ID, UpdateRegistryInput{Name: "hub", URL: hub.URL, RepositoryPrefix: hub.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 2, CacheMode: ""})
	if err != nil || kept.CacheMode != "min" {
		t.Fatalf("空缓存模式应保留旧值=%#v,%v", kept, err)
	}
	if _, err := env.service.UpdateRegistry(ctx, env.root, hub.ID, UpdateRegistryInput{Name: "hub", URL: hub.URL, RepositoryPrefix: hub.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 3, CacheMode: "OFF"}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("更新非法缓存模式=%v", err)
	}
	// builtin 更新不允许翻转 is_builtin：保持 true。
	builtinKept, err := env.service.UpdateRegistry(ctx, env.root, builtin.ID, UpdateRegistryInput{Name: "内置改名", URL: builtin.URL, RepositoryPrefix: builtin.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 1})
	if err != nil || !builtinKept.IsBuiltin || builtinKept.Provider != "BUILTIN" {
		t.Fatalf("is_builtin 不应被更新改变=%#v,%v", builtinKept, err)
	}
}

// TestDeleteRegistryLifecycle covers the full delete guard: unused succeeds
// and is audited, builtin refuses, each dependent class (environments,
// builds, application_releases) refuses with ErrConflict, stale revision
// conflicts, and workspace admins are denied.
func TestDeleteRegistryLifecycle(t *testing.T) {
	env := setup(t)
	ctx := context.Background()

	// Unused standalone registry deletes cleanly and writes the audit event.
	free, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "空闲", URL: "https://free.example.com", RepositoryPrefix: "f"})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.service.DeleteRegistry(ctx, env.root, free.ID, free.Revision); err != nil {
		t.Fatalf("未引用仓库删除=%v", err)
	}
	var count int64
	if err := env.db.Table("registries").Where("id = ?", free.ID).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("删除后行仍存在")
	}
	if !auditActions(env, free.ID)["instance.registry.delete"] {
		t.Fatal("缺少 instance.registry.delete 审计事件")
	}

	_, registry, _ := configure(t, env)

	// The builtin registry refuses deletion.
	builtin, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "内置", URL: "https://builtin.example.com", RepositoryPrefix: "m", Provider: "BUILTIN"})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.service.DeleteRegistry(ctx, env.root, builtin.ID, builtin.Revision); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("内置仓库删除应拒绝=%v", err)
	}

	// Environments referencing the registry refuse deletion.
	if err := env.service.DeleteRegistry(ctx, env.root, registry.ID, registry.Revision); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("环境引用仓库删除应拒绝=%v", err)
	}

	// Historical builds referencing the registry refuse deletion. The build
	// row is inserted directly: the inventory test package cannot import the
	// build domain (import cycle).
	mustExec(t, env.db, `INSERT INTO builds(workspace_id,application_id,actor_id,actor_auth_version,config_revision,config_snapshot,policy_revision,registry_id,repository,platform,deadline_at,source_type,git_repo_url) VALUES (201,301,102,1,0,'{}',1,?,'tenant/app','linux/amd64',NOW()+INTERVAL '1 hour','GIT','https://git.example.com/x.git')`, registry.ID)
	if err := env.service.DeleteRegistry(ctx, env.root, registry.ID, registry.Revision); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("构建记录引用仓库删除应拒绝=%v", err)
	}

	// Application releases referencing the registry refuse deletion.
	// application_releases only checks environment_id > 0 (no FK), so the
	// seeded default environment row id is reused for the release snapshot.
	mustExec(t, env.db, `INSERT INTO application_releases(workspace_id,application_id,environment_id,deployment_id,runtime_config_revision,registry_id,platform,placement_snapshot,domains,source,image_ref) VALUES (201,301,1,1,1,?,'linux/amd64','{}','[]','DEPLOY','example.com/app:v1')`, registry.ID)
	if err := env.service.DeleteRegistry(ctx, env.root, registry.ID, registry.Revision); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("历史发布引用仓库删除应拒绝=%v", err)
	}

	// Stale optimistic-lock revision refuses; workspace admins are denied;
	// non-positive revisions are invalid.
	if err := env.service.DeleteRegistry(ctx, env.root, registry.ID, registry.Revision+100); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期修订删除=%v", err)
	}
	if err := env.service.DeleteRegistry(ctx, env.root, registry.ID, 0); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("修订<1=%v", err)
	}
	// 非数字或空 id 必须在开事务前按输入校验拒绝：PostgreSQL 会把非法 id
	// 转成 22P02（bigint 语法错误）变成 500，这里统一映射为 ErrInvalid。
	for _, badID := range []string{"", "abc", "0", "12.5", "99999999999999999999999"} {
		if err := env.service.DeleteRegistry(ctx, env.root, badID, registry.Revision); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("非法 id %q 应拒绝为 ErrInvalid，实际=%v", badID, err)
		}
	}
	if err := env.service.DeleteRegistry(ctx, env.admin, registry.ID, registry.Revision); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员删除仓库=%v", err)
	}
}

// TestDeleteEnvironmentRefusesSharedVariableReference proves a non-default
// environment still referenced by a shared_variables override refuses to
// delete with ErrConflict, and deletes cleanly once the override is gone.
func TestDeleteEnvironmentRefusesSharedVariableReference(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, registry, _ := configure(t, env)
	staging, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug: "staging", Name: "预发环境", ClusterIDs: []string{cluster.ID}, DefaultClusterID: cluster.ID,
		BuildClusterID: cluster.ID, RegistryID: registry.ID, RepositoryPrefix: "staging",
		ResourceDefault: Resources{CPUMillis: 250, MemoryMiB: 256}, ResourceLimits: Resources{CPUMillis: 1000, MemoryMiB: 1024},
	})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, env.db, `INSERT INTO shared_variables(scope_type,scope_id,environment_id,name,sensitive,plain_value,consumer_scope_mode) VALUES ('WORKSPACE',201,?,'API_KEY',false,'v','ALL')`, staging.ID)
	if err := env.service.DeleteEnvironment(ctx, env.root, staging.ID); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("共享变量引用环境删除应拒绝=%v", err)
	}
	mustExec(t, env.db, `DELETE FROM shared_variables WHERE environment_id = ?`, staging.ID)
	if err := env.service.DeleteEnvironment(ctx, env.root, staging.ID); err != nil {
		t.Fatalf("解除引用后删除环境=%v", err)
	}
}
