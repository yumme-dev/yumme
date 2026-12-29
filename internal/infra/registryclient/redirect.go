package registryclient

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yumme-dev/yumme/internal/lib/netguard"
)

// maxRedirectHops caps redirect hops followed for one blob fetch, mirroring
// netguard's own redirect client limit.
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
	if len(via) > maxRedirectHops {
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

// redirectDialContext dials validated literal IPs for redirect hops: every
// candidate address is checked structurally, against the deny list, and
// against the netguard PurposeRegistry policy on its own literal value, so a
// DNS answer that flips between validation and dial cannot bypass the guard
// while TLS keeps the hostname from the URL.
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
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(ips) == 0 {
		return nil, ErrNetwork
	}
	dialer := net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	var last error
	for _, entry := range ips {
		ip := entry.IP
		if !redirectIPStructurallySafe(ip) || g.denied[ip.String()] || !g.policyAllowsAddr(ctx, ip, port) {
			return nil, ErrUnsafeTarget
		}
		connection, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), portStr))
		if dialErr == nil {
			return connection, nil
		}
		last = dialErr
	}
	return nil, last
}

// redirectIPStructurallySafe rejects address shapes that are never legitimate
// redirect targets regardless of policy: unspecified, multicast and
// link-local (cloud metadata) addresses.
func redirectIPStructurallySafe(ip net.IP) bool {
	return ip != nil && !ip.IsUnspecified() && !ip.IsMulticast() && !ip.IsLinkLocalUnicast() && !ip.IsLinkLocalMulticast() && !ip.Equal(net.ParseIP("100.100.100.200"))
}

// policyAllowsAddr validates one literal address against the netguard
// PurposeRegistry policy. Private-network exceptions must be granted as CIDR
// entries: host-entry-only exceptions are deliberately not honored here
// because validating the dialed IP literal is what keeps a DNS flip between
// resolution and dial from bypassing the guard.
func (g *guardTransport) policyAllowsAddr(ctx context.Context, ip net.IP, port int) bool {
	literal := ip.String()
	if ip.To4() == nil {
		literal = "[" + literal + "]"
	}
	_, err := g.policy.ValidateURL(ctx, netguard.PurposeRegistry, "https://"+literal+":"+strconv.Itoa(port)+"/")
	return err == nil
}
