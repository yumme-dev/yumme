package netguard

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeResolver answers hostnames from canned tables so tests are
// deterministic and never touch the network's DNS. sequence pops one answer
// per call per host to simulate DNS rebinding; answers is the stable table.
type fakeResolver struct {
	mu       sync.Mutex
	answers  map[string][]net.IPAddr
	sequence map[string][][]net.IPAddr
	err      error
	calls    int
}

func (f *fakeResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if seq, ok := f.sequence[host]; ok && len(seq) > 0 {
		next := seq[0]
		f.sequence[host] = seq[1:]
		return next, nil
	}
	if ans, ok := f.answers[host]; ok {
		return ans, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (f *fakeResolver) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// ipList builds resolver answers from IP literals.
func ipList(addrs ...string) []net.IPAddr {
	var out []net.IPAddr
	for _, a := range addrs {
		out = append(out, net.IPAddr{IP: net.ParseIP(a)})
	}
	return out
}

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("ParseAddr(%q): %v", s, err)
	}
	return a
}

func mustCIDRs(t *testing.T, entries ...string) []netip.Prefix {
	t.Helper()
	prefixes, err := ParseCIDRs(entries)
	if err != nil {
		t.Fatalf("ParseCIDRs: %v", err)
	}
	return prefixes
}

// insecureForTest disables certificate verification on a guarded client so
// tests can dial the self-signed certificates of httptest TLS servers. It
// only touches the transport created inside this package.
func insecureForTest(t *testing.T, client *http.Client) {
	t.Helper()
	guard, ok := client.Transport.(*guardRoundTripper)
	if !ok {
		t.Fatalf("transport is not a guardRoundTripper")
	}
	transport, ok := guard.base.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		t.Fatalf("base transport has no TLS config")
	}
	transport.TLSClientConfig.InsecureSkipVerify = true
}

// urlPort extracts the port of an httptest server URL (http or https).
func urlPort(rawURL string) string {
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(strings.TrimPrefix(rawURL, "https://"), "http://"))
	return port
}

// requestPort extracts the port of a request's Host header ("host:port").
func requestPort(host string) string {
	_, port, _ := net.SplitHostPort(host)
	return port
}

func TestClassifyIPBlocks(t *testing.T) {
	blocked := []string{
		// IPv4 loopback, link-local, cloud metadata, RFC1918, CGNAT,
		// unspecified, multicast, reserved, benchmark, documentation.
		"127.0.0.1", "127.255.255.254",
		"169.254.169.254", "169.254.0.1",
		"10.0.0.1", "172.16.0.1", "172.31.255.255", "192.168.1.1",
		"100.64.0.1", "100.127.255.254",
		"0.0.0.0", "0.1.2.3",
		"224.0.0.1", "239.255.255.255",
		"240.0.0.1", "255.255.255.255",
		"198.18.0.1", "198.19.255.255",
		"192.0.0.1",
		"192.0.2.1", "198.51.100.7", "203.0.113.9",
		// IPv6 loopback, unspecified, link-local, ULA, multicast, docs.
		"::1", "::",
		"fe80::1", "febf::1",
		"fc00::1", "fd12:3456:789a::1",
		"ff02::1", "ff05::1:3",
		"2001:db8::1",
		// IPv4-mapped IPv6 spellings must hit the IPv4 rules.
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "::ffff:10.0.0.1",
		"::ffff:172.16.0.1", "::ffff:192.168.1.1", "::ffff:100.64.0.1",
	}
	public := []string{
		"93.184.216.1", "1.1.1.1", "8.8.8.8", "203.114.5.6",
		"2606:4700::6810:85e5", "2620:fe::fe",
	}
	for _, s := range blocked {
		if reason := classifyIP(mustAddr(t, s)); reason == "" {
			t.Errorf("classifyIP(%s) = public, want blocked", s)
		}
	}
	for _, s := range public {
		if reason := classifyIP(mustAddr(t, s)); reason != "" {
			t.Errorf("classifyIP(%s) = %q, want public", s, reason)
		}
	}
}

func TestParseCIDRs(t *testing.T) {
	prefixes, err := ParseCIDRs([]string{"10.0.0.0/8", " 172.16.0.1/12 "})
	if err != nil {
		t.Fatalf("ParseCIDRs: %v", err)
	}
	if len(prefixes) != 2 {
		t.Fatalf("got %d prefixes, want 2", len(prefixes))
	}
	if got := prefixes[1].String(); got != "172.16.0.0/12" {
		t.Errorf("masked entry = %q, want 172.16.0.0/12", got)
	}
	if _, err := ParseCIDRs([]string{"10.0.0.0/8", "not-a-cidr"}); err == nil {
		t.Error("ParseCIDRs accepted an invalid entry")
	}
	if got, err := ParseCIDRs(nil); err != nil || len(got) != 0 {
		t.Errorf("ParseCIDRs(nil) = %v, %v", got, err)
	}
}

func TestValidateURLDefaultPolicy(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{
		"public.example":       ipList("93.184.216.1"),
		"dual.example":         ipList("93.184.216.1", "203.0.113.7"),
		"all-docs.example":     ipList("192.0.2.1", "198.51.100.7"),
		"metadata.example":     ipList("169.254.169.254"),
		"loopback.example":     ipList("127.0.0.1"),
		"mappedloop.example":   ipList("::ffff:127.0.0.1"),
		"mappedmeta.example":   ipList("::ffff:169.254.169.254"),
		"cgnat.example":        ipList("100.64.0.9"),
		"ula.example":          ipList("fd00::1"),
		"multicast.example":    ipList("224.0.0.5"),
		"reserved.example":     ipList("240.0.0.9"),
		"benchmark.example":    ipList("198.19.0.1"),
		"ietfassign.example":   ipList("192.0.0.8"),
		"v6docs.example":       ipList("2001:db8::9"),
		"empty.example":        {},
		"mixedpubpriv.example": ipList("93.184.216.1", "10.2.3.4"),
	}}
	policy := NewPolicy(&Config{Resolver: resolver})
	ctx := context.Background()

	// Happy path: public HTTPS, including query and fragment.
	u, err := policy.ValidateURL(ctx, PurposeStorage, "https://public.example/prefix/bucket?X=Y#frag")
	if err != nil {
		t.Fatalf("ValidateURL(public https): %v", err)
	}
	if u.Hostname() != "public.example" {
		t.Errorf("returned URL host = %q", u.Hostname())
	}

	rejected := []struct{ name, url string }{
		{"plain http", "http://public.example/"},
		{"unknown scheme", "ftp://public.example/"},
		{"javascript scheme", "javascript:alert(1)"},
		{"empty scheme", "//public.example/"},
		{"no host", "https:///path"},
		{"userinfo with password", "https://alice:hunter2@public.example/"},
		{"userinfo without password", "https://bob@public.example/"},
		{"port zero", "https://public.example:0/"},
		{"port too big", "https://public.example:65536/"},
		{"dns failure", "https://missing.example/"},
		{"empty dns", "https://empty.example/"},
		{"dual record with docs range", "https://dual.example/"},
		{"all docs range", "https://all-docs.example/"},
		{"metadata", "https://metadata.example/"},
		{"loopback by name", "https://loopback.example/"},
		{"mapped loopback by name", "https://mappedloop.example/"},
		{"mapped metadata by name", "https://mappedmeta.example/"},
		{"cgnat", "https://cgnat.example/"},
		{"ula", "https://ula.example/"},
		{"multicast", "https://multicast.example/"},
		{"reserved", "https://reserved.example/"},
		{"benchmark", "https://benchmark.example/"},
		{"ietf assignments", "https://ietfassign.example/"},
		{"ipv6 docs", "https://v6docs.example/"},
		{"mixed public private", "https://mixedpubpriv.example/"},
		{"literal loopback", "https://127.0.0.1/"},
		{"literal ipv6 loopback", "https://[::1]/"},
		{"literal mapped loopback", "https://[::ffff:127.0.0.1]/"},
		{"literal mapped metadata", "https://[::ffff:169.254.169.254]/"},
		{"literal rfc1918", "https://10.1.2.3/"},
		{"literal cgnat", "https://100.100.1.1/"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := policy.ValidateURL(ctx, PurposeStorage, tc.url); err == nil {
				t.Errorf("ValidateURL(%q) accepted, want rejection", tc.url)
			}
		})
	}

	// Literal public IPv6 host is fine without touching the resolver.
	callsBefore := resolver.callCount()
	if _, err := policy.ValidateURL(ctx, PurposeStorage, "https://[2606:4700::6810:85e5]/"); err != nil {
		t.Errorf("ValidateURL(public ipv6 literal): %v", err)
	}
	if resolver.callCount() != callsBefore {
		t.Error("literal IP host must not query the resolver")
	}
}

func TestValidateURLAllowlistGating(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{
		"nas.internal":   ipList("10.0.0.5"),
		"other.internal": ipList("10.0.0.6"),
		"public.example": ipList("93.184.216.1"),
		"mixed.example":  ipList("10.0.0.7", "93.184.216.1"),
	}}
	ctx := context.Background()

	cases := []struct {
		name    string
		al      Allowlist
		url     string
		wantErr bool
	}{
		{
			name:    "http without AllowHTTP rejected",
			al:      Allowlist{PrivateCIDRs: mustCIDRs(t, "10.0.0.0/8")},
			url:     "http://nas.internal/",
			wantErr: true,
		},
		{
			name:    "http with AllowHTTP but no allowlist rejected",
			al:      Allowlist{AllowHTTP: true},
			url:     "http://nas.internal/",
			wantErr: true,
		},
		{
			name:    "http to public host rejected even with AllowHTTP",
			al:      Allowlist{PrivateHosts: []string{"nas.internal"}, AllowHTTP: true},
			url:     "http://public.example/",
			wantErr: true,
		},
		{
			name:    "http to non-allowlisted private host rejected",
			al:      Allowlist{PrivateHosts: []string{"nas.internal"}, AllowHTTP: true},
			url:     "http://other.internal/",
			wantErr: true,
		},
		{
			name:    "https to allowlisted private host ok",
			al:      Allowlist{PrivateHosts: []string{"nas.internal"}},
			url:     "https://nas.internal/",
			wantErr: false,
		},
		{
			name:    "https via suffix entry ok",
			al:      Allowlist{PrivateHosts: []string{".internal", "*.example"}},
			url:     "https://other.internal/",
			wantErr: false,
		},
		{
			name:    "https via wildcard entry ok",
			al:      Allowlist{PrivateHosts: []string{"*.internal"}},
			url:     "https://nas.internal/",
			wantErr: false,
		},
		{
			name:    "suffix entry does not match sibling domain",
			al:      Allowlist{PrivateHosts: []string{".internal"}},
			url:     "https://evil-internal.example/",
			wantErr: true,
		},
		{
			name:    "http to CIDR-allowlisted private target ok",
			al:      Allowlist{PrivateCIDRs: mustCIDRs(t, "10.0.0.0/8"), AllowHTTP: true},
			url:     "http://nas.internal/",
			wantErr: false,
		},
		{
			name:    "http to mixed public+private rejected",
			al:      Allowlist{PrivateCIDRs: mustCIDRs(t, "10.0.0.0/8"), AllowHTTP: true},
			url:     "http://mixed.example/",
			wantErr: true,
		},
		{
			name:    "https to mixed public+private ok under CIDR allowlist",
			al:      Allowlist{PrivateCIDRs: mustCIDRs(t, "10.0.0.0/8")},
			url:     "https://mixed.example/",
			wantErr: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			policy := NewPolicy(&Config{
				Allowlists: map[Purpose]Allowlist{PurposeStorage: tc.al},
				Resolver:   resolver,
			})
			_, err := policy.ValidateURL(ctx, PurposeStorage, tc.url)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateURL(%q) error = %v, wantErr %v", tc.url, err, tc.wantErr)
			}
		})
	}

	// Host-entry normalization: trailing dot, whitespace and case must all
	// match the same entry.
	policy := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{PurposeStorage: {PrivateHosts: []string{" NAS.Internal. "}}},
		Resolver:   resolver,
	})
	for _, host := range []string{"nas.internal", "NAS.INTERNAL.", "nas.internal."} {
		if _, err := policy.ValidateURL(ctx, PurposeStorage, "https://"+host+"/"); err != nil {
			t.Errorf("ValidateURL(%q) with normalized entry: %v", host, err)
		}
	}
}

func TestPurposeIsolation(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{
		"nas.internal": ipList("10.0.0.5"),
	}}
	policy := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{
			PurposeStorage: {PrivateHosts: []string{"nas.internal"}, PrivateCIDRs: mustCIDRs(t, "10.0.0.0/8"), AllowHTTP: true},
		},
		Resolver: resolver,
	})

	if _, err := policy.ValidateURL(context.Background(), PurposeStorage, "http://nas.internal/"); err != nil {
		t.Fatalf("storage purpose: %v", err)
	}
	for _, purpose := range []Purpose{PurposeNotification, PurposeRegistry, PurposeSMTP} {
		if _, err := policy.ValidateURL(context.Background(), purpose, "https://nas.internal/"); err == nil {
			t.Errorf("purpose %s inherited the storage allowlist", purpose)
		}
	}
}

func TestDNSRebindingDefense(t *testing.T) {
	// Call 1 returns a public IP (validation passes); call 2 returns
	// loopback (the dial must reject it, never connect).
	resolver := &fakeResolver{sequence: map[string][][]net.IPAddr{
		"rebind.example": {ipList("93.184.216.1"), ipList("127.0.0.1")},
	}}
	policy := NewPolicy(&Config{Resolver: resolver})

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("attacker server received a request despite rebinding")
	}))
	defer server.Close()

	client := NewHTTPClient(policy, PurposeStorage, 5*time.Second)
	if _, err := policy.ValidateURL(context.Background(), PurposeStorage, "https://rebind.example/"); err != nil {
		t.Fatalf("first validation should pass on the public record: %v", err)
	}
	if _, err := client.Get("https://rebind.example/"); err == nil {
		t.Fatal("dial to the rebound loopback address must fail")
	} else if !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("rebinding error = %v, want a netguard rejection", err)
	}
	if got := resolver.callCount(); got != 2 {
		t.Fatalf("resolver calls = %d, want 2 (validate + dial)", got)
	}
}

func TestZeroValuePolicyFailsClosed(t *testing.T) {
	cases := map[string]*Policy{
		"nil policy":          nil,
		"empty policy":        NewPolicy(nil),
		"zero value":          {},
		"config without maps": NewPolicy(&Config{Allowlists: nil}),
	}
	for name, policy := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := policy.ValidateURL(context.Background(), PurposeStorage, "http://10.0.0.1/"); err == nil {
				t.Error("zero-value policy accepted plain http")
			}
			if _, err := policy.ValidateURL(context.Background(), PurposeStorage, "https://10.0.0.1/"); err == nil {
				t.Error("zero-value policy accepted a private address")
			}
			conn, cfg, err := DialSMTP(context.Background(), policy, "10.0.0.1", 25, true)
			if err == nil {
				conn.Close()
				t.Error("zero-value policy allowed private SMTP dial")
			}
			if cfg != nil {
				t.Error("failed DialSMTP must not return a TLS config")
			}
		})
	}

	// The default HTTP client still fails closed at dial time.
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{"private.example": ipList("172.16.5.5")}}
	client := NewHTTPClient(NewPolicy(&Config{Resolver: resolver}), PurposeNotification, time.Second)
	if _, err := client.Get("https://private.example/"); err == nil {
		t.Error("default policy client dialed a private address")
	}
}

func TestProxyDisabled(t *testing.T) {
	policy := NewPolicy(nil)
	clients := map[string]*http.Client{
		"NewHTTPClient":                        NewHTTPClient(policy, PurposeStorage, time.Second),
		"NewUnauthenticatedBlobRedirectClient": NewUnauthenticatedBlobRedirectClient(policy, time.Second),
	}
	for name, client := range clients {
		guard, ok := client.Transport.(*guardRoundTripper)
		if !ok {
			t.Fatalf("%s: transport is not guarded", name)
		}
		transport, ok := guard.base.(*http.Transport)
		if !ok {
			t.Fatalf("%s: base is not *http.Transport", name)
		}
		if transport.Proxy != nil {
			t.Errorf("%s: Proxy must be nil, got %T", name, transport.Proxy)
		}
		if transport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
			t.Errorf("%s: MinVersion = %#x, want TLS 1.2", name, transport.TLSClientConfig.MinVersion)
		}
	}
}

func TestNewHTTPClientDoesNotFollowRedirects(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{
		"registry.test": ipList("127.0.0.1"),
	}}
	policy := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{
			PurposeStorage: {PrivateHosts: []string{"registry.test"}, AllowHTTP: true},
		},
		Resolver: resolver,
	})

	var mu sync.Mutex
	secondHit := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/second" {
			secondHit = true
			return
		}
		w.Header().Set("Location", "http://"+r.Host+"/second")
		w.WriteHeader(http.StatusFound)
	}))
	defer server.Close()

	client := NewHTTPClient(policy, PurposeStorage, 5*time.Second)
	resp, err := client.Get("http://registry.test:" + urlPort(server.URL) + "/first")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status = %d, want 302 returned without following", resp.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	if secondHit {
		t.Error("client followed the redirect; it must return the 3xx as-is")
	}
}

func TestRoundTripSchemeGuardFailsClosed(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{
		"private.example": ipList("172.16.5.5"),
		"public.example":  ipList("93.184.216.1"),
	}}
	// No allowlist at all: everything private or plain http must fail at the
	// guard even though ValidateURL was bypassed.
	client := NewHTTPClient(NewPolicy(&Config{Resolver: resolver}), PurposeNotification, time.Second)
	ctx := context.Background()

	if _, err := client.Get("https://private.example/"); err == nil {
		t.Error("https request to a private host must fail at dial time")
	}
	if _, err := client.Get("http://public.example/"); err == nil {
		t.Error("plain http must fail even when bypassing ValidateURL")
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "gopher://public.example/", nil)
	if _, err := client.Do(req); err == nil {
		t.Error("unknown scheme must fail closed")
	}
	if resolver.callCount() == 0 {
		t.Error("expected dial-time resolution attempts")
	}
}

// redirectFixture wires a policy whose PurposeRegistry allowlist covers
// exactly "registry.test" resolving to the httptest server's 127.0.0.1, so
// redirects to any other host, IP spelling or scheme get rejected.
type redirectFixture struct {
	server *httptest.Server
	client *http.Client
}

func newRedirectFixture(t *testing.T, handler http.Handler) *redirectFixture {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{
		"registry.test": ipList("127.0.0.1"),
		"localhost":     ipList("127.0.0.1"),
		"public.test":   ipList("93.184.216.1"),
	}}
	policy := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{
			PurposeRegistry: {PrivateHosts: []string{"registry.test"}, AllowHTTP: true},
		},
		Resolver: resolver,
	})
	return &redirectFixture{
		server: server,
		client: NewUnauthenticatedBlobRedirectClient(policy, 5*time.Second),
	}
}

func (f *redirectFixture) url(path string) string {
	return "http://registry.test:" + urlPort(f.server.URL) + path
}

func TestBlobRedirectClientStripsCredentials(t *testing.T) {
	var mu sync.Mutex
	sawInitialCreds, sawHopCreds := false, true
	fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/start" {
			sawInitialCreds = r.Header.Get("Authorization") != "" &&
				r.Header.Get("Cookie") != "" &&
				r.Header.Get("Proxy-Authorization") != ""
			w.Header().Set("Location", "http://"+r.Host+"/hop")
			w.WriteHeader(http.StatusFound)
			return
		}
		sawHopCreds = r.Header.Get("Authorization") != "" ||
			r.Header.Get("Cookie") != "" ||
			r.Header.Get("Proxy-Authorization") != "" ||
			r.Header.Get("Referer") != ""
		w.WriteHeader(http.StatusOK)
	}))

	req, err := http.NewRequest(http.MethodGet, fx.url("/start"), nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer reg-token")
	req.Header.Set("Cookie", "session=abc")
	req.Header.Set("Proxy-Authorization", "Basic proxy")
	req.Header.Set("Referer", fx.url("/start"))

	resp, err := fx.client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("final status = %d, want 200", resp.StatusCode)
	}
	mu.Lock()
	defer mu.Unlock()
	if !sawInitialCreds {
		t.Error("fixture did not observe credentials on the initial request; test setup broken")
	}
	if sawHopCreds {
		t.Error("credentials survived the redirect hop")
	}
}

func TestBlobRedirectClientHopLimit(t *testing.T) {
	cases := []struct {
		chain   int
		wantErr bool
	}{{5, false}, {6, true}}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("chain-%d", tc.chain), func(t *testing.T) {
			var mu sync.Mutex
			visited := map[string]int{}
			fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				visited[r.URL.Path]++
				current := pathIndex(r.URL.Path)
				mu.Unlock()
				if current < tc.chain {
					w.Header().Set("Location", fmt.Sprintf("http://%s/hop-%d", r.Host, current+1))
					w.WriteHeader(http.StatusFound)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))

			resp, err := fx.client.Get(fx.url("/hop-0"))
			if tc.wantErr {
				if err == nil {
					t.Fatal("chain longer than 5 hops must fail")
				}
				if !strings.Contains(err.Error(), "stopped after 5 redirects") {
					t.Fatalf("error = %v, want redirect limit message", err)
				}
				mu.Lock()
				defer mu.Unlock()
				for path := range visited {
					if idx := pathIndex(path); idx > tc.chain {
						t.Errorf("hop %d was requested; the limit must stop earlier", idx)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("5-hop chain must succeed: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("final status = %d, want 200", resp.StatusCode)
			}
			mu.Lock()
			defer mu.Unlock()
			for _, p := range []string{"/hop-0", "/hop-1", "/hop-2", "/hop-3", "/hop-4", "/hop-5"} {
				if visited[p] != 1 {
					t.Errorf("path %s visited %d times, want 1", p, visited[p])
				}
			}
		})
	}
}

func pathIndex(path string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(path, "/hop-"))
	if err != nil {
		return 0
	}
	return n
}

func TestBlobRedirectClientRejectsHops(t *testing.T) {
	t.Run("redirect to 127.0.0.1 literal", func(t *testing.T) {
		fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://127.0.0.1:"+requestPort(r.Host)+"/steal")
			w.WriteHeader(http.StatusFound)
		}))
		if _, err := fx.client.Get(fx.url("/start")); err == nil {
			t.Fatal("redirect to a non-allowlisted loopback host must be rejected")
		}
	})
	t.Run("redirect to mapped loopback literal", func(t *testing.T) {
		fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://[::ffff:127.0.0.1]:"+requestPort(r.Host)+"/steal")
			w.WriteHeader(http.StatusFound)
		}))
		if _, err := fx.client.Get(fx.url("/start")); err == nil {
			t.Fatal("redirect to a mapped loopback address must be rejected")
		}
	})
	t.Run("redirect to public host over http", func(t *testing.T) {
		fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://public.test/exfil")
			w.WriteHeader(http.StatusFound)
		}))
		if _, err := fx.client.Get(fx.url("/start")); err == nil {
			t.Fatal("redirect to a public host over plain http must be rejected")
		}
	})
	t.Run("redirect to host with no DNS answer", func(t *testing.T) {
		fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://unknown.test/hop")
			w.WriteHeader(http.StatusFound)
		}))
		if _, err := fx.client.Get(fx.url("/start")); err == nil {
			t.Fatal("redirect to a host with an empty DNS answer must be rejected")
		}
	})
	t.Run("POST rejected before dialing", func(t *testing.T) {
		fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("handler must never be reached with a forbidden method")
			w.WriteHeader(http.StatusOK)
		}))
		req, err := http.NewRequest(http.MethodPost, fx.url("/start"), strings.NewReader("body"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if _, err := fx.client.Do(req); err == nil {
			t.Fatal("POST must be rejected by the blob redirect client")
		}
	})
	t.Run("PUT rejected", func(t *testing.T) {
		fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("handler must never be reached with a forbidden method")
			w.WriteHeader(http.StatusOK)
		}))
		req, err := http.NewRequest(http.MethodPut, fx.url("/start"), strings.NewReader("body"))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if _, err := fx.client.Do(req); err == nil {
			t.Fatal("PUT must be rejected by the blob redirect client")
		}
	})
	t.Run("HEAD allowed", func(t *testing.T) {
		fx := newRedirectFixture(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		if _, err := fx.client.Head(fx.url("/start")); err != nil {
			t.Fatalf("HEAD must be allowed: %v", err)
		}
	})
	t.Run("plain http rejected when AllowHTTP unset", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("handler must never be reached over forbidden plain http")
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()
		resolver := &fakeResolver{answers: map[string][]net.IPAddr{"registry.test": ipList("127.0.0.1")}}
		policy := NewPolicy(&Config{
			Allowlists: map[Purpose]Allowlist{
				PurposeRegistry: {PrivateHosts: []string{"registry.test"}}, // AllowHTTP unset
			},
			Resolver: resolver,
		})
		client := NewUnauthenticatedBlobRedirectClient(policy, 5*time.Second)
		if _, err := client.Get("http://registry.test:" + urlPort(server.URL) + "/start"); err == nil {
			t.Fatal("plain http must be rejected when the policy forbids it")
		}
	})
}

func TestHTTPSEndToEndKeepsOriginalHostname(t *testing.T) {
	var mu sync.Mutex
	var serverName, requestHost string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.TLS != nil {
			serverName = r.TLS.ServerName
		}
		requestHost = r.Host
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	port := urlPort(server.URL)
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{"registry.test": ipList("127.0.0.1")}}
	policy := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{
			PurposeRegistry: {PrivateHosts: []string{"registry.test"}},
		},
		Resolver: resolver,
	})
	client := NewHTTPClient(policy, PurposeRegistry, 5*time.Second)
	insecureForTest(t, client)

	resp, err := client.Get("https://registry.test:" + port + "/blob")
	if err != nil {
		t.Fatalf("GET over https: %v", err)
	}
	resp.Body.Close()
	mu.Lock()
	defer mu.Unlock()
	if serverName != "registry.test" {
		t.Errorf("TLS ServerName seen by server = %q, want registry.test (the original hostname)", serverName)
	}
	if requestHost != "registry.test:"+port {
		t.Errorf("request Host = %q, want registry.test:%s", requestHost, port)
	}
}

// smtpCert generates a self-signed certificate valid for the DNS name host.
func smtpCert(t *testing.T, host string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: host},
		DNSNames:              []string{host},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageKeyAgreement | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(pair.Leaf)
	return pair, pool
}

func TestDialSMTPStartTLS(t *testing.T) {
	cert, roots := smtpCert(t, "smtp.example.test")
	serverTLS := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}

	listener := mustListener(t)
	defer listener.Close()
	port := listenerPort(listener)

	var mu sync.Mutex
	var sni string
	sniReady := make(chan struct{}, 1)
	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				tlsConn := tls.Server(raw, serverTLS)
				if err := tlsConn.Handshake(); err != nil {
					return
				}
				mu.Lock()
				sni = tlsConn.ConnectionState().ServerName
				mu.Unlock()
				sniReady <- struct{}{}
			}(raw)
		}
	}()

	resolver := &fakeResolver{answers: map[string][]net.IPAddr{"smtp.example.test": ipList("127.0.0.1")}}
	policy := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{
			PurposeSMTP: {PrivateHosts: []string{"smtp.example.test"}},
		},
		Resolver: resolver,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, cfg, err := DialSMTP(ctx, policy, "smtp.example.test", port, true)
	if err != nil {
		t.Fatalf("DialSMTP: %v", err)
	}
	defer conn.Close()

	if cfg == nil {
		t.Fatal("DialSMTP must return the TLS config for the STARTTLS wrap")
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("cfg.MinVersion = %#x, want TLS 1.2", cfg.MinVersion)
	}
	if cfg.ServerName != "smtp.example.test" {
		t.Errorf("cfg.ServerName = %q, want smtp.example.test", cfg.ServerName)
	}
	if cfg.InsecureSkipVerify {
		t.Error("cfg must not disable certificate verification")
	}

	// STARTTLS flow: the caller wraps the plain conn with the returned
	// config (plus its trust root) and must reach a verified handshake.
	cfg.RootCAs = roots
	tlsConn := tls.Client(conn, cfg)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		t.Fatalf("caller STARTTLS handshake: %v", err)
	}
	select {
	case <-sniReady:
	case <-time.After(5 * time.Second):
		t.Fatal("server-side TLS handshake never completed")
	}
	mu.Lock()
	defer mu.Unlock()
	if sni != "smtp.example.test" {
		t.Errorf("server saw SNI %q, want smtp.example.test", sni)
	}
}

func TestDialSMTPImplicitTLSVerifiesCertificate(t *testing.T) {
	cert, _ := smtpCert(t, "smtp.example.test")
	serverTLS := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	listener := tls.NewListener(mustListener(t), serverTLS)
	defer listener.Close()
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			// Keep the conn open briefly so the client handshake fails on
			// verification rather than on a closed conn.
			go func(c net.Conn) {
				defer c.Close()
				_ = c.(*tls.Conn).Handshake()
				time.Sleep(200 * time.Millisecond)
			}(c)
		}
	}()

	resolver := &fakeResolver{answers: map[string][]net.IPAddr{"smtp.example.test": ipList("127.0.0.1")}}
	policy := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{
			PurposeSMTP: {PrivateHosts: []string{"smtp.example.test"}},
		},
		Resolver: resolver,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The self-signed certificate is not trusted by the system root store,
	// so the implicit-TLS handshake must fail rather than silently proceed.
	conn, cfg, err := DialSMTP(ctx, policy, "smtp.example.test", listenerPort(listener), false)
	if err == nil {
		conn.Close()
		t.Fatal("implicit TLS handshake with an untrusted certificate must fail")
	}
	if !strings.Contains(err.Error(), "SMTP TLS handshake failed") {
		t.Errorf("error = %v, want a handshake failure", err)
	}
	if cfg != nil {
		t.Error("failed implicit TLS must not return a TLS config")
	}
}

func TestDialSMTPValidation(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{"smtp.example.test": ipList("127.0.0.1")}}
	smtpAllowed := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{
			PurposeSMTP: {PrivateHosts: []string{"smtp.example.test"}},
		},
		Resolver: resolver,
	})
	storageOnly := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{
			PurposeStorage: {PrivateHosts: []string{"smtp.example.test"}},
		},
		Resolver: resolver,
	})
	defaultPolicy := NewPolicy(&Config{Resolver: resolver})

	listener := mustListener(t)
	defer listener.Close()
	port := listenerPort(listener)

	cases := []struct {
		name   string
		policy *Policy
		host   string
		port   int
	}{
		{"port zero", smtpAllowed, "smtp.example.test", 0},
		{"port too big", smtpAllowed, "smtp.example.test", 65536},
		{"port negative", smtpAllowed, "smtp.example.test", -1},
		{"empty host", smtpAllowed, "", port},
		{"host with userinfo char", smtpAllowed, "user@example.test", port},
		{"host with slash", smtpAllowed, "smtp.example.test/path", port},
		{"default policy fails closed", defaultPolicy, "smtp.example.test", port},
		{"purpose isolation", storageOnly, "smtp.example.test", port},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn, cfg, err := DialSMTP(context.Background(), tc.policy, tc.host, tc.port, true)
			if err == nil {
				conn.Close()
				t.Fatal("DialSMTP accepted an invalid target")
			}
			if cfg != nil {
				t.Error("failed DialSMTP must not return a TLS config")
			}
		})
	}
}

func TestErrorMessagesDoNotLeakSecrets(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{
		"public.example": ipList("93.184.216.1"),
	}}
	policy := NewPolicy(&Config{Resolver: resolver})
	ctx := context.Background()

	secrets := []string{"alice", "hunter2", "topsecret", "alice:hunter2"}
	leaks := func(err error) bool {
		for _, s := range secrets {
			if strings.Contains(err.Error(), s) {
				return true
			}
		}
		return false
	}

	cases := []struct {
		name string
		url  string
	}{
		{"userinfo rejection", "https://alice:hunter2@public.example/?token=topsecret"},
		{"scheme rejection with secret query", "ftp://public.example/?token=topsecret"},
		{"unparseable URL", "https://alice:hunter2@exa mple.com/?token=topsecret"},
		{"resolver failure", "https://missing.example/?token=topsecret"},
		{"metadata rejection", "https://169.254.169.254/latest/meta-data/?token=topsecret"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := policy.ValidateURL(ctx, PurposeNotification, tc.url)
			if err == nil {
				t.Fatalf("ValidateURL(%q) must be rejected", tc.url)
			}
			if leaks(err) {
				t.Errorf("error message leaked secrets: %v", err)
			}
		})
	}
}

// --- small helpers ---

func mustListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return l
}

func listenerPort(l net.Listener) int {
	_, port, _ := net.SplitHostPort(l.Addr().String())
	p, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return p
}

// TestResolveAndValidateExported pins the exported dial-path helper on the
// same contract as the internal resolveAndValidate: full-answer validation
// (mixed DNS fails closed), per-purpose allowlists, and literal IP hosts.
func TestResolveAndValidateExported(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{
		"allowed.test": ipList("10.1.2.3"),
		"mixed.test":   ipList("10.1.2.3", "127.0.0.1"),
		"public.test":  ipList("93.184.216.34"),
	}}
	policy := NewPolicy(&Config{
		Allowlists: map[Purpose]Allowlist{PurposeRegistry: {PrivateCIDRs: mustCIDRs(t, "10.0.0.0/8")}},
		Resolver:   resolver,
	})
	addrs, err := policy.ResolveAndValidate(context.Background(), PurposeRegistry, "allowed.test")
	if err != nil || len(addrs) != 1 || addrs[0] != mustAddr(t, "10.1.2.3") {
		t.Fatalf("allowlisted host = %v, %v", addrs, err)
	}
	if _, err := policy.ResolveAndValidate(context.Background(), PurposeRegistry, "public.test"); err != nil {
		t.Fatalf("public host rejected: %v", err)
	}
	if _, err := policy.ResolveAndValidate(context.Background(), PurposeRegistry, "mixed.test"); err == nil {
		t.Fatal("mixed DNS answer must fail closed")
	}
	addrs, err = policy.ResolveAndValidate(context.Background(), PurposeRegistry, "10.9.9.9")
	if err != nil || len(addrs) != 1 || addrs[0] != mustAddr(t, "10.9.9.9") {
		t.Fatalf("literal IP host = %v, %v", addrs, err)
	}
	if _, err := policy.ResolveAndValidate(context.Background(), PurposeRegistry, "127.0.0.1"); err == nil {
		t.Fatal("blocked literal IP must fail closed")
	}
	if _, err := policy.ResolveAndValidate(context.Background(), PurposeStorage, "allowed.test"); err == nil {
		t.Fatal("purpose isolation broken")
	}
}

type panicResolver struct{ calls int }

func (r *panicResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	r.calls++
	return nil, errors.New("DNS lookup must not happen during static validation")
}

func TestIPv6ZoneRejectedAndStaticSkipsDNS(t *testing.T) {
	resolver := &panicResolver{}
	defaultPolicy := NewPolicy(&Config{Resolver: resolver})

	// Zoned IPv6 literals must be rejected by static, dynamic, and dial checks.
	for _, rawURL := range []string{
		"https://[fe80::1%25en0]/hook",
		"http://[fe80::1%25en0]/hook",
		"https://[fe80::1%25eth0]:8443/hook",
	} {
		if _, err := defaultPolicy.ValidateURLStatic(PurposeNotification, rawURL); err == nil {
			t.Fatalf("ValidateURLStatic accepted zoned IPv6 %s", rawURL)
		}
		if _, err := defaultPolicy.ValidateURL(context.Background(), PurposeNotification, rawURL); err == nil {
			t.Fatalf("ValidateURL accepted zoned IPv6 %s", rawURL)
		}
	}
	for _, host := range []string{"fe80::1%en0", "fe80::1%eth0"} {
		if _, err := defaultPolicy.ResolveAndValidate(context.Background(), PurposeNotification, host); err == nil {
			t.Fatalf("ResolveAndValidate accepted zoned IPv6 host %s", host)
		}
	}
	// Dial path must fail closed before dialing any socket, wired directly into the dial hook.
	var dialed int
	var lastDialAddr string
	sentinelDial := errors.New("dial invoked")
	rawDial := func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed++
		lastDialAddr = addr
		return nil, sentinelDial
	}
	guardedDial := defaultPolicy.dialContextWith(PurposeNotification, rawDial)
	client := &http.Client{
		Transport: &guardRoundTripper{
			base: &http.Transport{
				Proxy:       nil,
				DialContext: guardedDial,
			},
			policy:  defaultPolicy,
			purpose: PurposeNotification,
		},
		Timeout: time.Second,
	}
	if _, err := client.Get("https://[fe80::1%25en0]/hook"); err == nil || errors.Is(err, sentinelDial) || !strings.Contains(err.Error(), "zone") {
		t.Fatalf("HTTP client should fail closed with zone policy error, got %v", err)
	}
	if dialed != 0 {
		t.Fatalf("expected zero underlying dials for zoned IPv6 literal, got %d (%s)", dialed, lastDialAddr)
	}

	// Resolver returning a non-empty ipAddr.Zone must reject the entire batch even with an explicit allowlist.
	zonedResolver := &fakeResolver{
		answers: map[string][]net.IPAddr{
			"mixed-zone.example": {
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("2606:2800:220:1:248:1893:25c8:1946"), Zone: "en0"},
			},
			"whitespace-zone.example": {
				{IP: net.ParseIP("93.184.216.34")},
				{IP: net.ParseIP("2606:2800:220:1:248:1893:25c8:1946"), Zone: " \t "},
			},
			"allow-zone.example": {
				{IP: net.ParseIP("10.0.0.8"), Zone: "eth0"},
			},
			"clean-public.example": {
				{IP: net.ParseIP("93.184.216.34")},
			},
		},
	}
	allowPolicy := NewPolicy(&Config{
		Resolver: zonedResolver,
		Allowlists: map[Purpose]Allowlist{
			PurposeNotification: {PrivateHosts: []string{"allow-zone.example"}, PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}},
		},
	})
	for _, host := range []string{"mixed-zone.example", "whitespace-zone.example", "allow-zone.example"} {
		dialed = 0
		if _, err := allowPolicy.dialContextWith(PurposeNotification, rawDial)(context.Background(), "tcp", net.JoinHostPort(host, "443")); err == nil || errors.Is(err, sentinelDial) || !strings.Contains(err.Error(), "zone") {
			t.Fatalf("resolver zone for %s should fail closed with policy error, got %v", host, err)
		}
		if dialed != 0 {
			t.Fatalf("expected zero dials for resolved zoned host %s, got %d", host, dialed)
		}
	}
	// Clean unzoned resolution proceeds to the underlying dial hook with the validated literal IP.
	dialed = 0
	if _, err := allowPolicy.dialContextWith(PurposeNotification, rawDial)(context.Background(), "tcp", "clean-public.example:443"); !errors.Is(err, sentinelDial) || dialed != 1 || lastDialAddr != "93.184.216.34:443" {
		t.Fatalf("clean public host dial mismatch: err=%v dialed=%d addr=%q", err, dialed, lastDialAddr)
	}

	// HTTPS negative cases prove static validation classifies addresses directly (not just HTTP rejection).
	for _, rawURL := range []string{
		"https://127.0.0.1/hook",
		"https://[::1]/hook",
		"https://[::ffff:127.0.0.1]/hook",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/hook",
		"https://0.0.0.0/hook",
		"https://localhost/hook",
		"https://sub.localhost/hook",
	} {
		if _, err := defaultPolicy.ValidateURLStatic(PurposeNotification, rawURL); err == nil {
			t.Fatalf("ValidateURLStatic accepted blocked HTTPS target %s", rawURL)
		}
	}
	// Unzoned public IPv4 and IPv6 HTTPS targets remain allowed without DNS lookups.
	for _, rawURL := range []string{
		"https://93.184.216.34/hook",
		"https://[2606:2800:220:1:248:1893:25c8:1946]/hook",
		"https://hooks.example.com/hook",
	} {
		if _, err := defaultPolicy.ValidateURLStatic(PurposeNotification, rawURL); err != nil {
			t.Fatalf("ValidateURLStatic rejected valid HTTPS target %s: %v", rawURL, err)
		}
	}
	if resolver.calls != 0 {
		t.Fatalf("static validation must not perform DNS lookups, got %d calls", resolver.calls)
	}
}
