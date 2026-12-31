package registryclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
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

	"github.com/yumme-dev/yumme/internal/lib/netguard"
)

var (
	blobDigest       = "sha256:" + strings.Repeat("a", 64)
	otherBlobDigest  = "sha256:" + strings.Repeat("b", 64)
	upperBlobDigest  = "sha256:" + strings.Repeat("A", 64)
	shortBlobDigest  = "sha256:" + strings.Repeat("c", 63)
	blobPath         = "/v2/tenant/app/blobs/" + blobDigest
	manifestPath     = "/v2/tenant/app/manifests/" + blobDigest
	uploadsPath      = "/v2/tenant/app/blobs/uploads/"
	uploadDigestPath = "/v2/tenant/app/blobs/uploads/" + blobDigest
)

// redirectHit records one inbound request so tests can assert the method,
// path and credential headers the redirect target actually received.
type redirectHit struct {
	method, path, authorization, cookie string
}

// hitLog is a mutex-guarded request log shared with mock handlers.
type hitLog struct {
	mu    sync.Mutex
	items []redirectHit
}

func (h *hitLog) add(hit redirectHit) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.items = append(h.items, hit)
}

func (h *hitLog) snapshot() []redirectHit {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]redirectHit(nil), h.items...)
}

func (h *hitLog) total() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.items)
}

// recordingCDN returns a handler that records every request, then serves
// payload bytes. Credential assertions run on the recorded log in the test
// body (mutex-guarded) rather than inside the server goroutine.
func recordingCDN(log *hitLog, payload []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(redirectHit{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization"), cookie: r.Header.Get("Cookie")})
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	})
}

// loopbackRegistryPolicy allows PurposeRegistry redirect targets on 127.0.0.1
// so tests can follow redirects against local TLS servers.
func loopbackRegistryPolicy() *netguard.Policy {
	return netguard.NewPolicy(&netguard.Config{Allowlists: map[netguard.Purpose]netguard.Allowlist{
		netguard.PurposeRegistry: {PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}},
	}})
}

// rootsWith builds a CA pool trusting the given httptest TLS certificates.
func rootsWith(certs ...*x509.Certificate) *x509.CertPool {
	roots := x509.NewCertPool()
	for _, cert := range certs {
		roots.AddCert(cert)
	}
	return roots
}

// tlsServerWithSAN starts a local TLS server whose self-signed certificate
// covers the given DNS names and IPs, so tests can exercise hostname-based
// redirect targets (cdn.internal) that httptest's default certificate would
// fail TLS verification for.
func tlsServerWithSAN(t *testing.T, dnsNames []string, ips []net.IP, handler http.Handler) *httptest.Server {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "redirect-test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

// fakeResolver answers hostnames from canned tables so tests never touch real
// DNS; when flip is set for a host, its answer is returned on every call
// after the first, simulating a DNS answer that flips between validation and
// dial.
type fakeResolver struct {
	answers map[string][]net.IPAddr
	flip    map[string][]net.IPAddr
	mu      sync.Mutex
	calls   map[string]int
}

func (r *fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	host = strings.ToLower(host)
	r.mu.Lock()
	defer r.mu.Unlock()
	answer, ok := r.answers[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	if r.calls == nil {
		r.calls = map[string]int{}
	}
	r.calls[host]++
	if flip, ok := r.flip[host]; ok && r.calls[host] > 1 {
		answer = flip
	}
	return append([]net.IPAddr(nil), answer...), nil
}

// ipAddrs builds resolver answers from IP literals.
func ipAddrs(addrs ...string) []net.IPAddr {
	out := make([]net.IPAddr, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, net.IPAddr{IP: net.ParseIP(a)})
	}
	return out
}

// redirectRegistryHandler 307s every request to the CDN, with the status code
// overridable via ?status= and Location suppression via ?noloc=1.
func redirectRegistryHandler(cdn *httptest.Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := http.StatusTemporaryRedirect
		if value := r.URL.Query().Get("status"); value != "" {
			status, _ = strconv.Atoi(value)
		}
		if r.URL.Query().Has("noloc") {
			w.WriteHeader(status)
			return
		}
		http.Redirect(w, r, cdn.URL+r.URL.Path, status)
	})
}

// newRedirectClientFor returns a client for the given registry server with
// combined TLS roots and a loopback-allowing redirect policy.
func newRedirectClientFor(t *testing.T, registry, cdn *httptest.Server, mutate func(*Config)) *Client {
	t.Helper()
	roots := rootsWith(registry.Certificate(), cdn.Certificate())
	config := Config{
		URL:              registry.URL,
		AllowPrivate:     true,
		TLSConfig:        &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		Netguard:         loopbackRegistryPolicy(),
		MaxMetadataBytes: 4 << 20,
	}
	if mutate != nil {
		mutate(&config)
	}
	client, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func TestIsOCIBlobPathMatchesOnlyExactBlobPaths(t *testing.T) {
	for _, test := range []struct {
		path string
		want bool
	}{
		{blobPath, true},
		{"/v2/a/b/c/blobs/" + blobDigest, true},
		{"/v2/", false},
		{"/v2", false},
		{manifestPath, false},
		{"/v2/tenant/app/tags/list", false},
		{uploadsPath, false},
		{uploadDigestPath, false},
		{"/v2/tenant/app/blobs/" + upperBlobDigest, false},
		{"/v2/tenant/app/blobs/" + shortBlobDigest, false},
		{"/v2/tenant/app/blobs/" + blobDigest + "/extra", false},
		{"/v2/tenant/app/blobs/md5:" + strings.Repeat("a", 32), false},
		{"/v2/tenant/app/blobs/", false},
		{"/v2//blobs/" + blobDigest, false},
		{"/v1/tenant/app/blobs/" + blobDigest, false},
		{"/token", false},
		{"", false},
	} {
		if got := isOCIBlobPath(test.path); got != test.want {
			t.Fatalf("isOCIBlobPath(%q)=%v want %v", test.path, got, test.want)
		}
	}
}

func TestDockerHubAuthHostAutoAllowAndDenyOverride(t *testing.T) {
	// Default configurations for Docker Hub and GHCR must be accepted:
	// auth.docker.io is added to the allowlist automatically.
	for _, host := range []string{"registry-1.docker.io", "index.docker.io", "ghcr.io"} {
		client, err := New(Config{URL: "https://" + host})
		if err != nil {
			t.Fatalf("%s 默认配置被拒: %v", host, err)
		}
		client.Close()
	}
	// With auth.docker.io explicitly denied, DeniedHosts still wins: the
	// candidate validation fails outright.
	for _, host := range []string{"registry-1.docker.io", "index.docker.io"} {
		if _, err := New(Config{URL: "https://" + host, DeniedHosts: []string{"auth.docker.io"}}); !errors.Is(err, ErrUnsafeTarget) {
			t.Fatalf("%s 拒绝auth.docker.io未生效: %v", host, err)
		}
	}
	// Explicit :443 normalizes to the same origin and also auto-allows
	// auth.docker.io; a non-443 port does not.
	for _, host := range []string{"registry-1.docker.io:443", "index.docker.io:443"} {
		client, err := New(Config{URL: "https://" + host})
		if err != nil {
			t.Fatalf("%s 默认配置被拒: %v", host, err)
		}
		client.Close()
		if _, err := New(Config{URL: "https://" + host, DeniedHosts: []string{"auth.docker.io"}}); !errors.Is(err, ErrUnsafeTarget) {
			t.Fatalf("%s 拒绝auth.docker.io未生效: %v", host, err)
		}
	}
	client, err := New(Config{URL: "https://registry-1.docker.io:8443", DeniedHosts: []string{"auth.docker.io"}})
	if err != nil {
		t.Fatalf("非443端口不得自动加入auth.docker.io: %v", err)
	}
	client.Close()
	// GHCR token exchange lands on ghcr.io itself: denying ghcr.io must fail
	// the configuration.
	if _, err := New(Config{URL: "https://ghcr.io", DeniedHosts: []string{"ghcr.io"}}); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("ghcr.io 自身拒绝未生效: %v", err)
	}
}

// fakeDNS maps request URL hosts to local TLS servers so tests can drive
// real hostname gates (registry-1.docker.io / auth.docker.io) without touching
// the network: the request is rewritten to the mapped server's own address
// before its preconfigured transport dials it.
type fakeDNS map[string]*httptest.Server

func (f fakeDNS) RoundTrip(request *http.Request) (*http.Response, error) {
	server, ok := f[request.URL.Host]
	if !ok {
		return nil, ErrUnsafeTarget
	}
	rewritten := request.Clone(request.Context())
	rewritten.URL.Scheme = "https"
	rewritten.URL.Host = strings.TrimPrefix(server.URL, "https://")
	rewritten.Host = rewritten.URL.Host
	return server.Client().Transport.RoundTrip(rewritten)
}

func TestFakeDockerHubFlowRedirectsBlobWithoutCredentials(t *testing.T) {
	fixture := imageFixture(t, "linux", "amd64")
	var cdnHits, registryBlobHits hitLog

	cdn := httptest.NewTLSServer(recordingCDN(&cdnHits, fixture.config))
	t.Cleanup(cdn.Close)

	var registry, auth *httptest.Server
	auth = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		username, password, ok := r.BasicAuth()
		if !ok || username != "robot" || password != "registry-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"blob-flow-token","expires_in":60}`))
	}))
	t.Cleanup(auth.Close)

	registry = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.Header().Set("WWW-Authenticate", `Bearer realm="https://auth.docker.io/token",service="registry-1.docker.io"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"blob-flow-token","expires_in":60}`))
		case strings.Contains(r.URL.Path, "/manifests/"):
			if r.Header.Get("Authorization") != "Bearer blob-flow-token" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="https://auth.docker.io/token",service="registry-1.docker.io"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", string(fixture.mediaType))
			_, _ = w.Write(fixture.manifest)
		case strings.HasSuffix(r.URL.Path, "/blobs/"+fixture.configDigest):
			registryBlobHits.add(redirectHit{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization")})
			http.Redirect(w, r, cdn.URL+r.URL.Path, http.StatusTemporaryRedirect)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(registry.Close)

	client, err := New(Config{
		URL:       "https://registry-1.docker.io",
		Username:  "robot",
		Password:  "registry-secret",
		TLSConfig: &tls.Config{RootCAs: rootsWith(registry.Certificate(), auth.Certificate(), cdn.Certificate()), MinVersion: tls.VersionTLS12},
		Netguard:  loopbackRegistryPolicy(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	// Map outbound requests for registry-1.docker.io and auth.docker.io onto
	// the local fake servers; if auth.docker.io were not auto-added to the
	// allowlist, the token request would fail with ErrUnsafeTarget at the
	// RoundTrip gate.
	client.transport.inner = fakeDNS{
		"registry-1.docker.io": registry,
		"auth.docker.io":       auth,
	}
	if client.transport.redirects == nil {
		t.Fatal("New 未装配专用重定向客户端")
	}

	artifact, err := client.Verify(context.Background(), "registry-1.docker.io/tenant/app@"+fixture.manifestDigest, "linux/amd64")
	if err != nil {
		t.Fatalf("重定向blob读取失败: %v", err)
	}
	if artifact.ImageDigest != fixture.manifestDigest || artifact.ConfigDigest != fixture.configDigest {
		t.Fatalf("artifact=%#v", artifact)
	}
	// The CDN receives one clean GET: no Authorization/Cookie, and the digest
	// is verified by the reader.
	if cdnHits.total() != 1 || cdnHits.snapshot()[0].method != http.MethodGet || cdnHits.snapshot()[0].path != "/v2/tenant/app/blobs/"+fixture.configDigest {
		t.Fatalf("CDN请求记录=%#v", cdnHits.snapshot())
	}
	if hit := cdnHits.snapshot()[0]; hit.authorization != "" || hit.cookie != "" {
		t.Fatalf("重定向目标收到凭据: %#v", hit)
	}
	// The registry-side blob GET must carry credentials: stripping happens
	// only on the redirect hop.
	if registryBlobHits.total() != 1 || registryBlobHits.snapshot()[0].authorization != "Bearer blob-flow-token" {
		t.Fatalf("registry blob请求记录=%#v", registryBlobHits.snapshot())
	}
}

func TestGhcrStyleRegistryHostTokenFlowWithBlobRedirect(t *testing.T) {
	fixture := imageFixture(t, "linux", "amd64")
	var cdnHits hitLog
	cdn := httptest.NewTLSServer(recordingCDN(&cdnHits, fixture.config))
	t.Cleanup(cdn.Close)

	// GHCR style: the token exchange realm is the registry host itself
	// (ghcr.io serves tokens on the same host), and blob GETs 307 to a
	// cross-host CDN.
	var registry *httptest.Server
	registry = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/":
			w.Header().Set("WWW-Authenticate", `Bearer realm="`+registry.URL+`/token",service="ghcr-registry"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/token":
			if username, password, ok := r.BasicAuth(); !ok || username != "robot" || password != "ghcr-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"token":"ghcr-flow-token","expires_in":60}`))
		case strings.Contains(r.URL.Path, "/manifests/"):
			if r.Header.Get("Authorization") != "Bearer ghcr-flow-token" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+registry.URL+`/token",service="ghcr-registry"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", string(fixture.mediaType))
			_, _ = w.Write(fixture.manifest)
		case strings.HasSuffix(r.URL.Path, "/blobs/"+fixture.configDigest):
			http.Redirect(w, r, cdn.URL+r.URL.Path, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(registry.Close)

	client, err := New(Config{
		URL:          registry.URL,
		Username:     "robot",
		Password:     "ghcr-secret",
		AllowPrivate: true,
		TLSConfig:    &tls.Config{RootCAs: rootsWith(registry.Certificate(), cdn.Certificate()), MinVersion: tls.VersionTLS12},
		Netguard:     loopbackRegistryPolicy(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	reference := strings.TrimPrefix(registry.URL, "https://") + "/tenant/app@" + fixture.manifestDigest
	if _, err := client.Verify(context.Background(), reference, "linux/amd64"); err != nil {
		t.Fatalf("GHCR风格blob重定向读取失败: %v", err)
	}
	for _, hit := range cdnHits.snapshot() {
		if hit.authorization != "" || hit.cookie != "" {
			t.Fatalf("重定向目标收到凭据: %#v", hit)
		}
	}
	if cdnHits.total() != 1 {
		t.Fatalf("CDN请求数=%d", cdnHits.total())
	}
}

// TestGuardTransportRedirectOnlyForExactBlobPaths pins the redirect policy
// matrix at the transport level: only 301/302/303/307/308 on GET/HEAD for an
// exact OCI blob path with a non-empty Location is followed; everything else
// keeps the blanket 3xx rejection.
func TestGuardTransportRedirectOnlyForExactBlobPaths(t *testing.T) {
	var cdnHits hitLog
	fixture := imageFixture(t, "linux", "amd64")
	cdn := httptest.NewTLSServer(recordingCDN(&cdnHits, fixture.config))
	t.Cleanup(cdn.Close)

	client := newRedirectClientFor(t, httptest.NewTLSServer(redirectRegistryHandler(cdn)), cdn, nil)

	requests := []struct {
		name, method, path string
		follows            bool
	}{
		{"manifest-307", http.MethodGet, manifestPath, false},
		{"root-api-307", http.MethodGet, "/v2/", false},
		{"tags-307", http.MethodGet, "/v2/tenant/app/tags/list", false},
		{"auth-endpoint-307", http.MethodGet, "/token", false},
		{"uploads-307", http.MethodGet, uploadsPath, false},
		{"upload-with-digest-307", http.MethodGet, uploadDigestPath, false},
		{"delete-blob-307", http.MethodDelete, blobPath, false},
		{"post-blob-307", http.MethodPost, blobPath, false},
		{"put-blob-307", http.MethodPut, blobPath, false},
		{"uppercase-digest-307", http.MethodGet, "/v2/tenant/app/blobs/" + upperBlobDigest, false},
		{"short-digest-307", http.MethodGet, "/v2/tenant/app/blobs/" + shortBlobDigest, false},
		{"blob-300", http.MethodGet, blobPath + "?status=300", false},
		{"blob-307-no-location", http.MethodGet, blobPath + "?noloc=1", false},
		{"blob-301", http.MethodGet, blobPath + "?status=301", true},
		{"blob-302", http.MethodGet, blobPath + "?status=302", true},
		{"blob-303", http.MethodGet, blobPath + "?status=303", true},
		{"blob-307", http.MethodGet, blobPath + "?status=307", true},
		{"blob-308", http.MethodGet, blobPath + "?status=308", true},
		{"blob-head-307", http.MethodHead, blobPath, true},
	}
	for _, test := range requests {
		t.Run(test.name, func(t *testing.T) {
			before := cdnHits.total()
			request, err := http.NewRequestWithContext(context.Background(), test.method, "https://"+client.host+test.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer registry-credential")
			request.Header.Set("Cookie", "session=registry-session")
			response, err := client.transport.RoundTrip(request)
			if test.follows {
				if err != nil {
					t.Fatalf("应跟随重定向: %v", err)
				}
				body, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if test.method == http.MethodGet && string(body) != string(fixture.config) {
					t.Fatal("重定向响应内容不符")
				}
				if cdnHits.total() != before+1 {
					t.Fatalf("CDN请求数=%d want %d", cdnHits.total(), before+1)
				}
				hit := cdnHits.snapshot()[before]
				if hit.authorization != "" || hit.cookie != "" {
					t.Fatalf("重定向请求携带凭据: %#v", hit)
				}
			} else {
				if !errors.Is(err, ErrUnsafeTarget) {
					t.Fatalf("应拒绝非blob重定向: %v", err)
				}
				if cdnHits.total() != before {
					t.Fatalf("拒绝的重定向不得触达目标: %d", cdnHits.total())
				}
			}
		})
	}
}

func TestBlobRedirectFollowsRelativeLocationOnSameHost(t *testing.T) {
	fixture := imageFixture(t, "linux", "amd64")
	var registryHits hitLog
	var registry *httptest.Server
	registry = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		registryHits.add(redirectHit{method: r.Method, path: r.URL.Path, authorization: r.Header.Get("Authorization"), cookie: r.Header.Get("Cookie")})
		switch {
		case strings.HasSuffix(r.URL.Path, "/blobs/"+blobDigest):
			http.Redirect(w, r, "/v2/tenant/app/blobs/"+otherBlobDigest, http.StatusTemporaryRedirect)
		case strings.HasSuffix(r.URL.Path, "/blobs/"+otherBlobDigest):
			_, _ = w.Write(fixture.config)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(registry.Close)

	client := newRedirectClientFor(t, registry, registry, nil)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer registry-credential")
	response, err := client.transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("相对Location应同主机跟随: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(body) != string(fixture.config) {
		t.Fatalf("同主机重定向内容=%q,%v", body, err)
	}
	hits := registryHits.snapshot()
	if len(hits) != 2 {
		t.Fatalf("registry请求数=%d", len(hits))
	}
	if hits[0].authorization == "" || hits[1].authorization != "" {
		t.Fatalf("凭据剥离失败: %#v", hits)
	}
}

func TestBlobRedirectRejectsUnsafeTargetsByDefault(t *testing.T) {
	// With Netguard=nil the default policy allows public HTTPS only: blob
	// redirects to loopback/link-local/cloud metadata/RFC1918 targets and
	// plain HTTP are all rejected; AllowPrivate must not loosen redirects.
	for _, target := range []string{
		"https://127.0.0.1:1/v2/tenant/app/blobs/" + blobDigest,
		"https://[::1]/v2/tenant/app/blobs/" + blobDigest,
		"https://[::ffff:127.0.0.1]/v2/tenant/app/blobs/" + blobDigest,
		"https://169.254.169.254/v2/tenant/app/blobs/" + blobDigest,
		"https://100.100.100.200/v2/tenant/app/blobs/" + blobDigest,
		"https://10.1.2.3/v2/tenant/app/blobs/" + blobDigest,
		"https://172.16.0.9/v2/tenant/app/blobs/" + blobDigest,
		"https://192.168.1.1/v2/tenant/app/blobs/" + blobDigest,
		"https://[fe80::1]/v2/tenant/app/blobs/" + blobDigest,
		"http://93.184.216.34/v2/tenant/app/blobs/" + blobDigest,
		"http://127.0.0.1:9/v2/tenant/app/blobs/" + blobDigest,
	} {
		t.Run(target, func(t *testing.T) {
			client, _ := newTLSClient(t, redirectRegistryHandlerWithTarget(target), nil)
			request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.transport.registry+blobPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := client.transport.RoundTrip(request); !errors.Is(err, ErrUnsafeTarget) {
				t.Fatalf("不安全目标 %s 未拒绝: %v", target, err)
			}
		})
	}
}

// redirectRegistryHandlerWithTarget always 307s to a fixed target (constant,
// outside the query), exercising the rejection path when target validation
// fails.
func redirectRegistryHandlerWithTarget(target string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	})
}

func TestBlobRedirectHonorsRegistryDeniedHosts(t *testing.T) {
	var cdnHits hitLog
	fixture := imageFixture(t, "linux", "amd64")
	cdn := httptest.NewTLSServer(recordingCDN(&cdnHits, fixture.config))
	t.Cleanup(cdn.Close)
	// registry and CDN share 127.0.0.1, so the CDN is denied in host:port
	// form without affecting access to the registry itself.
	client := newRedirectClientFor(t, httptest.NewTLSServer(redirectRegistryHandler(cdn)), cdn, func(config *Config) {
		config.DeniedHosts = []string{strings.TrimPrefix(cdn.URL, "https://")}
	})
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.transport.RoundTrip(request); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("DeniedHosts 重定向目标未拒绝: %v", err)
	}
	if cdnHits.total() != 0 {
		t.Fatalf("被拒绝主机收到请求: %d", cdnHits.total())
	}
}

// redirectChainCDN returns a handler that walks a self-referential redirect
// chain /blobPath?n=k&limit=L: hops below the limit 307 to the next hop, the
// hop at the limit answers 200 with the payload, recording every request.
func redirectChainCDN(log *hitLog, payload []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(redirectHit{method: r.Method, path: r.URL.Path})
		n, _ := strconv.Atoi(r.URL.Query().Get("n"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit > 0 && n < limit {
			http.Redirect(w, r, r.URL.Path+"?n="+strconv.Itoa(n+1)+"&limit="+strconv.Itoa(limit), http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	})
}

// TestBlobRedirectHopLimitCountsRegistryHopAsFirst proves the total hop
// budget: the registry's own 3xx is hop 1, so exactly 5 followed redirects
// succeed and the 6th is refused with ErrUnsafeTarget.
func TestBlobRedirectHopLimitCountsRegistryHopAsFirst(t *testing.T) {
	payload := []byte("hop-limit-payload")
	for _, test := range []struct {
		name     string
		limit    int
		wantErr  bool
		wantHits int
	}{{"five-total-hops-succeed", 5, false, 5}, {"six-total-hops-fail", 6, true, 5}} {
		t.Run(test.name, func(t *testing.T) {
			var cdnHits hitLog
			var cdn *httptest.Server
			cdn = tlsServerWithSAN(t, nil, []net.IP{net.ParseIP("127.0.0.1")}, redirectChainCDN(&cdnHits, payload))
			cdnPort := cdn.URL[strings.LastIndex(cdn.URL, ":")+1:]
			registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Hop 1: the registry itself redirects to the CDN chain.
				http.Redirect(w, r, "https://127.0.0.1:"+cdnPort+blobPath+"?n=1&limit="+strconv.Itoa(test.limit), http.StatusTemporaryRedirect)
			}))
			t.Cleanup(registry.Close)
			client := newRedirectClientFor(t, registry, cdn, nil)
			request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.transport.RoundTrip(request)
			if test.wantErr {
				if !errors.Is(err, ErrUnsafeTarget) {
					t.Fatalf("six-total-hop chain must fail with ErrUnsafeTarget: %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("five-total-hop chain must succeed: %v", err)
				}
				body, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil || string(body) != string(payload) {
					t.Fatalf("chain payload = %q, %v", body, err)
				}
			}
			if hits := cdnHits.total(); hits != test.wantHits {
				t.Fatalf("CDN请求数=%d want %d", hits, test.wantHits)
			}
		})
	}
}

// TestBlobRedirectDialFailsClosedOnMixedDNS simulates a DNS answer that flips
// between validation ([127.0.0.1]) and dial ([127.0.0.1, 10.9.9.9]): the dial
// path must fail closed with ErrUnsafeTarget before dialing anything, never
// dial the first acceptable address.
func TestBlobRedirectDialFailsClosedOnMixedDNS(t *testing.T) {
	for _, test := range []struct {
		name    string
		answers []string
		flip    []string
	}{
		{"mixed-dns-flip", []string{"127.0.0.1"}, []string{"127.0.0.1", "10.9.9.9"}},
		{"mixed-dns-stable", []string{"127.0.0.1", "10.9.9.9"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := imageFixture(t, "linux", "amd64")
			var cdnHits hitLog
			var cdn *httptest.Server
			cdn = tlsServerWithSAN(t, []string{"cdn.flip.test"}, []net.IP{net.ParseIP("127.0.0.1")}, recordingCDN(&cdnHits, fixture.config))
			cdnPort := cdn.URL[strings.LastIndex(cdn.URL, ":")+1:]
			location := "https://cdn.flip.test:" + cdnPort + blobPath
			registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, location, http.StatusTemporaryRedirect)
			}))
			t.Cleanup(registry.Close)
			resolver := &fakeResolver{answers: map[string][]net.IPAddr{"cdn.flip.test": ipAddrs(test.answers...)}}
			if test.flip != nil {
				resolver.flip = map[string][]net.IPAddr{"cdn.flip.test": ipAddrs(test.flip...)}
			}
			policy := netguard.NewPolicy(&netguard.Config{
				Allowlists: map[netguard.Purpose]netguard.Allowlist{
					netguard.PurposeRegistry: {PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}},
				},
				Resolver: resolver,
			})
			client, err := New(Config{
				URL:          registry.URL,
				AllowPrivate: true,
				TLSConfig:    &tls.Config{RootCAs: rootsWith(registry.Certificate(), cdn.Certificate()), MinVersion: tls.VersionTLS12},
				Netguard:     policy,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.Close)
			request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer registry-credential")
			if _, err := client.transport.RoundTrip(request); !errors.Is(err, ErrUnsafeTarget) {
				t.Fatalf("mixed DNS answer must fail closed: %v", err)
			}
			if cdnHits.total() != 0 {
				t.Fatalf("mixed DNS answer must not dial: %d hits", cdnHits.total())
			}
		})
	}
}

// TestBlobRedirectDialRejectsStructurallyUnsafeDespiteAllowlist proves the
// structural hard floor below the netguard policy: an allowlist entry for
// link-local ranges can never let a cloud-metadata address be dialed.
func TestBlobRedirectDialRejectsStructurallyUnsafeDespiteAllowlist(t *testing.T) {
	fixture := imageFixture(t, "linux", "amd64")
	var cdnHits hitLog
	var cdn *httptest.Server
	cdn = tlsServerWithSAN(t, []string{"cdn.flip.test"}, []net.IP{net.ParseIP("127.0.0.1")}, recordingCDN(&cdnHits, fixture.config))
	cdnPort := cdn.URL[strings.LastIndex(cdn.URL, ":")+1:]
	location := "https://cdn.flip.test:" + cdnPort + blobPath
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, location, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(registry.Close)
	policy := netguard.NewPolicy(&netguard.Config{
		Allowlists: map[netguard.Purpose]netguard.Allowlist{
			// Deliberately (mis)allow the whole link-local range: the dial path
			// must still refuse metadata endpoints structurally.
			netguard.PurposeRegistry: {PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("169.254.0.0/16"), netip.MustParsePrefix("127.0.0.1/32")}},
		},
		Resolver: &fakeResolver{answers: map[string][]net.IPAddr{"cdn.flip.test": ipAddrs("169.254.169.254")}},
	})
	client, err := New(Config{
		URL:          registry.URL,
		AllowPrivate: true,
		TLSConfig:    &tls.Config{RootCAs: rootsWith(registry.Certificate(), cdn.Certificate()), MinVersion: tls.VersionTLS12},
		Netguard:     policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.transport.RoundTrip(request); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("allowlisted link-local address must stay rejected: %v", err)
	}
	if cdnHits.total() != 0 {
		t.Fatalf("metadata target must not be dialed: %d hits", cdnHits.total())
	}
}

// TestBlobRedirectHonorsPrivateHostsAllowlist proves maintainer host-entry
// exceptions and custom resolvers work end-to-end: cdn.internal resolves (via
// the injected resolver) to a loopback address permitted by its PrivateHosts
// entry, and the redirect completes cleanly without credentials.
func TestBlobRedirectHonorsPrivateHostsAllowlist(t *testing.T) {
	fixture := imageFixture(t, "linux", "amd64")
	var cdnHits hitLog
	var cdn *httptest.Server
	cdn = tlsServerWithSAN(t, []string{"cdn.internal"}, []net.IP{net.ParseIP("127.0.0.1")}, recordingCDN(&cdnHits, fixture.config))
	cdnPort := cdn.URL[strings.LastIndex(cdn.URL, ":")+1:]
	location := "https://cdn.internal:" + cdnPort + blobPath
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, location, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(registry.Close)
	policy := netguard.NewPolicy(&netguard.Config{
		Allowlists: map[netguard.Purpose]netguard.Allowlist{
			netguard.PurposeRegistry: {PrivateHosts: []string{"cdn.internal"}, PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}},
		},
		Resolver: &fakeResolver{answers: map[string][]net.IPAddr{"cdn.internal": ipAddrs("127.0.0.1")}},
	})
	client, err := New(Config{
		URL:          registry.URL,
		AllowPrivate: true,
		TLSConfig:    &tls.Config{RootCAs: rootsWith(registry.Certificate(), cdn.Certificate()), MinVersion: tls.VersionTLS12},
		Netguard:     policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer registry-credential")
	request.Header.Set("Cookie", "session=registry-session")
	response, err := client.transport.RoundTrip(request)
	if err != nil {
		t.Fatalf("PrivateHosts exception must complete the redirect: %v", err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(body) != string(fixture.config) {
		t.Fatalf("redirected payload = %q, %v", body, err)
	}
	if cdnHits.total() != 1 {
		t.Fatalf("CDN请求数=%d want 1", cdnHits.total())
	}
	if hit := cdnHits.snapshot()[0]; hit.authorization != "" || hit.cookie != "" {
		t.Fatalf("重定向请求携带凭据: %#v", hit)
	}
}

// TestBlobRedirectDeniesResolvedIPBeforeDial proves the registry deny list
// also applies to IPs that a hostname resolves to: the address is policy-
// allowed (RFC1918 CIDR exception) but denied by DeniedHosts, so the dial
// path must reject before dialing anything.
func TestBlobRedirectDeniesResolvedIPBeforeDial(t *testing.T) {
	fixture := imageFixture(t, "linux", "amd64")
	var cdnHits hitLog
	var cdn *httptest.Server
	cdn = tlsServerWithSAN(t, []string{"cdn.example.test"}, []net.IP{net.ParseIP("127.0.0.1")}, recordingCDN(&cdnHits, fixture.config))
	cdnPort := cdn.URL[strings.LastIndex(cdn.URL, ":")+1:]
	location := "https://cdn.example.test:" + cdnPort + blobPath
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, location, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(registry.Close)
	policy := netguard.NewPolicy(&netguard.Config{
		Allowlists: map[netguard.Purpose]netguard.Allowlist{
			netguard.PurposeRegistry: {PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("127.0.0.1/32")}},
		},
		Resolver: &fakeResolver{answers: map[string][]net.IPAddr{"cdn.example.test": ipAddrs("10.9.9.9")}},
	})
	client, err := New(Config{
		URL:          registry.URL,
		AllowPrivate: true,
		TLSConfig:    &tls.Config{RootCAs: rootsWith(registry.Certificate(), cdn.Certificate()), MinVersion: tls.VersionTLS12},
		Netguard:     policy,
		DeniedHosts:  []string{"10.9.9.9"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.transport.RoundTrip(request); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("denied resolved IP must reject before dialing: %v", err)
	}
	if cdnHits.total() != 0 {
		t.Fatalf("denied target must not be dialed: %d hits", cdnHits.total())
	}
}

func TestBlobRedirectHopLimitRejected(t *testing.T) {
	var cdn *httptest.Server
	cdn = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Self-referential redirect chain: the follow limit must trip after
		// the fifth hop.
		http.Redirect(w, r, cdn.URL+blobPath, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(cdn.Close)
	client := newRedirectClientFor(t, httptest.NewTLSServer(redirectRegistryHandler(cdn)), cdn, nil)
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.transport.RoundTrip(request); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("重定向跳数超限未拒绝: %v", err)
	}
}

func TestRedirectedBlobSizeBounded(t *testing.T) {
	oversized := make([]byte, 4096)
	for _, test := range []struct {
		name    string
		chunked bool
		payload []byte
		tooBig  bool
	}{{"content-length-over-limit", false, oversized, true}, {"chunked-over-limit", true, oversized, true}, {"chunked-exact-limit", true, make([]byte, 1024), false}} {
		t.Run(test.name, func(t *testing.T) {
			cdn := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !test.chunked {
					w.Header().Set("Content-Length", strconv.Itoa(len(test.payload)))
				}
				_, _ = w.Write(test.payload)
				if f, ok := w.(http.Flusher); ok && test.chunked {
					f.Flush()
				}
			}))
			t.Cleanup(cdn.Close)
			client := newRedirectClientFor(t, httptest.NewTLSServer(redirectRegistryHandler(cdn)), cdn, func(config *Config) {
				config.MaxMetadataBytes = 1024
			})
			request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://"+client.host+blobPath, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.transport.RoundTrip(request)
			if test.tooBig {
				if err == nil {
					// Chunked responses carry no Content-Length; the limit trips
					// while reading the body.
					_, err = io.ReadAll(response.Body)
					_ = response.Body.Close()
				}
				if !errors.Is(err, ErrTooLarge) {
					t.Fatalf("超限重定向响应未拒绝: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil || len(body) != len(test.payload) {
				t.Fatalf("恰好限长的响应应完整读取: %d,%v", len(body), err)
			}
		})
	}
}

func TestRegistryAndAuthDialUsePurposePolicyAndRevalidateDNS(t *testing.T) {
	resolver := &fakeResolver{answers: map[string][]net.IPAddr{"registry.example": ipAddrs("127.0.0.1"), "auth.example": ipAddrs("8.8.8.8", "10.0.0.1")}}
	policy := netguard.NewPolicy(&netguard.Config{Resolver: resolver, Allowlists: map[netguard.Purpose]netguard.Allowlist{netguard.PurposeStorage: {PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("10.0.0.0/8")}}}})
	client, err := New(Config{URL: "https://registry.example", AllowedAuthHosts: []string{"auth.example"}, Netguard: policy})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, host := range []string{"registry.example:443", "auth.example:443"} {
		if conn, err := client.transport.dialContext(context.Background(), "tcp", host); !errors.Is(err, ErrUnsafeTarget) {
			if conn != nil {
				conn.Close()
			}
			t.Fatalf("%s: %v", host, err)
		}
	}
	resolver2 := &fakeResolver{answers: map[string][]net.IPAddr{"registry.example": ipAddrs("127.0.0.1")}, flip: map[string][]net.IPAddr{"registry.example": ipAddrs("10.0.0.1")}}
	allowed := netguard.NewPolicy(&netguard.Config{Resolver: resolver2, Allowlists: map[netguard.Purpose]netguard.Allowlist{netguard.PurposeRegistry: {PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}}})
	c, err := New(Config{URL: "https://registry.example", Netguard: allowed})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	conn, err := c.transport.dialContext(context.Background(), "tcp", "registry.example:1")
	if conn != nil {
		conn.Close()
	}
	if errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("allowed first answer: %v", err)
	}
	if _, err := c.transport.dialContext(context.Background(), "tcp", "registry.example:1"); !errors.Is(err, ErrUnsafeTarget) {
		t.Fatalf("rebound answer: %v", err)
	}
}
