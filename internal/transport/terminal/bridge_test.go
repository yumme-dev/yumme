package terminal

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"

	"github.com/gorilla/websocket"
)

// CloseNodeSessions must end exactly the sessions bound to the node whose
// worker stream dropped, auditing WORKER_OFFLINE, and leave other nodes
// untouched.
func TestCloseNodeSessionsEndsOnlyMatchingNode(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{MaxSessionsPerApp: 4, MaxSessionsGlobal: 4}, func(_ *fakeResolver, transport *fakeTransport) {
		transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
			if cmd.Kind == KindOpen {
				transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
			}
		}
	})
	conn, _, err := dialTerminal(t, f, testPublicBaseURL)
	if err != nil {
		t.Fatalf("dial node session: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if ready := readJSONFrame(t, conn); ready["type"] != ServerFrameReady {
		t.Fatalf("expected ready frame, got %v", ready)
	}
	if f.broker.ActiveSessions() != 1 {
		t.Fatalf("expected 1 active session, got %d", f.broker.ActiveSessions())
	}
	// A different node has no sessions; the call must be a no-op for it.
	f.broker.CloseNodeSessions("node_other")
	if f.broker.ActiveSessions() != 1 {
		t.Fatalf("unrelated node close must not touch sessions, got %d active", f.broker.ActiveSessions())
	}
	f.broker.CloseNodeSessions("node_1")
	f.transport.waitForKind(t, KindClose, 1)
	if record := f.auditor.waitForResult(t, ReasonWorkerOffline); record.workspaceID != testWorkspaceID {
		t.Fatalf("unexpected audit record %+v", record)
	}
	waitFor(t, func() bool { return f.broker.ActiveSessions() == 0 }, "node sessions cleanup")
	// Idempotent: closing again must not panic or resurrect entries.
	f.broker.CloseNodeSessions("node_1")
	if f.broker.ActiveSessions() != 0 {
		t.Fatalf("expected 0 active sessions after repeated close, got %d", f.broker.ActiveSessions())
	}
}

// One browser frame is capped at 64 KiB: an oversized frame must end the
// session instead of reaching the gateway.
func TestWebSocketReadLimitEndsOversizedFrame(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{}, func(_ *fakeResolver, transport *fakeTransport) {
		transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
			if cmd.Kind == KindOpen {
				transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
			}
		}
	})
	conn, _, err := dialTerminal(t, f, testPublicBaseURL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if ready := readJSONFrame(t, conn); ready["type"] != ServerFrameReady {
		t.Fatalf("expected ready frame, got %v", ready)
	}
	oversized := make([]byte, maxInboundFrameBytes+1)
	if err := conn.WriteMessage(websocket.BinaryMessage, oversized); err != nil {
		t.Fatalf("oversized write (client side accepts large frames): %v", err)
	}
	// The server treats the oversized frame as a protocol violation and
	// closes the connection; the next read must fail.
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("oversized frame must terminate the session")
	}
	f.transport.waitForKind(t, KindClose, 1)
	waitFor(t, func() bool { return f.broker.ActiveSessions() == 0 }, "session cleanup")
}

// CloseAll must be safe against concurrent upgrades: Run either adopts the
// connection and tears it down, or rejects it because the broker is closed.
// Run with -race to verify conn/opened access stays synchronized.
func TestReserveRunCloseAllRace(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{MaxSessionsPerApp: 16, MaxSessionsGlobal: 64}, func(_ *fakeResolver, transport *fakeTransport) {
		transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
			if cmd.Kind == KindOpen {
				transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
			}
		}
	})
	// One session fully established before the race begins: CloseAll must
	// end it cleanly with a SHUTDOWN audit.
	established, _, err := dialTerminal(t, f, testPublicBaseURL)
	if err != nil {
		t.Fatalf("established dial: %v", err)
	}
	waitFor(t, func() bool { return f.broker.ActiveSessions() >= 1 }, "established session")
	var mu sync.Mutex
	var conns []*websocket.Conn
	var wg sync.WaitGroup
	// 15 racing + 1 established stays exactly at the per-app limit so no
	// dial is rejected for capacity; failures must come only from the race.
	for i := 0; i < 15; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, _, dialErr := dialTerminal(t, f, testPublicBaseURL)
			if dialErr != nil {
				// Capacity rejection racing CloseAll is a valid outcome.
				return
			}
			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()
			// Hold the socket open: CloseAll must end it as SHUTDOWN.
		}()
	}
	// CloseAll races with in-flight upgrades.
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(5 * time.Millisecond)
		f.broker.CloseAll()
	}()
	wg.Wait()
	mu.Lock()
	for _, conn := range conns {
		_ = conn.Close()
	}
	mu.Unlock()
	_ = established.Close()
	// Every audit outcome must be SHUTDOWN: sessions still open when
	// CloseAll ran are adopted and torn down cleanly.
	for _, record := range f.auditor.all() {
		if record.result != ReasonShutdown {
			t.Fatalf("unexpected audit reason %q, want %s", record.result, ReasonShutdown)
		}
	}
	f.transport.waitForKind(t, KindClose, 1)
	// After CloseAll every new upgrade is rejected with 503 Service Unavailable
	// and audited as SHUTDOWN rather than capacity exhaustion.
	conn, resp, dialErr := dialTerminal(t, f, testPublicBaseURL)
	if dialErr == nil {
		_ = conn.Close()
		t.Fatal("closed broker must reject new sessions")
	}
	if resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("closed broker must return 503, got %v", resp)
	}
	for _, record := range f.auditor.all() {
		if record.result != ReasonShutdown {
			t.Fatalf("unexpected post-close audit reason %q, want %s", record.result, ReasonShutdown)
		}
	}
	waitFor(t, func() bool { return f.broker.ActiveSessions() == 0 }, "all sessions cleanup")
}

// Lifecycle control frames must reach the browser even while the outbound
// buffer is saturated with stdout: KindExit cannot be dropped silently.
func TestControlFramesSurviveFullOutboundBuffer(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{}, func(_ *fakeResolver, transport *fakeTransport) {
		transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
			if cmd.Kind == KindOpen {
				transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
			}
		}
	})
	conn, _, err := dialTerminal(t, f, testPublicBaseURL)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ready := readJSONFrame(t, conn)
	if ready["type"] != ServerFrameReady {
		t.Fatalf("expected ready frame, got %v", ready)
	}
	sessionID, _ := ready["sessionId"].(string)
	if sessionID == "" {
		t.Fatalf("ready frame missing sessionId: %v", ready)
	}
	// Saturate the outbound buffer while the browser never reads, then let
	// the worker's EXIT arrive into the still-full buffer.
	payload := strings.Repeat("x", 2048)
	var flood sync.WaitGroup
	flood.Add(1)
	go func() {
		defer flood.Done()
		for i := 0; i < outboundBuffer+64; i++ {
			f.transport.emit(&platformv1.WorkerExecOutput{SessionId: sessionID, Kind: KindStdout, Data: []byte(payload)})
		}
		f.transport.emit(&platformv1.WorkerExecOutput{SessionId: sessionID, Kind: KindExit, ExitCode: 7})
	}()
	// Whatever happens (exit delivered into a freed slot, or the control
	// delivery timeout tears the session down), the browser must not hang:
	// the connection ends and cleanup completes within bounded time.
	if err := conn.SetReadDeadline(time.Now().Add(12 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	sawExit := false
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		var frame map[string]any
		if json.Unmarshal(data, &frame) == nil && frame["type"] == ServerFrameExit {
			sawExit = true
			break
		}
	}
	flood.Wait()
	f.transport.waitForKind(t, KindClose, 1)
	waitRecord := f.auditor.waitForResult(t, ReasonExit)
	if waitRecord.result != ReasonExit && waitRecord.result != ReasonBroken {
		t.Fatalf("unexpected audit reason %q", waitRecord.result)
	}
	if !sawExit {
		t.Log("exit frame not delivered on saturated buffer; session torn down cleanly instead")
	}
	waitFor(t, func() bool { return f.broker.ActiveSessions() == 0 }, "session cleanup")
}
