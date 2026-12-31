package clientcli

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	"github.com/yumme-dev/yumme/internal/lib/tunnelproto"
)

const (
	tunnelSessionIDHeader = "X-Yumme-Tunnel-Session"
	tunnelWriteTimeout    = 10 * time.Second
)

// tunnelCommand forwards a local loopback TCP port to a running application
// pod port over the control-plane WebSocket tunnel.
func (a *clientApp) tunnelCommand() *cobra.Command {
	var remotePort, localPort int
	var bindAddrStr, envSlug, deploymentSlug string
	cmd := &cobra.Command{
		Use:   "tunnel <app>",
		Short: "将本地回环 TCP 端口安全转发到应用容器端口",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Strict loopback-only bind check BEFORE loading credentials or dialing.
			bindAddr, err := parseLoopbackBind(bindAddrStr)
			if err != nil {
				return err
			}
			if remotePort < 1 || remotePort > 65535 {
				return fail("INVALID_ARGUMENT", 2, false, "--port 必须是 1..65535 的整数")
			}
			if localPort < 0 || localPort > 65535 {
				return fail("INVALID_ARGUMENT", 2, false, "--local-port 必须是 0..65535 的整数")
			}
			c, p, err := a.client()
			if err != nil {
				return err
			}
			w, err := requireWorkspace(p)
			if err != nil {
				return err
			}
			appID := strings.TrimSpace(args[0])
			if appID == "" {
				return fail("INVALID_ARGUMENT", 2, false, "应用 ID 不能为空")
			}
			endpoint, err := tunnelEndpoint(c.base, w, appID, envSlug, deploymentSlug, remotePort)
			if err != nil {
				return err
			}
			return runTunnelCLI(cmd.Context(), endpoint, c.token, bindAddr, localPort, cmd.OutOrStdout())
		},
	}
	cmd.Flags().IntVar(&remotePort, "port", 0, "远端容器目标端口（必填，1..65535）")
	cmd.Flags().IntVar(&localPort, "local-port", 0, "本地监听端口（0 表示自动分配）")
	cmd.Flags().StringVar(&bindAddrStr, "bind", "127.0.0.1", "本地监听地址（仅允许回环字面量 IP，如 127.0.0.1 或 ::1）")
	cmd.Flags().StringVar(&envSlug, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.Flags().StringVar(&deploymentSlug, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	return cmd
}

// parseLoopbackBind strictly accepts literal loopback IP addresses only.
// Hostnames (including "localhost"), 0.0.0.0, ::, and non-loopback IPs are
// rejected with exit code 2 before any network connection is attempted.
func parseLoopbackBind(raw string) (netip.Addr, error) {
	trimmed := strings.TrimSpace(raw)
	addr, err := netip.ParseAddr(trimmed)
	if err != nil || !addr.IsLoopback() {
		return netip.Addr{}, fail("INVALID_ARGUMENT", 2, false, "--bind 仅允许回环字面量 IP 地址（如 127.0.0.1 或 ::1）")
	}
	return addr, nil
}

// tunnelEndpoint converts an HTTP(S) control-plane base URL into the WS(S)
// tunnel endpoint URL.
func tunnelEndpoint(base, workspace, app, env, deployment string, port int) (string, error) {
	server, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil || server.Host == "" || (server.Scheme != "http" && server.Scheme != "https") {
		return "", fail("INVALID_ARGUMENT", 2, false, "实例地址必须是 http(s) URL")
	}
	switch server.Scheme {
	case "http":
		server.Scheme = "ws"
	case "https":
		server.Scheme = "wss"
	}
	server.Path = strings.TrimSuffix(server.Path, "/") + fmt.Sprintf("/ws/workspaces/%s/apps/%s/tunnel", url.PathEscape(workspace), url.PathEscape(app))
	params := url.Values{}
	params.Set("port", strconv.Itoa(port))
	if trimmed := strings.TrimSpace(env); trimmed != "" {
		params.Set("env", trimmed)
	}
	if trimmed := strings.TrimSpace(deployment); trimmed != "" {
		params.Set("deployment", trimmed)
	}
	server.RawQuery = params.Encode()
	return server.String(), nil
}

func tunnelDialError(response *http.Response, err error) error {
	if response == nil {
		return fail("UNAVAILABLE", 7, true, "无法连接隧道通道："+err.Error())
	}
	switch response.StatusCode {
	case http.StatusBadRequest:
		return fail("INVALID_ARGUMENT", 2, false, "隧道请求参数无效")
	case http.StatusUnauthorized:
		return fail("UNAUTHENTICATED", 3, false, "隧道认证失败，请检查凭据")
	case http.StatusForbidden:
		return fail("PERMISSION_DENIED", 4, false, "没有打开应用隧道的权限（需 runtime:write 与 app:secret）")
	case http.StatusNotFound:
		return fail("NOT_FOUND", 5, false, "目标应用或部署槽位不存在")
	case http.StatusTooManyRequests:
		return fail("RESOURCE_EXHAUSTED", 6, false, "隧道会话数已达上限，请稍后重试")
	default:
		return fail("UNAVAILABLE", 7, true, "无法连接隧道通道："+response.Status)
	}
}

func runTunnelCLI(parent context.Context, endpoint, token string, bindAddr netip.Addr, localPort int, out io.Writer) error {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stop()

	header := http.Header{"Authorization": []string{"Bearer " + token}}
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	conn, resp, err := dialer.DialContext(ctx, endpoint, header)
	if err != nil {
		return tunnelDialError(resp, err)
	}
	defer func() { _ = conn.Close() }()

	sessionID := ""
	if resp != nil {
		sessionID = strings.TrimSpace(resp.Header.Get(tunnelSessionIDHeader))
	}
	if sessionID == "" {
		return fail("PROTOCOL_ERROR", 1, false, "服务端未返回隧道会话标识")
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(bindAddr.String(), strconv.Itoa(localPort)))
	if err != nil {
		return fail("UNAVAILABLE", 7, false, "无法监听本地回环端口："+err.Error())
	}
	defer func() { _ = ln.Close() }()

	codec, err := tunnelproto.NewPlainCodec(sessionID)
	if err != nil {
		return fail("PROTOCOL_ERROR", 1, false, err.Error())
	}

	var writeMu sync.Mutex
	mux, err := tunnelproto.NewMux(tunnelproto.MuxConfig{
		Codec:     codec,
		Direction: tunnelproto.DirectionClientToWorker,
		Send: func(frameBytes []byte) error {
			writeMu.Lock()
			defer writeMu.Unlock()
			_ = conn.SetWriteDeadline(time.Now().Add(tunnelWriteTimeout))
			return conn.WriteMessage(websocket.BinaryMessage, frameBytes)
		},
	})
	if err != nil {
		return fail("PROTOCOL_ERROR", 1, false, err.Error())
	}
	defer func() { _ = mux.Close() }()

	// Announce the bound loopback address (actual port when --local-port=0).
	_, _ = fmt.Fprintln(out, ln.Addr().String())

	// Tear down listener and mux when ctx cancels.
	go func() {
		select {
		case <-ctx.Done():
			_ = ln.Close()
			_ = mux.Close()
			_ = conn.Close()
		case <-mux.Done():
			_ = ln.Close()
		}
	}()

	// Inbound WS frame reader driving the mux.
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer func() {
			_ = mux.Close()
			_ = ln.Close()
		}()
		for {
			msgType, data, readErr := conn.ReadMessage()
			if readErr != nil {
				return
			}
			if msgType != websocket.BinaryMessage {
				return
			}
			if recvErr := mux.Receive(data); recvErr != nil {
				return
			}
		}
	}()

	var connWG sync.WaitGroup
	for {
		localConn, acceptErr := ln.Accept()
		if acceptErr != nil {
			break
		}
		connWG.Add(1)
		go func(c net.Conn) {
			defer connWG.Done()
			defer func() { _ = c.Close() }()
			connectionDone := make(chan struct{})
			defer close(connectionDone)
			stopClose := context.AfterFunc(ctx, func() { _ = c.Close() })
			defer stopClose()
			go func() {
				select {
				case <-mux.Done():
					_ = c.Close()
				case <-ctx.Done():
				case <-connectionDone:
				}
			}()
			stream, openErr := mux.OpenStream()
			if openErr != nil {
				return
			}
			bridgeTCPStream(c, stream)
		}(localConn)
	}

	_ = mux.Close()
	_ = conn.Close()
	<-readerDone
	connWG.Wait()
	return nil
}

// bridgeTCPStream copies bytes bidirectionally between a local TCP socket and
// a tunnelproto.Stream with full TCP-style half-close propagation.
func bridgeTCPStream(c net.Conn, stream *tunnelproto.Stream) {
	type halfCloser interface {
		CloseWrite() error
	}
	var wg sync.WaitGroup
	wg.Add(2)

	// Local TCP -> tunnel stream.
	go func() {
		defer wg.Done()
		_, err := io.Copy(stream, c)
		if err != nil {
			stream.Reset(tunnelproto.ResetCodeCancelled)
			_ = c.Close()
			return
		}
		_ = stream.CloseWrite()
	}()

	// Tunnel stream -> local TCP.
	go func() {
		defer wg.Done()
		_, err := io.Copy(c, stream)
		if err != nil {
			stream.Reset(tunnelproto.ResetCodeCancelled)
			_ = c.Close()
			return
		}
		if hc, ok := c.(halfCloser); ok {
			_ = hc.CloseWrite()
		}
	}()

	wg.Wait()
}
