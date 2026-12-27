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

func TestServeMaintenanceFlags(t *testing.T) {
	t.Setenv("MASTER_KEY", "test-environment-value")
	root, cfg := newRootWithConfig(nil, nil)
	serve, _, err := root.Find([]string{"serve"})
	if err != nil {
		t.Fatal(err)
	}
	flags := serve.Flags()
	if flags.Lookup("master-key") == nil || flags.Lookup("master-key").DefValue != "" {
		t.Fatal("master key must not appear in flag defaults")
	}
	if got := cfg.GetString("master-key"); got != "test-environment-value" {
		t.Fatalf("expected MASTER_KEY from env, got %q", got)
	}
	for _, old := range []string{"session-key", "csrf-key", "oauth-key", "oauth-enabled", "oauth-offline-max-days", "oidc-issuer", "oidc-client-id", "oidc-client-secret"} {
		if flags.Lookup(old) != nil {
			t.Fatalf("unexpected flag %s", old)
		}
	}

	// Config file overrides environment variable.
	rootFile, cfgFile := newRootWithConfig(nil, map[string]any{"master-key": "from-file"})
	serveFile, _, err := rootFile.Find([]string{"serve"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rootFile.PersistentPreRunE(serveFile, nil); err != nil {
		t.Fatal(err)
	}
	if got := cfgFile.GetString("master-key"); got != "from-file" {
		t.Fatalf("expected config file to beat env, got %q", got)
	}

	// Explicit CLI flag overrides both config file and environment variable.
	rootFlag, cfgFlag := newRootWithConfig(nil, map[string]any{"master-key": "from-file"})
	serveFlag, _, err := rootFlag.Find([]string{"serve"})
	if err != nil {
		t.Fatal(err)
	}
	if err := serveFlag.Flags().Set("master-key", "from-flag"); err != nil {
		t.Fatal(err)
	}
	if err := rootFlag.PersistentPreRunE(serveFlag, nil); err != nil {
		t.Fatal(err)
	}
	if got := cfgFlag.GetString("master-key"); got != "from-flag" {
		t.Fatalf("expected CLI flag to beat config file and env, got %q", got)
	}
}
