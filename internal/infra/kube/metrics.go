package kube

import (
	"bufio"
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
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// MetricsConfig configures cluster-wide kubelet /metrics/resource scraping.
// By default it discovers every Ready node's InternalIP via nodes:list and
// scrapes KubeletPort (default 10250). Endpoint may be set explicitly to
// scrape a single URL (used by tests and overrides).
type MetricsConfig struct {
	Endpoint                             string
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
	kubeletPort     int
	mu              sync.Mutex
	previous        map[metricIdentity]cpuPoint
	previousNet     map[types.UID]netIOPoint
	previousDisk    map[metricIdentity]diskIOPoint
	// Independent baselines for system component pods (yumme-system and
	// kube-system/traefik), physically isolated from user app baselines.
	previousSys     map[metricIdentity]cpuPoint
	previousSysNet  map[types.UID]netIOPoint
	previousSysDisk map[metricIdentity]diskIOPoint
	// Node counter baselines shared with the cluster-wide /stats/summary
	// collector (metrics_node.go): cumulative CPU core-nanoseconds and network
	// byte counters per node UID. Guarded by mu, rebuilt per pass.
	previousNodeCPU map[types.UID]nodeCPUPoint
	previousNodeNet map[types.UID]nodeNetPoint
}
type metricIdentity struct {
	podUID    types.UID
	container string
}
type cpuPoint struct {
	value, start float64
	at           time.Time
}
type netIOPoint struct {
	rx, tx       float64
	hasRx, hasTx bool
	at           time.Time
}
type diskIOPoint struct {
	read, write, start float64
	hasRead, hasWrite  bool
	at                 time.Time
}
type MetricSample struct {
	CollectedAt                           time.Time
	WorkspaceID, ApplicationID, ReleaseID string
	PodUID                                types.UID
	Container                             string
	ContainerStartSeconds                 *float64
	CPUCores                              *float64
	MemoryWorkingSetBytes                 *int64
	NetworkRxBytesPerSec                  *int64
	NetworkTxBytesPerSec                  *int64
	DiskReadBytesPerSec                   *int64
	DiskWriteBytesPerSec                  *int64
}

// SystemPodMetricSample carries pod-level real-time load for a whitelisted
// system component (yumme-system or kube-system/traefik), aggregated across
// regular spec.containers (init containers excluded).
type SystemPodMetricSample struct {
	CollectedAt           time.Time
	PodUID                types.UID
	CPUCores              *float64
	MemoryWorkingSetBytes *int64
	NetworkRxBytesPerSec  *int64
	NetworkTxBytesPerSec  *int64
	DiskReadBytesPerSec   *int64
	DiskWriteBytesPerSec  *int64
}

func (a *Adapter) Metrics(config MetricsConfig) (*MetricsCollector, error) {
	if len(config.CAData) == 0 {
		return nil, fmt.Errorf("%w: 必须显式配置kubelet CA", ErrInvalid)
	}
	kubeletPort := config.KubeletPort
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
	return &MetricsCollector{
		adapter:         a,
		client:          client,
		endpoint:        config.Endpoint,
		token:           config.BearerToken,
		tokenFile:       config.BearerTokenFile,
		kubeletPort:     kubeletPort,
		previous:        map[metricIdentity]cpuPoint{},
		previousNet:     map[types.UID]netIOPoint{},
		previousDisk:    map[metricIdentity]diskIOPoint{},
		previousSys:     map[metricIdentity]cpuPoint{},
		previousSysNet:  map[types.UID]netIOPoint{},
		previousSysDisk: map[metricIdentity]diskIOPoint{},
		previousNodeCPU: map[types.UID]nodeCPUPoint{},
		previousNodeNet: map[types.UID]nodeNetPoint{},
	}, nil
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

const (
	maxResourceMetricsBytes = 8 << 20
	maxCadvisorMetricsBytes = 32 << 20
)

func (m *MetricsCollector) fetchEndpoint(ctx context.Context, endpoint string) ([]byte, error) {
	return m.fetchEndpointWithLimit(ctx, endpoint, maxResourceMetricsBytes)
}

func (m *MetricsCollector) fetchCadvisorEndpoint(ctx context.Context, endpoint string) ([]byte, error) {
	return m.fetchEndpointWithLimit(ctx, endpoint, maxCadvisorMetricsBytes)
}

func (m *MetricsCollector) fetchEndpointWithLimit(ctx context.Context, endpoint string, maxBytes int64) ([]byte, error) {
	data, err := m.fetchEndpointOnce(ctx, endpoint, maxBytes)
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
	return m.fetchEndpointOnce(ctx, endpoint, maxBytes)
}

func (m *MetricsCollector) fetchEndpointOnce(ctx context.Context, endpoint string, maxBytes int64) ([]byte, error) {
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
	data, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("kubelet metrics超出%dMiB边界", maxBytes>>20)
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
func cadvisorEndpoint(resourceEndpoint string) string {
	parsed, err := url.Parse(resourceEndpoint)
	if err != nil || parsed.Path != "/metrics/resource" {
		return ""
	}
	parsed.Path = "/metrics/cadvisor"
	return parsed.String()
}

func (m *MetricsCollector) Collect(ctx context.Context) ([]MetricSample, error) {
	samples, _, err := m.collect(ctx, false)
	return samples, err
}

// CollectWithSystem scrapes /metrics/resource and /metrics/cadvisor once and
// returns both managed application pod samples and whitelisted system component
// pod samples (yumme-system + kube-system/traefik) without extra kubelet HTTP
// requests.
func (m *MetricsCollector) CollectWithSystem(ctx context.Context) ([]MetricSample, []SystemPodMetricSample, error) {
	return m.collect(ctx, true)
}

func (m *MetricsCollector) collect(ctx context.Context, includeSystem bool) ([]MetricSample, []SystemPodMetricSample, error) {
	if err := m.adapter.capability("metrics"); err != nil {
		return nil, nil, err
	}
	if err := m.adapter.checkNode(ctx, m.adapter.config.Node); err != nil {
		return nil, nil, err
	}
	endpoints, err := m.clusterEndpoints(ctx)
	if err != nil {
		return nil, nil, err
	}
	payloads, scrapeErr := scrapeEndpointsConcurrently(ctx, endpoints, 8, 10*time.Second, m.fetchEndpoint)
	if len(payloads) == 0 {
		if scrapeErr == nil {
			scrapeErr = fmt.Errorf("%w: 没有节点成功返回metrics", ErrNotReady)
		}
		return nil, nil, scrapeErr
	}
	// Scrape /metrics/cadvisor only after /metrics/resource succeeds so auth
	// rotation (401 retry) and unreachable-node failures are never duplicated.
	cadvisorEndpoints := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		if target := cadvisorEndpoint(endpoint); target != "" {
			cadvisorEndpoints = append(cadvisorEndpoints, target)
		}
	}
	var cadvisorPayloads [][]byte
	if len(cadvisorEndpoints) > 0 {
		// Best-effort scrape: any /metrics/cadvisor failure leaves IO fields nil
		// without failing CPU/memory collection.
		cadvisorPayloads, _ = scrapeEndpointsConcurrently(ctx, cadvisorEndpoints, 8, 10*time.Second, m.fetchCadvisorEndpoint)
	}
	return m.samplesWithCadvisorAndSystem(ctx, payloads, cadvisorPayloads, time.Now().UTC(), includeSystem)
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
type podKey struct{ namespace, pod string }
type resourceValues struct{ cpu, memory, start *float64 }
type netValues struct {
	rx, tx       float64
	hasRx, hasTx bool
}
type diskValues struct {
	read, write       float64
	hasRead, hasWrite bool
}

const (
	metricNetRx     = "container_network_receive_bytes_total"
	metricNetTx     = "container_network_transmit_bytes_total"
	metricDiskRead  = "container_fs_reads_bytes_total"
	metricDiskWrite = "container_fs_writes_bytes_total"
)

// parseCadvisorIO extracts only the four network/disk IO counters from raw
// kubelet /metrics/cadvisor Prometheus text. Unrelated families and malformed
// lines are skipped without failing the scrape.
func parseCadvisorIO(data []byte, runtimeNamespace string) (map[podKey]*netValues, map[scrapeKey]*diskValues) {
	nets, disks, _, _ := parseCadvisorIOWithSystem(data, runtimeNamespace, false)
	return nets, disks
}

func parseCadvisorIOWithSystem(data []byte, runtimeNamespace string, includeSystem bool) (map[podKey]*netValues, map[scrapeKey]*diskValues, map[podKey]*netValues, map[scrapeKey]*diskValues) {
	nets := map[podKey]*netValues{}
	disks := map[scrapeKey]*diskValues{}
	var sysNets map[podKey]*netValues
	var sysDisks map[scrapeKey]*diskValues
	if includeSystem {
		sysNets = map[podKey]*netValues{}
		sysDisks = map[scrapeKey]*diskValues{}
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	// cAdvisor lines carry long pod/id/device labels; allow up to 1 MiB per line.
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		var metricName string
		switch {
		case strings.HasPrefix(line, metricNetRx+"{"):
			metricName = metricNetRx
		case strings.HasPrefix(line, metricNetTx+"{"):
			metricName = metricNetTx
		case strings.HasPrefix(line, metricDiskRead+"{"):
			metricName = metricDiskRead
		case strings.HasPrefix(line, metricDiskWrite+"{"):
			metricName = metricDiskWrite
		default:
			continue
		}
		namespace, pod, container, iface, value, ok := parseCadvisorLine(line[len(metricName)+1:])
		if !ok || !finite(value) || pod == "" {
			continue
		}
		isAppNS := ValidRuntimeNamespace(namespace) || namespace == runtimeNamespace
		isSysNS := includeSystem && workerprotocol.AllowedSystemNamespace(namespace)
		if !isAppNS && !isSysNS {
			continue
		}
		switch metricName {
		case metricNetRx, metricNetTx:
			// Network counters live on the pod sandbox container (container="").
			if container != "" || iface == "" || iface == "lo" {
				continue
			}
			pk := podKey{namespace: namespace, pod: pod}
			if isAppNS {
				entry := nets[pk]
				if entry == nil {
					entry = &netValues{}
					nets[pk] = entry
				}
				if metricName == metricNetRx {
					entry.rx += value
					entry.hasRx = true
				} else {
					entry.tx += value
					entry.hasTx = true
				}
			}
			if isSysNS {
				entry := sysNets[pk]
				if entry == nil {
					entry = &netValues{}
					sysNets[pk] = entry
				}
				if metricName == metricNetRx {
					entry.rx += value
					entry.hasRx = true
				} else {
					entry.tx += value
					entry.hasTx = true
				}
			}
		case metricDiskRead, metricDiskWrite:
			if isAppNS && container == "app" {
				// Disk IO counters live on the application container (container="app"), summed across devices.
				sk := scrapeKey{namespace: namespace, pod: pod, container: "app"}
				entry := disks[sk]
				if entry == nil {
					entry = &diskValues{}
					disks[sk] = entry
				}
				if metricName == metricDiskRead {
					entry.read += value
					entry.hasRead = true
				} else {
					entry.write += value
					entry.hasWrite = true
				}
			}
			if isSysNS && container != "" && container != "POD" {
				// System pods use component-specific container names (server, worker, postgres, ...).
				sk := scrapeKey{namespace: namespace, pod: pod, container: container}
				entry := sysDisks[sk]
				if entry == nil {
					entry = &diskValues{}
					sysDisks[sk] = entry
				}
				if metricName == metricDiskRead {
					entry.read += value
					entry.hasRead = true
				} else {
					entry.write += value
					entry.hasWrite = true
				}
			}
		}
	}
	return nets, disks, sysNets, sysDisks
}

// parseCadvisorLine parses `<labels>} <value>[ <timestamp>]` starting right after `{`.
func parseCadvisorLine(rest string) (namespace, pod, container, iface string, value float64, ok bool) {
	i := 0
	n := len(rest)
	for i < n {
		for i < n && (rest[i] == ' ' || rest[i] == '\t' || rest[i] == ',') {
			i++
		}
		if i < n && rest[i] == '}' {
			i++
			break
		}
		eq := strings.IndexByte(rest[i:], '=')
		if eq <= 0 {
			return "", "", "", "", 0, false
		}
		key := strings.TrimSpace(rest[i : i+eq])
		i += eq + 1
		if i >= n || rest[i] != '"' {
			return "", "", "", "", 0, false
		}
		i++
		var valBuf strings.Builder
		closed := false
		for i < n {
			ch := rest[i]
			i++
			if ch == '\\' && i < n {
				esc := rest[i]
				i++
				switch esc {
				case 'n':
					valBuf.WriteByte('\n')
				case '"', '\\':
					valBuf.WriteByte(esc)
				default:
					valBuf.WriteByte(esc)
				}
				continue
			}
			if ch == '"' {
				closed = true
				break
			}
			valBuf.WriteByte(ch)
		}
		if !closed {
			return "", "", "", "", 0, false
		}
		switch key {
		case "namespace":
			namespace = valBuf.String()
		case "pod":
			pod = valBuf.String()
		case "container":
			container = valBuf.String()
		case "interface":
			iface = valBuf.String()
		}
	}
	fields := strings.Fields(rest[i:])
	if len(fields) == 0 {
		return "", "", "", "", 0, false
	}
	parsed, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", "", "", "", 0, false
	}
	return namespace, pod, container, iface, parsed, true
}

func ratePerSec(curr, prev float64, elapsed float64) *int64 {
	if curr < prev || elapsed <= 0 {
		return nil
	}
	rate := math.Round((curr - prev) / elapsed)
	if !finite(rate) || rate > float64(math.MaxInt64) {
		return nil
	}
	v := int64(rate)
	return &v
}

func (m *MetricsCollector) samples(ctx context.Context, payloads [][]byte, at time.Time) ([]MetricSample, error) {
	return m.samplesWithCadvisor(ctx, payloads, nil, at)
}

func (m *MetricsCollector) samplesWithCadvisor(ctx context.Context, payloads [][]byte, cadvisorPayloads [][]byte, at time.Time) ([]MetricSample, error) {
	samples, _, err := m.samplesWithCadvisorAndSystem(ctx, payloads, cadvisorPayloads, at, false)
	return samples, err
}

func (m *MetricsCollector) samplesWithCadvisorAndSystem(ctx context.Context, payloads [][]byte, cadvisorPayloads [][]byte, at time.Time, includeSystem bool) ([]MetricSample, []SystemPodMetricSample, error) {
	values := map[scrapeKey]*resourceValues{}
	var sysValues map[scrapeKey]*resourceValues
	if includeSystem {
		sysValues = map[scrapeKey]*resourceValues{}
	}
	for _, data := range payloads {
		nodeValues := map[scrapeKey]*resourceValues{}
		var nodeSysValues map[scrapeKey]*resourceValues
		if includeSystem {
			nodeSysValues = map[scrapeKey]*resourceValues{}
		}
		parser := expfmt.NewTextParser(prommodel.LegacyValidation)
		families, err := parser.TextToMetricFamilies(bytes.NewReader(data))
		if err != nil {
			return nil, nil, fmt.Errorf("kubelet Prometheus文本无效: %w", err)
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
				if key.pod == "" || key.container == "" || key.container == "POD" {
					continue
				}
				// Match pods in any valid environment-scoped runtime namespace
				// (<env>-<space>) as well as the legacy fixed RuntimeNamespace.
				isApp := (ValidRuntimeNamespace(key.namespace) || key.namespace == m.adapter.config.RuntimeNamespace) && key.container == "app"
				isSys := includeSystem && workerprotocol.AllowedSystemNamespace(key.namespace)
				if !isApp && !isSys {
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
				if isApp {
					entry := nodeValues[key]
					if entry == nil {
						entry = &resourceValues{}
						nodeValues[key] = entry
					}
					switch name {
					case "container_cpu_usage_seconds_total":
						if entry.cpu != nil {
							return nil, nil, fmt.Errorf("重复CPU指标身份")
						}
						entry.cpu = ptr(value)
					case "container_memory_working_set_bytes":
						if entry.memory != nil {
							return nil, nil, fmt.Errorf("重复内存指标身份")
						}
						entry.memory = ptr(value)
					case "container_start_time_seconds":
						if entry.start != nil {
							return nil, nil, fmt.Errorf("重复启动指标身份")
						}
						entry.start = ptr(value)
					}
				}
				if isSys {
					entry := nodeSysValues[key]
					if entry == nil {
						entry = &resourceValues{}
						nodeSysValues[key] = entry
					}
					switch name {
					case "container_cpu_usage_seconds_total":
						if entry.cpu == nil {
							entry.cpu = ptr(value)
						}
					case "container_memory_working_set_bytes":
						if entry.memory == nil {
							entry.memory = ptr(value)
						}
					case "container_start_time_seconds":
						if entry.start == nil {
							entry.start = ptr(value)
						}
					}
				}
			}
		}
		for key, entry := range nodeValues {
			if _, exists := values[key]; !exists {
				values[key] = entry
			}
		}
		for key, entry := range nodeSysValues {
			if _, exists := sysValues[key]; !exists {
				sysValues[key] = entry
			}
		}
	}
	netMap := map[podKey]*netValues{}
	diskMap := map[scrapeKey]*diskValues{}
	var sysNetMap map[podKey]*netValues
	var sysDiskMap map[scrapeKey]*diskValues
	if includeSystem {
		sysNetMap = map[podKey]*netValues{}
		sysDiskMap = map[scrapeKey]*diskValues{}
	}
	for _, data := range cadvisorPayloads {
		nodeNets, nodeDisks, nodeSysNets, nodeSysDisks := parseCadvisorIOWithSystem(data, m.adapter.config.RuntimeNamespace, includeSystem)
		for key, entry := range nodeNets {
			if _, exists := netMap[key]; !exists {
				netMap[key] = entry
			}
		}
		for key, entry := range nodeDisks {
			if _, exists := diskMap[key]; !exists {
				diskMap[key] = entry
			}
		}
		for key, entry := range nodeSysNets {
			if _, exists := sysNetMap[key]; !exists {
				sysNetMap[key] = entry
			}
		}
		for key, entry := range nodeSysDisks {
			if _, exists := sysDiskMap[key]; !exists {
				sysDiskMap[key] = entry
			}
		}
	}
	// 受管 pod 可能分布在按空间派生的多个运行命名空间：按平台标签集群级列出。
	pods, err := m.adapter.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{LabelSelector: labels.SelectorFromSet(map[string]string{LabelManaged: "worker", LabelNodeUID: string(m.adapter.config.Node.UID)}).String()})
	if err != nil {
		return nil, nil, err
	}
	var sysPods []corev1.Pod
	if includeSystem {
		if listed, listErr := m.adapter.client.CoreV1().Pods(workerprotocol.SystemNamespace).List(ctx, metav1.ListOptions{Limit: workerprotocol.SystemComponentLimit}); listErr == nil {
			sysPods = append(sysPods, listed.Items...)
		}
		// Best-effort Traefik observation: any 403 or transient error in kube-system
		// is silently ignored so yumme-system and user app metrics stay unaffected.
		if traefik, tErr := m.adapter.client.CoreV1().Pods(workerprotocol.KubeSystemNamespace).List(ctx, metav1.ListOptions{LabelSelector: workerprotocol.TraefikLabelSelector, Limit: 16}); tErr == nil {
			sysPods = append(sysPods, traefik.Items...)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	next := map[metricIdentity]cpuPoint{}
	nextNet := map[types.UID]netIOPoint{}
	nextDisk := map[metricIdentity]diskIOPoint{}
	result := []MetricSample{}
	for _, pod := range pods.Items {
		if pod.UID == "" || terminalPod(&pod) || !validIdentity(pod.Labels[LabelApplication]) || !validIdentity(pod.Labels[LabelRelease]) || !validIdentity(pod.Labels[LabelWorkspace]) {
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
		if netEntry := netMap[podKey{pod.Namespace, pod.Name}]; netEntry != nil && (netEntry.hasRx || netEntry.hasTx) {
			point := netIOPoint{rx: netEntry.rx, tx: netEntry.tx, hasRx: netEntry.hasRx, hasTx: netEntry.hasTx, at: at}
			if prev, ok := m.previousNet[pod.UID]; ok {
				elapsed := at.Sub(prev.at).Seconds()
				if netEntry.hasRx && prev.hasRx {
					sample.NetworkRxBytesPerSec = ratePerSec(netEntry.rx, prev.rx, elapsed)
				}
				if netEntry.hasTx && prev.hasTx {
					sample.NetworkTxBytesPerSec = ratePerSec(netEntry.tx, prev.tx, elapsed)
				}
			}
			nextNet[pod.UID] = point
		}
		if diskEntry := diskMap[scrapeKey{pod.Namespace, pod.Name, "app"}]; diskEntry != nil && entry.start != nil && *entry.start > 0 && (diskEntry.hasRead || diskEntry.hasWrite) {
			point := diskIOPoint{read: diskEntry.read, write: diskEntry.write, hasRead: diskEntry.hasRead, hasWrite: diskEntry.hasWrite, start: *entry.start, at: at}
			if prev, ok := m.previousDisk[key]; ok && prev.start == point.start {
				elapsed := at.Sub(prev.at).Seconds()
				if diskEntry.hasRead && prev.hasRead {
					sample.DiskReadBytesPerSec = ratePerSec(diskEntry.read, prev.read, elapsed)
				}
				if diskEntry.hasWrite && prev.hasWrite {
					sample.DiskWriteBytesPerSec = ratePerSec(diskEntry.write, prev.write, elapsed)
				}
			}
			nextDisk[key] = point
		}
		result = append(result, sample)
	}
	// 失败/缺测/容器消失不补0；缺少连续身份或counter重置后重新建立基线。
	m.previous = next
	m.previousNet = nextNet
	m.previousDisk = nextDisk

	if !includeSystem {
		return result, nil, nil
	}
	if m.previousSys == nil {
		m.previousSys = map[metricIdentity]cpuPoint{}
	}
	if m.previousSysNet == nil {
		m.previousSysNet = map[types.UID]netIOPoint{}
	}
	if m.previousSysDisk == nil {
		m.previousSysDisk = map[metricIdentity]diskIOPoint{}
	}
	nextSys := map[metricIdentity]cpuPoint{}
	nextSysNet := map[types.UID]netIOPoint{}
	nextSysDisk := map[metricIdentity]diskIOPoint{}
	sysResult := make([]SystemPodMetricSample, 0, len(sysPods))
	for _, pod := range sysPods {
		if pod.UID == "" || terminalPod(&pod) {
			continue
		}
		sample := SystemPodMetricSample{CollectedAt: at, PodUID: pod.UID}
		var (
			cpuSum       float64
			hasCPU       bool
			memSum       int64
			hasMem       bool
			readSum      int64
			hasRead      bool
			writeSum     int64
			hasWrite     bool
			sawContainer bool
		)
		// Sum only regular spec.containers (explicitly exclude init containers).
		for _, c := range pod.Spec.Containers {
			if c.Name == "" || c.Name == "POD" {
				continue
			}
			sk := scrapeKey{pod.Namespace, pod.Name, c.Name}
			entry := sysValues[sk]
			key := metricIdentity{pod.UID, c.Name}
			if entry != nil {
				sawContainer = true
				if entry.memory != nil && *entry.memory < float64(math.MaxInt64) {
					memVal := int64(*entry.memory)
					if memSum <= math.MaxInt64-memVal {
						memSum += memVal
						hasMem = true
					}
				}
				if entry.cpu != nil && entry.start != nil && *entry.start > 0 {
					point := cpuPoint{value: *entry.cpu, start: *entry.start, at: at}
					if prev, ok := m.previousSys[key]; ok && prev.start == point.start && point.value >= prev.value {
						elapsed := at.Sub(prev.at).Seconds()
						if elapsed > 0 {
							cores := (point.value - prev.value) / elapsed
							if finite(cores) {
								cpuSum += cores
								hasCPU = true
							}
						}
					}
					nextSys[key] = point
				}
			}
			if diskEntry := sysDiskMap[sk]; diskEntry != nil && entry != nil && entry.start != nil && *entry.start > 0 && (diskEntry.hasRead || diskEntry.hasWrite) {
				point := diskIOPoint{read: diskEntry.read, write: diskEntry.write, hasRead: diskEntry.hasRead, hasWrite: diskEntry.hasWrite, start: *entry.start, at: at}
				if prev, ok := m.previousSysDisk[key]; ok && prev.start == point.start {
					elapsed := at.Sub(prev.at).Seconds()
					if diskEntry.hasRead && prev.hasRead {
						if r := ratePerSec(diskEntry.read, prev.read, elapsed); r != nil && readSum <= math.MaxInt64-*r {
							readSum += *r
							hasRead = true
						}
					}
					if diskEntry.hasWrite && prev.hasWrite {
						if w := ratePerSec(diskEntry.write, prev.write, elapsed); w != nil && writeSum <= math.MaxInt64-*w {
							writeSum += *w
							hasWrite = true
						}
					}
				}
				nextSysDisk[key] = point
			}
		}
		if netEntry := sysNetMap[podKey{pod.Namespace, pod.Name}]; netEntry != nil && (netEntry.hasRx || netEntry.hasTx) {
			point := netIOPoint{rx: netEntry.rx, tx: netEntry.tx, hasRx: netEntry.hasRx, hasTx: netEntry.hasTx, at: at}
			if prev, ok := m.previousSysNet[pod.UID]; ok {
				elapsed := at.Sub(prev.at).Seconds()
				if netEntry.hasRx && prev.hasRx {
					sample.NetworkRxBytesPerSec = ratePerSec(netEntry.rx, prev.rx, elapsed)
				}
				if netEntry.hasTx && prev.hasTx {
					sample.NetworkTxBytesPerSec = ratePerSec(netEntry.tx, prev.tx, elapsed)
				}
			}
			nextSysNet[pod.UID] = point
		}
		if hasCPU && finite(cpuSum) {
			sample.CPUCores = ptr(cpuSum)
		}
		if hasMem {
			sample.MemoryWorkingSetBytes = ptr(memSum)
		}
		if hasRead {
			sample.DiskReadBytesPerSec = ptr(readSum)
		}
		if hasWrite {
			sample.DiskWriteBytesPerSec = ptr(writeSum)
		}
		if !sawContainer && sample.NetworkRxBytesPerSec == nil && sample.NetworkTxBytesPerSec == nil {
			continue
		}
		sysResult = append(sysResult, sample)
	}
	m.previousSys = nextSys
	m.previousSysNet = nextSysNet
	m.previousSysDisk = nextSysDisk
	return result, sysResult, nil
}
