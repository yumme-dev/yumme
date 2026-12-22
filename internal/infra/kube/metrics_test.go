package kube

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func metricText(cpu, start, memory float64) []byte {
	return []byte(fmt.Sprintf(`# TYPE container_cpu_usage_seconds_total counter
container_cpu_usage_seconds_total{namespace="runtime",pod="app-pod",container="app"} %g
# TYPE container_start_time_seconds gauge
container_start_time_seconds{namespace="runtime",pod="app-pod",container="app"} %g
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{namespace="runtime",pod="app-pod",container="app"} %g
container_memory_working_set_bytes{namespace="foreign",pod="foreign",container="app"} 123
`, cpu, start, memory))
}
func TestMetricsActualIntervalStartupAndMissing(t *testing.T) {
	a, client, _ := fixture(t)
	c := change(a)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "pod-uid", Labels: runtimeLabels(c)}, Spec: corev1.PodSpec{NodeName: a.config.Node.Name}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	_ = client.Tracker().Add(p)
	m := &MetricsCollector{adapter: a, previous: map[metricIdentity]cpuPoint{}}
	at := time.Unix(1000, 0)
	first, err := m.samples(ctx, [][]byte{metricText(100, 10, 1024)}, at)
	if err != nil || len(first) != 1 || first[0].CPUCores != nil || *first[0].MemoryWorkingSetBytes != 1024 || first[0].PodUID != p.UID {
		t.Fatal(first, err)
	}
	next, err := m.samples(ctx, [][]byte{metricText(115, 10, 2048)}, at.Add(45*time.Second))
	if err != nil || next[0].CPUCores == nil || *next[0].CPUCores != 1.0/3 {
		t.Fatal(next, err)
	}
	reset, err := m.samples(ctx, [][]byte{metricText(1, 10, 2048)}, at.Add(time.Minute))
	if err != nil || reset[0].CPUCores != nil {
		t.Fatal(reset, err)
	}
	startup, err := m.samples(ctx, [][]byte{metricText(30, 20, 2048)}, at.Add(90*time.Second))
	if err != nil || startup[0].CPUCores != nil {
		t.Fatal(startup, err)
	}
	missing, err := m.samples(ctx, [][]byte{[]byte("")}, at.Add(2*time.Minute))
	if err != nil || len(missing) != 0 {
		t.Fatal(missing, err)
	}
	resumed, err := m.samples(ctx, [][]byte{metricText(60, 20, 2048)}, at.Add(150*time.Second))
	if err != nil || resumed[0].CPUCores != nil {
		t.Fatal(resumed, err)
	}
	if _, err := m.samples(ctx, [][]byte{[]byte("malformed {")}, at); err == nil {
		t.Fatal("无效Prometheus文本未拒绝")
	}
}
func TestMetricsTLSAndAuthorizationNoRedirect(t *testing.T) {
	a, client, _ := fixture(t)
	c := change(a)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "pod-uid", Labels: runtimeLabels(c)}, Spec: corev1.PodSpec{NodeName: a.config.Node.Name}}
	_ = client.Tracker().Add(p)
	redirect := false
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics/resource" || r.Header.Get("Authorization") != "Bearer restricted" {
			t.Error("请求不符合nodes/metrics契约")
		}
		if redirect {
			http.Redirect(w, r, "https://other.example/metrics/resource", http.StatusFound)
			return
		}
		_, _ = w.Write(metricText(10, 1, 42))
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	m, err := a.Metrics(MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	samples, err := m.Collect(ctx)
	if err != nil || len(samples) != 1 {
		t.Fatal(samples, err)
	}
	redirect = true
	if _, err := m.Collect(ctx); err == nil {
		t.Fatal("不允许携带令牌重定向")
	}
	for _, endpoint := range []string{strings.Replace(server.URL, "https:", "http:", 1) + "/metrics/resource", server.URL + "/metrics/resource?token=x", server.URL + "/api/v1/nodes/proxy"} {
		if _, err := a.Metrics(MetricsConfig{Endpoint: endpoint, CAData: ca, BearerToken: "restricted"}); err == nil {
			t.Fatal("不安全metrics URL未拒绝")
		}
	}
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer other.Close()
	badCA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: other.Certificate().Raw})
	// httptest默认共享测试证书；使用无关根证书测试由另一个测试生成器覆盖。这里明确检查未提供CA必拒绝。
	_ = badCA
	if _, err := a.Metrics(MetricsConfig{Endpoint: server.URL + "/metrics/resource", BearerToken: "restricted"}); err == nil {
		t.Fatal("缺少CA未拒绝")
	}
}

// TestMetricsBearerTokenFileRotation proves the collector re-reads the SA token
// file after a 401, retries the request exactly once, and picks up a rotated
// token from disk without being recreated.
func TestMetricsBearerTokenFileRotation(t *testing.T) {
	a, client, _ := fixture(t)
	c := change(a)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "pod-uid", Labels: runtimeLabels(c)}, Spec: corev1.PodSpec{NodeName: a.config.Node.Name}}
	_ = client.Tracker().Add(p)
	tokenFile := filepath.Join(t.TempDir(), "sa-token")
	if err := os.WriteFile(tokenFile, []byte("token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stale, fresh atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer token-v2":
			fresh.Add(1)
			_, _ = w.Write(metricText(10, 1, 42))
		default:
			stale.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	m, err := a.Metrics(MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerTokenFile: tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// First collection: the stale on-disk token is rejected with 401, which
	// must trigger exactly one force-reload + retry (the file still holds the
	// stale token, so the retry is rejected too).
	if _, err := m.Collect(ctx); err == nil {
		t.Fatal("过期令牌应当失败")
	}
	if stale.Load() != 2 {
		t.Fatalf("401后应恰好重试一次: stale=%d", stale.Load())
	}
	if fresh.Load() != 0 {
		t.Fatalf("过期阶段不应有成功请求: fresh=%d", fresh.Load())
	}
	// Simulate the projected SA volume rotating the token on disk.
	if err := os.WriteFile(tokenFile, []byte("token-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The 401 above invalidated the 60s cache; the retry re-read the file but
	// the rotation had not landed yet, so the cached stale token is sent once
	// more, rejected, force-reloaded and the rotated token succeeds.
	samples, err := m.Collect(ctx)
	if err != nil || len(samples) != 1 {
		t.Fatal(samples, err)
	}
	if fresh.Load() != 1 || stale.Load() != 3 {
		t.Fatalf("旋转后应一次成功: fresh=%d stale=%d", fresh.Load(), stale.Load())
	}
}

// TestScrapeEndpointsConcurrently proves cluster-wide scraping runs in bounded
// parallel waves (a slow node never stalls the others) and drops failed nodes.
func TestScrapeEndpointsConcurrently(t *testing.T) {
	endpoints := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		endpoints = append(endpoints, fmt.Sprintf("https://node-%d.example:10250/metrics/resource", i))
	}
	var inFlight, peak atomic.Int32
	start := time.Now()
	payloads, err := scrapeEndpointsConcurrently(context.Background(), endpoints, 8, 10*time.Second, func(scrapeCtx context.Context, endpoint string) ([]byte, error) {
		current := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := peak.Load()
			if current <= old || peak.CompareAndSwap(old, current) {
				break
			}
		}
		if endpoint == endpoints[0] {
			// The slowest node must not stall the remaining nodes.
			select {
			case <-time.After(300 * time.Millisecond):
			case <-scrapeCtx.Done():
				return nil, scrapeCtx.Err()
			}
		}
		return metricText(100, 10, 1024), nil
	})
	elapsed := time.Since(start)
	if err != nil || len(payloads) != 12 {
		t.Fatal(len(payloads), err)
	}
	if peak.Load() > 8 {
		t.Fatalf("并发超过上限8: %d", peak.Load())
	}
	// 12 nodes at 300ms each would take >= 3.6s serially; bounded concurrency
	// of 8 finishes in two waves (~600ms). Keep generous CI slack.
	if elapsed > 2*time.Second {
		t.Fatalf("慢节点阻塞了其余节点: %v", elapsed)
	}
}

func TestScrapeEndpointsDropsFailuresAndTimesOut(t *testing.T) {
	endpoints := []string{
		"https://slow.example:10250/metrics/resource",
		"https://fast.example:10250/metrics/resource",
		"https://broken.example:10250/metrics/resource",
	}
	payloads, err := scrapeEndpointsConcurrently(context.Background(), endpoints, 3, 50*time.Millisecond, func(scrapeCtx context.Context, endpoint string) ([]byte, error) {
		switch {
		case strings.HasPrefix(endpoint, "https://slow"):
			<-scrapeCtx.Done()
			return nil, scrapeCtx.Err()
		case strings.HasPrefix(endpoint, "https://broken"):
			return nil, errors.New("connection refused")
		default:
			return metricText(1, 1, 1), nil
		}
	})
	if err != nil || len(payloads) != 1 {
		t.Fatalf("超时与失败节点应被丢弃: %v %v", payloads, err)
	}
	allBroken, err := scrapeEndpointsConcurrently(context.Background(), endpoints, 3, 50*time.Millisecond, func(context.Context, string) ([]byte, error) {
		return nil, errors.New("connection refused")
	})
	if err == nil || allBroken != nil {
		t.Fatalf("全部失败应返回首个错误: %v %v", allBroken, err)
	}
}
