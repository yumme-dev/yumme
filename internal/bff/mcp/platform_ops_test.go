package mcp

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/platformops"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

// stubPlatformOpsAccess enforces the platform:read / platform:write scope
// gates exactly like the real inventory policy surface, while keeping cluster
// resolution deterministic and scriptable failures for error-path coverage.
type stubPlatformOpsAccess struct {
	readErr    error
	writeErr   error
	writeCalls int
}

func (a *stubPlatformOpsAccess) RequireAdminRead(_ context.Context, p authorization.Principal) error {
	if !authscope.Satisfies(p.Scopes, authscope.ScopePlatformRead) {
		return authorization.ScopeDeniedError{Required: authscope.ScopePlatformRead}
	}
	return a.readErr
}

func (a *stubPlatformOpsAccess) RequireAdminReadCluster(ctx context.Context, p authorization.Principal) (string, error) {
	if err := a.RequireAdminRead(ctx, p); err != nil {
		return "", err
	}
	return "cluster-default", nil
}

func (a *stubPlatformOpsAccess) RequireAdminForMachineBuildConfig(ctx context.Context, p authorization.Principal) (string, error) {
	a.writeCalls++
	if !authscope.Satisfies(p.Scopes, authscope.ScopePlatformWrite) {
		return "", authorization.ScopeDeniedError{Required: authscope.ScopePlatformWrite}
	}
	if a.writeErr != nil {
		return "", a.writeErr
	}
	return "cluster-default", nil
}

// stubPlatformOpsAudit records audit calls so tests can prove the
// worker-confirmed writes audited exactly once.
type stubPlatformOpsAudit struct {
	buildCfgCalls int
	pruneCalls    int
	upgradeCalls  int
}

func (a *stubPlatformOpsAudit) RecordMachineBuildConfigAudit(context.Context, authorization.Principal, string, string, string, int) error {
	a.buildCfgCalls++
	return nil
}
func (a *stubPlatformOpsAudit) RecordBuildCachePruneAudit(context.Context, authorization.Principal, string, bool, int, int64) error {
	a.pruneCalls++
	return nil
}
func (a *stubPlatformOpsAudit) RecordPlatformUpgradeAudit(context.Context, authorization.Principal, string, string, string, string) error {
	a.upgradeCalls++
	return nil
}

// recordingObserver captures relay requests while returning structurally
// valid worker confirmations.
type recordingObserver struct {
	configureUID  string
	configureRole string
	pruneMachine  string
	pruneAll      bool
	logNamespace  string
	targetVersion string
}

func (o *recordingObserver) options() platformops.Observer {
	return platformops.Observer{
		SystemStatusEnabled:  true,
		UpgradeCheckDisabled: true,
		ReadClusterMachines: func(string) (*platformv1.ClusterMachinesReport, time.Time) {
			return &platformv1.ClusterMachinesReport{Machines: []*platformv1.ClusterMachine{{Name: "node-1", Os: "linux", Arch: "amd64"}}}, time.Now()
		},
		ReadSystemComponents: func(string) (*platformv1.SystemComponentsReport, time.Time) {
			ready, desired := int32(2), int32(2)
			cpu, mem, rx, tx := int64(37), int64(64<<20), int64(1024), int64(512)
			return &platformv1.SystemComponentsReport{Components: []*platformv1.SystemComponent{{
				Uid: "u1", Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1",
				WorkloadKind: "Deployment", WorkloadName: "yumme-server",
				ReadyReplicas: &ready, DesiredReplicas: &desired,
				CpuUsageMilli: &cpu, MemoryWorkingSetBytes: &mem,
				NetworkRxBytesPerSec: &rx, NetworkTxBytesPerSec: &tx,
				MetricsCollectedAt: "2026-12-12T16:00:00Z",
			}}}, time.Now()
		},
		ConfigureClusterMachineBuild: func(_ context.Context, _ string, req *platformv1.WorkerMachineBuildConfigRequest) (*platformv1.WorkerMachineBuildConfigResponse, error) {
			o.configureUID = req.GetExpectedNodeUid()
			o.configureRole = req.GetBuildRole()
			return &platformv1.WorkerMachineBuildConfigResponse{Machine: &platformv1.ClusterMachine{Name: req.GetMachineName(), BuildRole: req.GetBuildRole()}}, nil
		},
		PruneBuildCache: func(_ context.Context, _ string, req *platformv1.WorkerBuildCachePruneRequest) (*platformv1.WorkerBuildCachePruneResponse, error) {
			o.pruneMachine = req.GetMachineName()
			o.pruneAll = req.GetAll()
			return &platformv1.WorkerBuildCachePruneResponse{Results: []*platformv1.BuildCachePruneTarget{{MachineName: "node-1", Ok: true, ReclaimedBytes: 2048}}, TotalReclaimedBytes: 2048}, nil
		},
		ReadSystemComponentLogs: func(_ context.Context, _ string, req *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
			o.logNamespace = req.GetNamespace()
			return &platformv1.WorkerSystemLogResponse{Content: []byte("log-line")}, nil
		},
		TriggerPlatformUpgrade: func(_ context.Context, _ string, req *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
			o.targetVersion = req.GetTargetVersion()
			return &platformv1.WorkerPlatformUpgradeResponse{TargetVersion: req.GetTargetVersion(), ServerImage: "srv", WorkerImage: "wrk", MigrateJobName: "job"}, nil
		},
	}
}

// resolveRecorder records explicit cluster selections and echoes them back.
type resolveRecorder struct {
	calls []struct {
		clusterID string
		write     bool
	}
}

func (r *resolveRecorder) resolve(ctx context.Context, _ authorization.Principal, clusterID string, write bool) (string, error) {
	r.calls = append(r.calls, struct {
		clusterID string
		write     bool
	}{clusterID, write})
	return clusterID, nil
}

// newPlatformOpsSession starts one MCP server over HTTP with the given
// platformops service and principal scopes, and returns a connected client
// session.
func newPlatformOpsSession(t *testing.T, svc PlatformOps, scopes []string) *sdk.ClientSession {
	t.Helper()
	const baseURL = "https://mcp-platformops.example"
	resource := baseURL + ResourcePath
	patAuth := func(_ context.Context, token, res string) (authorization.Principal, error) {
		if token != "ym_pat_ops" || res != resource {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		return authorization.Principal{UserID: "701", AuthVersion: 1, InstanceAdmin: true, TokenID: "711", Scopes: scopes, Audience: resource}, nil
	}
	h, err := NewHTTPHandler(Config{PublicBaseURL: baseURL, AuthenticatePAT: patAuth}, Services{PlatformOps: svc})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return connectClient(t, ts.URL+ResourcePath, "ym_pat_ops")
}

// The seven platform_ops tools must stay unregistered while no PlatformOps
// service is wired: unwired services never surface as fake tools.
func TestMCPPlatformOpsToolsNotRegisteredWhenUnwired(t *testing.T) {
	const baseURL = "https://mcp-ops-unwired.example"
	resource := baseURL + ResourcePath
	patAuth := func(_ context.Context, token, res string) (authorization.Principal, error) {
		if token != "ym_pat_x" || res != resource {
			return authorization.Principal{}, authorization.ErrUnauthenticated
		}
		return authorization.Principal{UserID: "701", AuthVersion: 1, TokenID: "711", Scopes: authscope.AllBusinessScopes(), Audience: resource}, nil
	}
	h, err := NewHTTPHandler(Config{PublicBaseURL: baseURL, AuthenticatePAT: patAuth}, Services{})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	session := connectClient(t, ts.URL+ResourcePath, "ym_pat_x")
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		for _, name := range platformOpsToolNames {
			if tool.Name == name {
				t.Errorf("未装配 PlatformOps 时 %s 不应注册", name)
			}
		}
	}
}

var platformOpsToolNames = []string{
	"platform_machine_list", "platform_machine_build_configure", "platform_system_component_list",
	"platform_system_component_logs", "platform_build_cache_prune", "platform_upgrade_check", "platform_upgrade_trigger",
}

// Wave 1C: with the shared platformops.Service wired, all seven tools are
// registered, forward their arguments through the same authorized service as
// ConnectRPC (multi-cluster resolution, expected_node_uid guards and audits),
// map domain failures onto stable codes, and refuse write tools to tokens
// holding only platform:read.
func TestMCPPlatformOpsToolsEndToEnd(t *testing.T) {
	access := &stubPlatformOpsAccess{}
	audit := &stubPlatformOpsAudit{}
	observer := &recordingObserver{}
	resolver := &resolveRecorder{}
	svc, err := platformops.NewService(platformops.Config{
		Access: access, Audit: audit, Observer: observer.options(),
		ResolveAdminCluster: resolver.resolve,
	})
	if err != nil {
		t.Fatal(err)
	}
	session := newPlatformOpsSession(t, svc, authscope.AllBusinessScopes())

	// platform_machine_list: default cluster reads the relayed report.
	if res := call(t, session, "platform_machine_list", map[string]any{}); res.IsError {
		t.Fatalf("platform_machine_list failed: %s", contentJSON(t, res))
	} else if body := contentJSON(t, res); !strings.Contains(body, `"machines"`) {
		t.Fatalf("platform_machine_list = %s", body)
	}
	// Explicit clusterId resolves through the shared multi-cluster resolver.
	if res := call(t, session, "platform_machine_list", map[string]any{"clusterId": "cluster-b"}); res.IsError {
		t.Fatalf("platform_machine_list explicit cluster failed: %s", contentJSON(t, res))
	}
	if len(resolver.calls) != 1 || resolver.calls[0].clusterID != "cluster-b" || resolver.calls[0].write {
		t.Fatalf("多集群解析=%#v", resolver.calls)
	}

	// platform_machine_build_configure happy path: relay confirmed + audited.
	if res := call(t, session, "platform_machine_build_configure", map[string]any{
		"clusterId": "cluster-b", "machineName": "node-1", "buildRole": "SHARED",
		"concurrencyMode": "AUTO", "expectedNodeUid": " node-uid-9 ",
	}); res.IsError {
		t.Fatalf("platform_machine_build_configure failed: %s", contentJSON(t, res))
	}
	if observer.configureUID != "node-uid-9" || observer.configureRole != "SHARED" {
		t.Fatalf("构建配置未透传: uid=%q role=%q", observer.configureUID, observer.configureRole)
	}
	if audit.buildCfgCalls != 1 {
		t.Fatalf("worker 确认后应写审计=%d", audit.buildCfgCalls)
	}
	if len(resolver.calls) != 2 || !resolver.calls[1].write || resolver.calls[1].clusterID != "cluster-b" {
		t.Fatalf("写操作应以 write=true 解析指定集群=%#v", resolver.calls)
	}

	// platform_system_component_list / logs happy paths.
	if res := call(t, session, "platform_system_component_list", map[string]any{}); res.IsError {
		t.Fatalf("platform_system_component_list failed: %s", contentJSON(t, res))
	} else {
		body := contentJSON(t, res)
		for _, want := range []string{`"workload_kind":"Deployment"`, `"workload_name":"yumme-server"`, `"ready_replicas":2`, `"desired_replicas":2`, `"cpu_usage_milli":37`, `"memory_working_set_bytes":67108864`, `"network_rx_bytes_per_sec":1024`, `"network_tx_bytes_per_sec":512`, `"metrics_collected_at":"2026-12-12T16:00:00Z"`} {
			if !strings.Contains(body, want) {
				t.Fatalf("platform_system_component_list missing %s: %s", want, body)
			}
		}
	}
	if res := call(t, session, "platform_system_component_logs", map[string]any{
		"namespace": "kube-system", "podName": "coredns-1", "container": "coredns", "tailLines": 50, "previous": true,
	}); res.IsError || !strings.Contains(contentJSON(t, res), "log-line") {
		t.Fatalf("platform_system_component_logs = %s", contentJSON(t, res))
	}
	if observer.logNamespace != "kube-system" {
		t.Fatalf("日志读取未透传命名空间: %q", observer.logNamespace)
	}

	// platform_build_cache_prune happy path (single machine + all).
	if res := call(t, session, "platform_build_cache_prune", map[string]any{
		"clusterId": "cluster-b", "machineName": "node-1", "expectedNodeUid": "node-uid-9",
	}); res.IsError || !strings.Contains(contentJSON(t, res), "2048") {
		t.Fatalf("platform_build_cache_prune = %s", contentJSON(t, res))
	}
	if observer.pruneMachine != "node-1" || audit.pruneCalls != 1 {
		t.Fatalf("缓存清理未透传或未审计: %#v", observer.pruneMachine)
	}
	if res := call(t, session, "platform_build_cache_prune", map[string]any{"all": true}); res.IsError {
		t.Fatalf("platform_build_cache_prune all failed: %s", contentJSON(t, res))
	}
	if !observer.pruneAll {
		t.Fatal("all=true 未透传")
	}

	// platform_upgrade_check: offline check degrades to CheckDisabled=true.
	if res := call(t, session, "platform_upgrade_check", map[string]any{"forceRefresh": true}); res.IsError || !strings.Contains(contentJSON(t, res), `"check_disabled":true`) {
		t.Fatalf("platform_upgrade_check = %s", contentJSON(t, res))
	}
	// platform_upgrade_trigger: relay confirmed + audited.
	if res := call(t, session, "platform_upgrade_trigger", map[string]any{"targetVersion": "v0.4.0"}); res.IsError {
		t.Fatalf("platform_upgrade_trigger failed: %s", contentJSON(t, res))
	}
	if observer.targetVersion != "v0.4.0" || audit.upgradeCalls != 1 {
		t.Fatalf("升级未透传或未审计: %q,%d", observer.targetVersion, audit.upgradeCalls)
	}

	// ---- error paths ----
	// ErrPreconditionFailed (worker UID guard) -> FAILED_PRECONDITION.
	access.writeErr = platformops.ErrPreconditionFailed
	if res := call(t, session, "platform_machine_build_configure", map[string]any{
		"machineName": "node-1", "buildRole": "SHARED", "concurrencyMode": "AUTO",
	}); !res.IsError || !strings.Contains(contentJSON(t, res), "FAILED_PRECONDITION") {
		t.Fatalf("precondition 失败应映射 FAILED_PRECONDITION: %s", contentJSON(t, res))
	}
	access.writeErr = nil
	// ErrSystemStatusDisabled -> FAILED_PRECONDITION.
	access.readErr = platformops.ErrSystemStatusDisabled
	if res := call(t, session, "platform_system_component_list", map[string]any{}); !res.IsError || !strings.Contains(contentJSON(t, res), "FAILED_PRECONDITION") {
		t.Fatalf("系统观测关闭应映射 FAILED_PRECONDITION: %s", contentJSON(t, res))
	}
	access.readErr = nil
	// ErrClusterSelectorUnsupported -> FAILED_PRECONDITION.
	noResolver, err := platformops.NewService(platformops.Config{Access: access, Audit: audit, Observer: observer.options()})
	if err != nil {
		t.Fatal(err)
	}
	sessionNoResolver := newPlatformOpsSession(t, noResolver, authscope.AllBusinessScopes())
	if res := call(t, sessionNoResolver, "platform_machine_list", map[string]any{"clusterId": "cluster-b"}); !res.IsError || !strings.Contains(contentJSON(t, res), "FAILED_PRECONDITION") {
		t.Fatalf("未接线多集群解析应失败封闭: %s", contentJSON(t, res))
	}
	// Sentinel error mapping through failure(): invalid argument, not found,
	// unavailable, canceled. Each sentinel gets its own scripted service so
	// the mapped code is asserted end-to-end through the tool surface.
	for _, tc := range []struct {
		sentinel error
		code     string
	}{
		{platformops.ErrInvalidArgument, "INVALID_ARGUMENT"},
		{platformops.ErrNotFound, "NOT_FOUND"},
		{platformops.ErrUnavailable, "UNAVAILABLE"},
		{platformops.ErrCanceled, "REQUEST_INTERRUPTED"},
		{platformops.ErrDeadlineExceeded, "REQUEST_INTERRUPTED"},
		{platformops.ErrForbidden, "PERMISSION_DENIED"},
		{platformops.ErrGatewayUnavailable, "FAILED_PRECONDITION"},
		{platformops.ErrClusterSelectorUnsupported, "FAILED_PRECONDITION"},
	} {
		session := newPlatformOpsSession(t, &sentinelPlatformOps{err: tc.sentinel}, authscope.AllBusinessScopes())
		if res := call(t, session, "platform_machine_list", map[string]any{}); !res.IsError || !strings.Contains(contentJSON(t, res), tc.code) {
			t.Fatalf("%v 应映射 %s: %s", tc.sentinel, tc.code, contentJSON(t, res))
		}
	}
	// ---- MCP argument prechecks ----
	// The remaining sentinel mappings share the same failure() switch; they
	// are pinned in TestFailureErrorMappingAndHelpers (types.go compile-time
	// pairing keeps PlatformOps on *platformops.Service).
	if res := call(t, session, "platform_build_cache_prune", map[string]any{}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("machine_name 与 all 二选一应预检拒绝: %s", contentJSON(t, res))
	}
	if res := call(t, session, "platform_upgrade_trigger", map[string]any{"targetVersion": "   "}); !res.IsError || !strings.Contains(contentJSON(t, res), "INVALID_ARGUMENT") {
		t.Fatalf("空 target_version 应预检拒绝: %s", contentJSON(t, res))
	}

	// ---- platform:read-only token cannot drive write tools ----
	readOnlySession := newPlatformOpsSession(t, svc, []string{authscope.ScopePlatformRead})
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"platform_machine_build_configure", map[string]any{"machineName": "node-1", "buildRole": "SHARED", "concurrencyMode": "AUTO"}},
		{"platform_build_cache_prune", map[string]any{"all": true}},
		{"platform_upgrade_trigger", map[string]any{"targetVersion": "v0.4.0"}},
	} {
		if res := call(t, readOnlySession, tc.tool, tc.args); !res.IsError || !strings.Contains(contentJSON(t, res), "PERMISSION_DENIED") {
			t.Fatalf("%s 对只读令牌应 PERMISSION_DENIED: %s", tc.tool, contentJSON(t, res))
		}
	}
	if audit.buildCfgCalls != 1 || audit.pruneCalls != 2 || audit.upgradeCalls != 1 {
		t.Fatalf("被拒绝的写操作不得写审计: %#v", audit)
	}
}

// sentinelPlatformOps fails every call with the scripted sentinel error.
type sentinelPlatformOps struct{ err error }

func (s *sentinelPlatformOps) ListClusterMachines(context.Context, authorization.Principal, string) (*platformv1.ListClusterMachinesResponse, error) {
	return nil, s.err
}
func (s *sentinelPlatformOps) ConfigureClusterMachineBuild(context.Context, authorization.Principal, *platformv1.ConfigureClusterMachineBuildRequest) (*platformv1.ConfigureClusterMachineBuildResponse, error) {
	return nil, s.err
}
func (s *sentinelPlatformOps) PruneBuildCache(context.Context, authorization.Principal, *platformv1.PruneBuildCacheRequest) (*platformv1.PruneBuildCacheResponse, error) {
	return nil, s.err
}
func (s *sentinelPlatformOps) ListSystemComponents(context.Context, authorization.Principal, string) (*platformv1.ListSystemComponentsResponse, error) {
	return nil, s.err
}
func (s *sentinelPlatformOps) ReadSystemComponentLogs(context.Context, authorization.Principal, *platformv1.ReadSystemComponentLogsRequest) (*platformv1.ReadSystemComponentLogsResponse, error) {
	return nil, s.err
}
func (s *sentinelPlatformOps) CheckPlatformUpgrade(context.Context, authorization.Principal, bool) (*platformv1.CheckPlatformUpgradeResponse, error) {
	return nil, s.err
}
func (s *sentinelPlatformOps) TriggerPlatformUpgrade(context.Context, authorization.Principal, string) (*platformv1.TriggerPlatformUpgradeResponse, error) {
	return nil, s.err
}
