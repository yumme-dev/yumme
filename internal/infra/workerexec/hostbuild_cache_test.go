package workerexec

import (
	"path/filepath"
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

// TestPrepareHostBuildArgsCacheArgsExactlyOnce 防回归：hostBuildRun 的唯一参数
// 装配点必须让 Dockerfile 与 Railpack 路径都恰好携带一对 import/export 缓存
// 参数并通过固定校验器（此前 Railpack 在 hostRailpackArgsAt 与 hostBuildRun
// 各追加一次，min/max 产生重复 flag 被固定校验器拒绝）。
func TestPrepareHostBuildArgsCacheArgsExactlyOnce(t *testing.T) {
	executor, _, _, _ := newExecutorFixture(t)
	executor.options.RailpackPath = "/usr/local/bin/railpack"
	executor.options.Installed.RailpackFrontendImage = testRailpackFrontend
	// ValidateBuildArgsAt 要求显式 attempt 隔离路径（零值 BuildPaths 直接 ErrInvalid），
	// 与 hostBuildRun 的装配方式一致。
	workspace := t.TempDir()
	bp := buildrunner.BuildPaths{
		Workspace: workspace, BuildAuth: t.TempDir(),
		Metadata: filepath.Join(workspace, "buildkit-metadata.json"), Plan: filepath.Join(workspace, "railpack"),
	}
	for name, method := range map[string]string{"dockerfile": "", "railpack": kube.MethodRailpack} {
		for _, mode := range []string{"min", "max"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				task := kube.BuildTask{
					AttemptID: testAttempt, ApplicationID: "app_one", Platform: kube.Platform,
					ImageTag: "registry.example.com/app:build-1", Context: "services/web",
					// Dockerfile 必须位于构建上下文内部（固定校验器不变式）。
					Dockerfile: "services/web/Dockerfile", Method: method, RegistryCacheMode: mode,
				}
				args, _, err := executor.prepareHostBuildArgs(task, bp)
				if err != nil {
					t.Fatal(err)
				}
				if err := buildrunner.ValidateBuildArgsAt(args, bp); err != nil {
					t.Fatalf("固定校验器拒绝: %v\n%v", err, args)
				}
				imports, exports := 0, 0
				for _, arg := range args {
					if strings.HasPrefix(arg, "--import-cache=") {
						imports++
					}
					if strings.HasPrefix(arg, "--export-cache=") {
						exports++
					}
				}
				if imports != 1 || exports != 1 {
					t.Fatalf("缓存参数必须恰好一对: imports=%d exports=%d\n%v", imports, exports, args)
				}
			})
		}
	}
	// off/空值在两条路径都不得出现缓存参数。
	for _, method := range map[string]string{"dockerfile": "", "railpack": kube.MethodRailpack} {
		task := kube.BuildTask{
			AttemptID: testAttempt, ApplicationID: "app_one", Platform: kube.Platform,
			ImageTag: "registry.example.com/app:build-1", Context: "services/web",
			Dockerfile: "services/web/Dockerfile", Method: method,
		}
		args, _, err := executor.prepareHostBuildArgs(task, bp)
		if err != nil {
			t.Fatal(err)
		}
		assertCacheArgs(t, args, "")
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
