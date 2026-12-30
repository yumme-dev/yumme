// Cluster-wide kubelet /stats/summary collection for node-level metrics.
//
// Unlike Collect (pod metrics scoped to this worker's managed pods), CollectNodes
// inventories every Ready node in the cluster and scrapes each node's kubelet
// /stats/summary endpoint directly, reusing the shared TLS/bearer-token/401-retry
// machinery from metrics.go. CPU utilization prefers the cumulative
// usageCoreNanoSeconds counter delta between consecutive scrapes of the same
// node (robust against instantaneous spikes) and falls back to the
// instantaneous usageNanoCores reading on first observation or counter reset;
// network rates are byte deltas per elapsed second and never go negative. All
// node counter baselines live in maps guarded by m.mu and are rebuilt per pass,
// so departed nodes are pruned and memory stays bounded.
package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// statsSummaryPath is the kubelet endpoint carrying node-level stats.
const statsSummaryPath = "/stats/summary"

// maxStatsSummaryBytes caps one /stats/summary response. A large cluster's
// summary (pods included) stays far below this; the cap defends against a
// misbehaving kubelet streaming forever.
const maxStatsSummaryBytes = 8 << 20

// nodeScrapeConcurrency and nodeScrapeTimeout bound the parallel fan-out over
// per-node kubelet endpoints so one slow node cannot stall the pass.
const (
	nodeScrapeConcurrency = 8
	nodeScrapeTimeout     = 10 * time.Second
)

// NodeMetricSample is one cluster node observation collected from the node's
// kubelet /stats/summary endpoint. CPUUtilization is a percentage in [0, 100];
// network rates are bytes/sec averaged over the interval since the previous
// scrape of the same node (0 on first observation or counter reset).
type NodeMetricSample struct {
	CollectedAt          time.Time
	NodeUID              types.UID
	NodeName             string
	CPUUtilization       float64 // percent 0..100
	MemoryUsedBytes      int64
	MemoryCapacityBytes  int64
	DiskUsedBytes        int64
	DiskCapacityBytes    int64
	NetworkRxBytesPerSec int64
	NetworkTxBytesPerSec int64
}

// nodeCPUPoint and nodeNetPoint hold the previous cumulative counters of one
// node so the next scrape can derive rates from deltas.
type nodeCPUPoint struct {
	counter float64 // usageCoreNanoSeconds at the previous scrape
	at      time.Time
}
type nodeNetPoint struct {
	rx, tx float64
	at     time.Time
}

// kubeletStatsSummary is the minimal typed view of the kubelet /stats/summary
// JSON this collector needs. Every field is optional: a missing object or
// value unmarshals to zero and the sample simply reports zeros there.
type kubeletStatsSummary struct {
	Node kubeletNodeStats `json:"node"`
}

type kubeletNodeStats struct {
	NodeName string              `json:"nodeName"`
	CPU      kubeletCPUStats     `json:"cpu"`
	Memory   kubeletMemoryStats  `json:"memory"`
	Fs       kubeletFsStats      `json:"fs"`
	Network  kubeletNetworkStats `json:"network"`
}

type kubeletCPUStats struct {
	Time                 string  `json:"time"`
	UsageNanoCores       float64 `json:"usageNanoCores"`
	UsageCoreNanoSeconds float64 `json:"usageCoreNanoSeconds"`
}

type kubeletMemoryStats struct {
	WorkingSetBytes float64 `json:"workingSetBytes"`
}

type kubeletFsStats struct {
	UsedBytes     float64 `json:"usedBytes"`
	CapacityBytes float64 `json:"capacityBytes"`
}

type kubeletNetworkStats struct {
	RxBytes    float64               `json:"rxBytes"`
	TxBytes    float64               `json:"txBytes"`
	Interfaces []kubeletNetInterface `json:"interfaces"`
}

type kubeletNetInterface struct {
	Name    string  `json:"name"`
	RxBytes float64 `json:"rxBytes"`
	TxBytes float64 `json:"txBytes"`
}

func parseStatsSummary(data []byte) (*kubeletStatsSummary, error) {
	var summary kubeletStatsSummary
	if err := json.Unmarshal(data, &summary); err != nil {
		return nil, fmt.Errorf("kubelet stats/summary JSON无效: %w", err)
	}
	return &summary, nil
}

func nodeIsReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func nodeInternalIP(node *corev1.Node) string {
	for _, addr := range node.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP && strings.TrimSpace(addr.Address) != "" {
			return strings.TrimSpace(addr.Address)
		}
	}
	return ""
}

// statsSummaryEndpoint builds the kubelet /stats/summary URL for a node IP.
// When m.endpoint overrides the scrape base (used by tests), the sibling path
// is derived from that override so every node target resolves to the test
// server instead of the fake node address.
func (m *MetricsCollector) statsSummaryEndpoint(ip string) string {
	if m.endpoint != "" {
		if parsed, err := url.Parse(m.endpoint); err == nil && parsed.Scheme != "" && parsed.Hostname() != "" {
			parsed.Path = statsSummaryPath
			parsed.RawQuery = ""
			parsed.Fragment = ""
			parsed.User = nil
			return parsed.String()
		}
	}
	return "https://" + net.JoinHostPort(ip, strconv.Itoa(m.kubeletPort)) + statsSummaryPath
}

// nodeScrapeTarget pairs one Ready node with its /stats/summary endpoint.
type nodeScrapeTarget struct {
	node     *corev1.Node
	endpoint string
}

// scrapeNodeEndpoints fetches every target concurrently with bounded
// parallelism and a per-node timeout. Results come back through a channel and
// keep target order; failed targets hold nil. firstErr is non-nil only when
// EVERY target failed, in which case the whole collection pass must fail
// instead of returning an empty sample set.
func scrapeNodeEndpoints(ctx context.Context, targets []nodeScrapeTarget, concurrency int, perNodeTimeout time.Duration, fetch func(context.Context, string) ([]byte, error)) ([][]byte, error) {
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: 没有可抓取的节点metrics端点", ErrNotReady)
	}
	if concurrency < 1 {
		concurrency = 1
	}
	type nodePayload struct {
		index int
		data  []byte
	}
	results := make(chan nodePayload, len(targets))
	var (
		wg       sync.WaitGroup
		stateMu  sync.Mutex
		firstErr error
		failures int
	)
	sem := make(chan struct{}, concurrency)
	for i, target := range targets {
		wg.Add(1)
		go func(i int, endpoint string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				stateMu.Lock()
				failures++
				if firstErr == nil {
					firstErr = ctx.Err()
				}
				stateMu.Unlock()
				return
			}
			defer func() { <-sem }()
			nodeCtx, cancel := context.WithTimeout(ctx, perNodeTimeout)
			defer cancel()
			data, err := fetch(nodeCtx, endpoint)
			if err != nil {
				stateMu.Lock()
				failures++
				if firstErr == nil {
					firstErr = err
				}
				stateMu.Unlock()
				return
			}
			results <- nodePayload{index: i, data: data}
		}(i, target.endpoint)
	}
	wg.Wait()
	close(results)
	payloads := make([][]byte, len(targets))
	for result := range results {
		payloads[result.index] = result.data
	}
	if failures == len(targets) && firstErr != nil {
		return nil, firstErr
	}
	return payloads, nil
}

// nodeCPUCores returns the node's physical CPU core count as a float, reading
// Status.Capacity first (physical capacity) and falling back to
// Status.Allocatable when capacity is absent. Zero means "unknown".
func nodeCPUCores(node *corev1.Node) float64 {
	for _, list := range []corev1.ResourceList{node.Status.Capacity, node.Status.Allocatable} {
		if milli := list.Cpu().MilliValue(); milli > 0 {
			return float64(milli) / 1000
		}
	}
	return 0
}

// nodeMemoryCapacityBytes mirrors nodeCPUCores for the memory capacity.
func nodeMemoryCapacityBytes(node *corev1.Node) int64 {
	for _, list := range []corev1.ResourceList{node.Status.Capacity, node.Status.Allocatable} {
		if value := list.Memory().Value(); value > 0 {
			return value
		}
	}
	return 0
}

// cpuSampleAt picks the baseline timestamp for rate math: the kubelet-reported
// measurement time when parseable (deterministic across consumers), else the
// local scrape time.
func cpuSampleAt(raw string, fallback time.Time) time.Time {
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil && !ts.IsZero() {
		return ts
	}
	return fallback
}

func clampPercent(v float64) float64 {
	if !finite(v) || v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

// nodeCPUUtilization derives CPU utilization in percent. It prefers the
// usageCoreNanoSeconds counter delta over elapsed nanoseconds divided by the
// node's core count when a valid previous positive sample exists for the same
// node and the counter did not reset; otherwise it falls back to the
// instantaneous usageNanoCores reading. The result is clamped to [0, 100].
func nodeCPUUtilization(cores float64, usageNanoCores, usageCoreNanoSeconds float64, prev nodeCPUPoint, hasPrev bool, at time.Time) float64 {
	if cores <= 0 {
		return 0
	}
	if hasPrev && prev.counter > 0 && usageCoreNanoSeconds >= prev.counter && at.After(prev.at) {
		elapsed := float64(at.Sub(prev.at))
		if elapsed > 0 {
			return clampPercent((usageCoreNanoSeconds - prev.counter) / elapsed / cores * 100)
		}
	}
	if usageNanoCores > 0 {
		return clampPercent(usageNanoCores / (cores * 1e9) * 100)
	}
	return 0
}

// nodeNetworkBytes sums the per-interface counters reported by kubelet,
// falling back to the top-level node counters when the interfaces slice is
// empty.
func nodeNetworkBytes(net *kubeletNetworkStats) (rx, tx float64) {
	if len(net.Interfaces) > 0 {
		for _, iface := range net.Interfaces {
			rx += iface.RxBytes
			tx += iface.TxBytes
		}
		return rx, tx
	}
	return net.RxBytes, net.TxBytes
}

// nodeNetworkRates derives byte/sec rates from cumulative counter deltas.
// First observation, elapsed <= 0, or a per-direction counter reset (delta < 0)
// yields 0 — rates are never negative, and each direction is judged
// independently so a rollback in one direction does not zero the other.
func nodeNetworkRates(rx, tx float64, prev nodeNetPoint, hasPrev bool, at time.Time) (rxRate, txRate int64) {
	if !hasPrev || !at.After(prev.at) {
		return 0, 0
	}
	elapsed := at.Sub(prev.at).Seconds()
	if elapsed <= 0 {
		return 0, 0
	}
	if rx >= prev.rx {
		rxRate = nodeRatePerSec((rx - prev.rx) / elapsed)
	}
	if tx >= prev.tx {
		txRate = nodeRatePerSec((tx - prev.tx) / elapsed)
	}
	return rxRate, txRate
}

// nodeRatePerSec rounds one per-second rate into an int64 byte count. Negative
// rates (counter reset upstream), non-finite values and int64 overflow all
// collapse to 0 — rates are never negative.
func nodeRatePerSec(ratePerSec float64) int64 {
	rate := math.Round(ratePerSec)
	if !finite(rate) || rate < 0 || rate > float64(math.MaxInt64) {
		return 0
	}
	return int64(rate)
}

// CollectNodes inventories every Ready node with an InternalIP, scrapes each
// node's kubelet /stats/summary, and returns one NodeMetricSample per
// successfully scraped node. Nodes that fail individually are skipped cleanly
// when at least one other node succeeds; if every Ready node fails to scrape
// (or parse), the first error is returned. Consecutive calls keep per-node
// counter baselines under m.mu so CPU/network rates derive from deltas; the
// baseline maps are rebuilt each pass, pruning departed node UIDs.
func (m *MetricsCollector) CollectNodes(ctx context.Context) ([]NodeMetricSample, error) {
	if err := m.adapter.capability("metrics"); err != nil {
		return nil, err
	}
	nodes, err := m.adapter.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	targets := make([]nodeScrapeTarget, 0, len(nodes.Items))
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if !nodeIsReady(node) {
			continue
		}
		ip := nodeInternalIP(node)
		if ip == "" {
			continue
		}
		targets = append(targets, nodeScrapeTarget{node: node, endpoint: m.statsSummaryEndpoint(ip)})
	}
	payloads, scrapeErr := scrapeNodeEndpoints(ctx, targets, nodeScrapeConcurrency, nodeScrapeTimeout, func(scrapeCtx context.Context, endpoint string) ([]byte, error) {
		return m.fetchEndpointWithLimit(scrapeCtx, endpoint, maxStatsSummaryBytes)
	})
	if scrapeErr != nil {
		return nil, scrapeErr
	}
	at := time.Now().UTC()
	m.mu.Lock()
	defer m.mu.Unlock()
	nextCPU := make(map[types.UID]nodeCPUPoint, len(targets))
	nextNet := make(map[types.UID]nodeNetPoint, len(targets))
	samples := make([]NodeMetricSample, 0, len(targets))
	var firstParseErr error
	parseFailures := 0
	for i, target := range targets {
		if payloads[i] == nil {
			// Transiently failed still-Ready node: carry its existing baseline
			// forward so the next successful scrape still derives deltas from
			// the last observed counters. UIDs no longer in targets (departed
			// nodes) stay pruned because only carried entries survive here.
			if prev, ok := m.previousNodeCPU[target.node.UID]; ok {
				nextCPU[target.node.UID] = prev
			}
			if prev, ok := m.previousNodeNet[target.node.UID]; ok {
				nextNet[target.node.UID] = prev
			}
			continue
		}
		summary, err := parseStatsSummary(payloads[i])
		if err != nil {
			if firstParseErr == nil {
				firstParseErr = err
			}
			parseFailures++
			continue
		}
		node := target.node
		if node.UID == "" {
			continue
		}
		cores := nodeCPUCores(node)
		statAt := cpuSampleAt(summary.Node.CPU.Time, at)
		rx, tx := nodeNetworkBytes(&summary.Node.Network)
		prevCPU, hasPrevCPU := m.previousNodeCPU[node.UID]
		prevNet, hasPrevNet := m.previousNodeNet[node.UID]
		rxRate, txRate := nodeNetworkRates(rx, tx, prevNet, hasPrevNet, statAt)
		nextCPU[node.UID] = nodeCPUPoint{counter: summary.Node.CPU.UsageCoreNanoSeconds, at: statAt}
		nextNet[node.UID] = nodeNetPoint{rx: rx, tx: tx, at: statAt}
		samples = append(samples, NodeMetricSample{
			CollectedAt:          at,
			NodeUID:              node.UID,
			NodeName:             node.Name,
			CPUUtilization:       nodeCPUUtilization(cores, summary.Node.CPU.UsageNanoCores, summary.Node.CPU.UsageCoreNanoSeconds, prevCPU, hasPrevCPU, statAt),
			MemoryUsedBytes:      int64(summary.Node.Memory.WorkingSetBytes),
			MemoryCapacityBytes:  nodeMemoryCapacityBytes(node),
			DiskUsedBytes:        int64(summary.Node.Fs.UsedBytes),
			DiskCapacityBytes:    int64(summary.Node.Fs.CapacityBytes),
			NetworkRxBytesPerSec: rxRate,
			NetworkTxBytesPerSec: txRate,
		})
	}
	if len(samples) == 0 {
		switch {
		case firstParseErr != nil && parseFailures == len(targets):
			return nil, firstParseErr
		case scrapeErr != nil || firstParseErr != nil:
			// Some nodes failed while others produced no usable sample.
			return nil, fmt.Errorf("%w: 没有节点成功返回stats/summary", ErrNotReady)
		default:
			return nil, fmt.Errorf("%w: 没有节点成功返回stats/summary", ErrNotReady)
		}
	}
	m.previousNodeCPU = nextCPU
	m.previousNodeNet = nextNet
	return samples, nil
}
