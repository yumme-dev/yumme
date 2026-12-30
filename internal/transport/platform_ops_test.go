package transport

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/inventory"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/buildinfo"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// platformOpsEnvironment assembles an InventoryHandler with scriptable
// worker-gateway relays for the BuildKit prune and platform upgrade RPCs:
// two users (101 global admin, 102 regular), and an execution node the
// policy can point the runtime node at.
type platformOpsEnvironment struct {
	handler      *InventoryHandler
	db           *gorm.DB
	prune        func(resp *platformv1.WorkerBuildCachePruneResponse, err error) (*platformv1.WorkerBuildCachePruneResponse, error)
	upgrade      func(resp *platformv1.WorkerPlatformUpgradeResponse, err error) (*platformv1.WorkerPlatformUpgradeResponse, error)
	pruneCalls   atomic.Int32
	upgradeCalls atomic.Int32
}

func setupPlatformOps(t *testing.T) (*platformOpsEnvironment, context.Context, context.Context) {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, value := range []any{
		&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true},
		&model.User{ID: "102", Username: "member", PasswordHash: "hash"},
	} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec(`INSERT INTO clusters(id,name,worker_id) VALUES(301,'默认集群','worker-1')`).Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service := inventory.NewService(db, access, nil)
	env := &platformOpsEnvironment{db: db}
	env.prune = func(resp *platformv1.WorkerBuildCachePruneResponse, err error) (*platformv1.WorkerBuildCachePruneResponse, error) {
		return resp, err
	}
	env.upgrade = func(resp *platformv1.WorkerPlatformUpgradeResponse, err error) (*platformv1.WorkerPlatformUpgradeResponse, error) {
		return resp, err
	}
	env.handler = &InventoryHandler{Service: service, Log: zap.NewNop(), Observer: ClusterObserver{
		SystemStatusEnabled: true,
		PruneBuildCache: func(_ context.Context, _ string, _ *platformv1.WorkerBuildCachePruneRequest) (*platformv1.WorkerBuildCachePruneResponse, error) {
			env.pruneCalls.Add(1)
			return env.prune(nil, nil)
		},
		TriggerPlatformUpgrade: func(_ context.Context, _ string, _ *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
			env.upgradeCalls.Add(1)
			return env.upgrade(nil, nil)
		},
	}}
	admin := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "101", AuthVersion: 1})
	member := authorization.WithPrincipal(context.Background(), authorization.Principal{UserID: "102", AuthVersion: 1})
	return env, admin, member
}

func configurePlatformOpsPolicy(t *testing.T, env *platformOpsEnvironment) {
	t.Helper()
	if err := env.db.Exec(`INSERT INTO registries(id,name,url) VALUES(401,'默认仓库','https://registry.example.com') ON CONFLICT (id) DO NOTHING`).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Exec(`INSERT INTO environments(id,slug,name,build_cluster_id,registry_id,base_domain,is_default) VALUES(501,'prod','生产环境',301,401,'apps.example.com',TRUE)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := env.db.Exec(`INSERT INTO environment_clusters(environment_id,cluster_id,is_default) VALUES(501,301,TRUE)`).Error; err != nil {
		t.Fatal(err)
	}
}

// TestPruneBuildCacheAdminRelayAndAudit pins the BuildKit cache prune flow:
// global admins only, strict machine-name validation, worker error-code
// mapping, and the audit row written only after the worker confirmed.
func TestPruneBuildCacheAdminRelayAndAudit(t *testing.T) {
	env, admin, member := setupPlatformOps(t)

	// No execution policy configured yet: the admin check fails closed.
	if _, err := env.handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: "node-1"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("未配置执行策略=%v", err)
	}
	configurePlatformOpsPolicy(t, env)

	// Non-admins are denied before any relay.
	if _, err := env.handler.PruneBuildCache(member, connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: "node-1"})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("非全局管理员=%v", err)
	}

	// Machine name is optional (all-machine prune) but bounded when present.
	if _, err := env.handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: strings.Repeat("a", 254)})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("超长机器名=%v", err)
	}

	// Gateway observer not wired (no worker gateway on this control plane).
	bare := &InventoryHandler{Service: env.handler.Service, Log: zap.NewNop(), Observer: ClusterObserver{SystemStatusEnabled: true}}
	if _, err := bare.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: "node-1"})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("未启用worker网关=%v", err)
	}

	// Worker-reported error codes map onto their Connect counterparts.
	for code, want := range map[string]connect.Code{
		"INVALID_ARGUMENT": connect.CodeInvalidArgument,
		"NOT_FOUND":        connect.CodeNotFound,
		"FORBIDDEN":        connect.CodePermissionDenied,
		"CONFLICT":         connect.CodeFailedPrecondition,
		"UNAVAILABLE":      connect.CodeUnavailable,
	} {
		env.prune = func(*platformv1.WorkerBuildCachePruneResponse, error) (*platformv1.WorkerBuildCachePruneResponse, error) {
			return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: code, Message: "worker拒绝"}, nil
		}
		if _, err := env.handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: "node-1"})); connect.CodeOf(err) != want {
			t.Fatalf("%s 未映射为 %v=%v", code, want, err)
		}
	}

	// Transport-level failure (worker offline): Unavailable, no audit.
	env.prune = func(*platformv1.WorkerBuildCachePruneResponse, error) (*platformv1.WorkerBuildCachePruneResponse, error) {
		return nil, errors.New("worker 尚未在线连接")
	}
	if _, err := env.handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: "node-1"})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("worker离线=%v", err)
	}

	// Success relays the prune request (All passthrough) and audits it.
	env.prune = func(*platformv1.WorkerBuildCachePruneResponse, error) (*platformv1.WorkerBuildCachePruneResponse, error) {
		return &platformv1.WorkerBuildCachePruneResponse{
			Results:             []*platformv1.BuildCachePruneTarget{{MachineName: "node-1", Endpoint: "unix:///var/run/buildkit/buildkitd.sock", Ok: true, ReclaimedBytes: 2048}},
			TotalReclaimedBytes: 2048,
		}, nil
	}
	resp, err := env.handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{MachineName: " node-1 ", All: false}))
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Msg.Results) != 1 || resp.Msg.Results[0].MachineName != "node-1" || resp.Msg.TotalReclaimedBytes != 2048 {
		t.Fatalf("清理结果=%#v", resp.Msg)
	}
	if env.pruneCalls.Load() != 7 { // 5 error-code mappings + offline + this success
		t.Fatalf("worker调用次数=%d", env.pruneCalls.Load())
	}
	var event model.AuditEvent
	if err := env.db.First(&event, "action = 'instance.buildkit.prune'").Error; err != nil {
		t.Fatal(err)
	}
	if event.ObjectID != "node-1" || event.Metadata["machine_name"] != "node-1" || event.Metadata["all"] != false || event.Metadata["target_count"] != float64(1) || event.Metadata["reclaimed_bytes"] != float64(2048) {
		t.Fatalf("清理审计=%#v", event)
	}

	// Cluster-wide prune (empty machine name, all=true) audits under "all".
	if _, err := env.handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{All: true})); err != nil {
		t.Fatal(err)
	}
	var allEvent model.AuditEvent
	if err := env.db.First(&allEvent, "action = 'instance.buildkit.prune' AND object_id = 'all'").Error; err != nil {
		t.Fatal(err)
	}
	if allEvent.Metadata["all"] != true || allEvent.Metadata["machine_name"] != "" {
		t.Fatalf("全量清理审计=%#v", allEvent)
	}
}

// TestCheckPlatformUpgradeFeedCacheAndFallback pins the release-feed client:
// admin-only, system-status gated, 10-minute cache with force-refresh bypass,
// graceful offline fallback via CheckError, and worker readiness reasons.
func TestCheckPlatformUpgradeFeedCacheAndFallback(t *testing.T) {
	env, admin, member := setupPlatformOps(t)

	// Non-admins are rejected before anything else (no policy needed).
	if _, err := env.handler.CheckPlatformUpgrade(member, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("非全局管理员=%v", err)
	}
	// System observation disabled: fail closed even for admins.
	env.handler.Observer.SystemStatusEnabled = false
	if _, err := env.handler.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("关闭系统观测=%v", err)
	}
	env.handler.Observer.SystemStatusEnabled = true

	var fetches atomic.Int32
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		if r.Header.Get("User-Agent") != "yumme-server" || r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("发布请求头不符 UA=%q Accept=%q", r.Header.Get("User-Agent"), r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tag_name":"v9.9.9","html_url":"https://github.com/yumme-dev/yumme/releases/tag/v9.9.9","published_at":"2026-01-01T00:00:00Z"}`))
	}))
	t.Cleanup(github.Close)
	env.handler.Observer.UpgradeReleasesURL = github.URL

	// Policy not configured yet: version check still works, worker not ready.
	resp, err := env.handler.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.WorkerReady || resp.Msg.WorkerReason != "请先接入集群并完成注册。" {
		t.Fatalf("未配置策略的worker状态=%#v", resp.Msg)
	}
	if resp.Msg.LatestVersion != "v9.9.9" || resp.Msg.CheckError != "" || resp.Msg.CheckDisabled {
		t.Fatalf("版本检查=%#v", resp.Msg)
	}
	if resp.Msg.ImagePrefix != buildinfo.DefaultPlatformImagePrefix || resp.Msg.CurrentVersion == "" || resp.Msg.UpgradeAvailable {
		t.Fatalf("版本元数据=%#v", resp.Msg)
	}

	// Second call hits the 10-minute cache; ForceRefresh bypasses it.
	if _, err = env.handler.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{})); err != nil {
		t.Fatal(err)
	}
	if fetches.Load() != 1 {
		t.Fatalf("缓存未生效，抓取次数=%d", fetches.Load())
	}
	if _, err = env.handler.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{ForceRefresh: true})); err != nil {
		t.Fatal(err)
	}
	if fetches.Load() != 2 {
		t.Fatalf("强制刷新未绕过缓存，抓取次数=%d", fetches.Load())
	}

	// Policy configured and worker reported clean components: worker ready.
	configurePlatformOpsPolicy(t, env)
	env.handler.Observer.ReadSystemComponents = func(string) (*platformv1.SystemComponentsReport, time.Time) {
		return &platformv1.SystemComponentsReport{}, time.Time{}
	}
	ready, err := env.handler.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !ready.Msg.WorkerReady || ready.Msg.WorkerReason != "" {
		t.Fatalf("worker就绪状态=%#v", ready.Msg)
	}

	// UpgradeAvailable flips on once the running version is a comparable tag.
	restore := buildinfo.Version
	buildinfo.Version = "v0.1.0"
	t.Cleanup(func() { buildinfo.Version = restore })
	fresh, err := env.handler.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{ForceRefresh: true}))
	if err != nil {
		t.Fatal(err)
	}
	if !fresh.Msg.UpgradeAvailable {
		t.Fatalf("旧版本应提示可升级=%#v", fresh.Msg)
	}

	// Check disabled: no feed request at all, CheckDisabled reported.
	disabled := &InventoryHandler{Service: env.handler.Service, Log: zap.NewNop(), Observer: ClusterObserver{
		SystemStatusEnabled: true, UpgradeCheckDisabled: true, UpgradeReleasesURL: github.URL,
		ReadSystemComponents: env.handler.Observer.ReadSystemComponents,
	}}
	respDisabled, err := disabled.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if !respDisabled.Msg.CheckDisabled || respDisabled.Msg.LatestVersion != "" {
		t.Fatalf("禁用检查=%#v", respDisabled.Msg)
	}
	if fetches.Load() != 3 { // initial + two force refreshes; disabled check added none
		t.Fatalf("禁用检查不应抓取发布源，抓取次数=%d", fetches.Load())
	}
}

// TestCheckPlatformUpgradeOfflineGracefulFallback proves release-feed
// failures never fail the RPC: operators read the current version and a
// Chinese hint instead of a Connect error.
func TestCheckPlatformUpgradeOfflineGracefulFallback(t *testing.T) {
	env, admin, _ := setupPlatformOps(t)
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closed.Close() // pure connection-refused endpoint

	broken := &InventoryHandler{Service: env.handler.Service, Log: zap.NewNop(), Observer: ClusterObserver{
		SystemStatusEnabled: true, UpgradeReleasesURL: closed.URL,
	}}
	resp, err := broken.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{}))
	if err != nil {
		t.Fatalf("离线检查不应失败=%v", err)
	}
	if resp.Msg.LatestVersion != "" || resp.Msg.CheckError == "" || resp.Msg.UpgradeAvailable {
		t.Fatalf("离线降级=%#v", resp.Msg)
	}
	if resp.Msg.CurrentVersion == "" {
		t.Fatalf("离线时仍应返回当前版本=%#v", resp.Msg)
	}

	// HTTP 500 and malformed payloads degrade the same way.
	for name, body := range map[string]func(w http.ResponseWriter, _ *http.Request){
		"500": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"非法JSON": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`<html>not json</html>`))
		},
	} {
		failing := httptest.NewServer(http.HandlerFunc(body))
		t.Cleanup(failing.Close)
		handler := &InventoryHandler{Service: env.handler.Service, Log: zap.NewNop(), Observer: ClusterObserver{
			SystemStatusEnabled: true, UpgradeReleasesURL: failing.URL,
		}}
		if resp, err = handler.CheckPlatformUpgrade(admin, connect.NewRequest(&platformv1.CheckPlatformUpgradeRequest{})); err != nil || resp.Msg.CheckError == "" {
			t.Fatalf("%s 降级=%#v,%v", name, resp, err)
		}
	}
}

// TestTriggerPlatformUpgradeGuardsAndAudit pins the platform self-upgrade
// flow: global admins only, system-status gated, strict release-tag
// validation before any relay, MIGRATION_FAILED abort without audit, and the
// success path mapping the worker response and auditing the upgrade.
func TestTriggerPlatformUpgradeGuardsAndAudit(t *testing.T) {
	env, admin, member := setupPlatformOps(t)
	request := func() *connect.Request[platformv1.TriggerPlatformUpgradeRequest] {
		return connect.NewRequest(&platformv1.TriggerPlatformUpgradeRequest{TargetVersion: "v0.3.0"})
	}

	// Non-admins denied before any validation or relay.
	if _, err := env.handler.TriggerPlatformUpgrade(member, request()); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("非全局管理员=%v", err)
	}
	// No execution policy: fail closed.
	if _, err := env.handler.TriggerPlatformUpgrade(admin, request()); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("未配置执行策略=%v", err)
	}
	configurePlatformOpsPolicy(t, env)

	// System self-upgrade disabled: fail closed.
	env.handler.Observer.SystemStatusEnabled = false
	if _, err := env.handler.TriggerPlatformUpgrade(admin, request()); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("关闭自升级=%v", err)
	}
	env.handler.Observer.SystemStatusEnabled = true

	// Invalid release tags rejected before touching the worker relay.
	for name, target := range map[string]string{"空": "  ", "latest": "latest", "不完整": "v0.3", "beta": "v0.3.0-beta.1"} {
		if _, err := env.handler.TriggerPlatformUpgrade(admin, connect.NewRequest(&platformv1.TriggerPlatformUpgradeRequest{TargetVersion: target})); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("%s 未拒绝为 InvalidArgument=%v", name, err)
		}
	}
	if env.upgradeCalls.Load() != 0 {
		t.Fatalf("非法版本不应触发relay，调用=%d", env.upgradeCalls.Load())
	}

	// Invalid configured image prefix fails validation before the relay.
	env.handler.Observer.UpgradeImagePrefix = "GHCR.IO/Dev"
	if _, err := env.handler.TriggerPlatformUpgrade(admin, request()); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("非法镜像前缀=%v", err)
	}
	env.handler.Observer.UpgradeImagePrefix = ""

	// Gateway observer not wired: FailedPrecondition, relay untouched.
	bare := &InventoryHandler{Service: env.handler.Service, Log: zap.NewNop(), Observer: ClusterObserver{SystemStatusEnabled: true}}
	if _, err := bare.TriggerPlatformUpgrade(admin, request()); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("未启用worker网关=%v", err)
	}

	// Worker error-code mapping.
	for code, want := range map[string]connect.Code{
		"INVALID_ARGUMENT": connect.CodeInvalidArgument,
		"NOT_FOUND":        connect.CodeNotFound,
		"FORBIDDEN":        connect.CodePermissionDenied,
		"CONFLICT":         connect.CodeFailedPrecondition,
		"UNAVAILABLE":      connect.CodeUnavailable,
	} {
		env.upgrade = func(*platformv1.WorkerPlatformUpgradeResponse, error) (*platformv1.WorkerPlatformUpgradeResponse, error) {
			return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: code, Message: "worker拒绝"}, nil
		}
		if _, err := env.handler.TriggerPlatformUpgrade(admin, request()); connect.CodeOf(err) != want {
			t.Fatalf("%s 未映射为 %v=%v", code, want, err)
		}
	}

	// MIGRATION_FAILED: FailedPrecondition with the abort message, no audit row.
	env.upgrade = func(*platformv1.WorkerPlatformUpgradeResponse, error) (*platformv1.WorkerPlatformUpgradeResponse, error) {
		return &platformv1.WorkerPlatformUpgradeResponse{ErrorCode: "MIGRATION_FAILED", Message: "column missing"}, nil
	}
	if _, err := env.handler.TriggerPlatformUpgrade(admin, request()); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("迁移失败=%v", err)
	} else if !strings.Contains(err.Error(), "数据库迁移失败，已中止升级（现网服务未受影响）：column missing") {
		t.Fatalf("迁移失败提示=%v", err)
	}
	var audited int64
	if err := env.db.Model(&model.AuditEvent{}).Where("action = 'instance.platform.upgrade'").Count(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != 0 {
		t.Fatalf("迁移失败不应写审计=%d", audited)
	}

	// Transport-level failure (worker offline): Unavailable, no audit.
	env.upgrade = func(*platformv1.WorkerPlatformUpgradeResponse, error) (*platformv1.WorkerPlatformUpgradeResponse, error) {
		return nil, errors.New("worker 尚未在线连接")
	}
	if _, err := env.handler.TriggerPlatformUpgrade(admin, request()); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("worker离线=%v", err)
	}

	// Success: worker-resolved images win, response echoes the target, audit row written.
	env.upgrade = func(*platformv1.WorkerPlatformUpgradeResponse, error) (*platformv1.WorkerPlatformUpgradeResponse, error) {
		return &platformv1.WorkerPlatformUpgradeResponse{
			TargetVersion:  "v0.3.0",
			ServerImage:    "ghcr.io/yumme-dev/yumme-server:v0.3.0",
			WorkerImage:    "ghcr.io/yumme-dev/yumme-worker:v0.3.0",
			MigrateJobName: "yumme-migrate-v0-3-0",
			Message:        "升级作业已提交",
		}, nil
	}
	resp, err := env.handler.TriggerPlatformUpgrade(admin, request())
	if err != nil {
		t.Fatal(err)
	}
	if resp.Msg.TargetVersion != "v0.3.0" || resp.Msg.ServerImage != "ghcr.io/yumme-dev/yumme-server:v0.3.0" || resp.Msg.WorkerImage != "ghcr.io/yumme-dev/yumme-worker:v0.3.0" || resp.Msg.MigrateJobName != "yumme-migrate-v0-3-0" || resp.Msg.Message != "升级作业已提交" {
		t.Fatalf("升级响应=%#v", resp.Msg)
	}
	if env.upgradeCalls.Load() != 8 { // 5 error-code mappings + migration failure + offline + this success
		t.Fatalf("relay调用=%d", env.upgradeCalls.Load())
	}
	var event model.AuditEvent
	if err := env.db.First(&event, "action = 'instance.platform.upgrade'").Error; err != nil {
		t.Fatal(err)
	}
	if event.ObjectType != "platform_release" || event.ObjectID != "v0.3.0" {
		t.Fatalf("升级审计=%#v", event)
	}
	if event.Metadata["target_version"] != "v0.3.0" || event.Metadata["server_image"] != "ghcr.io/yumme-dev/yumme-server:v0.3.0" || event.Metadata["worker_image"] != "ghcr.io/yumme-dev/yumme-worker:v0.3.0" || event.Metadata["migrate_job_name"] != "yumme-migrate-v0-3-0" {
		t.Fatalf("升级审计元数据=%#v", event.Metadata)
	}
}

// TestPruneBuildCacheForwardsClusterSelectorAndNodeUID pins the handler-level
// v0.4.0 forwarding contract: an empty cluster_id keeps the default-cluster
// behavior, expected_node_uid is forwarded trimmed into the worker request,
// and an explicit cluster_id resolves and authorizes through the inventory
// resolver (write=true) — an unknown-but-valid ID fails closed (NotFound)
// without touching the worker relay or the audit trail.
func TestPruneBuildCacheForwardsClusterSelectorAndNodeUID(t *testing.T) {
	env, admin, _ := setupPlatformOps(t)
	configurePlatformOpsPolicy(t, env)

	var relayClusterID string
	var relayReq *platformv1.WorkerBuildCachePruneRequest
	relayCalls := 0
	handler := &InventoryHandler{Service: env.handler.Service, Log: zap.NewNop(), Observer: ClusterObserver{
		SystemStatusEnabled: true,
		PruneBuildCache: func(_ context.Context, clusterID string, req *platformv1.WorkerBuildCachePruneRequest) (*platformv1.WorkerBuildCachePruneResponse, error) {
			relayClusterID, relayReq = clusterID, req
			relayCalls++
			return &platformv1.WorkerBuildCachePruneResponse{Results: []*platformv1.BuildCachePruneTarget{{MachineName: "node-1", Ok: true, ReclaimedBytes: 1024}}, TotalReclaimedBytes: 1024}, nil
		},
	}}

	// Empty cluster_id: default cluster, expected_node_uid trimmed verbatim.
	if _, err := handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{
		MachineName: " node-1 ", ExpectedNodeUid: " node-uid-7 ",
	})); err != nil {
		t.Fatal(err)
	}
	if relayCalls != 1 || relayClusterID != "301" {
		t.Fatalf("默认集群中继=%q,%d", relayClusterID, relayCalls)
	}
	if relayReq.GetMachineName() != "node-1" || relayReq.GetExpectedNodeUid() != "node-uid-7" {
		t.Fatalf("worker请求=%#v", relayReq)
	}

	// Explicit existing cluster_id resolves through the inventory resolver
	// (multi-cluster wiring) and relays onto that exact cluster.
	if _, err := handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{
		ClusterId: "301", MachineName: "node-1", ExpectedNodeUid: "node-uid-7",
	})); err != nil {
		t.Fatal(err)
	}
	if relayCalls != 2 || relayClusterID != "301" {
		t.Fatalf("显式集群中继=%q,%d", relayClusterID, relayCalls)
	}

	// Explicit unknown-but-valid cluster_id fails closed (NotFound), relay
	// and audit untouched.
	if _, err := handler.PruneBuildCache(admin, connect.NewRequest(&platformv1.PruneBuildCacheRequest{
		ClusterId: "999999", MachineName: "node-1", ExpectedNodeUid: "node-uid-7",
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("未知集群应失败封闭=%v", err)
	}
	if relayCalls != 2 {
		t.Fatalf("失败封闭不得触碰中继=%d", relayCalls)
	}
	var audited int64
	if err := env.db.Model(&model.AuditEvent{}).Where("action = 'instance.buildkit.prune' AND object_id = 'node-1'").Count(&audited).Error; err != nil {
		t.Fatal(err)
	}
	if audited != 2 { // both successful prunes (default + explicit cluster) audited
		t.Fatalf("成功清理都应写审计=%d", audited)
	}
}
