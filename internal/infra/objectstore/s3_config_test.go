package objectstore_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/objectstore"
)

// prefixFake 是一个只覆盖本文件所需路由的最小 S3 服务器：HeadBucket、单次
// Put/Get/Head/Delete、Copy 与 ListObjectsV2，并记录每个请求的 Host 头，
// 用于验证 path-style 与 virtual-host 寻址。对象按物理键（含前缀）保存。
type prefixFake struct {
	mu      sync.Mutex
	objects map[string][]byte
	hosts   []string
	paths   []string
}

func newPrefixFake(t *testing.T) (*prefixFake, *httptest.Server) {
	t.Helper()
	fake := &prefixFake{objects: map[string][]byte{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	return fake, server
}

func (f *prefixFake) seenHosts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.hosts...)
}

func (f *prefixFake) seenPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

func (f *prefixFake) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.keysLocked()
}

// keysLocked 供已持有锁的 ServeHTTP 复用，避免 Mutex 不可重入导致的死锁。
func (f *prefixFake) keysLocked() []string {
	keys := make([]string, 0, len(f.objects))
	for key := range f.objects {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (f *prefixFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts = append(f.hosts, r.Host)
	f.paths = append(f.paths, r.URL.Path)
	notFound := func(code string) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `<Error><Code>%s</Code><Message>missing</Message></Error>`, code)
	}
	path := strings.TrimPrefix(r.URL.Path, "/"+cfgBucket+"/")
	switch {
	case r.Method == http.MethodHead && r.URL.Path == "/"+cfgBucket:
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodGet && r.URL.Query().Has("list-type"):
		prefix := r.URL.Query().Get("prefix")
		var body strings.Builder
		body.WriteString(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsTruncated>false</IsTruncated>`)
		for _, key := range f.keysLocked() {
			if !strings.HasPrefix(key, prefix) {
				continue
			}
			fmt.Fprintf(&body, "<Contents><Key>%s</Key><Size>%d</Size><LastModified>2026-01-01T00:00:00Z</LastModified></Contents>", key, len(f.objects[key]))
		}
		body.WriteString(`</ListBucketResult>`)
		_, _ = io.WriteString(w, body.String())
	case r.Method == http.MethodPut && r.Header.Get("x-amz-copy-source") != "":
		source := strings.TrimPrefix(r.Header.Get("x-amz-copy-source"), cfgBucket+"/")
		data, ok := f.objects[source]
		if !ok {
			notFound("NoSuchKey")
			return
		}
		f.objects[path] = bytes.Clone(data)
		fmt.Fprint(w, `<CopyObjectResult><ETag>"copy"</ETag></CopyObjectResult>`)
	case r.Method == http.MethodPut:
		data, _ := io.ReadAll(r.Body)
		f.objects[path] = data
		w.Header().Set("ETag", `"put"`)
	case r.Method == http.MethodGet:
		data, ok := f.objects[path]
		if !ok {
			notFound("NoSuchKey")
			return
		}
		_, _ = w.Write(data)
	case r.Method == http.MethodHead:
		data, ok := f.objects[path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	case r.Method == http.MethodDelete:
		delete(f.objects, path)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "not implemented", http.StatusNotImplemented)
	}
}

const cfgBucket = "cfg-bucket"

// NormalizePrefix 的归一化与拒绝规则。
func TestNormalizePrefix(t *testing.T) {
	for input, want := range map[string]string{
		"":               "",
		"/":              "",
		"//":             "",
		"backups":        "backups",
		"/backups/":      "backups",
		"a/b/c/":         "a/b/c",
		"数据.备份-1":        "数据.备份-1",
		"v1.0_x/nightly": "v1.0_x/nightly",
		"a..b":           "a..b",
	} {
		if got, err := objectstore.NormalizePrefix(input); err != nil || got != want {
			t.Fatalf("NormalizePrefix(%q)=%q,%v，期待 %q", input, got, err, want)
		}
	}
	for _, bad := range []string{"..", "../x", "x/../y", "a/b/../c", "\\", "a\\b", "a//b", "/a//b/", "a b", "a\tb", "a\nb", "a\x00b", "a?b", "a#b", "a:b"} {
		if got, err := objectstore.NormalizePrefix(bad); err == nil {
			t.Fatalf("NormalizePrefix(%q)=%q 应拒绝", bad, got)
		} else if !strings.Contains(err.Error(), "前缀") {
			t.Fatalf("NormalizePrefix(%q) 错误文本应说明是前缀问题: %v", bad, err)
		}
	}
}

// NewS3 对非法前缀返回 ErrInvalid。
func TestNewS3RejectsInvalidPrefix(t *testing.T) {
	for _, bad := range []string{"..", "a/../b", "a//b", "\\", "a b"} {
		config := objectstore.Config{Endpoint: "https://rustfs.example.com:9000", Bucket: cfgBucket, AccessKey: "ak", SecretKey: "sk", Prefix: bad}
		if store, err := objectstore.NewS3(config); !errors.Is(err, objectstore.ErrInvalid) {
			if store != nil {
				store.Close()
			}
			t.Fatalf("前缀 %q 应返回 ErrInvalid: %v", bad, err)
		}
	}
}

// 自定义 HTTPClient 时 TLSConfig 必须显式拒绝，不允许静默忽略安全相关设置。
func TestNewS3RejectsTLSConfigWithCustomHTTPClient(t *testing.T) {
	config := objectstore.Config{
		Endpoint: "https://rustfs.example.com:9000", Bucket: cfgBucket, AccessKey: "ak", SecretKey: "sk",
		HTTPClient: &http.Client{}, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if store, err := objectstore.NewS3(config); !errors.Is(err, objectstore.ErrInvalid) {
		if store != nil {
			store.Close()
		}
		t.Fatalf("HTTPClient+TLSConfig 应返回 ErrInvalid: %v", err)
	}
}

// 自定义 HTTPClient 全权接管出站策略：http://127.0.0.1 不需要 AllowLocalHTTP，
// 请求确实经过该客户端（计数 RoundTripper 可见），Close 安全。
func TestS3CustomHTTPClientDelegation(t *testing.T) {
	fake, server := newPrefixFake(t)
	var mu sync.Mutex
	requests := 0
	counting := &countingTransport{inner: http.DefaultTransport, count: func() {
		mu.Lock()
		requests++
		mu.Unlock()
	}}
	store, err := objectstore.NewS3(objectstore.Config{
		Endpoint: server.URL, Bucket: cfgBucket, AccessKey: "ak", SecretKey: "sk",
		HTTPClient: &http.Client{Transport: counting},
	})
	if err != nil {
		t.Fatalf("自定义客户端下本机 http 端点应被接受: %v", err)
	}
	if _, err := store.Put(context.Background(), "delegated/object", bytes.NewReader([]byte("payload"))); err != nil {
		t.Fatal(err)
	}
	if data, ok := fake.objects["delegated/object"]; !ok || string(data) != "payload" {
		t.Fatalf("对象未按逻辑键写入: %v", fake.objects)
	}
	mu.Lock()
	got := requests
	mu.Unlock()
	if got == 0 {
		t.Fatal("请求没有经过自定义 HTTPClient")
	}
	if _, _, err := store.Open(context.Background(), "delegated/object"); err != nil {
		t.Fatalf("Open: %v", err)
	}
	store.Close()
}

// PathStyle 默认（nil）与显式 true 都使用路径风格寻址；false 使用虚拟主机风格。
// 虚拟主机用例必须使用主机名端点：AWS SDK 对 IP 端点强制路径风格。
func TestS3PathStyleAddressing(t *testing.T) {
	fake, server := newPrefixFake(t)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	hostEndpoint := fmt.Sprintf("http://fake.internal:%d", port)
	// 主机名端点的请求通过自定义 DialContext 直连真实测试服务器。
	dialThrough := func() *http.Client {
		return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, server.Listener.Addr().String())
		}}}
	}
	check := func(t *testing.T, pathStyle *bool, endpoint string, wantHostPrefix string) {
		t.Helper()
		store, err := objectstore.NewS3(objectstore.Config{
			Endpoint: endpoint, Bucket: cfgBucket, AccessKey: "ak", SecretKey: "sk",
			HTTPClient: dialThrough(), PathStyle: pathStyle,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if _, err := store.Stat(context.Background(), "probe"); !errors.Is(err, objectstore.ErrNotFound) {
			t.Fatalf("Stat 缺失对象应返回 ErrNotFound: %v", err)
		}
		hosts := fake.seenHosts()
		if len(hosts) == 0 {
			t.Fatal("请求没有到达服务器")
		}
		if last := hosts[len(hosts)-1]; !strings.HasPrefix(last, wantHostPrefix) {
			t.Fatalf("Host=%q 应以 %q 开头", last, wantHostPrefix)
		}
	}
	t.Run("默认路径风格", func(t *testing.T) { check(t, nil, server.URL, fmt.Sprintf("127.0.0.1:%d", port)) })
	explicit := true
	t.Run("显式路径风格", func(t *testing.T) { check(t, &explicit, server.URL, fmt.Sprintf("127.0.0.1:%d", port)) })
	virtual := false
	t.Run("虚拟主机风格", func(t *testing.T) { check(t, &virtual, hostEndpoint, cfgBucket+".") })
}

// Prefix 在 Put/Open/Stat/Copy/Delete/List/Check 上透明生效，List 返回的键剥离前缀。
func TestS3PrefixAppliedAcrossOperations(t *testing.T) {
	fake, server := newPrefixFake(t)
	store, err := objectstore.NewS3(objectstore.Config{
		Endpoint: server.URL, Bucket: cfgBucket, AccessKey: "ak", SecretKey: "sk",
		AllowLocalHTTP: true, Prefix: "/backups/db1/", Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.Put(ctx, "2024/full.dump", bytes.NewReader([]byte("dump"))); err != nil {
		t.Fatal(err)
	}
	if keys := fake.keys(); len(keys) != 1 || keys[0] != "backups/db1/2024/full.dump" {
		t.Fatalf("物理键应带前缀: %v", keys)
	}
	reader, size, err := store.Open(ctx, "2024/full.dump")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "dump" || size != 4 {
		t.Fatalf("读回=%q size=%d", data, size)
	}
	info, err := store.Stat(ctx, "2024/full.dump")
	if err != nil || info.Key != "2024/full.dump" || info.Size != 4 {
		t.Fatalf("Stat=%+v,%v 应返回逻辑键", info, err)
	}
	if err := store.Copy(ctx, "2024/full.dump", "2024/copy.dump"); err != nil {
		t.Fatal(err)
	}
	keys := fake.keys()
	if len(keys) != 2 || keys[0] != "backups/db1/2024/copy.dump" || keys[1] != "backups/db1/2024/full.dump" {
		t.Fatalf("复制目标应带前缀: %v", keys)
	}
	seen := map[string]int64{}
	if err := store.List(ctx, "2024", func(item objectstore.Info) error {
		seen[item.Key] = item.Size
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen["2024/full.dump"] != 4 || seen["2024/copy.dump"] != 4 {
		t.Fatalf("List 应返回剥离前缀的逻辑键: %v", seen)
	}
	if err := store.Check(ctx); err != nil {
		t.Fatalf("Check 应在前缀下完成探针: %v", err)
	}
	// 探针对象在 Check 内写入、读回并删除，结束后不留残余；改为核对请求路径
	// 确实落在前缀下的 .probe/ 目录。
	joined := strings.Join(fake.seenPaths(), "\n")
	if !strings.Contains(joined, "/"+cfgBucket+"/backups/db1/.probe/") {
		t.Fatalf("探针请求应位于前缀下的 .probe/ 目录: %v", fake.seenPaths())
	}
	if err := store.Delete(ctx, "2024/copy.dump"); err != nil {
		t.Fatal(err)
	}
	if keys := fake.keys(); len(keys) != 1 || keys[0] != "backups/db1/2024/full.dump" {
		t.Fatalf("删除应命中带前缀的物理键: %v", keys)
	}
}

// 空前缀与历史行为完全一致：物理键就是逻辑键。
func TestS3EmptyPrefixKeepsLegacyKeys(t *testing.T) {
	fake, server := newPrefixFake(t)
	store, err := objectstore.NewS3(objectstore.Config{Endpoint: server.URL, Bucket: cfgBucket, AccessKey: "ak", SecretKey: "sk", AllowLocalHTTP: true, Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if _, err := store.Put(ctx, "plain/key", bytes.NewReader([]byte("v"))); err != nil {
		t.Fatal(err)
	}
	if keys := fake.keys(); len(keys) != 1 || keys[0] != "plain/key" {
		t.Fatalf("空前缀下物理键不应变化: %v", keys)
	}
}

type countingTransport struct {
	inner http.RoundTripper
	count func()
}

func (c *countingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	c.count()
	return c.inner.RoundTrip(request)
}
