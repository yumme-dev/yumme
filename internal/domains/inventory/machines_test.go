package inventory

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

// readOnlyBearer builds a bearer principal over the instance admin user whose
// token only carries platform:read, proving the write=false / write=true gate
// difference inside ResolveAdminCluster.
func readOnlyBearer(t *testing.T, env testEnvironment) authorization.Principal {
	t.Helper()
	token := model.AccessToken{ID: "511", UserID: env.root.UserID, Name: "只读凭证", TokenHash: strings.Repeat("ef", 32), AuthVersion: 1, Scopes: []string{authscope.ScopePlatformRead}, ExpiresAt: time.Now().Add(time.Hour)}
	if err := env.db.Create(&token).Error; err != nil {
		t.Fatal(err)
	}
	return authorization.Principal{UserID: env.root.UserID, AuthVersion: 1, TokenID: token.ID, Audience: "inventory-test"}
}

// ResolveAdminCluster mirrors the platformops.Config.ResolveAdminCluster
// callback contract: empty/whitespace resolves the default environment's
// runtime cluster, an explicit ID must be a valid resource ID referencing an
// existing clusters row, and every path requires the global-admin gate
// (platform:write when write, platform:read otherwise).
func TestResolveAdminCluster(t *testing.T) {
	env := setup(t)
	cluster, _, _ := configure(t, env)
	ctx := context.Background()

	t.Run("empty resolves default environment cluster", func(t *testing.T) {
		for _, input := range []string{"", "   "} {
			resolved, err := env.service.ResolveAdminCluster(ctx, env.root, input, true)
			if err != nil {
				t.Fatalf("clusterID=%q 应解析默认集群: %v", input, err)
			}
			if resolved != cluster.ID {
				t.Fatalf("clusterID=%q 应返回默认集群 %s，实际 %s", input, cluster.ID, resolved)
			}
		}
	})

	t.Run("explicit valid cluster is echoed", func(t *testing.T) {
		resolved, err := env.service.ResolveAdminCluster(ctx, env.root, cluster.ID, true)
		if err != nil || resolved != cluster.ID {
			t.Fatalf("应原样返回已授权集群: %s %v", resolved, err)
		}
	})

	t.Run("missing cluster is ErrNotFound", func(t *testing.T) {
		if _, err := env.service.ResolveAdminCluster(ctx, env.root, "999999", true); !errors.Is(err, authorization.ErrNotFound) {
			t.Fatalf("不存在的集群应回 ErrNotFound: %v", err)
		}
	})

	t.Run("malformed cluster id is ErrInvalid", func(t *testing.T) {
		for _, input := range []string{"not-an-id", "cluster-a", "-1"} {
			if _, err := env.service.ResolveAdminCluster(ctx, env.root, input, true); !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("clusterID=%q 应回 ErrInvalid: %v", input, err)
			}
		}
	})

	t.Run("non admin is denied for both scopes", func(t *testing.T) {
		for _, p := range []authorization.Principal{env.admin, env.viewer} {
			if _, err := env.service.ResolveAdminCluster(ctx, p, cluster.ID, true); !errors.Is(err, authorization.ErrDenied) {
				t.Fatalf("非全局管理员 write 应被拒: %v", err)
			}
			if _, err := env.service.ResolveAdminCluster(ctx, p, "", false); !errors.Is(err, authorization.ErrDenied) {
				t.Fatalf("非全局管理员 read 应被拒: %v", err)
			}
		}
	})

	t.Run("read scope satisfies write=false but not write=true", func(t *testing.T) {
		p := readOnlyBearer(t, env)
		resolved, err := env.service.ResolveAdminCluster(ctx, p, "", false)
		if err != nil || resolved != cluster.ID {
			t.Fatalf("platform:read 应回读默认集群: %s %v", resolved, err)
		}
		_, err = env.service.ResolveAdminCluster(ctx, p, cluster.ID, true)
		var scopeErr authorization.ScopeDeniedError
		if !errors.As(err, &scopeErr) {
			t.Fatalf("platform:read 不足以执行 write 解析，应回 scope 拒绝: %v", err)
		}
	})
}

// QueryClusterNodeMetrics authorizes through ResolveAdminCluster, validates
// the machine name shape and the fixed trend windows, degrades to an empty
// slice when node metric storage is disabled, and passes a correctly scoped
// query into the metric store.
func TestQueryClusterNodeMetrics(t *testing.T) {
	env := setup(t)
	cluster, _, _ := configure(t, env)
	ctx := context.Background()

	other, err := env.service.CreateCluster(ctx, env.root, ClusterInput{Name: "另一集群", WorkerID: "worker-2", Capacity: 1})
	if err != nil {
		t.Fatal(err)
	}

	store := victoria.NewMemoryStore(1024)
	sampled := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Millisecond)
	if err := store.WriteNodeMetric(ctx,
		victoria.NodeMetricSample{ClusterID: cluster.ID, MachineUID: "uid-node-1", MachineName: "node-1", CPUUtilization: 12.5, MemoryUsedBytes: 1000, MemoryCapacityBytes: 8000, SampledAt: sampled},
		victoria.NodeMetricSample{ClusterID: other.ID, MachineUID: "uid-node-2", MachineName: "node-1", CPUUtilization: 99, MemoryUsedBytes: 7, MemoryCapacityBytes: 9, SampledAt: sampled},
		victoria.NodeMetricSample{ClusterID: cluster.ID, MachineUID: "uid-node-1", MachineName: "node-1", CPUUtilization: 30, SampledAt: sampled.Add(-30 * time.Minute)},
	); err != nil {
		t.Fatal(err)
	}

	t.Run("window mapping bounds the query", func(t *testing.T) {
		cases := []struct {
			window     string
			wantCount  int
			wantCPU    float64
			wantOldest time.Duration
		}{
			// The 30-minute-old sample (CPU 30) falls outside every window
			// boundary except where noted; the 5-minute sample always matches.
			{window: "1h", wantCount: 2, wantCPU: 30},
			{window: "6h", wantCount: 2, wantCPU: 30},
			{window: "24h", wantCount: 2, wantCPU: 30},
			{window: "7d", wantCount: 2, wantCPU: 30},
		}
		for _, tc := range cases {
			samples, err := env.service.QueryClusterNodeMetrics(ctx, env.root, store, cluster.ID, "node-1", tc.window)
			if err != nil {
				t.Fatalf("window=%s 查询失败: %v", tc.window, err)
			}
			if len(samples) != tc.wantCount {
				t.Fatalf("window=%s 应返回 %d 条本集群样本，实际 %d", tc.window, tc.wantCount, len(samples))
			}
			// Results are scoped to cluster.ID: the same machine name in the
			// other cluster (CPU 99) must never leak in.
			for _, sample := range samples {
				if sample.ClusterID != cluster.ID || sample.MachineName != "node-1" {
					t.Fatalf("样本应限定在集群 %s/node-1: %+v", cluster.ID, sample)
				}
			}
			oldest := samples[0]
			if oldest.CPUUtilization != 30 || time.Since(oldest.SampledAt) < 25*time.Minute {
				t.Fatalf("窗口应包含 30 分钟前样本（升序第一条）: %+v", oldest)
			}
		}
	})

	t.Run("empty window defaults to 1h", func(t *testing.T) {
		samples, err := env.service.QueryClusterNodeMetrics(ctx, env.root, store, cluster.ID, "node-1", "")
		if err != nil || len(samples) != 2 {
			t.Fatalf("空窗口应默认 1h 并返回 2 条: %d %v", len(samples), err)
		}
	})

	t.Run("invalid window is ErrInvalid", func(t *testing.T) {
		for _, window := range []string{"5m", "1d", "48h", "7D", "hour"} {
			if _, err := env.service.QueryClusterNodeMetrics(ctx, env.root, store, cluster.ID, "node-1", window); !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("window=%q 应回 ErrInvalid: %v", window, err)
			}
		}
	})

	t.Run("invalid machine name is ErrInvalid", func(t *testing.T) {
		for _, name := range []string{"", "   ", "Bad_Node", strings.Repeat("a", 254), "-leading-dash"} {
			if _, err := env.service.QueryClusterNodeMetrics(ctx, env.root, store, cluster.ID, name, "1h"); !errors.Is(err, authorization.ErrInvalid) {
				t.Fatalf("machineName=%q 应回 ErrInvalid: %v", name, err)
			}
		}
	})

	t.Run("nil store degrades to empty samples", func(t *testing.T) {
		samples, err := env.service.QueryClusterNodeMetrics(ctx, env.root, nil, cluster.ID, "node-1", "1h")
		if err != nil || samples == nil || len(samples) != 0 {
			t.Fatalf("nil store 应返回空切片: %+v %v", samples, err)
		}
	})

	t.Run("non admin is denied", func(t *testing.T) {
		if _, err := env.service.QueryClusterNodeMetrics(ctx, env.viewer, store, cluster.ID, "node-1", "1h"); !errors.Is(err, authorization.ErrDenied) {
			t.Fatalf("非全局管理员应被拒: %v", err)
		}
	})

	t.Run("unknown cluster is ErrNotFound", func(t *testing.T) {
		if _, err := env.service.QueryClusterNodeMetrics(ctx, env.root, store, "999999", "node-1", "1h"); !errors.Is(err, authorization.ErrNotFound) {
			t.Fatalf("未知集群应回 ErrNotFound: %v", err)
		}
	})
}

func TestMachineAuditDistinguishesClustersAndScopes(t *testing.T) {
	env := setup(t)
	ctx := context.Background()
	for _, item := range []struct{ cluster, uid string }{{"101", "uid-a"}, {"202", "uid-b"}} {
		if err := env.service.RecordMachineBuildConfigAuditScoped(ctx, env.root, item.cluster, item.uid, "same-node", "SHARED", "AUTO", 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct{ cluster, uid string }{{"101", "uid-a"}, {"202", "uid-b"}} {
		if err := env.service.RecordBuildCachePruneAuditScoped(ctx, env.root, item.cluster, item.uid, "same-node", true, 1, 99); err != nil {
			t.Fatal(err)
		}
	}
	if err := env.service.RecordBuildCachePruneAuditScoped(ctx, env.root, "202", "", "", false, 2, 99); err != nil {
		t.Fatal(err)
	}
	var rows []model.AuditEvent
	if err := env.db.Where("action IN ?", []string{"instance.machine.build_config", "instance.buildkit.prune"}).Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 5 {
		t.Fatalf("audit rows = %d", len(rows))
	}
	for i, want := range []map[string]string{{"cluster_id": "101", "node_uid": "uid-a", "scope": "single"}, {"cluster_id": "202", "node_uid": "uid-b", "scope": "single"}, {"cluster_id": "101", "node_uid": "uid-a", "scope": "single"}, {"cluster_id": "202", "node_uid": "uid-b", "scope": "single"}, {"cluster_id": "202", "node_uid": "", "scope": "all"}} {
		for key, value := range want {
			if rows[i].Metadata[key] != value {
				t.Fatalf("row %d %s = %v", i, key, rows[i].Metadata[key])
			}
		}
	}
}
