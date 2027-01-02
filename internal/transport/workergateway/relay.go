// Cross-replica relay for the worker gateway. When Config.Redis is set, a
// Gateway replica shares heartbeat snapshots and coordinates worker RPCs,
// container web-terminal streams, and instant revocation with its sibling
// replicas through Redis keys and Pub/Sub channels. A worker mTLS stream is
// still owned by exactly one replica; every relay path only activates when
// the requested cluster's session lives on a different replica.
package workergateway

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/workerprotocol"
	"google.golang.org/protobuf/proto"
)

const (
	// relayKeyPrefix namespaces every relay key and channel; request and
	// session IDs inside keys are gateway-generated randoms, so parallel
	// test gateways never collide as long as cluster IDs differ per test.
	relayKeyPrefix = "yumme:gw:v1:"
	// snapshotTTL matches the in-memory snapshot freshness window in
	// ClusterMachines/SystemComponents: past 90 seconds a report is stale
	// whether it lives in process memory or in Redis.
	snapshotTTL = 90 * time.Second
	// snapshotStoreTimeout bounds the asynchronous snapshot SET; a slow or
	// broken Redis must never stall the worker receive loop.
	snapshotStoreTimeout = 2 * time.Second
	// snapshotFetchTimeout bounds the cross-replica read fallback.
	snapshotFetchTimeout = 2 * time.Second
	// relayPublishTimeout bounds every broadcast and cluster-channel publish.
	relayPublishTimeout = 2 * time.Second
	// execPublishTimeout bounds per-frame terminal output publishes. It is
	// synchronous so frames of one session keep their order.
	execPublishTimeout = 2 * time.Second
	// relaySubscribeTimeout bounds each Pub/Sub dial plus subscription
	// confirmation; a dead Redis must not wedge registration forever.
	relaySubscribeTimeout = 5 * time.Second
	// relayRPCWaitTimeout bounds how long a remote replica waits for the
	// worker's RPC reply; it mirrors the in-process RPC wait timeouts.
	relayRPCWaitTimeout = 10 * time.Second
	// relayRPCCallTimeout bounds the worker-side execution of one relayed
	// RPC, leaving headroom above the wait timeout for the reply publish.
	relayRPCCallTimeout = 12 * time.Second
	// runtimeLogRelayWaitTimeout bounds the remote replica's wait for an
	// on-demand runtime log reply; it mirrors runtimeLogWaitTimeout.
	runtimeLogRelayWaitTimeout = 15 * time.Second
	// runtimeLogRelayCallTimeout bounds the owning replica's execution of one
	// relayed runtime log request, leaving headroom for the reply publish.
	runtimeLogRelayCallTimeout = 20 * time.Second
	// runtimePodRelayWaitTimeout bounds the remote replica's wait for an
	// on-demand pod listing/event/restart reply; it mirrors runtimePodWaitTimeout.
	runtimePodRelayWaitTimeout = 15 * time.Second
	// runtimePodRelayCallTimeout bounds the owning replica's execution of one
	// relayed runtime pod request, leaving headroom for the reply publish.
	runtimePodRelayCallTimeout = 20 * time.Second
	// buildCachePruneRelayWaitTimeout bounds the remote replica's wait for a
	// cache prune reply; it mirrors the in-process prune wait timeout.
	buildCachePruneRelayWaitTimeout = 90 * time.Second
	// buildCachePruneRelayCallTimeout bounds the owning replica's execution
	// of one relayed prune, leaving headroom above the wait timeout.
	buildCachePruneRelayCallTimeout = 95 * time.Second
	// platformUpgradeRelayWaitTimeout bounds the remote replica's wait for a
	// platform upgrade reply; it mirrors the in-process upgrade wait timeout.
	platformUpgradeRelayWaitTimeout = 120 * time.Second
	// platformUpgradeRelayCallTimeout bounds the owning replica's execution
	// of one relayed upgrade, leaving headroom above the wait timeout.
	platformUpgradeRelayCallTimeout = 125 * time.Second
	// maxRemoteExecSessionsPerSession bounds remote terminal sessions one
	// relayed worker session may track, mirroring the queue-size guard that
	// keeps a misbehaving caller from growing unbounded state.
	maxRemoteExecSessionsPerSession = 256
	// remoteExecIdleCap is the safety net that tears a remote terminal
	// listener down when neither side closed the session cleanly.
	remoteExecIdleCap = 20 * time.Minute
)

func machinesSnapshotKey(clusterID string) string {
	return relayKeyPrefix + "machines:" + clusterID
}

func syscompSnapshotKey(clusterID string) string {
	return relayKeyPrefix + "syscomp:" + clusterID
}

func clusterRPCChannel(clusterID string) string {
	return relayKeyPrefix + "cluster:" + clusterID + ":rpc"
}

func clusterExecChannel(clusterID string) string {
	return relayKeyPrefix + "cluster:" + clusterID + ":exec"
}

func rpcReplyChannel(requestID string) string {
	return relayKeyPrefix + "reply:" + requestID
}

func execOutputChannel(sessionID string) string {
	return relayKeyPrefix + "execout:" + sessionID
}

const (
	relayRevokeChannel     = relayKeyPrefix + "revoke"
	relayDisconnectChannel = relayKeyPrefix + "disconnect"
)

// RPC request kinds carried on yumme:gw:v1:cluster:<clusterID>:rpc.
const (
	rpcKindCronTrigger        = "cron_trigger"
	rpcKindMachineBuildConfig = "machine_build_config"
	rpcKindSystemLog          = "system_log"
	rpcKindRuntimeLog         = "runtime_log"
	rpcKindRuntimePods        = "runtime_pods"
	rpcKindRuntimePodEvents   = "runtime_pod_events"
	rpcKindRuntimePodRestart  = "runtime_pod_restart"
	rpcKindBuildCachePrune    = "build_cache_prune"
	rpcKindPlatformUpgrade    = "platform_upgrade"
)

// snapshotEnvelope carries one protobuf-marshaled heartbeat report plus the
// observation time so readers can enforce the shared 90s freshness window.
type snapshotEnvelope struct {
	ObservedAtUnixNano int64  `json:"observed_at_unix_nano"`
	Payload            []byte `json:"payload"`
}

// rpcRequestEnvelope carries one synchronous worker RPC request to the
// replica that owns the cluster's live worker stream.
type rpcRequestEnvelope struct {
	Kind      string `json:"kind"`
	RequestID string `json:"request_id"`
	Payload   []byte `json:"payload"`
}

// rpcReplyEnvelope carries the worker RPC result back to the requesting
// replica. Exactly one reply is published per request; Error mirrors the
// owning replica's local error string (empty on success).
type rpcReplyEnvelope struct {
	Payload []byte `json:"payload"`
	Error   string `json:"error"`
}

// revokeEnvelope broadcasts one certificate revocation cluster-wide.
type revokeEnvelope struct {
	ClusterID      string `json:"cluster_id"`
	Serial         string `json:"serial"`
	OriginServerID string `json:"origin_server_id"`
}

// disconnectEnvelope broadcasts a worker stream removal cluster-wide so
// sibling replicas end browser sessions bound to that cluster immediately.
type disconnectEnvelope struct {
	ClusterID      string `json:"cluster_id"`
	OriginServerID string `json:"origin_server_id"`
}

// remoteExecListener is the browser-side replica's subscription to one
// remote terminal session's output channel.
type remoteExecListener struct {
	clusterID string
	sessionID string
	pubsub    *goredis.PubSub
	cancel    context.CancelFunc
	messages  <-chan *goredis.Message
}

func (l *remoteExecListener) teardown() {
	_ = l.pubsub.Close()
	l.cancel()
}

// gatewayRelay owns every background resource of one cross-replica gateway:
// the cluster-wide Pub/Sub subscription, per-session cluster relays, and remote
// terminal listeners. All goroutines are tracked in wg so Gateway.Wait can
// guarantee a fully drained shutdown; track() refuses new work after close
// so Wait never races a late registration.
type gatewayRelay struct {
	gateway    *Gateway
	client     *goredis.Client
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
	mu         sync.Mutex
	closed     bool
	remoteExec map[string]*remoteExecListener
}

func newGatewayRelay(gateway *Gateway) *gatewayRelay {
	relay := &gatewayRelay{gateway: gateway, client: gateway.config.Redis, remoteExec: make(map[string]*remoteExecListener)}
	relay.ctx, relay.cancel = context.WithCancel(context.Background())
	relay.wg.Add(1)
	go func() {
		defer relay.wg.Done()
		// The relay is passed explicitly: this goroutine races the caller's
		// assignment of gateway.relay and must not read the field.
		gateway.runBroadcastRelay(relay)
	}()
	return relay
}

// track runs fn on a new goroutine counted in wg unless the relay already
// closed; the closed check and the Add happen under one lock so Close can
// never race a late wg.Add against Wait.
func (r *gatewayRelay) track(fn func()) bool {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return false
	}
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		fn()
	}()
	return true
}

// close stops accepting new relay work and cancels every in-flight Pub/Sub;
// Gateway.Close calls it, Gateway.Wait drains the rest via wait.
func (r *gatewayRelay) close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.cancel()
}

func (r *gatewayRelay) wait() { r.wg.Wait() }

// subscribe dials one Pub/Sub, confirms the subscription, and returns the
// message channel. go-redis only interrupts a blocked Pub/Sub read through
// pubsub.Close (a plain context cancel does not break the conn read), so
// every consumer must defer pubsub.Close and exit via its own select.
func (r *gatewayRelay) subscribe(ctx context.Context, channels ...string) (*goredis.PubSub, <-chan *goredis.Message, error) {
	subCtx, cancel := context.WithTimeout(ctx, relaySubscribeTimeout)
	defer cancel()
	pubsub := r.client.Subscribe(subCtx, channels...)
	if _, err := pubsub.Receive(subCtx); err != nil {
		_ = pubsub.Close()
		return nil, nil, err
	}
	return pubsub, pubsub.Channel(), nil
}

// publishJSON marshals envelope and publishes it, returning the subscriber
// count so callers can detect "no live receiver" without round trips.
func (r *gatewayRelay) publishJSON(ctx context.Context, channel string, envelope any, timeout time.Duration) (int64, error) {
	data, err := json.Marshal(envelope)
	if err != nil {
		return 0, err
	}
	publishCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return r.client.Publish(publishCtx, channel, data).Result()
}

func (r *gatewayRelay) reportIfLive(err error) {
	// Cancellation noise during Gateway.Close is expected, not a fault.
	if err != nil && r.ctx.Err() == nil {
		r.gateway.report(err)
	}
}

// storeSnapshot asynchronously writes one protobuf report as a TTL-bounded
// snapshot envelope. Callers must pass a private clone: the goroutine
// marshals outside the gateway lock while session state keeps mutating.
func (r *gatewayRelay) storeSnapshot(key string, report proto.Message, observedAt time.Time) {
	r.track(func() {
		payload, err := proto.Marshal(report)
		if err != nil {
			r.reportIfLive(err)
			return
		}
		data, err := json.Marshal(snapshotEnvelope{ObservedAtUnixNano: observedAt.UnixNano(), Payload: payload})
		if err != nil {
			r.reportIfLive(err)
			return
		}
		ctx, cancel := context.WithTimeout(r.ctx, snapshotStoreTimeout)
		defer cancel()
		r.reportIfLive(r.client.Set(ctx, key, data, snapshotTTL).Err())
	})
}

// fetchSnapshot reads one snapshot key and enforces the shared freshness
// window against the observation time recorded at store time.
func (r *gatewayRelay) fetchSnapshot(key string) ([]byte, time.Time, bool) {
	ctx, cancel := context.WithTimeout(r.ctx, snapshotFetchTimeout)
	defer cancel()
	data, err := r.client.Get(ctx, key).Bytes()
	if err != nil {
		return nil, time.Time{}, false
	}
	var envelope snapshotEnvelope
	if json.Unmarshal(data, &envelope) != nil || len(envelope.Payload) == 0 {
		return nil, time.Time{}, false
	}
	observedAt := time.Unix(0, envelope.ObservedAtUnixNano)
	if time.Since(observedAt) > snapshotTTL {
		return nil, time.Time{}, false
	}
	return envelope.Payload, observedAt, true
}

func (r *gatewayRelay) fetchMachinesSnapshot(clusterID string) (*platformv1.ClusterMachinesReport, time.Time) {
	payload, observedAt, ok := r.fetchSnapshot(machinesSnapshotKey(clusterID))
	if !ok {
		return nil, time.Time{}
	}
	var report platformv1.ClusterMachinesReport
	if proto.Unmarshal(payload, &report) != nil {
		return nil, time.Time{}
	}
	return &report, observedAt
}

func (r *gatewayRelay) fetchSystemComponentsSnapshot(clusterID string) (*platformv1.SystemComponentsReport, time.Time) {
	payload, observedAt, ok := r.fetchSnapshot(syscompSnapshotKey(clusterID))
	if !ok {
		return nil, time.Time{}
	}
	var report platformv1.SystemComponentsReport
	if proto.Unmarshal(payload, &report) != nil {
		return nil, time.Time{}
	}
	pruneStaleSystemComponentMetrics(&report, time.Now().UTC())
	return &report, observedAt
}

// clearClusterSnapshots removes both heartbeat snapshot keys so a disconnected
// worker's stale reports disappear cluster-wide immediately instead of
// idling until the 90 second TTL expires.
func (r *gatewayRelay) clearClusterSnapshots(clusterID string) {
	r.track(func() {
		ctx, cancel := context.WithTimeout(r.ctx, snapshotStoreTimeout)
		defer cancel()
		r.reportIfLive(r.client.Del(ctx, machinesSnapshotKey(clusterID), syscompSnapshotKey(clusterID)).Err())
	})
}

func (r *gatewayRelay) publishRevoke(clusterID, serial string) {
	r.track(func() {
		ctx, cancel := context.WithTimeout(r.ctx, relayPublishTimeout)
		defer cancel()
		if _, err := r.publishJSON(ctx, relayRevokeChannel, revokeEnvelope{ClusterID: clusterID, Serial: serial, OriginServerID: r.gateway.config.ServerID}, relayPublishTimeout); err != nil {
			r.reportIfLive(err)
		}
	})
}

func (r *gatewayRelay) publishDisconnect(clusterID string) {
	r.track(func() {
		ctx, cancel := context.WithTimeout(r.ctx, relayPublishTimeout)
		defer cancel()
		if _, err := r.publishJSON(ctx, relayDisconnectChannel, disconnectEnvelope{ClusterID: clusterID, OriginServerID: r.gateway.config.ServerID}, relayPublishTimeout); err != nil {
			r.reportIfLive(err)
		}
	})
}

// runBroadcastRelay consumes the cluster-wide revoke/disconnect channels for
// this replica's whole lifetime; messages published by this replica itself
// are ignored because the local side already handled them. Transient Redis
// disconnects automatically resubscribe after a short backoff.
func (g *Gateway) runBroadcastRelay(relay *gatewayRelay) {
	for {
		if relay.ctx.Err() != nil {
			return
		}
		pubsub, messages, err := relay.subscribe(relay.ctx, relayRevokeChannel, relayDisconnectChannel)
		if err != nil {
			relay.reportIfLive(err)
			if !waitRelayBackoff(relay.ctx, time.Second) {
				return
			}
			continue
		}
		alive := g.consumeBroadcastMessages(relay, messages)
		_ = pubsub.Close()
		if !alive {
			return
		}
		if !waitRelayBackoff(relay.ctx, time.Second) {
			return
		}
	}
}

func (g *Gateway) consumeBroadcastMessages(relay *gatewayRelay, messages <-chan *goredis.Message) bool {
	for {
		select {
		case <-relay.ctx.Done():
			return false
		case message, ok := <-messages:
			if !ok {
				return true
			}
			switch message.Channel {
			case relayRevokeChannel:
				var envelope revokeEnvelope
				if json.Unmarshal([]byte(message.Payload), &envelope) != nil || envelope.ClusterID == "" || envelope.OriginServerID == g.config.ServerID {
					continue
				}
				g.revokeLocal(envelope.ClusterID, envelope.Serial)
			case relayDisconnectChannel:
				var envelope disconnectEnvelope
				if json.Unmarshal([]byte(message.Payload), &envelope) != nil || envelope.ClusterID == "" || envelope.OriginServerID == g.config.ServerID {
					continue
				}
				relay.teardownRemoteExecListenersForCluster(envelope.ClusterID)
				// Skip stale disconnect broadcasts if the worker has already
				// reconnected to this replica.
				if g.hasLiveLocalSession(envelope.ClusterID) {
					continue
				}
				if g.config.OnDisconnect != nil {
					// Fired outside the gateway lock, mirroring the local
					// OnDisconnect contract.
					g.config.OnDisconnect(envelope.ClusterID)
				}
			}
		}
	}
}

func (g *Gateway) hasLiveLocalSession(clusterID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.sessions[clusterID]
	return s != nil && s.ctx.Err() == nil
}

func waitRelayBackoff(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// runClusterRelay serves the Redis relay channels of one locally owned worker
// session: cross-replica worker RPCs and remote web-terminal exec commands.
// It exits when the session's stream context or the gateway relay context is
// canceled, and automatically resubscribes after transient Redis disconnects.
func (g *Gateway) runClusterRelay(s *session) {
	relay := g.relay
	if relay == nil {
		return
	}
	ctx, cancel := context.WithCancel(relay.ctx)
	defer cancel()
	// The session context dies with the worker stream; tie the subscription
	// lifetime to it so handover to another replica (or reconnect) stops
	// this consumer promptly.
	stopWithSession := context.AfterFunc(s.ctx, cancel)
	defer stopWithSession()
	clusterID := s.identity.ClusterID
	for {
		if ctx.Err() != nil {
			return
		}
		pubsub, messages, err := relay.subscribe(ctx, clusterRPCChannel(clusterID), clusterExecChannel(clusterID))
		if err != nil {
			relay.reportIfLive(err)
			if !waitRelayBackoff(ctx, time.Second) {
				return
			}
			continue
		}
		alive := g.consumeClusterRelayMessages(ctx, s, clusterID, messages)
		_ = pubsub.Close()
		if !alive {
			return
		}
		if !waitRelayBackoff(ctx, time.Second) {
			return
		}
	}
}

func (g *Gateway) consumeClusterRelayMessages(ctx context.Context, s *session, clusterID string, messages <-chan *goredis.Message) bool {
	for {
		select {
		case <-ctx.Done():
			return false
		case message, ok := <-messages:
			if !ok {
				return true
			}
			switch message.Channel {
			case clusterRPCChannel(clusterID):
				g.handleClusterRPCRelay(ctx, s, []byte(message.Payload))
			case clusterExecChannel(clusterID):
				g.handleClusterExecRelay(s, []byte(message.Payload))
			}
		}
	}
}

// handleClusterRPCRelay executes one relayed worker RPC against the local
// session and publishes the result on the per-request reply channel.
func (g *Gateway) handleClusterRPCRelay(parent context.Context, s *session, payload []byte) {
	relay := g.relay
	var envelope rpcRequestEnvelope
	if relay == nil || json.Unmarshal(payload, &envelope) != nil || envelope.RequestID == "" {
		return
	}
	// Counted while runClusterRelay is still counted itself, so Gateway.Wait
	// cannot observe a zero counter while this handler registers.
	relay.wg.Add(1)
	go func() {
		defer relay.wg.Done()
		// The relayed call shares the session's fate: if the worker stream
		// dies mid-RPC the local path unwinds through its own error path.
		// Long-running platform ops get a per-kind call timeout that keeps
		// headroom above their remote wait timeout for the reply publish.
		callTimeout := relayRPCCallTimeout
		switch envelope.Kind {
		case rpcKindCronTrigger:
			callTimeout = 20 * time.Second
		case rpcKindRuntimeLog:
			callTimeout = runtimeLogRelayCallTimeout
		case rpcKindRuntimePods, rpcKindRuntimePodEvents, rpcKindRuntimePodRestart:
			callTimeout = runtimePodRelayCallTimeout
		case rpcKindBuildCachePrune:
			callTimeout = buildCachePruneRelayCallTimeout
		case rpcKindPlatformUpgrade:
			callTimeout = platformUpgradeRelayCallTimeout
		}
		ctx, cancel := context.WithTimeout(parent, callTimeout)
		defer cancel()
		reply := rpcReplyEnvelope{}
		switch envelope.Kind {
		case rpcKindCronTrigger:
			var request platformv1.WorkerCronTriggerCommand
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.triggerCron(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		case rpcKindMachineBuildConfig:
			var request platformv1.WorkerMachineBuildConfigRequest
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.ConfigureClusterMachineBuild(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		case rpcKindSystemLog:
			var request platformv1.WorkerSystemLogRequest
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.ReadSystemComponentLogs(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		case rpcKindRuntimeLog:
			var request platformv1.WorkerRuntimeLogRequest
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.ReadRuntimeLogs(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		case rpcKindRuntimePods:
			var request platformv1.WorkerRuntimePodsRequest
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.ListRuntimePods(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		case rpcKindRuntimePodEvents:
			var request platformv1.WorkerRuntimePodEventsRequest
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.ListRuntimePodEvents(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		case rpcKindRuntimePodRestart:
			var request platformv1.WorkerRuntimePodRestartRequest
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.RestartRuntimePod(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		case rpcKindBuildCachePrune:
			var request platformv1.WorkerBuildCachePruneRequest
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.PruneBuildCache(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		case rpcKindPlatformUpgrade:
			var request platformv1.WorkerPlatformUpgradeRequest
			if err := proto.Unmarshal(envelope.Payload, &request); err != nil {
				reply.Error = err.Error()
				break
			}
			response, err := g.TriggerPlatformUpgrade(ctx, s.identity.ClusterID, &request)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			data, err := proto.Marshal(response)
			if err != nil {
				reply.Error = err.Error()
				break
			}
			reply.Payload = data
		default:
			reply.Error = "未知的中继请求类型"
		}
		publishCtx, cancelPublish := context.WithTimeout(relay.ctx, relayPublishTimeout)
		defer cancelPublish()
		if _, err := relay.publishJSON(publishCtx, rpcReplyChannel(envelope.RequestID), reply, relayPublishTimeout); err != nil {
			relay.reportIfLive(err)
		}
	}()
}

// handleClusterExecRelay forwards one remote web-terminal command onto the
// local worker session's control queue and tracks the session so the
// worker's output frames route back onto Redis instead of a local broker.
func (g *Gateway) handleClusterExecRelay(s *session, payload []byte) {
	relay := g.relay
	var command platformv1.WorkerExecCommand
	if relay == nil || proto.Unmarshal(payload, &command) != nil {
		return
	}
	switch command.GetKind() {
	case "OPEN":
		g.mu.Lock()
		if s.remoteExecSessions == nil {
			s.remoteExecSessions = make(map[string]bool, 8)
		}
		_, tracked := s.remoteExecSessions[command.GetSessionId()]
		if !tracked && len(s.remoteExecSessions) >= maxRemoteExecSessionsPerSession {
			g.mu.Unlock()
			// Fail the OPEN closed: the browser-side listener learns about
			// the rejection through the synthetic ERROR frame.
			relay.publishExecOutput(&platformv1.WorkerExecOutput{SessionId: command.GetSessionId(), Kind: "ERROR", ErrorCode: "EXEC_FAILED"})
			return
		}
		s.remoteExecSessions[command.GetSessionId()] = true
		g.mu.Unlock()
	case "CLOSE":
		// Keep tracking until the worker's EXIT/ERROR frame relays once so
		// the browser still sees the terminal's final frames.
	}
	if err := g.enqueueNonFatal(s, &platformv1.ControlEnvelope{Payload: &platformv1.ControlEnvelope_ExecCommand{ExecCommand: &command}}); err != nil {
		if command.GetKind() == "OPEN" {
			g.mu.Lock()
			delete(s.remoteExecSessions, command.GetSessionId())
			g.mu.Unlock()
			relay.publishExecOutput(&platformv1.WorkerExecOutput{SessionId: command.GetSessionId(), Kind: "ERROR", ErrorCode: "EXEC_FAILED"})
		}
	}
}

// relayForwardExecOutput routes one worker output frame: remote terminal
// sessions go back over Redis to the browser's replica; everything else
// stays local. Returns true when the frame was consumed by the relay.
func (g *Gateway) relayForwardExecOutput(s *session, out *platformv1.WorkerExecOutput) bool {
	if g.relay == nil || out == nil {
		return false
	}
	g.mu.Lock()
	remote := s.remoteExecSessions[out.GetSessionId()]
	if remote && (out.GetKind() == "EXIT" || out.GetKind() == "ERROR") {
		// Final frame for this remote terminal; stop tracking so the
		// per-session bound cannot leak after the browser session ended.
		delete(s.remoteExecSessions, out.GetSessionId())
	}
	g.mu.Unlock()
	if !remote {
		return false
	}
	g.relay.publishExecOutput(out)
	return true
}

// publishExecOutput relays one terminal output frame to the browser's
// replica. It publishes synchronously with a short timeout so frames of one
// session keep their order on the Redis channel.
func (r *gatewayRelay) publishExecOutput(out *platformv1.WorkerExecOutput) {
	payload, err := proto.Marshal(out)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, execPublishTimeout)
	defer cancel()
	if _, err := r.client.Publish(ctx, execOutputChannel(out.GetSessionId()), payload).Result(); err != nil {
		r.reportIfLive(err)
	}
}

// callClusterRPC publishes one synchronous worker RPC to the owning replica and
// awaits the reply on the per-request channel. The reply subscription is
// confirmed before the request is published so the reply can never outrun
// the subscriber.
func (r *gatewayRelay) callClusterRPC(ctx context.Context, clusterID, kind string, payload []byte) ([]byte, error) {
	return r.callClusterRPCWithTimeout(ctx, clusterID, kind, payload, relayRPCWaitTimeout)
}

// callClusterRPCWithTimeout is callClusterRPC with a per-kind wait timeout: short
// management RPCs keep the 10s budget while long-running platform ops
// (cache pruning, platform upgrade) use their own mirrored budgets.
func (r *gatewayRelay) callClusterRPCWithTimeout(ctx context.Context, clusterID, kind string, payload []byte, waitTimeout time.Duration) ([]byte, error) {
	requestID, err := security.NewID("gwrelay")
	if err != nil {
		return nil, err
	}
	callCtx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()
	pubsub := r.client.Subscribe(callCtx, rpcReplyChannel(requestID))
	defer pubsub.Close()
	if _, err := pubsub.Receive(callCtx); err != nil {
		return nil, err
	}
	messages := pubsub.Channel()
	receivers, err := r.publishJSON(callCtx, clusterRPCChannel(clusterID), rpcRequestEnvelope{Kind: kind, RequestID: requestID, Payload: payload}, relayPublishTimeout)
	if err != nil {
		return nil, err
	}
	if receivers == 0 {
		return nil, errors.New("worker 尚未在线连接")
	}
	var message *goredis.Message
	select {
	case <-callCtx.Done():
		return nil, callCtx.Err()
	case received, ok := <-messages:
		if !ok {
			return nil, errors.New("中继响应通道已关闭")
		}
		message = received
	}
	var reply rpcReplyEnvelope
	if err := json.Unmarshal([]byte(message.Payload), &reply); err != nil {
		return nil, err
	}
	if reply.Error != "" {
		return nil, errors.New(reply.Error)
	}
	return reply.Payload, nil
}

// configureClusterMachineBuildRemote relays one machine build configuration
// RPC to the replica that owns the worker stream.
func (r *gatewayRelay) configureClusterMachineBuildRemote(ctx context.Context, clusterID string, request *platformv1.WorkerMachineBuildConfigRequest) (*platformv1.WorkerMachineBuildConfigResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	response, err := r.callClusterRPC(ctx, clusterID, rpcKindMachineBuildConfig, payload)
	if err != nil {
		return nil, err
	}
	var value platformv1.WorkerMachineBuildConfigResponse
	if err := proto.Unmarshal(response, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// readSystemComponentLogsRemote relays one system component log fetch to the
// replica that owns the worker stream.
func (r *gatewayRelay) readSystemComponentLogsRemote(ctx context.Context, clusterID string, request *platformv1.WorkerSystemLogRequest) (*platformv1.WorkerSystemLogResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	response, err := r.callClusterRPC(ctx, clusterID, rpcKindSystemLog, payload)
	if err != nil {
		return nil, err
	}
	var value platformv1.WorkerSystemLogResponse
	if err := proto.Unmarshal(response, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// readRuntimeLogsRemote relays one on-demand runtime log fetch to the replica
// that owns the worker stream using the runtime log wait budget.
func (r *gatewayRelay) readRuntimeLogsRemote(ctx context.Context, clusterID string, request *platformv1.WorkerRuntimeLogRequest) (*platformv1.WorkerRuntimeLogResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	response, err := r.callClusterRPCWithTimeout(ctx, clusterID, rpcKindRuntimeLog, payload, runtimeLogRelayWaitTimeout)
	if err != nil {
		return nil, err
	}
	var value platformv1.WorkerRuntimeLogResponse
	if err := proto.Unmarshal(response, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// listRuntimePodsRemote relays one on-demand pod listing to the replica
// that owns the worker stream using the runtime pod wait budget.
func (r *gatewayRelay) listRuntimePodsRemote(ctx context.Context, clusterID string, request *platformv1.WorkerRuntimePodsRequest) (*platformv1.WorkerRuntimePodsResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	response, err := r.callClusterRPCWithTimeout(ctx, clusterID, rpcKindRuntimePods, payload, runtimePodRelayWaitTimeout)
	if err != nil {
		return nil, err
	}
	var value platformv1.WorkerRuntimePodsResponse
	if err := proto.Unmarshal(response, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// listRuntimePodEventsRemote relays one pod event listing to the replica
// that owns the worker stream using the runtime pod wait budget.
func (r *gatewayRelay) listRuntimePodEventsRemote(ctx context.Context, clusterID string, request *platformv1.WorkerRuntimePodEventsRequest) (*platformv1.WorkerRuntimePodEventsResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	response, err := r.callClusterRPCWithTimeout(ctx, clusterID, rpcKindRuntimePodEvents, payload, runtimePodRelayWaitTimeout)
	if err != nil {
		return nil, err
	}
	var value platformv1.WorkerRuntimePodEventsResponse
	if err := proto.Unmarshal(response, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// restartRuntimePodRemote relays one single-pod restart to the replica that
// owns the worker stream using the runtime pod wait budget.
func (r *gatewayRelay) restartRuntimePodRemote(ctx context.Context, clusterID string, request *platformv1.WorkerRuntimePodRestartRequest) (*platformv1.WorkerRuntimePodRestartResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	response, err := r.callClusterRPCWithTimeout(ctx, clusterID, rpcKindRuntimePodRestart, payload, runtimePodRelayWaitTimeout)
	if err != nil {
		return nil, err
	}
	var value platformv1.WorkerRuntimePodRestartResponse
	if err := proto.Unmarshal(response, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// pruneBuildCacheRemote relays one BuildKit build cache prune RPC to the
// replica that owns the worker stream using the prune wait budget.
func (r *gatewayRelay) pruneBuildCacheRemote(ctx context.Context, clusterID string, request *platformv1.WorkerBuildCachePruneRequest) (*platformv1.WorkerBuildCachePruneResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	response, err := r.callClusterRPCWithTimeout(ctx, clusterID, rpcKindBuildCachePrune, payload, buildCachePruneRelayWaitTimeout)
	if err != nil {
		return nil, err
	}
	var value platformv1.WorkerBuildCachePruneResponse
	if err := proto.Unmarshal(response, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// triggerPlatformUpgradeRemote relays one platform self-upgrade RPC to the
// replica that owns the worker stream using the upgrade wait budget.
func (r *gatewayRelay) triggerPlatformUpgradeRemote(ctx context.Context, clusterID string, request *platformv1.WorkerPlatformUpgradeRequest) (*platformv1.WorkerPlatformUpgradeResponse, error) {
	payload, err := proto.Marshal(request)
	if err != nil {
		return nil, err
	}
	response, err := r.callClusterRPCWithTimeout(ctx, clusterID, rpcKindPlatformUpgrade, payload, platformUpgradeRelayWaitTimeout)
	if err != nil {
		return nil, err
	}
	var value platformv1.WorkerPlatformUpgradeResponse
	if err := proto.Unmarshal(response, &value); err != nil {
		return nil, err
	}
	return &value, nil
}

// sendRemoteExecCommand relays one container web-terminal command to the
// replica that owns the worker stream. OPEN registers the browser-side
// output listener before the command is published so no worker frame can
// arrive before the subscriber exists; a channel without receivers means
// the worker is unreachable and fails closed.
func (r *gatewayRelay) sendRemoteExecCommand(ctx context.Context, clusterID string, command *platformv1.WorkerExecCommand) error {
	if command.GetKind() == "OPEN" && r.gateway.config.OnExecOutput == nil {
		return workerprotocol.ErrIdentity
	}
	payload, err := proto.Marshal(command)
	if err != nil {
		return err
	}
	var listener *remoteExecListener
	if command.GetKind() == "OPEN" {
		if listener, err = r.registerRemoteExecListener(clusterID, command.GetSessionId()); err != nil {
			return err
		}
	}
	publishCtx, cancel := context.WithTimeout(ctx, relayPublishTimeout)
	receivers, publishErr := r.client.Publish(publishCtx, clusterExecChannel(clusterID), payload).Result()
	cancel()
	if publishErr != nil || receivers == 0 {
		if listener != nil {
			listener.teardown()
		}
		return workerprotocol.ErrIdentity
	}
	if command.GetKind() == "CLOSE" {
		r.teardownRemoteExecListener(command.GetSessionId())
	}
	return nil
}

// registerRemoteExecListener subscribes to one remote terminal session's
// output channel and confirms the subscription before returning.
func (r *gatewayRelay) registerRemoteExecListener(clusterID, sessionID string) (*remoteExecListener, error) {
	r.mu.Lock()
	if r.closed || r.remoteExec[sessionID] != nil {
		r.mu.Unlock()
		return nil, workerprotocol.ErrIdentity
	}
	r.wg.Add(1)
	r.mu.Unlock()
	registered := false
	defer func() {
		if !registered {
			r.wg.Done()
		}
	}()
	// pubsub.Close is what actually unblocks go-redis' internal reader; the
	// lifetime cancel only doubles the shutdown signal for this listener.
	subCtx, cancelSub := context.WithTimeout(r.ctx, relaySubscribeTimeout)
	_, cancel := context.WithCancel(r.ctx)
	pubsub := r.client.Subscribe(subCtx, execOutputChannel(sessionID))
	_, receiveErr := pubsub.Receive(subCtx)
	cancelSub()
	if receiveErr != nil {
		_ = pubsub.Close()
		cancel()
		return nil, receiveErr
	}
	listener := &remoteExecListener{clusterID: clusterID, sessionID: sessionID, pubsub: pubsub, cancel: cancel, messages: pubsub.Channel()}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		listener.teardown()
		return nil, workerprotocol.ErrIdentity
	}
	r.remoteExec[sessionID] = listener
	r.mu.Unlock()
	registered = true
	go r.runRemoteExecListener(listener)
	return listener, nil
}

// runRemoteExecListener forwards remote terminal output to the local
// terminal broker until the session ends (EXIT/ERROR), the broker closes,
// the terminal closes, or the idle safety cap expires.
func (r *gatewayRelay) runRemoteExecListener(listener *remoteExecListener) {
	defer r.wg.Done()
	defer listener.teardown()
	defer r.removeRemoteExecListener(listener)
	forward := r.gateway.config.OnExecOutput
	idle := time.NewTimer(remoteExecIdleCap)
	defer idle.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-idle.C:
			return
		case message, ok := <-listener.messages:
			if !ok {
				return
			}
			idle.Reset(remoteExecIdleCap)
			var out platformv1.WorkerExecOutput
			if proto.Unmarshal([]byte(message.Payload), &out) != nil {
				return
			}
			if forward != nil {
				if err := forward(&out); err != nil {
					// The broker rejected the frame (browser session gone);
					// stop relaying instead of spinning until the idle cap.
					return
				}
			}
			if out.GetKind() == "EXIT" || out.GetKind() == "ERROR" {
				return
			}
		}
	}
}

func (r *gatewayRelay) removeRemoteExecListener(listener *remoteExecListener) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.remoteExec[listener.sessionID] == listener {
		delete(r.remoteExec, listener.sessionID)
	}
}

func (r *gatewayRelay) teardownRemoteExecListener(sessionID string) {
	r.mu.Lock()
	listener := r.remoteExec[sessionID]
	r.mu.Unlock()
	if listener != nil {
		// Idempotent; the tracked goroutine removes it from the map.
		listener.teardown()
	}
}

func (r *gatewayRelay) teardownRemoteExecListenersForCluster(clusterID string) {
	r.mu.Lock()
	listeners := make([]*remoteExecListener, 0, 4)
	for _, listener := range r.remoteExec {
		if listener.clusterID == clusterID {
			listeners = append(listeners, listener)
		}
	}
	r.mu.Unlock()
	for _, listener := range listeners {
		listener.teardown()
	}
}
