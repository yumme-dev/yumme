package workergateway

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/infra/victoria"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

// usageFixture builds a structurally valid ClusterMachineUsage carrying a
// fresh RFC3339 SampledAt.
func usageFixture() *platformv1.ClusterMachineUsage {
	return &platformv1.ClusterMachineUsage{
		CpuUtilization:       42.5,
		MemoryUsedBytes:      1000,
		MemoryCapacityBytes:  8000,
		DiskUsedBytes:        200,
		DiskCapacityBytes:    16000,
		NetworkRxBytesPerSec: 11,
		NetworkTxBytesPerSec: 22,
		SampledAt:            time.Now().UTC().Format(time.RFC3339),
	}
}

// machinesFixture builds a minimal valid one-machine report carrying usage.
func machinesFixture(usage *platformv1.ClusterMachineUsage) *platformv1.ClusterMachinesReport {
	return &platformv1.ClusterMachinesReport{Machines: []*platformv1.ClusterMachine{{
		Uid: "uid-node-1", Name: "node-1", Os: "linux", Arch: "amd64", KubeletVersion: "v1.31.0",
		Usage: usage,
	}}}
}

// Heartbeat-attached live usage is stored only when it stays inside the
// physical envelope: NaN/Inf or >100 percent CPU, negative counters, and
// corrupt timestamps must drop the whole report cleanly.
func TestStoreClusterMachinesValidatesUsage(t *testing.T) {
	t.Run("valid usage is accepted", func(t *testing.T) {
		gateway := &Gateway{sessions: map[string]*session{}}
		s := &session{ctx: context.Background(), identity: enrollment.Identity{ClusterID: "301"}}
		gateway.sessions["301"] = s
		gateway.storeClusterMachines(s, "cluster-uid", machinesFixture(usageFixture()))
		report, _ := gateway.ClusterMachines("301")
		if report == nil || len(report.Machines) != 1 || report.Machines[0].Usage == nil || report.Machines[0].Usage.CpuUtilization != 42.5 {
			t.Fatalf("合法 usage 应入库: %+v", report)
		}
	})

	invalid := map[string]*platformv1.ClusterMachineUsage{
		"NaN CPU":        func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.CpuUtilization = math.NaN(); return u }(),
		"Inf CPU":        func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.CpuUtilization = math.Inf(1); return u }(),
		"CPU over 100":   func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.CpuUtilization = 100.5; return u }(),
		"negative CPU":   func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.CpuUtilization = -0.1; return u }(),
		"negative mem":   func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.MemoryUsedBytes = -1; return u }(),
		"negative disk":  func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.DiskUsedBytes = -1; return u }(),
		"negative rx":    func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.NetworkRxBytesPerSec = -1; return u }(),
		"negative tx":    func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.NetworkTxBytesPerSec = -1; return u }(),
		"bad timestamp":  func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.SampledAt = "not-a-time"; return u }(),
		"unix timestamp": func() *platformv1.ClusterMachineUsage { u := usageFixture(); u.SampledAt = "1700000000"; return u }(),
	}
	for name, usage := range invalid {
		t.Run("rejects "+name, func(t *testing.T) {
			gateway := &Gateway{sessions: map[string]*session{}}
			s := &session{ctx: context.Background(), identity: enrollment.Identity{ClusterID: "301"}}
			gateway.sessions["301"] = s
			gateway.storeClusterMachines(s, "cluster-uid", machinesFixture(usage))
			if report, _ := gateway.ClusterMachines("301"); report != nil {
				t.Fatalf("非法 usage 应整份丢弃: %+v", report)
			}
		})
	}

	t.Run("usage without timestamp stays legal on the heartbeat path", func(t *testing.T) {
		gateway := &Gateway{sessions: map[string]*session{}}
		s := &session{ctx: context.Background(), identity: enrollment.Identity{ClusterID: "301"}}
		gateway.sessions["301"] = s
		usage := usageFixture()
		usage.SampledAt = ""
		gateway.storeClusterMachines(s, "cluster-uid", machinesFixture(usage))
		if report, _ := gateway.ClusterMachines("301"); report == nil || report.Machines[0].Usage == nil {
			t.Fatal("空 SampledAt 在心跳路径应视为合法（实时快照可省略时间戳）")
		}
	})
}

// IngestNodeMetricBatch persists validated node samples scoped by the
// authenticated cluster and rejects forged UIDs, oversize batches and
// structurally invalid samples.
func TestIngestNodeMetricBatch(t *testing.T) {
	ctx := context.Background()
	clusterUID := "uid-cluster-301"

	validSample := func() *platformv1.WorkerNodeMetricSample {
		return &platformv1.WorkerNodeMetricSample{MachineUid: "uid-node-1", MachineName: "node-1", Usage: usageFixture()}
	}

	t.Run("writes samples scoped by cluster", func(t *testing.T) {
		store := victoria.NewMemoryStore(1024)
		batch := &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{validSample()}}
		if err := IngestNodeMetricBatch(ctx, "301", clusterUID, batch, store); err != nil {
			t.Fatalf("合法批次应入库: %v", err)
		}
		samples, err := store.QueryNodeMetrics(ctx, victoria.NodeMetricQuery{ClusterID: "301", MachineName: "node-1"})
		if err != nil || len(samples) != 1 {
			t.Fatalf("应能按集群与机器查询到样本: %d %v", len(samples), err)
		}
		sample := samples[0]
		if sample.ClusterID != "301" || sample.MachineUID != "uid-node-1" || sample.CPUUtilization != 42.5 {
			t.Fatalf("样本字段应与批次一致: %+v", sample)
		}
		// The ingested SampledAt must round-trip through the stored sample.
		if want, _ := time.Parse(time.RFC3339, sample.SampledAt.Format(time.RFC3339)); !sample.SampledAt.Equal(want) {
			t.Fatalf("采样时间应保留: %v", sample.SampledAt)
		}
		// Other clusters see nothing.
		if other, _ := store.QueryNodeMetrics(ctx, victoria.NodeMetricQuery{ClusterID: "999"}); len(other) != 0 {
			t.Fatalf("其他集群不得读到样本: %v", other)
		}
	})

	t.Run("forged cluster node uid is rejected", func(t *testing.T) {
		if err := IngestNodeMetricBatch(ctx, "301", clusterUID, &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: "uid-somewhere-else", Samples: []*platformv1.WorkerNodeMetricSample{validSample()}}, victoria.NewMemoryStore(1024)); !errors.Is(err, workerprotocol.ErrProtocol) {
			t.Fatalf("伪造 cluster_node_uid 应拒绝: %v", err)
		}
	})

	t.Run("oversize batch is rejected", func(t *testing.T) {
		samples := make([]*platformv1.WorkerNodeMetricSample, workerprotocol.ClusterMachineLimit+1)
		for i := range samples {
			samples[i] = validSample()
		}
		if err := IngestNodeMetricBatch(ctx, "301", clusterUID, &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: clusterUID, Samples: samples}, victoria.NewMemoryStore(1024)); !errors.Is(err, workerprotocol.ErrProtocol) {
			t.Fatalf("超限批次应拒绝: %v", err)
		}
	})

	t.Run("invalid samples are rejected", func(t *testing.T) {
		cases := map[string]*platformv1.WorkerNodeMetricBatch{
			"nil usage":     {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{{MachineUid: "u", MachineName: "n"}}},
			"empty uid":     {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{{MachineName: "n", Usage: usageFixture()}}},
			"oversize uid":  {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{{MachineUid: strings.Repeat("u", 257), MachineName: "n", Usage: usageFixture()}}},
			"empty name":    {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{{MachineUid: "u", Usage: usageFixture()}}},
			"oversize name": {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{{MachineUid: "u", MachineName: strings.Repeat("n", 254), Usage: usageFixture()}}},
			"nil sample":    {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{nil}},
			// Unlike heartbeat usage, ingested samples REQUIRE a timestamp.
			"missing timestamp": {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{func() *platformv1.WorkerNodeMetricSample { s := validSample(); s.Usage.SampledAt = ""; return s }()}},
			"bad timestamp": {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{func() *platformv1.WorkerNodeMetricSample {
				s := validSample()
				s.Usage.SampledAt = "yesterday"
				return s
			}()}},
			"NaN usage": {ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{func() *platformv1.WorkerNodeMetricSample {
				s := validSample()
				s.Usage.CpuUtilization = math.NaN()
				return s
			}()}},
		}
		for name, batch := range cases {
			t.Run(name, func(t *testing.T) {
				if err := IngestNodeMetricBatch(ctx, "301", clusterUID, batch, victoria.NewMemoryStore(1024)); !errors.Is(err, workerprotocol.ErrProtocol) {
					t.Fatalf("非法样本应拒绝: %v", err)
				}
			})
		}
	})

	t.Run("nil batch and empty cluster are rejected", func(t *testing.T) {
		if err := IngestNodeMetricBatch(ctx, "301", clusterUID, nil, victoria.NewMemoryStore(1024)); !errors.Is(err, workerprotocol.ErrProtocol) {
			t.Fatalf("nil batch 应拒绝: %v", err)
		}
		if err := IngestNodeMetricBatch(ctx, "", clusterUID, &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: clusterUID}, victoria.NewMemoryStore(1024)); !errors.Is(err, workerprotocol.ErrProtocol) {
			t.Fatalf("空 clusterID 应拒绝: %v", err)
		}
	})

	t.Run("nil sink and empty samples are no-ops", func(t *testing.T) {
		if err := IngestNodeMetricBatch(ctx, "301", clusterUID, &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: clusterUID, Samples: []*platformv1.WorkerNodeMetricSample{validSample()}}, nil); err != nil {
			t.Fatalf("nil sink 应为 no-op: %v", err)
		}
		if err := IngestNodeMetricBatch(ctx, "301", clusterUID, &platformv1.WorkerNodeMetricBatch{ClusterNodeUid: clusterUID}, victoria.NewMemoryStore(1024)); err != nil {
			t.Fatalf("空批次应为 no-op: %v", err)
		}
	})
}
