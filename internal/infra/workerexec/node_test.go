package workerexec

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/kube"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// testCA 生成测试用自签CA，仅用于本地httptest回环验证，不做真实登记。
func testCA(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"}, IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestRegisterRejectsInvalidInputs(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state")
	for _, options := range []RegisterOptions{
		{Server: "http://control.example", Token: "token", StateDir: stateDir},
		{Server: "https://control.example/path/base", Token: "token", StateDir: stateDir},
		{Server: "https://control.example", Token: "", StateDir: stateDir},
		{Server: "https://control.example", Token: "token", StateDir: ""},
	} {
		if _, err := Register(context.Background(), options); err == nil {
			t.Fatalf("无效参数必须被拒绝: %+v", options)
		}
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatal("拒绝路径不得创建状态目录")
	}
}

func TestRegisterWritesFrozenStateFiles(t *testing.T) {
	caKey, caCertificate, caPEM := testCA(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/worker/register" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			Token string `json:"token"`
			CSR   string `json:"csr"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Token != "token-1" || body.CSR == "" {
			http.Error(w, "无效登记请求", http.StatusBadRequest)
			return
		}
		block, _ := pem.Decode([]byte(body.CSR))
		request, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			http.Error(w, "证书请求无效", http.StatusBadRequest)
			return
		}
		template := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "worker-1"}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		der, err := x509.CreateCertificate(rand.Reader, template, caCertificate, request.PublicKey, caKey)
		if err != nil {
			http.Error(w, "签发失败", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"nodeId": "node-1", "workerId": "worker-1", "serial": "2", "certificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), "ca": string(caPEM), "notAfter": "2030-01-01T00:00:00Z", "rotateAfter": "2029-12-01T00:00:00Z"})
	}))
	defer server.Close()
	stateDir := filepath.Join(t.TempDir(), "state")
	serverCAPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	state, err := Register(context.Background(), RegisterOptions{Server: server.URL, Token: "token-1", StateDir: stateDir, ServerCA: serverCAPEM})
	if err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	if state.NodeID != "node-1" || state.WorkerID != "worker-1" || state.Serial != "2" || state.Server != server.URL {
		t.Fatalf("身份字段不正确: %+v", state)
	}
	info, err := os.Lstat(stateDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatalf("状态目录必须为0700: %v %v", info, err)
	}
	for _, name := range []string{StateKeyFile, StateCertFile, StateCAFile, StateIdentityFile} {
		file, err := os.Lstat(filepath.Join(stateDir, name))
		if err != nil || !file.Mode().IsRegular() || file.Mode().Perm() != 0600 {
			t.Fatalf("%s 必须是0600普通文件: %v %v", name, file, err)
		}
	}
	// run命令依赖同一份冻结材料：LoadNodeState必须能原样恢复并核对证书私钥。
	keyPEM, certPEM, loadedCAPEM, loaded, err := LoadNodeState(stateDir)
	if err != nil || loaded.NodeID != "node-1" || loaded.Serial != "2" {
		t.Fatalf("恢复身份失败: %+v %v", loaded, err)
	}
	if len(keyPEM) == 0 || len(certPEM) == 0 || !strings.Contains(string(loadedCAPEM), "BEGIN CERTIFICATE") {
		t.Fatal("恢复材料不完整")
	}
}

func TestRegisterAndLoadRejectWidePermissions(t *testing.T) {
	_, _, caPEM := testCA(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"nodeId": "n", "workerId": "w", "serial": "1", "certificate": "", "ca": string(caPEM)})
	}))
	defer server.Close()
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := Register(context.Background(), RegisterOptions{Server: server.URL, Token: "t", StateDir: stateDir, ServerCA: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}); err == nil || !strings.Contains(err.Error(), "0700") {
		t.Fatalf("过宽目录权限必须被拒绝: %v", err)
	}
	if _, _, _, _, err := LoadNodeState(stateDir); err == nil {
		t.Fatal("LoadNodeState同样必须拒绝过宽权限")
	}
}

func TestNodeRESTConfigValidatesInputs(t *testing.T) {
	directory := t.TempDir()
	_, _, caPEM := testCA(t)
	caPath := filepath.Join(directory, "ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0600); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(directory, "token")
	if err := os.WriteFile(tokenPath, []byte("kube-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NodeRESTConfig("http://kube.example:6443", caPath, tokenPath); err == nil {
		t.Fatal("非HTTPS API server必须被拒绝")
	}
	if _, err := NodeRESTConfig("https://kube.example:6443", filepath.Join(directory, "missing.pem"), tokenPath); err == nil {
		t.Fatal("缺失CA文件必须被拒绝")
	}
	if _, err := NodeRESTConfig("https://kube.example:6443", caPath, ""); err == nil {
		t.Fatal("缺失令牌文件必须被拒绝")
	}
	config, err := NodeRESTConfig("https://kube.example:6443", caPath, tokenPath)
	if err != nil {
		t.Fatalf("合法输入不应失败: %v", err)
	}
	if config.Host != "https://kube.example:6443" || config.TLSClientConfig.Insecure || len(config.TLSClientConfig.CAData) == 0 || config.BearerTokenFile != tokenPath {
		t.Fatalf("rest.Config装配不正确: %+v", config)
	}
	// The client-go defaults (5 QPS / 10 burst) throttle steady-state worker
	// operations at roughly 3-4 apps; the worker must run with raised limits.
	if config.QPS != 50 || config.Burst != 100 {
		t.Fatalf("worker客户端限速配置不正确: QPS=%v Burst=%d", config.QPS, config.Burst)
	}
}

func TestLoadInstalledCapabilitiesDefaultsAndOverrides(t *testing.T) {
	// No installation file: switches stay closed; ProbeCapabilities derives readiness later.
	capabilities, err := LoadInstalledCapabilities("", "", "", "")
	if err != nil || capabilities.Build || capabilities.Runtime || capabilities.Ingress || capabilities.Metrics || capabilities.HostBuild || capabilities.RunnerImage != "" {
		t.Fatalf("无安装文件必须全部关闭: %+v %v", capabilities, err)
	}
	directory := t.TempDir()
	// Capability booleans are no longer part of the installation file schema;
	// readiness is self-probed from the effective configuration.
	legacy := filepath.Join(directory, "legacy.json")
	if err := os.WriteFile(legacy, []byte(`{"build":true,"qualification_id":"qual-1"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadInstalledCapabilities(legacy, "", "", ""); err == nil {
		t.Fatal("离线能力布尔与资格ID必须被拒绝")
	}
	path := filepath.Join(directory, "install.json")
	content := `{"runner_image":"` + testRunnerImage + `","buildkit_image":"` + testRunnerImage + `"}`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	capabilities, err = LoadInstalledCapabilities(path, "", "", "")
	if err != nil || capabilities.RunnerImage != testRunnerImage || capabilities.BuildKitImage != testRunnerImage || capabilities.Build || capabilities.HostBuild {
		t.Fatalf("安装文件解析不正确: %+v %v", capabilities, err)
	}
	overridden, err := LoadInstalledCapabilities(path, "registry.example/r2@sha256:"+strings.Repeat("e", 64), "", "")
	if err != nil || overridden.RunnerImage != "registry.example/r2@sha256:"+strings.Repeat("e", 64) {
		t.Fatalf("CLI镜像参数应覆盖安装文件: %+v %v", overridden.RunnerImage, err)
	}
	unknown := filepath.Join(directory, "unknown.json")
	if err := os.WriteFile(unknown, []byte(`{"bogus":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadInstalledCapabilities(unknown, "", "", ""); err == nil {
		t.Fatal("未知字段必须被拒绝")
	}
}

func TestProbeCapabilitiesDerivesReadinessFromEffectiveConfiguration(t *testing.T) {
	image := "registry.example/r@sha256:" + strings.Repeat("a", 64)
	// Pod build: readiness requires both images digest-pinned.
	probed := ProbeCapabilities(CapabilityProbe{Installed: kube.InstalledCapabilities{RunnerImage: image}})
	if probed.Build || !probed.Runtime || !probed.Ingress || probed.Metrics || probed.HostBuild {
		t.Fatalf("缺少完整构建栈不得申报build: %+v", probed)
	}
	probed = ProbeCapabilities(CapabilityProbe{Installed: kube.InstalledCapabilities{RunnerImage: image, BuildKitImage: image}})
	if !probed.Build || !probed.Runtime || !probed.Ingress || probed.Metrics {
		t.Fatalf("pod 构建栈齐备即自报 build/runtime/ingress: %+v", probed)
	}
	// Host build: readiness additionally requires the daemon address and buildctl.
	probed = ProbeCapabilities(CapabilityProbe{Installed: kube.InstalledCapabilities{HostBuild: true}})
	if probed.Build {
		t.Fatalf("宿主构建缺 buildctl/addr 不得申报 build: %+v", probed)
	}
	probed = ProbeCapabilities(CapabilityProbe{Installed: kube.InstalledCapabilities{HostBuild: true, RailpackFrontendImage: image}, BuildKitAddr: "unix:///run/buildkit/buildkitd.sock", HostBuildCtl: "/usr/local/bin/buildctl"})
	if !probed.Build || !probed.HostBuild {
		t.Fatalf("宿主构建栈齐备即自报 build: %+v", probed)
	}
	// Metrics only with a collector path; cluster mode scrapes every node.
	if ProbeCapabilities(CapabilityProbe{Installed: kube.InstalledCapabilities{HostBuild: true}, BuildKitAddr: "tcp://x", HostBuildCtl: "buildctl"}).Metrics {
		t.Fatal("无采集路径不得申报 metrics")
	}
	if !ProbeCapabilities(CapabilityProbe{ClusterMode: true}).Metrics {
		t.Fatal("集群级模式自动抓取节点指标")
	}
	if !ProbeCapabilities(CapabilityProbe{MetricsEndpoint: "https://127.0.0.1:10250"}).Metrics {
		t.Fatal("单节点显式 endpoint 即申报 metrics")
	}
}

func TestInspectNodeReadsRealNodeFacts(t *testing.T) {
	_, client := newKubeFixture(t)
	facts, err := InspectNode(context.Background(), client, testNodeName)
	if err != nil {
		t.Fatal(err)
	}
	if facts.UID != testNodeUID || facts.OS != "linux" || facts.Arch != "amd64" {
		t.Fatalf("节点事实必须来自真实kube API: %+v", facts)
	}
	if _, err := InspectNode(context.Background(), client, ""); err == nil {
		t.Fatal("缺少节点名必须被拒绝")
	}
	if _, err := InspectNode(context.Background(), client, "unknown-node"); err == nil {
		t.Fatal("未知节点必须失败")
	}
}

func TestInspectClusterAndCapacityAndSymlinkSecretFile(t *testing.T) {
	_, client := newKubeFixture(t)
	if _, err := client.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "kube-system-cluster-uid"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	node, err := client.CoreV1().Nodes().Get(context.Background(), testNodeName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	node.Status.Capacity = corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("2"),
		corev1.ResourceMemory: resource.MustParse("4Gi"),
	}
	if _, err := client.CoreV1().Nodes().Update(context.Background(), node, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	facts, err := InspectCluster(context.Background(), client)
	if err != nil {
		t.Fatalf("InspectCluster 失败: %v", err)
	}
	if facts.UID != "uid-kube-system" || facts.OS != "linux" || facts.Arch != "amd64" {
		t.Fatalf("集群事实不正确: %+v", facts)
	}
	report := ReadClusterMachines(context.Background(), client)
	if len(report.Machines) != 1 || report.Machines[0].CpuMillis != 2000 || report.Machines[0].MemoryMib != 4096 {
		t.Fatalf("集群机器规格上报不正确: %+v", report.Machines)
	}

	// Kubernetes Projected Volume / Secret 挂载文件为符号链接指向普通文件，readBoundedFile 应兼容。
	dir := t.TempDir()
	realFile := filepath.Join(dir, "real.json")
	linkFile := filepath.Join(dir, "install.json")
	if err := os.WriteFile(realFile, []byte(`{"host_build":true,"runner_image":"registry.example/r@sha256:`+strings.Repeat("c", 64)+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realFile, linkFile); err != nil {
		t.Fatal(err)
	}
	caps, err := LoadInstalledCapabilities(linkFile, "", "", "")
	if err != nil || !caps.HostBuild || caps.RunnerImage != "registry.example/r@sha256:"+strings.Repeat("c", 64) {
		t.Fatalf("host_build 安装文件经符号链接加载应成功: %+v %v", caps, err)
	}
	// 指向目录的符号链接仍须被拒绝。
	dirLink := filepath.Join(dir, "dir-link")
	if err := os.Symlink(dir, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := readBoundedFile(dirLink, 1024); err == nil {
		t.Fatal("指向目录的符号链接必须拒绝")
	}
}
