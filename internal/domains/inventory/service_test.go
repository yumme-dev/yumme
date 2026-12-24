package inventory

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"gorm.io/gorm"
)

type testEnvironment struct {
	db                  *gorm.DB
	service             *Service
	box                 *security.SecretBox
	root, admin, viewer authorization.Principal
}

func setup(t *testing.T) testEnvironment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, value := range []any{&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}, &model.User{ID: "102", Username: "admin", PasswordHash: "hash"}, &model.User{ID: "103", Username: "viewer", PasswordHash: "hash"}, &model.Workspace{ID: "201", Name: "空间", Slug: "space"}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: "admin"}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: "member"}, &model.Application{ID: "301", WorkspaceID: "201", Name: "gateway", AddressSuffix: "k7m2x9"}, &model.Application{ID: "302", WorkspaceID: "201", Name: "worker", AddressSuffix: "a1b2c3"}, &model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "103", Role: "viewer"}} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	box, err := security.NewSecretBox(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{19}, 32)))
	if err != nil {
		t.Fatal(err)
	}
	return testEnvironment{db: db, service: NewService(db, access, box), box: box, root: authorization.Principal{UserID: "101", AuthVersion: 1}, admin: authorization.Principal{UserID: "102", AuthVersion: 1}, viewer: authorization.Principal{UserID: "103", AuthVersion: 1}}
}
func configure(t *testing.T, env testEnvironment) (ClusterView, RegistryView, PolicyView) {
	t.Helper()
	ctx := context.Background()
	cluster, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "执行集群", WorkerID: "worker-1", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "输出仓库", URL: "https://registry.example.com", RepositoryPrefix: "tenant", Username: "robot", Password: "secret-password"})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := env.service.SavePolicy(ctx, env.root, PolicyInput{BuildClusterID: cluster.ID, RuntimeClusterID: cluster.ID, RegistryID: registry.ID, RepositoryPrefix: "apps", BaseDomain: "Apps.Example.COM.", ResourceDefault: Resources{CPUMillis: 500, MemoryMiB: 512}, ResourceLimits: Resources{CPUMillis: 2000, MemoryMiB: 2048}})
	if err != nil {
		t.Fatal(err)
	}
	return cluster, registry, policy
}

// Only tests write the mTLS-authenticated worker's self-reported readiness
// facts directly; the public management API has no entry for these fields.
func qualify(t *testing.T, env testEnvironment, cluster ClusterView, registry RegistryView) {
	t.Helper()
	now := time.Now().UTC()
	if err := env.db.Model(&clusterRecord{}).Where("id = ?", cluster.ID).Updates(map[string]any{"cluster_uid": "kubernetes-cluster-uid", "os": "linux", "arch": "amd64", "connected_at": now, "last_seen": now, "build_ready": true, "runtime_ready": true, "ingress_ready": true, "metrics_ready": true, "readiness_reason": "worker已上报能力就绪"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Model(&registryRecord{}).Where("id = ?", registry.ID).Updates(map[string]any{"verified_at": now, "verified_revision": registry.Revision}).Error; err != nil {
		t.Fatal(err)
	}
}

func auditActions(env testEnvironment, objectID string) map[string]bool {
	var events []model.AuditEvent
	if err := env.db.Where("object_id = ?", objectID).Find(&events).Error; err != nil {
		return nil
	}
	result := map[string]bool{}
	for _, event := range events {
		result[event.Action] = true
	}
	return result
}

func TestInstanceManagementRejectsWorkspaceAdminAndAllowsPAT(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if _, err := env.service.CreateCluster(ctx, env.admin, ClusterInput{Name: "集群", WorkerID: "cluster", Capacity: 1}); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员修改实例=%v", err)
	}
	if _, err := env.service.GetSetting(ctx, env.admin, model.SettingGroupGeneral); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员读取运行时设置=%v", err)
	}
	token := model.AccessToken{ID: "501", UserID: "101", Name: "管理员凭证", TokenHash: strings.Repeat("ab", 32), AuthVersion: 1, ExpiresAt: time.Now().Add(time.Hour)}
	if err := env.db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	bearer := authorization.Principal{UserID: "101", AuthVersion: 1, TokenID: "501"}
	if _, err := env.service.ListClusters(ctx, bearer, 20, ""); err != nil {
		t.Fatalf("全局管理员 PAT 列出集群失败=%v", err)
	}
	if _, err := env.service.ListClusters(ctx, env.admin, 20, ""); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员列出集群=%v", err)
	}
}

func TestClusterConfigChangeClearsReportedReadiness(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, registry, _ := configure(t, env)
	if cluster.BuildReady || cluster.RuntimeReady || cluster.LastSeen != nil || cluster.ClusterUID != "" {
		t.Fatalf("登记不能伪造就绪=%#v", cluster)
	}
	if _, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "重复", WorkerID: cluster.WorkerID, Capacity: 1}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("重复worker=%v", err)
	}
	if _, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "错误", WorkerID: "invalid/worker", Capacity: 0}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatal(err)
	}
	qualify(t, env, cluster, registry)
	updated, err := env.service.UpdateCluster(ctx, env.root, cluster.ID, UpdateClusterInput{Name: "更名", Status: "DRAINING", Capacity: 2, ExpectedRevision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Revision != 2 || updated.BuildReady || updated.RuntimeReady || updated.Status != "DRAINING" {
		t.Fatalf("变更未清空上报就绪事实=%#v", updated)
	}
	if _, err := env.service.UpdateCluster(ctx, env.root, cluster.ID, UpdateClusterInput{Name: "过期", Status: "ACTIVE", Capacity: 1, ExpectedRevision: 1}); !errors.Is(err, authorization.ErrConflict) {
		t.Fatal(err)
	}
}

func TestRegistryCredentialsAreEncryptedAndNeverReturned(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	_, registry, _ := configure(t, env)
	for _, address := range []string{"http://registry.example.com", "https://user:password@registry.example.com", "https://registry.example.com/v2/", "https://registry.example.com?secret=1"} {
		if _, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "错误", URL: address}); !errors.Is(err, authorization.ErrInvalid) {
			t.Fatalf("非法registry URL %q = %v", address, err)
		}
	}
	var stored registryRecord
	if err := env.db.First(&stored, "id = ?", registry.ID).Error; err != nil {
		t.Fatal(err)
	}
	if bytes.Contains([]byte(stored.EncryptedPassword), []byte("secret-password")) {
		t.Fatal("数据库包含明文")
	}
	plaintext, err := env.box.DecryptField(stored.EncryptedPassword, registryCredentialIdentity(stored.ID))
	if err != nil || string(plaintext) != "secret-password" {
		t.Fatalf("密文=%q,%v", plaintext, err)
	}
	// Ciphertext is bound to the registry identity: another row's identity
	// must fail authentication.
	if _, err := env.box.DecryptField(stored.EncryptedPassword, "registry/999/password"); err == nil {
		t.Fatal("跨行密文应认证失败")
	}
	data, err := json.Marshal(registry)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "password") || strings.Contains(string(data), "robot") || strings.Contains(string(data), "encrypted") {
		t.Fatalf("DTO泄漏凭据=%s", data)
	}
	username, password := "robot-v2", "second-password"
	updated, err := env.service.UpdateRegistry(ctx, env.root, registry.ID, UpdateRegistryInput{Name: "输出", URL: registry.URL, RepositoryPrefix: registry.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 1, Username: &username, Password: &password})
	if err != nil || updated.VerifiedAt != nil {
		t.Fatalf("%#v,%v", updated, err)
	}
	var replaced registryRecord
	if err := env.db.First(&replaced, "id = ?", registry.ID).Error; err != nil {
		t.Fatal(err)
	}
	if replaced.EncryptedPassword == stored.EncryptedPassword {
		t.Fatal("替换凭据未更新密文")
	}
	if plaintext, err := env.box.DecryptField(replaced.EncryptedPassword, registryCredentialIdentity(replaced.ID)); err != nil || string(plaintext) != "second-password" {
		t.Fatalf("新密文=%q,%v", plaintext, err)
	}
	unchanged, err := env.service.UpdateRegistry(ctx, env.root, registry.ID, UpdateRegistryInput{Name: "只改名", URL: registry.URL, RepositoryPrefix: registry.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 2})
	if err != nil {
		t.Fatalf("省略替换应保留旧值=%#v,%v", unchanged, err)
	}
	var kept registryRecord
	if err := env.db.First(&kept, "id = ?", registry.ID).Error; err != nil || kept.EncryptedPassword != replaced.EncryptedPassword {
		t.Fatalf("省略替换改变了密文=%v,%v", kept.EncryptedPassword, err)
	}
	var audits []model.AuditEvent
	if err := env.db.Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	auditJSON, _ := json.Marshal(audits)
	if strings.Contains(string(auditJSON), "secret-password") || strings.Contains(string(auditJSON), "second-password") {
		t.Fatal("审计泄漏凭据")
	}
}

func TestExecutionPolicyLivesInInstanceSettingsWithOptimisticRevision(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if _, _, err := LoadExecutionPolicy(env.db); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("未配置策略应返回ErrNotFound=%v", err)
	}
	cluster, registry, first := configure(t, env)
	if first.Revision != 1 || first.BaseDomain != "apps.example.com" || first.AutoRecoveryEnabled {
		t.Fatal(first)
	}
	var row model.InstanceSetting
	if err := env.db.First(&row, "group_key = ?", model.SettingGroupExecutionPolicy).Error; err != nil {
		t.Fatal(err)
	}
	if row.Revision != 1 {
		t.Fatalf("策略行版本=%d", row.Revision)
	}
	spec, revision, err := LoadExecutionPolicy(env.db)
	if err != nil || revision != 1 || spec.BuildClusterID != cluster.ID || spec.RegistryID != registry.ID || spec.BaseDomain != "apps.example.com" || spec.ResourceDefault.CPUMillis != 500 {
		t.Fatalf("LoadExecutionPolicy=%#v,%d,%v", spec, revision, err)
	}
	input := PolicyInput{BuildClusterID: cluster.ID, RuntimeClusterID: cluster.ID, RegistryID: registry.ID, RepositoryPrefix: "new", BaseDomain: "apps.example.com", ResourceDefault: Resources{CPUMillis: 500, MemoryMiB: 512}, ResourceLimits: Resources{CPUMillis: 1000, MemoryMiB: 1024}, AutoRecoveryEnabled: true, ExpectedRevision: 1}
	if _, err := env.service.SavePolicy(ctx, env.admin, input); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间修改策略=%v", err)
	}
	if _, err := env.service.SavePolicy(ctx, env.root, PolicyInput{BuildClusterID: "999", RuntimeClusterID: cluster.ID, RegistryID: registry.ID, ExpectedRevision: 1, ResourceDefault: Resources{CPUMillis: 1, MemoryMiB: 1}, ResourceLimits: Resources{CPUMillis: 2, MemoryMiB: 2}}); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("不存在集群=%v", err)
	}
	second, err := env.service.SavePolicy(ctx, env.root, input)
	if err != nil || second.Revision != 2 || !second.AutoRecoveryEnabled {
		t.Fatalf("新策略=%#v,%v", second, err)
	}
	if _, err := env.service.SavePolicy(ctx, env.root, input); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("策略CAS=%v", err)
	}
	// Only the latest policy is retained: stale readers must conflict.
	if _, err := env.service.GetPolicy(ctx, env.root, 1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("历史版本读取=%v", err)
	}
	current, err := env.service.GetPolicy(ctx, env.root, 0)
	if err != nil || current.Revision != 2 || current.RepositoryPrefix != "new" || current.UpdatedAt.Before(current.CreatedAt) {
		t.Fatalf("当前策略=%#v,%v", current, err)
	}
	actions := auditActions(env, model.SettingGroupExecutionPolicy)
	if !actions["instance.policy.save"] {
		t.Fatalf("缺少策略审计=%v", actions)
	}
}

func TestResolveRequiresRealReadinessAndPreservesImmutableApplicationIdentity(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, registry, policy := configure(t, env)
	summary, err := env.service.ResolveBuild(ctx, env.viewer, "201", "301", policy.Revision)
	if !errors.Is(err, ErrNotReady) || summary.Ready {
		t.Fatalf("未就绪集群不能构建=%#v,%v", summary, err)
	}
	qualify(t, env, cluster, registry)
	summary, err = env.service.ResolveBuild(ctx, env.viewer, "201", "301", policy.Revision)
	if err != nil || !summary.Ready || summary.Platform != "linux/amd64" {
		t.Fatalf("构建摘要=%#v,%v", summary, err)
	}
	if summary.ImageRepository != "registry.example.com/tenant/apps/301" || summary.DefaultDomain != "gateway-k7m2x9.apps.example.com" {
		t.Fatalf("系统身份=%#v", summary)
	}
	// Workspace allocations are gone: the policy limits pass through unclamped.
	if summary.ResourceLimits.CPUMillis != 2000 || summary.ResourceLimits.MemoryMiB != 2048 || summary.ResourceDefault.CPUMillis != 500 {
		t.Fatalf("策略资源未透传=%#v", summary)
	}
	if err := env.db.Model(&model.Application{}).Where("id = ?", "301").Update("name", "renamed").Error; err != nil {
		t.Fatal(err)
	}
	renamed, err := env.service.ResolveBuild(ctx, env.viewer, "201", "301", policy.Revision)
	if err != nil || renamed.ImageRepository != summary.ImageRepository {
		t.Fatalf("更名改变repository=%#v,%v", renamed, err)
	}
	if _, err := env.service.ResolveBuild(ctx, env.viewer, "201", "302", policy.Revision); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("越权解析=%v", err)
	}
	other, err := env.service.ResolveBuild(ctx, env.root, "201", "302", policy.Revision)
	if err != nil || other.ImageRepository == summary.ImageRepository {
		t.Fatalf("应用共用repository=%#v,%v", other, err)
	}
	if _, err := env.service.ResolveRuntime(ctx, env.viewer, "201", "301", policy.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.ResolveBuild(ctx, env.viewer, "201", "301", policy.Revision+1); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("预览策略过期=%v", err)
	}
	if err := env.db.Model(&clusterRecord{}).Where("id = ?", cluster.ID).Update("last_seen", time.Now().Add(-5*time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.ResolveRuntime(ctx, env.viewer, "201", "301", policy.Revision); !errors.Is(err, ErrNotReady) {
		t.Fatalf("过期在线=%v", err)
	}
}

func TestCredentialUpdateRevokesVerificationAndAuditFailureRollsBack(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, registry, policy := configure(t, env)
	qualify(t, env, cluster, registry)
	if err := env.db.Exec(`ALTER TABLE audit_events ADD CONSTRAINT test_reject_registry_update CHECK (action <> 'instance.registry.update')`).Error; err != nil {
		t.Fatal(err)
	}
	username, password := "new", "password"
	input := UpdateRegistryInput{Name: registry.Name, URL: registry.URL, RepositoryPrefix: registry.RepositoryPrefix, Status: "ACTIVE", ExpectedRevision: 1, Username: &username, Password: &password}
	if _, err := env.service.UpdateRegistry(ctx, env.root, registry.ID, input); err == nil {
		t.Fatal("审计失败应回滚")
	}
	var stored registryRecord
	if err := env.db.First(&stored, "id = ?", registry.ID).Error; err != nil || stored.Revision != 1 || stored.Username != "robot" {
		t.Fatalf("凭据替换未回滚=%#v,%v", stored, err)
	}
	if err := env.db.Exec(`ALTER TABLE audit_events DROP CONSTRAINT test_reject_registry_update`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UpdateRegistry(ctx, env.root, registry.ID, input); err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.ResolveBuild(ctx, env.root, "201", "301", policy.Revision); !errors.Is(err, ErrNotReady) {
		t.Fatalf("旧验证不能覆盖新口令=%v", err)
	}
}

func TestUnconfiguredPolicyResolvesAsNotReady(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	if _, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群", WorkerID: "worker-1", Capacity: 1}); err != nil {
		t.Fatal(err)
	}
	summary, err := env.service.ResolveBuild(ctx, env.root, "201", "301", 0)
	if !errors.Is(err, ErrNotReady) || summary.Ready || summary.Reason == "" {
		t.Fatalf("未配置策略=%#v,%v", summary, err)
	}
	base, err := env.service.CurrentBaseDomain(ctx)
	if err != nil || base != "" {
		t.Fatalf("未配置根域名=%q,%v", base, err)
	}
}

// TestResolvePlatformFollowsClusterArch proves multi-arch resolution: an arm64
// cluster resolves Ready with Platform linux/arm64 (no hardcoded amd64),
// while an unsupported architecture is rejected as ErrNotReady.
func TestResolvePlatformFollowsClusterArch(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, registry, policy := configure(t, env)
	qualify(t, env, cluster, registry)
	// Re-report the cluster identity as arm64 and keep every readiness fact.
	if err := env.db.Model(&clusterRecord{}).Where("id = ?", cluster.ID).Update("arch", "arm64").Error; err != nil {
		t.Fatal(err)
	}
	summary, err := env.service.ResolveRuntime(ctx, env.viewer, "201", "301", policy.Revision)
	if err != nil || !summary.Ready || summary.Platform != "linux/arm64" {
		t.Fatalf("arm64集群应就绪且解析为linux/arm64=%#v,%v", summary, err)
	}
	buildSummary, err := env.service.ResolveBuild(ctx, env.viewer, "201", "301", policy.Revision)
	if err != nil || !buildSummary.Ready || buildSummary.Platform != "linux/arm64" {
		t.Fatalf("arm64构建解析=%#v,%v", buildSummary, err)
	}
	// An architecture outside the supported set fails the identity check.
	if err := env.db.Model(&clusterRecord{}).Where("id = ?", cluster.ID).Update("arch", "386").Error; err != nil {
		t.Fatal(err)
	}
	summary, err = env.service.ResolveBuild(ctx, env.viewer, "201", "301", policy.Revision)
	if !errors.Is(err, ErrNotReady) || summary.Ready || summary.Platform != "" {
		t.Fatalf("不受支持的架构应拒绝=%#v,%v", summary, err)
	}
}
