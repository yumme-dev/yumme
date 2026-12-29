package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"
)

// validateSMTPHost rejects empty hosts and hosts carrying URL-syntax or
// separator characters, so the value can only be a bare hostname (an IP
// literal is accepted and validated like any other host).
func validateSMTPHost(host string) error {
	h := canonicalHost(host)
	if h == "" {
		return errors.New("netguard: SMTP host is empty")
	}
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r >= 'A' && r <= 'Z':
		case r == '.' || r == '-' || r == '_' || r == ':': // ':' only for IPv6 literals
		default:
			return fmt.Errorf("netguard: SMTP host contains invalid character %q", string(r))
		}
	}
	return nil
}

// DialSMTP validates the SMTP target under PurposeSMTP, resolves and
// validates every returned IP, and dials the validated literal IP directly.
//
// With startTLS=false (implicit TLS, e.g. SMTPS port 465) the returned conn
// is an established *tls.Conn whose handshake was already completed under
// ctx; with startTLS=true the conn is the validated plain TCP connection and
// the caller MUST issue STARTTLS and wrap it with tls.Client(conn, cfg) —
// plaintext SMTP without TLS is never allowed.
//
// The returned TLS config pins MinVersion to TLS 1.2 and ServerName to the
// original host (not the dialed IP), so certificate verification stays bound
// to the configured hostname. Callers may attach their own RootCAs to the
// returned config before wrapping; verification itself is never disabled.
func DialSMTP(ctx context.Context, policy *Policy, host string, port int, startTLS bool) (net.Conn, *tls.Config, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateSMTPHost(host); err != nil {
		return nil, nil, err
	}
	if port < 1 || port > 65535 {
		return nil, nil, errors.New("netguard: SMTP port is out of range (1-65535)")
	}

	host = canonicalHost(host)
	addrs, err := policy.resolveAndValidate(ctx, PurposeSMTP, host)
	if err != nil {
		return nil, nil, err
	}

	cfg := &tls.Config{
		MinVersion: minTLSVersion,
		ServerName: host,
	}

	timeout := defaultTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = time.Until(deadline)
	}
	dialer := &net.Dialer{Timeout: timeout}
	var conn net.Conn
	lastErr := errors.New("netguard: no validated address to dial")
	for _, a := range addrs {
		network := "tcp4"
		if a.Is6() {
			network = "tcp6"
		}
		c, err := dialer.DialContext(ctx, network, netip.AddrPortFrom(a, uint16(port)).String())
		if err == nil {
			conn = c
			break
		}
		lastErr = err
	}
	if conn == nil {
		return nil, nil, lastErr
	}

	if startTLS {
		// Caller-driven STARTTLS: return the validated plain conn plus the
		// TLS config the caller MUST wrap it with after the handshake.
		return conn, cfg, nil
	}

	tlsConn := tls.Client(conn, cfg)
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("netguard: SMTP TLS handshake failed: %w", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return tlsConn, cfg, nil
}
