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
	ReasonExit         = "EXIT"
	ReasonDisconnected = "DISCONNECTED"
	ReasonIdleTimeout  = "IDLE_TIMEOUT"
	ReasonOpenFailed   = "OPEN_FAILED"
	ReasonBroken       = "BROKEN"
	ReasonShutdown     = "SHUTDOWN"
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
)

// Terminal size clamp bounds shared with the worker runner.
const (
	TerminalMaxCols = 500
	TerminalMaxRows = 500
)

// ErrCapacity reports the per-application or global session limit is reached.
var ErrCapacity = errors.New("terminal session limit reached")

// Target identifies the exec destination resolved for one browser session.
type Target struct {
	// NodeID is the enrolled worker node running the application pod.
	NodeID        string
	WorkspaceID   string
	ApplicationID string
	SpaceSlug     string
	AppName       string
}

// TargetResolver performs workspace/application lookup plus RBAC
// (authorization.RuntimeWrite) and returns the worker node hosting the pod.
// It maps authorization errors onto ErrUnauthenticated/ErrDenied/ErrNotFound.
type TargetResolver interface {
	ResolveTerminalTarget(ctx context.Context, principal authorization.Principal, workspaceID, appID string) (Target, error)
}

// ExecTransport sends a WorkerExecCommand onto the worker mTLS stream.
type ExecTransport interface {
	SendExecCommand(ctx context.Context, nodeID string, cmd *platformv1.WorkerExecCommand) error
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
	opened   bool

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
	select {
	case session.inbound <- out:
	case <-session.done:
	default:
		// Bounded buffer full: drop this frame instead of blocking the
		// gateway receive loop; the session keeps draining older frames.
	}
	return nil
}

// CloseAll terminates every live session; called on control plane shutdown.
func (b *Broker) CloseAll() {
	b.mu.Lock()
	sessions := make([]*bridgeSession, 0, len(b.sessions))
	for _, session := range b.sessions {
		sessions = append(sessions, session)
	}
	b.mu.Unlock()
	for _, session := range sessions {
		session.setReason(ReasonShutdown)
		session.cancel()
		if session.conn != nil {
			_ = session.conn.Close()
		}
		b.end(session)
	}
}

// Run drives the relay after a successful WebSocket upgrade: sends OPEN,
// pumps browser→worker commands, worker→browser frames, and finishes with
// CLOSE plus audit. It blocks until the session ends.
func (b *Broker) Run(session *bridgeSession, conn *websocket.Conn) {
	session.conn = conn
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		session.writeLoop()
	}()

	if err := b.transport.SendExecCommand(session.ctx, session.target.NodeID, session.openCommand()); err != nil {
		session.setReason(ReasonOpenFailed)
		_ = session.writeJSON(&serverFrame{Type: ServerFrameError, SessionId: session.id, Message: "WORKER_OFFLINE"})
	} else {
		session.opened = true
		session.readLoop()
	}
	b.end(session)
	<-writerDone
}

// end performs the once-only session teardown: unregister, notify the worker,
// close the connection, and audit the outcome.
func (b *Broker) end(session *bridgeSession) {
	session.endOnce.Do(func() {
		appKey := session.target.WorkspaceID + "/" + session.target.ApplicationID
		b.mu.Lock()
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
		if session.opened {
			// Always tell the worker, even on idle timeout or client drop;
			// use a detached context so teardown survives the request.
			_ = b.transport.SendExecCommand(context.Background(), session.target.NodeID,
				&platformv1.WorkerExecCommand{SessionId: session.id, Kind: KindClose})
		}
		if session.conn != nil {
			_ = session.conn.Close()
		}
		auditCtx, cancel := context.WithTimeout(context.Background(), auditTimeout)
		defer cancel()
		b.auditor.RecordTerminalSession(auditCtx, session.principal, session.target.WorkspaceID, session.target.ApplicationID, session.reasonValue())
	})
}

func (s *bridgeSession) openCommand() *platformv1.WorkerExecCommand {
	return &platformv1.WorkerExecCommand{
		SessionId:     s.id,
		Kind:          KindOpen,
		WorkspaceId:   s.target.WorkspaceID,
		ApplicationId: s.target.ApplicationID,
		SpaceSlug:     s.target.SpaceSlug,
		AppName:       s.target.AppName,
		PodName:       s.podName,
		Container:     s.container,
		Command:       s.shell,
		Cols:          s.cols,
		Rows:          s.rows,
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
	_ = s.broker.transport.SendExecCommand(s.ctx, s.target.NodeID,
		&platformv1.WorkerExecCommand{SessionId: s.id, Kind: KindStdin, Stdin: data})
}

func (s *bridgeSession) sendResize(cols, rows int64) {
	if cols <= 0 && rows <= 0 {
		return
	}
	_ = s.broker.transport.SendExecCommand(s.ctx, s.target.NodeID, &platformv1.WorkerExecCommand{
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

// writeMessage serializes writes; gorilla/websocket supports exactly one
// concurrent writer and control frames may run concurrently.
func (s *bridgeSession) writeMessage(messageType int, data []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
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
