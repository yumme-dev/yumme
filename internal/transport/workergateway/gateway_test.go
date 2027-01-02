package workergateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/build"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"gorm.io/gorm"
)

type tlsEnvironment struct {
	db        *gorm.DB
	gateway   *Gateway
	enroll    *enrollment.Service
	principal authorization.Principal
	identity  enrollment.Identity
	client    *http.Client
	tlsConfig *tls.Config
	url       string
}

func setupTLS(t *testing.T, mutate func(*Config)) tlsEnvironment {
	t.Helper()
	db := testkit.OpenDatabase(t)
	if err := db.Create(&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO clusters(id,name,worker_id) VALUES(301,'默认集群','worker-1')`).Error; err != nil {
		t.Fatal(err)
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gateway-test-ca"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(caKey)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	caPath, keyPath := filepath.Join(directory, "ca.pem"), filepath.Join(directory, "ca-key.pem")
	if err := os.WriteFile(caPath, caPEM, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0600); err != nil {
		t.Fatal(err)
	}
	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	var gateway *Gateway
	enroll, err := enrollment.NewService(db, access, enrollment.Config{CACertificatePath: caPath, CAPrivateKeyPath: keyPath, OnRevoke: func(identity enrollment.Identity) {
		if gateway != nil {
			gateway.Revoke(identity.ClusterID, identity.Serial)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	principal := authorization.Principal{UserID: "101", AuthVersion: 1}
	registration, err := enroll.CreateClusterRegistration(context.Background(), principal, "301")
	if err != nil {
		t.Fatal(err)
	}
	workerKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "worker-1"}}, workerKey)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := enroll.Register(context.Background(), enrollment.RegisterInput{Token: registration.Token, CSRPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}), Transport: enrollment.Transport{TLS: true}})
	if err != nil {
		t.Fatal(err)
	}
	workerDER, err := x509.MarshalPKCS8PrivateKey(workerKey)
	if err != nil {
		t.Fatal(err)
	}
	workerCertificate, err := tls.X509KeyPair(issued.CertificatePEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: workerDER}))
	if err != nil {
		t.Fatal(err)
	}
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverTemplate := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "localhost"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTemplate, ca, &serverKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	serverPrivate, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	serverCertificate, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: serverPrivate}))
	if err != nil {
		t.Fatal(err)
	}
	config := Config{DB: db, Peers: enroll, ServerID: "server", ScheduleInterval: 50 * time.Millisecond}
	if mutate != nil {
		mutate(&config)
	}
	gateway, err = New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(gateway.Close)
	path, handler := gateway.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{Certificates: []tls.Certificate{serverCertificate}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	tlsConfig := &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{workerCertificate}, MinVersion: tls.VersionTLS12}
	transport := &http.Transport{TLSClientConfig: tlsConfig, ForceAttemptHTTP2: true}
	client := &http.Client{Transport: transport}
	t.Cleanup(transport.CloseIdleConnections)
	return tlsEnvironment{db: db, gateway: gateway, enroll: enroll, principal: principal, identity: issued.Identity, client: client, tlsConfig: tlsConfig, url: server.URL}
}
func openStream(t *testing.T, env tlsEnvironment, node, worker string) (*connect.BidiStreamForClient[platformv1.WorkerEnvelope, platformv1.ControlEnvelope], context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	client := platformv1connect.NewWorkerGatewayClient(env.client, env.url, connect.WithGRPC())
	stream := client.Connect(ctx)
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Hello{Hello: &platformv1.WorkerHello{NodeId: node, WorkerId: worker, Version: "test"}}}); err != nil {
		cancel()
		t.Fatal(err)
	}
	return stream, func() { cancel(); _ = stream.CloseRequest(); _ = stream.CloseResponse() }
}
func waitUntil(t *testing.T, fn func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if fn() {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("等待条件超时")
		case <-ticker.C:
		}
	}
}
func TestTLSBidiRejectsForgedHelloAndMissingVerifiedChain(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "forged-node", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("伪造Hello=%v", err)
	}
	_, handler := env.gateway.Handler()
	request := httptest.NewRequest(http.MethodPost, "https://localhost/platform.v1.WorkerGateway/Connect", nil)
	request.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{}}}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("缺verifiedChains=%d", response.Code)
	}
}
func TestGatewayCloseWaitsForStreamsAndClearsPresence(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	env.gateway.Close()
	waited := make(chan struct{})
	go func() { env.gateway.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("关闭网关未等待流清理完成")
	}
	var state struct{ ConnectedAt *time.Time }
	if err := env.db.Table("clusters").Where("id='301'").Take(&state).Error; err != nil || state.ConnectedAt != nil {
		t.Fatalf("关闭后仍残留在线事实: %+v %v", state, err)
	}
	if _, err := stream.Receive(); err == nil {
		t.Fatal("已关闭网关仍保持连接")
	}
	client := platformv1connect.NewWorkerGatewayClient(env.client, env.url, connect.WithGRPC())
	if _, err := client.CheckGeneration(context.Background(), connect.NewRequest(&platformv1.WorkerGenerationRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Fatalf("关闭后仍接受业务请求: %v", err)
	}
}

// TLS 已认证但迟迟不发送 Hello 的流也必须在关闭时退出。
func TestGatewayCloseInterruptsPreHelloStream(t *testing.T) {
	env := setupTLS(t, nil)
	verified := make(chan struct{})
	env.gateway.config.Peers = signalingPeerVerifier{PeerVerifier: env.enroll, verified: verified}
	reader, writer := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, env.url+"/platform.v1.WorkerGateway/Connect", reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/grpc")
	result := make(chan struct{})
	go func() {
		response, _ := env.client.Do(req)
		if response != nil {
			_ = response.Body.Close()
		}
		close(result)
	}()
	select {
	case <-verified:
	case <-time.After(5 * time.Second):
		_ = writer.Close()
		t.Fatal("请求未进入已认证流")
	}
	env.gateway.Close()
	done := make(chan struct{})
	go func() { env.gateway.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		_ = writer.Close()
		t.Fatal("关闭没有中断首包前的流")
	}
	_ = writer.Close()
	select {
	case <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("客户端请求未退出")
	}
}

type signalingPeerVerifier struct {
	PeerVerifier
	verified chan struct{}
}

func (v signalingPeerVerifier) VerifyPeer(ctx context.Context, certificate *x509.Certificate) (enrollment.Identity, error) {
	identity, err := v.PeerVerifier.VerifyPeer(ctx, certificate)
	if err == nil {
		close(v.verified)
	}
	return identity, err
}

func TestDuplicateConnectionEpochPreventsOldDisconnectOverwritingNewPresence(t *testing.T) {
	env := setupTLS(t, nil)
	first, cancelFirst := openStream(t, env, "301", "worker-1")
	defer cancelFirst()
	welcome1, err := first.Receive()
	if err != nil {
		t.Fatal(err)
	}
	second, cancelSecond := openStream(t, env, "301", "worker-1")
	defer cancelSecond()
	welcome2, err := second.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if welcome2.GetWelcome().ConnectionEpoch <= welcome1.GetWelcome().ConnectionEpoch || welcome1.GetWelcome().QualificationNonce == welcome2.GetWelcome().QualificationNonce {
		t.Fatal("连接epoch/nonce没有轮换")
	}
	if _, err := first.Receive(); err == nil {
		t.Fatal("旧流未关闭")
	}
	waitUntil(t, func() bool {
		var state struct {
			ConnectionEpoch int64
			ConnectionOwner string
			ConnectedAt     *time.Time
		}
		if err := env.db.Table("clusters").Where("id='301'").Take(&state).Error; err != nil {
			return false
		}
		return state.ConnectionEpoch == welcome2.GetWelcome().ConnectionEpoch && state.ConnectionOwner != "" && state.ConnectedAt != nil
	})
	if err := second.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Heartbeat{Heartbeat: &platformv1.WorkerHeartbeat{ClusterNodeUid: "unverified-uid", Os: "linux", Arch: "amd64"}}}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		var state struct{ LastSeen *time.Time }
		if err := env.db.Table("clusters").Where("id='301'").Take(&state).Error; err != nil {
			return false
		}
		return state.LastSeen != nil
	})
	var state struct {
		BuildReady bool
		ClusterUID string
		LastSeen   *time.Time
	}
	if err := env.db.Table("clusters").Where("id='301'").Take(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.BuildReady || state.ClusterUID != "" || state.LastSeen == nil {
		t.Fatalf("心跳不得把自报UID/能力写成资产与就绪事实=%#v", state)
	}
}

// The mTLS-authenticated stream plus the WorkerWelcome nonce challenge is the
// whole trust base: a wrong nonce is rejected without touching node facts,
// while a correct nonce persists the self-reported identity and readiness
// booleans verbatim (no qualification approval lookup remains).
func TestQualificationVerifiesNonceBeforePersistingSelfReport(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	welcome, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	nonce := welcome.GetWelcome().QualificationNonce
	if nonce == "" {
		t.Fatal("welcome 缺少资格 nonce")
	}
	// Wrong nonce: rejected, node facts untouched.
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Qualification{Qualification: &platformv1.WorkerQualification{Nonce: "wrong-" + nonce, ClusterNodeUid: "uid-x", Os: "linux", Arch: "amd64", Build: true}}}); err != nil {
		t.Fatal(err)
	}
	rejection, err := stream.Receive()
	if err != nil || rejection.GetRejection() == nil || rejection.GetRejection().Code != "QUALIFICATION_REJECTED" {
		t.Fatalf("错误nonce必须被拒绝=%#v,%v", rejection, err)
	}
	var state struct {
		BuildReady bool
		ClusterUID string
	}
	if err := env.db.Table("clusters").Where("id='301'").Take(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state.BuildReady || state.ClusterUID != "" {
		t.Fatalf("被拒绝的自报不得写库=%#v", state)
	}
	// Missing identity facts: rejected as well.
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Qualification{Qualification: &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: "uid-x", Os: "", Arch: "amd64"}}}); err != nil {
		t.Fatal(err)
	}
	if rejection, err = stream.Receive(); err != nil || rejection.GetRejection() == nil {
		t.Fatalf("缺失身份事实必须被拒绝=%#v,%v", rejection, err)
	}
	// Correct nonce: self-report is persisted verbatim and acknowledged.
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Qualification{Qualification: &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: "node-uid-301", Os: "linux", Arch: "amd64", Build: true, Runtime: true, Ingress: false, Metrics: true}}}); err != nil {
		t.Fatal(err)
	}
	ack, err := stream.Receive()
	if err != nil || ack.GetAck() == nil || ack.GetAck().Channel != "qualification" || ack.GetAck().State != "VERIFIED" {
		t.Fatalf("正确nonce应确认资格=%#v,%v", ack, err)
	}
	if err := env.db.Table("clusters").Where("id='301'").Take(&state).Error; err != nil {
		t.Fatal(err)
	}
	if !state.BuildReady || state.ClusterUID != "node-uid-301" {
		t.Fatalf("自报能力未按nonce校验后入库=%#v", state)
	}
	var readiness struct {
		RuntimeReady    bool
		IngressReady    bool
		MetricsReady    bool
		ReadinessReason string
	}
	if err := env.db.Table("clusters").Where("id='301'").Take(&readiness).Error; err != nil {
		t.Fatal(err)
	}
	if !readiness.RuntimeReady || readiness.IngressReady || !readiness.MetricsReady || readiness.ReadinessReason == "" {
		t.Fatalf("就绪布尔未逐字入库=%#v", readiness)
	}
}
func TestRevocationClosesExistingBidiAndRejectsFurtherMessages(t *testing.T) {
	env := setupTLS(t, nil)
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	if err := env.enroll.RevokeCertificate(context.Background(), env.principal, env.identity.Serial); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); err == nil {
		t.Fatal("撤销未关闭流")
	}
	next, cancelNext := openStream(t, env, "301", "worker-1")
	defer cancelNext()
	if _, err := next.Receive(); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("撤销证书重新连接=%v", err)
	}
}

type fakeBuild struct {
	mu       sync.Mutex
	dispatch build.Dispatch
	sent     bool
	events   map[int64]build.Event
	logs     map[int64]string
}

func (f *fakeBuild) Claim(context.Context, build.WorkerIdentity) (build.Dispatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sent {
		return build.Dispatch{}, build.ErrNoCapacity
	}
	f.sent = true
	return f.dispatch, nil
}
func (f *fakeBuild) PendingDispatch(context.Context, build.WorkerIdentity, int) ([]build.Dispatch, error) {
	return nil, nil
}
func (f *fakeBuild) ApplyEvent(_ context.Context, _ build.WorkerIdentity, value build.Event) (build.Ack, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.events == nil {
		f.events = map[int64]build.Event{}
	}
	old, duplicate := f.events[value.Seq]
	if duplicate && old != value {
		return build.Ack{}, workerprotocol.ErrProtocol
	}
	f.events[value.Seq] = value
	return build.Ack{Seq: value.Seq, Duplicate: duplicate, State: "RUNNING"}, nil
}
func (f *fakeBuild) ApplyLog(_ context.Context, _ build.WorkerIdentity, value build.LogInput) (build.Ack, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.logs == nil {
		f.logs = map[int64]string{}
	}
	old, duplicate := f.logs[value.Seq]
	if duplicate && old != string(value.Content) {
		return build.Ack{}, workerprotocol.ErrProtocol
	}
	f.logs[value.Seq] = string(value.Content)
	return build.Ack{Seq: value.Seq, Duplicate: duplicate}, nil
}
func TestBuildLogAcknowledgesIdenticalRetransmissionAndRejectsConflictingPayload(t *testing.T) {
	backend := &fakeBuild{sent: true}
	env := setupTLS(t, func(config *Config) { config.Builds = backend })
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	for index, content := range []string{"first", "first", "changed"} {
		if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_BuildLog{BuildLog: &platformv1.WorkerBuildLog{AttemptId: "attempt", Seq: 1, Content: []byte(content)}}}); err != nil {
			t.Fatal(err)
		}
		message, err := stream.Receive()
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 && (message.GetAck() == nil || message.GetAck().Duplicate) {
			t.Fatal(message)
		}
		if index == 1 && (message.GetAck() == nil || !message.GetAck().Duplicate) {
			t.Fatal(message)
		}
		if index == 2 && message.GetRejection() == nil {
			t.Fatal("冲突内容未拒绝")
		}
	}
}

type countingPeerVerifier struct {
	PeerVerifier
	mu    sync.Mutex
	calls int
}

func (v *countingPeerVerifier) VerifyPeer(ctx context.Context, certificate *x509.Certificate) (enrollment.Identity, error) {
	v.mu.Lock()
	v.calls++
	v.mu.Unlock()
	return v.PeerVerifier.VerifyPeer(ctx, certificate)
}

func (v *countingPeerVerifier) callCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls
}

// check() must cache the VerifyPeer + presence-row verification for the
// short peerCheckTTL so per-frame checks stop issuing 3 PostgreSQL queries
// per frame, and must re-verify once the TTL lapses.
func TestCheckCachesPeerVerificationWithinTTL(t *testing.T) {
	env := setupTLS(t, nil)
	counter := &countingPeerVerifier{PeerVerifier: env.enroll}
	env.gateway.config.Peers = counter
	workerCert, err := x509.ParseCertificate(env.tlsConfig.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := env.db.Exec("UPDATE clusters SET connection_epoch = 7, connection_owner = 'conn_cache' WHERE id = 301").Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{ctx: ctx, identity: env.identity, certificate: workerCert, epoch: 7, owner: "conn_cache"}
	for i := 0; i < 10; i++ {
		if err := env.gateway.check(ctx, s); err != nil {
			t.Fatalf("check %d: %v", i, err)
		}
	}
	if calls := counter.callCount(); calls != 1 {
		t.Fatalf("TTL 内重复 check 应命中缓存，VerifyPeer=%d", calls)
	}
	s.checkMu.Lock()
	s.checkedAt = time.Now().Add(-2 * peerCheckTTL)
	s.checkMu.Unlock()
	if err := env.gateway.check(ctx, s); err != nil {
		t.Fatalf("过期后 check: %v", err)
	}
	if calls := counter.callCount(); calls != 2 {
		t.Fatalf("TTL 过期后必须重新校验，VerifyPeer=%d", calls)
	}
}

// A bursty web terminal must never cancel the worker mTLS stream: a full
// queue drops the exec command with ErrSpoolFull and leaves the session
// running, while a drained queue delivers it normally.
func TestSendExecCommandFullQueueDropsWithoutCancelingStream(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{ctx: ctx, identity: enrollment.Identity{ClusterID: "301"}, queue: make(chan *platformv1.ControlEnvelope, 1)}
	s.queue <- &platformv1.ControlEnvelope{}
	gateway := &Gateway{config: Config{QueueSize: 1}, sessions: map[string]*session{"301": s}}
	command := &platformv1.WorkerExecCommand{SessionId: "term_1", Kind: "STDIN"}
	if err := gateway.SendExecCommand(context.Background(), "301", command); !errors.Is(err, workerprotocol.ErrSpoolFull) {
		t.Fatalf("队满应返回 ErrSpoolFull=%v", err)
	}
	if s.ctx.Err() != nil {
		t.Fatal("队满不得取消 worker 会话流")
	}
	select {
	case <-s.queue:
	default:
		t.Fatal("预置消息丢失")
	}
	if err := gateway.SendExecCommand(context.Background(), "301", command); err != nil {
		t.Fatalf("空闲队列应接受命令=%v", err)
	}
	select {
	case message := <-s.queue:
		if message.GetExecCommand() != command {
			t.Fatal("命令未入队")
		}
	default:
		t.Fatal("命令未入队")
	}
	if s.ctx.Err() != nil {
		t.Fatal("正常投递不得取消 worker 会话流")
	}
}

// OnDisconnect fires exactly when the node's only live stream is removed;
// the terminal broker uses it to end browser sessions bound to the node.
func TestOnDisconnectFiresWhenWorkerStreamDrops(t *testing.T) {
	fired := make(chan string, 4)
	env := setupTLS(t, func(config *Config) {
		config.OnDisconnect = func(clusterID string) { fired <- clusterID }
	})
	stream, cancel := openStream(t, env, "301", "worker-1")
	defer cancel()
	if _, err := stream.Receive(); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case clusterID := <-fired:
		if clusterID != "301" {
			t.Fatalf("OnDisconnect 集群=%s", clusterID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker 断开后 OnDisconnect 未触发")
	}
	// OnDisconnect fires immediately upon removing the session (before the
	// post-disconnect closePresence DB update completes), so poll briefly for
	// ConnectedAt to clear.
	deadline := time.Now().Add(3 * time.Second)
	for {
		var state struct{ ConnectedAt *time.Time }
		err := env.db.Table("clusters").Where("id='301'").Take(&state).Error
		if err == nil && state.ConnectedAt == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("断开后在线事实未清理: %+v %v", state, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestClusterMachinesFollowHeartbeatSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{ctx: ctx, identity: enrollment.Identity{ClusterID: "worker-node"}}
	gateway := &Gateway{sessions: map[string]*session{"worker-node": s}}
	if report, _ := gateway.ClusterMachines("worker-node"); report != nil {
		t.Fatal("尚无上报时返回了集群清单")
	}
	report := &platformv1.ClusterMachinesReport{Machines: []*platformv1.ClusterMachine{{Uid: "host-uid", Name: "host-a", Ready: true}}}
	gateway.storeClusterMachines(s, "host-uid", report)
	view, expires := gateway.ClusterMachines("worker-node")
	if view.GetMachines()[0].GetName() != "host-a" || expires.IsZero() {
		t.Fatalf("未返回工作节点上报的清单：%+v", view)
	}
	view.Machines[0].Name = "corrupt"
	if again, _ := gateway.ClusterMachines("worker-node"); again.GetMachines()[0].GetName() != "host-a" {
		t.Fatal("读取结果可以修改存储的快照")
	}
	cancel()
	if report, _ := gateway.ClusterMachines("worker-node"); report != nil {
		t.Fatal("断开的连接仍暴露机器清单")
	}
}

func TestClusterMachinesAcceptsClusterScopedWorkerAndRejectsEmpty(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{ctx: ctx, identity: enrollment.Identity{ClusterID: "cluster-node", WorkerID: "custom-cluster-worker"}}
	gateway := &Gateway{sessions: map[string]*session{"cluster-node": s}}

	// 集群级单 worker 使用 kube-system UID 作为节点身份，与任何具体物理机 UID 均不同，仍应正常存储。
	report := &platformv1.ClusterMachinesReport{
		Machines: []*platformv1.ClusterMachine{{
			Uid:       "physical-node-uid-1",
			Name:      "node-1",
			Ready:     true,
			CpuMillis: 2000,
			MemoryMib: 3724,
		}},
	}
	gateway.storeClusterMachines(s, "kube-system-uid-xyz", report)
	view, expires := gateway.ClusterMachines("cluster-node")
	if view == nil || len(view.GetMachines()) != 1 || view.GetMachines()[0].GetName() != "node-1" || expires.IsZero() {
		t.Fatalf("集群级单 worker 上报机器清单未生效：%+v", view)
	}

	// 空且未截断的上报应被拒绝，不会作为有效清单存储。
	gateway.storeClusterMachines(s, "kube-system-uid-xyz", &platformv1.ClusterMachinesReport{})
	afterEmpty, _ := gateway.ClusterMachines("cluster-node")
	if afterEmpty != nil {
		t.Fatalf("空上报不应被存储为有效清单：%+v", afterEmpty)
	}
}

func TestSystemComponentsAndLogsOverSession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{
		ctx:      ctx,
		identity: enrollment.Identity{ClusterID: "cluster-node", WorkerID: "cluster-default"},
		queue:    make(chan *platformv1.ControlEnvelope, 4),
	}
	gateway := &Gateway{sessions: map[string]*session{"cluster-node": s}}

	// 非白名单命名空间的系统组件上报必须被拒绝。
	gateway.storeSystemComponents(s, "kube-system-uid", &platformv1.SystemComponentsReport{
		Components: []*platformv1.SystemComponent{{Namespace: "prod-main", Name: "evil", PodName: "evil-1"}},
	})
	if got, _ := gateway.SystemComponents("cluster-node"); got != nil {
		t.Fatalf("非白名单命名空间不应被存储：%+v", got)
	}

	// 非法 workload_kind、越界副本数、负数负载与非法采样时间均须被拒绝。
	neg := int64(-1)
	overReplicas := int32(10001)
	negReplicas := int32(-1)
	badCases := []*platformv1.SystemComponent{
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", WorkloadKind: "Pod"},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", WorkloadName: "INVALID_NAME"},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", ReadyReplicas: &negReplicas},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", DesiredReplicas: &overReplicas},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", CpuUsageMilli: &neg},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", MemoryWorkingSetBytes: &neg},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", NetworkRxBytesPerSec: &neg},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", NetworkTxBytesPerSec: &neg},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", DiskReadBytesPerSec: &neg},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", DiskWriteBytesPerSec: &neg},
		{Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1", MetricsCollectedAt: "not-a-timestamp"},
	}
	for i, bad := range badCases {
		gateway.storeSystemComponents(s, "kube-system-uid", &platformv1.SystemComponentsReport{Components: []*platformv1.SystemComponent{bad}})
		if got, _ := gateway.SystemComponents("cluster-node"); got != nil {
			t.Fatalf("case %d: invalid system component should be rejected: %+v", i, bad)
		}
	}

	// 合法白名单组件（含新老字段组合）应成功存储且读取返回副本。
	ready2, desired2 := int32(2), int32(2)
	cpu, mem, rx := int64(25), int64(64<<20), int64(0)
	gateway.storeSystemComponents(s, "kube-system-uid", &platformv1.SystemComponentsReport{
		Components: []*platformv1.SystemComponent{
			{
				Uid: "u1", Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-1",
				Container: "server", Phase: "Running", Ready: true,
				WorkloadKind: "Deployment", WorkloadName: "yumme-server",
				ReadyReplicas: &ready2, DesiredReplicas: &desired2,
				CpuUsageMilli: &cpu, MemoryWorkingSetBytes: &mem, NetworkRxBytesPerSec: &rx,
				MetricsCollectedAt: time.Now().UTC().Format(time.RFC3339),
			},
			// Legacy worker without fields 12..22 remains accepted.
			{Uid: "u2", Namespace: "kube-system", Name: "traefik", PodName: "traefik-1", Container: "traefik", Phase: "Running", Ready: true},
		},
	})
	got, observed := gateway.SystemComponents("cluster-node")
	if got == nil || len(got.Components) != 2 || observed.IsZero() {
		t.Fatalf("系统组件快照未存储：%+v", got)
	}
	if got.Components[0].GetReadyReplicas() != 2 || got.Components[0].GetCpuUsageMilli() != 25 || got.Components[0].NetworkRxBytesPerSec == nil || *got.Components[0].NetworkRxBytesPerSec != 0 || got.Components[0].DiskReadBytesPerSec != nil {
		t.Fatalf("系统组件新字段丢失或错误：%+v", got.Components[0])
	}
	got.Components[0].Name = "corrupt"
	if again, _ := gateway.SystemComponents("cluster-node"); again.Components[0].Name != "yumme-server" {
		t.Fatal("系统组件快照读取未返回副本")
	}

	// 验证按需日志请求/回传闭环。
	done := make(chan struct{})
	go func() {
		defer close(done)
		env := <-s.queue
		req := env.GetSystemLogRequest()
		if req == nil || req.Namespace != "yumme-system" || req.PodName != "yumme-server-1" {
			t.Errorf("收到异常日志请求：%+v", env)
			return
		}
		if err := gateway.receiveSystemLogResponse(s, &platformv1.WorkerSystemLogResponse{
			RequestId: req.RequestId,
			Content:   []byte("hello system log\n"),
		}); err != nil {
			t.Errorf("回传日志失败：%v", err)
		}
	}()
	logResp, err := gateway.ReadSystemComponentLogs(ctx, "cluster-node", &platformv1.WorkerSystemLogRequest{
		Namespace: "yumme-system", PodName: "yumme-server-1", Container: "server", TailLines: 50,
	})
	if err != nil || string(logResp.GetContent()) != "hello system log\n" {
		t.Fatalf("系统日志回环异常：resp=%+v err=%v", logResp, err)
	}
	<-done

	// 过期或严重正偏移负载指标在读取时被清空，但保留工作负载与 Pod 身份。
	staleCPU := int64(30)
	gateway.storeSystemComponents(s, "kube-system-uid", &platformv1.SystemComponentsReport{
		Components: []*platformv1.SystemComponent{
			{
				Uid: "u-stale", Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-stale",
				Container: "server", Phase: "Running", Ready: true,
				WorkloadKind: "Deployment", WorkloadName: "yumme-server",
				CpuUsageMilli:      &staleCPU,
				MetricsCollectedAt: time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339),
			},
			{
				Uid: "u-skew", Namespace: "yumme-system", Name: "yumme-worker", PodName: "yumme-worker-skew",
				Container: "worker", Phase: "Running", Ready: true,
				WorkloadKind: "Deployment", WorkloadName: "yumme-worker",
				CpuUsageMilli:      &staleCPU,
				MetricsCollectedAt: time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339),
			},
		},
	})
	pruned, _ := gateway.SystemComponents("cluster-node")
	if pruned == nil || len(pruned.Components) != 2 {
		t.Fatalf("expected 2 components preserved after metric pruning: %+v", pruned)
	}
	for _, c := range pruned.Components {
		if c.CpuUsageMilli != nil || c.MetricsCollectedAt != "" || c.WorkloadName == "" {
			t.Fatalf("expected stale/future-skew metric cleared on local gateway read: %+v", c)
		}
	}

	// A valid 64-char workload name reported alongside a healthy component stores the full batch.
	longWorkload := "a" + "1234567890" + "1234567890" + "1234567890" + "1234567890" + "1234567890" + "1234567890" + "bcd"
	if len(longWorkload) != 64 {
		t.Fatalf("expected 64-char workload name, got %d", len(longWorkload))
	}
	gateway.storeSystemComponents(s, "kube-system-uid", &platformv1.SystemComponentsReport{
		Components: []*platformv1.SystemComponent{
			{
				Uid: "u-long", Namespace: "yumme-system", Name: "long-comp", PodName: "long-comp-1",
				Container: "c", Phase: "Running", Ready: true,
				WorkloadKind: "Deployment", WorkloadName: longWorkload,
			},
			{
				Uid: "u-healthy", Namespace: "yumme-system", Name: "yumme-server", PodName: "yumme-server-ok",
				Container: "server", Phase: "Running", Ready: true,
				WorkloadKind: "Deployment", WorkloadName: "yumme-server",
			},
		},
	})
	batch, _ := gateway.SystemComponents("cluster-node")
	if batch == nil || len(batch.Components) != 2 {
		t.Fatalf("expected full batch with 64-char workload name stored, got %+v", batch)
	}
	if batch.Components[0].Uid != "u-long" || batch.Components[0].WorkloadName != longWorkload {
		t.Fatalf("expected long-named component uid and full 64-char workload name preserved, got %+v", batch.Components[0])
	}
	if batch.Components[1].Uid != "u-healthy" || batch.Components[1].WorkloadName != "yumme-server" {
		t.Fatalf("expected healthy component uid and workload name preserved, got %+v", batch.Components[1])
	}

	// 断开后不再返回旧快照。
	cancel()
	if stale, _ := gateway.SystemComponents("cluster-node"); stale != nil {
		t.Fatal("断开后仍返回旧系统组件快照")
	}
}
