package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// defaultTimeout is used when callers pass a non-positive timeout.
	defaultTimeout = 30 * time.Second

	// maxRedirectHops caps redirect hops followed by the registry blob
	// redirect client.
	maxRedirectHops = 5

	// minTLSVersion is the floor for every outbound TLS connection.
	minTLSVersion = tls.VersionTLS12
)

// hopCredentialHeaders are stripped from every redirect hop of the registry
// blob redirect client so a cross-host redirect never receives credentials
// meant for the original registry host.
var hopCredentialHeaders = []string{"Authorization", "Cookie", "Proxy-Authorization", "Referer"}

// ValidateURL parses rawURL and verifies it is safe for the given purpose:
// https by default; plain http:// only when the purpose allowlist sets
// AllowHTTP AND the target host and every resolved IP are explicitly
// allowlisted private targets; a non-empty host without userinfo credentials;
// and every DNS address inside the outbound trust boundary. The returned URL
// is unchanged; transports created by this package dial a re-validated
// literal IP, so a later DNS flip cannot bypass these checks.
//
// Error messages never echo the raw URL, its userinfo or its query string.
func (p *Policy) ValidateURL(ctx context.Context, purpose Purpose, rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		// url.Parse errors embed the raw input, which may contain
		// credentials; return a generic reason instead.
		return nil, errors.New("netguard: URL is not parseable")
	}
	if u.User != nil {
		return nil, errors.New("netguard: URL must not embed userinfo credentials")
	}
	if u.Hostname() == "" {
		return nil, errors.New("netguard: URL has no host")
	}
	switch u.Scheme {
	case "https":
	case "http":
	default:
		return nil, fmt.Errorf("netguard: scheme %q is not allowed; use https", u.Scheme)
	}
	if port := u.Port(); port != "" {
		if _, err := parsePort(port); err != nil {
			return nil, err
		}
	}

	addrs, err := p.resolveAndValidate(ctx, purpose, u.Hostname())
	if err != nil {
		return nil, err
	}
	if u.Scheme == "http" {
		if err := requirePlainHTTPTarget(p.allowlistFor(purpose), u.Hostname(), addrs); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// ValidateURLStatic validates rawURL against the purpose policy without
// performing any DNS lookup. It is intended for config write paths
// (create/update) that must reject forbidden schemes, credentials, empty
// hosts, localhost, and disallowed literal IPs before persisting, while
// remaining usable offline. Outbound sends must still use ValidateURL and
// NewHTTPClient to enforce DNS resolution checks and prevent DNS rebinding.
func (p *Policy) ValidateURLStatic(purpose Purpose, rawURL string) (*url.URL, error) {
	if strings.ContainsAny(rawURL, "\r\n") {
		return nil, errors.New("netguard: URL must not contain newline characters")
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, errors.New("netguard: URL is not parseable")
	}
	if u.User != nil {
		return nil, errors.New("netguard: URL must not embed userinfo credentials")
	}
	if u.Hostname() == "" {
		return nil, errors.New("netguard: URL has no host")
	}
	switch u.Scheme {
	case "https":
	case "http":
	default:
		return nil, fmt.Errorf("netguard: scheme %q is not allowed; use https", u.Scheme)
	}
	if port := u.Port(); port != "" {
		if _, err := parsePort(port); err != nil {
			return nil, err
		}
	}
	al := p.allowlistFor(purpose)
	host := canonicalHost(u.Hostname())
	if host == "" {
		return nil, errors.New("netguard: URL has no host")
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if a.Zone() != "" {
			return nil, fmt.Errorf("netguard: IPv6 zone identifier for host %s is not allowed for purpose %s", host, purpose)
		}
		a = a.Unmap()
		restricted := classifyIP(a)
		if restricted != "" && !al.matchesHost(host) && !al.permitsAddr(a) {
			return nil, fmt.Errorf("netguard: %s address %s for host %s is not allowed for purpose %s",
				restricted, a, host, purpose)
		}
		if u.Scheme == "http" {
			if err := requirePlainHTTPTarget(al, host, []netip.Addr{a}); err != nil {
				return nil, err
			}
		}
		return u, nil
	}
	if (host == "localhost" || strings.HasSuffix(host, ".localhost")) && !al.matchesHost(host) {
		return nil, fmt.Errorf("netguard: loopback host %s is not allowed for purpose %s", host, purpose)
	}
	if u.Scheme == "http" {
		if !al.AllowHTTP {
			return nil, errors.New("netguard: plain http is not allowed; use https")
		}
		if !al.matchesHost(host) {
			return nil, fmt.Errorf("netguard: plain http is only allowed for explicitly allowlisted private targets (host %s)", host)
		}
	}
	return u, nil
}

// requirePlainHTTPTarget enforces that plain http:// is only used for
// explicitly allowlisted private targets: AllowHTTP must be set and every
// resolved address must be an otherwise-blocked (private) one.
func requirePlainHTTPTarget(al Allowlist, host string, addrs []netip.Addr) error {
	if !al.AllowHTTP {
		return errors.New("netguard: plain http is not allowed; use https")
	}
	if !allAddressesRestricted(addrs) {
		return fmt.Errorf("netguard: plain http is only allowed for explicitly allowlisted private targets (host %s)", host)
	}
	return nil
}

// requireHTTPAllowed is the fail-closed backstop applied inside RoundTrip so
// bypassing ValidateURL cannot smuggle an http:// request through a guarded
// transport.
func (p *Policy) requireHTTPAllowed(ctx context.Context, purpose Purpose, host string) error {
	al := p.allowlistFor(purpose)
	if !al.AllowHTTP {
		return errors.New("netguard: plain http is not allowed; use https")
	}
	addrs, err := p.resolveAndValidate(ctx, purpose, host)
	if err != nil {
		return err
	}
	return requirePlainHTTPTarget(al, canonicalHost(host), addrs)
}

// parsePort validates a decimal port string for the 1..65535 range.
func parsePort(portStr string) (int, error) {
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, errors.New("netguard: port is out of range (1-65535)")
	}
	return port, nil
}

// NewHTTPClient returns an *http.Client enforcing the outbound boundary for
// purpose: no proxy, TLS >= 1.2, DNS resolved then every address validated
// before dialing a validated literal IP directly (defeating DNS rebinding
// while TLS keeps the original hostname as ServerName), and redirects never
// followed automatically (3xx responses are returned as-is). Callers are
// expected to vet request URLs with Policy.ValidateURL, but the transport
// also fails closed on its own: RoundTrip rejects any scheme other than
// https (or explicitly allowlisted plain http) before dialing.
func NewHTTPClient(policy *Policy, purpose Purpose, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil, // never route outbound traffic through a proxy
		DialContext:           policy.dialContextFunc(purpose, dialer),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   timeout,
		ExpectContinueTimeout: time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: minTLSVersion},
	}
	return &http.Client{
		Transport: &guardRoundTripper{base: transport, policy: policy, purpose: purpose},
		Timeout:   timeout,
		// Never follow redirects automatically: each 3xx is returned to the
		// caller, which must re-validate the Location target itself.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// dialContextFunc returns a DialContext that resolves addr's host, validates
// every returned address for purpose, then dials a validated literal IP
// directly. A DNS answer that flips between validation and dial cannot
// bypass the guard because the validated address itself is dialed.
func (p *Policy) dialContextFunc(purpose Purpose, dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return p.dialContextWith(purpose, dialer.DialContext)
}

func (p *Policy) dialContextWith(purpose Purpose, rawDial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, errors.New("netguard: dial address is malformed")
		}
		port, err := parsePort(portStr)
		if err != nil {
			return nil, err
		}
		addrs, err := p.resolveAndValidate(ctx, purpose, host)
		if err != nil {
			return nil, err
		}
		var lastErr error = errors.New("netguard: no validated address to dial")
		for _, a := range addrs {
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
			conn, err := rawDial(ctx, dialNetwork, netip.AddrPortFrom(a, uint16(port)).String())
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

// guardRoundTripper is the fail-closed outer layer of guarded transports: it
// rejects disallowed schemes and (for the registry redirect client)
// disallowed methods before any bytes leave the process.
type guardRoundTripper struct {
	base    http.RoundTripper
	policy  *Policy
	purpose Purpose
	methods map[string]bool // nil = any method
}

func (g *guardRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if g.methods != nil && !g.methods[req.Method] {
		return nil, fmt.Errorf("netguard: method %s is not allowed for purpose %s", req.Method, g.purpose)
	}
	switch req.URL.Scheme {
	case "https":
	case "http":
		if err := g.policy.requireHTTPAllowed(req.Context(), g.purpose, req.URL.Hostname()); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("netguard: scheme %q is not allowed; use https", req.URL.Scheme)
	}
	return g.base.RoundTrip(req)
}

// NewUnauthenticatedBlobRedirectClient returns an *http.Client for registry
// cross-host GET-blob redirects: the PurposeRegistry transport (no proxy,
// DNS-verified direct-IP dial, TLS >= 1.2), GET/HEAD only, and at most
// maxRedirectHops redirects — each redirect target is re-validated via
// Policy.ValidateURL under PurposeRegistry, and Authorization, Cookie,
// Proxy-Authorization and Referer are stripped before every hop so a
// cross-host redirect never receives registry credentials.
func NewUnauthenticatedBlobRedirectClient(policy *Policy, timeout time.Duration) *http.Client {
	client := NewHTTPClient(policy, PurposeRegistry, timeout)
	client.Transport.(*guardRoundTripper).methods = map[string]bool{"GET": true, "HEAD": true}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > maxRedirectHops {
			return fmt.Errorf("netguard: stopped after %d redirects", maxRedirectHops)
		}
		// Re-validate the redirect target under PurposeRegistry: https-only
		// by default, every resolved IP inside the boundary.
		if _, err := policy.ValidateURL(req.Context(), PurposeRegistry, req.URL.String()); err != nil {
			return err
		}
		for _, header := range hopCredentialHeaders {
			req.Header.Del(header)
		}
		return nil
	}
	return client
}
