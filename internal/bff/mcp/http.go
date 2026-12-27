package mcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/yumme-dev/yumme/internal/domains/authorization"
	"github.com/yumme-dev/yumme/internal/lib/authscope"
)

const maxRequestBytes = 4 << 20
const ResourcePath = "/mcp"
const MetadataPath = "/.well-known/oauth-protected-resource/mcp"

var resourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// NewHTTPHandler 返回统一的实例级远程 MCP 与受保护资源元数据 handler。
// 入口同时支持 PAT（ym_pat_ 前缀）与 OAuth Bearer；Stateless 模式确保每次请求重新认证。
func NewHTTPHandler(config Config, services Services) (http.Handler, error) {
	base, err := validateBase(config.PublicBaseURL, config.AllowInsecureLoopback)
	if err != nil || (config.AuthenticatePAT == nil && config.AuthenticateOAuth == nil) {
		return nil, errors.New("MCP 配置或认证器无效")
	}
	timeout := config.RequestTimeout
	if timeout == 0 {
		timeout = 20 * time.Second
	}
	if timeout < time.Second || timeout > 30*time.Second {
		return nil, errors.New("MCP 请求超时须在 1～30 秒之间")
	}
	resource := base + ResourcePath
	metadataURL := base + MetadataPath
	// SDK 服务器与全部工具注册只在启动时构建一次；每请求主体经
	// context.Context 传入，共享单例不再按请求重建全部工具 schema。
	server := newServer(scope{baseURL: base, services: services})
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{
		Stateless: true, MaxRequestBodyBytes: maxRequestBytes, PropagateRequestCancellation: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.EscapedPath() != r.URL.Path || r.URL.RawQuery != "" || r.URL.Fragment != "" {
			http.Error(w, "无效资源", http.StatusBadRequest)
			return
		}
		// Resolve the live OAuth switch lazily so valid PAT requests avoid an
		// extra database read on every /mcp call.
		var oauthStateChecked bool
		var oauthStateEnabled bool
		var oauthStateErr error
		checkOAuthEnabled := func() (bool, error) {
			if oauthStateChecked {
				return oauthStateEnabled, oauthStateErr
			}
			oauthStateChecked = true
			oauthStateEnabled = config.AuthenticateOAuth != nil
			if oauthStateEnabled && config.OAuthEnabled != nil {
				enabled, err := config.OAuthEnabled(r.Context())
				if err != nil {
					oauthStateEnabled = false
					oauthStateErr = err
					return false, err
				}
				oauthStateEnabled = enabled
			}
			return oauthStateEnabled, nil
		}
		if r.URL.Path == MetadataPath {
			enabled, err := checkOAuthEnabled()
			if err != nil {
				http.Error(w, "无法读取授权策略", http.StatusServiceUnavailable)
				return
			}
			if !enabled {
				http.NotFound(w, r)
				return
			}
			sdkauth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
				Resource:               resource,
				AuthorizationServers:   []string{base},
				ScopesSupported:        authscope.OAuthSupportedScopes(),
				BearerMethodsSupported: []string{"header"},
			}).ServeHTTP(w, r)
			return
		}
		if r.URL.Path != ResourcePath {
			http.NotFound(w, r)
			return
		}
		// MCP 仅允许可信站点和无 Origin 的非浏览器客户端；元数据本身仍可公开跨域发现。
		origins := r.Header.Values("Origin")
		if len(origins) > 1 || len(origins) == 1 && origins[0] != base {
			http.Error(w, "不允许跨域请求", http.StatusForbidden)
			return
		}
		writeUnauthorized := func(msg, errCode string) {
			enabled, err := checkOAuthEnabled()
			if err != nil {
				http.Error(w, "无法读取授权策略", http.StatusServiceUnavailable)
				return
			}
			if enabled {
				challenge := fmt.Sprintf(`Bearer resource_metadata=%q`, metadataURL)
				if errCode != "" {
					w.Header().Set("WWW-Authenticate", challenge+`, error="`+errCode+`"`)
				} else {
					w.Header().Set("WWW-Authenticate", challenge)
				}
			}
			http.Error(w, msg, http.StatusUnauthorized)
		}
		authHeaders := r.Header.Values("Authorization")
		if len(authHeaders) != 1 {
			writeUnauthorized("需要 Bearer 凭证（PAT 或 OAuth）", "")
			return
		}
		parts := strings.Fields(authHeaders[0])
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || len(parts[1]) > 4096 {
			writeUnauthorized("需要 Bearer 凭证（PAT 或 OAuth）", "")
			return
		}
		token := parts[1]
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		var p authorization.Principal
		// 认证结果写入请求局部变量：闭包外层的 err 被所有并发请求共享，
		// 这里绝不能复用（并发认证会互相覆写）。
		var authErr error
		if strings.HasPrefix(token, "ym_pat_") {
			if config.AuthenticatePAT == nil {
				writeUnauthorized("凭证无效", "invalid_token")
				return
			}
			p, authErr = config.AuthenticatePAT(ctx, token, resource)
			if authErr != nil || p.UserID == "" || p.TokenID == "" || p.AuthKind != "" || p.Audience != resource {
				writeUnauthorized("PAT 凭证无效", "invalid_token")
				return
			}
		} else {
			enabled, err := checkOAuthEnabled()
			if err != nil {
				http.Error(w, "无法读取授权策略", http.StatusServiceUnavailable)
				return
			}
			if !enabled {
				writeUnauthorized("OAuth 未启用或凭证无效", "invalid_token")
				return
			}
			p, authErr = config.AuthenticateOAuth(ctx, token, resource)
			if authErr != nil || p.UserID == "" || p.AuthKind != "oauth" || p.TokenID != "" || p.OAuthGrantID == "" || p.OAuthTokenSignature == "" || p.Audience != resource {
				writeUnauthorized("OAuth 凭证无效", "invalid_token")
				return
			}
		}
		// SDK 对每次 stateless 请求建立独立会话。移除认证头，防止工具意外读取原始令牌；
		// 主体只经 context.Context 传给工具处理器，缺失时闭环拒绝。
		request := r.Clone(withPrincipal(ctx, p))
		request.Header = r.Header.Clone()
		request.Header.Del("Authorization")
		request.Header.Del("Cookie")
		handler.ServeHTTP(w, request)
	}), nil
}

func validateBase(raw string, allowLoopback bool) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.RawPath != "" {
		return "", errors.New("无效公开地址")
	}
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		if !(allowLoopback && u.Scheme == "http" && (u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()))) {
			return "", errors.New("公开地址必须为 HTTPS")
		}
	}
	return strings.TrimRight(raw, "/"), nil
}
