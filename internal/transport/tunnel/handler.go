// Package tunnel bridges an authenticated WebSocket client (CLI) to the
// worker mTLS Connect stream (WorkerTunnelCommand / WorkerTunnelOutput) and,
// on the worker, to Kubernetes pods/portforward via kubetunnel. The control
// plane stays stateless: sessions live only in this package's memory, frames
// are relayed opaquely without logging or auditing payloads, and lifecycle
// events (opened/denied/closed) are audited.
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/gorilla/websocket"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
	"github.com/yumme-dev/yumme/internal/lib/naming"
)

// PathTemplate is the client-facing WebSocket route; mount with Gin via
//
//	router.GET("/ws/workspaces/:workspaceId/apps/:appId/tunnel", gin.WrapH(handler))
//
// or with any net/http mux.
const PathTemplate = "/ws/workspaces/{workspaceId}/apps/{appId}/tunnel"

// SessionIDHeader returns the control-plane-generated tunnel session ID to
// the client during the HTTP 101 upgrade handshake so client and worker share
// the exact session ID for tunnelproto.NewPlainCodec(sessionID).
const SessionIDHeader = "X-Yumme-Tunnel-Session"

var tunnelPathPattern = regexp.MustCompile(`^/ws/workspaces/([^/]+)/apps/([^/]+)/tunnel$`)

// Handler upgrades authenticated WebSocket requests to tunnel sessions and
// hands them to the Broker. Rejections stay plain HTTP (400/401/403/404/429)
// before any upgrade.
type Handler struct {
	broker     *Broker
	resolver   TargetResolver
	auditor    Auditor
	baseURL    *url.URL
	originHost string
	upgrader   websocket.Upgrader
}

// Config wires the tunnel WebSocket handler. Broker may be injected to share
// limits across mounts; otherwise it is constructed from BrokerConfig.
type Config struct {
	PublicBaseURL string
	Resolver      TargetResolver
	Transport     TunnelTransport
	Auditor       Auditor
	Broker        *Broker
	BrokerConfig  BrokerConfig
}

// NewHandler validates the public base URL and wires the upgrade endpoint.
func NewHandler(config Config) (*Handler, error) {
	if config.Resolver == nil {
		return nil, errors.New("tunnel handler requires a target resolver")
	}
	if config.Transport == nil {
		return nil, errors.New("tunnel handler requires a tunnel transport")
	}
	if config.Auditor == nil {
		return nil, errors.New("tunnel handler requires an auditor")
	}
	base, err := url.Parse(strings.TrimRight(config.PublicBaseURL, "/"))
	if err != nil || base.Host == "" || base.User != nil || (base.Scheme != "http" && base.Scheme != "https") {
		return nil, errors.New("PUBLIC_BASE_URL must be an explicit HTTP(S) site root for tunnel origin checks")
	}
	broker := config.Broker
	if broker == nil {
		broker, err = NewBroker(config.BrokerConfig, config.Transport, config.Auditor)
		if err != nil {
			return nil, err
		}
	}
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
			// Same-origin when Origin is present; CLI Bearer requests omit Origin.
			CheckOrigin: func(r *http.Request) bool {
				origin := r.Header.Get("Origin")
				return origin == "" || origin == originHost
			},
		},
	}, nil
}

// Broker exposes the session broker for Wave 2C gateway output wiring.
func (h *Handler) Broker() *Broker { return h.broker }

// ServeHTTP implements http.Handler; compatible with gin.WrapH.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	workspaceID, appID, ok := parseTunnelPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// 1. Same-origin gate when Origin is present; CLI Bearer requests omit it.
	if origin := r.Header.Get("Origin"); origin != "" && origin != h.originHost {
		h.reject(w, workspaceID, appID, authorization.Principal{}, http.StatusForbidden, "permission_denied", "untrusted request origin", "DENIED_ORIGIN")
		return
	}
	// 2. Authentication: require an authenticated principal from middleware.
	principal, authErr := authorization.FromContext(r.Context())
	if authErr != nil {
		h.reject(w, workspaceID, appID, authorization.Principal{}, http.StatusUnauthorized, "unauthenticated", "authentication required", "DENIED_UNAUTHENTICATED")
		return
	}
	// 3. Parse and validate required port query parameter (1..65535).
	port, portErr := parsePortParam(r.URL.Query().Get("port"))
	if portErr != nil {
		h.reject(w, workspaceID, appID, principal, http.StatusBadRequest, "invalid_argument", portErr.Error(), "DENIED_PORT")
		return
	}
	// 4. Optional environment and deployment slot selectors.
	envIDOrSlug := trimQuery(r.URL.Query().Get("env"))
	if envIDOrSlug == "" {
		envIDOrSlug = trimQuery(r.URL.Query().Get("environment_id"))
	}
	deploymentSlug := strings.TrimSpace(r.URL.Query().Get("deployment"))
	if deploymentSlug != "" && !naming.ValidDeploymentSlug(deploymentSlug) {
		h.reject(w, workspaceID, appID, principal, http.StatusBadRequest, "invalid_argument", "invalid deployment slug", "DENIED_DEPLOYMENT")
		return
	}
	// 5. Fail-closed ScopeAppSecret check for bearer credentials before resolving.
	if !principal.HasScope(authscope.ScopeAppSecret) {
		h.reject(w, workspaceID, appID, principal, http.StatusForbidden, "permission_denied", "missing required scope app:secret", "DENIED_SCOPE")
		return
	}
	// 6. Authorization + target resolution (enforces RuntimeWrite + ScopeAppSecret).
	target, resolveErr := h.resolver.ResolveTunnelTarget(r.Context(), principal, workspaceID, appID, envIDOrSlug, deploymentSlug, port)
	if resolveErr != nil {
		status, code, message := resolveStatus(resolveErr)
		h.reject(w, workspaceID, appID, principal, status, code, message, "DENIED_"+strconv.Itoa(status))
		return
	}
	target.Port = port
	// 7. Capacity enforcement before hijacking the connection.
	session, reserveErr := h.broker.Reserve(principal, target)
	if reserveErr != nil {
		if errors.Is(reserveErr, ErrClosed) {
			h.reject(w, workspaceID, appID, principal, http.StatusServiceUnavailable, "unavailable", "tunnel broker is shutting down", ReasonShutdown)
			return
		}
		h.reject(w, workspaceID, appID, principal, http.StatusTooManyRequests, "resource_exhausted", "tunnel session limit reached", "DENIED_CAPACITY")
		return
	}
	// 8. Upgrade WebSocket, handing the session ID back via response header.
	responseHeader := http.Header{SessionIDHeader: []string{session.id}}
	conn, upgradeErr := h.upgrader.Upgrade(w, r, responseHeader)
	if upgradeErr != nil {
		h.broker.Abandon(session)
		return
	}
	h.broker.Run(session, conn, h.resolver)
}

func (h *Handler) reject(w http.ResponseWriter, workspaceID, appID string, principal authorization.Principal, status int, code, message, result string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"code":%q,"message":%q}`, code, message)
	auditCtx, cancel := context.WithTimeout(context.Background(), auditTimeout)
	defer cancel()
	h.auditor.RecordTunnelEvent(auditCtx, EventDenied, principal, workspaceID, appID, "", result)
}

func parseTunnelPath(path string) (workspaceID, appID string, ok bool) {
	matches := tunnelPathPattern.FindStringSubmatch(path)
	if len(matches) != 3 {
		return "", "", false
	}
	return matches[1], matches[2], true
}

func parsePortParam(raw string) (int32, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("port query parameter is required")
	}
	parsed, err := strconv.Atoi(trimmed)
	if err != nil || parsed < 1 || parsed > 65535 {
		return 0, errors.New("port query parameter must be an integer in 1..65535")
	}
	return int32(parsed), nil
}

func resolveStatus(err error) (int, string, string) {
	switch {
	case errors.Is(err, authorization.ErrUnauthenticated):
		return http.StatusUnauthorized, "unauthenticated", "authentication required"
	case errors.Is(err, authorization.ErrDenied):
		return http.StatusForbidden, "permission_denied", "permission denied"
	case errors.Is(err, authorization.ErrNotFound):
		return http.StatusNotFound, "not_found", "resource not found"
	default:
		return http.StatusServiceUnavailable, "unavailable", "target resolution unavailable"
	}
}

func trimQuery(value string) string {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > 253 {
		return trimmed[:253]
	}
	return trimmed
}

var _ http.Handler = (*Handler)(nil)
