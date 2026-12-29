package workerexec

// 节点侧 CLI 装配辅助：worker register/run 子命令的参数校验、状态目录、
// 显式 rest.Config 与真实节点事实。网络访问只发生在 Register 显式指定的
// 控制面；绝不读取 kubeconfig、隐式环境默认集群或宿主 Shell。

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"crypto"

	"github.com/yumme-dev/yumme/internal/infra/buildrunner"
	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

const (
	StateKeyFile      = "worker-key.pem"
	StateCertFile     = "worker-cert.pem"
	StateCAFile       = "worker-ca.pem"
	StateIdentityFile = "worker-identity.json"
	// registerPath 与控制面 internal/controlplane/server/worker.go 的登记入口一致。
	registerPath = "/worker/register"
)

// NodeState 是 state 目录中冻结的 worker 身份；run 从这里恢复，不重复登记。
type NodeState struct {
	NodeID      string `json:"nodeId"`
	WorkerID    string `json:"workerId"`
	Serial      string `json:"serial"`
	NotAfter    string `json:"notAfter,omitempty"`
	RotateAfter string `json:"rotateAfter,omitempty"`
	Server      string `json:"server"`
}

// NodeFacts 是来自真实 kube API 的节点事实；心跳与资格上报只使用这些值。
type NodeFacts struct {
	UID, OS, Arch string
}

// RegisterOptions 全部显式注入；ServerCA 为可选的自签/私有 CA PEM。
type RegisterOptions struct {
	Server   string
	Token    string
	StateDir string
	ServerCA []byte
}

// registerResponse 字段对照 server.workerCertificateResponse，只取需要的材料。
type registerResponse struct {
	NodeID      string `json:"nodeId"`
	WorkerID    string `json:"workerId"`
	Serial      string `json:"serial"`
	Certificate string `json:"certificate"`
	CA          string `json:"ca"`
	NotAfter    string `json:"notAfter"`
	RotateAfter string `json:"rotateAfter"`
}

// Register 生成 ECDSA P256 私钥与 CSR，向控制面专用 HTTPS 入口登记并冻结
// 身份材料到 0700/0600 状态目录。证书写盘前先核对该 CA 签发且与私钥匹配。
func Register(ctx context.Context, options RegisterOptions) (NodeState, error) {
	// 与 rotate 共用同一服务端地址校验与"证书由返回CA签发且公钥匹配"核对。
	parsed, err := parseServerURL(options.Server)
	if err != nil {
		return NodeState{}, err
	}
	if options.Token == "" {
		return NodeState{}, errors.New("workerexec: --token 不能为空")
	}
	if options.StateDir == "" {
		return NodeState{}, errors.New("workerexec: --state-dir 不能为空")
	}
	if err := prepareStateDirectory(options.StateDir); err != nil {
		return NodeState{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return NodeState{}, err
	}
	keyPEM, err := PrivateKeyPEM(key)
	if err != nil {
		return NodeState{}, err
	}
	// 不携带 SAN/KeyUsage/BasicConstraints 扩展：enrollment 只核对签名与密钥强度，
	// 不复制 CSR 身份，显式扩展会被控制面拒绝。
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "yumme-worker"}}, key)
	if err != nil {
		return NodeState{}, err
	}
	csrPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})
	rootCAs, err := certPool(options.ServerCA)
	if err != nil {
		return NodeState{}, err
	}
	// 登记只走验证 TLS 的专用入口；绝不关闭证书校验。
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: rootCAs}, ForceAttemptHTTP2: true, Proxy: nil}, Timeout: 30 * time.Second}
	body, err := json.Marshal(map[string]string{"token": options.Token, "csr": string(csrPEM)})
	if err != nil {
		return NodeState{}, err
	}
	endpoint := *parsed
	endpoint.Path = registerPath
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return NodeState{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		return NodeState{}, fmt.Errorf("workerexec: 登记请求失败: %w", err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 256<<10))
	if err != nil {
		return NodeState{}, fmt.Errorf("workerexec: 登记响应读取失败: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return NodeState{}, fmt.Errorf("workerexec: 登记被拒绝: HTTP %d", response.StatusCode)
	}
	var issued registerResponse
	if json.Unmarshal(payload, &issued) != nil || issued.NodeID == "" || issued.WorkerID == "" || issued.Serial == "" || issued.Certificate == "" || issued.CA == "" {
		return NodeState{}, errors.New("workerexec: 登记响应无效")
	}
	certPEM := []byte(issued.Certificate)
	caPEM := []byte(issued.CA)
	if err := verifyIssuedCertificate(certPEM, caPEM, key); err != nil {
		return NodeState{}, err
	}
	state := NodeState{NodeID: issued.NodeID, WorkerID: issued.WorkerID, Serial: issued.Serial, NotAfter: issued.NotAfter, RotateAfter: issued.RotateAfter, Server: options.Server}
	for _, file := range []struct {
		name    string
		content []byte
	}{
		{StateKeyFile, keyPEM}, {StateCertFile, certPEM}, {StateCAFile, caPEM},
	} {
		if err := writeStateFile(options.StateDir, file.name, file.content); err != nil {
			return NodeState{}, err
		}
	}
	identity, err := json.Marshal(state)
	if err != nil {
		return NodeState{}, err
	}
	if err := writeStateFile(options.StateDir, StateIdentityFile, identity); err != nil {
		return NodeState{}, err
	}
	return state, nil
}

// parseServerURL 校验控制面 worker 专用 HTTPS 入口：无路径参数的 HTTPS 地址；
// register 与 rotate 共用同一判定。
func parseServerURL(server string) (*url.URL, error) {
	parsed, err := url.Parse(server)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return nil, errors.New("workerexec: --server 必须是无路径参数的HTTPS控制面地址")
	}
	return parsed, nil
}

// verifyIssuedCertificate 确认返回证书确实由返回 CA 签发、可用于客户端认证
// 且公钥与本地私钥匹配，避免把不可用材料写入状态目录；register 与 rotate
// 共用该核对。
func verifyIssuedCertificate(certPEM, caPEM []byte, key *ecdsa.PrivateKey) error {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return errors.New("workerexec: 返回的证书不是PEM格式")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return fmt.Errorf("workerexec: 返回的证书无法解析: %w", err)
	}
	comparable, ok := certificate.PublicKey.(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !comparable.Equal(key.Public()) {
		return errors.New("workerexec: 返回证书公钥与本地私钥不匹配")
	}
	roots, err := certPool(caPEM)
	if err != nil {
		return err
	}
	if _, err := certificate.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return fmt.Errorf("workerexec: 返回证书未通过返回CA验证: %w", err)
	}
	return nil
}

func certPool(caPEM []byte) (*x509.CertPool, error) {
	if len(caPEM) == 0 {
		return nil, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("workerexec: CA内容不是有效的PEM证书")
	}
	return pool, nil
}

func PrivateKeyPEM(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// prepareStateDirectory 确保 0700 普通目录；已存在目录权限过宽直接失败，
// 不静默放宽，避免私钥落盘即泄露。
func prepareStateDirectory(directory string) error {
	info, err := os.Lstat(directory)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(directory, 0700); err != nil {
			return err
		}
		info, err = os.Lstat(directory)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("workerexec: --state-dir 必须是不带链接的普通目录")
	}
	if info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("workerexec: --state-dir 权限必须为0700，当前 %04o", info.Mode().Perm())
	}
	return nil
}

// writeStateFile 以 0600 写入并显式收紧，防止 umask 放宽私钥/证书权限。
func writeStateFile(directory, name string, content []byte) error {
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, content, 0600); err != nil {
		return err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
		return fmt.Errorf("workerexec: %s 必须是0600普通文件", name)
	}
	return nil
}

// LoadNodeState 读取 register 冻结的身份材料；目录或文件权限不达标直接失败。
func LoadNodeState(directory string) ([]byte, []byte, []byte, NodeState, error) {
	if err := prepareStateDirectory(directory); err != nil {
		return nil, nil, nil, NodeState{}, err
	}
	keyPEM, err := readStateFile(directory, StateKeyFile, 0600)
	if err != nil {
		return nil, nil, nil, NodeState{}, err
	}
	certPEM, err := readStateFile(directory, StateCertFile, 0600)
	if err != nil {
		return nil, nil, nil, NodeState{}, err
	}
	caPEM, err := readStateFile(directory, StateCAFile, 0644)
	if err != nil {
		return nil, nil, nil, NodeState{}, err
	}
	identityData, err := readStateFile(directory, StateIdentityFile, 0600)
	if err != nil {
		return nil, nil, nil, NodeState{}, err
	}
	var state NodeState
	if json.Unmarshal(identityData, &state) != nil || state.NodeID == "" || state.WorkerID == "" || state.Serial == "" || state.Server == "" {
		return nil, nil, nil, NodeState{}, errors.New("workerexec: 身份文件无效，请重新执行 yumme-worker register")
	}
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return nil, nil, nil, NodeState{}, fmt.Errorf("workerexec: 证书与私钥不匹配: %w", err)
	}
	return keyPEM, certPEM, caPEM, state, nil
}

func readStateFile(directory, name string, maxPerm os.FileMode) ([]byte, error) {
	path := filepath.Join(directory, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("workerexec: %s 必须是普通文件", name)
	}
	if info.Mode().Perm()&^maxPerm != 0 {
		return nil, fmt.Errorf("workerexec: %s 权限过宽，当前 %04o", name, info.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > 256<<10 {
		return nil, fmt.Errorf("workerexec: %s 大小越界", name)
	}
	return data, nil
}

// NodeRESTConfig 显式拼接受限 rest.Config：只接受验证 TLS 的 HTTPS API server，
// 令牌来自显式文件；绝不读取 kubeconfig、环境默认集群或 exec/auth 插件
// （kube.NewFromRESTConfig 亦会再次强制这些约束）。
func NodeRESTConfig(apiserver, caFile, tokenFile string) (*rest.Config, error) {
	parsed, err := url.Parse(apiserver)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("workerexec: --kube-apiserver 必须是HTTPS API server地址")
	}
	if caFile == "" || tokenFile == "" {
		return nil, errors.New("workerexec: --kube-ca-file 与 --kube-token-file 必须显式提供")
	}
	caPEM, err := readBoundedFile(caFile, 1<<20)
	if err != nil {
		return nil, fmt.Errorf("workerexec: 读取 --kube-ca-file 失败: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("workerexec: --kube-ca-file 不是有效的PEM证书")
	}
	if _, err := readBoundedFile(tokenFile, 64<<10); err != nil {
		return nil, fmt.Errorf("workerexec: 读取 --kube-token-file 失败: %w", err)
	}
	config := &rest.Config{Host: apiserver, TLSClientConfig: rest.TLSClientConfig{Insecure: false, CAData: caPEM}, BearerTokenFile: tokenFile}
	// Steady-state worker operations (heartbeats, deploys, metrics) share one
	// clientset: the client-go defaults (5 QPS / 10 burst) saturate at roughly
	// 3-4 apps. kube.NewFromRESTConfig keeps long-lived log/exec streams on a
	// dedicated zero-timeout client and defaults normal REST calls to 30s, so
	// raising these limits does not affect stream lifetimes.
	config.QPS = 50
	config.Burst = 100
	return config, nil
}

// InClusterKubeDefaults 在 Kubernetes Pod 容器内运行且未显式传入 API 参数时，
// 从 KUBERNETES_SERVICE_HOST/PORT 与标准 ServiceAccount 挂载目录推导显式 HTTPS 参数；
// 仍会经 NodeRESTConfig 严格校验 HTTPS 与 CA，不读取 kubeconfig。
func InClusterKubeDefaults() (apiserver, caFile, tokenFile string, ok bool) {
	host := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST"))
	port := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_PORT"))
	if host == "" || port == "" {
		return "", "", "", false
	}
	const (
		defaultCA    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
		defaultToken = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	)
	if _, err := os.Stat(defaultCA); err != nil {
		return "", "", "", false
	}
	if _, err := os.Stat(defaultToken); err != nil {
		return "", "", "", false
	}
	return "https://" + net.JoinHostPort(host, port), defaultCA, defaultToken, true
}

// readBoundedFile 读取受限大小的普通文件；兼容 Kubernetes Secret/ConfigMap Projected Volume 的
// 符号链接原子切换（校验解析后的最终目标必须为普通文件且不超限），拒绝目录、设备与超限文件。
func readBoundedFile(name string, limit int64) ([]byte, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("必须是普通文件")
	}
	if info.Size() > limit || info.Size() == 0 {
		return nil, errors.New("文件为空或超过大小上限")
	}
	return os.ReadFile(name)
}

// InspectCluster 读取集群级不可变身份（kube-system 命名空间 UID）与集群内受支持架构，
// 供一个集群只运行一个 yumme-worker 的集群级模式使用。
func InspectCluster(ctx context.Context, client kubernetes.Interface) (NodeFacts, error) {
	ns, err := client.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		return NodeFacts{}, fmt.Errorf("workerexec: 读取 kube-system 命名空间失败: %w", err)
	}
	if ns.UID == "" {
		return NodeFacts{}, errors.New("workerexec: kube-system 命名空间缺少UID事实")
	}
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return NodeFacts{}, fmt.Errorf("workerexec: 列出集群节点失败: %w", err)
	}
	if len(nodes.Items) == 0 {
		return NodeFacts{}, errors.New("workerexec: 集群内没有可用节点")
	}
	osName, arch := "", ""
	for i := range nodes.Items {
		info := nodes.Items[i].Status.NodeInfo
		if info.OperatingSystem == "linux" && info.Architecture == "amd64" {
			osName, arch = info.OperatingSystem, info.Architecture
			break
		}
		if osName == "" && info.OperatingSystem != "" && info.Architecture != "" {
			osName, arch = info.OperatingSystem, info.Architecture
		}
	}
	if osName == "" || arch == "" {
		return NodeFacts{}, errors.New("workerexec: 集群节点缺少系统与架构信息")
	}
	return NodeFacts{UID: string(ns.UID), OS: osName, Arch: arch}, nil
}

// installationFile holds the optional node-local installation config. Only
// railpack_frontend_image remains; pod-mode build switches and offline
// capability booleans have been removed.
type installationFile struct {
	// RailpackFrontendImage is the digest-pinned Railpack BuildKit frontend
	// image (optional). Empty disables builds without a Dockerfile.
	RailpackFrontendImage string `json:"railpack_frontend_image"`
}

// LoadInstalledCapabilities reads the optional installation file and overlays
// the CLI Railpack frontend image argument. Capability readiness is self-probed
// by ProbeCapabilities from the effective runtime configuration.
func LoadInstalledCapabilities(path, railpackFrontendImage string) (kube.InstalledCapabilities, error) {
	capabilities := kube.InstalledCapabilities{}
	if path != "" {
		data, err := readBoundedFile(path, 64<<10)
		if err != nil {
			return capabilities, fmt.Errorf("workerexec: 读取 --qualification-file 失败: %w", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		var parsed installationFile
		if err := decoder.Decode(&parsed); err != nil {
			return capabilities, fmt.Errorf("workerexec: --qualification-file 格式无效: %w", err)
		}
		capabilities = kube.InstalledCapabilities{
			RailpackFrontendImage: parsed.RailpackFrontendImage,
		}
	}
	if railpackFrontendImage != "" {
		capabilities.RailpackFrontendImage = railpackFrontendImage
	}
	// 前端镜像等同于在 BuildKit 内执行的代码：配置了就必须 digest 钉住，不接受 tag；留空只是不开放 Railpack。
	if capabilities.RailpackFrontendImage != "" && !buildrunner.ValidRailpackFrontendImage(capabilities.RailpackFrontendImage) {
		return kube.InstalledCapabilities{}, errors.New("workerexec: --railpack-frontend-image 必须以 digest 钉住（镜像@sha256:…）")
	}
	return capabilities, nil
}

// CapabilityProbe summarizes the local configuration used to self-probe
// cluster worker capabilities.
type CapabilityProbe struct {
	Installed kube.InstalledCapabilities
	// BuildKitAddr and HostBuildCtl are both required to report Build ready.
	BuildKitAddr, HostBuildCtl string
	// MetricsProbe carries the real kubelet :10250 probe result from
	// ProbeKubeletMetrics. nil keeps the historical cluster-mode default
	// (always ready); an explicit false degrades Metrics so run never reports
	// an unreachable or unauthorized kubelet as a ready capability.
	MetricsProbe *bool
}

// kubeletProbeTimeout bounds the whole probe: the node listing plus one HTTP
// GET to the kubelet must finish inside this window or metrics degrade to
// false. It is deliberately short so worker startup never waits on a cluster.
const kubeletProbeTimeout = 5 * time.Second

// ProbeKubeletMetrics performs one bounded, fail-closed kubelet capability
// probe: it lists the cluster nodes, picks the first Ready node with an
// InternalIP and GETs https://<ip>:<port>/metrics/resource using the cluster
// CA and the worker service-account bearer token from the REST config.
// HTTP 200 reports true; API errors, no Ready node, TLS failures, 401/403,
// connection refused and timeouts all report false — the probe never fails
// worker startup.
func ProbeKubeletMetrics(ctx context.Context, client kubernetes.Interface, restConfig *rest.Config, port int) bool {
	return probeKubeletMetrics(ctx, client, restConfig, port, kubeletProbeTimeout)
}

func probeKubeletMetrics(ctx context.Context, client kubernetes.Interface, restConfig *rest.Config, port int, timeout time.Duration) bool {
	if client == nil || restConfig == nil || timeout <= 0 {
		return false
	}
	if port <= 0 || port > 65535 {
		port = 10250
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	nodes, err := client.CoreV1().Nodes().List(probeCtx, metav1.ListOptions{})
	if err != nil {
		return false
	}
	// 与 kube/metrics.go 的 clusterEndpoints 同一选点规则：Ready 节点上的
	// InternalIP，缺一不可；没有可用端点即探测失败。
	var endpoint string
	for i := range nodes.Items {
		node := &nodes.Items[i]
		ready := false
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		if !ready {
			continue
		}
		for _, address := range node.Status.Addresses {
			if address.Type == corev1.NodeInternalIP && strings.TrimSpace(address.Address) != "" {
				endpoint = "https://" + net.JoinHostPort(strings.TrimSpace(address.Address), strconv.Itoa(port)) + "/metrics/resource"
				break
			}
		}
		if endpoint != "" {
			break
		}
	}
	if endpoint == "" {
		return false
	}
	// 与 NodeRESTConfig 一致的验证 TLS：只信任显式提供的集群 CA，绝不关闭校验。
	roots := x509.NewCertPool()
	if len(restConfig.TLSClientConfig.CAData) == 0 || !roots.AppendCertsFromPEM(restConfig.TLSClientConfig.CAData) {
		return false
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, Proxy: nil, ResponseHeaderTimeout: timeout}
	httpClient := &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false
	}
	// SA 令牌是 projected 文件（每小时轮换）：请求时现读，不缓存到探测结果里。
	if restConfig.BearerTokenFile != "" {
		if token, readErr := readBoundedFile(restConfig.BearerTokenFile, 64<<10); readErr == nil {
			request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
		}
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 8<<10))
	return response.StatusCode == http.StatusOK
}

// ProbeCapabilities derives the capabilities this cluster worker can exercise
// from its effective local configuration:
//
//   - build requires both a BuildKit daemon address and buildctl binary.
//   - runtime and ingress are always ready once the Kubernetes client is built.
//   - metrics reflects the real kubelet :10250 probe result when provided,
//     and otherwise keeps the historical cluster-mode default (ready).
func ProbeCapabilities(input CapabilityProbe) kube.InstalledCapabilities {
	probe := input.Installed
	probe.Build = input.BuildKitAddr != "" && input.HostBuildCtl != ""
	probe.Runtime = true
	probe.Ingress = true
	probe.Metrics = true
	if input.MetricsProbe != nil {
		probe.Metrics = *input.MetricsProbe
	}
	return probe
}
