// Package netguard enforces the outbound network trust boundary shared by
// external object storage targets (S3/R2/B2), notification channels
// (Webhook/SMTP) and registry cross-host GET-blob redirects.
//
// Defaults are fail-closed:
//
//   - HTTP targets: public HTTPS only. Plain http:// requires AllowHTTP on
//     the purpose allowlist AND an explicitly allowlisted private target
//     (host and every resolved IP). It is never a global switch.
//   - SMTP: mandatory TLS (implicit TLS or caller-driven STARTTLS); plaintext
//     delivery is never allowed. TLS is pinned to at least TLS 1.2 and keeps
//     the original hostname as ServerName.
//   - Proxies are always disabled (Proxy: nil).
//   - Every DNS answer is validated: any blocked address (loopback,
//     link-local/cloud metadata, RFC1918, CGNAT, IPv6 ULA, unspecified,
//     multicast, reserved, benchmark, documentation ranges) rejects the
//     target unless the matching purpose explicitly allows it, so mixed
//     public+private DNS records fail closed.
//   - Transports dial the validated literal IP directly, so a DNS answer that
//     flips between validation and dial cannot bypass the guard (DNS
//     rebinding), while TLS keeps the original hostname as ServerName.
//   - IPv4-mapped IPv6 addresses are unmapped before every check, so
//     ::ffff:127.0.0.1 cannot bypass the IPv4 rules.
//
// Private-network exceptions live in per-purpose Allowlist entries supplied
// by the maintainer through startup flags; they are purpose-isolated and
// never widen the definition of a public address. A zero-value or nil Policy
// always means "public HTTPS only, no private access, mandatory SMTP TLS".
//
// Error messages produced by this package describe the reason and, at most,
// the hostname and IP involved; they never echo the raw URL, its userinfo or
// its query string.
//
// The package uses the standard library only, so the control-plane, CLI and
// worker binaries can share it under scripts/check-binary-deps.sh.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// Purpose isolates allowlists per outbound usage: an exception granted to one
// purpose never applies to another one.
type Purpose int

const (
	// PurposeStorage covers external object storage endpoints (S3/R2/B2).
	PurposeStorage Purpose = iota
	// PurposeNotification covers outbound webhook notification channels.
	PurposeNotification
	// PurposeRegistry covers registry cross-host GET-blob redirects.
	PurposeRegistry
	// PurposeSMTP covers outbound SMTP delivery.
	PurposeSMTP
)

// String returns a stable, secret-free label for error messages and logs.
func (p Purpose) String() string {
	switch p {
	case PurposeStorage:
		return "storage"
	case PurposeNotification:
		return "notification"
	case PurposeRegistry:
		return "registry"
	case PurposeSMTP:
		return "smtp"
	default:
		return fmt.Sprintf("purpose(%d)", int(p))
	}
}

// Allowlist is the maintainer-controlled private-network exception for a
// single Purpose. An entry only un-blocks addresses that would otherwise be
// rejected; it never affects genuinely public targets.
type Allowlist struct {
	// PrivateCIDRs lists otherwise-blocked CIDR ranges (e.g. 10.0.0.0/8)
	// permitted for this purpose. Entries are normalized (masked) when the
	// Policy is compiled.
	PrivateCIDRs []netip.Prefix

	// PrivateHosts lists allowed hostnames: an exact lowercase hostname
	// ("nas.internal") or a leading-dot suffix (".internal", also writable
	// as "*.internal"). A matching host permits the private addresses it
	// resolves to; it does not permit other hosts inside the same suffix
	// unless a suffix entry covers them.
	PrivateHosts []string

	// AllowHTTP permits plain http:// but ONLY when the target host and
	// every resolved IP explicitly match this purpose's private allowlist.
	// It never enables http:// to public hosts.
	AllowHTTP bool
}

// matchesHost reports whether the canonical host matches an exact entry or a
// leading-dot suffix entry of the allowlist.
func (al Allowlist) matchesHost(host string) bool {
	if host == "" {
		return false
	}
	for _, entry := range al.PrivateHosts {
		if strings.HasPrefix(entry, ".") {
			if strings.HasSuffix(host, entry) {
				return true
			}
		} else if host == entry {
			return true
		}
	}
	return false
}

// permitsAddr reports whether an otherwise-blocked address is covered by the
// allowlist's CIDR entries. Host-based permission is decided at resolution
// time, next to the hostname.
func (al Allowlist) permitsAddr(addr netip.Addr) bool {
	a := addr.Unmap()
	for _, p := range al.PrivateCIDRs {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Resolver resolves hostnames to IP addresses. It mirrors
// net.Resolver.LookupIPAddr so tests can inject deterministic answers.
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// Config is the declarative per-purpose configuration collected from
// maintainer startup flags. NewPolicy copies and normalizes it; mutating the
// Config afterwards has no effect on the compiled Policy.
type Config struct {
	// Allowlists maps a Purpose to its private-network exception. Purposes
	// without an entry use the safe default (no exception).
	Allowlists map[Purpose]Allowlist

	// Resolver optionally overrides DNS resolution (for deterministic
	// tests). A nil Resolver uses net.DefaultResolver.
	Resolver Resolver
}

// Policy is the compiled outbound guard. The zero value is valid and fails
// closed to public HTTPS with no private access; a nil *Policy behaves the
// same way. A Policy is immutable after NewPolicy and safe for concurrent
// use.
type Policy struct {
	allowlists map[Purpose]Allowlist
	resolver   Resolver
}

// NewPolicy compiles and normalizes cfg into an immutable Policy. A nil cfg
// yields the safe default policy (public HTTPS only, no private access).
func NewPolicy(cfg *Config) *Policy {
	p := &Policy{}
	if cfg == nil {
		return p
	}
	p.resolver = cfg.Resolver
	if len(cfg.Allowlists) == 0 {
		return p
	}
	p.allowlists = make(map[Purpose]Allowlist, len(cfg.Allowlists))
	for purpose, al := range cfg.Allowlists {
		p.allowlists[purpose] = compileAllowlist(al)
	}
	return p
}

// compileAllowlist returns a normalized deep copy: CIDRs are masked and host
// entries are lowercased with "*.suffix" rewritten to ".suffix".
func compileAllowlist(al Allowlist) Allowlist {
	out := Allowlist{AllowHTTP: al.AllowHTTP}
	for _, cidr := range al.PrivateCIDRs {
		out.PrivateCIDRs = append(out.PrivateCIDRs, cidr.Masked())
	}
	for _, host := range al.PrivateHosts {
		if normalized := normalizeHostEntry(host); normalized != "" {
			out.PrivateHosts = append(out.PrivateHosts, normalized)
		}
	}
	return out
}

// normalizeHostEntry lowercases, trims surrounding spaces and the trailing
// dot of a FQDN, and rewrites a leading "*." wildcard into the equivalent
// leading-dot suffix form. It returns "" for entries that carry no host.
func normalizeHostEntry(entry string) string {
	host := strings.ToLower(strings.TrimSpace(entry))
	host = strings.TrimSuffix(host, ".")
	suffix := false
	if strings.HasPrefix(host, "*.") {
		suffix = true
		host = strings.TrimPrefix(host, "*.")
	} else if strings.HasPrefix(host, ".") {
		suffix = true
		host = strings.TrimPrefix(host, ".")
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return ""
	}
	if suffix {
		return "." + host
	}
	return host
}

// canonicalHost lowercases a host and strips the trailing dot of a fully
// qualified domain so allowlist comparisons are stable.
func canonicalHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

// allowlistFor returns the normalized allowlist of purpose; purposes without
// an entry (and nil policies) get the zero value, which allows nothing.
func (p *Policy) allowlistFor(purpose Purpose) Allowlist {
	if p == nil {
		return Allowlist{}
	}
	return p.allowlists[purpose]
}

// lookupIPAddr resolves host through the configured resolver, defaulting to
// net.DefaultResolver.
func (p *Policy) lookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if p != nil && p.resolver != nil {
		return p.resolver.LookupIPAddr(ctx, host)
	}
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

// blockedRange pairs an always-blocked CIDR with a stable, secret-free reason
// label used in error messages.
type blockedRange struct {
	prefix netip.Prefix
	reason string
}

// blockedRanges is the default outbound blocklist. IPv4-mapped IPv6 addresses
// are unmapped before this table is consulted, so the IPv4 entries also cover
// their ::ffff:a.b.c.d spellings.
var blockedRanges = []blockedRange{
	{mustPrefix("0.0.0.0/8"), "unspecified IPv4 network"},
	{mustPrefix("10.0.0.0/8"), "RFC1918 private"},
	{mustPrefix("100.64.0.0/10"), "CGNAT shared address space"},
	{mustPrefix("127.0.0.0/8"), "loopback"},
	{mustPrefix("169.254.0.0/16"), "link-local (cloud metadata)"},
	{mustPrefix("172.16.0.0/12"), "RFC1918 private"},
	{mustPrefix("192.168.0.0/16"), "RFC1918 private"},
	{mustPrefix("192.0.0.0/24"), "IETF protocol assignments"},
	{mustPrefix("192.0.2.0/24"), "documentation TEST-NET-1"},
	{mustPrefix("198.18.0.0/15"), "benchmarking"},
	{mustPrefix("198.51.100.0/24"), "documentation TEST-NET-2"},
	{mustPrefix("203.0.113.0/24"), "documentation TEST-NET-3"},
	{mustPrefix("224.0.0.0/4"), "IPv4 multicast"},
	{mustPrefix("240.0.0.0/4"), "reserved IPv4 (incl. broadcast)"},
	{mustPrefix("::/128"), "unspecified IPv6"},
	{mustPrefix("::1/128"), "loopback"},
	{mustPrefix("fe80::/10"), "IPv6 link-local"},
	{mustPrefix("ff02::/16"), "IPv6 link-local multicast"},
	{mustPrefix("ff00::/8"), "IPv6 multicast"},
	{mustPrefix("fc00::/7"), "IPv6 unique local (ULA)"},
	{mustPrefix("2001:db8::/32"), "IPv6 documentation"},
}

func mustPrefix(s string) netip.Prefix {
	return netip.MustParsePrefix(s)
}

// classifyIP returns the block reason for addr, or "" when the address is
// public and allowed by default. IPv6 addresses carrying a zone identifier are
// rejected before matching any CIDR because netip.Prefix.Contains always
// returns false for zoned addresses. IPv4-mapped IPv6 addresses are unmapped
// first so ::ffff:127.0.0.1 cannot bypass the IPv4 rules.
func classifyIP(addr netip.Addr) string {
	if addr.Zone() != "" {
		return "IPv6 zone identifier is not allowed"
	}
	a := addr.Unmap()
	if !a.IsValid() {
		return "invalid address"
	}
	for _, r := range blockedRanges {
		if r.prefix.Contains(a) {
			return r.reason
		}
	}
	return ""
}

// ParseCIDRs parses maintainer-supplied startup flag entries
// (--outbound-allow-private-cidrs) into normalized prefixes. Entries are
// masked, so "10.0.0.1/8" is accepted as "10.0.0.0/8".
func ParseCIDRs(entries []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(entries))
	for i, entry := range entries {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(entry))
		if err != nil {
			return nil, fmt.Errorf("netguard: invalid CIDR at index %d: %w", i, err)
		}
		out = append(out, prefix.Masked())
	}
	return out, nil
}

// resolveAndValidate resolves host and validates EVERY returned address for
// purpose: a single non-allowlisted private record among public ones rejects
// the target (defeating dual-record DNS attacks). Literal IP hosts skip the
// resolver and are validated directly.
func (p *Policy) resolveAndValidate(ctx context.Context, purpose Purpose, host string) ([]netip.Addr, error) {
	al := p.allowlistFor(purpose)
	host = canonicalHost(host)
	if host == "" {
		return nil, errors.New("netguard: host is empty")
	}

	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		if a.Zone() != "" {
			return nil, fmt.Errorf("netguard: IPv6 zone identifier for host %s is not allowed for purpose %s", host, purpose)
		}
		addrs = []netip.Addr{a.Unmap()}
	} else {
		resolved, err := p.lookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("netguard: resolving host %s: %w", host, err)
		}
		if len(resolved) == 0 {
			return nil, fmt.Errorf("netguard: host %s resolved to no addresses", host)
		}
		for _, ipAddr := range resolved {
			if strings.TrimSpace(ipAddr.Zone) != "" {
				return nil, fmt.Errorf("netguard: IPv6 zone identifier for resolved address of host %s is not allowed for purpose %s", host, purpose)
			}
			a, ok := netip.AddrFromSlice(ipAddr.IP)
			if !ok {
				return nil, fmt.Errorf("netguard: host %s resolved to an invalid address", host)
			}
			addrs = append(addrs, a.Unmap())
		}
	}

	allowedByHost := al.matchesHost(host)
	for _, a := range addrs {
		if reason := classifyIP(a); reason != "" {
			if allowedByHost || al.permitsAddr(a) {
				continue
			}
			return nil, fmt.Errorf("netguard: %s address %s for host %s is not allowed for purpose %s",
				reason, a, host, purpose)
		}
	}
	return addrs, nil
}

// ResolveAndValidate resolves host and validates every returned address for
// purpose: a single non-allowlisted private record among public ones rejects
// the host (defeating dual-record DNS attacks), literal IP hosts skip the
// resolver and are validated directly, and per-purpose Allowlist exceptions
// (PrivateCIDRs and PrivateHosts) are honored. Exported so transports that
// run their own dial paths can re-validate the DNS answer with the same
// policy immediately before dialing, closing the window where a flapping DNS
// answer could otherwise bypass a validation that already happened earlier.
func (p *Policy) ResolveAndValidate(ctx context.Context, purpose Purpose, host string) ([]netip.Addr, error) {
	return p.resolveAndValidate(ctx, purpose, host)
}

// allAddressesRestricted reports whether every address is an otherwise-blocked
// (private) one, i.e. the target cannot be reached from the public internet.
func allAddressesRestricted(addrs []netip.Addr) bool {
	for _, a := range addrs {
		if classifyIP(a) == "" {
			return false
		}
	}
	return len(addrs) > 0
}
