package platformops

import (
	"context"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
)

// stubAccess is a scriptable InventoryAccess recording every authorization
// call so tests can prove which gate ran and which cluster was resolved.
type stubAccess struct {
	adminReadErr    error
	readClusterID   string
	readClusterErr  error
	buildClusterID  string
	buildClusterErr error

	adminReadCalls     int
	readClusterCalls   int
	buildClusterCalls  int
	resolverCalls      int
	resolverClusterIDs []string
}

func (a *stubAccess) RequireAdminRead(ctx context.Context, p authorization.Principal) error {
	a.adminReadCalls++
	return a.adminReadErr
}

func (a *stubAccess) RequireAdminReadCluster(ctx context.Context, p authorization.Principal) (string, error) {
	a.readClusterCalls++
	return a.readClusterID, a.readClusterErr
}

func (a *stubAccess) RequireAdminForMachineBuildConfig(ctx context.Context, p authorization.Principal) (string, error) {
	a.buildClusterCalls++
	return a.buildClusterID, a.buildClusterErr
}

// stubAudit records audit calls; Err fail makes any audit call fail loudly so
// tests can prove it never happens.
type stubAudit struct {
	err            error
	pruneCalls     []pruneAuditCall
	upgradeCalls   []upgradeAuditCall
	buildCfgCalls  []buildConfigAuditCall
}

type pruneAuditCall struct {
	machineName        string
	all                bool
	targetCount        int
	totalReclaimedByte int64
}

type upgradeAuditCall struct {
	targetVersion  string
	serverImage    string
	workerImage    string
	migrateJobName string
}

type buildConfigAuditCall struct {
	machineName     string
	buildRole       string
	concurrencyMode string
	manual          int
}

func (a *stubAudit) RecordMachineBuildConfigAudit(ctx context.Context, p authorization.Principal, machineName, buildRole, concurrencyMode string, manualConcurrency int) error {
	if a.err != nil {
		return a.err
	}
	a.buildCfgCalls = append(a.buildCfgCalls, buildConfigAuditCall{machineName, buildRole, concurrencyMode, manualConcurrency})
	return nil
}

func (a *stubAudit) RecordBuildCachePruneAudit(ctx context.Context, p authorization.Principal, machineName string, all bool, targetCount int, totalReclaimedBytes int64) error {
	if a.err != nil {
		return a.err
	}
	a.pruneCalls = append(a.pruneCalls, pruneAuditCall{machineName, all, targetCount, totalReclaimedBytes})
	return nil
}

func (a *stubAudit) RecordPlatformUpgradeAudit(ctx context.Context, p authorization.Principal, targetVersion, serverImage, workerImage, migrateJobName string) error {
	if a.err != nil {
		return a.err
	}
	a.upgradeCalls = append(a.upgradeCalls, upgradeAuditCall{targetVersion, serverImage, workerImage, migrateJobName})
	return nil
}

// testEnv wires a Service with stub collaborators and captures every worker
// relay call (cluster ID plus full request message) for assertions. The
// relay responses are scriptable through pruneRespond / configureRespond so
// overriding them never disables call recording.
type testEnv struct {
	access  *stubAccess
	audit   *stubAudit
	service *Service

	pruneCalls        []relayCall
	configureCalls    []configureRelayCall
	machinesReports   int
	componentsCalls   []string
	logCalls          []logRelayCall
	upgradeCalls      []upgradeRelayCall
	fetchCalls        int
	pruneRespond      func() (*platformv1.WorkerBuildCachePruneResponse, error)
	configureRespond  func() (*platformv1.WorkerMachineBuildConfigResponse, error)
}

type relayCall struct {
	clusterID string
	req       *platformv1.WorkerBuildCachePruneRequest
}

type configureRelayCall struct {
	clusterID string
	req       *platformv1.WorkerMachineBuildConfigRequest
}

type logRelayCall struct {
	clusterID string
	req       *platformv1.WorkerSystemLogRequest
}

type upgradeRelayCall struct {
	clusterID string
	req       *platformv1.WorkerPlatformUpgradeRequest
}

type envOption func(*Config, *testEnv)

func newTestEnv(t *testing.T, opts ...envOption) *testEnv {
	t.Helper()
	env := &testEnv{
		access: &stubAccess{readClusterID: "cluster-default", buildClusterID: "cluster-default"},
		audit:  &stubAudit{},
	}
	env.pruneRespond = func() (*platformv1.WorkerBuildCachePruneResponse, error) {
		return &platformv1.WorkerBuildCachePruneResponse{}, nil
	}
	env.configureRespond = func() (*platformv1.WorkerMachineBuildConfigResponse, error) {
		return &platformv1.WorkerMachineBuildConfigResponse{Machine: &platformv1.ClusterMachine{}}, nil
	}
	cfg := Config{
		Access: env.access,
		Audit:  env.audit,
		Observer: Observer{
			SystemStatusEnabled: true,
			PruneBuildCache: func(_ context.Context, clusterID string, req *platformv1.WorkerBuildCachePruneRequest) (*platformv1.WorkerBuildCachePruneResponse, error) {
				env.pruneCalls = append(env.pruneCalls, relayCall{clusterID, req})
				return env.pruneRespond()
			},
			ConfigureClusterMachineBuild: func(_ context.Context, clusterID string, req *platformv1.WorkerMachineBuildConfigRequest) (*platformv1.WorkerMachineBuildConfigResponse, error) {
				env.configureCalls = append(env.configureCalls, configureRelayCall{clusterID, req})
				return env.configureRespond()
			},
			ReadClusterMachines: func(string) (*platformv1.ClusterMachinesReport, time.Time) {
				env.machinesReports++
				return &platformv1.ClusterMachinesReport{}, time.Time{}
			},
			ReadSystemComponents: func(clusterID string) (*platformv1.SystemComponentsReport, time.Time) {
				env.componentsCalls = append(env.componentsCalls, clusterID)
				return &platformv1.SystemComponentsReport{}, time.Time{}
			},
			ReadSystemComponentLogs: func(_ context.Context, clusterID string, req *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
				env.logCalls = append(env.logCalls, logRelayCall{clusterID, req})
				return &platformv1.WorkerSystemLogResponse{Content: []byte("log-line")}, nil
			},
			TriggerPlatformUpgrade: func(_ context.Context, clusterID string, req *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
				env.upgradeCalls = append(env.upgradeCalls, upgradeRelayCall{clusterID, req})
				return &platformv1.WorkerPlatformUpgradeResponse{}, nil
			},
		},
	}
	for _, opt := range opts {
		opt(&cfg, env)
	}
	service, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService=%v", err)
	}
	env.service = service
	return env
}

// principal mirrors the transport-extracted global admin principal.
var principal = authorization.Principal{UserID: "101", InstanceAdmin: true, AuthVersion: 1}

// machineBuildInput returns a valid machine build configuration request.
func machineBuildInput() *platformv1.ConfigureClusterMachineBuildRequest {
	return &platformv1.ConfigureClusterMachineBuildRequest{
		MachineName:       "node-1",
		BuildRole:         "DEDICATED",
		ConcurrencyMode:   "MANUAL",
		ManualConcurrency: 2,
	}
}

func TestNewServiceRequiresCollaborators(t *testing.T) {
	if _, err := NewService(Config{}); err == nil {
		t.Fatalf("缺少 Access 应报错")
	}
	if _, err := NewService(Config{Access: &stubAccess{}}); err == nil {
		t.Fatalf("缺少 Audit 应报错")
	}
}
