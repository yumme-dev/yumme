// Node metric store tests: MemoryStore idempotency/filtering/sorting/tail
// semantics, Client Prometheus import/export round-trip with label escaping
// against PromQL injection, error contracts, and MemoryStore↔Client parity.
// All fakes run locally; no network beyond httptest.
package victoria

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func nodeSample(cluster, uid, name string, cpu float64, at time.Time) NodeMetricSample {
	return NodeMetricSample{
		ClusterID:            cluster,
		MachineUID:           uid,
		MachineName:          name,
		CPUUtilization:       cpu,
		MemoryUsedBytes:      1024,
		MemoryCapacityBytes:  4096,
		DiskUsedBytes:        100,
		DiskCapacityBytes:    800,
		NetworkRxBytesPerSec: 7,
		NetworkTxBytesPerSec: 9,
		SampledAt:            at,
	}
}

// nodeExportSeries renders one VictoriaMetrics export JSON line for a node
// series; value is formatted as VictoriaMetrics does (string).
func nodeExportSeries(name, cluster, uid, machine, value string, ts int64) string {
	labels := fmt.Sprintf(`"__name__":%q,"cluster_id":%q,"machine_uid":%q,"machine_name":%q`, name, cluster, uid, machine)
	return fmt.Sprintf(`{"metric":{%s},"values":[%q],"timestamps":[%d]}`, labels, value, ts)
}

// nodeExportLines expands one sample into the seven export series lines.
func nodeExportLines(s NodeMetricSample) []string {
	ts := s.SampledAt.UnixMilli()
	machine := s.MachineName
	return []string{
		nodeExportSeries(MetricNodeCPUUtilization, s.ClusterID, s.MachineUID, machine, strconv.FormatFloat(s.CPUUtilization, 'g', -1, 64), ts),
		nodeExportSeries(MetricNodeMemoryUsedBytes, s.ClusterID, s.MachineUID, machine, strconv.FormatInt(s.MemoryUsedBytes, 10), ts),
		nodeExportSeries(MetricNodeMemoryCapacityBytes, s.ClusterID, s.MachineUID, machine, strconv.FormatInt(s.MemoryCapacityBytes, 10), ts),
		nodeExportSeries(MetricNodeDiskUsedBytes, s.ClusterID, s.MachineUID, machine, strconv.FormatInt(s.DiskUsedBytes, 10), ts),
		nodeExportSeries(MetricNodeDiskCapacityBytes, s.ClusterID, s.MachineUID, machine, strconv.FormatInt(s.DiskCapacityBytes, 10), ts),
		nodeExportSeries(MetricNodeNetworkRxBytesPerSec, s.ClusterID, s.MachineUID, machine, strconv.FormatInt(s.NetworkRxBytesPerSec, 10), ts),
		nodeExportSeries(MetricNodeNetworkTxBytesPerSec, s.ClusterID, s.MachineUID, machine, strconv.FormatInt(s.NetworkTxBytesPerSec, 10), ts),
	}
}

func TestMemoryStoreNodeMetricsQuery(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	base := time.UnixMilli(1700000000000)
	early := nodeSample("c1", "u1", "n1", 12.5, base)
	mid := nodeSample("c1", "u2", "n2", 50, base.Add(time.Second))
	otherCluster := nodeSample("c2", "u3", "n3", 1, base.Add(2*time.Second))
	late := nodeSample("c1", "u4", "n0", 0, base.Add(2*time.Second))
	if err := store.WriteNodeMetric(ctx, early, mid, otherCluster, late); err != nil {
		t.Fatalf("WriteNodeMetric: %v", err)
	}

	// Cluster scoping: c1 returns exactly its three samples sorted ascending by
	// (SampledAt, MachineName, MachineUID).
	got, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1"})
	if err != nil {
		t.Fatalf("QueryNodeMetrics: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 samples for c1, got %d: %#v", len(got), got)
	}
	wantOrder := []string{"n1", "n2", "n0"}
	for i, want := range wantOrder {
		if got[i].MachineName != want {
			t.Fatalf("sample[%d] = %s, want %s", i, got[i].MachineName, want)
		}
	}
	if got[0].CPUUtilization != 12.5 || got[0].MemoryUsedBytes != 1024 || got[0].DiskCapacityBytes != 800 || got[0].NetworkTxBytesPerSec != 9 {
		t.Fatalf("sample fields lost: %#v", got[0])
	}
	mustEqualTime(t, got[0].SampledAt, base, "sorted[0].SampledAt")

	// Tiebreaker: n0 and n3 share SampledAt; MachineName sorts n0 first.
	if got[2].MachineName != "n0" || got[2].MachineUID != "u4" {
		t.Fatalf("same-timestamp tiebreak must sort by MachineName: %#v", got[2])
	}

	// Optional MachineName filter.
	byName, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", MachineName: "n2"})
	if err != nil || len(byName) != 1 || byName[0].MachineUID != "u2" {
		t.Fatalf("MachineName filter mismatch: %#v %v", byName, err)
	}

	// Inclusive Since/Until bounds: both endpoints kept.
	window, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Since: base, Until: base.Add(time.Second)})
	if err != nil || len(window) != 2 {
		t.Fatalf("inclusive window mismatch: %#v %v", window, err)
	}
	exclusive, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Since: base.Add(500 * time.Millisecond)})
	if err != nil || len(exclusive) != 2 || exclusive[0].MachineName != "n2" {
		t.Fatalf("Since filter mismatch: %#v %v", exclusive, err)
	}

	// The limit selects nodes deterministically when there are more nodes than slots.
	tail, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Limit: 2})
	if err != nil || len(tail) != 2 {
		t.Fatalf("tail limit size mismatch: %#v %v", tail, err)
	}
	if tail[0].MachineName != "n1" || tail[1].MachineName != "n2" {
		t.Fatalf("limited node selection: %#v", tail)
	}

	// Idempotent rewrite on the same key replaces in place.
	updated := early
	updated.CPUUtilization = 99
	if err := store.WriteNodeMetric(ctx, updated); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	got, err = store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1"})
	if err != nil || len(got) != 3 {
		t.Fatalf("rewrite must not duplicate: %#v %v", got, err)
	}
	if got[0].CPUUtilization != 99 {
		t.Fatalf("rewrite must be last-writer-wins: %#v", got[0])
	}

	// Bounded by maxPerKind.
	bounded := NewMemoryStore(2)
	if err := bounded.WriteNodeMetric(ctx, early, mid, late); err != nil {
		t.Fatalf("bounded write: %v", err)
	}
	small, err := bounded.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1"})
	if err != nil || len(small) != 2 {
		t.Fatalf("cap must trim oldest entries: %#v %v", small, err)
	}
}

func TestMemoryStoreNodeMetricsValidation(t *testing.T) {
	store := NewMemoryStore(0)
	ctx := context.Background()
	if _, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{}); !errors.Is(err, ErrMissingClusterScope) {
		t.Fatalf("query without cluster must reject: %v", err)
	}
	if err := store.WriteNodeMetric(ctx, nodeSample("", "u1", "n1", 1, time.Now())); !errors.Is(err, ErrMissingClusterScope) {
		t.Fatalf("write without cluster must reject: %v", err)
	}
	if err := store.WriteNodeMetric(ctx, nodeSample("c1", "u1", "n1", 1, time.Time{})); !errors.Is(err, ErrMissingTimestamp) {
		t.Fatalf("write without timestamp must reject: %v", err)
	}
}

func TestClientNodeMetricImport(t *testing.T) {
	client, bodies, headers := metricsRecorder(t, http.StatusNoContent, "")
	sample := NodeMetricSample{
		ClusterID:      `c"x`,
		MachineUID:     `u\1`,
		MachineName:    `no"te\`,
		CPUUtilization: 12.5, MemoryUsedBytes: 1024, MemoryCapacityBytes: 4096,
		DiskUsedBytes: 100, DiskCapacityBytes: 800,
		NetworkRxBytesPerSec: 7, NetworkTxBytesPerSec: 9,
		SampledAt: time.UnixMilli(1700000000123),
	}
	if err := client.WriteNodeMetric(context.Background(), sample); err != nil {
		t.Fatalf("WriteNodeMetric: %v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("expected one import request, got %d", len(*bodies))
	}
	if (*headers).Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type = %q", (*headers).Get("Content-Type"))
	}
	if (*headers).Get("Authorization") != "Bearer tok-123" {
		t.Fatalf("Authorization = %q", (*headers).Get("Authorization"))
	}
	lines := strings.Split(strings.TrimRight((*bodies)[0], "\n"), "\n")
	if len(lines) != 7 {
		t.Fatalf("expected 7 series lines, got %d: %q", len(lines), lines)
	}
	labels := `{cluster_id="c\"x",machine_uid="u\\1",machine_name="no\"te\\"}`
	wantFirst := MetricNodeCPUUtilization + labels + " 12.5 1700000000123"
	if lines[0] != wantFirst {
		t.Fatalf("cpu line = %q, want %q", lines[0], wantFirst)
	}
	want := map[string]string{
		MetricNodeMemoryUsedBytes:      "1024",
		MetricNodeMemoryCapacityBytes:  "4096",
		MetricNodeDiskUsedBytes:        "100",
		MetricNodeDiskCapacityBytes:    "800",
		MetricNodeNetworkRxBytesPerSec: "7",
		MetricNodeNetworkTxBytesPerSec: "9",
	}
	for _, line := range lines[1:] {
		name := line[:strings.IndexByte(line, '{')]
		value := want[name]
		if value == "" {
			t.Fatalf("unexpected series %q", name)
		}
		if !strings.HasSuffix(line, " "+value+" 1700000000123") || !strings.Contains(line, labels) {
			t.Fatalf("series line mismatch: %q", line)
		}
	}
	// Empty writes are no-ops, not errors.
	if err := client.WriteNodeMetric(context.Background()); err != nil {
		t.Fatalf("empty write must succeed: %v", err)
	}
}

func TestClientNodeMetricExportRoundTrip(t *testing.T) {
	var rawQuery string
	base := time.UnixMilli(1700000000123)
	first := nodeSample("c1", "u1", "node-1", 12.5, base)
	second := nodeSample("c1", "u2", "node-2", 87.25, base.Add(500*time.Millisecond))
	// Export lines are deliberately unordered; the seven series of the first
	// sample are merged back into one sample by the query.
	lines := append(nodeExportLines(second), nodeExportLines(first)...)
	server := httptest.NewServer(exportHandler(t, &rawQuery, lines))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{MetricsURL: server.URL, BearerToken: "tok-123"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	got, err := client.QueryNodeMetrics(context.Background(), NodeMetricQuery{
		ClusterID: "c1",
		Since:     base.Add(-time.Second),
		Until:     base.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("QueryNodeMetrics: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 merged samples, got %d: %#v", len(got), got)
	}
	a, b := got[0], got[1]
	if a.MachineName != "node-1" || b.MachineName != "node-2" {
		t.Fatalf("ascending order mismatch: %#v", got)
	}
	if a.CPUUtilization != 12.5 || a.MemoryUsedBytes != 1024 || a.MemoryCapacityBytes != 4096 ||
		a.DiskUsedBytes != 100 || a.DiskCapacityBytes != 800 || a.NetworkRxBytesPerSec != 7 || a.NetworkTxBytesPerSec != 9 {
		t.Fatalf("sample[0] fields lost: %#v", a)
	}
	if b.CPUUtilization != 87.25 {
		t.Fatalf("float round-trip must be exact: %#v", b)
	}
	mustEqualTime(t, a.SampledAt, base, "sampledAt")

	// Selector and window parameters.
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		t.Fatalf("parse export query: %v", err)
	}
	selector := params.Get("match[]")
	for _, want := range []string{
		`__name__=~"` + nodeMetricNamesRegex + `"`,
		`cluster_id="c1"`,
	} {
		if !strings.Contains(selector, want) {
			t.Fatalf("selector %q missing fragment %q", selector, want)
		}
	}
	if params.Get("start") != strconv.FormatInt(base.Add(-time.Second).Unix(), 10) {
		t.Fatalf("start = %q", params.Get("start"))
	}
	// Until = 1700000001.123 carries nanoseconds, so the seconds-granular end
	// bound is extended to 1700000002 and the exact millisecond filter keeps
	// the inclusive sub-second bound.
	if params.Get("end") != "1700000002" {
		t.Fatalf("end = %q (sub-second Until must extend to the next second)", params.Get("end"))
	}
}

func TestClientNodeMetricExportFilteringAndLimit(t *testing.T) {
	var rawQuery string
	base := time.UnixMilli(1700000000000)
	lines := make([]string, 0, 21)
	samples := make([]NodeMetricSample, 0, 3)
	for i := 0; i < 3; i++ {
		s := nodeSample("c1", "u1", "node-1", float64(10+i), base.Add(time.Duration(i)*time.Second))
		samples = append(samples, s)
		lines = append(lines, nodeExportLines(s)...)
	}
	server := httptest.NewServer(exportHandler(t, &rawQuery, lines))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{MetricsURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()

	// Limit preserves both ends of the window.
	got, err := client.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Limit: 2})
	if err != nil {
		t.Fatalf("QueryNodeMetrics: %v", err)
	}
	if len(got) != 2 || got[0].CPUUtilization != 10 || got[1].CPUUtilization != 12 {
		t.Fatalf("limit semantics mismatch: %#v", got)
	}

	// Inclusive window refinement over the seconds-granular export bounds.
	window, err := client.QueryNodeMetrics(ctx, NodeMetricQuery{
		ClusterID: "c1",
		Since:     base.Add(time.Second),
		Until:     base.Add(2 * time.Second),
	})
	if err != nil || len(window) != 2 {
		t.Fatalf("inclusive window mismatch: %#v %v", window, err)
	}

	// MachineName filter is embedded in the selector.
	if _, err := client.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", MachineName: `no"te\`}); err != nil {
		t.Fatalf("QueryNodeMetrics: %v", err)
	}
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		t.Fatalf("parse export query: %v", err)
	}
	selector := params.Get("match[]")
	if !strings.Contains(selector, `machine_name="no\"te\\"`) {
		t.Fatalf("selector must escape machine_name: %q", selector)
	}
	if strings.Contains(selector, `no"te`) && strings.Contains(selector, `"no"te`) {
		t.Fatalf("selector must not contain unescaped quotes: %q", selector)
	}
}

func TestClientNodeMetricValidationAndNotConfigured(t *testing.T) {
	logsOnly, err := NewClient(Config{LogsURL: "http://localhost:9428"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	sample := nodeSample("c1", "u1", "n1", 1, time.UnixMilli(1700000000123))
	if err := logsOnly.WriteNodeMetric(ctx, sample); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("write without MetricsURL must reject: %v", err)
	}
	if _, err := logsOnly.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1"}); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("query without MetricsURL must reject: %v", err)
	}
	recorder, _, _ := metricsRecorder(t, http.StatusNoContent, "")
	if err := recorder.WriteNodeMetric(ctx, nodeSample("", "u1", "n1", 1, sample.SampledAt)); !errors.Is(err, ErrMissingClusterScope) {
		t.Fatalf("write without cluster must reject: %v", err)
	}
	if err := recorder.WriteNodeMetric(ctx, nodeSample("c1", "u1", "n1", 1, time.Time{})); !errors.Is(err, ErrMissingTimestamp) {
		t.Fatalf("write without timestamp must reject: %v", err)
	}
	if _, err := recorder.QueryNodeMetrics(ctx, NodeMetricQuery{}); !errors.Is(err, ErrMissingClusterScope) {
		t.Fatalf("query without cluster must reject: %v", err)
	}
}

// TestNodeMetricsMemoryClientParity proves both implementations return the
// same samples for the same data and query (sort order, tail limit, filters).
func TestNodeMetricsMemoryClientParity(t *testing.T) {
	base := time.UnixMilli(1700000000000)
	samples := []NodeMetricSample{
		nodeSample("c1", "u1", "node-1", 12.5, base),
		nodeSample("c1", "u2", "node-2", 45, base.Add(time.Second)),
		nodeSample("c1", "u3", "node-3", 88.25, base.Add(2*time.Second)),
	}
	store := NewMemoryStore(0)
	if err := store.WriteNodeMetric(context.Background(), samples...); err != nil {
		t.Fatalf("MemoryStore write: %v", err)
	}
	lines := make([]string, 0, len(samples)*7)
	for _, s := range samples {
		lines = append(lines, nodeExportLines(s)...)
	}
	var rawQuery string
	server := httptest.NewServer(exportHandler(t, &rawQuery, lines))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{MetricsURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	query := NodeMetricQuery{ClusterID: "c1", Limit: 2}
	fromMemory, err := store.QueryNodeMetrics(context.Background(), query)
	if err != nil {
		t.Fatalf("MemoryStore query: %v", err)
	}
	fromClient, err := client.QueryNodeMetrics(context.Background(), query)
	if err != nil {
		t.Fatalf("Client query: %v", err)
	}
	if len(fromMemory) != len(fromClient) {
		t.Fatalf("parity size mismatch: %d vs %d", len(fromMemory), len(fromClient))
	}
	for i := range fromMemory {
		want, got := fromMemory[i], fromClient[i]
		if want.MachineUID != got.MachineUID || want.MachineName != got.MachineName || want.ClusterID != got.ClusterID ||
			want.CPUUtilization != got.CPUUtilization || want.MemoryUsedBytes != got.MemoryUsedBytes ||
			want.MemoryCapacityBytes != got.MemoryCapacityBytes || want.DiskUsedBytes != got.DiskUsedBytes ||
			want.DiskCapacityBytes != got.DiskCapacityBytes || want.NetworkRxBytesPerSec != got.NetworkRxBytesPerSec ||
			want.NetworkTxBytesPerSec != got.NetworkTxBytesPerSec {
			t.Fatalf("parity mismatch at %d: %#v vs %#v", i, want, got)
		}
		mustEqualTime(t, want.SampledAt, got.SampledAt, fmt.Sprintf("parity[%d].SampledAt", i))
	}
}

// TestClientNodeMetricExportSubSecondUntil proves a sub-second Until extends
// the seconds-granular export `end` bound by one second so samples inside
// (floor(Until), Until] survive export-side clipping before Go's exact
// inclusive millisecond filter re-applies the true bound, while a whole-second
// Until sends the exact second without extension.
func TestClientNodeMetricExportSubSecondUntil(t *testing.T) {
	var rawQuery string
	// Sample exactly at Until = 1700000002.5: inside (floor(Until), Until].
	sample := nodeSample("c1", "u1", "node-1", 10, time.UnixMilli(1700000002500))
	server := httptest.NewServer(exportHandler(t, &rawQuery, nodeExportLines(sample)))
	t.Cleanup(server.Close)
	client, err := NewClient(Config{MetricsURL: server.URL})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	until := time.Unix(1700000002, int64(500*time.Millisecond))
	got, err := client.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Until: until})
	if err != nil || len(got) != 1 || got[0].CPUUtilization != 10 {
		t.Fatalf("样本恰在亚秒Until处必须被保留: %#v %v", got, err)
	}
	params, err := url.ParseQuery(rawQuery)
	if err != nil {
		t.Fatalf("parse export query: %v", err)
	}
	if params.Get("end") != "1700000003" {
		t.Fatalf("亚秒Until必须把end扩到下一秒: %q", params.Get("end"))
	}
	// Whole-second Until sends the exact second, no extension.
	if _, err := client.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Until: time.Unix(1700000005, 0)}); err != nil {
		t.Fatal(err)
	}
	params, err = url.ParseQuery(rawQuery)
	if err != nil {
		t.Fatalf("parse export query: %v", err)
	}
	if params.Get("end") != "1700000005" {
		t.Fatalf("整秒Until不得扩展: %q", params.Get("end"))
	}
}

func TestNodeMetricSevenDayDownsamplePreservesCoverageAndGaps(t *testing.T) {
	base := time.Unix(1700000000, 0).UTC()
	end := base.Add(7 * 24 * time.Hour)
	samples := make([]NodeMetricSample, 0, 2017)
	lines := make([]string, 0, 2017)
	for i := 0; i <= 2016; i++ {
		at := base.Add(time.Duration(i) * 5 * time.Minute)
		if i > 700 && i < 1000 {
			continue
		}
		sample := nodeSample("c1", "u1", "node", 10, at)
		samples = append(samples, sample)
		lines = append(lines, nodeExportSeries(MetricNodeCPUUtilization, "c1", "u1", "node", "10", at.UnixMilli()))
	}
	store := NewMemoryStore(3000)
	if err := store.WriteNodeMetric(context.Background(), samples...); err != nil {
		t.Fatal(err)
	}
	var query string
	server := httptest.NewServer(exportHandler(t, &query, lines))
	defer server.Close()
	client, err := NewClient(Config{MetricsURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	for name, source := range map[string]NodeMetricStore{"memory": store, "client": client} {
		t.Run(name, func(t *testing.T) {
			got, err := source.QueryNodeMetrics(context.Background(), NodeMetricQuery{ClusterID: "c1", Since: base, Until: end, Limit: 1000})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) > 1000 || len(got) == 0 || !got[0].SampledAt.Equal(base) || !got[len(got)-1].SampledAt.Equal(end) {
				t.Fatalf("coverage/count: %d", len(got))
			}
			for _, item := range got {
				if item.SampledAt.After(base.Add(700*5*time.Minute)) && item.SampledAt.Before(base.Add(1000*5*time.Minute)) {
					t.Fatalf("fabricated sample in gap: %v", item.SampledAt)
				}
			}
		})
	}
}

func TestNodeMetricDownsampleRetainsEachNodeAndGap(t *testing.T) {
	base := time.Unix(1700000000, 0).UTC()
	end := base.Add(7 * 24 * time.Hour)
	for _, count := range []int{2001, 201} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			samples := make([]NodeMetricSample, 0, count*3)
			lines := make([]string, 0, count*3)
			for node := 0; node < 3; node++ {
				uid := fmt.Sprintf("u%d", node)
				name := fmt.Sprintf("node%d", node)
				for i := 0; i < count; i++ {
					if i > count/3 && i < count/2 {
						continue
					}
					at := base.Add(time.Duration(int64(end.Sub(base)) * int64(i) / int64(count-1))).Truncate(time.Millisecond)
					samples = append(samples, nodeSample("c1", uid, name, 10, at))
					lines = append(lines, nodeExportSeries(MetricNodeCPUUtilization, "c1", uid, name, "10", at.UnixMilli()))
				}
			}
			store := NewMemoryStore(10000)
			if err := store.WriteNodeMetric(context.Background(), samples...); err != nil {
				t.Fatal(err)
			}
			var query string
			server := httptest.NewServer(exportHandler(t, &query, lines))
			defer server.Close()
			client, err := NewClient(Config{MetricsURL: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			for name, source := range map[string]NodeMetricStore{"memory": store, "client": client} {
				t.Run(name, func(t *testing.T) {
					got, err := source.QueryNodeMetrics(context.Background(), NodeMetricQuery{ClusterID: "c1", Since: base, Until: end, Limit: 100})
					if err != nil {
						t.Fatal(err)
					}
					if len(got) > 100 {
						t.Fatalf("too many samples: %d", len(got))
					}
					byNode := map[string][]NodeMetricSample{}
					for _, sample := range got {
						byNode[sample.MachineUID] = append(byNode[sample.MachineUID], sample)
					}
					for node := 0; node < 3; node++ {
						uid := fmt.Sprintf("u%d", node)
						rows := byNode[uid]
						if len(rows) == 0 || !rows[0].SampledAt.Equal(base) || !rows[len(rows)-1].SampledAt.Equal(end) {
							t.Fatalf("node %s lost coverage: %+v", uid, rows)
						}
						for _, row := range rows {
							elapsed := row.SampledAt.Sub(base)
							if elapsed > end.Sub(base)*time.Duration(count/3)/time.Duration(count-1) && elapsed < end.Sub(base)*time.Duration(count/2)/time.Duration(count-1)-time.Millisecond {
								t.Fatalf("sample in gap: %v", row.SampledAt)
							}
						}
					}
				})
			}
		})
	}
}

func TestMemoryNodeMetricsSevenDaysTenNodes(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore(0)
	start := time.Unix(1700000100, 0).UTC()
	end := start.Add(7 * 24 * time.Hour)
	gapStart, gapEnd := start.Add(2*24*time.Hour), start.Add(3*24*time.Hour)
	for at := start; !at.After(end); at = at.Add(15 * time.Second) {
		if at.After(gapStart) && at.Before(gapEnd) {
			continue
		}
		samples := make([]NodeMetricSample, 10)
		for n := range samples {
			samples[n] = nodeSample("cluster", fmt.Sprintf("u%d", n), fmt.Sprintf("node%d", n), 10, at)
		}
		if err := store.WriteNodeMetric(ctx, samples...); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.nodeMetrics) != 10 {
		t.Fatalf("nodes: %d", len(store.nodeMetrics))
	}
	for _, series := range store.nodeMetrics {
		if len(series.raw) > nodeMetricRawCapacity || len(series.rollups) > nodeMetricRollupCapacity {
			t.Fatalf("unbounded series: %d raw %d rollups", len(series.raw), len(series.rollups))
		}
	}
	got, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "cluster", Since: start, Until: end, Limit: 1000})
	if err != nil || len(got) > 1000 {
		t.Fatalf("query: %d %v", len(got), err)
	}
	first, last := map[string]time.Time{}, map[string]time.Time{}
	for _, sample := range got {
		if sample.SampledAt.After(gapStart) && sample.SampledAt.Before(gapEnd) {
			t.Fatalf("sample in gap: %v", sample.SampledAt)
		}
		if _, ok := first[sample.MachineUID]; !ok {
			first[sample.MachineUID] = sample.SampledAt
		}
		last[sample.MachineUID] = sample.SampledAt
	}
	for n := 0; n < 10; n++ {
		uid := fmt.Sprintf("u%d", n)
		if !first[uid].Equal(start) || !last[uid].Equal(end) {
			t.Fatalf("%s endpoints: %v %v", uid, first[uid], last[uid])
		}
	}
}

func TestMemoryStoreNodeMetricsExplicitCap(t *testing.T) {
	ctx := context.Background()
	base := time.Unix(1700000000, 0).UTC()
	for _, cap := range []int{359, 360, 361} {
		t.Run(fmt.Sprint(cap), func(t *testing.T) {
			store := NewMemoryStore(cap)
			for i := 0; i < 200; i++ {
				at := base.Add(time.Duration(i) * time.Second)
				s1 := nodeSample("c1", "u1", "n1", float64(i), at)
				s2 := nodeSample("c1", "u2", "n2", float64(i), at)
				if err := store.WriteNodeMetric(ctx, s1, s2); err != nil {
					t.Fatalf("WriteNodeMetric: %v", err)
				}
			}
			got, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Limit: 1000})
			if err != nil {
				t.Fatalf("QueryNodeMetrics: %v", err)
			}
			if len(got) > cap {
				t.Fatalf("cap=%d exceeded: got %d samples", cap, len(got))
			}
			if len(got) != cap {
				t.Fatalf("cap=%d: got %d samples, want %d", cap, len(got), cap)
			}
		})
	}
}

func TestMemoryStoreNodeMetricsRollupOutOfOrderPreservesLaterEndpoint(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore(0)
	// Align to a 15-minute bucket boundary (10:00:00 UTC).
	bucketStart := time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC)
	t1001 := bucketStart.Add(1 * time.Minute)
	t1005 := bucketStart.Add(5 * time.Minute)
	t1014 := bucketStart.Add(14 * time.Minute)
	t1015 := bucketStart.Add(15 * time.Minute)
	t1605 := bucketStart.Add(6*time.Hour + 5*time.Minute)

	// Write 10:14 first, then out-of-order 10:01 in the same 15-min bucket,
	// then rewrite 10:01 with an updated metric value (same timestamp).
	if err := store.WriteNodeMetric(ctx, nodeSample("c1", "u1", "n1", 14, t1014)); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteNodeMetric(ctx, nodeSample("c1", "u1", "n1", 1, t1001)); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteNodeMetric(ctx, nodeSample("c1", "u1", "n1", 99, t1001)); err != nil {
		t.Fatal(err)
	}
	// Write >360 newer points starting at 10:15 to evict the raw ring.
	for i := 0; i <= nodeMetricRawCapacity; i++ {
		at := t1015.Add(time.Duration(i) * time.Minute)
		if err := store.WriteNodeMetric(ctx, nodeSample("c1", "u1", "n1", float64(50), at)); err != nil {
			t.Fatal(err)
		}
	}

	// Query [10:05, 16:05]: must still include 10:14.
	laterWindow, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Since: t1005, Until: t1605, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	found1014 := false
	for _, s := range laterWindow {
		if s.SampledAt.Equal(t1014) {
			found1014 = true
			if s.CPUUtilization != 14 {
				t.Fatalf("10:14 CPU = %v, want 14", s.CPUUtilization)
			}
		}
	}
	if !found1014 {
		t.Fatalf("[10:05, 16:05] missing 10:14 sample; got %d samples (first=%v)", len(laterWindow), laterWindow[0].SampledAt)
	}

	// Query [10:00, 10:15]: must return both updated 10:01 (CPU=99) and 10:14 (CPU=14).
	bucketWindow, err := store.QueryNodeMetrics(ctx, NodeMetricQuery{ClusterID: "c1", Since: bucketStart, Until: t1015, Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var got1001, got1014 *NodeMetricSample
	for i := range bucketWindow {
		s := &bucketWindow[i]
		if s.SampledAt.Equal(t1001) {
			got1001 = s
		} else if s.SampledAt.Equal(t1014) {
			got1014 = s
		}
	}
	if got1001 == nil || got1001.CPUUtilization != 99 {
		t.Fatalf("[10:00, 10:15] want updated 10:01 CPU=99, got %+v (all=%+v)", got1001, bucketWindow)
	}
	if got1014 == nil || got1014.CPUUtilization != 14 {
		t.Fatalf("[10:00, 10:15] want 10:14 CPU=14, got %+v (all=%+v)", got1014, bucketWindow)
	}
}
