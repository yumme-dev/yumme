package tunnel

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	platformv1 "github.com/yumme-dev/yumme/gen/go/platform/v1"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

type fakeResolver struct {
	mu           sync.Mutex
	resolveErr   error
	reauthErr    error
	target       Target
	resolveCalls int
	reauthCalls  int
}

func (r *fakeResolver) ResolveTunnelTarget(_ context.Context, _ authorization.Principal, workspaceID, appID, env, deployment string, port int32) (Target, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resolveCalls++
	if r.resolveErr != nil {
		return Target{}, r.resolveErr
	}
	t := r.target
	if t.ClusterID == "" {
		t.ClusterID = "cluster-1"
	}
	t.WorkspaceID = workspaceID
	t.ApplicationID = appID
	t.EnvironmentSlug = env
	t.DeploymentName = deployment
	t.Port = port
	return t, nil
}

func (r *fakeResolver) ReauthorizeTunnel(_ context.Context, _ authorization.Principal, _ Target) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reauthCalls++
	return r.reauthErr
}

type fakeTransport struct {
	mu      sync.Mutex
	opens   []*platformv1.WorkerTunnelCommand
	frames  [][]byte
	closes  []string
	openErr error
	onOpen  func(*platformv1.WorkerTunnelCommand)
	closeCh chan string
}

func newFakeTransport() *fakeTransport {
	return &fakeTransport{closeCh: make(chan string, 16)}
}

func (t *fakeTransport) Open(_ context.Context, _ string, cmd *platformv1.WorkerTunnelCommand) error {
	t.mu.Lock()
	t.opens = append(t.opens, cmd)
	err := t.openErr
	cb := t.onOpen
	t.mu.Unlock()
	if err != nil {
		return err
	}
	if cb != nil {
		cb(cmd)
	}
	return nil
}

func (t *fakeTransport) SendFrame(_ context.Context, _, _ string, frame []byte) error {
	t.mu.Lock()
	cp := append([]byte(nil), frame...)
	t.frames = append(t.frames, cp)
	t.mu.Unlock()
	return nil
}

func (t *fakeTransport) Close(_ context.Context, _, sessionID string) error {
	t.mu.Lock()
	t.closes = append(t.closes, sessionID)
	t.mu.Unlock()
	select {
	case t.closeCh <- sessionID:
	default:
	}
	return nil
}

type auditRecord struct {
	event     string
	sessionID string
	reason    string
}

type fakeAuditor struct {
	mu      sync.Mutex
	records []auditRecord
}

func (a *fakeAuditor) RecordTunnelEvent(_ context.Context, event string, _ authorization.Principal, _, _, sessionID, reason string) {
	a.mu.Lock()
	a.records = append(a.records, auditRecord{event: event, sessionID: sessionID, reason: reason})
	a.mu.Unlock()
}

func (a *fakeAuditor) snapshot() []auditRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]auditRecord, len(a.records))
	copy(out, a.records)
	return out
}

func secretPrincipal() authorization.Principal {
	return authorization.Principal{
		UserID:   "user-1",
		TokenID:  "tok-1",
		AuthKind: "pat",
		Scopes:   []string{authscope.ScopeAppDeploy, authscope.ScopeAppSecret},
	}
}

func newTestServer(t *testing.T, resolver *fakeResolver, transport *fakeTransport, auditor *fakeAuditor, cfg BrokerConfig, injectPrincipal *authorization.Principal) (*Handler, *httptest.Server) {
	t.Helper()
	h, err := NewHandler(Config{
		PublicBaseURL: "https://console.example.com",
		Resolver:      resolver,
		Transport:     transport,
		Auditor:       auditor,
		BrokerConfig:  cfg,
	})
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if injectPrincipal != nil {
			r = r.WithContext(authorization.WithPrincipal(r.Context(), *injectPrincipal))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		h.Broker().CloseAll()
		srv.Close()
	})
	return h, srv
}

func wsURL(srv *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + path
}

func TestPreUpgradeAuthAndValidation(t *testing.T) {
	cases := []struct {
		name       string
		path       string
		origin     string
		principal  *authorization.Principal
		resolveErr error
		wantStatus int
	}{
		{
			name:       "unauthenticated returns 401",
			path:       "/ws/workspaces/ws1/apps/app1/tunnel?port=8080",
			principal:  nil,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:   "wrong origin returns 403",
			path:   "/ws/workspaces/ws1/apps/app1/tunnel?port=8080",
			origin: "https://evil.example.com",
			principal: func() *authorization.Principal {
				p := secretPrincipal()
				return &p
			}(),
			wantStatus: http.StatusForbidden,
		},
		{
			name: "missing ScopeAppSecret returns 403",
			path: "/ws/workspaces/ws1/apps/app1/tunnel?port=8080",
			principal: &authorization.Principal{
				UserID:   "user-1",
				TokenID:  "tok-1",
				AuthKind: "pat",
				Scopes:   []string{authscope.ScopeAppDeploy},
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "resolver RuntimeWrite denied returns 403",
			path: "/ws/workspaces/ws1/apps/app1/tunnel?port=8080",
			principal: func() *authorization.Principal {
				p := secretPrincipal()
				return &p
			}(),
			resolveErr: authorization.ErrDenied,
			wantStatus: http.StatusForbidden,
		},
		{
			name: "missing port returns 400",
			path: "/ws/workspaces/ws1/apps/app1/tunnel",
			principal: func() *authorization.Principal {
				p := secretPrincipal()
				return &p
			}(),
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "invalid port returns 400",
			path: "/ws/workspaces/ws1/apps/app1/tunnel?port=70000",
			principal: func() *authorization.Principal {
				p := secretPrincipal()
				return &p
			}(),
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeResolver{resolveErr: tc.resolveErr}
			transport := newFakeTransport()
			auditor := &fakeAuditor{}
			_, srv := newTestServer(t, resolver, transport, auditor, BrokerConfig{}, tc.principal)

			req, _ := http.NewRequest(http.MethodGet, srv.URL+tc.path, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("http GET: %v", err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("got status %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			recs := auditor.snapshot()
			if len(recs) == 0 || recs[len(recs)-1].event != EventDenied {
				t.Fatalf("expected tunnel.denied audit event, got %+v", recs)
			}
		})
	}
}

func TestCapacityLimitReturns429(t *testing.T) {
	p := secretPrincipal()
	resolver := &fakeResolver{}
	transport := newFakeTransport()
	auditor := &fakeAuditor{}
	h, srv := newTestServer(t, resolver, transport, auditor, BrokerConfig{MaxSessions: 1, ReauthInterval: time.Minute}, &p)

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(srv, "/ws/workspaces/ws1/apps/app1/tunnel?port=8080"), nil)
	if err != nil {
		t.Fatalf("first dial failed: %v", err)
	}
	defer conn.Close()
	if resp.Header.Get(SessionIDHeader) == "" {
		t.Fatalf("missing %s header", SessionIDHeader)
	}

	// Second request while first session occupies capacity must fail 429 before upgrade.
	httpResp, err := http.Get(srv.URL + "/ws/workspaces/ws1/apps/app1/tunnel?port=8080")
	if err != nil {
		t.Fatalf("second GET: %v", err)
	}
	_ = httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("got status %d, want 429", httpResp.StatusCode)
	}
	if h.Broker().ActiveSessions() != 1 {
		t.Fatalf("active sessions = %d, want 1", h.Broker().ActiveSessions())
	}
}

func TestPeriodicReauthForcedDisconnect(t *testing.T) {
	p := secretPrincipal()
	resolver := &fakeResolver{}
	transport := newFakeTransport()
	auditor := &fakeAuditor{}
	_, srv := newTestServer(t, resolver, transport, auditor, BrokerConfig{ReauthInterval: 30 * time.Millisecond}, &p)

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(srv, "/ws/workspaces/ws1/apps/app1/tunnel?port=8080"), nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	sessionID := resp.Header.Get(SessionIDHeader)

	// Deny next re-authorization check.
	resolver.mu.Lock()
	resolver.reauthErr = authorization.ErrDenied
	resolver.mu.Unlock()

	select {
	case closedID := <-transport.closeCh:
		if closedID != sessionID {
			t.Fatalf("closed session %q, want %q", closedID, sessionID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for forced Close after re-auth denial")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, rec := range auditor.snapshot() {
			if rec.event == EventClosed && rec.sessionID == sessionID && rec.reason == ReasonReauthDenied {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected tunnel.closed with REAUTH_DENIED, got %+v", auditor.snapshot())
}

func TestFrameRelayAndAuditOmitsPayload(t *testing.T) {
	p := secretPrincipal()
	resolver := &fakeResolver{}
	transport := newFakeTransport()
	auditor := &fakeAuditor{}
	h, srv := newTestServer(t, resolver, transport, auditor, BrokerConfig{ReauthInterval: time.Minute}, &p)

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(srv, "/ws/workspaces/ws1/apps/app1/tunnel?port=5432"), nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	sessionID := resp.Header.Get(SessionIDHeader)
	secretPayload := []byte("super-secret-db-bytes")

	if err := h.Broker().DeliverOutput(&platformv1.WorkerTunnelOutput{
		SessionId: sessionID,
		Kind:      KindOpened,
	}); err != nil {
		t.Fatalf("DeliverOutput OPENED: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, secretPayload); err != nil {
		t.Fatalf("write binary: %v", err)
	}
	if err := h.Broker().DeliverOutput(&platformv1.WorkerTunnelOutput{
		SessionId: sessionID,
		Kind:      KindFrame,
		Frame:     secretPayload,
	}); err != nil {
		t.Fatalf("DeliverOutput: %v", err)
	}

	msgType, got, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read binary: %v", err)
	}
	if msgType != websocket.BinaryMessage || !bytes.Equal(got, secretPayload) {
		t.Fatalf("unexpected frame type=%d len=%d", msgType, len(got))
	}

	_ = conn.Close()
	time.Sleep(50 * time.Millisecond)

	for _, rec := range auditor.snapshot() {
		if strings.Contains(rec.reason, string(secretPayload)) {
			t.Fatalf("audit leaked payload: %+v", rec)
		}
	}
}

func TestImmediateFrameWaitsForKindOpened(t *testing.T) {
	p := secretPrincipal()
	resolver := &fakeResolver{}
	transport := newFakeTransport()
	auditor := &fakeAuditor{}
	h, srv := newTestServer(t, resolver, transport, auditor, BrokerConfig{ReauthInterval: time.Minute}, &p)

	var mu sync.Mutex
	var openedAt time.Time
	var firstFrameAt time.Time
	transport.onOpen = func(cmd *platformv1.WorkerTunnelCommand) {
		go func() {
			time.Sleep(50 * time.Millisecond)
			mu.Lock()
			openedAt = time.Now()
			mu.Unlock()
			_ = h.Broker().DeliverOutput(&platformv1.WorkerTunnelOutput{
				SessionId: cmd.SessionId,
				Kind:      KindOpened,
			})
		}()
	}

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv, "/ws/workspaces/ws1/apps/app1/tunnel?port=8080"), nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()

	// Send binary frame immediately after HTTP 101, BEFORE KindOpened arrives.
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("early-frame")); err != nil {
		t.Fatalf("write binary: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		transport.mu.Lock()
		n := len(transport.frames)
		transport.mu.Unlock()
		if n > 0 {
			mu.Lock()
			firstFrameAt = time.Now()
			mu.Unlock()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	transport.mu.Lock()
	frames := append([][]byte(nil), transport.frames...)
	transport.mu.Unlock()
	if len(frames) != 1 || string(frames[0]) != "early-frame" {
		t.Fatalf("expected early-frame delivered once, got %q", frames)
	}
	mu.Lock()
	if openedAt.IsZero() || firstFrameAt.Before(openedAt) {
		t.Fatalf("SendFrame ran before KindOpened: openedAt=%v firstFrameAt=%v", openedAt, firstFrameAt)
	}
	mu.Unlock()
}

func TestKindErrorBeforeOpenedClosesWithoutSendFrame(t *testing.T) {
	p := secretPrincipal()
	resolver := &fakeResolver{}
	transport := newFakeTransport()
	auditor := &fakeAuditor{}
	h, srv := newTestServer(t, resolver, transport, auditor, BrokerConfig{ReauthInterval: time.Minute}, &p)

	transport.onOpen = func(cmd *platformv1.WorkerTunnelCommand) {
		go func() {
			time.Sleep(20 * time.Millisecond)
			_ = h.Broker().DeliverOutput(&platformv1.WorkerTunnelOutput{
				SessionId: cmd.SessionId,
				Kind:      KindError,
				ErrorCode: "FORBIDDEN",
				Message:   "denied",
			})
		}()
	}

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(srv, "/ws/workspaces/ws1/apps/app1/tunnel?port=8080"), nil)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	defer conn.Close()
	sessionID := resp.Header.Get(SessionIDHeader)

	_ = conn.WriteMessage(websocket.BinaryMessage, []byte("should-never-send"))

	select {
	case closedID := <-transport.closeCh:
		if closedID != sessionID {
			t.Fatalf("closed %q, want %q", closedID, sessionID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for close after KindError")
	}

	transport.mu.Lock()
	n := len(transport.frames)
	transport.mu.Unlock()
	if n != 0 {
		t.Fatalf("expected 0 SendFrame calls when KindError precedes KindOpened, got %d", n)
	}
}
