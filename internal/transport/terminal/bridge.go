// Package terminal bridges an authenticated browser WebSocket to the
// worker mTLS Connect stream (WorkerExecCommand / WorkerExecOutput) and, on
// the worker, to Kubernetes pods/exec. The control plane stays stateless:
// sessions live only in this package's memory, every message is relayed,
// nothing is written to disk, and every session start/end is audited.
//
// WebSocket message protocol (v0.2.0):
//
//	Client → Server:
//	  BinaryMessage          raw stdin bytes (zero overhead, xterm.js friendly)
//	  TextMessage (JSON)     {"type":"input","data":"..."}
//	                         {"type":"resize","cols":120,"rows":30}
//	Server → Client:
//	  BinaryMessage          raw pods/exec STDOUT bytes
//	  TextMessage (JSON)     {"type":"ready","sessionId":"term_..."}
//	                         {"type":"exit","sessionId":"term_...","exitCode":0,"message":""}
//	                         {"type":"error","sessionId":"term_...","message":"WORKER_OFFLINE"}
//
// "ready" is emitted when the worker reports OPENED; "exit" carries the
// worker's exit code (message holds the worker error code, e.g. FORBIDDEN
// for denied pod ownership, IDLE_TIMEOUT for the idle watchdog).
package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/security"

	"github.com/gorilla/websocket"
)

// WorkerExec stream kinds, mirroring api/platform/v1/worker.proto.
const (
	KindOpen   = "OPEN"
	KindStdin  = "STDIN"
	KindResize = "RESIZE"
	KindClose  = "CLOSE"

	KindOpened = "OPENED"
	KindStdout = "STDOUT"
	KindExit   = "EXIT"
)

// Client → Server JSON frame types.
const (
	ClientFrameInput  = "input"
	ClientFrameResize = "resize"
)

// Server → Client JSON frame types.
const (
	ServerFrameReady = "ready"
	ServerFrameExit  = "exit"
	ServerFrameError = "error"
)

// Session end reasons recorded via Auditor.RecordTerminalSession.
const (
	ReasonExit          = "EXIT"
	ReasonDisconnected  = "DISCONNECTED"
	ReasonIdleTimeout   = "IDLE_TIMEOUT"
	ReasonOpenFailed    = "OPEN_FAILED"
	ReasonBroken        = "BROKEN"
	ReasonShutdown      = "SHUTDOWN"
	ReasonWorkerOffline = "WORKER_OFFLINE"
)

// Broker defaults and hard bounds.
const (
	DefaultIdleTimeout       = 15 * time.Minute
	DefaultMaxSessionsPerApp = 4
	DefaultMaxSessionsGlobal = 64
	maxSessionsPerAppBound   = 16
	maxSessionsGlobalBound   = 256
	outboundBuffer           = 256
	auditTimeout             = 5 * time.Second
	// maxInboundFrameBytes caps one browser WebSocket frame at 64 KiB: a
	// hostile or buggy tab cannot balloon server memory or exceed the
	// gateway's 1 MiB control-stream frame ceiling.
	maxInboundFrameBytes = 64 << 10
	// writeTimeout bounds every browser write so a stalled or half-open
	// browser connection releases the write lock instead of wedging the
	// relay (and the idle watchdog) forever.
	writeTimeout = 10 * time.Second
	// controlDeliveryTimeout bounds how long a lifecycle control frame
	// (OPENED/EXIT) may wait on a full outbound buffer; past it the session
	// is torn down so a slow browser tab cannot hang until the idle watchdog.
	controlDeliveryTimeout = 2 * time.Second
)

// Terminal size clamp bounds shared with the worker runner.
const (
	TerminalMaxCols = 500
	TerminalMaxRows = 500
)

// ErrCapacity reports the per-application or global session limit is reached.
var ErrCapacity = errors.New("terminal session limit reached")

// ErrClosed reports the terminal broker is shutting down and no longer accepts
// new sessions.
var ErrClosed = errors.New("terminal broker closed")

// Target identifies the exec destination resolved for one browser session.
type Target struct {
	// ClusterID is the enrolled cluster whose worker runs the application pod.
	ClusterID       string
	WorkspaceID     string
	ApplicationID   string
	SpaceSlug       string
	AppName         string
	EnvironmentSlug string
	// DeploymentName 是目标部署槽位（归一化 slug，内置槽位为 "default"）：
	// worker 据此定位 <应用名>-<deployment_name> 工作负载。
	DeploymentName string
}

// TargetResolver performs workspace/application lookup plus RBAC
// (authorization.RuntimeWrite) and returns the cluster hosting the pod for
// the requested environment (empty selects the default environment) and
// deployment slot (empty selects the built-in default deployment).
// It maps authorization errors onto ErrUnauthenticated/ErrDenied/ErrNotFound.
type TargetResolver interface {
	ResolveTerminalTarget(ctx context.Context, principal authorization.Principal, workspaceID, appID, envIDOrSlug, deploymentSlug string) (Target, error)
}

// ExecTransport sends a WorkerExecCommand onto the worker mTLS stream.
type ExecTransport interface {
	SendExecCommand(ctx context.Context, clusterID string, cmd *platformv1.WorkerExecCommand) error
}

// Auditor records terminal session outcomes (start attempts and completions).
type Auditor interface {
	RecordTerminalSession(ctx context.Context, principal authorization.Principal, workspaceID, appID, result string)
}

// BrokerConfig bounds concurrent sessions and the idle timeout.
type BrokerConfig struct {
	IdleTimeout       time.Duration
	MaxSessionsPerApp int
	MaxSessionsGlobal int
}

// Broker tracks live terminal sessions, routes worker output to the right
// browser WebSocket, and enforces per-application and global session limits.
type Broker struct {
	transport   ExecTransport
	auditor     Auditor
	idleTimeout time.Duration
	maxPerApp   int
	maxGlobal   int

	mu       sync.Mutex
	closed   bool
	sessions map[string]*bridgeSession
	perApp   map[string]int
}

// bridgeSession is one live browser↔worker terminal relay.
type bridgeSession struct {
	broker    *Broker
	id        string
	principal authorization.Principal
	target    Target
	shell     []string
	podName   string
	container string
	cols      uint32
	rows      uint32
	idle      time.Duration

	ctx      context.Context
	cancel   context.CancelFunc
	inbound  chan *platformv1.WorkerExecOutput
	endOnce  sync.Once
	done     chan struct{}
	reasonMu sync.Mutex
	reason   string
	// opened records whether the worker accepted the session; guarded by the
	// broker lock alongside conn so teardown paths agree on the lifecycle.
	opened bool
	// ended is set inside end() under the broker lock; Run checks it to
	// avoid adopting a connection on a session that already tore down.
	ended bool

	conn    *websocket.Conn
	writeMu sync.Mutex
}

// NewBroker validates bounds and returns an empty session table.
func NewBroker(config BrokerConfig, transport ExecTransport, auditor Auditor) (*Broker, error) {
	if transport == nil {
		return nil, errors.New("terminal broker requires an exec transport")
	}
	if auditor == nil {
		return nil, errors.New("terminal broker requires an auditor")
	}
	idleTimeout := config.IdleTimeout
	if idleTimeout == 0 {
		idleTimeout = DefaultIdleTimeout
	}
	maxPerApp := config.MaxSessionsPerApp
	if maxPerApp == 0 {
		maxPerApp = DefaultMaxSessionsPerApp
	}
	maxGlobal := config.MaxSessionsGlobal
	if maxGlobal == 0 {
		maxGlobal = DefaultMaxSessionsGlobal
	}
	if maxPerApp < 1 || maxPerApp > maxSessionsPerAppBound || maxGlobal < 1 || maxGlobal > maxSessionsGlobalBound || maxPerApp > maxGlobal {
		return nil, fmt.Errorf("terminal broker bounds invalid: perApp=%d global=%d", maxPerApp, maxGlobal)
	}
	return &Broker{
		transport:   transport,
		auditor:     auditor,
		idleTimeout: idleTimeout,
		maxPerApp:   maxPerApp,
		maxGlobal:   maxGlobal,
		sessions:    make(map[string]*bridgeSession),
		perApp:      make(map[string]int),
	}, nil
}

// IdleTimeout exposes the configured idle watchdog duration.
func (b *Broker) IdleTimeout() time.Duration { return b.idleTimeout }

// ActiveSessions reports the number of live terminal sessions.
func (b *Broker) ActiveSessions() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.sessions)
}

// Reserve validates capacity and registers a session before the WebSocket
// upgrade, so limits are enforced before hijacking the HTTP connection.
func (b *Broker) Reserve(principal authorization.Principal, target Target, shell []string, podName, container string, cols, rows uint32) (*bridgeSession, error) {
	appKey := target.WorkspaceID + "/" + target.ApplicationID
	b.mu.Lock()
	defer b.mu.Unlock()
	// A broker closed by CloseAll must not register new sessions: Run would
	// reject the connection and the table entry would leak.
	if b.closed {
		return nil, ErrClosed
	}
	if len(b.sessions) >= b.maxGlobal {
		return nil, ErrCapacity
	}
	if b.perApp[appKey] >= b.maxPerApp {
		return nil, ErrCapacity
	}
	sessionID, err := security.NewID("term")
	if err != nil {
		return nil, fmt.Errorf("terminal session id: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	session := &bridgeSession{
		broker:    b,
		id:        sessionID,
		principal: principal,
		target:    target,
		shell:     shell,
		podName:   podName,
		container: container,
		cols:      cols,
		rows:      rows,
		idle:      b.idleTimeout,
		ctx:       ctx,
		cancel:    cancel,
		inbound:   make(chan *platformv1.WorkerExecOutput, outboundBuffer),
		done:      make(chan struct{}),
	}
	b.sessions[sessionID] = session
	b.perApp[appKey]++
	return session, nil
}

// Abandon releases a reserved session whose WebSocket upgrade failed. No
// worker CLOSE is sent because the session never opened.
func (b *Broker) Abandon(session *bridgeSession) {
	session.setReason("DENIED")
	b.end(session)
}

// HandleWorkerOutput routes one WorkerExecOutput from the workergateway to
// the browser session with the matching session id.
func (b *Broker) HandleWorkerOutput(out *platformv1.WorkerExecOutput) error {
	if out == nil || out.SessionId == "" {
		return nil
	}
	b.mu.Lock()
	session := b.sessions[out.SessionId]
	b.mu.Unlock()
	if session == nil {
		// Late frames after cleanup are expected (EXIT races with CLOSE);
		// ignoring them keeps the gateway stream healthy.
		return nil
	}
	switch out.Kind {
	case KindOpened, KindExit:
		// Lifecycle control frames decide the session outcome; never drop
		// them on a full buffer. Deliver with a short timeout, and end the
		// session cleanly on timeout so the browser tab cannot hang until
		// the idle watchdog.
		select {
		case session.inbound <- out:
		case <-session.done:
		case <-time.After(controlDeliveryTimeout):
			session.setReason(ReasonBroken)
			b.end(session)
		}
	default:
		select {
		case session.inbound <- out:
		case <-session.done:
		default:
			// Bounded buffer full: drop this frame instead of blocking the
			// gateway receive loop; the session keeps draining older frames.
		}
	}
	return nil
}

// CloseAll terminates every live session; called on control plane shutdown.
// Subsequent Run calls reject their connections immediately, so an upgrade
// racing with shutdown cannot leak a live relay.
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
		b.end(session)
	}
}

// CloseNodeSessions terminates every live terminal session bound to clusterID.
// Wired to workergateway.Config.OnDisconnect: when a worker's mTLS stream
// drops, its browser sessions end immediately with WORKER_OFFLINE instead of
// idling until the idle watchdog fires.
func (b *Broker) CloseNodeSessions(clusterID string) {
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
		b.end(session)
	}
}

// Run drives the relay after a successful WebSocket upgrade: sends OPEN,
// pumps browser→worker commands, worker→browser frames, and finishes with
// CLOSE plus audit. It blocks until the session ends.
func (b *Broker) Run(session *bridgeSession, conn *websocket.Conn) {
	// Cap one browser frame at 64 KiB before any read; gorilla surfaces
	// oversized frames as read errors and the session ends as DISCONNECTED.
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

	if err := b.transport.SendExecCommand(session.ctx, session.target.ClusterID, session.openCommand()); err != nil {
		session.setReason(ReasonOpenFailed)
		_ = session.writeJSON(&serverFrame{Type: ServerFrameError, SessionId: session.id, Message: "WORKER_OFFLINE"})
	} else {
		b.mu.Lock()
		session.opened = true
		b.mu.Unlock()
		session.readLoop()
	}
	b.end(session)
	<-writerDone
}

// end performs the once-only session teardown: unregister, notify the worker,
// close the connection, and audit the outcome. conn and opened are read under
// the broker lock so concurrent Reserve/Run/CloseAll/CloseNodeSessions paths
// agree on the session lifecycle.
func (b *Broker) end(session *bridgeSession) {
	session.endOnce.Do(func() {
		appKey := session.target.WorkspaceID + "/" + session.target.ApplicationID
		b.mu.Lock()
		session.ended = true
		conn := session.conn
		opened := session.opened
		if _, ok := b.sessions[session.id]; ok {
			delete(b.sessions, session.id)
			b.perApp[appKey]--
			if b.perApp[appKey] <= 0 {
				delete(b.perApp, appKey)
			}
		}
		b.mu.Unlock()
		session.cancel()
		close(session.done)
		// Closing the connection first unblocks a writeLoop stalled on a
		// half-open browser socket; the worker CLOSE below rides the live
		// worker stream and is unaffected.
		if conn != nil {
			_ = conn.Close()
		}
		if opened {
			// Always tell the worker, even on idle timeout or client drop;
			// use a detached context so teardown survives the request.
			_ = b.transport.SendExecCommand(context.Background(), session.target.ClusterID,
				&platformv1.WorkerExecCommand{SessionId: session.id, Kind: KindClose})
		}
		auditCtx, cancel := context.WithTimeout(context.Background(), auditTimeout)
		defer cancel()
		b.auditor.RecordTerminalSession(auditCtx, session.principal, session.target.WorkspaceID, session.target.ApplicationID, session.reasonValue())
	})
}

func (s *bridgeSession) openCommand() *platformv1.WorkerExecCommand {
	return &platformv1.WorkerExecCommand{
		SessionId:       s.id,
		Kind:            KindOpen,
		WorkspaceId:     s.target.WorkspaceID,
		ApplicationId:   s.target.ApplicationID,
		SpaceSlug:       s.target.SpaceSlug,
		AppName:         s.target.AppName,
		PodName:         s.podName,
		Container:       s.container,
		Command:         s.shell,
		Cols:            s.cols,
		Rows:            s.rows,
		EnvironmentSlug: s.target.EnvironmentSlug,
		DeploymentName:  s.target.DeploymentName,
	}
}

// writeLoop relays worker output to the browser WebSocket.
func (s *bridgeSession) writeLoop() {
	for {
		select {
		case out := <-s.inbound:
			switch out.Kind {
			case KindOpened:
				if writeErr := s.writeJSON(&serverFrame{Type: ServerFrameReady, SessionId: s.id}); writeErr != nil {
					s.shutdown(ReasonBroken)
					return
				}
			case KindStdout:
				s.refreshReadDeadline()
				if writeErr := s.writeMessage(websocket.BinaryMessage, out.Data); writeErr != nil {
					s.shutdown(ReasonBroken)
					return
				}
			case KindExit:
				s.setReason(ReasonExit)
				_ = s.writeJSON(&serverFrame{Type: ServerFrameExit, SessionId: s.id, ExitCode: &out.ExitCode, Message: out.ErrorCode})
				s.shutdown(ReasonExit)
				return
			default:
				// Unknown kinds are ignored; the stream stays alive.
			}
		case <-s.done:
			return
		}
	}
}

// readLoop consumes browser frames and forwards them to the worker. The read
// deadline doubles as the idle watchdog: any client or worker activity
// extends the session; total silence ends it.
func (s *bridgeSession) readLoop() {
	for {
		if deadlineErr := s.conn.SetReadDeadline(time.Now().Add(s.idle)); deadlineErr != nil {
			s.shutdown(ReasonBroken)
			return
		}
		messageType, data, err := s.conn.ReadMessage()
		if err != nil {
			var netErr netError
			if errors.As(err, &netErr) && netErr.Timeout() {
				s.setReason(ReasonIdleTimeout)
				_ = s.writeJSON(&serverFrame{Type: ServerFrameExit, SessionId: s.id, ExitCode: int32Ptr(0), Message: ReasonIdleTimeout})
			} else {
				s.setReason(ReasonDisconnected)
			}
			return
		}
		s.refreshReadDeadline()
		switch messageType {
		case websocket.BinaryMessage:
			s.sendStdin(data)
		case websocket.TextMessage:
			var frame clientFrame
			if jsonErr := json.Unmarshal(data, &frame); jsonErr != nil {
				// Ignore malformed frames; the terminal keeps streaming.
				continue
			}
			switch frame.Type {
			case ClientFrameInput:
				s.sendStdin([]byte(frame.Data))
			case ClientFrameResize:
				s.sendResize(frame.Cols, frame.Rows)
			}
		}
	}
}

func (s *bridgeSession) sendStdin(data []byte) {
	if len(data) == 0 {
		return
	}
	// Transport errors mean the worker stream is gone; EXIT/CLOSE semantics
	// are handled by the gateway, so the frame is fire-and-forget here.
	_ = s.broker.transport.SendExecCommand(s.ctx, s.target.ClusterID,
		&platformv1.WorkerExecCommand{SessionId: s.id, Kind: KindStdin, Stdin: data})
}

func (s *bridgeSession) sendResize(cols, rows int64) {
	if cols <= 0 && rows <= 0 {
		return
	}
	_ = s.broker.transport.SendExecCommand(s.ctx, s.target.ClusterID, &platformv1.WorkerExecCommand{
		SessionId: s.id, Kind: KindResize,
		Cols: uint32(clampDimension(cols, 80, TerminalMaxCols)),
		Rows: uint32(clampDimension(rows, 24, TerminalMaxRows)),
	})
}

// shutdown records the reason (first wins), cancels the relay, and drops the
// connection; the read/write loops unwind and Run performs the full teardown.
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

func (s *bridgeSession) writeJSON(frame *serverFrame) error {
	payload, err := json.Marshal(frame)
	if err != nil {
		return fmt.Errorf("marshal terminal frame: %w", err)
	}
	return s.writeMessage(websocket.TextMessage, payload)
}

// writeMessage serializes writes and bounds each one with a write deadline:
// gorilla/websocket supports exactly one concurrent writer, and a deadline
// keeps a stalled browser socket from holding the lock forever. end() also
// closes conn, which immediately unblocks an in-flight write.
func (s *bridgeSession) writeMessage(messageType int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.conn == nil {
		return errors.New("terminal connection not open")
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	return s.conn.WriteMessage(messageType, data)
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
		return ReasonExit
	}
	return s.reason
}

// clientFrame is the Client→Server JSON envelope.
type clientFrame struct {
	Type string `json:"type"`
	Data string `json:"data,omitempty"`
	Cols int64  `json:"cols,omitempty"`
	Rows int64  `json:"rows,omitempty"`
}

// serverFrame is the Server→Client JSON envelope for control events.
type serverFrame struct {
	Type      string `json:"type"`
	SessionId string `json:"sessionId,omitempty"`
	ExitCode  *int32 `json:"exitCode,omitempty"`
	Message   string `json:"message,omitempty"`
}

func int32Ptr(value int32) *int32 { return &value }

type netError interface{ Timeout() bool }

func clampDimension(value int64, fallback, maximum int64) int64 {
	if value <= 0 {
		return fallback
	}
	if value > maximum {
		return maximum
	}
	if value < 1 {
		return 1
	}
	return value
}
