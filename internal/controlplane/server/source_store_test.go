package server

import (
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/infra/testkit"
)

func completeObjectStoreConfig() Config {
	return Config{
		ObjectStoreEndpoint: "https://rustfs.example.com:9000", ObjectStoreBucket: "yumme-source",
		ObjectStoreAccessKey: "access-key-id", ObjectStoreSecretKey: "secret-access-key-value",
	}
}

// 注入的存储原样使用，且不交给 Server 关闭：它的生命周期属于调用方。
func TestOpenSourceStoreUsesInjectedStoreWithoutOwningIt(t *testing.T) {
	injected := testkit.NewMemoryObjectStore()
	config := completeObjectStoreConfig()
	config.SourceStore = injected
	got, owned, err := openSourceStore(config)
	if err != nil {
		t.Fatal(err)
	}
	if got != injected || owned != nil {
		t.Fatalf("注入的存储必须原样使用且不被接管: got=%v owned=%v", got, owned)
	}
}

// 控制面不使用本地磁盘：缺少任何一项对象存储配置都必须在启动时失败，不能退回到默认目录。
func TestOpenSourceStoreRequiresEveryObjectStoreSetting(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"缺少端点":      func(c *Config) { c.ObjectStoreEndpoint = "" },
		"缺少桶":       func(c *Config) { c.ObjectStoreBucket = "" },
		"缺少访问密钥 ID": func(c *Config) { c.ObjectStoreAccessKey = "" },
		"缺少访问密钥":    func(c *Config) { c.ObjectStoreSecretKey = "" },
		"全部缺失":      func(c *Config) { *c = Config{} },
	} {
		t.Run(name, func(t *testing.T) {
			config := completeObjectStoreConfig()
			mutate(&config)
			got, owned, err := openSourceStore(config)
			if err == nil || got != nil || owned != nil {
				t.Fatalf("配置不完整必须失败: got=%v owned=%v err=%v", got, owned, err)
			}
		})
	}
}

// 完整配置只构造客户端，不发起网络请求；Check 在 source.NewService 里才访问存储。
func TestOpenSourceStoreBuildsClientFromCompleteConfiguration(t *testing.T) {
	got, owned, err := openSourceStore(completeObjectStoreConfig())
	if err != nil {
		t.Fatal(err)
	}
	if owned == nil || got == nil {
		t.Fatalf("自建的客户端必须交给调用方关闭: got=%v owned=%v", got, owned)
	}
	owned.Close()
}

// 明文 HTTP 只在显式开发开关下放行回环地址；其它地址即使开关打开也必须拒绝，
// 并且错误文本不得带出访问密钥。
func TestOpenSourceStoreRejectsPlainHTTPOutsideLoopbackDevelopment(t *testing.T) {
	for _, test := range []struct {
		name       string
		endpoint   string
		allowLocal bool
		wantErr    bool
	}{
		{"生产环境 http 被拒绝", "http://rustfs.example.com:9000", false, true},
		{"回环 http 未开启开发开关被拒绝", "http://127.0.0.1:9000", false, true},
		{"非回环 http 即使开启开发开关也被拒绝", "http://10.0.0.8:9000", true, true},
		{"回环 http 加开发开关放行", "http://127.0.0.1:9000", true, false},
		{"带路径的端点被拒绝", "https://rustfs.example.com:9000/bucket", false, true},
		{"端点带凭据被拒绝", "https://user:pass@rustfs.example.com:9000", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := completeObjectStoreConfig()
			config.ObjectStoreEndpoint, config.AllowLocalHTTP = test.endpoint, test.allowLocal
			got, owned, err := openSourceStore(config)
			if owned != nil {
				defer owned.Close()
			}
			if (err != nil) != test.wantErr {
				t.Fatalf("wantErr=%v got=%v err=%v", test.wantErr, got, err)
			}
			if err != nil {
				for _, secret := range []string{config.ObjectStoreSecretKey, config.ObjectStoreAccessKey, "user:pass"} {
					if strings.Contains(err.Error(), secret) {
						t.Fatalf("错误文本泄露了配置中的敏感值 %q: %v", secret, err)
					}
				}
			}
		})
	}
}
