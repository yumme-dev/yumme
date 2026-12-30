package registryclient

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/netguard"
)

// maxRedirectHops caps the total redirect hops followed for one blob fetch:
// the registry's own 3xx response is hop 1 (the redirect client starts with
// an empty via chain), so at most 4 further chained hops are added.
const maxRedirectHops = 5

// redirectCredentialHeaders are stripped from every redirected blob request so
// registry credentials are never forwarded to the CDN or any redirect target.
var redirectCredentialHeaders = []string{"Authorization", "Cookie", "Proxy-Authorization", "Referer"}

// blobDigestPattern matches exactly the OCI blob digest path segment:
// sha256 followed by 64 lowercase hex characters.
var blobDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// isRedirectStatus reports whether the status is a redirect that may be
// followed at all (301/302/303/307/308); other 3xx codes stay rejected.
func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// isOCIBlobPath matches exactly /v2/<repo>/blobs/sha256:<64 lowercase hex> and
// nothing else: manifests, tag lists, /v2/, token endpoints and
// /blobs/uploads/ never match, so only true blob GET/HEAD responses can ever
// trigger a redirect follow.
func isOCIBlobPath(path string) bool {
	if !strings.HasPrefix(path, "/v2/") {
		return false
	}
	rest := path[len("/v2/"):]
	index := strings.LastIndex(rest, "/blobs/")
	if index <= 0 {
		return false
	}
	repo, digest := rest[:index], rest[index+len("/blobs/"):]
	return repo != "" && blobDigestPattern.MatchString(digest)
}

// newRedirectClient builds the dedicated unauthenticated client that follows
// safe cross-host blob redirects. netguard.NewUnauthenticatedBlobRedirectClient
// defines the reference semantics (PurposeRegistry transport, GET/HEAD only,
// hop limit, per-hop validation, credential stripping), but its transport is
// intentionally opaque, so registryclient rebuilds the same contract from
// netguard's exported validation API to additionally honor the admin-provided
// TLSConfig on redirect hops, enforce the registry-specific DeniedHosts on
// every hop, and let Client.Close eagerly release idle redirect connections.
func newRedirectClient(guard *guardTransport, tlsConfig *tls.Config, timeout time.Duration) *http.Client {
	redirectTLS := &tls.Config{MinVersion: tls.VersionTLS12}
	if tlsConfig != nil {
		redirectTLS = tlsConfig.Clone()
		if redirectTLS.MinVersion < tls.VersionTLS12 {
			redirectTLS.MinVersion = tls.VersionTLS12
		}
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           guard.redirectDialContext,
		TLSClientConfig:       redirectTLS,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{Transport: transport, Timeout: timeout, CheckRedirect: guard.followRedirect}
}

// followBlobRedirect resolves the Location of an accepted blob redirect and
// fetches it through the unauthenticated redirect client. The clean request
// carries no credential headers, so nothing intended for the registry host can
// leak to the CDN.
func (g *guardTransport) followBlobRedirect(request *http.Request, location string) (*http.Response, error) {
	ctx := request.Context()
	loc, err := url.Parse(location)
	if err != nil {
		return nil, ErrUnsafeTarget
	}
	target := request.URL.ResolveReference(loc)
	if err := g.checkRedirectTarget(ctx, target); err != nil {
		return nil, err
	}
	clean, err := http.NewRequestWithContext(ctx, request.Method, target.String(), nil)
	if err != nil {
		return nil, ErrUnsafeTarget
	}
	response, err := g.redirects.Do(clean)
	if err != nil {
		if errors.Is(err, ErrUnsafeTarget) {
			return nil, ErrUnsafeTarget
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, ErrNetwork
	}
	if response.ContentLength > g.maxBytes {
		_ = response.Body.Close()
		return nil, ErrTooLarge
	}
	response.Body = &boundedBody{inner: response.Body, remaining: g.maxBytes}
	return response, nil
}

// redirectResponse decides what to do with a 3xx from the registry: only
// 301/302/303/307/308 on a GET/HEAD for an exact OCI blob path with a
// non-empty Location may be followed; every other redirect keeps the
// historical blanket rejection so manifests, tags, token endpoints, upload
// sessions and mutating methods can never be redirected anywhere.
func (g *guardTransport) redirectResponse(request *http.Request, response *http.Response) (*http.Response, error) {
	location := response.Header.Get("Location")
	_ = response.Body.Close()
	redirectable := isRedirectStatus(response.StatusCode) &&
		(request.Method == http.MethodGet || request.Method == http.MethodHead) &&
		isOCIBlobPath(request.URL.Path) &&
		location != ""
	if !redirectable {
		return nil, ErrUnsafeTarget
	}
	return g.followBlobRedirect(request, location)
}

// followRedirect is the redirect client's CheckRedirect: hop limit, GET/HEAD
// only, per-hop target validation, and credential stripping before each hop.
func (g *guardTransport) followRedirect(request *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirectHops {
		return ErrUnsafeTarget
	}
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		return ErrUnsafeTarget
	}
	if err := g.checkRedirectTarget(request.Context(), request.URL); err != nil {
		return err
	}
	for _, header := range redirectCredentialHeaders {
		request.Header.Del(header)
	}
	return nil
}

// checkRedirectTarget validates one redirect hop target: the scheme must be
// HTTPS unless the netguard policy explicitly allows this plain-HTTP private
// target, no userinfo credentials, and every resolved address inside the
// outbound boundary; the registry's explicit deny list always wins.
func (g *guardTransport) checkRedirectTarget(ctx context.Context, target *url.URL) error {
	if _, err := g.policy.ValidateURL(ctx, netguard.PurposeRegistry, target.String()); err != nil {
		return ErrUnsafeTarget
	}
	if g.denied[strings.ToLower(target.Host)] || g.denied[strings.ToLower(target.Hostname())] {
		return ErrUnsafeTarget
	}
	return nil
}

// redirectDialContext dials validated literal IPs for redirect hops: the
// whole DNS answer is re-resolved through the netguard policy (honoring
// PrivateHosts and custom resolvers) and every address is verified —
// structurally and against the registry deny list — BEFORE any dial, so a
// flapping or mixed DNS answer fails closed instead of dialing the first
// acceptable address, while TLS keeps the hostname from the URL.
func (g *guardTransport) redirectDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, ErrUnsafeTarget
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return nil, ErrUnsafeTarget
	}
	if g.denied[strings.ToLower(host)] {
		return nil, ErrUnsafeTarget
	}
	addrs, err := g.policy.ResolveAndValidate(ctx, netguard.PurposeRegistry, host)
	if err != nil {
		// ResolveAndValidate already fails closed on any blocked or
		// non-allowlisted address (mixed DNS): reject before dialing.
		return nil, ErrUnsafeTarget
	}
	// First pass over ALL addresses BEFORE dialing any IP: every address must
	// be structurally safe and free of the registry deny list, otherwise the
	// whole answer is rejected.
	validated := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		a := addr.Unmap()
		if !redirectAddrStructurallySafe(a) || g.denied[a.String()] {
			return nil, ErrUnsafeTarget
		}
		validated = append(validated, a)
	}
	dialer := net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	var last error
	for _, a := range validated {
		if network == "tcp4" && !a.Is4() {
			continue
		}
		if network == "tcp6" && !a.Is6() {
			continue
		}
		dialNetwork := "tcp4"
		if a.Is6() {
			dialNetwork = "tcp6"
		}
		connection, dialErr := dialer.DialContext(ctx, dialNetwork, netip.AddrPortFrom(a, uint16(port)).String())
		if dialErr == nil {
			return connection, nil
		}
		last = dialErr
	}
	if last == nil {
		return nil, ErrNetwork
	}
	return nil, last
}

// redirectAddrStructurallySafe rejects address shapes that are never
// legitimate redirect targets regardless of policy: unspecified, multicast
// and link-local (cloud metadata) addresses. This is a hard floor below the
// netguard policy: an allowlist entry can never un-block these shapes.
func redirectAddrStructurallySafe(a netip.Addr) bool {
	return a.IsValid() && !a.IsUnspecified() && !a.IsMulticast() && !a.IsLinkLocalUnicast() && !a.IsLinkLocalMulticast() && a != netip.MustParseAddr("100.100.100.200")
}
