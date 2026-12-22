package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// writeSelfSignedPair generates a self-signed certificate with the given
// serial and writes the PEM cert/key pair into directory, returning the paths.
func writeSelfSignedPair(t *testing.T, directory, base string, serial int64) (string, string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: fmt.Sprintf("reloader-test-%d", serial)},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &private.PublicKey, private)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(directory, base+"-cert.pem"), filepath.Join(directory, base+"-key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// certificateSerial parses the leaf DER so assertions compare the actual
// SerialNumber regardless of tls.Certificate.Leaf population.
func certificateSerial(t *testing.T, cert *tls.Certificate) *big.Int {
	t.Helper()
	if cert == nil || len(cert.Certificate) == 0 {
		t.Fatal("证书为空或缺少 DER 链")
	}
	parsed, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return parsed.SerialNumber
}

// Two replicas compete for one loop lease: strict mutual exclusion while the
// holder keeps renewing, a foreign release is a no-op, owner release hands
// off immediately without waiting out the TTL, and expiry hands off too.
func TestRedisLeaseMutualExclusionAndHandoff(t *testing.T) {
	redis := os.Getenv("TEST_REDIS_ADDR")
	if redis == "" {
		t.Skip("未设置TEST_REDIS_ADDR")
	}
	client := goredis.NewClient(&goredis.Options{Addr: redis})
	t.Cleanup(func() { _ = client.Close() })
	// Unique prefix per run so concurrent test runs never share lease keys.
	prefix := fmt.Sprintf("%stest-%d:", leaseKeyPrefix, time.Now().UnixNano())
	ownerA := newRedisLease(client, "owner-a")
	ownerA.prefix = prefix
	ownerB := newRedisLease(client, "owner-b")
	ownerB.prefix = prefix
	ownerC := newRedisLease(client, "owner-c")
	ownerC.prefix = prefix
	ctx := context.Background()
	const name = "test.loop"
	ttl := 500 * time.Millisecond

	// ownerA acquires; ownerB is locked out.
	if acquired, err := ownerA.TryAcquireOrRenew(ctx, name, ttl); err != nil || !acquired {
		t.Fatalf("ownerA 首次获取: %v %v", acquired, err)
	}
	if acquired, err := ownerB.TryAcquireOrRenew(ctx, name, ttl); err != nil || acquired {
		t.Fatalf("ownerB 应被拒: %v %v", acquired, err)
	}
	// ownerA renews; ownerB stays locked out.
	if acquired, err := ownerA.TryAcquireOrRenew(ctx, name, ttl); err != nil || !acquired {
		t.Fatalf("ownerA 续约: %v %v", acquired, err)
	}
	if acquired, err := ownerB.TryAcquireOrRenew(ctx, name, ttl); err != nil || acquired {
		t.Fatalf("ownerB 续约后应被拒: %v %v", acquired, err)
	}
	// A release from a non-owner must not delete ownerA's lease.
	ownerB.Release(ctx, name)
	if acquired, err := ownerB.TryAcquireOrRenew(ctx, name, ttl); err != nil || acquired {
		t.Fatalf("ownerB 误删他人租约后竟获取成功: %v %v", acquired, err)
	}
	// ownerA releases: ownerB takes over immediately, without waiting for TTL.
	ownerA.Release(ctx, name)
	if acquired, err := ownerB.TryAcquireOrRenew(ctx, name, ttl); err != nil || !acquired {
		t.Fatalf("ownerB 释放交接: %v %v", acquired, err)
	}
	// After the TTL expires without renewal, another owner acquires.
	time.Sleep(ttl + 300*time.Millisecond)
	if acquired, err := ownerC.TryAcquireOrRenew(ctx, name, ttl); err != nil || !acquired {
		t.Fatalf("ownerC TTL 过期接管: %v %v", acquired, err)
	}
}

// A nil Redis client degrades to always-acquire so single-replica and
// Redis-less test deployments keep the previous loop behavior.
func TestRedisLeaseNilClientAlwaysAcquires(t *testing.T) {
	lease := newRedisLease(nil, "")
	if lease.owner == "" || lease.prefix != leaseKeyPrefix {
		t.Fatalf("未生成 owner 或前缀不符: %q %q", lease.owner, lease.prefix)
	}
	for i := 0; i < 3; i++ {
		if acquired, err := lease.TryAcquireOrRenew(context.Background(), "any.loop", time.Second); err != nil || !acquired {
			t.Fatalf("nil 客户端第 %d 次获取: %v %v", i+1, acquired, err)
		}
	}
	lease.Release(context.Background(), "any.loop") // must be a no-op, not a panic
}

// The reloader serves the certificate currently on disk, hot-reloads after
// the files change, and keeps answering with the last known good pair when
// the files become invalid.
func TestCertReloaderHotReloadAndLastKnownGood(t *testing.T) {
	directory := t.TempDir()
	certPath, keyPath := writeSelfSignedPair(t, directory, "a", 0xa001)
	reloader, err := NewCertReloader(certPath, keyPath)
	if err != nil {
		t.Fatalf("初始加载: %v", err)
	}
	cert, err := reloader.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}
	if serial := certificateSerial(t, cert); serial.Int64() != 0xa001 {
		t.Fatalf("初始证书序列号: %s", serial)
	}

	// Replace both files with cert B and bump their mtimes: fast filesystems
	// have coarse timestamp granularity, so Chtimes guarantees a distinct
	// mod time for the change detection.
	certBPath, keyBPath := writeSelfSignedPair(t, directory, "b", 0xb002)
	certB, err := os.ReadFile(certBPath)
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := os.ReadFile(keyBPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, certB, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyB, 0600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(certPath, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(keyPath, future, future); err != nil {
		t.Fatal(err)
	}
	reloader.ttl = 0 // force the slow path on the next handshake
	cert, err = reloader.GetCertificate(nil)
	if err != nil {
		t.Fatalf("热更新后: %v", err)
	}
	if serial := certificateSerial(t, cert); serial.Int64() != 0xb002 {
		t.Fatalf("热更新后序列号: %s", serial)
	}

	// Corrupt the certificate file (invalid PEM): the reload fails but the
	// reloader must keep returning the last known good cert B without error.
	if err := os.WriteFile(certPath, []byte("this is not a pem block"), 0600); err != nil {
		t.Fatal(err)
	}
	reloader.checkedAt = time.Now().Add(-time.Minute) // expire the TTL
	cert, err = reloader.GetCertificate(nil)
	if err != nil {
		t.Fatalf("损坏文件不应使握手失败: %v", err)
	}
	if serial := certificateSerial(t, cert); serial.Int64() != 0xb002 {
		t.Fatalf("损坏文件后应返回最后可用证书: %s", serial)
	}
}
