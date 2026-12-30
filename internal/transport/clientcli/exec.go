package clientcli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// execCommand opens the interactive container terminal exposed by the control
// plane at /ws/workspaces/{workspace}/apps/{app}/terminal. The wire protocol
// mirrors internal/transport/terminal: binary frames carry raw stdin/stdout,
// JSON text frames carry input/resize (client → server) and ready/exit/error
// (server → client). Container exit codes propagate via Error{Exit: code}.
func (a *clientApp) execCommand() *cobra.Command {
	var envID, deploymentName, pod, container, shellFlag string
	var cols, rows int
	cmd := &cobra.Command{Use: "exec", Short: "进入运行实例的交互式容器终端", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		shell := strings.ToLower(strings.TrimSpace(shellFlag))
		if shell == "" {
			shell = "sh"
		}
		if shell != "sh" && shell != "bash" {
			return fail("INVALID_ARGUMENT", 2, false, "shell 只支持 sh 或 bash")
		}
		if cols < 0 || rows < 0 {
			return fail("INVALID_ARGUMENT", 2, false, "--cols 与 --rows 不能为负数")
		}
		c, p, err := a.client()
		if err != nil {
			return err
		}
		w, app, err := requireTarget(p)
		if err != nil {
			return err
		}
		endpoint, err := terminalEndpoint(c.base, w, app, terminalOptions{
			environmentID: envID, deployment: deploymentName, pod: pod, container: container,
			shell: shell, cols: cols, rows: rows, stdin: cmd.InOrStdin(),
		})
		if err != nil {
			return err
		}
		header := http.Header{"Authorization": []string{"Bearer " + c.token}}
		dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
		conn, response, err := dialer.DialContext(cmd.Context(), endpoint, header)
		if err != nil {
			return terminalDialError(response, err)
		}
		defer conn.Close()
		return runTerminalSession(cmd, conn)
	}}
	cmd.Flags().StringVar(&envID, "env", "", "目标部署环境 ID 或标识（slug）；留空使用默认环境")
	cmd.Flags().StringVar(&deploymentName, "deployment", "", "目标部署标识（slug）；留空使用默认部署")
	cmd.Flags().StringVar(&pod, "pod", "", "目标 Pod 名称；留空由控制面自动选择")
	cmd.Flags().StringVar(&container, "container", "", "目标容器名称；留空使用容器组默认容器")
	cmd.Flags().StringVar(&shellFlag, "shell", "sh", "登录 shell：sh 或 bash")
	cmd.Flags().IntVar(&cols, "cols", 0, "终端列数；留空时交互式终端自动检测，非交互默认 80")
	cmd.Flags().IntVar(&rows, "rows", 0, "终端行数；留空时交互式终端自动检测，非交互默认 24")
	return cmd
}

// terminalOptions carries the exec target selection and terminal sizing.
type terminalOptions struct {
	environmentID string
	deployment    string
	pod           string
	container     string
	shell         string
	cols          int
	rows          int
	stdin         io.Reader
}

// terminalEndpoint builds the WebSocket URL for one terminal session; size
// detection only probes a real terminal file so pipe mode stays deterministic
// (80x24 defaults).
func terminalEndpoint(base, workspace, app string, options terminalOptions) (string, error) {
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
	server.Path = strings.TrimSuffix(server.Path, "/") + fmt.Sprintf("/ws/workspaces/%s/apps/%s/terminal", url.PathEscape(workspace), url.PathEscape(app))
	params := url.Values{}
	if trimmed := strings.TrimSpace(options.environmentID); trimmed != "" {
		params.Set("environment_id", trimmed)
	}
	if trimmed := strings.TrimSpace(options.deployment); trimmed != "" {
		params.Set("deployment", trimmed)
	}
	if trimmed := strings.TrimSpace(options.pod); trimmed != "" {
		params.Set("pod", trimmed)
	}
	if trimmed := strings.TrimSpace(options.container); trimmed != "" {
		params.Set("container", trimmed)
	}
	params.Set("shell", options.shell)
	width, height := options.cols, options.rows
	if file, ok := options.stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		if ttyCols, ttyRows, sizeErr := term.GetSize(int(file.Fd())); sizeErr == nil {
			if width <= 0 {
				width = ttyCols
			}
			if height <= 0 {
				height = ttyRows
			}
		}
	}
	if width <= 0 {
		width = 80
	}
	if height <= 0 {
		height = 24
	}
	params.Set("cols", fmt.Sprint(width))
	params.Set("rows", fmt.Sprint(height))
	server.RawQuery = params.Encode()
	return server.String(), nil
}

// terminalDialError maps a failed WebSocket handshake onto CLI error codes
// without echoing the token (it travels in a header, never in the URL).
func terminalDialError(response *http.Response, err error) error {
	if response == nil {
		return fail("UNAVAILABLE", 7, true, "无法连接终端通道："+err.Error())
	}
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return fail("UNAUTHENTICATED", 3, false, "终端认证失败，请检查凭据")
	case http.StatusForbidden:
		return fail("PERMISSION_DENIED", 4, false, "没有打开容器终端的权限")
	case http.StatusNotFound:
		return fail("NOT_FOUND", 5, false, "目标部署槽位不存在或不可访问")
	case http.StatusTooManyRequests:
		return fail("RESOURCE_EXHAUSTED", 6, false, "终端会话数已达上限，请稍后重试")
	default:
		return fail("UNAVAILABLE", 7, true, "无法连接终端通道："+response.Status)
	}
}

// Terminal frame shapes copied from internal/transport/terminal so the CLI and
// server agree byte-for-byte.
type terminalServerFrame struct {
	Type      string `json:"type"`
	SessionId string `json:"sessionId,omitempty"`
	ExitCode  *int32 `json:"exitCode,omitempty"`
	Message   string `json:"message,omitempty"`
}

type terminalClientFrame struct {
	Type string `json:"type"`
	Cols int64  `json:"cols,omitempty"`
	Rows int64  `json:"rows,omitempty"`
}

// terminal outcome reasons mirroring the server frame types.
const (
	terminalFrameExit  = "exit"
	terminalFrameError = "error"
)

// runTerminalSession pumps stdin into binary frames, streams binary frames to
// stdout, and finishes with the container exit code. Raw mode engages only
// when stdin is a real terminal; pipe mode stays script friendly.
func runTerminalSession(cmd *cobra.Command, conn *websocket.Conn) error {
	stdin := cmd.InOrStdin()
	stdout := cmd.OutOrStdout()

	var writeMu sync.Mutex
	writeFrame := func(messageType int, data []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(messageType, data)
	}

	tty := false
	if file, ok := stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		if state, err := term.MakeRaw(int(file.Fd())); err == nil {
			tty = true
			defer term.Restore(int(file.Fd()), state)
		}
	}
	if tty {
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		done := make(chan struct{})
		defer func() {
			signal.Stop(winch)
			close(done)
		}()
		go func() {
			for {
				select {
				case <-done:
					return
				case <-winch:
					if file, ok := stdin.(*os.File); ok {
						if width, height, err := term.GetSize(int(file.Fd())); err == nil {
							payload, _ := json.Marshal(terminalClientFrame{Type: "resize", Cols: int64(width), Rows: int64(height)})
							_ = writeFrame(websocket.TextMessage, payload)
						}
					}
				}
			}
		}()
	}

	type outcome struct {
		exitCode *int32
		reason   string
	}
	outcomeCh := make(chan outcome, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			messageType, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			switch messageType {
			case websocket.BinaryMessage:
				if _, wErr := stdout.Write(data); wErr != nil {
					return
				}
			case websocket.TextMessage:
				var frame terminalServerFrame
				if json.Unmarshal(data, &frame) != nil {
					continue
				}
				switch frame.Type {
				case terminalFrameExit:
					outcomeCh <- outcome{exitCode: frame.ExitCode, reason: frame.Message}
					return
				case terminalFrameError:
					outcomeCh <- outcome{reason: frame.Message}
					return
				}
			}
		}
	}()

	stdinFailed := make(chan error, 1)
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := stdin.Read(buffer)
			if n > 0 {
				if writeErr := writeFrame(websocket.BinaryMessage, buffer[:n]); writeErr != nil {
					stdinFailed <- writeErr
					return
				}
			}
			if err != nil {
				if err != io.EOF {
					stdinFailed <- err
				}
				return
			}
		}
	}()

	// terminalError converts a terminal outcome into the CLI error contract.
	terminalError := func(result outcome) error {
		if result.reason != "" && result.exitCode == nil {
			return fail("TERMINAL_ERROR", 1, false, "终端会话结束："+result.reason)
		}
		code := int32(0)
		if result.exitCode != nil {
			code = *result.exitCode
		}
		if code == 0 {
			return nil
		}
		return &Error{Code: "CONTAINER_EXIT", Message: fmt.Sprintf("容器退出，退出码 %d", code), Retryable: false, Exit: int(code)}
	}
	// exitOutcome drains one pending outcome so the container exit always wins
	// over a broken stdin pipe or a dropped connection that raced with it.
	exitOutcome := func() (outcome, bool) {
		select {
		case result := <-outcomeCh:
			return result, true
		default:
			return outcome{}, false
		}
	}
	waitCompletion := func() error {
		select {
		case result := <-outcomeCh:
			return terminalError(result)
		case <-readerDone:
			if result, ok := exitOutcome(); ok {
				return terminalError(result)
			}
			return fail("UNAVAILABLE", 7, true, "终端连接中断")
		case err := <-stdinFailed:
			if result, ok := exitOutcome(); ok {
				return terminalError(result)
			}
			return fail("INVALID_ARGUMENT", 2, false, "读取标准输入失败："+err.Error())
		case <-cmd.Context().Done():
			return rpcError(cmd.Context().Err())
		}
	}

	// Wait until the terminal finishes: a clean stdin EOF just removes the
	// pump from the picture and the loop keeps streaming server output until
	// the container exits; stdin read errors propagate unless the container
	// already exited, in which case the exit outcome takes priority.
	return waitCompletion()
}
