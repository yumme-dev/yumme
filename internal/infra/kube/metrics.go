package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/common/expfmt"
	prommodel "github.com/prometheus/common/model"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// MetricsConfig 由安装者显式配置 Kubelet 证书、URL 及 nodes/metrics 凭证。
// 单节点模式须显式给出 Endpoint；集群级模式（ClusterScope=true）按 nodes:list 动态发现
// 全部就绪节点 InternalIP 并以同一受限凭据抓取各节点 /metrics/resource，不走 nodes/proxy，
// 不读取 kubeconfig，不允许跳过 TLS 验证或重定向携带凭证。
type MetricsConfig struct {
	Endpoint                             string
	ClusterScope                         bool
	KubeletPort                          int
	CAData, ClientCertificate, ClientKey []byte
	BearerToken                          string
	// BearerTokenFile points at a token file (e.g. the projected service
	// account token). When set it takes precedence over BearerToken and is
	// re-read at request time so hourly SA token rotation is picked up live.
	BearerTokenFile string
}
type MetricsCollector struct {
	adapter         *Adapter
	client          *http.Client
	endpoint, token string
	tokenFile       string
	tokenMu         sync.Mutex
	tokenValue      string
	tokenReadAt     time.Time
	clusterScope    bool
	kubeletPort     int
	mu              sync.Mutex
	previous        map[metricIdentity]cpuPoint
}
type metricIdentity struct {
	podUID    types.UID
	container string
}
type cpuPoint struct {
	value, start float64
	at           time.Time
}
type MetricSample struct {
	CollectedAt                           time.Time
	WorkspaceID, ApplicationID, ReleaseID string
	PodUID                                types.UID
	Container                             string
	ContainerStartSeconds                 *float64
	CPUCores                              *float64
	MemoryWorkingSetBytes                 *int64
}

func (a *Adapter) Metrics(config MetricsConfig) (*MetricsCollector, error) {
	if len(config.CAData) == 0 {
		return nil, fmt.Errorf("%w: 必须显式配置kubelet CA", ErrInvalid)
	}
	kubeletPort := config.KubeletPort
	if config.ClusterScope {
		if kubeletPort == 0 {
			kubeletPort = 10250
		}
		if kubeletPort < 1 || kubeletPort > 65535 {
			return nil, fmt.Errorf("%w: kubelet端口无效", ErrInvalid)
		}
		if config.Endpoint != "" {
			endpoint, err := url.Parse(config.Endpoint)
			if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Path != "/metrics/resource" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
				return nil, fmt.Errorf("%w: kubelet HTTPS/metrics/resource地址无效", ErrInvalid)
			}
		}
	} else {
		endpoint, err := url.Parse(config.Endpoint)
		if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.Path != "/metrics/resource" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
			return nil, fmt.Errorf("%w: 必须显式配置本node kubelet HTTPS/metrics/resource与CA", ErrInvalid)
		}
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(config.CAData) {
		return nil, fmt.Errorf("%w: kubelet CA", ErrInvalid)
	}
	tlsConfig := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	if len(config.ClientCertificate) > 0 || len(config.ClientKey) > 0 {
		cert, err := tls.X509KeyPair(config.ClientCertificate, config.ClientKey)
		if err != nil {
			return nil, fmt.Errorf("%w: kubelet客户端证书", ErrInvalid)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	if config.BearerToken == "" && config.BearerTokenFile == "" && len(tlsConfig.Certificates) == 0 {
		return nil, fmt.Errorf("%w: 缺少nodes/metrics受限凭证", ErrInvalid)
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig, Proxy: nil, ResponseHeaderTimeout: 10 * time.Second}
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &MetricsCollector{adapter: a, client: client, endpoint: config.Endpoint, token: config.BearerToken, tokenFile: config.BearerTokenFile, clusterScope: config.ClusterScope, kubeletPort: kubeletPort, previous: map[metricIdentity]cpuPoint{}}, nil
}
func (m *MetricsCollector) Close() { m.client.CloseIdleConnections() }

// metricsTokenCacheTTL bounds how often the bearer token file is re-read.
const metricsTokenCacheTTL = 60 * time.Second

// bearerToken returns the credential for kubelet requests. When BearerTokenFile
// is configured the value is read from disk with a short cache TTL so a rotated
// token is picked up without restarting the worker.
func (m *MetricsCollector) bearerToken() string {
	if m.tokenFile == "" {
		return m.token
	}
	m.tokenMu.Lock()
	defer m.tokenMu.Unlock()
	if m.tokenValue != "" && time.Since(m.tokenReadAt) < metricsTokenCacheTTL {
		return m.tokenValue
	}
	if data, err := os.ReadFile(m.tokenFile); err == nil {
		if token := strings.TrimSpace(string(data)); token != "" {
			m.tokenValue = token
			m.tokenReadAt = time.Now()
			return m.tokenValue
		}
	}
	// Transient read failure: keep serving the last known token if we have one.
	return m.tokenValue
}

// invalidateToken drops the cached file token so the next request re-reads it.
func (m *MetricsCollector) invalidateToken() {
	if m.tokenFile == "" {
		return
	}
	m.tokenMu.Lock()
	m.tokenReadAt = time.Time{}
	m.tokenMu.Unlock()
}

// kubeletStatusError preserves the concrete kubelet HTTP status for callers.
type kubeletStatusError struct{ status int }

func (e *kubeletStatusError) Error() string {
	return fmt.Sprintf("kubelet metrics响应HTTP%d", e.status)
}

func (m *MetricsCollector) fetchEndpoint(ctx context.Context, endpoint string) ([]byte, error) {
	data, err := m.fetchEndpointOnce(ctx, endpoint)
	if err == nil || m.tokenFile == "" {
		return data, err
	}
	var statusErr *kubeletStatusError
	if !errors.As(err, &statusErr) || statusErr.status != http.StatusUnauthorized {
		return data, err
	}
	// 401 means the cached token was rejected (the projected SA token rotates
	// hourly): force a re-read from the token file and retry exactly once.
	m.invalidateToken()
	return m.fetchEndpointOnce(ctx, endpoint)
}

func (m *MetricsCollector) fetchEndpointOnce(ctx context.Context, endpoint string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	if token := m.bearerToken(); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, &kubeletStatusError{status: response.StatusCode}
	}
	const maxBytes = 8 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("kubelet metrics超出8MiB边界")
	}
	return data, nil
}
func (m *MetricsCollector) clusterEndpoints(ctx context.Context) ([]string, error) {
	if m.endpoint != "" {
		return []string{m.endpoint}, nil
	}
	nodes, err := m.adapter.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	endpoints := make([]string, 0, len(nodes.Items))
	for i := range nodes.Items {
		node := &nodes.Items[i]
		ready := false
		for _, c := range node.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		if !ready {
			continue
		}
		var ip string
		for _, addr := range node.Status.Addresses {
			if addr.Type == corev1.NodeInternalIP && strings.TrimSpace(addr.Address) != "" {
				ip = strings.TrimSpace(addr.Address)
				break
			}
		}
		if ip == "" {
			continue
		}
		target := "https://" + net.JoinHostPort(ip, strconv.Itoa(m.kubeletPort)) + "/metrics/resource"
		if _, ok := seen[target]; ok {
			continue
		}
		seen[target] = struct{}{}
		endpoints = append(endpoints, target)
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("%w: 集群内没有具备InternalIP的就绪节点", ErrNotReady)
	}
	return endpoints, nil
}
func (m *MetricsCollector) Collect(ctx context.Context) ([]MetricSample, error) {
	if err := m.adapter.capability("metrics"); err != nil {
		return nil, err
	}
	if err := m.adapter.checkNode(ctx, m.adapter.config.Node); err != nil {
		return nil, err
	}
	if !m.clusterScope {
		data, err := m.fetchEndpoint(ctx, m.endpoint)
		if err != nil {
			return nil, err
		}
		return m.samples(ctx, [][]byte{data}, time.Now().UTC())
	}
	endpoints, err := m.clusterEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	payloads, scrapeErr := scrapeEndpointsConcurrently(ctx, endpoints, 8, 10*time.Second, m.fetchEndpoint)
	if len(payloads) == 0 {
		if scrapeErr == nil {
			scrapeErr = fmt.Errorf("%w: 没有节点成功返回metrics", ErrNotReady)
		}
		return nil, scrapeErr
	}
	return m.samples(ctx, payloads, time.Now().UTC())
}

// scrapeEndpointsConcurrently fetches all endpoints in parallel with bounded
// concurrency and a per-node timeout so one slow or unreachable node cannot
// stall the remaining nodes in a cluster-wide collection pass. Successful
// payloads keep their input order; failed endpoints are dropped and the first
// error is returned when nothing succeeded.
func scrapeEndpointsConcurrently(ctx context.Context, endpoints []string, concurrency int, perNodeTimeout time.Duration, fetch func(context.Context, string) ([]byte, error)) ([][]byte, error) {
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("%w: 没有可抓取的metrics端点", ErrNotReady)
	}
	if concurrency < 1 {
		concurrency = 1
	}
	type scrapePayload struct {
		index int
		data  []byte
	}
	results := make(chan scrapePayload, len(endpoints))
	var (
		wg       sync.WaitGroup
		stateMu  sync.Mutex
		firstErr error
	)
	sem := make(chan struct{}, concurrency)
	for i, endpoint := range endpoints {
		wg.Add(1)
		go func(i int, endpoint string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				stateMu.Lock()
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
				if firstErr == nil {
					firstErr = err
				}
				stateMu.Unlock()
				return
			}
			results <- scrapePayload{index: i, data: data}
		}(i, endpoint)
	}
	wg.Wait()
	close(results)
	payloads := make([][]byte, len(endpoints))
	for result := range results {
		payloads[result.index] = result.data
	}
	collected := make([][]byte, 0, len(endpoints))
	for _, data := range payloads {
		if data != nil {
			collected = append(collected, data)
		}
	}
	if len(collected) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return collected, nil
}
func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

type scrapeKey struct{ namespace, pod, container string }
type resourceValues struct{ cpu, memory, start *float64 }

func (m *MetricsCollector) samples(ctx context.Context, payloads [][]byte, at time.Time) ([]MetricSample, error) {
	values := map[scrapeKey]*resourceValues{}
	for _, data := range payloads {
		nodeValues := map[scrapeKey]*resourceValues{}
		parser := expfmt.NewTextParser(prommodel.LegacyValidation)
		families, err := parser.TextToMetricFamilies(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("kubelet Prometheus文本无效: %w", err)
		}
		for _, name := range []string{"container_cpu_usage_seconds_total", "container_memory_working_set_bytes", "container_start_time_seconds"} {
			family := families[name]
			if family == nil {
				continue
			}
			for _, metric := range family.Metric {
				key := scrapeKey{}
				for _, label := range metric.Label {
					switch label.GetName() {
					case "namespace":
						key.namespace = label.GetValue()
					case "pod":
						key.pod = label.GetValue()
					case "container":
						key.container = label.GetValue()
					}
				}
				// Match pods in any valid environment-scoped runtime namespace
				// (<env>-<space>) as well as the legacy fixed RuntimeNamespace.
				if (!ValidRuntimeNamespace(key.namespace) && key.namespace != m.adapter.config.RuntimeNamespace) || key.pod == "" || key.container != "app" {
					continue
				}
				var value float64
				if name == "container_cpu_usage_seconds_total" {
					if metric.Counter == nil {
						continue
					}
					value = metric.Counter.GetValue()
				} else {
					if metric.Gauge == nil {
						continue
					}
					value = metric.Gauge.GetValue()
				}
				if !finite(value) {
					continue
				}
				entry := nodeValues[key]
				if entry == nil {
					entry = &resourceValues{}
					nodeValues[key] = entry
				}
				switch name {
				case "container_cpu_usage_seconds_total":
					if entry.cpu != nil {
						return nil, fmt.Errorf("重复CPU指标身份")
					}
					entry.cpu = ptr(value)
				case "container_memory_working_set_bytes":
					if entry.memory != nil {
						return nil, fmt.Errorf("重复内存指标身份")
					}
					entry.memory = ptr(value)
				case "container_start_time_seconds":
					if entry.start != nil {
						return nil, fmt.Errorf("重复启动指标身份")
					}
					entry.start = ptr(value)
				}
			}
		}
		for key, entry := range nodeValues {
			if _, exists := values[key]; !exists {
				values[key] = entry
			}
		}
	}
	// 受管 pod 可能分布在按空间派生的多个运行命名空间：按平台标签集群级列出。
	pods, err := m.adapter.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(map[string]string{LabelManaged: "worker", LabelNodeUID: string(m.adapter.config.Node.UID)}).String()})
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	next := map[metricIdentity]cpuPoint{}
	result := []MetricSample{}
	for _, pod := range pods.Items {
		if pod.UID == "" || (!m.adapter.config.ClusterMode && !m.clusterScope && pod.Spec.NodeName != m.adapter.config.Node.Name) || terminalPod(&pod) || !validIdentity(pod.Labels[LabelApplication]) || !validIdentity(pod.Labels[LabelRelease]) || !validIdentity(pod.Labels[LabelWorkspace]) {
			continue
		}
		entry := values[scrapeKey{pod.Namespace, pod.Name, "app"}]
		if entry == nil {
			continue
		}
		sample := MetricSample{CollectedAt: at, WorkspaceID: pod.Labels[LabelWorkspace], ApplicationID: pod.Labels[LabelApplication], ReleaseID: pod.Labels[LabelRelease], PodUID: pod.UID, Container: "app", ContainerStartSeconds: entry.start}
		if entry.memory != nil && *entry.memory < float64(math.MaxInt64) {
			sample.MemoryWorkingSetBytes = ptr(int64(*entry.memory))
		}
		key := metricIdentity{pod.UID, "app"}
		if entry.cpu != nil && entry.start != nil && *entry.start > 0 {
			point := cpuPoint{value: *entry.cpu, start: *entry.start, at: at}
			previous, ok := m.previous[key]
			elapsed := at.Sub(previous.at).Seconds()
			if ok && previous.start == point.start && point.value >= previous.value && elapsed > 0 {
				cores := (point.value - previous.value) / elapsed
				if finite(cores) {
					sample.CPUCores = &cores
				}
			}
			next[key] = point
		}
		result = append(result, sample)
	}
	// 失败/缺测/容器消失不补0；缺少连续身份或counter重置后重新建立基线。
	m.previous = next
	return result, nil
}
