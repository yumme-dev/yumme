package clientcli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
)

// execMockState records what the terminal mock observed from the CLI side.
type execMockState struct {
	mu         sync.Mutex
	authHeader string
	query      urlValues
	stdin      []byte
	stdinMiss  bool
}

type urlValues map[string][]string

func (v urlValues) get(key string) string {
	if values, ok := v[key]; ok && len(values) > 0 {
		return values[0]
	}
	return ""
}

// terminalUpgrader builds an httptest server speaking the exact
// internal/transport/terminal WebSocket protocol.
func terminalUpgrader(t *testing.T, state *execMockState, drive func(conn *websocket.Conn)) *httptest.Server {
	t.Helper()
	upgrader := websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		state.authHeader = r.Header.Get("Authorization")
		query := urlValues{}
		for key, values := range r.URL.Query() {
			query[key] = values
		}
		state.query = query
		state.mu.Unlock()
		if r.URL.Path != "/ws/workspaces/w1/apps/a1/terminal" {
			http.NotFound(w, r)
			return
		}
		if state.authHeader != "Bearer exec-token" {
			http.Error(w, `{"code":"unauthenticated","message":"请先登录"}`, http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		drive(conn)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestExecWebSocketRoundTrip(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "exec-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	state := &execMockState{}
	server := terminalUpgrader(t, state, func(conn *websocket.Conn) {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"ready","sessionId":"term_1"}`))
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("hello from pod\n"))
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if messageType != websocket.BinaryMessage {
			t.Errorf("expected binary stdin frame, got %d", messageType)
			return
		}
		state.mu.Lock()
		state.stdin = data
		state.mu.Unlock()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"exit","sessionId":"term_1","exitCode":7,"message":""}`))
	})
	out, _, err := runCLIStdin(context.Background(), configDir(t), server.URL, "echo hi\n", "exec", "--env", "prod", "--deployment", "canary", "--pod", "pod-1", "--container", "main", "--shell", "sh")
	if err == nil {
		t.Fatalf("exec must propagate exit code 7, got nil error")
	}
	if ExitCode(err) != 7 {
		t.Fatalf("expected exit code 7, got %d (%v)", ExitCode(err), err)
	}
	if !strings.Contains(out, "hello from pod") {
		t.Fatalf("stdout not forwarded: %q", out)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if string(state.stdin) != "echo hi\n" {
		t.Fatalf("stdin not forwarded: %q", state.stdin)
	}
	if state.query.get("shell") != "sh" || state.query.get("environment_id") != "prod" || state.query.get("deployment") != "canary" || state.query.get("pod") != "pod-1" || state.query.get("container") != "main" {
		t.Fatalf("unexpected query params: %v", state.query)
	}
	if state.query.get("cols") == "" || state.query.get("rows") == "" {
		t.Fatalf("missing size params: %v", state.query)
	}
}

func TestExecExitZeroAndDefaults(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "exec-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	state := &execMockState{}
	server := terminalUpgrader(t, state, func(conn *websocket.Conn) {
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("done\n"))
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"exit","sessionId":"term_2","exitCode":0}`))
	})
	out, _, err := runCLIStdin(context.Background(), configDir(t), server.URL, "exit\n", "exec")
	if err != nil {
		t.Fatalf("exit code 0 must succeed: %v", err)
	}
	if !strings.Contains(out, "done") {
		t.Fatalf("stdout not forwarded: %q", out)
	}
	if state.query.get("shell") != "sh" || state.query.get("cols") != "80" || state.query.get("rows") != "24" {
		t.Fatalf("pipe mode defaults wrong: %v", state.query)
	}
}

func TestExecErrorFrameAndInvalidShell(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "exec-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	state := &execMockState{}
	server := terminalUpgrader(t, state, func(conn *websocket.Conn) {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","sessionId":"term_3","message":"WORKER_OFFLINE"}`))
	})
	_, _, err := runCLIStdin(context.Background(), configDir(t), server.URL, "", "exec")
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("error frame must exit 1, got %v", err)
	}
	if !strings.Contains(err.Error(), "WORKER_OFFLINE") {
		t.Fatalf("worker reason not surfaced: %v", err)
	}
	// Invalid shell values are rejected client-side with exit 2.
	if _, _, err = runCLIStdin(context.Background(), configDir(t), server.URL, "", "exec", "--shell", "zsh"); err == nil || ExitCode(err) != 2 {
		t.Fatalf("invalid shell must exit 2, got %v", err)
	}
}

func TestExecRejectedHandshake(t *testing.T) {
	t.Setenv("YUMME_TOKEN", "wrong-token")
	t.Setenv("YUMME_WORKSPACE", "w1")
	t.Setenv("YUMME_APPLICATION", "a1")
	state := &execMockState{}
	server := terminalUpgrader(t, state, func(conn *websocket.Conn) { t.Fatal("must not upgrade") })
	_, _, err := runCLIStdin(context.Background(), configDir(t), server.URL, "", "exec")
	if err == nil || ExitCode(err) != 3 {
		t.Fatalf("401 must map to UNAUTHENTICATED exit 3, got %v", err)
	}
	// The token travels in the Authorization header only; the error output
	// must not echo it.
	if _, diag, _ := runCLIStdin(context.Background(), configDir(t), server.URL, "", "exec"); strings.Contains(diag, "wrong-token") {
		t.Fatalf("token leaked into diagnostics")
	}
}
