package terminal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"

	"github.com/gorilla/websocket"
)

const (
	testPublicBaseURL = "https://console.example.com"
	testWorkspaceID   = "ws_1"
	testApplicationID = "app_1"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

type fakeResolver struct {
	mu             sync.Mutex
	target         Target
	err            error
	calls          int
	lastEnv        string
	lastDeployment string
}

func (r *fakeResolver) ResolveTerminalTarget(_ context.Context, principal authorization.Principal, workspaceID, appID, envIDOrSlug, deploymentSlug string) (Target, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.lastEnv = envIDOrSlug
	r.lastDeployment = deploymentSlug
	if r.err != nil {
		return Target{}, r.err
	}
	target := r.target
	if target.WorkspaceID == "" {
		slug := envIDOrSlug
		if slug == "" {
			slug = "prod"
		}
		deploy := deploymentSlug
		if deploy == "" {
			deploy = "default"
		}
		target = Target{ClusterID: "node_1", WorkspaceID: workspaceID, ApplicationID: appID, SpaceSlug: "alpha", AppName: "demo", EnvironmentSlug: slug, DeploymentName: deploy}
	}
	_ = principal
	return target, nil
}

func (r *fakeResolver) lastEnvParam() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastEnv
}

func (r *fakeResolver) lastDeploymentParam() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastDeployment
}

func (r *fakeResolver) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

type fakeTransport struct {
	mu        sync.Mutex
	commands  []*platformv1.WorkerExecCommand
	broker    *Broker
	onCommand func(cmd *platformv1.WorkerExecCommand)
}

func (t *fakeTransport) SendExecCommand(_ context.Context, _ string, cmd *platformv1.WorkerExecCommand) error {
	t.mu.Lock()
	t.commands = append(t.commands, cmd)
	hook := t.onCommand
	t.mu.Unlock()
	if hook != nil {
		// Emit worker-side reactions off the caller goroutine so relays never
		// deadlock on the gateway stream.
		go hook(cmd)
	}
	return nil
}

func (t *fakeTransport) emit(out *platformv1.WorkerExecOutput) {
	if t.broker != nil {
		_ = t.broker.HandleWorkerOutput(out)
	}
}

func (t *fakeTransport) byKind(kind string) []*platformv1.WorkerExecCommand {
	t.mu.Lock()
	defer t.mu.Unlock()
	var found []*platformv1.WorkerExecCommand
	for _, cmd := range t.commands {
		if cmd.Kind == kind {
			found = append(found, cmd)
		}
	}
	return found
}

func (tr *fakeTransport) waitForKind(t *testing.T, kind string, want int) []*platformv1.WorkerExecCommand {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := tr.byKind(kind); len(got) >= want {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d %s command(s), got %d", want, kind, len(tr.byKind(kind)))
	return nil
}

type auditRecord struct {
	principal   authorization.Principal
	workspaceID string
	appID       string
	result      string
}

type fakeAuditor struct {
	mu      sync.Mutex
	records []auditRecord
}

func (a *fakeAuditor) RecordTerminalSession(_ context.Context, principal authorization.Principal, workspaceID, appID, result string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.records = append(a.records, auditRecord{principal, workspaceID, appID, result})
}

func (a *fakeAuditor) all() []auditRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]auditRecord(nil), a.records...)
}

func (a *fakeAuditor) waitForResult(t *testing.T, result string) auditRecord {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, record := range a.all() {
			if record.result == result {
				return record
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for audit result %q; got %+v", result, a.all())
	return auditRecord{}
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

type fixture struct {
	handler   *Handler
	broker    *Broker
	resolver  *fakeResolver
	transport *fakeTransport
	auditor   *fakeAuditor
	server    *httptest.Server
}

func newFixture(t *testing.T, authenticated bool, brokerConfig BrokerConfig, configure func(*fakeResolver, *fakeTransport)) *fixture {
	t.Helper()
	resolver := &fakeResolver{}
	auditor := &fakeAuditor{}
	transport := &fakeTransport{}
	broker, err := NewBroker(brokerConfig, transport, auditor)
	if err != nil {
		t.Fatalf("NewBroker: %v", err)
	}
	transport.broker = broker
	handler, err := NewHandler(Config{
		PublicBaseURL: testPublicBaseURL,
		Resolver:      resolver,
		Transport:     transport,
		Auditor:       auditor,
		Broker:        broker,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	if configure != nil {
		configure(resolver, transport)
	}
	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authenticated {
			principal := authorization.Principal{UserID: "user_1", AuthVersion: 1}
			r = r.WithContext(authorization.WithPrincipal(r.Context(), principal))
		}
		handler.ServeHTTP(w, r)
	})
	server := httptest.NewServer(core)
	t.Cleanup(server.Close)
	return &fixture{handler: handler, broker: broker, resolver: resolver, transport: transport, auditor: auditor, server: server}
}

func (f *fixture) terminalURL() string {
	return "ws://" + f.server.Listener.Addr().String() + "/ws/workspaces/" + testWorkspaceID + "/apps/" + testApplicationID + "/terminal"
}

func dialTerminal(t *testing.T, f *fixture, origin string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	return websocket.DefaultDialer.Dial(f.terminalURL(), header)
}

func readFrame(t *testing.T, conn *websocket.Conn) (int, []byte) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	messageType, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	return messageType, data
}

func readJSONFrame(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	_, data := readFrame(t, conn)
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		t.Fatalf("frame is not JSON: %v (%s)", err, data)
	}
	return frame
}

func waitFor(t *testing.T, condition func() bool, description string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

// ---------------------------------------------------------------------------
// Rejection paths (plain HTTP before upgrade)
// ---------------------------------------------------------------------------

func TestCrossOriginRejected(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{}, nil)
	conn, response, err := dialTerminal(t, f, "https://evil.example.com")
	if err == nil {
		_ = conn.Close()
		t.Fatalf("cross-origin dial must fail")
	}
	if response == nil || response.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin handshake, got %+v", response)
	}
	record := f.auditor.waitForResult(t, "DENIED_ORIGIN")
	if record.workspaceID != testWorkspaceID || record.appID != testApplicationID {
		t.Fatalf("unexpected audit record %+v", record)
	}
	if f.resolver.callCount() != 0 {
		t.Fatalf("resolver must not be reached on cross-origin requests")
	}
}

func TestUnauthenticatedRejected(t *testing.T) {
	f := newFixture(t, false, BrokerConfig{}, nil)
	conn, response, err := dialTerminal(t, f, testPublicBaseURL)
	if err == nil {
		_ = conn.Close()
		t.Fatalf("unauthenticated dial must fail")
	}
	if response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing session, got %+v", response)
	}
	record := f.auditor.waitForResult(t, "DENIED_UNAUTHENTICATED")
	if record.principal.UserID != "" {
		t.Fatalf("unauthenticated audit record must not carry a principal: %+v", record)
	}
}

func TestResolverFailuresMapToHTTPStatuses(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  int
		audited string
	}{
		{"denied", authorization.ErrDenied, http.StatusForbidden, "DENIED_403"},
		{"not found", authorization.ErrNotFound, http.StatusNotFound, "DENIED_404"},
		{"stale session", authorization.ErrUnauthenticated, http.StatusUnauthorized, "DENIED_401"},
		{"unavailable", context.DeadlineExceeded, http.StatusServiceUnavailable, "DENIED_503"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, true, BrokerConfig{}, func(resolver *fakeResolver, _ *fakeTransport) {
				resolver.err = tc.err
			})
			conn, response, err := dialTerminal(t, f, testPublicBaseURL)
			if err == nil {
				_ = conn.Close()
				t.Fatalf("dial must fail with resolver error %v", tc.err)
			}
			if response == nil || response.StatusCode != tc.status {
				t.Fatalf("expected %d, got %+v", tc.status, response)
			}
			f.auditor.waitForResult(t, tc.audited)
		})
	}
}

func TestShellParamValidation(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{}, func(_ *fakeResolver, transport *fakeTransport) {
		transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
			if cmd.Kind == KindOpen {
				transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
			}
		}
	})
	if _, response, err := dialWithQuery(t, f, testPublicBaseURL, "shell=zsh"); err == nil {
		t.Fatalf("shell=zsh must be rejected")
	} else if response == nil || response.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid shell, got %+v", response)
	}
	// bash is accepted and forwarded as the exact worker command.
	conn, _, err := dialWithQuery(t, f, testPublicBaseURL, "shell=bash")
	if err != nil {
		t.Fatalf("shell=bash dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if ready := readJSONFrame(t, conn); ready["type"] != ServerFrameReady {
		t.Fatalf("expected ready frame, got %v", ready)
	}
	opens := f.transport.waitForKind(t, KindOpen, 1)
	if len(opens[0].Command) != 1 || opens[0].Command[0] != "/bin/bash" {
		t.Fatalf("expected [/bin/bash] OPEN command, got %+v", opens[0].Command)
	}
}

// dialWithQuery dials the terminal URL with an extra query string.
func dialWithQuery(t *testing.T, f *fixture, origin, query string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	return websocket.DefaultDialer.Dial(f.terminalURL()+"?"+query, header)
}

func TestCapacityLimits(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{MaxSessionsPerApp: 2, MaxSessionsGlobal: 4}, func(_ *fakeResolver, transport *fakeTransport) {
		transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
			if cmd.Kind == KindOpen {
				transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
			}
		}
	})
	var conns []*websocket.Conn
	t.Cleanup(func() {
		for _, conn := range conns {
			_ = conn.Close()
		}
	})
	for i := 0; i < 2; i++ {
		conn, response, err := dialTerminal(t, f, testPublicBaseURL)
		if err != nil {
			t.Fatalf("session %d dial: %v (response %+v)", i, err, response)
		}
		conns = append(conns, conn)
		frame := readJSONFrame(t, conn)
		if frame["type"] != ServerFrameReady {
			t.Fatalf("session %d expected ready frame, got %v", i, frame)
		}
	}
	if f.broker.ActiveSessions() != 2 {
		t.Fatalf("expected 2 active sessions, got %d", f.broker.ActiveSessions())
	}
	if _, response, err := dialTerminal(t, f, testPublicBaseURL); err == nil {
		t.Fatalf("third session on the same app must be rejected")
	} else if response == nil || response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 for per-app limit, got %+v", response)
	}
	// Clean shutdown ends every session and notifies the worker.
	f.broker.CloseAll()
	f.transport.waitForKind(t, KindClose, 2)
	f.auditor.waitForResult(t, ReasonShutdown)
}

// ---------------------------------------------------------------------------
// Full interactive round trip
// ---------------------------------------------------------------------------

func TestFullInteractiveRoundTrip(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{}, func(_ *fakeResolver, transport *fakeTransport) {
		transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
			switch cmd.Kind {
			case KindOpen:
				// Worker resolves the pod and confirms the session.
				transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
			case KindStdin:
				// Echo the keystrokes back as pods/exec stdout.
				transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindStdout, Data: cmd.Stdin})
			}
		}
	})

	conn, response, err := dialTerminal(t, f, testPublicBaseURL)
	if err != nil {
		t.Fatalf("dial: %v (response %+v)", err, response)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// 1. Worker OPENED must surface as the ready frame.
	ready := readJSONFrame(t, conn)
	if ready["type"] != ServerFrameReady {
		t.Fatalf("expected ready frame, got %v", ready)
	}
	sessionID, _ := ready["sessionId"].(string)
	if !strings.HasPrefix(sessionID, "term_") {
		t.Fatalf("ready frame sessionId %q should carry the term_ prefix", sessionID)
	}
	// OPEN command carried the resolved target and default shell.
	opens := f.transport.waitForKind(t, KindOpen, 1)
	open := opens[0]
	if open.SessionId != sessionID || open.WorkspaceId != testWorkspaceID || open.ApplicationId != testApplicationID ||
		open.SpaceSlug != "alpha" || open.AppName != "demo" || len(open.Command) != 1 || open.Command[0] != "/bin/sh" {
		t.Fatalf("unexpected OPEN command %+v", open)
	}

	// 2. Binary stdin is forwarded raw and stdout comes back as binary.
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("hello")); err != nil {
		t.Fatalf("binary stdin write: %v", err)
	}
	messageType, data := readFrame(t, conn)
	if messageType != websocket.BinaryMessage || string(data) != "hello" {
		t.Fatalf("expected binary echo %q, got type=%d data=%q", "hello", messageType, data)
	}

	// 3. JSON input frames are forwarded as STDIN as well.
	input, _ := json.Marshal(map[string]any{"type": ClientFrameInput, "data": "ping"})
	if err := conn.WriteMessage(websocket.TextMessage, input); err != nil {
		t.Fatalf("json input write: %v", err)
	}
	messageType, data = readFrame(t, conn)
	if messageType != websocket.BinaryMessage || string(data) != "ping" {
		t.Fatalf("expected binary echo %q, got type=%d data=%q", "ping", messageType, data)
	}

	// 4. Resize frames reach the worker with clamped geometry.
	resize, _ := json.Marshal(map[string]any{"type": ClientFrameResize, "cols": 120, "rows": 30})
	if err := conn.WriteMessage(websocket.TextMessage, resize); err != nil {
		t.Fatalf("resize write: %v", err)
	}
	resizes := f.transport.waitForKind(t, KindResize, 1)
	if resizes[0].Cols != 120 || resizes[0].Rows != 30 {
		t.Fatalf("unexpected RESIZE payload %+v", resizes[0])
	}

	// 5. Worker EXIT surfaces as the exit frame and closes the session.
	f.transport.emit(&platformv1.WorkerExecOutput{SessionId: sessionID, Kind: KindExit, ExitCode: 42})
	exit := readJSONFrame(t, conn)
	if exit["type"] != ServerFrameExit {
		t.Fatalf("expected exit frame, got %v", exit)
	}
	if code, _ := exit["exitCode"].(float64); int(code) != 42 {
		t.Fatalf("expected exit code 42, got %v", exit["exitCode"])
	}

	// 6. Teardown notifies the worker and audits the session outcome.
	f.transport.waitForKind(t, KindClose, 1)
	if closed := f.transport.byKind(KindClose)[0]; closed.SessionId != sessionID {
		t.Fatalf("CLOSE session id %q, want %q", closed.SessionId, sessionID)
	}
	record := f.auditor.waitForResult(t, ReasonExit)
	if record.principal.UserID != "user_1" || record.workspaceID != testWorkspaceID || record.appID != testApplicationID {
		t.Fatalf("unexpected audit record %+v", record)
	}
	waitFor(t, func() bool { return f.broker.ActiveSessions() == 0 }, "session cleanup")
}

func TestIdleTimeoutNotifiesWorkerAndAudits(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{IdleTimeout: 400 * time.Millisecond}, func(_ *fakeResolver, transport *fakeTransport) {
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
	// Total silence must end the session with the idle exit frame.
	exit := readJSONFrame(t, conn)
	if exit["type"] != ServerFrameExit || exit["message"] != ReasonIdleTimeout {
		t.Fatalf("expected idle timeout exit frame, got %v", exit)
	}
	f.transport.waitForKind(t, KindClose, 1)
	f.auditor.waitForResult(t, ReasonIdleTimeout)
}

func TestClientDisconnectNotifiesWorkerAndAudits(t *testing.T) {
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
	ready := readJSONFrame(t, conn)
	if ready["type"] != ServerFrameReady {
		t.Fatalf("expected ready frame, got %v", ready)
	}
	// Abrupt browser close must still deliver CLOSE to the worker.
	_ = conn.Close()
	f.transport.waitForKind(t, KindClose, 1)
	record := f.auditor.waitForResult(t, ReasonDisconnected)
	if record.workspaceID != testWorkspaceID {
		t.Fatalf("unexpected audit record %+v", record)
	}
	waitFor(t, func() bool { return f.broker.ActiveSessions() == 0 }, "session cleanup")
}

func TestHandleWorkerOutputUnknownSessionIsNoop(t *testing.T) {
	f := newFixture(t, true, BrokerConfig{}, nil)
	if err := f.broker.HandleWorkerOutput(&platformv1.WorkerExecOutput{SessionId: "term_ghost", Kind: KindStdout, Data: []byte("x")}); err != nil {
		t.Fatalf("unknown session output must be a no-op, got %v", err)
	}
	if err := f.broker.HandleWorkerOutput(nil); err != nil {
		t.Fatalf("nil output must be a no-op, got %v", err)
	}
}

func TestEnvironmentQuerySetsWorkerExecEnvironmentSlug(t *testing.T) {
	for _, tc := range []struct {
		name     string
		query    string
		wantEnv  string
		wantSlug string
	}{
		{name: "environment_id param", query: "?environment_id=staging", wantEnv: "staging", wantSlug: "staging"},
		{name: "env fallback param", query: "?env=dev", wantEnv: "dev", wantSlug: "dev"},
		{name: "default empty param", query: "", wantEnv: "", wantSlug: "prod"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, true, BrokerConfig{}, func(_ *fakeResolver, transport *fakeTransport) {
				transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
					if cmd.Kind == KindOpen {
						transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
					}
				}
			})
			header := http.Header{}
			header.Set("Origin", testPublicBaseURL)
			conn, _, err := websocket.DefaultDialer.Dial(f.terminalURL()+tc.query, header)
			if err != nil {
				t.Fatalf("dial with query %q: %v", tc.query, err)
			}
			defer func() { _ = conn.Close() }()
			ready := readJSONFrame(t, conn)
			if ready["type"] != ServerFrameReady {
				t.Fatalf("expected ready frame, got %v", ready)
			}
			if got := f.resolver.lastEnvParam(); got != tc.wantEnv {
				t.Fatalf("resolver env param = %q, want %q", got, tc.wantEnv)
			}
			opens := f.transport.waitForKind(t, KindOpen, 1)
			if opens[0].EnvironmentSlug != tc.wantSlug {
				t.Fatalf("WorkerExecCommand.EnvironmentSlug = %q, want %q", opens[0].EnvironmentSlug, tc.wantSlug)
			}
		})
	}
}

// The deployment query parameter selects the deployment slot: it must reach
// the resolver verbatim (empty handled by the resolver), flow onto the OPEN
// WorkerExecCommand, and invalid slugs are rejected with 400 before any
// resolver call.
func TestDeploymentQuerySetsWorkerExecDeploymentName(t *testing.T) {
	t.Run("deployment param flows to resolver and OPEN command", func(t *testing.T) {
		f := newFixture(t, true, BrokerConfig{}, func(_ *fakeResolver, transport *fakeTransport) {
			transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
				if cmd.Kind == KindOpen {
					transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
				}
			}
		})
		header := http.Header{}
		header.Set("Origin", testPublicBaseURL)
		conn, _, err := websocket.DefaultDialer.Dial(f.terminalURL()+"?deployment=worker", header)
		if err != nil {
			t.Fatalf("dial with deployment=worker: %v", err)
		}
		defer func() { _ = conn.Close() }()
		if ready := readJSONFrame(t, conn); ready["type"] != ServerFrameReady {
			t.Fatalf("expected ready frame, got %v", ready)
		}
		if got := f.resolver.lastDeploymentParam(); got != "worker" {
			t.Fatalf("resolver deployment param = %q, want %q", got, "worker")
		}
		opens := f.transport.waitForKind(t, KindOpen, 1)
		if opens[0].DeploymentName != "worker" {
			t.Fatalf("WorkerExecCommand.DeploymentName = %q, want %q", opens[0].DeploymentName, "worker")
		}
	})
	t.Run("empty deployment resolves to the default slot", func(t *testing.T) {
		f := newFixture(t, true, BrokerConfig{}, func(_ *fakeResolver, transport *fakeTransport) {
			transport.onCommand = func(cmd *platformv1.WorkerExecCommand) {
				if cmd.Kind == KindOpen {
					transport.emit(&platformv1.WorkerExecOutput{SessionId: cmd.SessionId, Kind: KindOpened})
				}
			}
		})
		header := http.Header{}
		header.Set("Origin", testPublicBaseURL)
		conn, _, err := websocket.DefaultDialer.Dial(f.terminalURL(), header)
		if err != nil {
			t.Fatalf("dial without deployment: %v", err)
		}
		defer func() { _ = conn.Close() }()
		if ready := readJSONFrame(t, conn); ready["type"] != ServerFrameReady {
			t.Fatalf("expected ready frame, got %v", ready)
		}
		if got := f.resolver.lastDeploymentParam(); got != "" {
			t.Fatalf("resolver deployment param = %q, want empty for default slot", got)
		}
		opens := f.transport.waitForKind(t, KindOpen, 1)
		if opens[0].DeploymentName != "default" {
			t.Fatalf("WorkerExecCommand.DeploymentName = %q, want %q", opens[0].DeploymentName, "default")
		}
	})
	for _, bad := range []string{"../bad", "UPPER", "has_underscore", "this-slug-is-way-too-long-for-the-budget"} {
		t.Run("invalid deployment "+bad, func(t *testing.T) {
			f := newFixture(t, true, BrokerConfig{}, nil)
			conn, response, err := dialWithQuery(t, f, testPublicBaseURL, "deployment="+url.QueryEscape(bad))
			if err == nil {
				_ = conn.Close()
				t.Fatalf("deployment=%q must be rejected", bad)
			}
			if response == nil || response.StatusCode != http.StatusBadRequest {
				t.Fatalf("expected 400 for invalid deployment slug, got %+v", response)
			}
			if f.resolver.callCount() != 0 {
				t.Fatalf("resolver must not be reached for invalid deployment slug")
			}
			f.auditor.waitForResult(t, "DENIED_400")
		})
	}
}
