package tunnel

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/security"
	"github.com/yumme-dev/yumme/internal/lib/tunnelproto"
)

// Tunnel command and output kinds, mirroring api/platform/v1/worker.proto.
const (
	KindOpen  = "OPEN"
	KindFrame = "FRAME"
	KindClose = "CLOSE"

	KindOpened = "OPENED"
	KindClosed = "CLOSED"
	KindError  = "ERROR"
)

// Structured audit event names emitted via Auditor.RecordTunnelEvent.
// Frame payloads and secrets are never passed to the auditor.
const (
	EventOpened = "tunnel.opened"
	EventDenied = "tunnel.denied"
	EventClosed = "tunnel.closed"
)

// Session close reasons.
const (
	ReasonClosed        = "CLOSED"
	ReasonDisconnected  = "DISCONNECTED"
	ReasonIdleTimeout   = "IDLE_TIMEOUT"
	ReasonOpenFailed    = "OPEN_FAILED"
	ReasonBroken        = "BROKEN"
	ReasonBackpressure  = "BACKPRESSURE"
	ReasonShutdown      = "SHUTDOWN"
	ReasonWorkerOffline = "WORKER_OFFLINE"
	ReasonReauthDenied  = "REAUTH_DENIED"
	ReasonError         = "ERROR"
)

// Broker defaults and bounds.
const (
	DefaultMaxSessions    = 16
	DefaultIdleTimeout    = 15 * time.Minute
	DefaultReauthInterval = 30 * time.Second

	outboundBuffer         = 256
	auditTimeout           = 5 * time.Second
	reauthTimeout          = 5 * time.Second
	openTimeout            = 15 * time.Second
	writeTimeout           = 10 * time.Second
	controlDeliveryTimeout = 2 * time.Second
	// maxInboundFrameBytes bounds a single client WebSocket frame above
	// tunnelproto.MaxWireFrameSize so valid frames pass and hostile frames
	// cannot balloon control-plane memory.
	maxInboundFrameBytes = 64 << 10
)

var (
	// ErrCapacity reports that MaxSessions has been reached.
	ErrCapacity = errors.New("tunnel session limit reached")
	// ErrClosed reports that the broker is shutting down.
	ErrClosed = errors.New("tunnel broker closed")
)

func init() {
	if maxInboundFrameBytes < tunnelproto.MaxWireFrameSize {
		panic("tunnel maxInboundFrameBytes must cover tunnelproto.MaxWireFrameSize")
	}
}

// Target identifies the resolved tunnel destination for one session.
type Target struct {
	ClusterID       string
	WorkspaceID     string
	ApplicationID   string
	SpaceSlug       string
	AppName         string
	EnvironmentSlug string
	DeploymentName  string
	Port            int32
}

// TargetResolver enforces authorization.RuntimeWrite + authscope.ScopeAppSecret
// before upgrade and periodically during live sessions.
type TargetResolver interface {
	ResolveTunnelTarget(ctx context.Context, principal authorization.Principal, workspaceID, appID, envIDOrSlug, deploymentSlug string, port int32) (Target, error)
	ReauthorizeTunnel(ctx context.Context, principal authorization.Principal, target Target) error
}

// TunnelTransport delivers tunnel commands onto the worker stream (or across
// replicas through workergateway).
type TunnelTransport interface {
	Open(ctx context.Context, clusterID string, cmd *platformv1.WorkerTunnelCommand) error
	SendFrame(ctx context.Context, clusterID, sessionID string, frame []byte) error
	Close(ctx context.Context, clusterID, sessionID string) error
}

// Auditor records tunnel lifecycle events (never frame payloads or secrets).
type Auditor interface {
	RecordTunnelEvent(ctx context.Context, event string, principal authorization.Principal, workspaceID, appID, sessionID, reason string)
}

// BrokerConfig configures session limits, idle timeout, and periodic
// re-authorization cadence.
type BrokerConfig struct {
	MaxSessions    int
	IdleTimeout    time.Duration
	ReauthInterval time.Duration
}

// Broker owns active in-memory tunnel sessions and routes worker outputs to
// the matching client WebSocket.
type Broker struct {
	transport      TunnelTransport
	auditor        Auditor
	maxSessions    int
	idleTimeout    time.Duration
	reauthInterval time.Duration

	mu       sync.Mutex
	closed   bool
	sessions map[string]*bridgeSession
}

type bridgeSession struct {
	broker    *Broker
	id        string
	principal authorization.Principal
	target    Target
	idle      time.Duration

	ctx       context.Context
	cancel    context.CancelFunc
	inbound   chan *platformv1.WorkerTunnelOutput
	readyCh   chan struct{}
	readyOnce sync.Once
	endOnce   sync.Once
	done      chan struct{}
	reasonMu  sync.Mutex
	reason    string

	opened bool
	ended  bool

	conn    *websocket.Conn
	writeMu sync.Mutex
}

// NewBroker validates options and returns an empty tunnel session broker.
func NewBroker(config BrokerConfig, transport TunnelTransport, auditor Auditor) (*Broker, error) {
	if transport == nil {
		return nil, errors.New("tunnel broker requires a tunnel transport")
	}
	if auditor == nil {
		return nil, errors.New("tunnel broker requires an auditor")
	}
	maxSessions := config.MaxSessions
	if maxSessions == 0 {
		maxSessions = DefaultMaxSessions
	}
	if maxSessions < 1 {
		return nil, fmt.Errorf("tunnel broker MaxSessions must be positive, got %d", maxSessions)
	}
	idleTimeout := config.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = DefaultIdleTimeout
	}
	if idleTimeout < 0 {
		return nil, fmt.Errorf("tunnel broker IdleTimeout must be positive, got %s", idleTimeout)
	}
	reauthInterval := config.ReauthInterval
	if reauthInterval == 0 {
		reauthInterval = DefaultReauthInterval
	}
	if reauthInterval < 0 {
		return nil, fmt.Errorf("tunnel broker ReauthInterval must be positive, got %s", reauthInterval)
	}
	return &Broker{
		transport:      transport,
		auditor:        auditor,
		maxSessions:    maxSessions,
		idleTimeout:    idleTimeout,
		reauthInterval: reauthInterval,
		sessions:       make(map[string]*bridgeSession),
	}, nil
}

// IdleTimeout exposes the configured idle timeout.
func (b *Broker) IdleTimeout() time.Duration { return b.idleTimeout }

// ReauthInterval exposes the configured periodic re-authorization interval.
func (b *Broker) ReauthInterval() time.Duration { return b.reauthInterval }

// ActiveSessions reports the number of currently active sessions.
func (b *Broker) ActiveSessions() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sessions)
}

// Reserve validates capacity and registers a session before WS upgrade.
func (b *Broker) Reserve(principal authorization.Principal, target Target) (*bridgeSession, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrClosed
	}
	if len(b.sessions) >= b.maxSessions {
		return nil, ErrCapacity
	}
	sessionID, err := security.NewID("tun")
	if err != nil {
		return nil, fmt.Errorf("tunnel session id: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	session := &bridgeSession{
		broker:    b,
		id:        sessionID,
		principal: principal,
		target:    target,
		idle:      b.idleTimeout,
		ctx:       ctx,
		cancel:    cancel,
		inbound:   make(chan *platformv1.WorkerTunnelOutput, outboundBuffer),
		readyCh:   make(chan struct{}),
		done:      make(chan struct{}),
	}
	b.sessions[sessionID] = session
	return session, nil
}

// Abandon releases a reserved session whose WebSocket upgrade failed.
func (b *Broker) Abandon(session *bridgeSession) {
	session.setReason("DENIED_UPGRADE")
	b.end(session, false)
}

// DeliverOutput routes one WorkerTunnelOutput from the worker gateway to the
// matching client WebSocket session.
func (b *Broker) DeliverOutput(out *platformv1.WorkerTunnelOutput) error {
	if out == nil || out.SessionId == "" {
		return nil
	}
	b.mu.Lock()
	session := b.sessions[out.SessionId]
	b.mu.Unlock()
	if session == nil {
		return nil
	}
	switch out.Kind {
	case KindOpened, KindClosed, KindError, KindFrame:
		// Tunnel frames are strictly ordered and lossless: never drop one
		// silently on a full buffer. Deliver within a bounded window; on
		// timeout terminate the session cleanly instead of wedging the gateway.
		select {
		case session.inbound <- out:
		case <-session.done:
		case <-time.After(controlDeliveryTimeout):
			session.setReason(ReasonBackpressure)
			b.end(session, true)
		}
	default:
		// Ignore unknown kinds cleanly.
	}
	return nil
}

// HandleClusterDisconnect immediately terminates all live sessions bound to
// clusterID with WORKER_OFFLINE.
func (b *Broker) HandleClusterDisconnect(clusterID string) {
	b.mu.Lock()
	var targets []*bridgeSession
	for _, session := range b.sessions {
		if session.target.ClusterID == clusterID {
			session.setReason(ReasonWorkerOffline)
			targets = append(targets, session)
		}
	}
	b.mu.Unlock()
	for _, session := range targets {
		session.cancel()
		b.end(session, true)
	}
}

// CloseAll terminates every live session on control-plane shutdown.
func (b *Broker) CloseAll() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	sessions := make([]*bridgeSession, 0, len(b.sessions))
	for _, session := range b.sessions {
		session.setReason(ReasonShutdown)
		sessions = append(sessions, session)
	}
	b.mu.Unlock()
	for _, session := range sessions {
		session.cancel()
		b.end(session, true)
	}
}

// Run drives one upgraded tunnel session: sends OPEN, starts the periodic
// re-authorization ticker, pumps binary tunnelproto frames bidirectionally,
// and closes + audits on teardown.
func (b *Broker) Run(session *bridgeSession, conn *websocket.Conn, resolver TargetResolver) {
	conn.SetReadLimit(maxInboundFrameBytes)
	b.mu.Lock()
	if b.closed || session.ended {
		b.mu.Unlock()
		_ = conn.Close()
		return
	}
	session.conn = conn
	b.mu.Unlock()

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		session.writeLoop()
	}()

	reauthDone := make(chan struct{})
	go func() {
		defer close(reauthDone)
		session.reauthLoop(resolver)
	}()

	if err := b.transport.Open(session.ctx, session.target.ClusterID, session.openCommand()); err != nil {
		session.setReason(ReasonOpenFailed)
	} else {
		b.mu.Lock()
		session.opened = true
		b.mu.Unlock()
		// Wait for the worker to confirm KindOpened before starting readLoop()
		// so immediate client frames cannot race kubetunnel pod resolution.
		openTimer := time.NewTimer(openTimeout)
		select {
		case <-session.readyCh:
			if !openTimer.Stop() {
				select {
				case <-openTimer.C:
				default:
				}
			}
			auditCtx, cancel := context.WithTimeout(context.Background(), auditTimeout)
			b.auditor.RecordTunnelEvent(auditCtx, EventOpened, session.principal, session.target.WorkspaceID, session.target.ApplicationID, session.id, "")
			cancel()
			session.readLoop()
		case <-session.done:
			openTimer.Stop()
		case <-session.ctx.Done():
			openTimer.Stop()
		case <-openTimer.C:
			session.setReason(ReasonOpenFailed)
		}
	}

	b.end(session, true)
	<-writerDone
	<-reauthDone
}

func (b *Broker) end(session *bridgeSession, emitAudit bool) {
	session.endOnce.Do(func() {
		b.mu.Lock()
		session.ended = true
		conn := session.conn
		opened := session.opened
		delete(b.sessions, session.id)
		b.mu.Unlock()

		session.cancel()
		close(session.done)
		if conn != nil {
			_ = conn.Close()
		}
		if opened {
			_ = b.transport.Close(context.Background(), session.target.ClusterID, session.id)
		}
		if emitAudit {
			auditCtx, cancel := context.WithTimeout(context.Background(), auditTimeout)
			defer cancel()
			b.auditor.RecordTunnelEvent(auditCtx, EventClosed, session.principal, session.target.WorkspaceID, session.target.ApplicationID, session.id, session.reasonValue())
		}
	})
}

func (s *bridgeSession) openCommand() *platformv1.WorkerTunnelCommand {
	return &platformv1.WorkerTunnelCommand{
		SessionId:       s.id,
		Kind:            KindOpen,
		WorkspaceId:     s.target.WorkspaceID,
		ApplicationId:   s.target.ApplicationID,
		SpaceSlug:       s.target.SpaceSlug,
		AppName:         s.target.AppName,
		EnvironmentSlug: s.target.EnvironmentSlug,
		DeploymentName:  s.target.DeploymentName,
		TargetPort:      s.target.Port,
	}
}

func (s *bridgeSession) reauthLoop(resolver TargetResolver) {
	if resolver == nil {
		return
	}
	ticker := time.NewTicker(s.broker.reauthInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if !s.principal.HasScope(authscope.ScopeAppSecret) {
				s.shutdown(ReasonReauthDenied)
				return
			}
			checkCtx, cancel := context.WithTimeout(s.ctx, reauthTimeout)
			err := resolver.ReauthorizeTunnel(checkCtx, s.principal, s.target)
			cancel()
			if err != nil {
				s.shutdown(ReasonReauthDenied)
				return
			}
		}
	}
}

func (s *bridgeSession) writeLoop() {
	for {
		select {
		case out := <-s.inbound:
			switch out.Kind {
			case KindOpened:
				s.refreshReadDeadline()
				s.readyOnce.Do(func() { close(s.readyCh) })
			case KindFrame:
				s.refreshReadDeadline()
				if err := s.writeBinary(out.Frame); err != nil {
					s.shutdown(ReasonBroken)
					return
				}
			case KindClosed:
				reason := out.ErrorCode
				if reason == "" {
					reason = ReasonClosed
				}
				s.shutdown(reason)
				return
			case KindError:
				reason := out.ErrorCode
				if reason == "" {
					reason = ReasonError
				}
				s.shutdown(reason)
				return
			}
		case <-s.done:
			return
		}
	}
}

func (s *bridgeSession) readLoop() {
	for {
		if err := s.conn.SetReadDeadline(time.Now().Add(s.idle)); err != nil {
			s.shutdown(ReasonBroken)
			return
		}
		messageType, data, err := s.conn.ReadMessage()
		if err != nil {
			var netErr netError
			if errors.As(err, &netErr) && netErr.Timeout() {
				s.setReason(ReasonIdleTimeout)
			} else {
				s.setReason(ReasonDisconnected)
			}
			return
		}
		if messageType != websocket.BinaryMessage {
			s.shutdown(ReasonBroken)
			return
		}
		s.refreshReadDeadline()
		if err := s.broker.transport.SendFrame(s.ctx, s.target.ClusterID, s.id, data); err != nil {
			s.shutdown(ReasonBroken)
			return
		}
	}
}

func (s *bridgeSession) shutdown(reason string) {
	s.setReason(reason)
	s.cancel()
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

func (s *bridgeSession) refreshReadDeadline() {
	if s.conn == nil {
		return
	}
	_ = s.conn.SetReadDeadline(time.Now().Add(s.idle))
}

func (s *bridgeSession) writeBinary(data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.conn == nil {
		return errors.New("tunnel connection not open")
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return s.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (s *bridgeSession) setReason(reason string) {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	if s.reason == "" {
		s.reason = reason
	}
}

func (s *bridgeSession) reasonValue() string {
	s.reasonMu.Lock()
	defer s.reasonMu.Unlock()
	if s.reason == "" {
		return ReasonClosed
	}
	return s.reason
}

type netError interface{ Timeout() bool }
