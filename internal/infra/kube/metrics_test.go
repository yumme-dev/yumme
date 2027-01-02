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
	"k8s.io/apimachinery/pkg/types"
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
		if (r.URL.Path != "/metrics/resource" && r.URL.Path != "/metrics/cadvisor") || r.Header.Get("Authorization") != "Bearer restricted" {
			t.Error("请求不符合nodes/metrics契约")
		}
		if redirect {
			http.Redirect(w, r, "https://other.example"+r.URL.Path, http.StatusFound)
			return
		}
		if r.URL.Path == "/metrics/cadvisor" {
			w.WriteHeader(http.StatusNotFound)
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
		if r.URL.Path == "/metrics/cadvisor" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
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

func cadvisorText(netEth0Rx, netCni0Rx, netLoRx, netTx, diskDev1Read, diskDev2Read, diskWrite float64) []byte {
	return []byte(fmt.Sprintf(`# TYPE container_network_receive_bytes_total counter
container_network_receive_bytes_total{container="",interface="eth0",namespace="runtime",pod="app-pod"} %g
container_network_receive_bytes_total{container="",interface="cni0",namespace="runtime",pod="app-pod"} %g
container_network_receive_bytes_total{container="",interface="lo",namespace="runtime",pod="app-pod"} %g
container_network_receive_bytes_total{container="app",interface="eth0",namespace="runtime",pod="app-pod"} 999999
container_network_receive_bytes_total{container="",interface="eth0",namespace="foreign",pod="app-pod"} 888888
# TYPE container_network_transmit_bytes_total counter
container_network_transmit_bytes_total{container="",interface="eth0",namespace="runtime",pod="app-pod"} %g
container_network_transmit_bytes_total{container="",interface="lo",namespace="runtime",pod="app-pod"} 777777
# TYPE container_fs_reads_bytes_total counter
container_fs_reads_bytes_total{container="app",device="/dev/vda1",namespace="runtime",pod="app-pod"} %g
container_fs_reads_bytes_total{container="app",device="/dev/vdb1",namespace="runtime",pod="app-pod"} %g
container_fs_reads_bytes_total{container="POD",device="/dev/vda1",namespace="runtime",pod="app-pod"} 555555
# TYPE container_fs_writes_bytes_total counter
container_fs_writes_bytes_total{container="app",device="/dev/vda1",namespace="runtime",pod="app-pod"} %g
container_fs_writes_bytes_total{broken line
container_unrelated_metric{container="app",namespace="runtime",pod="app-pod"} 42
`, netEth0Rx, netCni0Rx, netLoRx, netTx, diskDev1Read, diskDev2Read, diskWrite))
}

func TestCadvisorIOFirstSampleRatesIdleRestartAndFiltering(t *testing.T) {
	a, client, _ := fixture(t)
	c := change(a)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "pod-uid", Labels: runtimeLabels(c)}, Spec: corev1.PodSpec{NodeName: a.config.Node.Name}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	_ = client.Tracker().Add(p)
	m := &MetricsCollector{adapter: a, previous: map[metricIdentity]cpuPoint{}, previousNet: map[types.UID]netIOPoint{}, previousDisk: map[metricIdentity]diskIOPoint{}}
	at := time.Unix(2000, 0)

	// First sample establishes baselines; all four IO rates stay nil.
	first, err := m.samplesWithCadvisor(ctx, [][]byte{metricText(10, 10, 1024)}, [][]byte{cadvisorText(1000, 500, 99999, 2000, 3000, 1000, 500)}, at)
	if err != nil || len(first) != 1 {
		t.Fatal(first, err)
	}
	if first[0].NetworkRxBytesPerSec != nil || first[0].NetworkTxBytesPerSec != nil || first[0].DiskReadBytesPerSec != nil || first[0].DiskWriteBytesPerSec != nil {
		t.Fatalf("first sample IO rates must be nil: %+v", first[0])
	}

	// Second sample (+10s): multi-NIC and multi-device deltas are summed; lo/non-app/foreign are excluded.
	second, err := m.samplesWithCadvisor(ctx, [][]byte{metricText(11, 10, 1024)}, [][]byte{cadvisorText(1600, 900, 500000, 2500, 4200, 1800, 900)}, at.Add(10*time.Second))
	if err != nil || len(second) != 1 {
		t.Fatal(second, err)
	}
	s := second[0]
	if s.NetworkRxBytesPerSec == nil || *s.NetworkRxBytesPerSec != 100 {
		t.Fatalf("want rx=100, got %v", s.NetworkRxBytesPerSec)
	}
	if s.NetworkTxBytesPerSec == nil || *s.NetworkTxBytesPerSec != 50 {
		t.Fatalf("want tx=50, got %v", s.NetworkTxBytesPerSec)
	}
	if s.DiskReadBytesPerSec == nil || *s.DiskReadBytesPerSec != 200 {
		t.Fatalf("want diskRead=200, got %v", s.DiskReadBytesPerSec)
	}
	if s.DiskWriteBytesPerSec == nil || *s.DiskWriteBytesPerSec != 40 {
		t.Fatalf("want diskWrite=40, got %v", s.DiskWriteBytesPerSec)
	}

	// Third sample (+10s): unchanged counters report real 0 B/s (non-nil pointer to 0).
	idle, err := m.samplesWithCadvisor(ctx, [][]byte{metricText(11, 10, 1024)}, [][]byte{cadvisorText(1600, 900, 600000, 2500, 4200, 1800, 900)}, at.Add(20*time.Second))
	if err != nil || len(idle) != 1 {
		t.Fatal(idle, err)
	}
	for name, val := range map[string]*int64{"rx": idle[0].NetworkRxBytesPerSec, "tx": idle[0].NetworkTxBytesPerSec, "read": idle[0].DiskReadBytesPerSec, "write": idle[0].DiskWriteBytesPerSec} {
		if val == nil || *val != 0 {
			t.Fatalf("idle %s should be non-nil 0, got %v", name, val)
		}
	}

	// Fourth sample (+10s): container restart resets disk rates to nil; rx counter rollback resets only rx.
	restarted, err := m.samplesWithCadvisor(ctx, [][]byte{metricText(12, 20, 1024)}, [][]byte{cadvisorText(100, 50, 600000, 2800, 5000, 2000, 1200)}, at.Add(30*time.Second))
	if err != nil || len(restarted) != 1 {
		t.Fatal(restarted, err)
	}
	r := restarted[0]
	if r.NetworkRxBytesPerSec != nil {
		t.Fatalf("rx rollback should emit nil, got %d", *r.NetworkRxBytesPerSec)
	}
	if r.NetworkTxBytesPerSec == nil || *r.NetworkTxBytesPerSec != 30 {
		t.Fatalf("tx should remain valid (30), got %v", r.NetworkTxBytesPerSec)
	}
	if r.DiskReadBytesPerSec != nil || r.DiskWriteBytesPerSec != nil {
		t.Fatalf("container restart should reset disk IO rates to nil: %+v", r)
	}
}

func TestMetricsCadvisor404DegradesGracefully(t *testing.T) {
	a, client, _ := fixture(t)
	c := change(a)
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "pod-uid", Labels: runtimeLabels(c)}, Spec: corev1.PodSpec{NodeName: a.config.Node.Name}}
	_ = client.Tracker().Add(p)
	var scrapes atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics/resource":
			n := scrapes.Add(1)
			_, _ = w.Write(metricText(float64(10*n), 1, 2048))
		case "/metrics/cadvisor":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	m, err := a.Metrics(MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if _, err := m.Collect(ctx); err != nil {
		t.Fatalf("first collect should succeed despite cadvisor 404: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	samples, err := m.Collect(ctx)
	if err != nil || len(samples) != 1 {
		t.Fatalf("second collect should succeed despite cadvisor 404: %+v %v", samples, err)
	}
	if samples[0].CPUCores == nil || samples[0].MemoryWorkingSetBytes == nil || *samples[0].MemoryWorkingSetBytes != 2048 {
		t.Fatalf("CPU/memory should remain populated: %+v", samples[0])
	}
	if samples[0].NetworkRxBytesPerSec != nil || samples[0].NetworkTxBytesPerSec != nil || samples[0].DiskReadBytesPerSec != nil || samples[0].DiskWriteBytesPerSec != nil {
		t.Fatalf("IO fields must remain nil when cadvisor is unavailable: %+v", samples[0])
	}
}

func TestCollectWithSystemSingleScrapeAndFiltering(t *testing.T) {
	a, client, _ := fixture(t)
	c := change(a)
	appPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: "runtime", UID: "app-uid", Labels: runtimeLabels(c)},
		Spec:       corev1.PodSpec{NodeName: a.config.Node.Name, Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	sysPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "yumme-server-0", Namespace: "yumme-system", UID: "sys-srv-uid", Labels: map[string]string{"app.kubernetes.io/name": "yumme-server"}},
		Spec: corev1.PodSpec{
			NodeName:       a.config.Node.Name,
			InitContainers: []corev1.Container{{Name: "init-worker-tls"}},
			Containers:     []corev1.Container{{Name: "server"}, {Name: "sidecar"}},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	traefikPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik-0", Namespace: "kube-system", UID: "sys-tf-uid", Labels: map[string]string{"app.kubernetes.io/name": "traefik"}},
		Spec:       corev1.PodSpec{NodeName: a.config.Node.Name, Containers: []corev1.Container{{Name: "traefik"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	corednsPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "coredns-0", Namespace: "kube-system", UID: "sys-dns-uid", Labels: map[string]string{"k8s-app": "kube-dns"}},
		Spec:       corev1.PodSpec{NodeName: a.config.Node.Name, Containers: []corev1.Container{{Name: "coredns"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	jobPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "yumme-rustfs-init-0", Namespace: "yumme-system", UID: "sys-job-uid"},
		Spec:       corev1.PodSpec{NodeName: a.config.Node.Name, Containers: []corev1.Container{{Name: "init"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodSucceeded},
	}
	for _, p := range []*corev1.Pod{appPod, sysPod, traefikPod, corednsPod, jobPod} {
		if err := client.Tracker().Add(p); err != nil {
			t.Fatal(err)
		}
	}

	var resourceHits, cadvisorHits atomic.Int32
	var step atomic.Int32
	resourceBody := func(s int32) []byte {
		f := float64(s)
		return []byte(fmt.Sprintf(`# TYPE container_cpu_usage_seconds_total counter
container_cpu_usage_seconds_total{namespace="runtime",pod="app-pod",container="app"} %g
container_cpu_usage_seconds_total{namespace="yumme-system",pod="yumme-server-0",container="server"} %g
container_cpu_usage_seconds_total{namespace="yumme-system",pod="yumme-server-0",container="sidecar"} %g
container_cpu_usage_seconds_total{namespace="yumme-system",pod="yumme-server-0",container="init-worker-tls"} 999
container_cpu_usage_seconds_total{namespace="kube-system",pod="traefik-0",container="traefik"} %g
container_cpu_usage_seconds_total{namespace="kube-system",pod="coredns-0",container="coredns"} %g
# TYPE container_start_time_seconds gauge
container_start_time_seconds{namespace="runtime",pod="app-pod",container="app"} 10
container_start_time_seconds{namespace="yumme-system",pod="yumme-server-0",container="server"} 20
container_start_time_seconds{namespace="yumme-system",pod="yumme-server-0",container="sidecar"} 20
container_start_time_seconds{namespace="yumme-system",pod="yumme-server-0",container="init-worker-tls"} 15
container_start_time_seconds{namespace="kube-system",pod="traefik-0",container="traefik"} 30
# TYPE container_memory_working_set_bytes gauge
container_memory_working_set_bytes{namespace="runtime",pod="app-pod",container="app"} 1000
container_memory_working_set_bytes{namespace="yumme-system",pod="yumme-server-0",container="server"} 4096
container_memory_working_set_bytes{namespace="yumme-system",pod="yumme-server-0",container="sidecar"} 1024
container_memory_working_set_bytes{namespace="yumme-system",pod="yumme-server-0",container="init-worker-tls"} 88888
container_memory_working_set_bytes{namespace="kube-system",pod="traefik-0",container="traefik"} 2048
container_memory_working_set_bytes{namespace="kube-system",pod="coredns-0",container="coredns"} 77777
`, 10+f, 20+2*f, 5+f, 30+f, 50+f))
	}
	cadvisorBody := func(s int32) []byte {
		f := float64(s)
		return []byte(fmt.Sprintf(`container_network_receive_bytes_total{container="",interface="eth0",namespace="yumme-system",pod="yumme-server-0"} %g
container_network_receive_bytes_total{container="",interface="lo",namespace="yumme-system",pod="yumme-server-0"} %g
container_network_transmit_bytes_total{container="",interface="eth0",namespace="yumme-system",pod="yumme-server-0"} %g
container_fs_reads_bytes_total{container="server",device="/dev/vda1",namespace="yumme-system",pod="yumme-server-0"} %g
container_fs_writes_bytes_total{container="server",device="/dev/vda1",namespace="yumme-system",pod="yumme-server-0"} %g
container_fs_reads_bytes_total{container="init-worker-tls",device="/dev/vda1",namespace="yumme-system",pod="yumme-server-0"} %g
container_network_receive_bytes_total{container="",interface="eth0",namespace="kube-system",pod="traefik-0"} %g
container_network_receive_bytes_total{container="",interface="eth0",namespace="kube-system",pod="coredns-0"} %g
`, 1000+500*f, 99999*f, 2000+250*f, 3000+100*f, 4000+0*f, 99999*f, 500+100*f, 99999*f))
	}

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics/resource":
			resourceHits.Add(1)
			_, _ = w.Write(resourceBody(step.Load()))
		case "/metrics/cadvisor":
			cadvisorHits.Add(1)
			_, _ = w.Write(cadvisorBody(step.Load()))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	m, err := a.Metrics(MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// First pass: establishes baselines; only memory is populated.
	step.Store(1)
	apps1, sys1, err := m.CollectWithSystem(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if resourceHits.Load() != 1 || cadvisorHits.Load() != 1 {
		t.Fatalf("expected single resource+cadvisor scrape, got resource=%d cadvisor=%d", resourceHits.Load(), cadvisorHits.Load())
	}
	if len(apps1) != 1 || len(sys1) != 2 {
		t.Fatalf("expected 1 app sample and 2 system samples (server+traefik), got app=%d sys=%d", len(apps1), len(sys1))
	}
	sysMap1 := map[types.UID]SystemPodMetricSample{}
	for _, s := range sys1 {
		sysMap1[s.PodUID] = s
	}
	srv1 := sysMap1["sys-srv-uid"]
	if srv1.MemoryWorkingSetBytes == nil || *srv1.MemoryWorkingSetBytes != 5120 {
		t.Fatalf("init container must be excluded from memory sum (4096+1024=5120), got %v", srv1.MemoryWorkingSetBytes)
	}
	if srv1.CPUCores != nil || srv1.NetworkRxBytesPerSec != nil || srv1.DiskReadBytesPerSec != nil || srv1.DiskWriteBytesPerSec != nil {
		t.Fatalf("first pass rates must be nil: %+v", srv1)
	}
	if _, leaked := sysMap1["sys-dns-uid"]; leaked {
		t.Fatal("coredns must never be collected")
	}
	if _, leaked := sysMap1["sys-job-uid"]; leaked {
		t.Fatal("terminal job pod must never be collected")
	}

	// Second pass: rates are populated; idle write counter reports real 0 B/s.
	time.Sleep(20 * time.Millisecond)
	step.Store(2)
	apps2, sys2, err := m.CollectWithSystem(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if resourceHits.Load() != 2 || cadvisorHits.Load() != 2 {
		t.Fatalf("expected exactly one scrape per pass, got resource=%d cadvisor=%d", resourceHits.Load(), cadvisorHits.Load())
	}
	if len(apps2) != 1 || apps2[0].CPUCores == nil || *apps2[0].CPUCores <= 0 {
		t.Fatalf("app sample affected by system collection: %+v", apps2)
	}
	sysMap2 := map[types.UID]SystemPodMetricSample{}
	for _, s := range sys2 {
		sysMap2[s.PodUID] = s
	}
	srv2 := sysMap2["sys-srv-uid"]
	if srv2.CPUCores == nil || *srv2.CPUCores <= 0 {
		t.Fatalf("expected positive CPUCores for yumme-server: %+v", srv2)
	}
	if srv2.NetworkRxBytesPerSec == nil || *srv2.NetworkRxBytesPerSec <= 0 {
		t.Fatalf("expected positive NetworkRxBytesPerSec for yumme-server: %+v", srv2)
	}
	if srv2.NetworkTxBytesPerSec == nil || *srv2.NetworkTxBytesPerSec <= 0 {
		t.Fatalf("expected positive NetworkTxBytesPerSec for yumme-server: %+v", srv2)
	}
	if srv2.DiskReadBytesPerSec == nil || *srv2.DiskReadBytesPerSec <= 0 {
		t.Fatalf("expected positive DiskReadBytesPerSec for yumme-server: %+v", srv2)
	}
	if srv2.DiskWriteBytesPerSec == nil || *srv2.DiskWriteBytesPerSec != 0 {
		t.Fatalf("idle disk write counter must report non-nil 0, got %v", srv2.DiskWriteBytesPerSec)
	}
	tf2 := sysMap2["sys-tf-uid"]
	if tf2.CPUCores == nil || tf2.MemoryWorkingSetBytes == nil || *tf2.MemoryWorkingSetBytes != 2048 {
		t.Fatalf("unexpected traefik sample: %+v", tf2)
	}
	if tf2.DiskReadBytesPerSec != nil || tf2.DiskWriteBytesPerSec != nil {
		t.Fatalf("missing cadvisor disk IO must stay nil: %+v", tf2)
	}
}
