// Cross-replica relay integration tests: two real Gateway replicas sharing
// one PostgreSQL database and one Redis, a worker mTLS stream connected to
// replica A, and every management/terminal operation exercised against
// replica B. Node IDs, session IDs, and server IDs carry a run-unique tag so
// parallel test runs sharing one Redis never collide.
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
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	goredis "github.com/redis/go-redis/v9"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/infra/store/model"
	"github.com/yumme-dev/yumme/internal/infra/testkit"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"gorm.io/gorm"
)

type relayGatewayEnv struct {
	tlsEnvironment
	outputs    chan *platformv1.WorkerExecOutput
	disconnect chan string
}

type relayPair struct {
	db          *gorm.DB
	redisClient *goredis.Client
	clusterID   string
	clusterUID  string
	a, b        relayGatewayEnv
}

// newRelayRedis returns a pinged Redis client when TEST_REDIS_ADDR is set so
// the cross-replica suite stays skipped in pure unit test runs.
func newRelayRedis(t *testing.T) *goredis.Client {
	t.Helper()
	address := os.Getenv("TEST_REDIS_ADDR")
	if address == "" {
		t.Skip("未设置 TEST_REDIS_ADDR")
	}
	client := goredis.NewClient(&goredis.Options{Addr: address})
	t.Cleanup(func() { _ = client.Close() })
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelPing()
	if err := client.Ping(pingCtx).Err(); err != nil {
		t.Fatalf("TEST_REDIS_ADDR 不可用: %v", err)
	}
	return client
}

func setupRelayPair(t *testing.T) *relayPair {
	t.Helper()
	redisClient := newRelayRedis(t)
	db := testkit.OpenDatabase(t)
	tag := strconv.FormatInt(time.Now().UnixNano(), 10)
	pair := &relayPair{db: db, redisClient: redisClient, clusterID: tag, clusterUID: "relay-uid-" + tag}
	if err := db.Create(&model.User{ID: "101", Username: "root", PasswordHash: "hash", InstanceAdmin: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO clusters(id,name,worker_id) VALUES(?, '中继集群', 'worker-1')`, pair.clusterID).Error; err != nil {
		t.Fatal(err)
	}

	// Shared enrollment CA plus one server certificate reused by both
	// replicas; the worker certificate is issued once and accepted by both
	// gateways because they share the same enrollment service and database.
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	caTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "relay-test-ca"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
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

	access, err := authorization.NewAccess(db)
	if err != nil {
		t.Fatal(err)
	}
	var gatewayA, gatewayB *Gateway
	enroll, err := enrollment.NewService(db, access, enrollment.Config{CACertificatePath: caPath, CAPrivateKeyPath: keyPath, OnRevoke: func(identity enrollment.Identity) {
		if gatewayA != nil {
			gatewayA.Revoke(identity.ClusterID, identity.Serial)
		}
	}})
	if err != nil {
		t.Fatal(err)
	}
	principal := authorization.Principal{UserID: "101", AuthVersion: 1}
	registration, err := enroll.CreateClusterRegistration(context.Background(), principal, pair.clusterID)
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

	pair.a = relayGatewayEnv{tlsEnvironment: tlsEnvironment{db: db, enroll: enroll, principal: principal, identity: issued.Identity}, outputs: make(chan *platformv1.WorkerExecOutput, 64), disconnect: make(chan string, 8)}
	pair.b = relayGatewayEnv{tlsEnvironment: tlsEnvironment{db: db, enroll: enroll, principal: principal, identity: issued.Identity}, outputs: make(chan *platformv1.WorkerExecOutput, 64), disconnect: make(chan string, 8)}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)

	buildGateway := func(serverID string, outputs chan *platformv1.WorkerExecOutput, disconnect chan string, gateway **Gateway) *Gateway {
		config := Config{
			DB:               db,
			Peers:            enroll,
			ServerID:         serverID,
			Redis:            redisClient,
			ScheduleInterval: 50 * time.Millisecond,
			OnExecOutput:     func(out *platformv1.WorkerExecOutput) error { outputs <- out; return nil },
			OnDisconnect:     func(clusterID string) { disconnect <- clusterID },
		}
		value, err := New(config)
		if err != nil {
			t.Fatal(err)
		}
		*gateway = value
		return value
	}
	gatewayA = buildGateway("relay-a-"+tag, pair.a.outputs, pair.a.disconnect, &gatewayA)
	gatewayB = buildGateway("relay-b-"+tag, pair.b.outputs, pair.b.disconnect, &gatewayB)
	pair.a.gateway, pair.b.gateway = gatewayA, gatewayB
	// Cleanup runs last-registered-first: drain relay goroutines while the
	// streams are being torn down, then the servers, then Redis.
	t.Cleanup(func() {
		gatewayB.Close()
		gatewayB.Wait()
		gatewayA.Close()
		gatewayA.Wait()
	})
	startServer := func(gateway *Gateway) *httptest.Server {
		path, handler := gateway.Handler()
		mux := http.NewServeMux()
		mux.Handle(path, handler)
		server := httptest.NewUnstartedServer(mux)
		server.EnableHTTP2 = true
		server.TLS = &tls.Config{Certificates: []tls.Certificate{serverCertificate}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, MinVersion: tls.VersionTLS12}
		server.StartTLS()
		t.Cleanup(server.Close)
		return server
	}
	serverA := startServer(gatewayA)
	serverB := startServer(gatewayB)
	pair.a.url, pair.b.url = serverA.URL, serverB.URL
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{workerCertificate}, MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport}
	pair.a.client, pair.b.client = client, client
	return pair
}

// serveRelayWorker answers control-plane requests on the worker stream of
// the relay integration test: machine build configuration, system component
// logs, and container web-terminal exec commands.
func serveRelayWorker(stream *connect.BidiStreamForClient[platformv1.WorkerEnvelope, platformv1.ControlEnvelope]) {
	for {
		message, err := stream.Receive()
		if err != nil {
			return
		}
		switch payload := message.Payload.(type) {
		case *platformv1.ControlEnvelope_MachineBuildConfigRequest:
			request := payload.MachineBuildConfigRequest
			_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_MachineBuildConfigResponse{MachineBuildConfigResponse: &platformv1.WorkerMachineBuildConfigResponse{
				RequestId: request.GetRequestId(),
				Machine:   &platformv1.ClusterMachine{Uid: "uid-node-1", Name: "node-1", Ready: true, BuildRole: request.GetBuildRole(), EffectiveBuildConcurrency: request.GetManualConcurrency()},
			}}})
		case *platformv1.ControlEnvelope_SystemLogRequest:
			request := payload.SystemLogRequest
			_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_SystemLogResponse{SystemLogResponse: &platformv1.WorkerSystemLogResponse{RequestId: request.GetRequestId(), Content: []byte("relay-log-line\n")}}})
		case *platformv1.ControlEnvelope_RuntimeLogRequest:
			request := payload.RuntimeLogRequest
			_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimeLogResponse{RuntimeLogResponse: &platformv1.WorkerRuntimeLogResponse{
				RequestId: request.GetRequestId(),
				Content:   []byte("2026-12-25T12:00:00Z relay-app-log\n"),
				PodName:   "app-default-0",
				PodUid:    "uid-relay-0",
				Container: "app",
				ReleaseId: "rel-relay",
				Pods: []*platformv1.RuntimePodInfo{
					{Name: "app-default-0", Uid: "uid-relay-0", Phase: "Running", Ready: true, Container: "app", ReleaseId: "rel-relay"},
				},
			}}})
		case *platformv1.ControlEnvelope_RuntimePodsRequest:
			request := payload.RuntimePodsRequest
			_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodsResponse{RuntimePodsResponse: &platformv1.WorkerRuntimePodsResponse{
				RequestId: request.GetRequestId(),
				Pods: []*platformv1.RuntimePodInfo{
					{Name: "app-default-0", Uid: "uid-relay-0", Phase: "Running", Ready: true, Container: "app", ReleaseId: "rel-relay"},
				},
			}}})
		case *platformv1.ControlEnvelope_RuntimePodEventsRequest:
			request := payload.RuntimePodEventsRequest
			_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodEventsResponse{RuntimePodEventsResponse: &platformv1.WorkerRuntimePodEventsResponse{
				RequestId: request.GetRequestId(),
				PodName:   request.GetPodName(),
				PodUid:    "uid-relay-0",
				Events: []*platformv1.RuntimePodEventInfo{
					{Type: "Normal", Reason: "Scheduled", Message: "Assigned to node-1", Count: 1, SourceComponent: "default-scheduler"},
				},
			}}})
		case *platformv1.ControlEnvelope_RuntimePodRestartRequest:
			request := payload.RuntimePodRestartRequest
			_ = stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_RuntimePodRestartResponse{RuntimePodRestartResponse: &platformv1.WorkerRuntimePodRestartResponse{
				RequestId: request.GetRequestId(),
				PodName:   request.GetPodName(),
				PodUid:    request.GetPodUid(),
			}}})
		case *platformv1.ControlEnvelope_ExecCommand:
			command := payload.ExecCommand
			switch command.GetKind() {
			case "OPEN":
				_ = stream.Send(relayExecOutput(command.GetSessionId(), "OPENED", nil, 0))
			case "STDIN":
				if string(command.GetStdin()) == "bye" {
					_ = stream.Send(relayExecOutput(command.GetSessionId(), "EXIT", nil, 0))
				} else {
					_ = stream.Send(relayExecOutput(command.GetSessionId(), "STDOUT", command.GetStdin(), 0))
				}
			case "CLOSE":
				// The browser replica tears its listener down on CLOSE; the
				// EXIT frame need not round-trip after that.
			}
		}
	}
}

func relayExecOutput(sessionID, kind string, data []byte, exitCode int32) *platformv1.WorkerEnvelope {
	return &platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_ExecOutput{ExecOutput: &platformv1.WorkerExecOutput{SessionId: sessionID, Kind: kind, Data: data, ExitCode: exitCode}}}
}

func waitRelayExecOutput(t *testing.T, ch <-chan *platformv1.WorkerExecOutput, kind string) *platformv1.WorkerExecOutput {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case out := <-ch:
			if out.GetKind() == kind {
				return out
			}
		case <-deadline:
			t.Fatalf("等待终端输出 kind=%s 超时", kind)
		}
	}
}

func waitRelayDisconnect(t *testing.T, ch <-chan string, clusterID string) {
	t.Helper()
	select {
	case value := <-ch:
		if value != clusterID {
			t.Fatalf("OnDisconnect 集群=%s 期望=%s", value, clusterID)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("OnDisconnect 未触发")
	}
}

// TestRelayCrossReplicaSnapshotsRPCExecAndRevoke drives every relay surface
// against a second replica while the worker stream lives on the first.
func TestRelayCrossReplicaSnapshotsRPCExecAndRevoke(t *testing.T) {
	pair := setupRelayPair(t)
	stream, cancelStream := openStream(t, pair.a.tlsEnvironment, pair.clusterID, "worker-1")
	defer cancelStream()
	welcome, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	nonce := welcome.GetWelcome().QualificationNonce
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Qualification{Qualification: &platformv1.WorkerQualification{Nonce: nonce, ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64", Build: true}}}); err != nil {
		t.Fatal(err)
	}
	if ack, err := stream.Receive(); err != nil || ack.GetAck().GetState() != "VERIFIED" {
		t.Fatalf("资格确认=%#v %v", ack, err)
	}
	relayReady, relayDesired := int32(1), int32(1)
	relayCPU, relayMem, relayRx := int64(18), int64(32<<20), int64(128)
	if err := stream.Send(&platformv1.WorkerEnvelope{Payload: &platformv1.WorkerEnvelope_Heartbeat{Heartbeat: &platformv1.WorkerHeartbeat{ClusterNodeUid: pair.clusterUID, Os: "linux", Arch: "amd64",
		ClusterMachines: &platformv1.ClusterMachinesReport{Machines: []*platformv1.ClusterMachine{{Uid: "uid-node-1", Name: "node-1", Ready: true, CpuMillis: 4000, MemoryMib: 8000}}},
		SystemComponents: &platformv1.SystemComponentsReport{Components: []*platformv1.SystemComponent{{
			Uid: "u1", Namespace: "kube-system", Name: "traefik", PodName: "traefik-1", Container: "traefik",
			Image: "traefik:v3", Phase: "Running", NodeName: "node-1", StartedAt: "2024-01-01T00:00:00Z",
			WorkloadKind: "Deployment", WorkloadName: "traefik",
			ReadyReplicas: &relayReady, DesiredReplicas: &relayDesired,
			CpuUsageMilli: &relayCPU, MemoryWorkingSetBytes: &relayMem, NetworkRxBytesPerSec: &relayRx,
			MetricsCollectedAt: time.Now().UTC().Format(time.RFC3339),
		}}},
	}}}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool {
		value, _ := pair.a.gateway.ClusterMachines(pair.clusterID)
		return value != nil
	})

	// 1. Heartbeat snapshots reach replica B through Redis.
	waitUntil(t, func() bool {
		value, observed := pair.b.gateway.ClusterMachines(pair.clusterID)
		return value != nil && len(value.GetMachines()) == 1 && value.GetMachines()[0].GetName() == "node-1" && !observed.IsZero()
	})
	waitUntil(t, func() bool {
		value, observed := pair.b.gateway.SystemComponents(pair.clusterID)
		if value == nil || len(value.GetComponents()) != 1 || observed.IsZero() {
			return false
		}
		comp := value.GetComponents()[0]
		return comp.GetPodName() == "traefik-1" &&
			comp.GetWorkloadKind() == "Deployment" &&
			comp.GetReadyReplicas() == 1 &&
			comp.GetDesiredReplicas() == 1 &&
			comp.GetCpuUsageMilli() == 18 &&
			comp.GetMemoryWorkingSetBytes() == 32<<20 &&
			comp.GetNetworkRxBytesPerSec() == 128 &&
			comp.DiskReadBytesPerSec == nil
	})

	// Stale and far-future metrics stored in Redis relay snapshot are pruned on replica B read path,
	// while slight future (+5s) metrics are preserved and the original struct is never mutated.
	staleCPU := int64(42)
	freshFutureTS := time.Now().UTC().Add(5 * time.Second).Format(time.RFC3339)
	farFutureTS := time.Now().UTC().Add(10 * time.Minute).Format(time.RFC3339)
	origReport := &platformv1.SystemComponentsReport{
		Components: []*platformv1.SystemComponent{
			{
				Uid: "u-slight", Namespace: "kube-system", Name: "traefik", PodName: "traefik-slight",
				WorkloadKind: "Deployment", WorkloadName: "traefik",
				CpuUsageMilli:      &staleCPU,
				MetricsCollectedAt: freshFutureTS,
			},
			{
				Uid: "u-far", Namespace: "kube-system", Name: "traefik", PodName: "traefik-far",
				WorkloadKind: "Deployment", WorkloadName: "traefik",
				CpuUsageMilli:      &staleCPU,
				MetricsCollectedAt: farFutureTS,
			},
			{
				Uid: "u-stale", Namespace: "kube-system", Name: "traefik", PodName: "traefik-stale",
				WorkloadKind: "Deployment", WorkloadName: "traefik",
				CpuUsageMilli:      &staleCPU,
				MetricsCollectedAt: time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339),
			},
		},
	}
	pair.a.gateway.relay.storeSnapshot(syscompSnapshotKey(pair.clusterID), origReport, time.Now().UTC())
	waitUntil(t, func() bool {
		value, _ := pair.b.gateway.SystemComponents(pair.clusterID)
		if value == nil || len(value.GetComponents()) != 3 {
			return false
		}
		slight, far, stale := value.GetComponents()[0], value.GetComponents()[1], value.GetComponents()[2]
		return slight.GetPodName() == "traefik-slight" && slight.GetCpuUsageMilli() == 42 && slight.MetricsCollectedAt == freshFutureTS &&
			far.GetPodName() == "traefik-far" && far.CpuUsageMilli == nil && far.MetricsCollectedAt == "" &&
			stale.GetPodName() == "traefik-stale" && stale.CpuUsageMilli == nil && stale.MetricsCollectedAt == ""
	})
	if origReport.Components[1].CpuUsageMilli == nil || origReport.Components[2].CpuUsageMilli == nil {
		t.Fatal("original cached snapshot struct must not be mutated in place")
	}

	// From here on the fake worker answers control-plane requests.
	go serveRelayWorker(stream)

	// 2. Machine build configuration relays through Redis and patches the
	// shared snapshot so replica B reads the post-config state.
	callCtx, cancelCall := context.WithTimeout(context.Background(), 15*time.Second)
	configResponse, err := pair.b.gateway.ConfigureClusterMachineBuild(callCtx, pair.clusterID, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "node-1", BuildRole: "DEDICATED", ConcurrencyMode: "MANUAL", ManualConcurrency: 4})
	cancelCall()
	if err != nil {
		t.Fatal(err)
	}
	if configResponse.GetErrorCode() != "" || configResponse.GetMachine().GetEffectiveBuildConcurrency() != 4 {
		t.Fatalf("跨副本构建配置响应异常=%#v", configResponse)
	}
	waitUntil(t, func() bool {
		value, _ := pair.b.gateway.ClusterMachines(pair.clusterID)
		return value.GetMachines()[0].GetEffectiveBuildConcurrency() == 4
	})

	// 3. System component logs relay through Redis to the worker on A.
	logCtx, cancelLog := context.WithTimeout(context.Background(), 15*time.Second)
	logResponse, err := pair.b.gateway.ReadSystemComponentLogs(logCtx, pair.clusterID, &platformv1.WorkerSystemLogRequest{Namespace: "kube-system", PodName: "traefik-1", Container: "traefik", TailLines: 50})
	cancelLog()
	if err != nil || logResponse.GetErrorCode() != "" || string(logResponse.GetContent()) != "relay-log-line\n" {
		t.Fatalf("跨副本系统日志响应异常=%#v %v", logResponse, err)
	}

	// 3b. On-demand application runtime logs relay through Redis to the worker on A.
	rtLogCtx, cancelRTLog := context.WithTimeout(context.Background(), 15*time.Second)
	rtLogResp, err := pair.b.gateway.ReadRuntimeLogs(rtLogCtx, pair.clusterID, &platformv1.WorkerRuntimeLogRequest{
		Namespace: "yumme-ws-prod", DeploymentName: "app-default",
		WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
		TailLines: 200, Timestamps: true,
	})
	cancelRTLog()
	if err != nil || rtLogResp.GetErrorCode() != "" || string(rtLogResp.GetContent()) != "2026-12-25T12:00:00Z relay-app-log\n" || len(rtLogResp.GetPods()) != 1 {
		t.Fatalf("跨副本应用运行日志响应异常=%#v %v", rtLogResp, err)
	}

	// 3c. On-demand pod listings relay through Redis to the worker on A.
	podsCtx, cancelPods := context.WithTimeout(context.Background(), 15*time.Second)
	podsResp, err := pair.b.gateway.ListRuntimePods(podsCtx, pair.clusterID, &platformv1.WorkerRuntimePodsRequest{
		Namespace: "yumme-ws-prod", DeploymentName: "app-default",
		WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
	})
	cancelPods()
	if err != nil || podsResp.GetErrorCode() != "" || len(podsResp.GetPods()) != 1 || podsResp.GetPods()[0].GetName() != "app-default-0" || podsResp.GetPods()[0].GetUid() != "uid-relay-0" {
		t.Fatalf("跨副本Pod列表响应异常=%#v %v", podsResp, err)
	}

	// 3d. Pod event listings relay through Redis to the worker on A.
	eventsCtx, cancelEvents := context.WithTimeout(context.Background(), 15*time.Second)
	eventsResp, err := pair.b.gateway.ListRuntimePodEvents(eventsCtx, pair.clusterID, &platformv1.WorkerRuntimePodEventsRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
		PodName: "app-default-0", Limit: 50,
	})
	cancelEvents()
	if err != nil || eventsResp.GetErrorCode() != "" || eventsResp.GetPodName() != "app-default-0" || eventsResp.GetPodUid() != "uid-relay-0" || len(eventsResp.GetEvents()) != 1 || eventsResp.GetEvents()[0].GetReason() != "Scheduled" {
		t.Fatalf("跨副本Pod事件响应异常=%#v %v", eventsResp, err)
	}

	// 3e. Single-pod restarts relay through Redis to the worker on A.
	restartCtx, cancelRestart := context.WithTimeout(context.Background(), 15*time.Second)
	restartResp, err := pair.b.gateway.RestartRuntimePod(restartCtx, pair.clusterID, &platformv1.WorkerRuntimePodRestartRequest{
		Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default",
		PodName: "app-default-0", PodUid: "uid-relay-0",
	})
	cancelRestart()
	if err != nil || restartResp.GetErrorCode() != "" || restartResp.GetPodName() != "app-default-0" || restartResp.GetPodUid() != "uid-relay-0" {
		t.Fatalf("跨副本Pod重启响应异常=%#v %v", restartResp, err)
	}

	// 4. The container web terminal round-trips through Redis: OPEN, STDIN
	// echo, and worker EXIT all surface on replica B's OnExecOutput.
	sessionID := "term-" + pair.clusterID
	sendExec := func(command *platformv1.WorkerExecCommand) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := pair.b.gateway.SendExecCommand(ctx, pair.clusterID, command); err != nil {
			t.Fatalf("终端命令 %s 被拒绝: %v", command.GetKind(), err)
		}
	}
	sendExec(&platformv1.WorkerExecCommand{SessionId: sessionID, Kind: "OPEN", WorkspaceId: "ws", ApplicationId: "app", PodName: "app-pod", Container: "main", Command: []string{"sh"}})
	if opened := waitRelayExecOutput(t, pair.b.outputs, "OPENED"); opened.GetSessionId() != sessionID {
		t.Fatalf("OPENED 会话=%s", opened.GetSessionId())
	}
	sendExec(&platformv1.WorkerExecCommand{SessionId: sessionID, Kind: "STDIN", Stdin: []byte("hello")})
	if line := waitRelayExecOutput(t, pair.b.outputs, "STDOUT"); string(line.GetData()) != "hello" {
		t.Fatalf("STDOUT 回显异常=%q", string(line.GetData()))
	}
	sendExec(&platformv1.WorkerExecCommand{SessionId: sessionID, Kind: "STDIN", Stdin: []byte("bye")})
	if exit := waitRelayExecOutput(t, pair.b.outputs, "EXIT"); exit.GetSessionId() != sessionID {
		t.Fatalf("EXIT 会话=%s", exit.GetSessionId())
	}
	sendExec(&platformv1.WorkerExecCommand{SessionId: sessionID, Kind: "CLOSE"})

	// 5. Revoking on replica B disconnects the worker stream on replica A
	// and fires OnDisconnect on both replicas; the shared snapshots
	// disappear immediately instead of idling until the TTL expires.
	pair.b.gateway.Revoke(pair.clusterID, "")
	waitRelayDisconnect(t, pair.a.disconnect, pair.clusterID)
	waitRelayDisconnect(t, pair.b.disconnect, pair.clusterID)
	// The revoked stream must be dead on the worker side; any transport
	// failure is acceptable, only a healthy receive would be wrong.
	revoked := make(chan error, 1)
	go func() {
		_, err := stream.Receive()
		revoked <- err
	}()
	select {
	case err := <-revoked:
		if err == nil {
			t.Fatal("撤销后 worker 流仍存活")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("撤销后 worker 流未关闭")
	}
	waitUntil(t, func() bool {
		value, _ := pair.a.gateway.ClusterMachines(pair.clusterID)
		return value == nil
	})
	waitUntil(t, func() bool {
		value, _ := pair.b.gateway.ClusterMachines(pair.clusterID)
		return value == nil
	})
	waitUntil(t, func() bool {
		value, _ := pair.b.gateway.SystemComponents(pair.clusterID)
		return value == nil
	})
}

// TestRelayRemoteOfflineNodeFailsClosed verifies the Redis relay fails
// closed when no replica owns the requested node's worker stream.
func TestRelayRemoteOfflineNodeFailsClosed(t *testing.T) {
	redisClient := newRelayRedis(t)
	gateway := &Gateway{config: Config{ServerID: "relay-offline-" + strconv.FormatInt(time.Now().UnixNano(), 10), Redis: redisClient, OnExecOutput: func(*platformv1.WorkerExecOutput) error { return nil }}, sessions: make(map[string]*session), closing: make(chan struct{})}
	gateway.relay = newGatewayRelay(gateway)
	t.Cleanup(func() {
		gateway.Close()
		gateway.Wait()
	})
	clusterID := strconv.FormatInt(time.Now().UnixNano(), 10)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := gateway.ConfigureClusterMachineBuild(ctx, clusterID, &platformv1.WorkerMachineBuildConfigRequest{MachineName: "node-1"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("离线节点构建配置应立即失败=%v", err)
	}
	if _, err := gateway.ReadSystemComponentLogs(ctx, clusterID, &platformv1.WorkerSystemLogRequest{Namespace: "kube-system", PodName: "traefik-1"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("离线节点日志拉取应立即失败=%v", err)
	}
	if _, err := gateway.ListRuntimePods(ctx, clusterID, &platformv1.WorkerRuntimePodsRequest{Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("离线节点Pod列表应立即失败=%v", err)
	}
	if _, err := gateway.ListRuntimePodEvents(ctx, clusterID, &platformv1.WorkerRuntimePodEventsRequest{Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default", PodName: "app-pod"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("离线节点Pod事件应立即失败=%v", err)
	}
	if _, err := gateway.RestartRuntimePod(ctx, clusterID, &platformv1.WorkerRuntimePodRestartRequest{Namespace: "yumme-ws-prod", WorkspaceId: "ws", ApplicationId: "app", DeploymentSlot: "default", PodName: "app-pod", PodUid: "uid"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("离线节点Pod重启应立即失败=%v", err)
	}
	if err := gateway.SendExecCommand(ctx, clusterID, &platformv1.WorkerExecCommand{SessionId: "term-offline", Kind: "OPEN"}); !errors.Is(err, workerprotocol.ErrIdentity) {
		t.Fatalf("离线节点终端命令应失败关闭=%v", err)
	}
}

// TestRelayDisabledKeepsInProcessBehavior pins the Config.Redis == nil path:
// no relay state exists and every cross-replica entry point keeps the pure
// in-process semantics.
func TestRelayDisabledKeepsInProcessBehavior(t *testing.T) {
	gateway := &Gateway{config: Config{ServerID: "solo"}, sessions: make(map[string]*session), closing: make(chan struct{})}
	if gateway.relay != nil {
		t.Fatal("未配置 Redis 时不得创建中继")
	}
	if report, observed := gateway.ClusterMachines("404"); report != nil || !observed.IsZero() {
		t.Fatalf("未知节点应返回空清单=%#v", report)
	}
	if report, observed := gateway.SystemComponents("404"); report != nil || !observed.IsZero() {
		t.Fatalf("未知节点应返回空组件快照=%#v", report)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := gateway.ConfigureClusterMachineBuild(ctx, "404", &platformv1.WorkerMachineBuildConfigRequest{MachineName: "node-1"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("未配置 Redis 时离线节点应返回原错误=%v", err)
	}
	if _, err := gateway.ReadSystemComponentLogs(ctx, "404", &platformv1.WorkerSystemLogRequest{Namespace: "kube-system", PodName: "traefik-1"}); err == nil || err.Error() != "worker 尚未在线连接" {
		t.Fatalf("未配置 Redis 时离线节点应返回原错误=%v", err)
	}
	if err := gateway.SendExecCommand(ctx, "404", &platformv1.WorkerExecCommand{SessionId: "term-x", Kind: "OPEN"}); !errors.Is(err, workerprotocol.ErrIdentity) {
		t.Fatalf("未配置 Redis 时离线节点终端命令=%v", err)
	}
	gateway.Revoke("404", "")
}
