package terminal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/naming"

	"github.com/gorilla/websocket"
)

// PathTemplate is the browser-facing route; mount with Gin via
//
//	router.GET("/ws/workspaces/:workspaceId/apps/:appId/terminal", gin.WrapH(handler))
//
// (the wrapped request keeps the concrete path, which ServeHTTP parses) or
// with any net/http mux.
const PathTemplate = "/ws/workspaces/{workspaceId}/apps/{appId}/terminal"

var terminalPathPattern = regexp.MustCompile(`^/ws/workspaces/([^/]+)/apps/([^/]+)/terminal$`)

// Handler upgrades authenticated, same-origin browser requests to terminal
// WebSockets and hands them to the Broker. Rejections stay plain HTTP
// (401/403/404/429) so the browser sees a clean status before any upgrade.
type Handler struct {
	broker     *Broker
	resolver   TargetResolver
	auditor    Auditor
	baseURL    *url.URL
	originHost string
	upgrader   websocket.Upgrader
}

// Config wires the handler; Broker may be injected for shared limits across
// mounts, otherwise it is built from BrokerConfig.
type Config struct {
	PublicBaseURL string
	Resolver      TargetResolver
	Transport     ExecTransport
	Auditor       Auditor
	Broker        *Broker
	BrokerConfig  BrokerConfig
}

// NewHandler validates the public base URL and wires the upgrade endpoint.
func NewHandler(config Config) (*Handler, error) {
	if config.Resolver == nil {
		return nil, errors.New("terminal handler requires a target resolver")
	}
	if config.Transport == nil {
		return nil, errors.New("terminal handler requires an exec transport")
	}
	if config.Auditor == nil {
		return nil, errors.New("terminal handler requires an auditor")
	}
	base, err := url.Parse(strings.TrimRight(config.PublicBaseURL, "/"))
	if err != nil || base.Host == "" || base.User != nil || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, errors.New("PUBLIC_BASE_URL must be an explicit HTTP(S) site root for terminal origin checks")
	}
	broker := config.Broker
	if broker == nil {
		broker, err = NewBroker(config.BrokerConfig, config.Transport, config.Auditor)
		if err != nil {
			return nil, err
		}
	}
	// Same scheme://host origin as the session middleware: browsers always
	// send Origin on WebSocket handshakes, so a mismatch is cross-origin
	// hijacking and is rejected before authentication or upgrade.
	originHost := base.Scheme + "://" + base.Host
	return &Handler{
		broker:     broker,
		resolver:   config.Resolver,
		auditor:    config.Auditor,
		baseURL:    base,
		originHost: originHost,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			// Strict single-origin check; Subprotocols unused (JSON + binary).
			CheckOrigin: func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				return origin == "" || origin == originHost
			},
		},
	}, nil
}

// Broker exposes the session broker (w8 wires worker output routing).
func (h *Handler) Broker() *Broker { return h.broker }

// ServeHTTP implements http.Handler; compatible with gin.WrapH.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	workspaceID, appID, ok := parseTerminalPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// 1. Same-origin gate: browsers always send Origin on WS handshakes.
	if origin := r.Header.Get("Origin"); origin != "" && origin != h.originHost {
		h.reject(w, workspaceID, appID, authorization.Principal{}, http.StatusForbidden, "permission_denied", "请求来源不受信任", "DENIED_ORIGIN")
		return
	}
	// 2. Authentication: the session middleware (cookie or validated Bearer)
	// must have populated a principal; anything else is unauthenticated.
	principal, authErr := authorization.FromContext(r.Context())
	if authErr != nil {
		h.reject(w, workspaceID, appID, authorization.Principal{}, http.StatusUnauthorized, "unauthenticated", "请先登录", "DENIED_UNAUTHENTICATED")
		return
	}
	// 3. Authorization + target lookup (workspace/app membership + runtime:write).
	envIDOrSlug := trimQuery(r.URL.Query().Get("environment_id"))
	if envIDOrSlug == "" {
		envIDOrSlug = trimQuery(r.URL.Query().Get("env"))
	}
	// 部署槽位：空串由 resolver 归一化为内置 default 槽位；非空必须是合法部署 slug。
	deploymentSlug := strings.TrimSpace(r.URL.Query().Get("deployment"))
	if deploymentSlug != "" && !naming.ValidDeploymentSlug(deploymentSlug) {
		h.reject(w, workspaceID, appID, principal, http.StatusBadRequest, "invalid_argument", "deployment 参数必须是合法的部署标识", "DENIED_400")
		return
	}
	target, resolveErr := h.resolver.ResolveTerminalTarget(r.Context(), principal, workspaceID, appID, envIDOrSlug, deploymentSlug)
	if resolveErr != nil {
		status, code, message := resolveStatus(resolveErr)
		h.reject(w, workspaceID, appID, principal, status, code, message, "DENIED_"+strconv.Itoa(status))
		return
	}
	// 4. Terminal options from query parameters.
	shell, shellErr := resolveShellParam(r.URL.Query().Get("shell"))
	if shellErr != nil {
		h.reject(w, workspaceID, appID, principal, http.StatusBadRequest, "invalid_argument", "shell 参数只支持 sh 或 bash", "DENIED_SHELL")
		return
	}
	podName := trimQuery(r.URL.Query().Get("pod"))
	container := trimQuery(r.URL.Query().Get("container"))
	cols := clampQueryInt(r.URL.Query().Get("cols"), 80)
	rows := clampQueryInt(r.URL.Query().Get("rows"), 24)
	// 5. Capacity: limits are enforced before hijacking the connection.
	session, reserveErr := h.broker.Reserve(principal, target, shell, podName, container, uint32(cols), uint32(rows))
	if reserveErr != nil {
		if errors.Is(reserveErr, ErrClosed) {
			h.reject(w, workspaceID, appID, principal, http.StatusServiceUnavailable, "unavailable", "服务正在关闭", ReasonShutdown)
			return
		}
		h.reject(w, workspaceID, appID, principal, http.StatusTooManyRequests, "resource_exhausted", "终端会话数已达上限", "DENIED_CAPACITY")
		return
	}
	// 6. Upgrade; on failure the upgrader already wrote the HTTP error.
	conn, upgradeErr := h.upgrader.Upgrade(w, r, nil)
	if upgradeErr != nil {
		h.broker.Abandon(session)
		return
	}
	h.broker.Run(session, conn)
}

// reject writes the JSON error body and audits the denied attempt.
func (h *Handler) reject(w http.ResponseWriter, workspaceID, appID string, principal authorization.Principal, status int, code, message, result string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"code":%q,"message":%q}`, code, message)
	auditCtx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()
	h.auditor.RecordTerminalSession(auditCtx, principal, workspaceID, appID, result)
}

// parseTerminalPath extracts workspace/app ids from the concrete route path.
func parseTerminalPath(path string) (workspaceID, appID string, ok bool) {
	matches := terminalPathPattern.FindStringSubmatch(path)
	if len(matches) != 3 {
		return "", "", false
	}
	return matches[1], matches[2], true
}

// resolveShellParam maps the shell query parameter onto the worker-side
// allowlist; empty defaults to sh.
func resolveShellParam(value string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return []string{"/bin/sh"}, nil
	case "sh":
		return []string{"/bin/sh"}, nil
	case "bash":
		return []string{"/bin/bash"}, nil
	default:
		return nil, fmt.Errorf("shell %q is not allowed", value)
	}
}

// resolveStatus maps resolver/authorization failures onto HTTP statuses.
func resolveStatus(err error) (int, string, string) {
	switch {
	case errors.Is(err, authorization.ErrUnauthenticated):
		return http.StatusUnauthorized, "unauthenticated", "请先登录"
	case errors.Is(err, authorization.ErrDenied):
		return http.StatusForbidden, "permission_denied", "没有执行此操作的权限"
	case errors.Is(err, authorization.ErrNotFound):
		return http.StatusNotFound, "not_found", "资源不存在或无权访问"
	default:
		return http.StatusServiceUnavailable, "unavailable", "目标解析暂不可用"
	}
}

func trimQuery(value string) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > 253 {
		return trimmed[:253]
	}
	return trimmed
}

func clampQueryInt(value string, fallback int64) int64 {
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fallback
	}
	return clampDimension(parsed, fallback, 500)
}

// compile-time interface check for the exported contract surface.
var _ http.Handler = (*Handler)(nil)
