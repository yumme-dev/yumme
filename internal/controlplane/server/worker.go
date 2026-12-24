package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yumme-dev/yumme/internal/domains/deployment"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/transport/workergateway"
)

// workerGenerationGuard 将每次 Kubernetes 写入前的检查连接到持久化运行意图。
type workerGenerationGuard struct{ service *deployment.Service }

func (g workerGenerationGuard) Check(ctx context.Context, identity deployment.WorkerIdentity, value workergateway.GenerationCheck) error {
	return g.service.CheckGeneration(ctx, identity, value.WorkspaceID, value.ApplicationID, value.OperationID, value.ReleaseID, value.Generation, value.ClusterUID)
}

type workerCertificateRequest struct {
	Token string `json:"token,omitempty"`
	CSR   string `json:"csr"`
}

type workerCertificateResponse struct {
	// ClusterID serializes under the worker registration protocol's nodeId
	// wire key; worker.proto is untouched in Stage 1, so the enrolled cluster
	// ID keeps riding the legacy key (internal/infra/workerexec state).
	ClusterID   string `json:"nodeId"`
	WorkerID    string `json:"workerId"`
	Serial      string `json:"serial"`
	Certificate string `json:"certificate"`
	CA          string `json:"ca"`
	NotAfter    string `json:"notAfter"`
	RotateAfter string `json:"rotateAfter"`
}

// workerHandler 只能绑定专用 HTTPS 监听器，TLS 握手允许无证书以便使用一次性注册码；
// 注册以外的操作逐次要求已验证的客户端证书，网关再次核对证书登记状态。
func workerHandler(service *enrollment.Service, gateway *workergateway.Gateway) http.Handler {
	path, stream := gateway.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.TLS == nil {
			http.Error(w, "需要 TLS", http.StatusUpgradeRequired)
			return
		}
		if strings.HasPrefix(r.URL.Path, path) {
			stream.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodPost || (r.URL.Path != "/worker/register" && r.URL.Path != "/worker/rotate") {
			http.NotFound(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 96<<10)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var input workerCertificateRequest
		if decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "无效登记请求", http.StatusBadRequest)
			return
		}
		var issued enrollment.IssuedCertificate
		var err error
		if r.URL.Path == "/worker/register" {
			issued, err = service.Register(r.Context(), enrollment.RegisterInput{Token: input.Token, CSRPEM: []byte(input.CSR), Transport: enrollment.Transport{TLS: true}})
		} else {
			if input.Token != "" || len(r.TLS.PeerCertificates) == 0 || len(r.TLS.VerifiedChains) == 0 || !r.TLS.VerifiedChains[0][0].Equal(r.TLS.PeerCertificates[0]) {
				http.Error(w, "需要已验证的客户端证书", http.StatusUnauthorized)
				return
			}
			issued, err = service.Rotate(r.Context(), r.TLS.PeerCertificates[0], []byte(input.CSR))
		}
		if err != nil {
			if errors.Is(err, enrollment.ErrRotationEarly) {
				http.Error(w, "证书尚未进入轮换窗口", http.StatusConflict)
			} else if errors.Is(err, enrollment.ErrCSR) {
				http.Error(w, "证书请求无效", http.StatusBadRequest)
			} else {
				// 不区分不存在、过期或撤销，避免登记凭证枚举。
				http.Error(w, "登记或证书验证失败", http.StatusUnauthorized)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(workerCertificateResponse{ClusterID: issued.Identity.ClusterID, WorkerID: issued.Identity.WorkerID, Serial: issued.Identity.Serial, Certificate: string(issued.CertificatePEM), CA: string(issued.CACertificatePEM), NotAfter: issued.Identity.NotAfter.Format("2006-01-02T15:04:05Z07:00"), RotateAfter: issued.RotateAfter.Format("2006-01-02T15:04:05Z07:00")})
	})
}

func newWorkerGateway(dbConfig workergateway.Config) (*workergateway.Gateway, error) {
	id, err := security.NewID("srv")
	if err != nil {
		return nil, err
	}
	dbConfig.ServerID = id
	return workergateway.New(dbConfig)
}

// WorkerTLSConfig 不读取用户集群配置。服务端证书由监听器显式加载。
func (s *Server) WorkerTLSConfig() (*tls.Config, error) {
	if s.Enrollment == nil || s.WorkerHandler == nil {
		return nil, errors.New("worker 登记 CA 未配置")
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: s.Enrollment.ClientCAPool(), NextProtos: []string{"h2", "http/1.1"}}, nil
}

// certReloaderDefaultTTL is how long GetCertificate trusts the last stat
// result before re-reading file metadata from disk. Tests shorten it to
// exercise reload paths without sleeping.
const certReloaderDefaultTTL = 30 * time.Second

// CertReloader serves the worker listener's TLS server certificate with
// mtime/size-gated hot reload: a control-plane replica can pick up a renewed
// certificate within the TTL window without dropping the listener. Until the
// pair on disk changes (and validates) the last known good certificate keeps
// answering handshakes, so a mid-renewal partial write never breaks mTLS.
type CertReloader struct {
	mu sync.RWMutex
	// cert is the certificate currently handed to every TLS handshake.
	cert      *tls.Certificate
	certPath  string
	keyPath   string
	ttl       time.Duration
	checkedAt time.Time
	// Recorded file metadata from the last stat; a change in either
	// mod time or size triggers a full reload on the next slow path.
	certModTime time.Time
	keyModTime  time.Time
	certSize    int64
	keySize     int64
}

// NewCertReloader validates the paths and eagerly loads the initial key
// pair so startup fails fast on a missing or invalid certificate instead of
// the first worker handshake.
func NewCertReloader(certPath, keyPath string) (*CertReloader, error) {
	if strings.TrimSpace(certPath) == "" || strings.TrimSpace(keyPath) == "" {
		return nil, errors.New("worker TLS 证书重载需要证书与私钥路径")
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, fmt.Errorf("加载 worker TLS 证书与私钥失败: %w", err)
	}
	reloader := &CertReloader{cert: &cert, certPath: certPath, keyPath: keyPath, ttl: certReloaderDefaultTTL, checkedAt: time.Now()}
	certModTime, keyModTime, certSize, keySize, statErr := reloader.statMetadata()
	if statErr != nil {
		return nil, statErr
	}
	reloader.certModTime, reloader.keyModTime, reloader.certSize, reloader.keySize = certModTime, keyModTime, certSize, keySize
	return reloader, nil
}

// statMetadata stats both files without mutating the reloader; callers
// compare or record the results under the lock.
func (r *CertReloader) statMetadata() (certModTime, keyModTime time.Time, certSize, keySize int64, err error) {
	certStat, err := os.Stat(r.certPath)
	if err != nil {
		return time.Time{}, time.Time{}, 0, 0, fmt.Errorf("stat worker TLS certificate: %w", err)
	}
	keyStat, err := os.Stat(r.keyPath)
	if err != nil {
		return time.Time{}, time.Time{}, 0, 0, fmt.Errorf("stat worker TLS key: %w", err)
	}
	return certStat.ModTime(), keyStat.ModTime(), certStat.Size(), keyStat.Size(), nil
}

// GetCertificate implements tls.Config.GetCertificate: within the TTL it
// answers from memory; past the TTL it re-stats both files and reloads the
// pair only when metadata changed. Stat or reload failures keep the last
// known good certificate so active handshakes never fail while an operator
// replaces the files.
func (r *CertReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if r == nil {
		return nil, errors.New("worker TLS 证书重载器未初始化")
	}
	r.mu.RLock()
	if time.Since(r.checkedAt) < r.ttl {
		cert := r.cert
		r.mu.RUnlock()
		return cert, nil
	}
	r.mu.RUnlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	// Double-check under the write lock: another handshake may already
	// have refreshed the metadata while this caller waited.
	if time.Since(r.checkedAt) < r.ttl {
		return r.cert, nil
	}
	r.checkedAt = time.Now()
	certModTime, keyModTime, certSize, keySize, err := r.statMetadata()
	if err != nil {
		// The files are temporarily unreadable (e.g. rotated underneath us);
		// retry after the TTL with the certificate we still hold.
		return r.cert, nil
	}
	unchanged := certModTime.Equal(r.certModTime) && keyModTime.Equal(r.keyModTime) && certSize == r.certSize && keySize == r.keySize
	if unchanged {
		return r.cert, nil
	}
	reloaded, err := tls.LoadX509KeyPair(r.certPath, r.keyPath)
	if err != nil {
		// Mid-update partial write or invalid pair: keep serving the last
		// known good certificate and retry after the TTL.
		return r.cert, nil
	}
	r.cert = &reloaded
	r.certModTime, r.keyModTime, r.certSize, r.keySize = certModTime, keyModTime, certSize, keySize
	return r.cert, nil
}
