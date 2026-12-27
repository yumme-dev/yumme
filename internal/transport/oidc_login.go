package transport

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/yumme-dev/yumme/internal/domains/oauth"
	"github.com/yumme-dev/yumme/internal/domains/session"
	"github.com/yumme-dev/yumme/internal/lib/security"
)

const (
	// ExternalOIDCProvider is the legacy single-provider name used before
	// runtime-editable oidc_providers rows existed; new installs register
	// providers through OAuthAdminService instead.
	ExternalOIDCProvider = "team"
	OIDCCallbackPath     = "/auth/oidc/callback"
)

var oidcReturnRequest = regexp.MustCompile(`^req_[A-Za-z0-9_-]{20,100}$`)

// OIDCLogin serves the browser half of external OIDC login for every enabled
// provider. Start picks the provider from the ?provider= query parameter
// (falling back to the first enabled provider) and binds it into a short-
// lived cookie; Callback recovers the provider from that cookie so the IdP's
// fixed redirect URI stays provider-independent and the state comparison in
// oauth.Service.CompleteOIDC always matches the initiating provider.
type OIDCLogin struct {
	service  *oauth.Service
	sessions *session.Manager
	secure   bool
}

func NewOIDCLogin(service *oauth.Service, sessions *session.Manager, secure bool) *OIDCLogin {
	return &OIDCLogin{service, sessions, secure}
}

func (h *OIDCLogin) Status(w http.ResponseWriter, r *http.Request) {
	enabled, err := h.service.Enabled(r.Context())
	if err != nil {
		http.Error(w, "无法读取授权策略", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"enabled": enabled})
}

// resolveProvider returns the provider to log in with: an explicit name from
// the query parameter or JSON body, or the first enabled provider when
// omitted.
func (h *OIDCLogin) resolveProvider(r *http.Request, bodyProvider string) string {
	if name := r.URL.Query().Get("provider"); name != "" {
		return name
	}
	if name := bodyProvider; name != "" {
		return name
	}
	public, err := h.service.ListPublicOIDCProviders(r.Context())
	if err != nil || len(public) == 0 {
		return ""
	}
	return public[0].Name
}

func (h *OIDCLogin) Start(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var input struct {
		ReturnRequest string `json:"returnRequest"`
		Redirect      string `json:"redirect"`
		// Provider selects the external OIDC provider; empty resolves to the
		// first enabled provider. The ?provider= query parameter wins when
		// both are present.
		Provider string `json:"provider"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&input); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := h.sessions.AllowOIDCLogin(r.Context()); err != nil {
		if errors.Is(err, session.ErrRateLimited) {
			w.WriteHeader(http.StatusTooManyRequests)
		} else {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}
	provider := h.resolveProvider(r, input.Provider)
	if provider == "" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	destination := oidcLocalPath(input.Redirect)
	if oidcReturnRequest.MatchString(input.ReturnRequest) {
		destination = "/authorize?request_id=" + input.ReturnRequest
	}
	binding, err := security.NewToken("oidcb_")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	started, err := h.service.StartOIDC(r.Context(), provider, binding)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	value := binding + "." + base64.RawURLEncoding.EncodeToString([]byte(destination)) + "." + provider
	http.SetCookie(w, h.cookie(value, 300))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"url": started.URL})
}

func (h *OIDCLogin) Callback(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	failure := func(destination string) {
		http.Redirect(w, r, oidcRetryPath(destination), http.StatusSeeOther)
	}
	cookie, err := r.Cookie(h.cookie("", 0).Name)
	if err != nil {
		failure("")
		return
	}
	http.SetCookie(w, h.cookie("", -1))
	binding, rest, ok := strings.Cut(cookie.Value, ".")
	if !ok || len(rest) > 2048 {
		failure("")
		return
	}
	encoded, provider, _ := strings.Cut(rest, ".")
	destination, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		failure("")
		return
	}
	// Older cookies (single-provider era) carry no provider segment; resolve
	// the first enabled provider so an in-flight login still completes.
	if provider == "" {
		provider = h.resolveProvider(r, "")
	}
	if provider == "" || len(provider) > 64 {
		failure(string(destination))
		return
	}
	query := r.URL.Query()
	principal, err := h.service.CompleteOIDC(r.Context(), provider, query.Get("state"), query.Get("code"), binding)
	if err != nil || h.sessions.Establish(r.Context(), principal) != nil {
		failure(string(destination))
		return
	}
	http.Redirect(w, r, oidcLocalPath(string(destination)), http.StatusSeeOther)
}

func (h *OIDCLogin) cookie(value string, maxAge int) *http.Cookie {
	name := "yumme_oidc_binding"
	if h.secure {
		name = "__Host-" + name
	}
	return &http.Cookie{Name: name, Value: value, Path: "/", HttpOnly: true, Secure: h.secure, SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
}

func oidcLocalPath(raw string) string {
	path, err := url.ParseRequestURI(raw)
	if err != nil || len(raw) > 1024 || !strings.HasPrefix(path.Path, "/") || strings.HasPrefix(path.Path, "//") ||
		path.IsAbs() || path.Host != "" || strings.ContainsAny(path.Path, "\\\r\n\t") || path.Path == "/login" {
		return "/"
	}
	return path.String()
}

func oidcRetryPath(destination string) string {
	path := oidcLocalPath(destination)
	values := url.Values{"oidc_failed": {"true"}}
	if path != "/" {
		local, _ := url.ParseRequestURI(path)
		if id := local.Query().Get("request_id"); local.Path == "/authorize" && oidcReturnRequest.MatchString(id) {
			values.Set("return_request", id)
		} else {
			values.Set("redirect", path)
		}
	}
	return "/login?" + values.Encode()
}
