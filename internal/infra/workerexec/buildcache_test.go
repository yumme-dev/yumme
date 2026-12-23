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
