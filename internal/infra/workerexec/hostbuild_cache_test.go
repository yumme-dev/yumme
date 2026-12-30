package workerexec

import (
	"strings"
	"testing"

	"github.com/yumme-dev/yumme/internal/infra/buildrunner"
	"github.com/yumme-dev/yumme/internal/infra/kube"
)

// cacheArgRefs 断言 args 恰好携带一对指向输出仓库 buildcache-<arch> 的
// import/export 缓存参数（min/max 模式），off/空值则不得出现任何缓存参数。
func assertCacheArgs(t *testing.T, args []string, mode string) {
	t.Helper()
	var imports, exports []string
	for _, arg := range args {
		if strings.HasPrefix(arg, "--import-cache=") {
			imports = append(imports, arg)
		}
		if strings.HasPrefix(arg, "--export-cache=") {
			exports = append(exports, arg)
		}
	}
	if mode == buildrunner.CacheModeOff || mode == "" {
		if len(imports) != 0 || len(exports) != 0 {
			t.Fatalf("%q 模式不应携带缓存参数: %v", mode, args)
		}
		return
	}
	wantRef := "registry.example.com/app:buildcache-amd64"
	if len(imports) != 1 || len(exports) != 1 {
		t.Fatalf("%q 模式应携带一对缓存参数: %v", mode, args)
	}
	if imports[0] != "--import-cache=type=registry,ref="+wantRef {
		t.Fatalf("import-cache = %q", imports[0])
	}
	if exports[0] != "--export-cache=type=registry,ref="+wantRef+",mode="+mode {
		t.Fatalf("export-cache = %q", exports[0])
	}
}

// TestHostBuildArgsRegistryCacheModes proves the Dockerfile path appends the
// registry cache pair for min/max before the fixed validator runs, and that
// off/empty stays cache-free while the full args still validate.
func TestHostBuildArgsRegistryCacheModes(t *testing.T) {
	for _, mode := range []string{"", "off", "min", "max"} {
		task := hostTestTask()
		task.RegistryCacheMode = mode
		args, err := appendBuildCacheArgs(hostBuildArgs(task), task)
		if err != nil {
			t.Fatalf("%q: %v", mode, err)
		}
		if err := buildrunner.ValidateBuildArgs(args); err != nil {
			t.Fatalf("%q: 缓存参数被固定校验器拒绝: %v\n%v", mode, err, args)
		}
		assertCacheArgs(t, args, mode)
	}
	// arm64 平台派生 buildcache-arm64 标签。
	arm := hostTestTask()
	arm.Platform = "linux/arm64"
	arm.RegistryCacheMode = "max"
	args, err := appendBuildCacheArgs(hostBuildArgs(arm), arm)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, arg := range args {
		if arg == "--export-cache=type=registry,ref=registry.example.com/app:buildcache-arm64,mode=max" {
			found = true
		}
	}
	if !found {
		t.Fatalf("arm64 缓存引用缺失: %v", args)
	}
	// 未知模式失败关闭（buildTask 已拦截，Railpack 直连路径仍要自防）。
	bad := hostTestTask()
	bad.RegistryCacheMode = "full"
	if _, err := appendBuildCacheArgs(hostBuildArgs(bad), bad); err == nil {
		t.Fatal("未知缓存模式必须拒绝")
	}
}

// TestHostRailpackArgsRegistryCacheModes proves the Railpack path appends the
// cache pair before returning, so hostBuildRun's fixed validator sees the
// matched import/export pair.
func TestHostRailpackArgsRegistryCacheModes(t *testing.T) {
	executor, _, _, _ := newExecutorFixture(t)
	executor.options.RailpackPath = "/usr/local/bin/railpack"
	executor.options.Installed.RailpackFrontendImage = testRailpackFrontend
	for _, mode := range []string{"", "off", "min", "max"} {
		task := kube.BuildTask{
			AttemptID: testAttempt, ApplicationID: "app_one", Platform: kube.Platform, Method: kube.MethodRailpack,
			ImageTag: "registry.example.com/app:build-1", Context: "services/web",
			RegistryCacheMode: mode,
		}
		args, _, err := executor.hostRailpackArgs(task)
		if err != nil {
			t.Fatalf("%q: %v", mode, err)
		}
		if err := buildrunner.ValidateBuildArgs(args); err != nil {
			t.Fatalf("%q: Railpack 缓存参数被固定校验器拒绝: %v\n%v", mode, err, args)
		}
		assertCacheArgs(t, args, mode)
	}
	bad := kube.BuildTask{
		AttemptID: testAttempt, ApplicationID: "app_one", Platform: kube.Platform, Method: kube.MethodRailpack,
		ImageTag: "registry.example.com/app:build-1", Context: "services/web",
		RegistryCacheMode: "bogus",
	}
	if _, _, err := executor.hostRailpackArgs(bad); err == nil {
		t.Fatal("未知缓存模式必须拒绝")
	}
}

// TestBuildTaskValidatesRegistryCacheMode proves the command translation
// fails closed on unknown cache modes and copies valid ones onto the task.
func TestBuildTaskValidatesRegistryCacheMode(t *testing.T) {
	executor, _, _, _ := newExecutorFixture(t)
	for _, mode := range []string{"", "off", "min", "max"} {
		command := buildCommand("RUN")
		command.RegistryCacheMode = mode
		task, err := executor.buildTask(command)
		if err != nil || task.RegistryCacheMode != mode {
			t.Fatalf("%q 应透传: (%q, %v)", mode, task.RegistryCacheMode, err)
		}
	}
	command := buildCommand("RUN")
	command.RegistryCacheMode = "FULL"
	if _, err := executor.buildTask(command); err == nil {
		t.Fatal("未知缓存模式必须拒绝")
	}
}
