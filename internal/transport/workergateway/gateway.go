package workergateway

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/gen/go/platform/v1/platformv1connect"
	"github.com/yumme-dev/yumme/internal/domains/enrollment"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
)

type peerKey struct{}
type transportKey struct{}
type streamTransport struct {
	stop func()
}
type session struct {
	cronTriggerWaiters map[string]chan *platformv1.WorkerCronTriggerResult
	identity           enrollment.Identity
	certificate        *x509.Certificate
	epoch              int64
	owner, nonce       string
	ctx                context.Context
	cancel             context.CancelFunc
	queue              chan *platformv1.ControlEnvelope
	clusterMachines    *platformv1.ClusterMachinesReport
	machinesObservedAt time.Time
	systemComponents   *platformv1.SystemComponentsReport
	systemObservedAt   time.Time
	systemLogWaiters   map[string]chan *platformv1.WorkerSystemLogResponse
	// runtimeLogWaiters relays pending on-demand pod log calls to the matching
	// worker response by request ID; bounded per session and removed on exit.
	runtimeLogWaiters map[string]chan *platformv1.WorkerRuntimeLogResponse
	// runtimePodsWaiters relays pending on-demand pod listing calls to the
	// matching worker response by request ID; entries are bounded per session
	// and removed on completion.
	runtimePodsWaiters map[string]chan *platformv1.WorkerRuntimePodsResponse
	// runtimePodEventsWaiters relays pending pod event listing calls to the
	// matching worker response by request ID; entries are bounded per session
	// and removed on completion.
	runtimePodEventsWaiters map[string]chan *platformv1.WorkerRuntimePodEventsResponse
	// runtimePodRestartWaiters relays pending single-pod restart calls to the
	// matching worker response by request ID; entries are bounded per session
	// and removed on completion.
	runtimePodRestartWaiters map[string]chan *platformv1.WorkerRuntimePodRestartResponse
	// machineBuildConfigWaiters relays pending InventoryService
	// ConfigureClusterMachineBuild calls to the matching worker response by
	// request ID; entries are bounded per session and removed on completion.
	machineBuildConfigWaiters map[string]chan *platformv1.WorkerMachineBuildConfigResponse
	// buildCachePruneWaiters relays pending BuildKit build cache prune calls
	// to the matching worker response by request ID; entries are bounded per
	// session and removed on completion.
	buildCachePruneWaiters map[string]chan *platformv1.WorkerBuildCachePruneResponse
	// platformUpgradeWaiters relays pending platform self-upgrade calls to
	// the matching worker response by request ID; entries are bounded per
	// session and removed on completion.
	platformUpgradeWaiters map[string]chan *platformv1.WorkerPlatformUpgradeResponse
	// remoteExecSessions tracks web-terminal sessions opened from another
	// replica through the Redis relay; their output frames route back over
	// Redis instead of the local terminal broker. Guarded by g.mu and
	// bounded to keep one session's relay state small.
	remoteExecSessions map[string]bool
	applicationCleanup bool
	// checkMu guards checkedAt: the writer, receiver, and schedule goroutines
	// of one stream all call check concurrently.
	checkMu   sync.Mutex
	checkedAt time.Time
}
type Gateway struct {
	config   Config
	mu       sync.Mutex
	sessions map[string]*session
	closed   bool
	streams  sync.WaitGroup
	closing  chan struct{}
	// relay is nil unless Config.Redis is set; it owns every cross-replica
	// Pub/Sub goroutine and is drained by Close/Wait.
	relay *gatewayRelay
}

func New(config Config) (*Gateway, error) {
	if config.DB == nil || config.Peers == nil || config.ServerID == "" {
		return nil, workerprotocol.ErrProtocol
	}
	if config.MaxSessions == 0 {
		config.MaxSessions = 256
	}
	if config.MaxSessions < 1 || config.MaxSessions > 10000 {
		return nil, workerprotocol.ErrProtocol
	}
	// 256 absorbs container web terminal bursts: exec commands are relayed
	// onto the same per-cluster queue as build/deployment traffic, and the
	// non-fatal drop path keeps a full queue from killing the stream.
	if config.QueueSize == 0 {
		config.QueueSize = 256
	}
	if config.QueueSize < 4 || config.QueueSize > 1024 {
		return nil, workerprotocol.ErrProtocol
	}
	if config.ScheduleInterval == 0 {
		config.ScheduleInterval = 5 * time.Second
	}
	if config.ScheduleInterval < 10*time.Millisecond || config.ScheduleInterval > time.Minute {
		return nil, workerprotocol.ErrProtocol
	}
	gateway := &Gateway{config: config, sessions: make(map[string]*session), closing: make(chan struct{})}
	if config.Redis != nil {
		gateway.relay = newGatewayRelay(gateway)
	}
	return gateway, nil
}
func (g *Gateway) Handler() (string, http.Handler) {
	path, handler := platformv1connect.NewWorkerGatewayHandler(g, connect.WithReadMaxBytes(workerprotocol.MaxStreamMessageBytes), connect.WithSendMaxBytes(workerprotocol.MaxStreamMessageBytes))
	return path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 || len(r.TLS.VerifiedChains) == 0 {
			http.Error(w, "需要已验证的客户端证书", http.StatusUnauthorized)
			return
		}
		leaf := r.TLS.PeerCertificates[0]
		verified := false
		for _, chain := range r.TLS.VerifiedChains {
			if len(chain) > 0 && chain[0].Equal(leaf) {
				verified = true
				break
			}
		}
		if !verified {
			http.Error(w, "客户端证书链无效", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), peerKey{}, leaf)
		controller := http.NewResponseController(w)
		// 所有停止路径共享同一完成信号；handler 返回前等待回调完成，
		// 避免 AfterFunc 在 net/http 已回收 ResponseWriter 后仍设置 deadline。
		var stopOnce sync.Once
		stopped := make(chan struct{})
		stop := func() {
			stopOnce.Do(func() {
				defer close(stopped)
				_ = controller.SetWriteDeadline(time.Now())
				_ = controller.SetReadDeadline(time.Now())
				_ = r.Body.Close()
			})
			<-stopped
		}
		ctx = context.WithValue(ctx, transportKey{}, streamTransport{stop: stop})
		handler.ServeHTTP(w, r.WithContext(ctx))
	})
}
func peer(ctx context.Context) (*x509.Certificate, error) {
	certificate, ok := ctx.Value(peerKey{}).(*x509.Certificate)
	if !ok || certificate == nil {
		return nil, workerprotocol.ErrIdentity
	}
	return certificate, nil
}

// peerCheckTTL bounds how long a verified peer identity plus live presence
// row stays trusted between stream frames. Frames arrive far more often than
// identities rotate, so the cache removes ~3 PostgreSQL queries per frame;
// the TTL only delays re-verification, never revocation: Revoke cancels the
// session context directly and every send/receive path exits on ctx.
const peerCheckTTL = 5 * time.Second

func (g *Gateway) check(ctx context.Context, s *session) error {
	s.checkMu.Lock()
	fresh := !s.checkedAt.IsZero() && time.Since(s.checkedAt) < peerCheckTTL
	s.checkMu.Unlock()
	if fresh {
		return nil
	}
	identity, err := g.config.Peers.VerifyPeer(ctx, s.certificate)
	if err != nil {
		return workerprotocol.ErrIdentity
	}
	if identity.ClusterID != s.identity.ClusterID || identity.WorkerID != s.identity.WorkerID || identity.Serial != s.identity.Serial {
		return workerprotocol.ErrIdentity
	}
	var count int64
	if err := g.config.DB.WithContext(ctx).Table("clusters").Where("id = ? AND worker_id = ? AND connection_epoch = ? AND connection_owner = ? AND status IN ('ACTIVE','DRAINING')", identity.ClusterID, identity.WorkerID, s.epoch, s.owner).Count(&count).Error; err != nil {
		return err
	}
	if count != 1 {
		return workerprotocol.ErrIdentity
	}
	s.checkMu.Lock()
	s.checkedAt = time.Now()
	s.checkMu.Unlock()
	return nil
}
func (g *Gateway) enqueue(s *session, message *platformv1.ControlEnvelope) error {
	select {
	case <-s.ctx.Done():
		return workerprotocol.ErrIdentity
	case s.queue <- message:
		return nil
	default:
		s.cancel()
		return workerprotocol.ErrSpoolFull
	}
}

// enqueueNonFatal places message on the session queue but never cancels the
// stream when the queue is full: it is used for commands a caller already
// treats as best-effort (container web terminal input), where one dropped
// frame must not disconnect the whole cluster's worker mTLS stream. Protocol
// traffic such as acks and welcome frames keeps using enqueue.
func (g *Gateway) enqueueNonFatal(s *session, message *platformv1.ControlEnvelope) error {
	select {
	case <-s.ctx.Done():
		return workerprotocol.ErrIdentity
	case s.queue <- message:
		return nil
	default:
		return workerprotocol.ErrSpoolFull
	}
}
func (g *Gateway) report(err error) {
	if err != nil && g.config.OnError != nil {
		g.config.OnError(err)
	}
}

// Revoke可直接桥接enrollment.OnRevoke；只关闭匹配证书的流，不会误关已轮换的新证书。
// With Redis configured the revocation is also broadcast cluster-wide so the
// replica holding the worker stream tears it down immediately.
func (g *Gateway) Revoke(clusterID, serial string) {
	g.revokeLocal(clusterID, serial)
	if g.relay != nil {
		g.relay.publishRevoke(clusterID, serial)
	}
}

// revokeLocal cancels the matching local session without publishing; it is
// the shared body of the direct API and of the Redis broadcast receiver.
func (g *Gateway) revokeLocal(clusterID, serial string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if current := g.sessions[clusterID]; current != nil && (serial == "" || current.identity.Serial == serial) {
		current.cancel()
	}
}

// DisconnectCallback exposes the configured OnDisconnect hook (nil when
// unset) so assembly tests can verify the terminal broker is wired without
// reaching into gateway internals.
func (g *Gateway) DisconnectCallback() func(string) { return g.config.OnDisconnect }

// SendExecCommand relays one container web terminal exec command onto the
// cluster's live control stream, implementing terminal.ExecTransport. A
// cluster with a local session uses the in-process queue; with Redis
// configured an offline-locally cluster is relayed to the replica that owns
// the worker stream. Offline or unknown clusters fail closed; the broker
// surfaces the failure to the browser.
func (g *Gateway) SendExecCommand(ctx context.Context, clusterID string, command *platformv1.WorkerExecCommand) error {
	g.mu.Lock()
	s := g.sessions[clusterID]
	closed := g.closed
	g.mu.Unlock()
	if closed || command == nil {
		return workerprotocol.ErrIdentity
	}
	if s != nil {
		// A bursty web terminal must never tear down the cluster's worker mTLS
		// stream; a full queue surfaces ErrSpoolFull to the browser instead.
		return g.enqueueNonFatal(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_ExecCommand{ExecCommand: command}})
	}
	if g.relay == nil {
		return workerprotocol.ErrIdentity
	}
	return g.relay.sendRemoteExecCommand(ctx, clusterID, command)
}

// Close 阻止后续认证流并取消现有流；调用 Wait 等待异步数据库清理完成。
func (g *Gateway) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.closed = true
	close(g.closing)
	for _, value := range g.sessions {
		value.cancel()
	}
	// Stop accepting new relay work and cancel every Pub/Sub goroutine;
	// Wait drains the remaining ones.
	if g.relay != nil {
		g.relay.close()
	}
}

// Wait 必须在 Close 后调用，使关闭数据库不会与流的最终 presence 清理并发。
func (g *Gateway) Wait() {
	g.streams.Wait()
	if g.relay != nil {
		g.relay.wait()
	}
}
func (g *Gateway) Connect(ctx context.Context, stream *connect.BidiStream[platformv1.WorkerEnvelope, platformv1.ControlEnvelope]) error {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, workerprotocol.ErrIdentity)
	}
	g.streams.Add(1)
	g.mu.Unlock()
	defer g.streams.Done()
	connectionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	transport, _ := ctx.Value(transportKey{}).(streamTransport)
	// 首条 Hello 之前也要能中断阻塞读；Close 不应被未完成握手的客户端拖住。
	stopClosing := context.AfterFunc(connectionCtx, func() {
		if transport.stop != nil {
			transport.stop()
		}
	})
	defer func() {
		// 正常返回时先注销回调，让 Connect 的业务错误作为 gRPC trailers 发出；
		// 已经启动的取消回调仍需等待，防止 handler 返回后访问 ResponseWriter。
		if !stopClosing() && transport.stop != nil {
			transport.stop()
		}
		cancel()
	}()
	go func() {
		select {
		case <-g.closing:
			cancel()
		case <-connectionCtx.Done():
		}
	}()
	ctx = connectionCtx
	certificate, err := peer(ctx)
	if err != nil {
		return connect.NewError(connect.CodeUnauthenticated, workerprotocol.ErrIdentity)
	}
	identity, err := g.config.Peers.VerifyPeer(ctx, certificate)
	if err != nil {
		return connect.NewError(connect.CodeUnauthenticated, workerprotocol.ErrIdentity)
	}
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil || hello.WorkerId != identity.WorkerID || hello.NodeId != identity.ClusterID || len(hello.Version) > 128 {
		return connect.NewError(connect.CodeUnauthenticated, workerprotocol.ErrIdentity)
	}
	owner, err := security.NewID("conn")
	if err != nil {
		return err
	}
	nonce, err := security.NewToken("qual_")
	if err != nil {
		return err
	}
	s := &session{identity: identity, certificate: certificate, owner: owner, nonce: nonce, ctx: connectionCtx, cancel: cancel, queue: make(chan *platformv1.ControlEnvelope, g.config.QueueSize), remoteExecSessions: make(map[string]bool), applicationCleanup: hello.GetApplicationCleanup()}
	// Reserve the cluster slot first so concurrent connections for the same
	// cluster serialize deterministically, then run the openPresence UPDATE without
	// holding g.mu: the DB round-trip must not stall Close, Revoke, or
	// SendExecCommand, which all take the same lock.
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return connect.NewError(connect.CodeUnavailable, workerprotocol.ErrIdentity)
	}
	old := g.sessions[identity.ClusterID]
	if old == nil && len(g.sessions) >= g.config.MaxSessions {
		g.mu.Unlock()
		return connect.NewError(connect.CodeResourceExhausted, workerprotocol.ErrSpoolFull)
	}
	g.sessions[identity.ClusterID] = s
	g.mu.Unlock()
	if err := g.openPresence(connectionCtx, s); err != nil {
		// Roll the reservation back only if a newer session has not already
		// replaced us; that replacement owns the slot from here on.
		g.mu.Lock()
		if g.sessions[identity.ClusterID] == s {
			if old != nil {
				g.sessions[identity.ClusterID] = old
			} else {
				delete(g.sessions, identity.ClusterID)
			}
		}
		g.mu.Unlock()
		return connect.NewError(connect.CodeUnauthenticated, workerprotocol.ErrIdentity)
	}
	if old != nil {
		// The presence epoch/owner now belong to this stream; stop the
		// replaced connection unless an even newer session took the slot.
		g.mu.Lock()
		replacedAgain := g.sessions[identity.ClusterID] != s
		g.mu.Unlock()
		if !replacedAgain {
			old.cancel()
		}
	}
	if g.relay != nil {
		// Serve this cluster's cross-replica relay channels while this replica
		// owns the session; it exits with the stream context.
		g.relay.track(func() { g.runClusterRelay(s) })
		if g.hasTunnelKeyProtector() {
			if err := g.StartTunnelRelayConsumer(s.ctx, identity.ClusterID); err != nil {
				g.report(err)
			}
		}
	}
	defer func() {
		replaced := false
		g.mu.Lock()
		if g.sessions[identity.ClusterID] == s {
			delete(g.sessions, identity.ClusterID)
		} else {
			replaced = true
		}
		g.mu.Unlock()
		// Fire outside g.mu: the callback tears down terminal sessions and
		// must not run while the gateway lock is held.
		if !replaced && g.config.OnDisconnect != nil {
			g.config.OnDisconnect(identity.ClusterID)
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cleared, err := g.closePresence(cleanup, s)
		g.report(err)
		if !replaced && cleared && g.relay != nil {
			// Only clear shared snapshots and broadcast disconnect when this
			// session actually cleared the active presence row; if another
			// replica already accepted a reconnect (higher connection_epoch),
			// leaving its fresh snapshots and sessions intact avoids failover races.
			g.relay.clearClusterSnapshots(identity.ClusterID)
			g.relay.publishDisconnect(identity.ClusterID)
		}
	}()
	writerErr := make(chan error, 1)
	writerDone := make(chan struct{})
	defer func() {
		cancel()
		if transport.stop != nil {
			transport.stop()
		}
		<-writerDone
	}()
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-connectionCtx.Done():
				writerErr <- connectionCtx.Err()
				return
			case message := <-s.queue:
				if err := g.check(connectionCtx, s); err != nil {
					cancel()
					writerErr <- err
					return
				}
				if err := stream.Send(message); err != nil {
					cancel()
					writerErr <- err
					return
				}
			}
		}
	}()
	if err := g.enqueue(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_Welcome{Welcome: &platformv1.WorkerWelcome{WorkerId: identity.WorkerID, NodeId: identity.ClusterID, ServerId: g.config.ServerID, ConnectionEpoch: s.epoch, QualificationNonce: s.nonce}}}); err != nil {
		return err
	}
	receiveErr := make(chan error, 1)
	receiverDone := make(chan struct{})
	defer func() {
		cancel()
		if transport.stop != nil {
			transport.stop()
		}
		<-receiverDone
	}()
	go func() {
		defer close(receiverDone)
		for {
			message, err := stream.Receive()
			if err != nil {
				receiveErr <- err
				return
			}
			if err := g.check(connectionCtx, s); err != nil {
				receiveErr <- err
				return
			}
			// Remote web-terminal sessions opened from another replica route
			// their output back over Redis; everything else stays local.
			if execOutput := message.GetExecOutput(); g.relayForwardExecOutput(s, execOutput) {
				continue
			}
			// Platform ops responses answer the bounded PruneBuildCache /
			// TriggerPlatformUpgrade waiters; a protocol-violating frame kills
			// the stream exactly like the typed receive adapter does.
			if payload := message.GetBuildCachePruneResponse(); payload != nil {
				if err := g.receiveBuildCachePruneResponse(s, payload); err != nil {
					receiveErr <- err
					return
				}
				continue
			}
			if payload := message.GetPlatformUpgradeResponse(); payload != nil {
				if err := g.receivePlatformUpgradeResponse(s, payload); err != nil {
					receiveErr <- err
					return
				}
				continue
			}
			if err := g.receive(connectionCtx, s, message); err != nil {
				receiveErr <- err
				return
			}
		}
	}()
	ticker := time.NewTicker(g.config.ScheduleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-connectionCtx.Done():
			return connect.NewError(connect.CodeCanceled, workerprotocol.ErrIdentity)
		case err := <-writerErr:
			return err
		case err := <-receiveErr:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return connect.NewError(connect.CodeUnauthenticated, safeGatewayError(err))
		case <-ticker.C:
			if err := g.check(connectionCtx, s); err != nil {
				return connect.NewError(connect.CodeUnauthenticated, workerprotocol.ErrIdentity)
			}
			g.report(g.schedule(connectionCtx, s))
		}
	}
}
func safeGatewayError(err error) error {
	if errors.Is(err, workerprotocol.ErrIdentity) {
		return workerprotocol.ErrIdentity
	}
	return workerprotocol.ErrProtocol
}
func certificateHash(certificate *x509.Certificate) string {
	sum := sha256.Sum256(certificate.Raw)
	return hex.EncodeToString(sum[:])
}
func (g *Gateway) CheckGeneration(ctx context.Context, request *connect.Request[platformv1.WorkerGenerationRequest]) (*connect.Response[platformv1.WorkerGenerationResponse], error) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return nil, connect.NewError(connect.CodeUnavailable, workerprotocol.ErrIdentity)
	}
	g.streams.Add(1)
	g.mu.Unlock()
	defer g.streams.Done()
	certificate, err := peer(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, workerprotocol.ErrIdentity)
	}
	identity, err := g.config.Peers.VerifyPeer(ctx, certificate)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, workerprotocol.ErrIdentity)
	}
	if g.config.Guard == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, workerprotocol.ErrQualification)
	}
	value := request.Msg
	if value.Generation < 1 || value.WorkspaceId == "" || value.ApplicationId == "" || value.OperationId == "" || value.ReleaseId == "" || value.ClusterNodeUid == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, workerprotocol.ErrProtocol)
	}
	err = g.config.Guard.Check(ctx, deploymentIdentity(identity, certificate), GenerationCheck{DeploymentID: value.DeploymentId, WorkspaceID: value.WorkspaceId, ApplicationID: value.ApplicationId, OperationID: value.OperationId, ReleaseID: value.ReleaseId, ClusterUID: value.ClusterNodeUid, Generation: value.Generation})
	if err != nil {
		return nil, connect.NewError(connect.CodeAborted, workerprotocol.ErrIdentity)
	}
	return connect.NewResponse(&platformv1.WorkerGenerationResponse{Current: true}), nil
}
