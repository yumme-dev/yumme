package objectstore_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yumme-dev/yumme/internal/infra/objectstore"
	"github.com/yumme-dev/yumme/internal/infra/objectstore/storetest"
)

func TestNewS3RejectsUnsafeOrInvalidConfig(t *testing.T) {
	valid := objectstore.Config{Endpoint: "https://rustfs.example.com:9000", Bucket: "yumme-source", AccessKey: "ak", SecretKey: "sk"}
	if store, err := objectstore.NewS3(valid); err != nil {
		t.Fatalf("合法配置被拒绝: %v", err)
	} else {
		store.Close()
	}
	// 开发模式允许回环 HTTP。
	local := valid
	local.Endpoint, local.AllowLocalHTTP = "http://127.0.0.1:9000", true
	if store, err := objectstore.NewS3(local); err != nil {
		t.Fatalf("开发模式回环 HTTP 被拒绝: %v", err)
	} else {
		store.Close()
	}
	for name, mutate := range map[string]func(*objectstore.Config){
		"生产使用 http":     func(c *objectstore.Config) { c.Endpoint = "http://rustfs.example.com:9000" },
		"开发模式但非回环 http": func(c *objectstore.Config) { c.Endpoint, c.AllowLocalHTTP = "http://10.0.0.5:9000", true },
		"未开发模式回环 http":  func(c *objectstore.Config) { c.Endpoint = "http://127.0.0.1:9000" },
		"含路径":           func(c *objectstore.Config) { c.Endpoint = "https://rustfs.example.com/s3" },
		"含凭据":           func(c *objectstore.Config) { c.Endpoint = "https://user:pass@rustfs.example.com" },
		"含查询":           func(c *objectstore.Config) { c.Endpoint = "https://rustfs.example.com?x=1" },
		"含片段":           func(c *objectstore.Config) { c.Endpoint = "https://rustfs.example.com#x" },
		"缺主机":           func(c *objectstore.Config) { c.Endpoint = "https://" },
		"其它协议":          func(c *objectstore.Config) { c.Endpoint = "ftp://rustfs.example.com" },
		"空端点":           func(c *objectstore.Config) { c.Endpoint = "" },
		"桶名含大写":         func(c *objectstore.Config) { c.Bucket = "Yumme" },
		"桶名含下划线":        func(c *objectstore.Config) { c.Bucket = "yumme_source" },
		"桶名过短":          func(c *objectstore.Config) { c.Bucket = "a" },
		"桶名含斜杠":         func(c *objectstore.Config) { c.Bucket = "a/b" },
		"桶名为空":          func(c *objectstore.Config) { c.Bucket = "" },
		"缺访问密钥":         func(c *objectstore.Config) { c.AccessKey = "" },
		"缺秘密密钥":         func(c *objectstore.Config) { c.SecretKey = "" },
		"超时过短":          func(c *objectstore.Config) { c.Timeout = time.Millisecond },
		"超时过长":          func(c *objectstore.Config) { c.Timeout = time.Hour },
	} {
		config := valid
		mutate(&config)
		if store, err := objectstore.NewS3(config); !errors.Is(err, objectstore.ErrInvalid) {
			if store != nil {
				store.Close()
			}
			t.Errorf("%s: 应返回 ErrInvalid，实际 %v", name, err)
		}
	}
}

// 配置错误是首次安装时最常见的失败：每一类都要指出是哪个设置有问题，且不回显配置值。
func TestNewS3ExplainsWhichSettingIsInvalid(t *testing.T) {
	valid := objectstore.Config{Endpoint: "https://rustfs.example.com:9000", Bucket: "yumme-source", AccessKey: "AKIA-ACCESS-VALUE", SecretKey: "secret-key-value"}
	for _, test := range []struct {
		name   string
		mutate func(*objectstore.Config)
		want   string
	}{
		{"端点带路径", func(c *objectstore.Config) { c.Endpoint = "https://rustfs.example.com/s3" }, "端点"},
		{"端点协议", func(c *objectstore.Config) { c.Endpoint = "ftp://rustfs.example.com" }, "协议"},
		{"桶名", func(c *objectstore.Config) { c.Bucket = "Yumme_Source" }, "桶名"},
		{"缺访问密钥", func(c *objectstore.Config) { c.AccessKey = "" }, "访问密钥"},
		{"超时", func(c *objectstore.Config) { c.Timeout = time.Hour }, "超时"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := valid
			test.mutate(&config)
			_, err := objectstore.NewS3(config)
			if !errors.Is(err, objectstore.ErrInvalid) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("应为 ErrInvalid 且指出 %q: %v", test.want, err)
			}
			for _, secret := range []string{config.AccessKey, config.SecretKey, "Yumme_Source"} {
				if secret != "" && strings.Contains(err.Error(), secret) {
					t.Fatalf("错误文本回显了配置值 %q: %v", secret, err)
				}
			}
		})
	}
}

// 不应在错误文本里泄露端点或凭据。
func TestS3ErrorsDoNotLeakEndpointOrCredentials(t *testing.T) {
	store, err := objectstore.NewS3(objectstore.Config{Endpoint: "https://127.0.0.1:1", Bucket: "yumme-source", AccessKey: "AKIA-SECRET-ACCESS", SecretKey: "very-secret-key-value", Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _, err = store.Open(ctx, "some/key")
	if err == nil {
		t.Fatal("连接被拒绝时 Open 必须失败")
	}
	for _, secret := range []string{"AKIA-SECRET-ACCESS", "very-secret-key-value", "127.0.0.1", ":1"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("错误文本泄露了 %q: %v", secret, err)
		}
	}
	if !errors.Is(err, objectstore.ErrUnavailable) {
		t.Errorf("连接失败应映射为 ErrUnavailable: %v", err)
	}
}

// 启动检查是新依赖首次安装时唯一的反馈：失败原因必须可操作，且错误文本不得带出端点或凭据。
func TestS3CheckExplainsStartupFailures(t *testing.T) {
	respond := func(status int) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(server.Close)
		return server.URL
	}
	// httptest 的 TLS 证书不在系统信任库里，等价于私有 CA 签发但控制面未配置 SSL_CERT_FILE。
	untrusted := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(untrusted.Close)
	closed := httptest.NewServer(http.NotFoundHandler())
	refused := closed.URL
	closed.Close()

	const accessKey, secretKey = "AKIA-CHECK-ACCESS", "check-secret-key-value"
	for _, test := range []struct{ name, endpoint, want string }{
		{"桶不存在", respond(http.StatusNotFound), "桶不存在"},
		{"凭据被拒绝", respond(http.StatusForbidden), "凭据无效"},
		{"非预期状态", respond(http.StatusBadRequest), "状态 400"},
		{"证书不受信任", untrusted.URL, "证书校验失败"},
		{"连接被拒绝", refused, "无法连接"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, err := objectstore.NewS3(objectstore.Config{Endpoint: test.endpoint, Bucket: "yumme-source", AccessKey: accessKey, SecretKey: secretKey, AllowLocalHTTP: true, Timeout: 2 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err = store.Check(ctx)
			if !errors.Is(err, objectstore.ErrUnavailable) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("应为 ErrUnavailable 且说明 %q，实际 %v", test.want, err)
			}
			host := strings.TrimPrefix(strings.TrimPrefix(test.endpoint, "https://"), "http://")
			for _, secret := range []string{accessKey, secretKey, host} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("错误文本泄露了 %q: %v", secret, err)
				}
			}
		})
	}
}

func TestS3RejectsUnsafeKeys(t *testing.T) {
	store, err := objectstore.NewS3(objectstore.Config{Endpoint: "https://127.0.0.1:1", Bucket: "yumme-source", AccessKey: "ak", SecretKey: "sk"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	for _, key := range []string{"", "/abs", "../escape", "a/../b", "a//b", "a/./b", "a\x00b", "a\nb", "a\\b", strings.Repeat("k", 1025)} {
		if _, _, err := store.Open(ctx, key); !errors.Is(err, objectstore.ErrInvalid) {
			t.Errorf("Open(%q) 应返回 ErrInvalid: %v", key, err)
		}
		if err := store.Delete(ctx, key); !errors.Is(err, objectstore.ErrInvalid) {
			t.Errorf("Delete(%q) 应返回 ErrInvalid: %v", key, err)
		}
	}
}

// 对真实 S3 兼容存储（默认 RustFS）执行契约测试。未设置环境变量时跳过；已设置但不可用时必须失败。
//
//	TEST_OBJECT_STORE_ENDPOINT   如 http://127.0.0.1:9000（回环 HTTP 在测试中被放行）
//	TEST_OBJECT_STORE_BUCKET     必须预先创建
//	TEST_OBJECT_STORE_ACCESS_KEY / TEST_OBJECT_STORE_SECRET_KEY
func TestS3Contract(t *testing.T) {
	endpoint := os.Getenv("TEST_OBJECT_STORE_ENDPOINT")
	if endpoint == "" {
		t.Skip("未设置 TEST_OBJECT_STORE_ENDPOINT")
	}
	config := objectstore.Config{
		Endpoint:       endpoint,
		Bucket:         os.Getenv("TEST_OBJECT_STORE_BUCKET"),
		AccessKey:      os.Getenv("TEST_OBJECT_STORE_ACCESS_KEY"),
		SecretKey:      os.Getenv("TEST_OBJECT_STORE_SECRET_KEY"),
		AllowLocalHTTP: true,
		Timeout:        30 * time.Second,
	}
	store, err := objectstore.NewS3(config)
	if err != nil {
		t.Fatalf("已设置 TEST_OBJECT_STORE_ENDPOINT 但配置无效: %v", err)
	}
	t.Cleanup(store.Close)
	storetest.Run(t, func(t *testing.T) (objectstore.Store, string) {
		// 每个子测试独立前缀，结束时清理，多个测试可共用一个桶。
		prefix := "contract/" + strings.ReplaceAll(strings.ToLower(t.Name()), "/", "-") + "-" + time.Now().Format("150405.000000") + "/"
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			var keys []string
			_ = store.List(ctx, prefix, func(info objectstore.Info) error { keys = append(keys, info.Key); return nil })
			for _, key := range keys {
				_ = store.Delete(ctx, key)
			}
		})
		return store, prefix
	})
}
