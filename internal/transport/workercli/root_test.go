package workercli

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/kube"
)

func testCAAndLeaf(t *testing.T, cn string) ([]byte, *x509.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn + "-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafCert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), leafCert
}

func TestWorkerRootCAsHonorsServerCAFile(t *testing.T) {
	workerCA, workerSignedLeaf := testCAAndLeaf(t, "worker")
	serverCA, serverSignedLeaf := testCAAndLeaf(t, "server")

	pool, err := workerRootCAs(workerCA, serverCA)
	if err != nil {
		t.Fatalf("合法双 CA 不应失败: %v", err)
	}
	if _, err := serverSignedLeaf.Verify(x509.VerifyOptions{DNSName: "127.0.0.1", Roots: pool}); err != nil {
		t.Fatalf("应信任 --server-ca-file 签发的服务端证书: %v", err)
	}
	if _, err := workerSignedLeaf.Verify(x509.VerifyOptions{DNSName: "127.0.0.1", Roots: pool}); err != nil {
		t.Fatalf("也应兼容由 worker-ca 签发的服务端证书: %v", err)
	}

	if _, err := workerRootCAs([]byte("invalid"), serverCA); err == nil {
		t.Fatal("状态目录 CA 无效时应拒绝")
	}
	if _, err := workerRootCAs(workerCA, []byte("invalid")); err == nil {
		t.Fatal("--server-ca-file 无效时应拒绝")
	}
}

// --build-only pins the worker to the build role: only Build stays true and
// the runtime/ingress/metrics subsystems report false (so run assembly skips
// the web terminal manager and kubelet metrics collector).
func TestApplyBuildOnlyCapabilities(t *testing.T) {
	capabilities := kube.InstalledCapabilities{Build: true, Runtime: true, Ingress: true, Metrics: true}
	applyBuildOnlyCapabilities(&capabilities)
	if !capabilities.Build {
		t.Fatal("build-only worker 必须保留 Build 能力")
	}
	if capabilities.Runtime || capabilities.Ingress || capabilities.Metrics {
		t.Fatalf("runtime/ingress/metrics 应全部关闭: %+v", capabilities)
	}

	// A node that cannot build stays all-false (fail-closed), never fakes Build.
	incapable := kube.InstalledCapabilities{Runtime: true, Ingress: true, Metrics: true}
	applyBuildOnlyCapabilities(&incapable)
	if incapable.Build || incapable.Runtime || incapable.Ingress || incapable.Metrics {
		t.Fatalf("无构建栈的 build-only 节点应保持全部关闭: %+v", incapable)
	}
}

// TestRunIngressNetworkPolicyFlagsMatchDeployManifest proves the run command
// registers exactly the three NetworkPolicy flags rendered verbatim by
// deploy/cluster-worker/10-yumme-worker.yaml: same names, same defaults
// (kube-system + traefik + false), and clean parsing incl. the
// --disable-network-policy=true form used by the manifest.
func TestRunIngressNetworkPolicyFlagsMatchDeployManifest(t *testing.T) {
	manifest, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "cluster-worker", "10-yumme-worker.yaml"))
	if err != nil {
		t.Fatalf("读取集群 worker 部署清单失败: %v", err)
	}
	for _, token := range []string{"--ingress-namespace", "--ingress-pod-selector", "--disable-network-policy=${DISABLE_NETWORK_POLICY}"} {
		if !strings.Contains(string(manifest), token) {
			t.Fatalf("部署清单必须继续使用 worker flag %q，清单与 CLI 契约已漂移", token)
		}
	}
	runCmd, _, err := newRoot(map[string]any{}).Find([]string{"run"})
	if err != nil {
		t.Fatalf("定位 run 子命令失败: %v", err)
	}
	for flagName, wantDefault := range map[string]string{
		"ingress-namespace":      kube.DefaultIngressNamespace,
		"ingress-pod-selector":   kube.DefaultIngressPodSelector,
		"disable-network-policy": "false",
	} {
		flag := runCmd.Flags().Lookup(flagName)
		if flag == nil {
			t.Fatalf("run 必须注册 --%s", flagName)
		}
		if flag.DefValue != wantDefault {
			t.Fatalf("--%s 默认值必须与部署清单一致: got %q want %q", flagName, flag.DefValue, wantDefault)
		}
	}
	if err := runCmd.Flags().Parse([]string{
		"--ingress-namespace", "ingress-nginx",
		"--ingress-pod-selector", "app.kubernetes.io/name=ingress-nginx,app.kubernetes.io/component=controller",
		"--disable-network-policy=true",
	}); err != nil {
		t.Fatalf("三个新 flag 必须能干净解析: %v", err)
	}
	if got, _ := runCmd.Flags().GetString("ingress-namespace"); got != "ingress-nginx" {
		t.Fatalf("--ingress-namespace 解析不正确: %q", got)
	}
	if got, _ := runCmd.Flags().GetString("ingress-pod-selector"); got != "app.kubernetes.io/name=ingress-nginx,app.kubernetes.io/component=controller" {
		t.Fatalf("--ingress-pod-selector 解析不正确: %q", got)
	}
	if got, _ := runCmd.Flags().GetBool("disable-network-policy"); !got {
		t.Fatal("--disable-network-policy=true 必须解析为 true")
	}
}
