package platformops

import (
	"context"
	"errors"
	"strings"
	"testing"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
)

// withResolver injects a scriptable explicit-cluster resolver (4-arg
// signature carrying the write flag: false for read-only resolution, true
// for mutating operations). Tests pin the flag with their own local capture
// inside fn.
func withResolver(fn func(ctx context.Context, p authorization.Principal, clusterID string, write bool) (string, error)) envOption {
	return func(cfg *Config, env *testEnv) {
		cfg.ResolveAdminCluster = func(ctx context.Context, p authorization.Principal, clusterID string, write bool) (string, error) {
			env.access.resolverCalls++
			env.access.resolverClusterIDs = append(env.access.resolverClusterIDs, clusterID)
			return fn(ctx, p, clusterID, write)
		}
	}
}

// stubPrune replaces the prune relay response while keeping call recording.
func (env *testEnv) stubPrune(fn func() (*platformv1.WorkerBuildCachePruneResponse, error)) {
	env.pruneRespond = fn
}

// stubConfigure replaces the machine build config relay response while
// keeping call recording.
func (env *testEnv) stubConfigure(fn func() (*platformv1.WorkerMachineBuildConfigResponse, error)) {
	env.configureRespond = fn
}

// TestPruneBuildCacheClusterAndNodeUIDForwarding pins the v0.4.0 contract:
// an empty cluster_id keeps the default-cluster behavior, an explicit
// cluster_id resolves that exact cluster (never the default one), and
// expected_node_uid is forwarded verbatim (trimmed) into the worker request.
func TestPruneBuildCacheClusterAndNodeUIDForwarding(t *testing.T) {
	t.Run("空cluster_id走默认集群", func(t *testing.T) {
		env := newTestEnv(t)
		if _, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{
			MachineName:     " node-1 ",
			ExpectedNodeUid: " uid-abc ",
		}); err != nil {
			t.Fatal(err)
		}
		if env.access.buildClusterCalls != 1 || env.access.resolverCalls != 0 {
			t.Fatalf("应走 RequireAdminForMachineBuildConfig 而非 resolver=%d,%d", env.access.buildClusterCalls, env.access.resolverCalls)
		}
		if len(env.pruneCalls) != 1 || env.pruneCalls[0].clusterID != "cluster-default" {
			t.Fatalf("中继集群=%#v", env.pruneCalls)
		}
		if got := env.pruneCalls[0].req.GetMachineName(); got != "node-1" {
			t.Fatalf("machine_name 未修剪=%q", got)
		}
		if got := env.pruneCalls[0].req.GetExpectedNodeUid(); got != "uid-abc" {
			t.Fatalf("expected_node_uid 未透传=%q", got)
		}
		if len(env.audit.pruneCalls) != 1 || env.audit.pruneCalls[0].machineName != "node-1" || env.audit.pruneCalls[0].all {
			t.Fatalf("审计=%#v", env.audit.pruneCalls)
		}
	})

	t.Run("非默认cluster_id解析为指定集群", func(t *testing.T) {
		var resolverWrites []bool
		env := newTestEnv(t, withResolver(func(_ context.Context, _ authorization.Principal, clusterID string, write bool) (string, error) {
			if clusterID != "cluster-b" {
				t.Fatalf("resolver 收到=%q", clusterID)
			}
			resolverWrites = append(resolverWrites, write)
			return "resolved-b", nil
		}))
		if _, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{
			ClusterId: "cluster-b", MachineName: "node-1", ExpectedNodeUid: "uid-b",
		}); err != nil {
			t.Fatal(err)
		}
		if env.access.buildClusterCalls != 0 || env.access.resolverCalls != 1 {
			t.Fatalf("不应走默认 gate=%d,%d", env.access.buildClusterCalls, env.access.resolverCalls)
		}
		if len(env.pruneCalls) != 1 || env.pruneCalls[0].clusterID != "resolved-b" {
			t.Fatalf("中继集群=%#v", env.pruneCalls)
		}
		if got := env.pruneCalls[0].req.GetExpectedNodeUid(); got != "uid-b" {
			t.Fatalf("expected_node_uid=%q", env.pruneCalls[0].req.GetExpectedNodeUid())
		}
		if len(resolverWrites) != 1 || !resolverWrites[0] {
			t.Fatalf("写操作应以 write=true 解析=%#v", resolverWrites)
		}
		if len(env.audit.pruneCalls) != 1 {
			t.Fatalf("成功后应写审计=%#v", env.audit.pruneCalls)
		}
	})

	t.Run("非默认cluster_id且未接线resolver时失败封闭", func(t *testing.T) {
		env := newTestEnv(t) // ResolveAdminCluster nil
		_, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{
			ClusterId: "cluster-b", MachineName: "node-1",
		})
		if !errors.Is(err, ErrClusterSelectorUnsupported) {
			t.Fatalf("应失败封闭=%v", err)
		}
		// Fail closed means the default cluster gate AND the worker relay are
		// both untouched: the request is never silently rerouted.
		if env.access.buildClusterCalls != 0 || len(env.pruneCalls) != 0 {
			t.Fatalf("不得触碰默认集群=%d,%d", env.access.buildClusterCalls, len(env.pruneCalls))
		}
		if len(env.audit.pruneCalls) != 0 {
			t.Fatalf("失败封闭不应写审计=%#v", env.audit.pruneCalls)
		}
	})
}

// TestPruneBuildCacheWorkerErrorCodesAndAuditSkipped pins the worker
// error-code mapping and that failures never write audit rows.
func TestPruneBuildCacheWorkerErrorCodesAndAuditSkipped(t *testing.T) {
	for code, sentinel := range map[string]error{
		"INVALID_ARGUMENT":    ErrInvalidArgument,
		"NOT_FOUND":           ErrNotFound,
		"FORBIDDEN":           ErrForbidden,
		"CONFLICT":            ErrPreconditionFailed,
		"FAILED_PRECONDITION": ErrPreconditionFailed,
		"PRECONDITION_FAILED": ErrPreconditionFailed,
		"UNAVAILABLE":         ErrUnavailable,
	} {
		env := newTestEnv(t)
		env.stubPrune(func() (*platformv1.WorkerBuildCachePruneResponse, error) {
			return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: code, Message: "worker拒绝"}, nil
		})
		_, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{MachineName: "node-1"})
		if !errors.Is(err, sentinel) {
			t.Fatalf("%s 未映射=%v", code, err)
		}
		// UNAVAILABLE deliberately degrades to a fixed generic hint without the
		// worker message; the other three embed it verbatim.
		if code != "UNAVAILABLE" && !strings.Contains(err.Error(), "worker拒绝") {
			t.Fatalf("worker message 未保留=%v", err)
		}
		if len(env.audit.pruneCalls) != 0 {
			t.Fatalf("失败不应写审计=%#v", env.audit.pruneCalls)
		}
	}

	// Relay failure degrades to Unavailable; deadline keeps its original text.
	env := newTestEnv(t)
	env.stubPrune(func() (*platformv1.WorkerBuildCachePruneResponse, error) {
		return nil, context.DeadlineExceeded
	})
	_, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{MachineName: "node-1"})
	if !errors.Is(err, ErrDeadlineExceeded) || err.Error() != context.DeadlineExceeded.Error() {
		t.Fatalf("超时应保留原文=%v", err)
	}
	if len(env.audit.pruneCalls) != 0 {
		t.Fatalf("离线失败不应写审计=%#v", env.audit.pruneCalls)
	}

	// Machine name bounds: empty is allowed (all-machine prune), >253 is not.
	env = newTestEnv(t)
	if _, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{MachineName: strings.Repeat("a", 254)}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("超长机器名=%v", err)
	}
	if len(env.pruneCalls) != 0 {
		t.Fatalf("非法输入不应触发中继=%d", len(env.pruneCalls))
	}
}

// TestConfigureClusterMachineBuildForwarding pins cluster_id and
// expected_node_uid forwarding plus audit-after-confirmation semantics.
func TestConfigureClusterMachineBuildForwarding(t *testing.T) {
	var configureResolverWrites []bool
	env := newTestEnv(t, withResolver(func(_ context.Context, _ authorization.Principal, _ string, write bool) (string, error) {
		configureResolverWrites = append(configureResolverWrites, write)
		return "resolved-b", nil
	}))
	env.stubConfigure(func() (*platformv1.WorkerMachineBuildConfigResponse, error) {
		return &platformv1.WorkerMachineBuildConfigResponse{Machine: &platformv1.ClusterMachine{Name: "node-1"}}, nil
	})
	req := machineBuildInput()
	req.ClusterId = "cluster-b"
	req.ExpectedNodeUid = " node-uid-9 "
	if _, err := env.service.ConfigureClusterMachineBuild(context.Background(), principal, req); err != nil {
		t.Fatal(err)
	}
	if len(env.configureCalls) != 1 || env.configureCalls[0].clusterID != "resolved-b" {
		t.Fatalf("中继=%#v", env.configureCalls)
	}
	if len(configureResolverWrites) != 1 || !configureResolverWrites[0] {
		t.Fatalf("机器构建配置应以 write=true 解析=%#v", configureResolverWrites)
	}
	relayed := env.configureCalls[0].req
	if relayed.GetMachineName() != "node-1" || relayed.GetBuildRole() != "DEDICATED" || relayed.GetConcurrencyMode() != "MANUAL" || relayed.GetManualConcurrency() != 2 {
		t.Fatalf("配置透传=%#v", relayed)
	}
	if relayed.GetExpectedNodeUid() != "node-uid-9" {
		t.Fatalf("expected_node_uid=%q", relayed.GetExpectedNodeUid())
	}
	if len(env.audit.buildCfgCalls) != 1 || env.audit.buildCfgCalls[0].machineName != "node-1" || env.audit.buildCfgCalls[0].manual != 2 {
		t.Fatalf("审计=%#v", env.audit.buildCfgCalls)
	}

	// Worker-reported failures skip the audit.
	for code, sentinel := range map[string]error{
		"FORBIDDEN":           ErrForbidden,
		"NOT_FOUND":           ErrNotFound,
		"INVALID_ARGUMENT":    ErrInvalidArgument,
		"CONFLICT":            ErrPreconditionFailed,
		"FAILED_PRECONDITION": ErrPreconditionFailed,
		"PRECONDITION_FAILED": ErrPreconditionFailed,
		"UNAVAILABLE":         ErrUnavailable,
	} {
		env.stubConfigure(func() (*platformv1.WorkerMachineBuildConfigResponse, error) {
			return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: code, Message: "worker拒绝"}, nil
		})
		if _, err := env.service.ConfigureClusterMachineBuild(context.Background(), principal, machineBuildInput()); !errors.Is(err, sentinel) {
			t.Fatalf("%s 未映射=%v", code, err)
		}
	}
	// Missing machine snapshot fails closed as Unavailable.
	env.stubConfigure(func() (*platformv1.WorkerMachineBuildConfigResponse, error) {
		return &platformv1.WorkerMachineBuildConfigResponse{}, nil
	})
	if _, err := env.service.ConfigureClusterMachineBuild(context.Background(), principal, machineBuildInput()); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("缺快照=%v", err)
	}
	if len(env.audit.buildCfgCalls) != 1 { // only the initial success audited
		t.Fatalf("失败不应写审计=%#v", env.audit.buildCfgCalls)
	}

	// Input validation stays ahead of any relay.
	env = newTestEnv(t)
	bad := machineBuildInput()
	bad.BuildRole = "SOMETHING"
	if _, err := env.service.ConfigureClusterMachineBuild(context.Background(), principal, bad); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("非法角色=%v", err)
	}
	bad = machineBuildInput()
	bad.ManualConcurrency = 33
	if _, err := env.service.ConfigureClusterMachineBuild(context.Background(), principal, bad); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("超限并发=%v", err)
	}
	if len(env.configureCalls) != 0 || len(env.audit.buildCfgCalls) != 0 {
		t.Fatalf("非法输入不应中继或审计=%d,%d", len(env.configureCalls), len(env.audit.buildCfgCalls))
	}
}

// TestConfigureAndPruneFailClosedOnUnknownWorkerCodes pins that an unknown
// non-empty worker error code fails closed with ErrUnavailable (surfacing the
// code) and records zero audit rows: an unconfirmed relay is never a success.
func TestConfigureAndPruneFailClosedOnUnknownWorkerCodes(t *testing.T) {
	for _, code := range []string{"RATE_LIMITED", "CODE_X"} {
		t.Run("PruneBuildCache/"+code, func(t *testing.T) {
			env := newTestEnv(t)
			env.stubPrune(func() (*platformv1.WorkerBuildCachePruneResponse, error) {
				return &platformv1.WorkerBuildCachePruneResponse{ErrorCode: code, Message: "worker拒绝"}, nil
			})
			_, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{MachineName: "node-1"})
			if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), code) {
				t.Fatalf("未知码应失败封闭并带码=%v", err)
			}
			if len(env.audit.pruneCalls) != 0 {
				t.Fatalf("未知码不应写审计=%#v", env.audit.pruneCalls)
			}
		})
		t.Run("ConfigureClusterMachineBuild/"+code, func(t *testing.T) {
			env := newTestEnv(t)
			env.stubConfigure(func() (*platformv1.WorkerMachineBuildConfigResponse, error) {
				return &platformv1.WorkerMachineBuildConfigResponse{ErrorCode: code, Message: "worker拒绝"}, nil
			})
			_, err := env.service.ConfigureClusterMachineBuild(context.Background(), principal, machineBuildInput())
			if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), code) {
				t.Fatalf("未知码应失败封闭并带码=%v", err)
			}
			if len(env.audit.buildCfgCalls) != 0 {
				t.Fatalf("未知码不应写审计=%#v", env.audit.buildCfgCalls)
			}
		})
	}
}

// TestListClusterMachinesForwarding pins cluster forwarding and the soft
// reason contract for the read-only machine report.
func TestListClusterMachinesForwarding(t *testing.T) {
	t.Run("转发指定集群", func(t *testing.T) {
		var listResolverWrites []bool
		env := newTestEnv(t, withResolver(func(_ context.Context, _ authorization.Principal, _ string, write bool) (string, error) {
			listResolverWrites = append(listResolverWrites, write)
			return "resolved-b", nil
		}))
		_, err := env.service.ListClusterMachines(context.Background(), principal, "cluster-b")
		if err != nil {
			t.Fatal(err)
		}
		if env.machinesReports != 1 {
			t.Fatalf("应读取一次报告=%d", env.machinesReports)
		}
		if env.access.resolverClusterIDs[len(env.access.resolverClusterIDs)-1] != "cluster-b" {
			t.Fatalf("resolver 入参=%#v", env.access.resolverClusterIDs)
		}
		if len(listResolverWrites) != 1 || listResolverWrites[0] {
			t.Fatalf("只读列表应以 write=false 解析=%#v", listResolverWrites)
		}
	})
	t.Run("空cluster_id默认集群", func(t *testing.T) {
		env := newTestEnv(t)
		if _, err := env.service.ListClusterMachines(context.Background(), principal, ""); err != nil {
			t.Fatal(err)
		}
		if env.access.readClusterCalls != 1 {
			t.Fatalf("应走 RequireAdminReadCluster=%d", env.access.readClusterCalls)
		}
	})
	t.Run("未配置策略降级为软原因", func(t *testing.T) {
		env := newTestEnv(t)
		env.access.readClusterErr = authorization.ErrNotFound
		resp, err := env.service.ListClusterMachines(context.Background(), principal, "")
		if err != nil {
			t.Fatal(err)
		}
		if resp.Reason != "请先接入集群并完成注册。" {
			t.Fatalf("软原因=%q", resp.Reason)
		}
	})
	t.Run("未接线resolver失败封闭", func(t *testing.T) {
		env := newTestEnv(t)
		_, err := env.service.ListClusterMachines(context.Background(), principal, "cluster-b")
		if !errors.Is(err, ErrClusterSelectorUnsupported) || env.machinesReports != 0 {
			t.Fatalf("应失败封闭=%v,%d", err, env.machinesReports)
		}
	})
}

type scopedAuditCapture struct {
	*stubAudit
	cluster, uid, machine string
	all                   bool
}

func (a *scopedAuditCapture) RecordBuildCachePruneAuditScoped(_ context.Context, _ authorization.Principal, cluster, uid, machine string, all bool, _ int, _ int64) error {
	a.cluster, a.uid, a.machine, a.all = cluster, uid, machine, all
	return nil
}
func TestPruneAuditUsesWorkerConfirmedUID(t *testing.T) {
	env := newTestEnv(t, withResolver(func(_ context.Context, _ authorization.Principal, id string, _ bool) (string, error) { return id, nil }))
	audit := &scopedAuditCapture{stubAudit: env.audit}
	env.service.audit = audit
	env.stubPrune(func() (*platformv1.WorkerBuildCachePruneResponse, error) {
		return &platformv1.WorkerBuildCachePruneResponse{Results: []*platformv1.BuildCachePruneTarget{{NodeUid: "confirmed"}}}, nil
	})
	for _, cluster := range []string{"a", "b"} {
		_, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{ClusterId: cluster, MachineName: "same-node", All: true})
		if err != nil {
			t.Fatal(err)
		}
		if audit.cluster != cluster || audit.uid != "confirmed" || audit.machine != "same-node" || !audit.all {
			t.Fatalf("audit: %+v", audit)
		}
	}
	_, err := env.service.PruneBuildCache(context.Background(), principal, &platformv1.PruneBuildCacheRequest{ClusterId: "b", All: false})
	if err != nil {
		t.Fatal(err)
	}
	if audit.machine != "" || audit.uid != "" || audit.all {
		t.Fatalf("fleet audit: %+v", audit)
	}
}
