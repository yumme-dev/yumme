// Metrics hub tests: prove the shared cluster-wide scrape coalesces N
// concurrent app consumers onto ONE Collect() per observe interval with
// accurate per-pod samples and coherent CPU windows, and that scrape failures
// are cached for the interval instead of hammered per consumer. All fakes run
// locally; no network.
package workerexec

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/kube"
	"k8s.io/apimachinery/pkg/types"
)

// fakeMetricsSource counts Collect() calls and optionally fails specific call
// numbers (1-based) so the hub's failure caching can be observed.
type fakeMetricsSource struct {
	calls atomic.Int32
	delay time.Duration
	fail  map[int]error
}

func (f *fakeMetricsSource) callCount() int { return int(f.calls.Load()) }

func (f *fakeMetricsSource) Collect(ctx context.Context) ([]kube.MetricSample, error) {
	call := int(f.calls.Add(1))
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err, ok := f.fail[call]; ok {
		return nil, err
	}
	memory := int64(2048)
	start := 1000.0
	sample := func(uid types.UID, cores float64) kube.MetricSample {
		return kube.MetricSample{CollectedAt: time.Now().UTC(), PodUID: uid, Container: "app", CPUCores: &cores, MemoryWorkingSetBytes: &memory, ContainerStartSeconds: &start}
	}
	return []kube.MetricSample{
		sample("pod-a", 0.5),
		sample("pod-b", 1.5),
		sample("pod-c", 2.0),
	}, nil
}

// TestMetricsHubSingleFlightPerInterval proves 10 concurrent app callers
// (three distinct pods) trigger exactly ONE Collect() per interval and each
// receives its own pod's sample with the same coherent snapshot time.
func TestMetricsHubSingleFlightPerInterval(t *testing.T) {
	source := &fakeMetricsSource{delay: 20 * time.Millisecond}
	hub := newMetricsHub(source, time.Second)
	uids := []types.UID{"pod-a", "pod-b", "pod-c"}
	type sampleResult struct {
		sample     kube.MetricSample
		observedAt time.Time
	}
	results := make(chan sampleResult, 10)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(uid types.UID) {
			defer wg.Done()
			sample, observedAt, _, err := hub.Sample(context.Background(), uid)
			if err != nil {
				t.Errorf("Sample失败: %v", err)
				return
			}
			results <- sampleResult{sample: sample, observedAt: observedAt}
		}(uids[i%len(uids)])
	}
	wg.Wait()
	close(results)
	var first time.Time
	index := 0
	for r := range results {
		if first.IsZero() {
			first = r.observedAt
		}
		if !r.observedAt.Equal(first) {
			t.Fatalf("所有调用者必须共享同一快照时刻: %v vs %v", r.observedAt, first)
		}
		if r.sample.CPUCores == nil || *r.sample.CPUCores <= 0 || r.sample.MemoryWorkingSetBytes == nil {
			t.Fatalf("调用者%d必须拿到有效采样: %+v", index, r.sample)
		}
		index++
	}
	if index != 10 {
		t.Fatalf("10个并发调用者都应拿到采样: got %d", index)
	}
	// Within the same interval further callers must not scrape again.
	if _, _, _, err := hub.Sample(context.Background(), "pod-a"); err != nil {
		t.Fatal(err)
	}
	if got := source.callCount(); got != 1 {
		t.Fatalf("间隔内重复调用不得再次抓取: calls=%d", got)
	}
	// A new interval coalesces the next burst onto exactly one more scrape,
	// and windowMillis reflects the coherent scrape gap.
	time.Sleep(1100 * time.Millisecond)
	_, _, windowMillis, err := hub.Sample(context.Background(), "pod-b")
	if err != nil {
		t.Fatal(err)
	}
	if got := source.callCount(); got != 2 {
		t.Fatalf("新间隔的并发突发应只抓取一次: calls=%d", got)
	}
	if windowMillis < 900 || windowMillis > 1500 {
		t.Fatalf("窗口应等于成功抓取间隔(~1000ms): %d", windowMillis)
	}
}

// TestMetricsHubFailureCachedPerInterval proves a failed scrape is cached for
// the rest of the interval (no per-consumer hammering) and the next window is
// measured from the last successful scrape — the exact span the collector's
// CPU counter delta covers, since its baseline only advances on success.
func TestMetricsHubFailureCachedPerInterval(t *testing.T) {
	source := &fakeMetricsSource{fail: map[int]error{2: errors.New("kubelet sick")}, delay: 5 * time.Millisecond}
	hub := newMetricsHub(source, 80*time.Millisecond)
	_, _, window, err := hub.Latest(context.Background())
	if err != nil || window != 0 {
		t.Fatalf("首次抓取无窗口: window=%d err=%v", window, err)
	}
	// Wait past the interval: the second scrape fails.
	time.Sleep(120 * time.Millisecond)
	if _, _, _, err := hub.Latest(context.Background()); err == nil {
		t.Fatal("失败的抓取应返回错误")
	}
	if got := source.callCount(); got != 2 {
		t.Fatalf("第二次抓取应恰好发生一次: calls=%d", got)
	}
	// The failure is cached: an immediate retry must not scrape again.
	if _, _, _, err := hub.Latest(context.Background()); err == nil {
		t.Fatal("间隔内应继续返回缓存的失败")
	}
	if got := source.callCount(); got != 2 {
		t.Fatalf("失败被缓存后不得再次抓取: calls=%d", got)
	}
	// The next interval retries and succeeds; the window counts from the last
	// SUCCESS (scrape 1), not from the failed attempt.
	time.Sleep(120 * time.Millisecond)
	_, _, window, err = hub.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := source.callCount(); got != 3 {
		t.Fatalf("下一间隔应重试一次: calls=%d", got)
	}
	if window < 200 || window > 1000 {
		t.Fatalf("窗口应从上次成功抓取起算(~240ms): %d", window)
	}
}

// ---------- Node snapshot tests ----------

// fakeNodeMetricsSource counts CollectNodes() calls and optionally fails
// specific call numbers (1-based). It embeds fakeMetricsSource because the hub
// constructor takes a MetricsSource — production sources (the kubelet
// collector) implement both interfaces.
type fakeNodeMetricsSource struct {
	fakeMetricsSource
	calls atomic.Int32
	delay time.Duration
	fail  map[int]error
}

var _ NodeMetricsSource = (*fakeNodeMetricsSource)(nil)

func (f *fakeNodeMetricsSource) callCount() int { return int(f.calls.Load()) }

func (f *fakeNodeMetricsSource) CollectNodes(ctx context.Context) ([]kube.NodeMetricSample, error) {
	call := int(f.calls.Add(1))
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err, ok := f.fail[call]; ok {
		return nil, err
	}
	return []kube.NodeMetricSample{
		{CollectedAt: time.Now().UTC(), NodeUID: "node-a", NodeName: "node-a", CPUUtilization: 12.5, MemoryUsedBytes: 1024, MemoryCapacityBytes: 4096, DiskUsedBytes: 100, DiskCapacityBytes: 800, NetworkRxBytesPerSec: 7, NetworkTxBytesPerSec: 9},
		{CollectedAt: time.Now().UTC(), NodeUID: "node-b", NodeName: "node-b", CPUUtilization: 90, MemoryUsedBytes: 2048, MemoryCapacityBytes: 8192},
	}, nil
}

// TestMetricsHubNodeSingleFlightAndCache proves 8 concurrent node consumers
// trigger exactly ONE CollectNodes() per interval and all share the same keyed
// snapshot; CachedNodeSnapshot serves the cache without scraping; a new
// interval coalesces the next burst onto one more scrape.
func TestMetricsHubNodeSingleFlightAndCache(t *testing.T) {
	source := &fakeNodeMetricsSource{delay: 20 * time.Millisecond}
	hub := newMetricsHub(source, time.Second)
	type nodeResult struct {
		snapshot   map[types.UID]kube.NodeMetricSample
		observedAt time.Time
	}
	results := make(chan nodeResult, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			snapshot, observedAt, err := hub.LatestNodes(context.Background())
			if err != nil {
				t.Errorf("LatestNodes失败: %v", err)
				return
			}
			results <- nodeResult{snapshot: snapshot, observedAt: observedAt}
		}()
	}
	wg.Wait()
	close(results)
	var first time.Time
	count := 0
	for r := range results {
		if first.IsZero() {
			first = r.observedAt
		}
		if !r.observedAt.Equal(first) {
			t.Fatalf("所有节点调用者必须共享同一快照时刻: %v vs %v", r.observedAt, first)
		}
		if len(r.snapshot) != 2 {
			t.Fatalf("快照应按UID包含两个节点: %d", len(r.snapshot))
		}
		if sample := r.snapshot["node-a"]; sample.NodeName != "node-a" || sample.CPUUtilization != 12.5 || sample.NetworkRxBytesPerSec != 7 {
			t.Fatalf("node-a采样内容错误: %+v", sample)
		}
		count++
	}
	if count != 8 {
		t.Fatalf("8个并发调用者都应拿到快照: got %d", count)
	}
	if got := source.callCount(); got != 1 {
		t.Fatalf("间隔内并发突发应只抓取一次: calls=%d", got)
	}
	// Within the same interval further callers must not scrape again.
	if _, _, err := hub.LatestNodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := source.callCount(); got != 1 {
		t.Fatalf("间隔内重复调用不得再次抓取: calls=%d", got)
	}
	// CachedNodeSnapshot serves the same snapshot without any scrape.
	cached, cachedAt := hub.CachedNodeSnapshot()
	if len(cached) != 2 || !cachedAt.Equal(first) {
		t.Fatalf("缓存快照必须与LatestNodes一致: %d %v", len(cached), cachedAt)
	}
	if got := source.callCount(); got != 1 {
		t.Fatalf("CachedNodeSnapshot不得触发抓取: calls=%d", got)
	}
	// A new interval coalesces the next burst onto exactly one more scrape.
	time.Sleep(1100 * time.Millisecond)
	if _, _, err := hub.LatestNodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := source.callCount(); got != 2 {
		t.Fatalf("新间隔应恰好再抓取一次: calls=%d", got)
	}
}

// TestMetricsHubNodeFailureCachedPerInterval proves a failed node scrape is
// cached for the rest of the interval (no per-consumer hammering) and the next
// interval retries.
func TestMetricsHubNodeFailureCachedPerInterval(t *testing.T) {
	source := &fakeNodeMetricsSource{fail: map[int]error{2: errors.New("kubelet sick")}, delay: 5 * time.Millisecond}
	hub := newMetricsHub(source, 80*time.Millisecond)
	if _, _, err := hub.LatestNodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	if _, _, err := hub.LatestNodes(context.Background()); err == nil {
		t.Fatal("失败的节点抓取应返回错误")
	}
	if got := source.callCount(); got != 2 {
		t.Fatalf("第二次节点抓取应恰好发生一次: calls=%d", got)
	}
	if _, _, err := hub.LatestNodes(context.Background()); err == nil {
		t.Fatal("间隔内应继续返回缓存的失败")
	}
	if got := source.callCount(); got != 2 {
		t.Fatalf("失败被缓存后不得再次抓取: calls=%d", got)
	}
	time.Sleep(120 * time.Millisecond)
	if _, _, err := hub.LatestNodes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := source.callCount(); got != 3 {
		t.Fatalf("下一间隔应重试一次: calls=%d", got)
	}
}

// TestMetricsHubNodeWithoutNodeSourceSafe proves a hub built over a source
// that only implements MetricsSource returns empty node snapshots without
// error, and its cached node snapshot stays empty — pod scraping is unaffected.
func TestMetricsHubNodeWithoutNodeSourceSafe(t *testing.T) {
	hub := newMetricsHub(&fakeMetricsSource{}, time.Second)
	snapshot, observedAt, err := hub.LatestNodes(context.Background())
	if snapshot != nil || !observedAt.IsZero() || err != nil {
		t.Fatalf("无NodeMetricsSource必须安全返回空: %+v %v %v", snapshot, observedAt, err)
	}
	cached, cachedAt := hub.CachedNodeSnapshot()
	if cached != nil || !cachedAt.IsZero() {
		t.Fatalf("无NodeMetricsSource的缓存必须为空: %+v %v", cached, cachedAt)
	}
	// Pod collection still works through the pod path.
	samples, _, _, err := hub.Latest(context.Background())
	if err != nil || len(samples) == 0 {
		t.Fatalf("pod路径不受影响: %v %v", samples, err)
	}
}

// TestMetricsHubNodeCachedSnapshotNilHubSafe mirrors CachedSnapshot's nil-hub
// contract for the node variant.
func TestMetricsHubNodeCachedSnapshotNilHubSafe(t *testing.T) {
	var nilHub *metricsHub
	cached, cachedAt := nilHub.CachedNodeSnapshot()
	if cached != nil || !cachedAt.IsZero() {
		t.Fatalf("nil hub必须安全返回空: %+v %v", cached, cachedAt)
	}
	sysCached, sysAt := nilHub.CachedSystemSnapshot()
	if sysCached != nil || !sysAt.IsZero() {
		t.Fatalf("nil hub system snapshot必须安全返回空: %+v %v", sysCached, sysAt)
	}
	// RefreshAsync on nil hub must be a safe no-op.
	nilHub.RefreshAsync(context.Background())
}

type fakeSystemMetricsSource struct {
	fakeMetricsSource
	sysCalls atomic.Int32
	delay    time.Duration
}

var _ SystemMetricsSource = (*fakeSystemMetricsSource)(nil)

func (f *fakeSystemMetricsSource) CollectWithSystem(ctx context.Context) ([]kube.MetricSample, []kube.SystemPodMetricSample, error) {
	f.sysCalls.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	cpu := 0.125
	mem := int64(64 << 20)
	rx := int64(1024)
	return []kube.MetricSample{{CollectedAt: time.Now().UTC(), PodUID: "app-1", Container: "app"}},
		[]kube.SystemPodMetricSample{{CollectedAt: time.Now().UTC(), PodUID: "sys-1", CPUCores: &cpu, MemoryWorkingSetBytes: &mem, NetworkRxBytesPerSec: &rx}},
		nil
}

func TestMetricsHubSystemSnapshotAndRefreshAsyncSingleFlight(t *testing.T) {
	source := &fakeSystemMetricsSource{delay: 30 * time.Millisecond}
	hub := newMetricsHub(source, time.Second)

	// Zero-app cluster: concurrent RefreshAsync triggers exactly one CollectWithSystem.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hub.RefreshAsync(context.Background())
		}()
	}
	wg.Wait()

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if snap, at := hub.CachedSystemSnapshot(); len(snap) == 1 && !at.IsZero() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap, at := hub.CachedSystemSnapshot()
	if len(snap) != 1 || at.IsZero() {
		t.Fatalf("expected populated system snapshot after RefreshAsync, got len=%d at=%v", len(snap), at)
	}
	if sample := snap["sys-1"]; sample.MemoryWorkingSetBytes == nil || *sample.MemoryWorkingSetBytes != 64<<20 {
		t.Fatalf("unexpected system sample: %+v", sample)
	}
	// CachedSystemSnapshot never triggers extra scrapes, and fresh RefreshAsync is a no-op.
	hub.RefreshAsync(context.Background())
	_, _ = hub.CachedSystemSnapshot()
	if got := source.sysCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 CollectWithSystem call, got %d", got)
	}
	if got := source.callCount(); got != 0 {
		t.Fatalf("expected CollectWithSystem to replace Collect, got Collect=%d", got)
	}
}

type flakySystemMetricsSource struct {
	fakeMetricsSource
	fail atomic.Bool
}

var _ SystemMetricsSource = (*flakySystemMetricsSource)(nil)

func (f *flakySystemMetricsSource) CollectWithSystem(context.Context) ([]kube.MetricSample, []kube.SystemPodMetricSample, error) {
	if f.fail.Load() {
		return nil, nil, errors.New("kubelet down")
	}
	cpu := 0.25
	mem := int64(32 << 20)
	return []kube.MetricSample{{CollectedAt: time.Now().UTC(), PodUID: "app-1", Container: "app"}},
		[]kube.SystemPodMetricSample{{CollectedAt: time.Now().UTC(), PodUID: "sys-1", CPUCores: &cpu, MemoryWorkingSetBytes: &mem}},
		nil
}

func TestMetricsHubSystemSnapshotClearsOnFailureAndStalenessThenRecovers(t *testing.T) {
	source := &flakySystemMetricsSource{}
	hub := newMetricsHub(source, 5*time.Millisecond)

	// 1. Initial success populates the system snapshot.
	if _, _, _, err := hub.Latest(context.Background()); err != nil {
		t.Fatalf("initial scrape failed: %v", err)
	}
	if snap, _ := hub.CachedSystemSnapshot(); len(snap) != 1 {
		t.Fatalf("expected populated system snapshot, got %d", len(snap))
	}

	// 2. Subsequent scrape failure clears CachedSystemSnapshot immediately.
	source.fail.Store(true)
	time.Sleep(10 * time.Millisecond)
	if _, _, _, err := hub.Latest(context.Background()); err == nil {
		t.Fatal("expected scrape error")
	}
	if snap, at := hub.CachedSystemSnapshot(); snap != nil || !at.IsZero() {
		t.Fatalf("expected nil system snapshot after failure, got %+v %v", snap, at)
	}

	// 3. Recovery repopulates the snapshot.
	source.fail.Store(false)
	time.Sleep(10 * time.Millisecond)
	if _, _, _, err := hub.Latest(context.Background()); err != nil {
		t.Fatalf("recovery scrape failed: %v", err)
	}
	if snap, _ := hub.CachedSystemSnapshot(); len(snap) != 1 {
		t.Fatalf("expected recovered system snapshot, got %d", len(snap))
	}

	// 4. Snapshot older than 90s freshness window returns nil even without error.
	hub.mu.Lock()
	hub.lastSystemSuccessAt = time.Now().UTC().Add(-systemMetricsFreshnessWindow - time.Second)
	hub.mu.Unlock()
	if snap, at := hub.CachedSystemSnapshot(); snap != nil || !at.IsZero() {
		t.Fatalf("expected stale system snapshot (>90s) to return nil, got %+v %v", snap, at)
	}
}
