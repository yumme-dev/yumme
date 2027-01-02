package enrollment

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"gorm.io/gorm"
)

func makeCA(t *testing.T) Config {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Yumme测试节点CA"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	config := Config{CACertificatePath: filepath.Join(root, "node-ca.pem"), CAPrivateKeyPath: filepath.Join(root, "node-ca-key.pem")}
	if err := os.WriteFile(config.CACertificatePath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.CAPrivateKeyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	return config
}

func csr(t *testing.T, signer crypto.Signer, template *x509.CertificateRequest) []byte {
	t.Helper()
	if template == nil {
		template = &x509.CertificateRequest{Subject: pkix.Name{CommonName: "attacker-csr-self-claims-another-worker"}}
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, template, signer)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
}
func edCSR(t *testing.T) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return csr(t, key, nil)
}
func leaf(t *testing.T, issued IssuedCertificate) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(issued.CertificatePEM)
	if block == nil {
		t.Fatal("缺少叶证书")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

type environment struct {
	db      *gorm.DB
	service *Service
	admin   authorization.Principal
	member  authorization.Principal
	config  Config
}

func setup(t *testing.T) *environment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	for _, value := range []any{&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}, &model.User{ID: "102", Username: "member", PasswordHash: "hash"}} {
		if err := db.Create(value).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec("INSERT INTO clusters(id, name, worker_id) VALUES('301','集群甲','worker-a'),('302','集群乙','worker-b')").Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	config := makeCA(t)
	service, err := NewService(db, access, config)
	if err != nil {
		t.Fatal(err)
	}
	return &environment{db: db, service: service, admin: authorization.Principal{UserID: "101", AuthVersion: 1}, member: authorization.Principal{UserID: "102", AuthVersion: 1}, config: config}
}
func (e *environment) register(t *testing.T, clusterID string) IssuedCertificate {
	t.Helper()
	token, err := e.service.CreateClusterRegistration(context.Background(), e.admin, clusterID)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := e.service.Register(context.Background(), RegisterInput{Token: token.Token, CSRPEM: edCSR(t), Transport: Transport{TLS: true}})
	if err != nil {
		t.Fatal(err)
	}
	return issued
}

func TestCAFileProtectionAndIdentity(t *testing.T) {
	for _, name := range []string{"可读私钥", "链接私钥", "硬链接私钥", "公私钥不匹配", "非CA", "证书不足30天", "无路径"} {
		t.Run(name, func(t *testing.T) {
			config := makeCA(t)
			switch name {
			case "可读私钥":
				if err := os.Chmod(config.CAPrivateKeyPath, 0644); err != nil {
					t.Fatal(err)
				}
			case "链接私钥":
				link := filepath.Join(t.TempDir(), "key")
				if err := os.Symlink(config.CAPrivateKeyPath, link); err != nil {
					t.Fatal(err)
				}
				config.CAPrivateKeyPath = link
			case "硬链接私钥":
				if err := os.Link(config.CAPrivateKeyPath, filepath.Join(filepath.Dir(config.CAPrivateKeyPath), "key-link")); err != nil {
					t.Fatal(err)
				}
			case "公私钥不匹配":
				config.CAPrivateKeyPath = makeCA(t).CAPrivateKeyPath
			case "非CA", "证书不足30天":
				certificates, signer, _, err := loadCA(config)
				if err != nil {
					t.Fatal(err)
				}
				certificate := certificates[0]
				if name == "非CA" {
					certificate.IsCA = false
				} else {
					certificate.NotAfter = time.Now().Add(24 * time.Hour)
				}
				der, err := x509.CreateCertificate(rand.Reader, certificate, certificate, signer.Public(), signer)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(config.CACertificatePath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0644); err != nil {
					t.Fatal(err)
				}
			case "无路径":
				config.CAPrivateKeyPath = ""
			}
			if _, _, _, err := loadCA(config); !errors.Is(err, ErrCA) {
				t.Fatalf("接受不安全CA: %v", err)
			}
		})
	}
	config := makeCA(t)
	if _, _, _, err := loadCA(config); err != nil {
		t.Fatalf("合法CA被拒: %v", err)
	}
}

// makeCACertificate mints a self-signed CA certificate and returns its PEM
// form plus the PEM and in-memory signer of its private key.
func makeCACertificate(t *testing.T, commonName string) (certPEM, keyPEM []byte, signer crypto.Signer) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: commonName}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), key
}

// parseCertificatesPEM decodes every CERTIFICATE block of a PEM bundle.
func parseCertificatesPEM(t *testing.T, bundle []byte) []*x509.Certificate {
	t.Helper()
	var certificates []*x509.Certificate
	rest := bundle
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		certificate, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}
		certificates = append(certificates, certificate)
	}
	return certificates
}

// writeCAFiles materializes a CA bundle plus private key into a fresh temp
// directory as a loadCA/NewService Config.
func writeCAFiles(t *testing.T, certificatePEM, keyPEM []byte) Config {
	t.Helper()
	root := t.TempDir()
	config := Config{CACertificatePath: filepath.Join(root, "node-ca.pem"), CAPrivateKeyPath: filepath.Join(root, "node-ca-key.pem")}
	if err := os.WriteFile(config.CACertificatePath, certificatePEM, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.CAPrivateKeyPath, keyPEM, 0600); err != nil {
		t.Fatal(err)
	}
	return config
}

// signLeaf issues a client-auth leaf certificate under the given CA.
func signLeaf(t *testing.T, ca *x509.Certificate, caSigner crypto.Signer) *x509.Certificate {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	template := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "worker-x"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, key.Public(), caSigner)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate
}

// TestMultiCABundleRollover covers zero-downtime CA rollover: a two-CA PEM
// bundle loads, the listener pool trusts certificates from both CAs, new
// issuance uses the active (first) CA and hands workers the full bundle,
// and insecure bundles are rejected with ErrCA.
func TestMultiCABundleRollover(t *testing.T) {
	newCAPEM, newKeyPEM, newSigner := makeCACertificate(t, "Yumme滚动新CA")
	oldCAPEM, oldKeyPEM, oldSigner := makeCACertificate(t, "Yumme滚动旧CA")
	newCA, oldCA := parseCertificatesPEM(t, newCAPEM)[0], parseCertificatesPEM(t, oldCAPEM)[0]
	bundle := append(bytes.Clone(newCAPEM), bytes.Clone(oldCAPEM)...)

	// A two-CA bundle loads cleanly: issuing CA first, predecessor second.
	config := writeCAFiles(t, bundle, newKeyPEM)
	certificates, _, caPEM, err := loadCA(config)
	if err != nil {
		t.Fatalf("双CA捆绑被拒: %v", err)
	}
	if len(certificates) != 2 || !certificates[0].Equal(newCA) || !certificates[1].Equal(oldCA) {
		t.Fatalf("捆绑内容或顺序错误: %d", len(certificates))
	}
	if !bytes.Equal(caPEM, bundle) {
		t.Fatal("返回的CA捆绑与文件不一致")
	}
	// A single-certificate file remains valid (no rollover in progress).
	if single, _, singlePEM, err := loadCA(writeCAFiles(t, newCAPEM, newKeyPEM)); err != nil || len(single) != 1 || !bytes.Equal(singlePEM, newCAPEM) {
		t.Fatalf("单CA捆绑被拒: %d %v", len(single), err)
	}

	// Service-level behavior over the two-CA bundle.
	db := testkit.OpenDatabase(t)
	if err := db.Create(&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO clusters(id, name, worker_id) VALUES('301','集群甲','worker-a')").Error; err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(db, access, config)
	if err != nil {
		t.Fatal(err)
	}
	// ClientCAPool verifies certificates signed by BOTH the new and the old CA.
	pool := service.ClientCAPool()
	for _, ca := range []struct {
		name        string
		certificate *x509.Certificate
		signer      crypto.Signer
	}{
		{"新CA", newCA, newSigner}, {"旧CA", oldCA, oldSigner},
	} {
		leafCertificate := signLeaf(t, ca.certificate, ca.signer)
		if _, err := leafCertificate.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Fatalf("ClientCAPool无法验证%s签发的证书: %v", ca.name, err)
		}
	}

	// Fresh issuance signs with the active issuing CA and returns the full
	// bundle so workers trust old and new CAs seamlessly.
	ctx := context.Background()
	token, err := service.CreateClusterRegistration(ctx, authorization.Principal{UserID: "101", AuthVersion: 1}, "301")
	if err != nil {
		t.Fatal(err)
	}
	issued, err := service.Register(ctx, RegisterInput{Token: token.Token, CSRPEM: edCSR(t), Transport: Transport{TLS: true}})
	if err != nil {
		t.Fatal(err)
	}
	workerCertificate := leaf(t, issued)
	if err := workerCertificate.CheckSignatureFrom(newCA); err != nil {
		t.Fatalf("新证书不是由新CA签发: %v", err)
	}
	returnedBundle := parseCertificatesPEM(t, issued.CACertificatePEM)
	if len(returnedBundle) != 2 || !returnedBundle[0].Equal(newCA) || !returnedBundle[1].Equal(oldCA) {
		t.Fatalf("返回的CA捆绑应包含新旧CA: %d", len(returnedBundle))
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(issued.CACertificatePEM) {
		t.Fatal("返回的CA捆绑无法解析为信任池")
	}
	if _, err := workerCertificate.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("新证书未通过返回捆绑验证: %v", err)
	}

	// Rejections: issuing certificate must pair with the private key file.
	if _, _, _, err := loadCA(writeCAFiles(t, bundle, oldKeyPEM)); !errors.Is(err, ErrCA) {
		t.Fatal("首证书与私钥不匹配被接受")
	}
	// A non-CA certificate inside the bundle is rejected.
	nonCAPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: signLeaf(t, newCA, newSigner).Raw})
	if _, _, _, err := loadCA(writeCAFiles(t, append(bytes.Clone(newCAPEM), nonCAPEM...), newKeyPEM)); !errors.Is(err, ErrCA) {
		t.Fatal("捆绑中的非CA证书被接受")
	}
	// Trailing junk after the last PEM block is rejected.
	if _, _, _, err := loadCA(writeCAFiles(t, append(bytes.Clone(bundle), []byte("trailing junk\n")...), newKeyPEM)); !errors.Is(err, ErrCA) {
		t.Fatal("捆绑尾随垃圾被接受")
	}
}

func TestCSRValidationAndFixedUsage(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	weak, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	badUsage, err := asn1.Marshal(asn1.BitString{Bytes: []byte{0x04}, BitLength: 6})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		input []byte
	}{
		{"空", nil}, {"过大", bytes.Repeat([]byte{'x'}, maxCSRBytes+1)},
		{"RSA不足2048", csr(t, weak, nil)},
		{"请求SAN", csr(t, key, &x509.CertificateRequest{DNSNames: []string{"attacker.example"}})},
		{"请求CA", csr(t, key, &x509.CertificateRequest{ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 19}, Value: []byte{0x30, 0}}}})},
		{"请求签发权限", csr(t, key, &x509.CertificateRequest{ExtraExtensions: []pkix.Extension{{Id: asn1.ObjectIdentifier{2, 5, 29, 15}, Value: badUsage}}})},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseCSR(test.input); !errors.Is(err, ErrCSR) {
				t.Fatalf("接受无效CSR: %v", err)
			}
		})
	}
	valid := edCSR(t)
	block, _ := pem.Decode(valid)
	block.Bytes[len(block.Bytes)-1] ^= 1
	if _, err := parseCSR(pem.EncodeToMemory(block)); !errors.Is(err, ErrCSR) {
		t.Fatalf("接受被替换签名: %v", err)
	}
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseCSR(csr(t, p256, nil)); err != nil {
		t.Fatal(err)
	}
	strong, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseCSR(csr(t, strong, nil)); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterSingleUseAndAuthoritativeClusterIdentity(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.service.CreateClusterRegistration(ctx, e.member, "301"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员获得注册码: %v", err)
	}
	token, err := e.service.CreateClusterRegistration(ctx, e.admin, "301")
	if err != nil {
		t.Fatal(err)
	}
	var stored model.OneTimeToken
	if err := e.db.First(&stored, "id = ?", token.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.Purpose != model.TokenPurposeWorkerRegister || stored.TargetID != "301" {
		t.Fatalf("登记码未入统一一次性令牌表=%#v", stored)
	}
	if stored.TokenHash == token.Token || strings.Contains(stored.TokenHash, "wrk_") || len(stored.TokenHash) != 64 {
		t.Fatal("注册码不是摘要存储")
	}
	request := edCSR(t)
	issued, err := e.service.Register(ctx, RegisterInput{Token: token.Token, CSRPEM: request, Transport: Transport{TLS: true}})
	if err != nil {
		t.Fatal(err)
	}
	certificate := leaf(t, issued)
	if certificate.Subject.CommonName != "worker-a" || certificate.IsCA || certificate.KeyUsage != x509.KeyUsageDigitalSignature || len(certificate.ExtKeyUsage) != 1 || certificate.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Fatalf("CSR替换身份或权限: %+v", certificate)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(issued.CACertificatePEM)
	if _, err := certificate.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("签发链错误: %v", err)
	}
	if _, err := certificate.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err == nil {
		t.Fatal("worker证书可用作服务端")
	}
	identity, err := e.service.VerifyPeer(ctx, certificate)
	if err != nil || identity.ClusterID != "301" || identity.WorkerID != "worker-a" {
		t.Fatalf("验证身份: %+v %v", identity, err)
	}
	if _, err := e.service.Register(ctx, RegisterInput{Token: token.Token, CSRPEM: request, Transport: Transport{TLS: true}}); !errors.Is(err, ErrRegistration) {
		t.Fatalf("重复使用token: %v", err)
	}
	if _, err := e.service.CreateClusterRegistration(ctx, e.admin, "301"); !errors.Is(err, authorization.ErrConflict) || !strings.Contains(err.Error(), "该集群已接入并持有有效节点证书") {
		t.Fatalf("已有证书重复登记: %v", err)
	}
	// Credential facts land in audit_events with public metadata; the
	// dedicated worker_credential_events table is gone.
	var registrations []model.AuditEvent
	if err := e.db.Where("action = ?", "worker.certificate.register").Find(&registrations).Error; err != nil || len(registrations) != 1 {
		t.Fatalf("worker登记审计=%d,%v", len(registrations), err)
	}
	if registrations[0].Metadata["worker_id"] != "worker-a" || registrations[0].Metadata["serial"] != issued.Identity.Serial {
		t.Fatalf("worker登记审计元数据=%v", registrations[0].Metadata)
	}
	var consumed int64
	if err := e.db.Model(&model.OneTimeToken{}).Where("id = ? AND consumed_at IS NOT NULL", token.ID).Count(&consumed).Error; err != nil || consumed != 1 {
		t.Fatalf("登记码未消费=%d,%v", consumed, err)
	}
}

func TestConcurrentRegistrationOnlyOneConsumesToken(t *testing.T) {
	e := setup(t)
	token, err := e.service.CreateClusterRegistration(context.Background(), e.admin, "301")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for i := 0; i < 2; i++ {
		request := edCSR(t)
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, err := e.service.Register(context.Background(), RegisterInput{Token: token.Token, CSRPEM: request, Transport: Transport{TLS: true}})
			results <- err
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	var good, denied int
	for err := range results {
		if err == nil {
			good++
		} else if errors.Is(err, ErrRegistration) {
			denied++
		} else {
			t.Fatal(err)
		}
	}
	if good != 1 || denied != 1 {
		t.Fatalf("token竞态: good%d denied%d", good, denied)
	}
	var count int64
	if err := e.db.Model(&certificateRecord{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("重复证书: %d %v", count, err)
	}
}

func TestTLSExpiryAndRegistrationReplacement(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first, err := e.service.CreateClusterRegistration(ctx, e.admin, "301")
	if err != nil {
		t.Fatal(err)
	}
	second, err := e.service.CreateClusterRegistration(ctx, e.admin, "301")
	if err != nil {
		t.Fatal(err)
	}
	request := edCSR(t)
	if _, err := e.service.Register(ctx, RegisterInput{Token: second.Token, CSRPEM: request}); !errors.Is(err, ErrTLSRequired) {
		t.Fatalf("允许明文生产登记: %v", err)
	}
	if _, err := e.service.Register(ctx, RegisterInput{Token: first.Token, CSRPEM: request, Transport: Transport{TLS: true}}); !errors.Is(err, ErrRegistration) {
		t.Fatalf("旧token未撤销: %v", err)
	}
	e.service.allowLoopback = true
	if _, err := e.service.Register(ctx, RegisterInput{Token: second.Token, CSRPEM: request, Transport: Transport{Loopback: true}}); err != nil {
		t.Fatalf("显式本地测试被拒: %v", err)
	}
	third, err := e.service.CreateClusterRegistration(ctx, e.admin, "302")
	if err != nil {
		t.Fatal(err)
	}
	e.service.now = func() time.Time { return third.ExpiresAt.Add(time.Second) }
	if _, err := e.service.Register(ctx, RegisterInput{Token: third.Token, CSRPEM: request, Transport: Transport{TLS: true}}); !errors.Is(err, ErrRegistration) {
		t.Fatalf("过期token有效: %v", err)
	}
}

func TestRotateAtomicRevocationAndWindow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	original := e.register(t, "301")
	certificate := leaf(t, original)
	if _, err := e.service.Rotate(ctx, certificate, edCSR(t)); !errors.Is(err, ErrRotationEarly) {
		t.Fatalf("允许过早轮换: %v", err)
	}
	rotationTime := certificate.NotAfter.Add(-RotationWindow)
	e.service.now = func() time.Time { return rotationTime }
	var notified []Identity
	e.service.onRevoke = func(value Identity) { notified = append(notified, value) }
	rotated, err := e.service.Rotate(ctx, certificate, edCSR(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(notified) != 1 || notified[0].Serial != original.Identity.Serial {
		t.Fatalf("未通知关闭旧流: %+v", notified)
	}
	if _, err := e.service.VerifyPeer(ctx, certificate); !errors.Is(err, ErrPeer) {
		t.Fatalf("旧证仍有效: %v", err)
	}
	if _, err := e.service.VerifyPeer(ctx, leaf(t, rotated)); err != nil {
		t.Fatalf("新证无效: %v", err)
	}
	if _, err := e.service.Rotate(ctx, certificate, edCSR(t)); !errors.Is(err, ErrPeer) {
		t.Fatalf("旧证可重放轮换: %v", err)
	}
	var record certificateRecord
	if err := e.db.First(&record, "serial = ?", rotated.Identity.Serial).Error; err != nil || record.RotatedFrom == nil || *record.RotatedFrom != original.Identity.Serial {
		t.Fatalf("缺失轮换关联: %+v %v", record, err)
	}
}

func TestRevokeDisableAndCrossIdentityRejection(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	issued := e.register(t, "301")
	certificate := leaf(t, issued)
	for _, forged := range []*x509.Certificate{nil, {SerialNumber: certificate.SerialNumber}, func() *x509.Certificate { value := *certificate; value.Subject.CommonName = "worker-b"; return &value }(), func() *x509.Certificate {
		value := *certificate
		value.Raw = bytes.Clone(certificate.Raw)
		value.Raw[len(value.Raw)-1] ^= 1
		return &value
	}()} {
		if _, err := e.service.VerifyPeer(ctx, forged); !errors.Is(err, ErrPeer) {
			t.Fatalf("伪造跨身份通过: %v", err)
		}
	}
	if err := e.service.RevokeCertificate(ctx, e.member, issued.Identity.Serial); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员可吊证: %v", err)
	}
	if err := e.service.RevokeCertificate(ctx, e.admin, issued.Identity.Serial); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.VerifyPeer(ctx, certificate); !errors.Is(err, ErrPeer) {
		t.Fatalf("吊证无效: %v", err)
	}
	if err := e.service.RevokeCertificate(ctx, e.admin, issued.Identity.Serial); err != nil {
		t.Fatalf("重复吊证失败: %v", err)
	}
	issued = e.register(t, "301")
	if err := e.service.DisableCluster(ctx, e.admin, "301"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.VerifyPeer(ctx, leaf(t, issued)); !errors.Is(err, ErrPeer) {
		t.Fatalf("停用集群仍有效: %v", err)
	}
	if _, err := e.service.CreateClusterRegistration(ctx, e.admin, "301"); !errors.Is(err, ErrRegistration) {
		t.Fatalf("停用可登记: %v", err)
	}
	if err := e.service.EnableCluster(ctx, e.member, "301"); !errors.Is(err, authorization.ErrDenied) {
		t.Fatalf("普通成员可启用: %v", err)
	}
	if err := e.service.EnableCluster(ctx, e.admin, "301"); err != nil {
		t.Fatal(err)
	}
	if err := e.service.EnableCluster(ctx, e.admin, "301"); !errors.Is(err, authorization.ErrConflict) {
		t.Fatalf("非停用集群也启用: %v", err)
	}
	if _, err := e.service.VerifyPeer(ctx, leaf(t, issued)); !errors.Is(err, ErrPeer) {
		t.Fatalf("重新启用复活旧证: %v", err)
	}
}

func TestEnablePreservesClusterIdentityAndRequiresFreshRegistration(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if err := e.db.Table("clusters").Where("id = ?", "301").Update("cluster_uid", "original-cluster-uid").Error; err != nil {
		t.Fatal(err)
	}
	issued := e.register(t, "301")
	if err := e.service.DisableCluster(ctx, e.admin, "301"); err != nil {
		t.Fatal(err)
	}
	if err := e.service.EnableCluster(ctx, e.admin, "301"); err != nil {
		t.Fatal(err)
	}
	var stored struct {
		ClusterUID   string
		BuildReady   bool
		RuntimeReady bool
	}
	if err := e.db.Table("clusters").Where("id = ?", "301").First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	if stored.ClusterUID != "original-cluster-uid" || stored.BuildReady || stored.RuntimeReady {
		t.Fatalf("启用更改身份或伪造就绪: %+v", stored)
	}
	if _, err := e.service.VerifyPeer(ctx, leaf(t, issued)); !errors.Is(err, ErrPeer) {
		t.Fatalf("启用复活旧证: %v", err)
	}
	fresh := e.register(t, "301")
	if _, err := e.service.VerifyPeer(ctx, leaf(t, fresh)); err != nil {
		t.Fatalf("新登记无效: %v", err)
	}
}

func TestConcurrentRotationAndPostCommitHook(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	issued := e.register(t, "301")
	certificate := leaf(t, issued)
	e.service.now = func() time.Time { return issued.Identity.NotAfter.Add(-RotationWindow) }
	var hookMu sync.Mutex
	var hookCalls int
	e.service.onRevoke = func(value Identity) {
		var stored certificateRecord
		if err := e.db.First(&stored, "serial = ?", value.Serial).Error; err != nil || stored.RevokedAt == nil {
			t.Errorf("hook在撤销提交前执行: %+v %v", stored, err)
		}
		hookMu.Lock()
		hookCalls++
		hookMu.Unlock()
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for i := 0; i < 2; i++ {
		request := edCSR(t)
		wait.Add(1)
		go func() {
			defer wait.Done()
			<-start
			_, err := e.service.Rotate(ctx, certificate, request)
			results <- err
		}()
	}
	close(start)
	wait.Wait()
	close(results)
	var good, denied int
	for err := range results {
		if err == nil {
			good++
		} else if errors.Is(err, ErrPeer) {
			denied++
		} else {
			t.Fatal(err)
		}
	}
	if good != 1 || denied != 1 || hookCalls != 1 {
		t.Fatalf("轮换竞态: good=%d denied=%d hooks=%d", good, denied, hookCalls)
	}
	var rotations []model.AuditEvent
	if err := e.db.Where("action = ?", "worker.certificate.rotate").Find(&rotations).Error; err != nil || len(rotations) != 1 {
		t.Fatalf("worker轮换审计=%d,%v", len(rotations), err)
	}
	if rotations[0].ActorID != "" {
		t.Fatalf("worker轮换审计actor应为空=%q", rotations[0].ActorID)
	}
	var nullActor int64
	if err := e.db.Raw(`SELECT COUNT(*) FROM audit_events WHERE action = 'worker.certificate.rotate' AND actor_id IS NULL`).Scan(&nullActor).Error; err != nil || nullActor != 1 {
		t.Fatalf("worker轮换审计actor_id应为SQL NULL=%d,%v", nullActor, err)
	}
	if rotations[0].ObjectType != "cluster" || rotations[0].ObjectID != "301" {
		t.Fatalf("worker轮换审计对象=%#v", rotations[0])
	}
	if rotations[0].Metadata["worker_id"] != "worker-a" {
		t.Fatalf("worker轮换审计元数据worker=%v", rotations[0].Metadata)
	}
	// The rotate fact logs the newly issued certificate's serial; compare it
	// against the only live certificate left on the cluster.
	var live certificateRecord
	if err := e.db.First(&live, "cluster_id = ? AND revoked_at IS NULL", "301").Error; err != nil || rotations[0].Metadata["serial"] != live.Serial {
		t.Fatalf("worker轮换审计元数据serial=%v live=%s,%v", rotations[0].Metadata["serial"], live.Serial, err)
	}
}

func TestExpiredCertificateAndUnusedTokenDisabled(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	issued := e.register(t, "301")
	e.service.now = func() time.Time { return issued.Identity.NotAfter.Add(time.Second) }
	if _, err := e.service.VerifyPeer(ctx, leaf(t, issued)); !errors.Is(err, ErrPeer) {
		t.Fatalf("过期证书有效: %v", err)
	}
	e.service.now = func() time.Time { return time.Now().UTC() }
	token, err := e.service.CreateClusterRegistration(ctx, e.admin, "302")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.service.DisableCluster(ctx, e.admin, "302"); err != nil {
		t.Fatal(err)
	}
	if err := e.db.Model(&clusterRecord{}).Where("id = ?", "302").Update("status", "ACTIVE").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.Register(ctx, RegisterInput{Token: token.Token, CSRPEM: edCSR(t), Transport: Transport{TLS: true}}); !errors.Is(err, ErrRegistration) {
		t.Fatalf("停用再启用复活旧注册码: %v", err)
	}
}

func TestSingleConnectionPoolEnrollment(t *testing.T) {
	e := setup(t)
	pool, err := e.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token, err := e.service.CreateClusterRegistration(ctx, e.admin, "301")
	if err != nil {
		t.Fatal(err)
	}
	issued, err := e.service.Register(ctx, RegisterInput{Token: token.Token, CSRPEM: edCSR(t), Transport: Transport{TLS: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.VerifyPeer(ctx, leaf(t, issued)); err != nil {
		t.Fatal(err)
	}
	if err := e.service.RevokeCertificate(ctx, e.admin, issued.Identity.Serial); err != nil {
		t.Fatal(err)
	}
}

func TestDrainingVerifyRotateButCannotRegister(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	issued := e.register(t, "301")
	if err := e.db.Model(&clusterRecord{}).Where("id IN ?", []string{"301", "302"}).Update("status", "DRAINING").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := e.service.VerifyPeer(ctx, leaf(t, issued)); err != nil {
		t.Fatalf("排空断开有效证书: %v", err)
	}
	if _, err := e.service.CreateClusterRegistration(ctx, e.admin, "302"); !errors.Is(err, ErrRegistration) {
		t.Fatalf("排空可新登记: %v", err)
	}
	e.service.now = func() time.Time { return issued.Identity.NotAfter.Add(-RotationWindow) }
	if _, err := e.service.Rotate(ctx, leaf(t, issued), edCSR(t)); err != nil {
		t.Fatalf("排空无法轮换: %v", err)
	}
}
