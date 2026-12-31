package inventory

import (
	"context"
	"errors"
	"github.com/yumme-dev/yumme/internal/lib/netguard"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/registryclient"
)

func TestRegistryProbeProtocolOnlyAndNeverMarksVerified(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "robot" || password != "stored-secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="local-protocol-test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v2/" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "本地TLS协议测试", URL: server.URL, Username: "robot", Password: "stored-secret"})
	if err != nil {
		t.Fatal(err)
	}
	config := registryclient.Config{Netguard: registryTestPolicy(), TLSConfig: server.Client().Transport.(*http.Transport).TLSClientConfig}
	probe, err := env.service.probeRegistry(ctx, env.root, registry.ID, 1, "", config)
	if err != nil {
		t.Fatal(err)
	}
	if !probe.NetworkReachable || !probe.AuthenticationAccepted || probe.ReadVerified || probe.PushVerified || probe.WorkerPushPullVerified {
		t.Fatalf("协议探测冒充真实worker能力=%#v", probe)
	}
	stored, err := env.service.GetRegistry(ctx, env.root, registry.ID)
	if err != nil || stored.VerifiedAt != nil {
		t.Fatalf("控制面Probe不应设置verified_at=%#v,%v", stored, err)
	}
	if _, err := env.service.ProbeRegistry(ctx, env.admin, registry.ID, 1, ""); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("空间管理员probe=%v", err)
	}
	if _, err := env.service.probeRegistry(ctx, env.root, registry.ID, 2, "", config); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期Probe=%v", err)
	}
}
func TestMaterializeRegistryCredentialReadsLiveRow(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "旧仓库", URL: "https://old.example.com", Username: "old-robot", Password: "old-secret"})
	if err != nil {
		t.Fatal(err)
	}
	input := UpdateRegistryInput{Name: "新仓库", URL: "https://new.example.com", Status: "ACTIVE", ExpectedRevision: 1}
	if _, err := env.service.UpdateRegistry(ctx, env.root, registry.ID, input); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("不能把旧口令静默发往新origin=%v", err)
	}
	username, password := "new-robot", "new-secret"
	input.Username = &username
	input.Password = &password
	if _, err := env.service.UpdateRegistry(ctx, env.root, registry.ID, input); err != nil {
		t.Fatal(err)
	}
	credential, err := env.service.MaterializeRegistryCredential(env.db, registry.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer credential.Clear()
	// Credential versions are gone: the live registries row is the only
	// source, so target and credential always agree.
	if credential.URL != "https://new.example.com" || credential.Username != "new-robot" || string(credential.Password) != "new-secret" {
		t.Fatalf("实时凭据=%#v", credential)
	}
	if _, err := env.service.MaterializeRegistryCredential(env.db, "999"); !errors.Is(err, authorization.ErrNotFound) {
		t.Fatalf("不存在仓库=%v", err)
	}
	// A registry without credentials materializes an empty password.
	empty, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "匿名仓库", URL: "https://anon.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	anonymous, err := env.service.MaterializeRegistryCredential(env.db, empty.ID)
	if err != nil || anonymous.Password != nil || anonymous.Username != "" || anonymous.URL != "https://anon.example.com" {
		t.Fatalf("匿名仓库凭据=%#v,%v", anonymous, err)
	}
}
func TestDisabledClusterCannotBeReactivatedViaConfiguration(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	cluster, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "集群", WorkerID: "cluster", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UpdateCluster(ctx, env.root, cluster.ID, UpdateClusterInput{Name: cluster.Name, Capacity: 1, Status: "DISABLED", ExpectedRevision: 1}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("应由enrollment统一停用=%v", err)
	}
	if err := env.db.Model(&clusterRecord{}).Where("id = ?", cluster.ID).Update("status", "DISABLED").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := env.service.UpdateCluster(ctx, env.root, cluster.ID, UpdateClusterInput{Name: cluster.Name, Capacity: 1, Status: "ACTIVE", ExpectedRevision: 1}); !errors.Is(err, authorization.ErrInvalid) {
		t.Fatalf("普通配置复活旧证书=%v", err)
	}
}

// VerifyRegistry is the single write point for credential verification: only a
// fully successful real probe marks verified, failures close off without
// marking, and a stale revision conflicts. Build/deployment gate on the mark.
func TestVerifyRegistryMarksVerifiedOnlyAfterRealProbe(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "robot" || password != "stored-secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="verify-test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v2/yumme/runner/manifests/v1" {
			w.Header().Set("Docker-Content-Digest", "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	registry, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "验证写入测试", URL: server.URL, Username: "robot", Password: "stored-secret"})
	if err != nil {
		t.Fatal(err)
	}
	config := registryclient.Config{Netguard: registryTestPolicy(), TLSConfig: server.Client().Transport.(*http.Transport).TLSClientConfig}

	// Success path: network+auth pass (no read reference) → mark verified.
	registryView, probe, ok, err := env.service.verifyRegistry(ctx, env.root, registry.ID, 1, "", config)
	if err != nil || !ok {
		t.Fatalf("验证应成功 ok=%v err=%v probe=%#v", ok, err, probe)
	}
	if !probe.NetworkReachable || !probe.AuthenticationAccepted {
		t.Fatalf("探测结果不完整=%#v", probe)
	}
	stored, err := env.service.GetRegistry(ctx, env.root, registry.ID)
	if err != nil || stored.VerifiedAt == nil {
		t.Fatalf("验证成功必须标记 verified_at=%#v,%v", stored, err)
	}

	// Fail closed: auth rejected (wrong password) → no marking.
	if _, err := env.service.CreateRegistry(ctx, env.root, RegistryInput{Name: "错误凭据", URL: server.URL, Username: "robot", Password: "wrong"}); err != nil {
		t.Fatal(err)
	}
	bad, _ := env.service.ListRegistries(ctx, env.root, 10, "")
	var badID string
	for _, r := range bad.Items {
		if r.Name == "错误凭据" {
			badID = r.ID
		}
	}
	_, _, ok2, err := env.service.verifyRegistry(ctx, env.root, badID, 1, "", config)
	if err != nil {
		t.Fatal(err)
	}
	if ok2 {
		t.Fatal("认证失败时 ok 必须为 false")
	}
	storedBad, err := env.service.GetRegistry(ctx, env.root, badID)
	if err != nil || storedBad.VerifiedAt != nil {
		t.Fatalf("认证失败不得标记 verified_at=%#v,%v", storedBad, err)
	}

	// Fail closed: read reference given but manifest missing → ok=false, and
	// the existing verified mark must stay untouched.
	fullRef := strings.TrimPrefix(server.URL, "https://") + "/yumme/runner:missing"
	_, _, okRef, err := env.service.verifyRegistry(ctx, env.root, registry.ID, 1, fullRef, config)
	if err != nil {
		t.Fatal(err)
	}
	if okRef {
		t.Fatal("引用读取失败时 ok 必须为 false")
	}
	storedAfterRef, err := env.service.GetRegistry(ctx, env.root, registry.ID)
	if err != nil || storedAfterRef.VerifiedAt == nil || !storedAfterRef.VerifiedAt.Equal(*stored.VerifiedAt) {
		t.Fatalf("失败的重复验证不得改动 verified_at: 之前=%v 之后=%v,%v", stored.VerifiedAt, storedAfterRef.VerifiedAt, err)
	}

	// Revision conflict: stale expectedRevision → rejected.
	if _, _, _, err := env.service.verifyRegistry(ctx, env.root, registry.ID, 2, "", config); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("过期expectedRevision必须冲突: %v", err)
	}
	_ = registryView
}

func registryTestPolicy() *netguard.Policy {
	return netguard.NewPolicy(&netguard.Config{Allowlists: map[netguard.Purpose]netguard.Allowlist{netguard.PurposeRegistry: {PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("::1/128")}}}})
}
