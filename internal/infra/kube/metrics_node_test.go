// Node /stats/summary collector tests: prove parsing, CPU delta vs
// usageNanoCores fallback, [0,100] clamping, network interface summing with
// top-level fallback and counter reset, SA token refresh on 401, unready-node
// skipping, departed-node pruning, and whole-pass failure reporting. All fakes
// run locally against a scripted TLS kubelet; no real cluster.
package kube

import (
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// summaryNode builds a Node object for the fake tracker with the given readiness,
// InternalIP and physical capacity.
func summaryNode(name, uid, ip string, ready bool, cpuMilli, memoryBytes int64) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(uid)}}
	if ready {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	}
	if ip != "" {
		node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}
	}
	node.Status.Capacity = corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(cpuMilli, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(memoryBytes, resource.BinarySI),
	}
	return node
}

// caPEM returns a valid PEM certificate for MetricsConfig CA validation in
// tests that never actually dial the CA-protected endpoint.
func caPEM(t *testing.T) []byte {
	t.Helper()
	throwaway := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(throwaway.Close)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: throwaway.Certificate().Raw})
}

// summaryBody renders one kubelet /stats/summary node payload. interfaces is
// injected verbatim so tests control per-interface counters; pass "[]" to
// exercise the top-level rxBytes/txBytes fallback.
func summaryBody(nodeName, cpuTime string, usageNanoCores, usageCoreNanoSeconds, workingSet, fsUsed, fsCap, netRx, netTx float64, interfaces string) []byte {
	return []byte(fmt.Sprintf(`{
  "node": {
    "nodeName": %q,
    "startTime": "2023-12-31T00:00:00Z",
    "cpu": {"time": %q, "usageNanoCores": %g, "usageCoreNanoSeconds": %g},
    "memory": {"time": %q, "availableBytes": 8589934592, "workingSetBytes": %g},
    "fs": {"usedBytes": %g, "capacityBytes": %g},
    "network": {"time": %q, "rxBytes": %g, "txBytes": %g, "interfaces": %s},
    "rlimit": {"maxpid": 32768, "curproc": 42}
  },
  "pods": []
}`, nodeName, cpuTime, usageNanoCores, usageCoreNanoSeconds, cpuTime, workingSet, fsUsed, fsCap, cpuTime, netRx, netTx, interfaces))
}

func interfacesJSON(entries ...string) string {
	out := "["
	for i, entry := range entries {
		if i > 0 {
			out += ","
		}
		out += entry
	}
	return out + "]"
}

// summaryServer runs a scripted TLS kubelet: every /stats/summary request
// consumes the next script entry (call is 1-based). Requests to any other path
// fail the test. script returns (status, body).
func summaryServer(t *testing.T, script func(call int) (int, []byte)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != statsSummaryPath {
			t.Errorf("node scrape path must be %s, got %s", statsSummaryPath, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		status, body := script(int(calls.Add(1)))
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

// newSummaryCollector builds a MetricsCollector whose node scrapes resolve to
// the test server via the endpoint override.
func newSummaryCollector(t *testing.T, a *Adapter, server *httptest.Server, mutate func(*MetricsConfig)) *MetricsCollector {
	t.Helper()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	cfg := MetricsConfig{Endpoint: server.URL + "/metrics/resource", CAData: ca, BearerToken: "restricted"}
	if mutate != nil {
		mutate(&cfg)
	}
	m, err := a.Metrics(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m
}

// TestCollectNodesParsingFallbackAndRates proves the summary is parsed into
// every sample field, the first scrape falls back to usageNanoCores for CPU
// (rates 0 for network), and the second scrape derives both from counter
// deltas over the kubelet-reported elapsed time.
func TestCollectNodesParsingFallbackAndRates(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	server, _ := summaryServer(t, func(call int) (int, []byte) {
		switch call {
		case 1:
			// Baseline: instantaneous 1e9 nano-cores on 4 cores = 25%;
			// interfaces sum rx=150 tx=225.
			ifaces := interfacesJSON(`{"name":"eth0","rxBytes":100,"txBytes":200}`, `{"name":"cni0","rxBytes":50,"txBytes":25}`)
			return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:00Z", 1e9, 100e9, 2048, 1000, 2000, 1000, 2000, ifaces)
		case 2:
			// +10s: counter delta = 20e9 core-ns / 10s / 4 cores = 50%;
			// interface sums rx=1200 tx=325 → 105 B/s and 10 B/s.
			ifaces := interfacesJSON(`{"name":"eth0","rxBytes":1150,"txBytes":300}`, `{"name":"cni0","rxBytes":50,"txBytes":25}`)
			return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:10Z", 2e9, 120e9, 4096, 3000, 2000, 1050, 100, ifaces)
		default:
			return http.StatusInternalServerError, nil
		}
	})
	m := newSummaryCollector(t, a, server, nil)

	first, err := m.CollectNodes(ctx)
	if err != nil || len(first) != 1 {
		t.Fatalf("首次采集失败: %v %v", first, err)
	}
	s := first[0]
	if s.NodeUID != types.UID("uid-a") || s.NodeName != "node-a" {
		t.Fatalf("节点身份错误: %+v", s)
	}
	if s.CPUUtilization != 25 {
		t.Fatalf("首次采集应回退usageNanoCores(25%%): %v", s.CPUUtilization)
	}
	if s.MemoryUsedBytes != 2048 || s.MemoryCapacityBytes != 16<<20 || s.DiskUsedBytes != 1000 || s.DiskCapacityBytes != 2000 {
		t.Fatalf("内存/磁盘字段解析错误: %+v", s)
	}
	if s.NetworkRxBytesPerSec != 0 || s.NetworkTxBytesPerSec != 0 {
		t.Fatalf("首次采集网络速率必须为0: %+v", s)
	}
	if s.CollectedAt.IsZero() {
		t.Fatalf("采集时刻缺失: %+v", s)
	}

	second, err := m.CollectNodes(ctx)
	if err != nil || len(second) != 1 {
		t.Fatalf("第二次采集失败: %v %v", second, err)
	}
	s = second[0]
	if s.CPUUtilization != 50 {
		t.Fatalf("CPU应来自计数器增量(50%%): %v", s.CPUUtilization)
	}
	if s.NetworkRxBytesPerSec != 105 || s.NetworkTxBytesPerSec != 10 {
		t.Fatalf("网络速率应为rx=105/tx=10 B/s: %+v", s)
	}
	if s.MemoryUsedBytes != 4096 || s.DiskUsedBytes != 3000 {
		t.Fatalf("第二次采集字段错误: %+v", s)
	}
}

// TestCollectNodesCPUClampAndCounterReset proves the percentage clamps to
// [0,100] on both the fallback and delta paths, and that a counter reset
// (usageCoreNanoSeconds decrease) re-establishes the baseline via the
// instantaneous fallback instead of producing a negative rate.
func TestCollectNodesCPUClampAndCounterReset(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	server, _ := summaryServer(t, func(call int) (int, []byte) {
		switch call {
		case 1:
			// 8e9 nano-cores on 4 cores = 200% → clamped to 100.
			return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:00Z", 8e9, 100e9, 2048, 1000, 2000, 0, 0, "[]")
		case 2:
			// Counter reset (30e9 < 100e9): fallback with 0 usage → 0%.
			return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:10Z", 0, 30e9, 2048, 1000, 2000, 0, 0, "[]")
		case 3:
			// +10s from the reset baseline: delta = 150e9 / 10s / 4 cores = 375% → clamped to 100.
			return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:20Z", 6e9, 180e9, 2048, 1000, 2000, 0, 0, "[]")
		default:
			return http.StatusInternalServerError, nil
		}
	})
	m := newSummaryCollector(t, a, server, nil)

	clamped, err := m.CollectNodes(ctx)
	if err != nil || clamped[0].CPUUtilization != 100 {
		t.Fatalf("超上限利用率必须截断为100: %v %v", clamped, err)
	}
	reset, err := m.CollectNodes(ctx)
	if err != nil || reset[0].CPUUtilization != 0 {
		t.Fatalf("计数器重置后应回退瞬时值(0%%): %v %v", reset, err)
	}
	overDelta, err := m.CollectNodes(ctx)
	if err != nil || overDelta[0].CPUUtilization != 100 {
		t.Fatalf("增量路径超上限也必须截断为100: %v %v", overDelta, err)
	}
}

// TestCollectNodesNetworkFallbackAndRollback proves the top-level rxBytes/txBytes
// fallback is used when kubelet reports no interfaces, and that a counter
// rollback emits 0 (never a negative rate) while the other direction stays valid.
func TestCollectNodesNetworkFallbackAndRollback(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	server, _ := summaryServer(t, func(call int) (int, []byte) {
		switch call {
		case 1:
			return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:00Z", 1e9, 100e9, 2048, 1000, 2000, 100, 200, "[]")
		case 2:
			// +10s top-level counters: rx delta 500 → 50 B/s, tx delta 100 → 10 B/s.
			return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:10Z", 1e9, 100e9, 2048, 1000, 2000, 600, 300, "[]")
		case 3:
			// rx rollback → 0; tx still advances → 10 B/s.
			return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:20Z", 1e9, 100e9, 2048, 1000, 2000, 100, 400, "[]")
		default:
			return http.StatusInternalServerError, nil
		}
	})
	m := newSummaryCollector(t, a, server, nil)

	if _, err := m.CollectNodes(ctx); err != nil {
		t.Fatal(err)
	}
	second, err := m.CollectNodes(ctx)
	if err != nil || second[0].NetworkRxBytesPerSec != 50 || second[0].NetworkTxBytesPerSec != 10 {
		t.Fatalf("顶层计数器回退速率错误: %+v %v", second, err)
	}
	third, err := m.CollectNodes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if third[0].NetworkRxBytesPerSec != 0 {
		t.Fatalf("计数器回滚必须产出0而不是负速率: %d", third[0].NetworkRxBytesPerSec)
	}
	if third[0].NetworkTxBytesPerSec != 10 {
		t.Fatalf("tx未回滚的方向应保持有效速率: %d", third[0].NetworkTxBytesPerSec)
	}
}

// TestCollectNodesBearerTokenFileRotation proves a 401 from the kubelet
// /stats/summary endpoint triggers exactly one force token-file reload and
// retry, and the rotated token succeeds without recreating the collector.
func TestCollectNodesBearerTokenFileRotation(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	tokenFile := t.TempDir() + "/sa-token"
	if err := os.WriteFile(tokenFile, []byte("token-v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stale, fresh atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != statsSummaryPath {
			t.Errorf("path = %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Header.Get("Authorization") {
		case "Bearer token-v2":
			fresh.Add(1)
			_, _ = w.Write(summaryBody("node-a", "2024-01-01T00:00:00Z", 1e9, 0, 2048, 1000, 2000, 0, 0, "[]"))
		default:
			stale.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()
	m := newSummaryCollector(t, a, server, func(cfg *MetricsConfig) { cfg.BearerTokenFile = tokenFile })

	if _, err := m.CollectNodes(ctx); err == nil {
		t.Fatal("过期令牌应当失败")
	}
	if stale.Load() != 2 {
		t.Fatalf("401后应恰好重试一次: stale=%d", stale.Load())
	}
	if err := os.WriteFile(tokenFile, []byte("token-v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	samples, err := m.CollectNodes(ctx)
	if err != nil || len(samples) != 1 {
		t.Fatalf("旋转后应一次成功: %v %v", samples, err)
	}
	if fresh.Load() != 1 {
		t.Fatalf("旋转后的令牌应成功一次: fresh=%d", fresh.Load())
	}
}

// TestCollectNodesSkipsUnreadyAndAddresslessNodes proves only Ready nodes with
// an InternalIP are scraped: one pass issues exactly one request and returns
// exactly one sample.
func TestCollectNodesSkipsUnreadyAndAddresslessNodes(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	_ = client.Tracker().Add(summaryNode("node-b", "uid-b", "10.0.0.2", false, 4000, 16<<20))
	_ = client.Tracker().Add(summaryNode("node-c", "uid-c", "", true, 4000, 16<<20))
	server, calls := summaryServer(t, func(int) (int, []byte) {
		return http.StatusOK, summaryBody("node-a", "2024-01-01T00:00:00Z", 1e9, 0, 2048, 1000, 2000, 0, 0, "[]")
	})
	m := newSummaryCollector(t, a, server, nil)
	samples, err := m.CollectNodes(ctx)
	if err != nil || len(samples) != 1 {
		t.Fatalf("只应采集到就绪且带InternalIP的节点: %v %v", samples, err)
	}
	if samples[0].NodeUID != types.UID("uid-a") {
		t.Fatalf("采样身份错误: %+v", samples[0])
	}
	if _, err := m.CollectNodes(ctx); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("两轮各只应请求一次(跳过未就绪与无IP节点): calls=%d", got)
	}
}

// TestCollectNodesPrunesDepartedNodes proves the per-node counter baselines are
// rebuilt each pass: after a node leaves the cluster its UID no longer occupies
// baseline memory.
func TestCollectNodesPrunesDepartedNodes(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	_ = client.Tracker().Add(summaryNode("node-b", "uid-b", "10.0.0.2", true, 4000, 16<<20))
	server, _ := summaryServer(t, func(int) (int, []byte) {
		return http.StatusOK, summaryBody("node", "2024-01-01T00:00:00Z", 1e9, 100e9, 2048, 1000, 2000, 100, 200, "[]")
	})
	m := newSummaryCollector(t, a, server, nil)
	first, err := m.CollectNodes(ctx)
	if err != nil || len(first) != 2 {
		t.Fatalf("两个就绪节点都应产出采样: %v %v", first, err)
	}
	m.mu.Lock()
	cpuLen, netLen := len(m.previousNodeCPU), len(m.previousNodeNet)
	_, cpuHasB := m.previousNodeCPU[types.UID("uid-b")]
	m.mu.Unlock()
	if cpuLen != 2 || netLen != 2 || !cpuHasB {
		t.Fatalf("基线应包含两个节点: cpu=%d net=%d", cpuLen, netLen)
	}
	if err := client.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("nodes"), "", "node-b"); err != nil {
		t.Fatal(err)
	}
	second, err := m.CollectNodes(ctx)
	if err != nil || len(second) != 1 || second[0].NodeUID != types.UID("uid-a") {
		t.Fatalf("离开的节点不应再产出采样: %v %v", second, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.previousNodeCPU) != 1 || len(m.previousNodeNet) != 1 {
		t.Fatalf("离开节点的基线必须被修剪: cpu=%v net=%v", m.previousNodeCPU, m.previousNodeNet)
	}
	if _, ok := m.previousNodeCPU[types.UID("uid-b")]; ok {
		t.Fatal("uid-b基线仍残留")
	}
}

// TestCollectNodesAllNodesFail proves a whole-pass failure (every Ready node
// unreachable) returns the scrape error instead of an empty sample set.
func TestCollectNodesAllNodesFail(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	_ = client.Tracker().Add(summaryNode("node-b", "uid-b", "10.0.0.2", true, 4000, 16<<20))
	server, _ := summaryServer(t, func(int) (int, []byte) {
		return http.StatusInternalServerError, []byte("kubelet down")
	})
	m := newSummaryCollector(t, a, server, nil)
	samples, err := m.CollectNodes(ctx)
	if err == nil || samples != nil {
		t.Fatalf("全部节点失败必须返回错误: %v %v", samples, err)
	}
	var statusErr *kubeletStatusError
	if !errors.As(err, &statusErr) || statusErr.status != http.StatusInternalServerError {
		t.Fatalf("应保留kubelet具体状态码: %v", err)
	}
}

// TestCollectNodesMalformedSummary proves an invalid JSON body fails the pass
// when no node yields a usable summary.
func TestCollectNodesMalformedSummary(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	server, _ := summaryServer(t, func(int) (int, []byte) {
		return http.StatusOK, []byte("<html>not json</html>")
	})
	m := newSummaryCollector(t, a, server, nil)
	samples, err := m.CollectNodes(ctx)
	if err == nil || samples != nil {
		t.Fatalf("无效JSON必须返回错误: %v %v", samples, err)
	}
}

// TestCollectNodesWithoutEligibleNodes proves an empty result is an explicit
// error when the cluster has no Ready node with an InternalIP, and no scrape
// is attempted.
func TestCollectNodesWithoutEligibleNodes(t *testing.T) {
	a, _, _ := fixture(t) // fixture's node is Ready but has no InternalIP
	server, calls := summaryServer(t, func(int) (int, []byte) { return http.StatusOK, []byte("{}") })
	m := newSummaryCollector(t, a, server, nil)
	samples, err := m.CollectNodes(ctx)
	if err == nil || samples != nil {
		t.Fatalf("没有可抓取节点必须报错: %v %v", samples, err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("无目标节点时不得发起请求: calls=%d", got)
	}
}

// TestStatsSummaryEndpointOverride proves the endpoint override rewrites the
// path to /stats/summary (test-server derivation) while the default builds the
// kubelet URL from the node IP and configured port.
func TestStatsSummaryEndpointOverride(t *testing.T) {
	a, _, _ := fixture(t)
	m, err := a.Metrics(MetricsConfig{Endpoint: "https://kubelet.test:9/metrics/resource", CAData: caPEM(t), BearerToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if got := m.statsSummaryEndpoint("10.0.0.1"); got != "https://kubelet.test:9/stats/summary" {
		t.Fatalf("override应派生/stats/summary兄弟路径: %s", got)
	}
	if got := m.statsSummaryEndpoint("10.0.0.2"); got != "https://kubelet.test:9/stats/summary" {
		t.Fatalf("override优先于节点IP: %s", got)
	}
	noOverride, err := a.Metrics(MetricsConfig{CAData: caPEM(t), BearerToken: "t", KubeletPort: 10350})
	if err != nil {
		t.Fatal(err)
	}
	defer noOverride.Close()
	if got := noOverride.statsSummaryEndpoint("10.0.0.3"); got != "https://10.0.0.3:10350/stats/summary" {
		t.Fatalf("默认应从节点IP与端口构造: %s", got)
	}
}

// TestNodeNetworkRatesCounterResetNeverNegative proves a node network counter
// reset (rx/tx below the previous sample) yields 0 — never a negative rate —
// while the advancing direction stays valid, including extreme rollbacks that
// would overflow int64 if the sign were flipped.
func TestNodeNetworkRatesCounterResetNeverNegative(t *testing.T) {
	at := time.Unix(100, 0)
	prev := nodeNetPoint{rx: 600, tx: 300, at: at}
	// rx rolls back below prev (600 → 100) while tx advances (300 → 400):
	// rx rate must be exactly 0, tx rate 10 B/s.
	rxRate, txRate := nodeNetworkRates(100, 400, prev, true, at.Add(10*time.Second))
	if rxRate != 0 {
		t.Fatalf("rx回滚必须产出0而不是负速率: %d", rxRate)
	}
	if txRate != 10 {
		t.Fatalf("tx增量应为10 B/s: %d", txRate)
	}
	// A rollback so extreme the rounded rate would overflow int64 if negative:
	// still 0 in both directions.
	huge := nodeNetPoint{rx: math.MaxFloat64, tx: math.MaxFloat64, at: at}
	rxRate, txRate = nodeNetworkRates(0, math.MaxFloat64/2, huge, true, at.Add(time.Second))
	if rxRate != 0 || txRate != 0 {
		t.Fatalf("极端回滚必须产出0: rx=%d tx=%d", rxRate, txRate)
	}
	if got := nodeRatePerSec(-50); got != 0 {
		t.Fatalf("负速率必须被nodeRatePerSec拒绝: %d", got)
	}
}

// TestCollectNodesCarriesBaselineOverTransientFailure proves a still-Ready node
// whose scrape transiently fails keeps its counter baseline: the baseline maps
// still contain BOTH node UIDs after the partially failed pass, and the next
// successful pass derives its CPU utilization from the carried baseline (50%)
// instead of falling back to the instantaneous reading (12.5%).
func TestCollectNodesCarriesBaselineOverTransientFailure(t *testing.T) {
	a, client, _ := fixture(t)
	_ = client.Tracker().Add(summaryNode("node-a", "uid-a", "10.0.0.1", true, 4000, 16<<20))
	_ = client.Tracker().Add(summaryNode("node-b", "uid-b", "10.0.0.2", true, 4000, 16<<20))
	// Calls 1-2 (pass 1): both succeed — baseline counter 100e9 @ T0, rx=150 tx=225.
	// Calls 3-4 (pass 2): exactly one request fails (which node is irrelevant —
	// both outcomes are symmetric), the other succeeds at T+5s (counter 110e9).
	// Calls 5-6 (pass 3): both succeed at T+10s (counter 120e9, usageNanoCores
	// 0.5e9 so the FALLBACK path would read 12.5% and is distinguishable from
	// the delta path's 50%).
	server, _ := summaryServer(t, func(call int) (int, []byte) {
		switch call {
		case 1, 2:
			ifaces := interfacesJSON(`{"name":"eth0","rxBytes":100,"txBytes":200}`, `{"name":"cni0","rxBytes":50,"txBytes":25}`)
			return http.StatusOK, summaryBody("node", "2024-01-01T00:00:00Z", 1e9, 100e9, 2048, 1000, 2000, 1000, 2000, ifaces)
		case 3:
			return http.StatusInternalServerError, nil
		case 4:
			ifaces := interfacesJSON(`{"name":"eth0","rxBytes":200,"txBytes":300}`, `{"name":"cni0","rxBytes":50,"txBytes":25}`)
			return http.StatusOK, summaryBody("node", "2024-01-01T00:00:05Z", 2e9, 110e9, 2048, 1000, 2000, 1000, 2000, ifaces)
		case 5, 6:
			ifaces := interfacesJSON(`{"name":"eth0","rxBytes":250,"txBytes":425}`, `{"name":"cni0","rxBytes":50,"txBytes":25}`)
			return http.StatusOK, summaryBody("node", "2024-01-01T00:00:10Z", 0.5e9, 120e9, 2048, 1000, 2000, 1000, 2000, ifaces)
		default:
			return http.StatusInternalServerError, nil
		}
	})
	m := newSummaryCollector(t, a, server, nil)

	first, err := m.CollectNodes(ctx)
	if err != nil || len(first) != 2 {
		t.Fatalf("首轮两个节点都应产出采样: %v %v", first, err)
	}
	second, err := m.CollectNodes(ctx)
	if err != nil || len(second) != 1 {
		t.Fatalf("单个节点瞬态失败后仍应返回另一节点的采样: %v %v", second, err)
	}
	m.mu.Lock()
	_, hasA := m.previousNodeCPU[types.UID("uid-a")]
	_, hasB := m.previousNodeCPU[types.UID("uid-b")]
	cpuLen, netLen := len(m.previousNodeCPU), len(m.previousNodeNet)
	m.mu.Unlock()
	if cpuLen != 2 || netLen != 2 || !hasA || !hasB {
		t.Fatalf("瞬态失败节点的基线必须被保留: cpu=%d net=%d hasA=%t hasB=%t", cpuLen, netLen, hasA, hasB)
	}
	third, err := m.CollectNodes(ctx)
	if err != nil || len(third) != 2 {
		t.Fatalf("恢复轮应返回两个采样: %v %v", third, err)
	}
	byUID := map[types.UID]NodeMetricSample{}
	for _, s := range third {
		byUID[s.NodeUID] = s
	}
	for uid, s := range byUID {
		if s.CPUUtilization != 50 {
			// 12.5% would mean the failed node's baseline was dropped and the
			// instantaneous fallback was used instead of the carried delta.
			t.Fatalf("节点%s应从保留基线推导出50%%: %v", uid, s.CPUUtilization)
		}
	}
}
