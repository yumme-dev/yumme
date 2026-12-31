package cli

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/identity"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

func writeTempWorkerCA(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-worker-ca"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "ca.crt")
	keyPath = filepath.Join(dir, "ca.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func TestRunBootstrapClusterIdempotent(t *testing.T) {
	db := testkit.OpenDatabase(t)
	ctx := context.Background()
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	idSvc, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := idSvc.InitializeAdmin(ctx, "admin", "StrongPass123!"); err != nil {
		t.Fatal(err)
	}
	masterKey, err := security.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	caCert, caKey := writeTempWorkerCA(t)

	in := BootstrapClusterInput{
		MasterKey:        masterKey,
		WorkerCACert:     caCert,
		WorkerCAKey:      caKey,
		AdminUsername:    "admin",
		ClusterUID:       "kube-system-uid-test",
		AppDomain:        "apps.example.com",
		RegistryURL:      "https://registry.example.com:5000",
		RegistryUsername: "yumme",
		RegistryPassword: "secret-password",
		VerifyRegistry:   false,
		WorkspaceSlug:    "default",
		WorkspaceName:    "默认工作空间",
	}

	first, err := runBootstrapClusterWithDB(ctx, db, in)
	if err != nil {
		t.Fatalf("首次 bootstrap-cluster 失败: %v", err)
	}
	if first.ClusterID == "" || first.RegistrationToken == "" || first.RegistryID == "" || first.PolicyRevision != 1 || first.WorkspaceID == "" || first.WorkspaceSlug != "default" {
		t.Fatalf("首次 bootstrap-cluster 返回不完整: %+v", first)
	}

	// 内置私有仓库固化为 BUILTIN（is_builtin=true，不可删除），缓存模式默认 off。
	var seeded struct {
		Provider  string `gorm:"column:provider"`
		IsBuiltin bool   `gorm:"column:is_builtin"`
		CacheMode string `gorm:"column:cache_mode"`
	}
	if err := db.Table("registries").Select("provider", "is_builtin", "cache_mode").Where("id = ?", first.RegistryID).Take(&seeded).Error; err != nil {
		t.Fatal(err)
	}
	if seeded.Provider != "BUILTIN" || !seeded.IsBuiltin || seeded.CacheMode != "off" {
		t.Fatalf("内置仓库元数据不符: %+v", seeded)
	}

	// 重复执行必须幂等复用同一节点、仓库、策略与工作空间，不创建重复记录。
	second, err := runBootstrapClusterWithDB(ctx, db, in)
	if err != nil {
		t.Fatalf("二次幂等 bootstrap-cluster 失败: %v", err)
	}
	if second.ClusterID != first.ClusterID || second.RegistryID != first.RegistryID || second.PolicyRevision != 1 || second.WorkspaceID != first.WorkspaceID {
		t.Fatalf("二次执行未保持幂等: first=%+v second=%+v", first, second)
	}
}

func TestAdminHtpasswdCommand(t *testing.T) {
	cmd := newAdminHtpasswdCommand()
	var stdout bytes.Buffer
	cmd.SetIn(strings.NewReader("super-secret-reg-pass\n"))
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--username", "yumme", "--password-stdin"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("admin htpasswd 执行失败: %v", err)
	}
	line := strings.TrimSpace(stdout.String())
	user, hash, ok := strings.Cut(line, ":")
	if !ok || user != "yumme" || !strings.HasPrefix(hash, "$2") {
		t.Fatalf("htpasswd 输出格式异常: %q", line)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("super-secret-reg-pass")); err != nil {
		t.Fatalf("bcrypt 哈希校验失败: %v", err)
	}

	// 缺少 --password-stdin 时必须拒绝。
	badCmd := newAdminHtpasswdCommand()
	badCmd.SetArgs([]string{"--username", "yumme"})
	if err := badCmd.Execute(); err == nil {
		t.Fatal("缺少 --password-stdin 未报错")
	}
}

func TestBootstrapClusterCLIPrivateRegistry(t *testing.T) {
	if raw := os.Getenv("YUMME_TEST_BOOTSTRAP_ARGS"); raw != "" {
		roots := x509.NewCertPool()
		certPEM, err := os.ReadFile(os.Getenv("SSL_CERT_FILE"))
		if err != nil || !roots.AppendCertsFromPEM(certPEM) {
			t.Fatal("cannot load registry certificate", err)
		}
		x509.SetFallbackRoots(roots)
		var args []string
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		if err := Execute(context.Background(), args, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	db := testkit.OpenDatabase(t)
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := identity.NewService(db, access)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ids.InitializeAdmin(context.Background(), "admin", "StrongPass123!"); err != nil {
		t.Fatal(err)
	}
	var schema string
	if err := db.Raw("SELECT current_schema()").Scan(&schema).Error; err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	q := dsn.Query()
	q.Set("search_path", schema)
	dsn.RawQuery = q.Encode()
	var hits atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if user, pass, ok := r.BasicAuth(); !ok || user != "user" || pass != "pass" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	dir := t.TempDir()
	cert := filepath.Join(dir, "registry.crt")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	key, err := security.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	caCert, caKey := writeTempWorkerCA(t)
	for _, tc := range []struct {
		name, policy string
		success      bool
	}{{"empty", "", false}, {"wrong-purpose", "storage=127.0.0.1/32", false}, {"registry", "registry=127.0.0.1/32", true}} {
		t.Run(tc.name, func(t *testing.T) {
			config := filepath.Join(dir, tc.name+".yaml")
			yaml := fmt.Sprintf("database-url: %q\noutbound-allow-private-cidrs: [%q]\n", dsn.String(), tc.policy)
			if tc.policy == "" {
				yaml = fmt.Sprintf("database-url: %q\noutbound-allow-private-cidrs: []\n", dsn.String())
			}
			if err := os.WriteFile(config, []byte(yaml), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--config", config, "admin", "bootstrap-cluster", "--master-key", key, "--worker-ca-cert", caCert, "--worker-ca-key", caKey, "--registry-url", server.URL, "--registry-username", "user", "--registry-password", "pass", "--app-domain", "apps.example.com"}
			data, _ := json.Marshal(args)
			cmd := exec.Command(os.Args[0], "-test.run=^TestBootstrapClusterCLIPrivateRegistry$")
			cmd.Env = append(os.Environ(), "YUMME_TEST_BOOTSTRAP_ARGS="+string(data), "SSL_CERT_FILE="+cert, "SSL_CERT_DIR="+dir, "GODEBUG=x509usefallbackroots=1")
			before := hits.Load()
			output, err := cmd.CombinedOutput()
			if (err == nil) != tc.success {
				t.Fatalf("success=%v error=%v output=%s", tc.success, err, output)
			}
			if tc.success && hits.Load() == before {
				t.Fatal("allowed registry was not reached")
			}
			if !tc.success && (hits.Load() != before || !strings.Contains(string(output), "输出镜像仓库校验未通过")) {
				t.Fatalf("policy rejection: %s", output)
			}
		})
	}
}
