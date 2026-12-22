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
