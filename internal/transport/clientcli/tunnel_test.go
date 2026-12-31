package clientcli

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/yumme-dev/yumme/internal/lib/tunnelproto"
)

func TestParseLoopbackBindStrict(t *testing.T) {
	rejected := []string{"0.0.0.0", "::", "192.168.1.1", "10.0.0.5", "localhost", "example.com", ""}
	for _, raw := range rejected {
		t.Run("reject_"+raw, func(t *testing.T) {
			if _, err := parseLoopbackBind(raw); err == nil {
				t.Fatalf("expected %q to be rejected", raw)
			} else if ExitCode(err) != 2 {
				t.Fatalf("expected exit code 2 for %q, got %d", raw, ExitCode(err))
			}
		})
	}
	allowed := []string{"127.0.0.1", "127.0.0.42", "::1"}
	for _, raw := range allowed {
		t.Run("allow_"+raw, func(t *testing.T) {
			addr, err := parseLoopbackBind(raw)
			if err != nil {
				t.Fatalf("expected %q to be allowed, got %v", raw, err)
			}
			if !addr.IsLoopback() {
				t.Fatalf("parsed addr %v is not loopback", addr)
			}
		})
	}
}

func TestTunnelCommandRejectsNonLoopbackBeforeDialing(t *testing.T) {
	for _, bad := range []string{"0.0.0.0", "::", "192.168.1.1", "localhost"} {
		t.Run(bad, func(t *testing.T) {
			root := Command()
			root.SetArgs([]string{
				"tunnel", "app-1",
				"--port", "8080",
				"--bind", bad,
				"--config-dir", t.TempDir(),
			})
			err := root.Execute()
			if err == nil {
				t.Fatalf("expected error for --bind %s", bad)
			}
			if ExitCode(err) != 2 {
				t.Fatalf("got exit code %d, want 2 (err=%v)", ExitCode(err), err)
			}
		})
	}
}

func TestTunnelEndpoint(t *testing.T) {
	got, err := tunnelEndpoint("https://console.example.com", "ws1", "app1", "prod", "canary", 5432)
	if err != nil {
		t.Fatalf("tunnelEndpoint: %v", err)
	}
	want := "wss://console.example.com/ws/workspaces/ws1/apps/app1/tunnel?deployment=canary&env=prod&port=5432"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestTunnelEndToEndTCPOverWSEchoAndHalfClose(t *testing.T) {
	const sessionID = "tun-e2e-1"
	upgrader := websocket.Upgrader{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, http.Header{tunnelSessionIDHeader: []string{sessionID}})
		if err != nil {
			return
		}
		defer conn.Close()

		codec, err := tunnelproto.NewPlainCodec(sessionID)
		if err != nil {
			return
		}
		var writeMu sync.Mutex
		mux, err := tunnelproto.NewMux(tunnelproto.MuxConfig{
			Codec:     codec,
			Direction: tunnelproto.DirectionWorkerToClient,
			Send: func(frameBytes []byte) error {
				writeMu.Lock()
				defer writeMu.Unlock()
				return conn.WriteMessage(websocket.BinaryMessage, frameBytes)
			},
			OnStream: func(s *tunnelproto.Stream) {
				// Echo until client half-closes, then append "-EOF" and half-close back.
				data, err := io.ReadAll(s)
				if err != nil {
					return
				}
				_, _ = s.Write(append(data, []byte("-EOF")...))
				_ = s.CloseWrite()
			},
		})
		if err != nil {
			return
		}
		defer mux.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if err := mux.Receive(data); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	endpoint := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/workspaces/ws1/apps/app1/tunnel?port=8080"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- runTunnelCLI(ctx, endpoint, "test-token", netip.MustParseAddr("127.0.0.1"), 0, pw)
	}()

	addrLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read bound address: %v", err)
	}
	boundAddr := strings.TrimSpace(addrLine)

	tcpConn, err := net.DialTimeout("tcp", boundAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", boundAddr, err)
	}
	defer tcpConn.Close()

	payload := []byte("ping-over-tunnel")
	if _, err := tcpConn.Write(payload); err != nil {
		t.Fatalf("tcp write: %v", err)
	}
	if err := tcpConn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("tcp CloseWrite: %v", err)
	}
	got, err := io.ReadAll(tcpConn)
	if err != nil {
		t.Fatalf("tcp read: %v", err)
	}
	want := append(payload, []byte("-EOF")...)
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runTunnelCLI returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for runTunnelCLI teardown")
	}
}

func TestTunnelCancelAfterRemoteHalfClose(t *testing.T) {
	const sessionID = "tun-idle"
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, http.Header{tunnelSessionIDHeader: []string{sessionID}})
		if err != nil {
			return
		}
		defer conn.Close()
		codec, _ := tunnelproto.NewPlainCodec(sessionID)
		mux, err := tunnelproto.NewMux(tunnelproto.MuxConfig{
			Codec: codec, Direction: tunnelproto.DirectionWorkerToClient,
			Send:     func(frame []byte) error { return conn.WriteMessage(websocket.BinaryMessage, frame) },
			OnStream: func(s *tunnelproto.Stream) { _ = s.CloseWrite() },
		})
		if err != nil {
			return
		}
		defer mux.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mux.Receive(data) != nil {
				return
			}
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	done := make(chan error, 1)
	go func() {
		done <- runTunnelCLI(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), "token", netip.MustParseAddr("127.0.0.1"), 0, pw)
	}()
	addr, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", strings.TrimSpace(addr))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadAll(c); err != nil {
		t.Fatalf("remote half-close: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tunnel did not exit after cancellation")
	}
}
