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
