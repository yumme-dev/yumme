package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/infra/kubetunnel"
	"github.com/yumme-dev/yumme/internal/infra/workerexec"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/tunnelproto"
	"github.com/yumme-dev/yumme/internal/transport/workerclient"
	"github.com/yumme-dev/yumme/internal/transport/workergateway"
)

type w2cRedisWriteHook struct {
	mu     sync.Mutex
	writes map[string][]string
}

func (h *w2cRedisWriteHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *w2cRedisWriteHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *w2cRedisWriteHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		args := cmd.Args()
		if err == nil && len(args) >= 5 && cmd.Name() == "eval" && strings.Contains(fmt.Sprint(args[1]), "XADD") {
			key := fmt.Sprint(args[3])
			if strings.HasPrefix(key, "yumme:tunnel:c2w:") || strings.HasPrefix(key, "yumme:tunnel:w2c:") {
				h.mu.Lock()
				h.writes[key] = append(h.writes[key], fmt.Sprint(args[5:]))
				h.mu.Unlock()
			}
		}
		return err
	}
}

type w2cNoopExecutor struct{}

func (w2cNoopExecutor) Build(context.Context, *platformv1.WorkerBuildCommand, bool, workerexec.Emitter) error {
	return nil
}
func (w2cNoopExecutor) Deploy(context.Context, *platformv1.WorkerDeploymentCommand, bool, workerexec.Emitter) error {
	return nil
}

type w2cTunnelEcho struct {
	mu     sync.Mutex
	codecs map[string]*tunnelproto.Codec
}

func (h *w2cTunnelEcho) Handle(_ context.Context, cmd *platformv1.WorkerTunnelCommand, emit kubetunnel.EmitFunc) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch cmd.Kind {
	case "OPEN":
		c, err := tunnelproto.NewPlainCodec(cmd.SessionId)
		if err != nil {
			return err
		}
		h.codecs[cmd.SessionId] = c
		return emit(&platformv1.WorkerTunnelOutput{SessionId: cmd.SessionId, Kind: "OPENED"})
	case "FRAME":
		c := h.codecs[cmd.SessionId]
		f, err := c.Decode(cmd.Frame)
		if err != nil {
			return err
		}
		encoded, err := c.Encode(&tunnelproto.Frame{Type: f.Type, StreamID: f.StreamID, Direction: tunnelproto.DirectionWorkerToClient, Payload: f.Payload})
		if err != nil {
			return err
		}
		return emit(&platformv1.WorkerTunnelOutput{SessionId: cmd.SessionId, Kind: "FRAME", Frame: encoded})
	case "CLOSE":
		delete(h.codecs, cmd.SessionId)
		return emit(&platformv1.WorkerTunnelOutput{SessionId: cmd.SessionId, Kind: "CLOSED"})
	}
	return nil
}
func (h *w2cTunnelEcho) CloseAll() { h.mu.Lock(); clear(h.codecs); h.mu.Unlock() }
func w2cWait(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}
func TestTunnelTwoReplicaWorkerClientEndToEnd(t *testing.T) {
	b := openV040Bootstrap(t, true, nil)
	hook := &w2cRedisWriteHook{writes: make(map[string][]string)}
	b.product.ownedRedis.AddHook(hook)
	cluster := seedExecutionFixture(t, b.fixture(), true)
	insertRuntimeStatePlacement(t, b.fixture(), cluster)
	ctx := context.Background()
	box, err := security.NewSecretBox(b.masterKey)
	if err != nil {
		t.Fatal(err)
	}
	gateway, err := workergateway.New(workergateway.Config{DB: b.product.DB, Peers: b.product.Enrollment, ServerID: "w2c-remote", Redis: b.product.ownedRedis, ScheduleInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	gateway.SetTunnelKeyProtector(workergateway.SecretBoxKeyProtector(box))
	defer func() { gateway.Close(); gateway.Wait() }()
	tlsServer, err := b.product.WorkerTLSConfig()
	if err != nil {
		t.Fatal(err)
	}
	path, handler := gateway.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	server := httptest.NewUnstartedServer(mux)
	server.EnableHTTP2 = true
	server.TLS = tlsServer
	server.StartTLS()
	defer server.Close()
	registration, err := b.product.Enrollment.CreateClusterRegistration(ctx, b.admin, cluster)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "wiring-worker"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := b.product.Enrollment.Register(ctx, enrollment.RegisterInput{Token: registration.Token, CSRPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr}), Transport: enrollment.Transport{TLS: true}})
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(issued.CertificatePEM, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig := server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.Certificates = []tls.Certificate{cert}
	journal, err := workerclient.OpenJournal(filepath.Join(t.TempDir(), "journal"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	echo := &w2cTunnelEcho{codecs: map[string]*tunnelproto.Codec{}}
	worker, err := workerclient.NewWorkerClient(workerclient.WorkerConfig{URL: server.URL, NodeID: cluster, WorkerID: "wiring-worker", TLS: tlsConfig, Journal: journal, Executor: w2cNoopExecutor{}, Tunnel: echo, HeartbeatInterval: time.Second, ReconnectDelay: time.Second, Heartbeat: func() *platformv1.WorkerHeartbeat {
		return &platformv1.WorkerHeartbeat{ClusterNodeUid: "test-cluster-uid", Os: "linux", Arch: "amd64"}
	}})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- worker.Run(runCtx) }()
	defer func() { cancel(); <-done }()
	channel := "yumme:tunnel:open:" + cluster
	w2cWait(t, func() bool {
		v, e := b.product.ownedRedis.PubSubNumSub(ctx, channel).Result()
		return e == nil && v[channel] > 0
	})
	ids := platformv1connect.NewIdentityServiceClient(b.client, b.base+"/api", b.csrf)
	pat, err := ids.CreateAccessToken(ctx, connect.NewRequest(&platformv1.CreateAccessTokenRequest{Name: "tunnel-e2e", Scopes: []string{"app:secret"}}))
	if err != nil {
		t.Fatal(err)
	}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+pat.Msg.Plaintext)
	url := "ws" + strings.TrimPrefix(b.base, "http") + "/ws/workspaces/" + b.ws + "/apps/" + b.app + "/tunnel?port=8080"
	conn, response, err := websocket.DefaultDialer.Dial(url, headers)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	id := response.Header.Get("X-Yumme-Tunnel-Session")
	if id == "" {
		t.Fatal("missing session header")
	}
	codec, err := tunnelproto.NewPlainCodec(id)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("encrypted-relay-e2e-marker")
	wire, err := codec.Encode(&tunnelproto.Frame{Type: tunnelproto.FrameData, Direction: tunnelproto.DirectionClientToWorker, StreamID: 1, Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	if err = conn.WriteMessage(websocket.BinaryMessage, wire); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, reply, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	frame, err := codec.Decode(reply)
	if err != nil || !bytes.Equal(frame.Payload, payload) {
		t.Fatalf("frame=%v error=%v", frame, err)
	}
	c2wKey := "yumme:tunnel:c2w:" + id
	w2cKey := "yumme:tunnel:w2c:" + id
	w2cWait(t, func() bool {
		hook.mu.Lock()
		defer hook.mu.Unlock()
		return len(hook.writes[c2wKey]) > 0 && len(hook.writes[w2cKey]) > 0
	})
	hook.mu.Lock()
	for _, key := range []string{c2wKey, w2cKey} {
		writes := hook.writes[key]
		if len(writes) == 0 {
			hook.mu.Unlock()
			t.Fatalf("missing encrypted relay writes for %s", key)
		}
		for _, write := range writes {
			if strings.Contains(write, string(payload)) {
				hook.mu.Unlock()
				t.Fatalf("relay stored plaintext in %s", key)
			}
		}
	}
	hook.mu.Unlock()
	w2cWait(t, func() bool {
		c2w, c2wErr := b.product.ownedRedis.XLen(ctx, c2wKey).Result()
		w2c, w2cErr := b.product.ownedRedis.XLen(ctx, w2cKey).Result()
		return c2wErr == nil && w2cErr == nil && c2w == 0 && w2c == 0
	})
	w2cWait(t, func() bool {
		var n int64
		b.product.DB.Table("audit_events").Where("action = ? AND application_id = ?", "tunnel.opened", b.app).Count(&n)
		return n > 0
	})
	cancel()
	<-done
	done = make(chan error, 1)
	done <- nil
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, _, err = conn.ReadMessage(); err == nil {
		t.Fatal("disconnect did not close tunnel")
	}
	w2cWait(t, func() bool {
		n, err := b.product.ownedRedis.Exists(ctx, c2wKey, c2wKey+":bytes", w2cKey, w2cKey+":bytes", "yumme:tunnel:key:"+id).Result()
		return err == nil && n == 0
	})
	w2cWait(t, func() bool {
		var n int64
		b.product.DB.Table("audit_events").Where("action = ? AND application_id = ?", "tunnel.closed", b.app).Count(&n)
		return n > 0
	})
}
