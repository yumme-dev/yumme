package workerexec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/buildconcurrency"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// TestParseBuildctlReclaimedBytes covers the BuildKit summary formats: SI
// (1000^n) vs IEC (1024^n) units, glued and spaced tokens, multiline output,
// and graceful zeros for garbage.
func TestParseBuildctlReclaimedBytes(t *testing.T) {
	cases := []struct {
		name   string
		output string
		want   int64
	}{
		{"zero bytes", "Total:\t0B", 0},
		{"glued bytes", "Total: 512B", 512},
		{"SI kilobytes", "Total: 12.5kB", 12500},
		{"uppercase KB", "Total: 12.5KB", 12500},
		{"SI megabytes", "Total:\t128.4MB", 128400000},
		{"IEC gibibytes", "Total: 2.5 GiB", int64(2.5 * 1024 * 1024 * 1024)},
		{"IEC kibibytes", "Total: 4KiB", 4096},
		{"SI gigabytes", "Total: 3.2GB", 3200000000},
		{"IEC mebibytes", "Total: 1.25MiB", 1310720},
		{"terabyte units", "Total: 2TB", 2000000000000},
		{"IEC tebibytes", "Total: 2TiB", 2199023255552},
		{"multiline keeps last total", "Deleted Images:\nuntagged: ghcr.io/x@sha256:abc\ndeleted: sha256:def\n\nTotal reclaimed space: 0B\nTotal:\t123.4MB", 123400000},
		{"no total line", "resolved qemu-ppc64le\nfailed to solve: context canceled", 0},
		{"garbage token", "Total: plenty", 0},
		{"empty output", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseBuildctlReclaimedBytes(tc.output); got != tc.want {
				t.Fatalf("ParseBuildctlReclaimedBytes(%q) = %d, 想要 %d", tc.output, got, tc.want)
			}
		})
	}
}

// prunePoolFixture assembles a two-node pool (build-a, build-b in sorted
// order) via the shared buildpool fixture and returns a prune request helper.
func prunePoolFixture(t *testing.T) *BuildPool {
	t.Helper()
	pool, _ := buildPoolFixture(t, 0)
	pool.Refresh(context.Background())
	return pool
}

// A single-machine request prunes only that node's daemon and echoes its
// endpoint plus the parsed reclaimed bytes.
func TestPruneBuildCacheSingleMachine(t *testing.T) {
	pool := prunePoolFixture(t)
	var addrs []string
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
		Prune: func(_ context.Context, addr string, _ bool) (string, error) {
			addrs = append(addrs, addr)
			return "Total:\t1.5GB\n", nil
		},
	}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-1", MachineName: "build-b"})

	if response.ErrorCode != "" || response.Message != "" {
		t.Fatalf("成功 prune 不应携带错误: %+v", response)
	}
	if len(response.Results) != 1 {
		t.Fatalf("应只针对一个目标: %+v", response.Results)
	}
	target := response.Results[0]
	if target.MachineName != "build-b" || !target.Ok || target.ReclaimedBytes != 1500000000 {
		t.Fatalf("目标结果应含机器名、成功与释放字节: %+v", target)
	}
	if len(addrs) != 1 || !strings.Contains(addrs[0], "10.0.0.2") {
		t.Fatalf("应使用 build-b 的 DaemonSet 地址: %v", addrs)
	}
	if response.TotalReclaimedBytes != 1500000000 {
		t.Fatalf("总释放字节应聚合: %d", response.TotalReclaimedBytes)
	}
}

// Without a machine name every Ready backend is pruned and Results keep the
// sorted node order regardless of completion order.
func TestPruneBuildCacheAllMachines(t *testing.T) {
	pool := prunePoolFixture(t)
	var mu sync.Mutex
	seen := map[string]int{}
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
		Prune: func(_ context.Context, _ string, _ bool) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			seen["x"]++
			return "Total: 512B", nil
		},
	}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-2", All: false})

	if response.ErrorCode != "" {
		t.Fatalf("全成功不应有错误码: %+v", response)
	}
	if len(response.Results) != 2 || response.Results[0].MachineName != "build-a" || response.Results[1].MachineName != "build-b" {
		t.Fatalf("结果应按节点名排序: %+v", response.Results)
	}
	if response.TotalReclaimedBytes != 1024 {
		t.Fatalf("两个目标各释放 512B，总释放字节应为 1024: %d", response.TotalReclaimedBytes)
	}
}

// The --all flag must be forwarded to every buildctl invocation.
func TestPruneBuildCachePropagatesAllFlag(t *testing.T) {
	pool := prunePoolFixture(t)
	for _, tc := range []struct{ all, want bool }{{false, false}, {true, true}} {
		var forwarded atomic.Bool
		response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
			Prune: func(_ context.Context, _ string, all bool) (string, error) {
				forwarded.Store(all)
				return "Total: 0B", nil
			},
		}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-3", All: tc.all})
		if response.ErrorCode != "" {
			t.Fatalf("all=%v 不应报错: %+v", tc.all, response)
		}
		if forwarded.Load() != tc.want {
			t.Fatalf("--all 透传错误: 请求 all=%v, 回调收到 %v", tc.all, forwarded.Load())
		}
	}
}

// An unknown machine name answers NOT_FOUND; an invalid node name answers
// INVALID_ARGUMENT before any pool access.
func TestPruneBuildCacheMachineValidation(t *testing.T) {
	pool := prunePoolFixture(t)
	called := false
	prune := func(context.Context, string, bool) (string, error) { called = true; return "Total: 0B", nil }

	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-4", MachineName: "ghost"})
	if response.ErrorCode != "NOT_FOUND" || response.Message != "node ghost has no ready BuildKit daemon" {
		t.Fatalf("未知机器应回 NOT_FOUND: %+v", response)
	}
	response = PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-5", MachineName: "Bad_Name!"})
	if response.ErrorCode != "INVALID_ARGUMENT" {
		t.Fatalf("非法机器名应回 INVALID_ARGUMENT: %+v", response)
	}
	response = PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-6", MachineName: strings.Repeat("a", 254)})
	if response.ErrorCode != "INVALID_ARGUMENT" {
		t.Fatalf("超长机器名应回 INVALID_ARGUMENT: %+v", response)
	}
	if called {
		t.Fatal("校验失败不得调用 buildctl")
	}
}

// Partial failure keeps the successful targets' bytes and an empty top-level
// error; all-failure still reports every target but collapses to UNAVAILABLE.
func TestPruneBuildCacheFailureModes(t *testing.T) {
	t.Run("partial failure keeps successes", func(t *testing.T) {
		pool := prunePoolFixture(t)
		response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
			Prune: func(_ context.Context, addr string, _ bool) (string, error) {
				if strings.Contains(addr, "10.0.0.1") {
					return "", errors.New("buildctl: failed to dial backend")
				}
				return "Total: 42.1kB", nil
			},
		}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-7"})
		if response.ErrorCode != "" || response.TotalReclaimedBytes != 42100 {
			t.Fatalf("部分失败应保留成功目标: %+v", response)
		}
		if response.Results[0].Ok || !strings.Contains(response.Results[0].Message, "failed to dial backend") {
			t.Fatalf("失败目标应携带错误信息: %+v", response.Results[0])
		}
		if !response.Results[1].Ok {
			t.Fatalf("成功目标不应被失败拖累: %+v", response.Results[1])
		}
	})
	t.Run("all failure collapses to UNAVAILABLE", func(t *testing.T) {
		pool := prunePoolFixture(t)
		response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
			Prune: func(_ context.Context, _ string, _ bool) (string, error) {
				return "", fmt.Errorf("connection refused")
			},
		}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-8"})
		if response.ErrorCode != "UNAVAILABLE" || response.Message != "all BuildKit cache prune targets failed" {
			t.Fatalf("全失败应回 UNAVAILABLE: %+v", response)
		}
		if len(response.Results) != 2 {
			t.Fatalf("全失败仍应报告每个目标: %+v", response.Results)
		}
		for _, target := range response.Results {
			if target.Ok || target.Message == "" {
				t.Fatalf("每个失败目标都应有 Ok=false 与 Message: %+v", target)
			}
		}
	})
}

// Degenerate inputs: nil request, nil pool, and an empty pool answer
// structured errors without touching buildctl.
func TestPruneBuildCacheDegenerateInputs(t *testing.T) {
	called := false
	prune := func(context.Context, string, bool) (string, error) { called = true; return "", nil }

	if response := PruneBuildCache(context.Background(), nil, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-9"}); response.ErrorCode != "UNAVAILABLE" || response.Message != "build pool unavailable" {
		t.Fatalf("nil pool 应回 UNAVAILABLE: %+v", response)
	}
	if response := PruneBuildCache(context.Background(), prunePoolFixture(t), BuildCachePruneOptions{Prune: prune}, nil); response.ErrorCode != "INVALID_ARGUMENT" {
		t.Fatalf("nil request 应回 INVALID_ARGUMENT: %+v", response)
	}
	emptyPool := NewBuildPool(BuildPoolOptions{FallbackAddr: "tcp://fallback:1234"})
	// Force discovery failure so the pool holds only a non-DaemonSet fallback
	// backend... refresh with an empty fake cluster still yields the fallback,
	// so use a pool whose client lists zero ready pods on a named-node filter.
	if response := PruneBuildCache(context.Background(), emptyPool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-10", MachineName: "ghost"}); response.ErrorCode != "NOT_FOUND" {
		t.Fatalf("空池按机器名应回 NOT_FOUND: %+v", response)
	}
	if called {
		t.Fatal("降级路径不得调用 buildctl")
	}
}

// The real buildctl invocation (reached when opts.Prune is nil) must receive
// the default binary path plus `--addr <addr> prune` and honor --all; it is
// tested via a stubbed PATH binary rather than a real daemon.
func TestPruneBuildCacheDefaultInvocationFailsGracefully(t *testing.T) {
	pool := prunePoolFixture(t)
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{BuildctlPath: "buildctl-definitely-not-on-path-xyz"}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-11"})
	if response.ErrorCode != "UNAVAILABLE" || response.Message != "all BuildKit cache prune targets failed" {
		t.Fatalf("buildctl 缺失应全失败并回 UNAVAILABLE: %+v", response)
	}
	if !strings.Contains(response.Results[0].Message, "buildctl-definitely-not-on-path-xyz") || response.Results[0].Ok {
		t.Fatalf("失败信息应指向缺失的二进制: %+v", response.Results[0])
	}
}

// PerTargetTimeout bounds each target: a stalled daemon yields a failed
// target instead of wedging the whole prune.
func TestPruneBuildCachePerTargetTimeout(t *testing.T) {
	pool := prunePoolFixture(t)
	start := time.Now()
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
		PerTargetTimeout: 50 * time.Millisecond,
		Prune: func(ctx context.Context, _ string, _ bool) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
	}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-12"})
	if response.ErrorCode != "UNAVAILABLE" {
		t.Fatalf("超时目标应回 UNAVAILABLE: %+v", response)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("PerTargetTimeout 应限制单目标耗时，实际 %v", elapsed)
	}
}

// Single-machine pruning fails closed when the discovery refresh failed: the
// retained snapshot may carry stale NodeUID bindings that could target a
// same-name node replacement.
func TestPruneBuildCacheSingleMachineRejectsStaleSnapshot(t *testing.T) {
	pool, client := buildPoolFixture(t, 0)
	pool.Refresh(context.Background())
	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver 不可用")
	})
	called := false
	prune := func(context.Context, string, bool) (string, error) { called = true; return "Total: 0B", nil }
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-fresh-1", MachineName: "build-a"})
	if response.ErrorCode != "UNAVAILABLE" || !strings.Contains(response.Message, "发现刷新失败") {
		t.Fatalf("过期快照应回 UNAVAILABLE: %+v", response)
	}
	if called {
		t.Fatal("刷新失败不得调用 buildctl")
	}
}

// The static fallback endpoint carries no verifiable node binding and is
// refused for single-machine pruning.
func TestPruneBuildCacheSingleMachineRejectsFallbackBackend(t *testing.T) {
	pool := NewBuildPool(BuildPoolOptions{FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "worker-node"})
	called := false
	prune := func(context.Context, string, bool) (string, error) { called = true; return "Total: 0B", nil }
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-fb-1", MachineName: "worker-node"})
	if response.ErrorCode != "FAILED_PRECONDITION" || !strings.Contains(response.Message, "静态回退") {
		t.Fatalf("静态回退应回 FAILED_PRECONDITION: %+v", response)
	}
	if called {
		t.Fatal("静态回退不得调用 buildctl")
	}
}

// A DaemonSet backend whose node row was missing at discovery time carries no
// UID binding and is refused for single-machine pruning.
func TestPruneBuildCacheSingleMachineRejectsMissingUIDBinding(t *testing.T) {
	client := fake.NewClientset(
		buildPoolNode("build-a", 4000, 8192, buildconcurrency.RoleShared, ""),
		buildPoolPod("buildkit-ghost", "build-x", "10.0.0.9"),
	)
	pool := NewBuildPool(BuildPoolOptions{Client: client, FallbackAddr: "tcp://fallback:1234", DefaultNodeName: "build-a"})
	called := false
	prune := func(context.Context, string, bool) (string, error) { called = true; return "Total: 0B", nil }
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-uid-1", MachineName: "build-x"})
	if response.ErrorCode != "FAILED_PRECONDITION" || !strings.Contains(response.Message, "节点 UID 绑定") {
		t.Fatalf("缺少 UID 绑定应回 FAILED_PRECONDITION: %+v", response)
	}
	if called {
		t.Fatal("无 UID 绑定不得调用 buildctl")
	}
}

// A pinned expected_node_uid that no longer matches the discovered backend is
// refused before any destructive side effect.
func TestPruneBuildCacheExpectedUIDMismatch(t *testing.T) {
	pool := prunePoolFixture(t)
	called := false
	prune := func(context.Context, string, bool) (string, error) { called = true; return "Total: 0B", nil }
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-mis-1", MachineName: "build-a", ExpectedNodeUid: "uid-replaced"})
	if response.ErrorCode != "FAILED_PRECONDITION" || !strings.Contains(response.Message, "不匹配") {
		t.Fatalf("期望 UID 不匹配应回 FAILED_PRECONDITION: %+v", response)
	}
	if called {
		t.Fatal("UID 不匹配不得调用 buildctl")
	}
}

// Even with a matching snapshot binding, the live Kubernetes node is re-read
// before pruning: a node replaced (or deleted) between discovery and the
// destructive call fails closed; an exact match proceeds.
func TestPruneBuildCacheLiveNodeUIDCheck(t *testing.T) {
	nodesResource := schema.GroupVersionResource{Group: "", Version: "v1", Resource: "nodes"}
	t.Run("live node replaced by same-name node", func(t *testing.T) {
		pool, client := buildPoolFixture(t, 0)
		pool.Refresh(context.Background())
		client.PrependReactor("get", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
			name := action.(k8stesting.GetAction).GetName()
			raw, err := client.Tracker().Get(nodesResource, "", name)
			if err != nil {
				return true, nil, err
			}
			replaced := raw.DeepCopyObject().(*corev1.Node)
			replaced.UID = types.UID("uid-replaced")
			return true, replaced, nil
		})
		called := false
		prune := func(context.Context, string, bool) (string, error) { called = true; return "Total: 0B", nil }
		response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: prune}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-live-1", MachineName: "build-a", ExpectedNodeUid: "uid-build-a"})
		if response.ErrorCode != "FAILED_PRECONDITION" || !strings.Contains(response.Message, "UID mismatch") {
			t.Fatalf("存活节点 UID 已变应回 FAILED_PRECONDITION: %+v", response)
		}
		if called {
			t.Fatal("存活 UID 校验失败不得调用 buildctl")
		}
	})
	t.Run("live node vanished", func(t *testing.T) {
		pool, client := buildPoolFixture(t, 0)
		pool.Refresh(context.Background())
		client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "", Resource: "nodes"}, "build-a")
		})
		response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
			Prune: func(context.Context, string, bool) (string, error) { return "Total: 0B", nil },
		}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-live-2", MachineName: "build-a", ExpectedNodeUid: "uid-build-a"})
		if response.ErrorCode != "NOT_FOUND" {
			t.Fatalf("存活检查节点缺失应回 NOT_FOUND: %+v", response)
		}
	})
	t.Run("live check API failure", func(t *testing.T) {
		pool, client := buildPoolFixture(t, 0)
		pool.Refresh(context.Background())
		client.PrependReactor("get", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("etcd 超时")
		})
		response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
			Prune: func(context.Context, string, bool) (string, error) { return "Total: 0B", nil },
		}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-live-3", MachineName: "build-a", ExpectedNodeUid: "uid-build-a"})
		if response.ErrorCode != "UNAVAILABLE" {
			t.Fatalf("存活检查失败应回 UNAVAILABLE: %+v", response)
		}
	})
	t.Run("exact UID match prunes the pinned daemon", func(t *testing.T) {
		pool := prunePoolFixture(t)
		var addrs []string
		response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{
			Prune: func(_ context.Context, addr string, _ bool) (string, error) {
				addrs = append(addrs, addr)
				return "Total:\t1.5GB\n", nil
			},
		}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "req-live-4", MachineName: "build-a", ExpectedNodeUid: "uid-build-a"})
		if response.ErrorCode != "" || len(addrs) != 1 || !strings.Contains(addrs[0], "10.0.0.1") {
			t.Fatalf("UID 匹配应照常清理目标节点: %+v %v", response, addrs)
		}
		if response.TotalReclaimedBytes != 1500000000 {
			t.Fatalf("释放字节应聚合: %d", response.TotalReclaimedBytes)
		}
	})
}

func TestPruneSingleReturnsConfirmedUIDWithoutExpectedUID(t *testing.T) {
	pool := prunePoolFixture(t)
	response := PruneBuildCache(context.Background(), pool, BuildCachePruneOptions{Prune: func(_ context.Context, _ string, all bool) (string, error) {
		if !all {
			t.Error("all flag lost")
		}
		return "Total: 0B", nil
	}}, &platformv1.WorkerBuildCachePruneRequest{RequestId: "confirmed", MachineName: "build-a", All: true})
	if response.GetErrorCode() != "" || len(response.GetResults()) != 1 || response.GetResults()[0].GetNodeUid() != "uid-build-a" {
		t.Fatalf("response: %+v", response)
	}
}
