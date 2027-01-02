package workergateway

import (
	"math"
	"strings"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
)

func TestValidOptionalBoundedInt64(t *testing.T) {
	int64Ptr := func(v int64) *int64 { return &v }

	cases := []struct {
		name string
		val  *int64
		max  int64
		want bool
	}{
		{name: "nil cpu", val: nil, max: maxSystemComponentCPUMilli, want: true},
		{name: "zero cpu", val: int64Ptr(0), max: maxSystemComponentCPUMilli, want: true},
		{name: "max cpu", val: int64Ptr(maxSystemComponentCPUMilli), max: maxSystemComponentCPUMilli, want: true},
		{name: "cpu negative", val: int64Ptr(-1), max: maxSystemComponentCPUMilli, want: false},
		{name: "cpu over max", val: int64Ptr(maxSystemComponentCPUMilli + 1), max: maxSystemComponentCPUMilli, want: false},
		{name: "cpu max int64", val: int64Ptr(math.MaxInt64), max: maxSystemComponentCPUMilli, want: false},
		{name: "nil bytes", val: nil, max: maxSystemComponentBytes, want: true},
		{name: "zero bytes", val: int64Ptr(0), max: maxSystemComponentBytes, want: true},
		{name: "max bytes", val: int64Ptr(maxSystemComponentBytes), max: maxSystemComponentBytes, want: true},
		{name: "bytes negative", val: int64Ptr(-1), max: maxSystemComponentBytes, want: false},
		{name: "bytes over max", val: int64Ptr(maxSystemComponentBytes + 1), max: maxSystemComponentBytes, want: false},
		{name: "bytes max int64", val: int64Ptr(math.MaxInt64), max: maxSystemComponentBytes, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := validOptionalBoundedInt64(tc.val, tc.max); got != tc.want {
				t.Fatalf("validOptionalBoundedInt64(%v, %d) = %v, want %v", tc.val, tc.max, got, tc.want)
			}
		})
	}
}

func TestIsDNS1123Subdomain(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{name: "simple", in: "yumme-server", want: true},
		{name: "dotted", in: "app.yumme.dev", want: true},
		{name: "single char", in: "a", want: true},
		{name: "empty", in: "", want: false},
		{name: "double dot", in: "foo..bar", want: false},
		{name: "leading dash after dot", in: "foo.-bar", want: false},
		{name: "trailing dash before dot", in: "foo-.bar", want: false},
		{name: "leading dot", in: ".foo", want: false},
		{name: "trailing dot", in: "foo.", want: false},
		{name: "uppercase", in: "Foo-bar", want: false},
		{name: "over 253 bytes", in: strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 63), want: false},
		{name: "label over 63 bytes", in: strings.Repeat("a", 64), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDNS1123Subdomain(tc.in); got != tc.want {
				t.Fatalf("isDNS1123Subdomain(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestPruneStaleSystemComponentMetrics(t *testing.T) {
	now := time.Now().UTC()
	cpu, mem, rx, tx, dr, dw := int64(50), int64(1024), int64(10), int64(20), int64(30), int64(40)
	fresh := now.Add(-10 * time.Second).Format(time.RFC3339)
	slightFuture := now.Add(5 * time.Second).Format(time.RFC3339)
	farFuture := now.Add(10 * time.Minute).Format(time.RFC3339)
	stale := now.Add(-systemMetricsFreshnessWindow - time.Second).Format(time.RFC3339)
	report := &platformv1.SystemComponentsReport{
		Components: []*platformv1.SystemComponent{
			{
				PodName: "fresh-pod", WorkloadKind: "Deployment", WorkloadName: "yumme-server",
				CpuUsageMilli: &cpu, MemoryWorkingSetBytes: &mem, MetricsCollectedAt: fresh,
			},
			{
				PodName: "stale-pod", WorkloadKind: "Deployment", WorkloadName: "yumme-worker",
				CpuUsageMilli: &cpu, MemoryWorkingSetBytes: &mem,
				NetworkRxBytesPerSec: &rx, NetworkTxBytesPerSec: &tx,
				DiskReadBytesPerSec: &dr, DiskWriteBytesPerSec: &dw,
				MetricsCollectedAt: stale,
			},
			{
				PodName: "invalid-ts-pod", WorkloadKind: "Deployment", WorkloadName: "traefik",
				CpuUsageMilli: &cpu, MetricsCollectedAt: "invalid",
			},
			{
				PodName: "slight-future-pod", WorkloadKind: "Deployment", WorkloadName: "yumme-redis",
				CpuUsageMilli: &cpu, MemoryWorkingSetBytes: &mem, MetricsCollectedAt: slightFuture,
			},
			{
				PodName: "far-future-pod", WorkloadKind: "Deployment", WorkloadName: "yumme-registry",
				CpuUsageMilli: &cpu, MemoryWorkingSetBytes: &mem, MetricsCollectedAt: farFuture,
			},
		},
	}
	pruneStaleSystemComponentMetrics(report, now)

	if report.Components[0].CpuUsageMilli == nil || *report.Components[0].CpuUsageMilli != 50 {
		t.Fatalf("fresh metrics should be preserved: %+v", report.Components[0])
	}
	if report.Components[3].CpuUsageMilli == nil || *report.Components[3].CpuUsageMilli != 50 {
		t.Fatalf("slight future (+5s) metrics should be preserved: %+v", report.Components[3])
	}
	for _, idx := range []int{1, 2, 4} {
		c := report.Components[idx]
		if c.CpuUsageMilli != nil || c.MemoryWorkingSetBytes != nil ||
			c.NetworkRxBytesPerSec != nil || c.NetworkTxBytesPerSec != nil ||
			c.DiskReadBytesPerSec != nil || c.DiskWriteBytesPerSec != nil ||
			c.MetricsCollectedAt != "" {
			t.Fatalf("stale/invalid/far-future metrics must be cleared while preserving identity: %+v", c)
		}
		if c.WorkloadKind != "Deployment" || c.WorkloadName == "" {
			t.Fatalf("workload metadata must be preserved: %+v", c)
		}
	}
}
