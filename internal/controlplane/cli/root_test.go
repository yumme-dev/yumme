package cli

import "testing"

// 控制面不再有本地源码目录：对象存储的五个配置项必须同时可用命令行与环境变量提供，
// 且旧的 source-root 不能悄悄残留（残留意味着有代码路径仍在依赖本地磁盘）。
func TestServeObjectStoreFlagsAndEnvironment(t *testing.T) {
	t.Setenv("OBJECT_STORE_ENDPOINT", "https://rustfs.example.com:9000")
	t.Setenv("OBJECT_STORE_BUCKET", "yumme-source")
	t.Setenv("OBJECT_STORE_REGION", "us-east-1")
	t.Setenv("OBJECT_STORE_ACCESS_KEY", "access-from-env")
	t.Setenv("OBJECT_STORE_SECRET_KEY", "secret-from-env")
	serve, _, err := NewRoot(nil, nil).Find([]string{"serve"})
	if err != nil {
		t.Fatal(err)
	}
	for flag, want := range map[string]string{
		"object-store-endpoint":   "https://rustfs.example.com:9000",
		"object-store-bucket":     "yumme-source",
		"object-store-region":     "us-east-1",
		"object-store-access-key": "access-from-env",
		"object-store-secret-key": "secret-from-env",
	} {
		definition := serve.Flags().Lookup(flag)
		if definition == nil {
			t.Errorf("serve 缺少 --%s", flag)
			continue
		}
		if definition.DefValue != want {
			t.Errorf("--%s 应读取环境变量 %q，实际默认值 %q", flag, want, definition.DefValue)
		}
	}
	if serve.Flags().Lookup("source-root") != nil {
		t.Error("--source-root 已移除：源码归档保存在对象存储，控制面不使用本地目录")
	}
}

func TestOfflineLimit(t *testing.T) {
	t.Setenv("OAUTH_OFFLINE_MAX_DAYS", "7")
	serve, _, err := NewRoot(nil, nil).Find([]string{"serve"})
	if err != nil || serve.Flags().Lookup("oauth-offline-max-days").DefValue != "7" {
		t.Fatal("missing offline limit")
	}
	for _, value := range []string{"0", "31", "bad"} {
		cmd := NewRoot(nil, nil)
		cmd.SetArgs([]string{"serve", "--oauth-offline-max-days", value})
		if err := cmd.Execute(); err == nil || err.Error() != "oauth-offline-max-days 必须是 1～30 的整数" {
			t.Fatalf("invalid limit %s: %v", value, err)
		}
	}
}
