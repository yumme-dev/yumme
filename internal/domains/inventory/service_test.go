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
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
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
	for _, value := range []any{&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}, &model.User{ID: "102", Username: "admin", PasswordHash: "hash"}, &model.User{ID: "103", Username: "viewer", PasswordHash: "hash"}, &model.Workspace{ID: "201", Name: "空间", Slug: "space"}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "102", Role: "admin"}, &model.WorkspaceMember{WorkspaceID: "201", UserID: "103", Role: "member"}, &model.Application{ID: "301", WorkspaceID: "201", Name: "gateway"}, &model.Application{ID: "302", WorkspaceID: "201", Name: "worker"}, &model.ApplicationMember{WorkspaceID: "201", ApplicationID: "301", UserID: "103", Role: "viewer"}} {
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
func configure(t *testing.T, env testEnvironment) (ClusterView, RegistryView, EnvironmentView) {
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
	defaultEnv, err := env.service.CreateEnvironment(ctx, env.root, CreateEnvironmentInput{
		Slug:             "prod",
		Name:             "生产环境",
		ClusterIDs:       []string{cluster.ID},
		DefaultClusterID: cluster.ID,
		BuildClusterID:   cluster.ID,
		RegistryID:       registry.ID,
		RepositoryPrefix: "apps",
		BaseDomain:       "Apps.Example.COM.",
		ResourceDefault:  Resources{CPUMillis: 500, MemoryMiB: 512},
		ResourceLimits:   Resources{CPUMillis: 2000, MemoryMiB: 2048},
		IsDefault:        true,
	})
	if err != nil {
		t.Fatal(err)
	}
	testkit.SeedDeployments(t, env.db)
	return cluster, registry, defaultEnv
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
	if _, err := env.service.GetSetting(ctx, env.admin); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员读取运行时设置=%v", err)
	}
	token := model.AccessToken{ID: "501", UserID: "101", Name: "管理员凭证", TokenHash: strings.Repeat("ab", 32), AuthVersion: 1, Scopes: authscope.AllBusinessScopes(), ExpiresAt: time.Now().Add(time.Hour)}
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
	if summary.ImageRepository != "registry.example.com/tenant/apps/301" || summary.DefaultDomain != "" {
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

func TestClusterHasActiveCertificate(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "cert-cluster", WorkerID: "worker-cert", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	got, err := env.service.GetCluster(ctx, env.root, cluster.ID)
	if err != nil || got.HasActiveCertificate || got.HasUnrevokedCertificate {
		t.Fatalf("expected no cert before enrollment, got %+v err=%v", got, err)
	}
	// Valid unrevoked certificate.
	if err := env.db.Exec("INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES (901,'a901',?,?,?,NOW()-INTERVAL '1 minute',NOW()+INTERVAL '1 day')", cluster.ID, cluster.WorkerID, strings.Repeat("a", 64)).Error; err != nil {
		t.Fatal(err)
	}
	got, err = env.service.GetCluster(ctx, env.root, cluster.ID)
	if err != nil || !got.HasActiveCertificate || !got.HasUnrevokedCertificate || got.CertificateExpired || got.CertificateNotYetValid {
		t.Fatalf("expected valid cert on GetCluster, got %+v err=%v", got, err)
	}
	page, err := env.service.ListClusters(ctx, env.root, 20, "")
	if err != nil || len(page.Clusters) != 1 || !page.Clusters[0].HasActiveCertificate || !page.Clusters[0].HasUnrevokedCertificate {
		t.Fatalf("expected valid cert on ListClusters, got %+v err=%v", page, err)
	}
	// UpdateCluster must project the exact same certificate flags as Get/List.
	updated, err := env.service.UpdateCluster(ctx, env.root, cluster.ID, UpdateClusterInput{
		Name: "cert-cluster-renamed", Status: "ACTIVE", Capacity: 2, ExpectedRevision: got.Revision,
	})
	if err != nil || !updated.HasActiveCertificate || !updated.HasUnrevokedCertificate {
		t.Fatalf("expected valid cert on UpdateCluster, got %+v err=%v", updated, err)
	}
	// Expired unrevoked certificate blocks re-enrollment without claiming valid.
	if err := env.db.Exec("UPDATE worker_certificates SET not_before=NOW()-INTERVAL '2 day', not_after=NOW()-INTERVAL '1 minute' WHERE serial='a901'").Error; err != nil {
		t.Fatal(err)
	}
	got, err = env.service.GetCluster(ctx, env.root, cluster.ID)
	if err != nil || got.HasActiveCertificate || !got.HasUnrevokedCertificate || !got.CertificateExpired {
		t.Fatalf("expected expired unrevoked cert flags, got %+v err=%v", got, err)
	}
	// Not-yet-valid unrevoked certificate.
	if err := env.db.Exec("UPDATE worker_certificates SET not_before=NOW()+INTERVAL '1 hour', not_after=NOW()+INTERVAL '2 day' WHERE serial='a901'").Error; err != nil {
		t.Fatal(err)
	}
	got, err = env.service.GetCluster(ctx, env.root, cluster.ID)
	if err != nil || got.HasActiveCertificate || !got.HasUnrevokedCertificate || !got.CertificateNotYetValid {
		t.Fatalf("expected not-yet-valid unrevoked cert flags, got %+v err=%v", got, err)
	}
	// Revoking clears all blocking/validity flags.
	if err := env.db.Exec("UPDATE worker_certificates SET revoked_at=NOW() WHERE serial='a901'").Error; err != nil {
		t.Fatal(err)
	}
	got, err = env.service.GetCluster(ctx, env.root, cluster.ID)
	if err != nil || got.HasActiveCertificate || got.HasUnrevokedCertificate || got.CertificateExpired || got.CertificateNotYetValid {
		t.Fatalf("expected revoked cert to clear all cert flags, got %+v err=%v", got, err)
	}
}

func TestClusterCertificateBoundaryClock(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "clock-cluster", WorkerID: "worker-clock", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	notBefore := time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC)
	notAfter := notBefore.Add(24 * time.Hour)
	if err := env.db.Exec("INSERT INTO worker_certificates(id,serial,cluster_id,worker_id,certificate_sha256,not_before,not_after) VALUES (902,'a902',?,?,?,?,?)",
		cluster.ID, cluster.WorkerID, strings.Repeat("b", 64), notBefore, notAfter).Error; err != nil {
		t.Fatal(err)
	}
	// Just before not_before -> not yet valid.
	states, err := enrollment.ClusterCertificateStates(env.db, []string{cluster.ID}, notBefore.Add(-time.Nanosecond))
	if err != nil {
		t.Fatal(err)
	}
	if st := states[cluster.ID]; !st.HasUnrevoked || st.HasValid || st.Expired || !st.NotYetValid {
		t.Fatalf("before not_before: got %+v", st)
	}
	// Exactly at not_before -> valid (closed left bound).
	states, err = enrollment.ClusterCertificateStates(env.db, []string{cluster.ID}, notBefore)
	if err != nil {
		t.Fatal(err)
	}
	if st := states[cluster.ID]; !st.HasUnrevoked || !st.HasValid || st.Expired || st.NotYetValid {
		t.Fatalf("at not_before: got %+v", st)
	}
	// Exactly at not_after -> expired (open right bound).
	states, err = enrollment.ClusterCertificateStates(env.db, []string{cluster.ID}, notAfter)
	if err != nil {
		t.Fatal(err)
	}
	if st := states[cluster.ID]; !st.HasUnrevoked || st.HasValid || !st.Expired || st.NotYetValid {
		t.Fatalf("at not_after: got %+v", st)
	}
	// After revocation, no flags remain set even inside [not_before, not_after).
	if err := env.db.Exec("UPDATE worker_certificates SET revoked_at=? WHERE serial='a902'", notBefore.Add(time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	states, err = enrollment.ClusterCertificateStates(env.db, []string{cluster.ID}, notBefore.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if st := states[cluster.ID]; st.HasUnrevoked || st.HasValid || st.Expired || st.NotYetValid {
		t.Fatalf("after revoke: got %+v", st)
	}
}
