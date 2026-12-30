package buildrunner

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

const (
	cacheOutputImage    = "registry.example/app:build-1"
	cacheWantRefAmd64   = "registry.example/app:buildcache-amd64"
	cacheWantRefArm64   = "registry.example/app:buildcache-arm64"
	cacheDigestSuffix   = "@sha256:" + strings_Repeat64
	cachePlatformAmd64  = "linux/amd64"
	cachePlatformArm64  = "linux/arm64"
	cacheImportTemplate = "--import-cache=type=registry,ref="
	cacheExportTemplate = "--export-cache=type=registry,ref="
)

// strings_Repeat64 keeps the test table readable without pulling strings.Repeat
// into every row literal.
const strings_Repeat64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestRegistryCacheRefDerivesArchPinnedCacheTag(t *testing.T) {
	for _, test := range []struct {
		name, imageRef, targetPlatform, want string
	}{
		{"amd64", cacheOutputImage, cachePlatformAmd64, cacheWantRefAmd64},
		{"arm64", cacheOutputImage, cachePlatformArm64, cacheWantRefArm64},
		{"platform-normalized", cacheOutputImage, "Linux/ARM64", cacheWantRefArm64},
		{"nested-repo-with-port", "registry.example:5000/team/app:v2", cachePlatformAmd64, "registry.example:5000/team/app:buildcache-amd64"},
		{"single-component-repo", "app:ci-42", cachePlatformArm64, "app:buildcache-arm64"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ref, err := RegistryCacheRef(test.imageRef, test.targetPlatform)
			if err != nil || ref != test.want {
				t.Fatalf("RegistryCacheRef(%q,%q)=%q,%v want %q", test.imageRef, test.targetPlatform, ref, err, test.want)
			}
		})
	}
}

func TestRegistryCacheRefRejectsInvalidImageRefOrPlatform(t *testing.T) {
	for _, test := range []struct {
		name, imageRef, targetPlatform string
	}{
		{"empty-ref", "", cachePlatformAmd64},
		{"no-tag", "registry.example/app", cachePlatformAmd64},
		{"latest-tag", "registry.example/app:latest", cachePlatformAmd64},
		{"digest-ref", "registry.example/app" + cacheDigestSuffix, cachePlatformAmd64},
		{"at-sign", "registry.example/app@evil:1", cachePlatformAmd64},
		{"comma", "registry.example/app:v1,x", cachePlatformAmd64},
		{"semicolon", "registry.example/app:v1;x", cachePlatformAmd64},
		{"space", "registry.example/app:v1 x", cachePlatformAmd64},
		{"tab", "registry.example/app:v1\tx", cachePlatformAmd64},
		{"newline", "registry.example/app:v1\nx", cachePlatformAmd64},
		{"control-char", "registry.example/app:v1\x1bx", cachePlatformAmd64},
		{"del-char", "registry.example/app:v1\x7fx", cachePlatformAmd64},
		{"empty-repo", ":tag", cachePlatformAmd64},
		{"repo-ends-with-slash", "registry.example/:tag", cachePlatformAmd64},
		{"unsupported-platform", cacheOutputImage, "linux/386"},
		{"variant-platform", cacheOutputImage, "linux/arm64/v8"},
		{"empty-platform", cacheOutputImage, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if ref, err := RegistryCacheRef(test.imageRef, test.targetPlatform); err == nil || ref != "" {
				t.Fatalf("应拒绝(%q,%q)=%q,%v", test.imageRef, test.targetPlatform, ref, err)
			} else if !errors.Is(err, ErrInvalid) {
				t.Fatalf("错误应包裹ErrInvalid: %v", err)
			}
		})
	}
}

func TestBuildCacheArgsModes(t *testing.T) {
	for _, mode := range []string{"", CacheModeOff} {
		args, err := BuildCacheArgs(cacheOutputImage, cachePlatformAmd64, mode)
		if err != nil || args != nil {
			t.Fatalf("模式 %q 应为 nil,nil: %v,%v", mode, args, err)
		}
	}
	for _, test := range []struct {
		mode, targetPlatform, wantRef string
	}{
		{CacheModeMin, cachePlatformAmd64, cacheWantRefAmd64},
		{CacheModeMax, cachePlatformAmd64, cacheWantRefAmd64},
		{CacheModeMin, cachePlatformArm64, cacheWantRefArm64},
		{CacheModeMax, cachePlatformArm64, cacheWantRefArm64},
	} {
		t.Run(test.mode+"/"+test.targetPlatform, func(t *testing.T) {
			args, err := BuildCacheArgs(cacheOutputImage, test.targetPlatform, test.mode)
			want := []string{
				cacheImportTemplate + test.wantRef,
				cacheExportTemplate + test.wantRef + ",mode=" + test.mode,
			}
			if err != nil || !slices.Equal(args, want) {
				t.Fatalf("BuildCacheArgs=%v,%v want %v", args, err, want)
			}
		})
	}
	for _, mode := range []string{"inline", "OFF", "Min", "MAX", " max", "max ", "max,min", "max;rm"} {
		if _, err := BuildCacheArgs(cacheOutputImage, cachePlatformAmd64, mode); !errors.Is(err, ErrInvalid) {
			t.Fatalf("模式 %q 应拒绝: %v", mode, err)
		}
	}
	if _, err := BuildCacheArgs("registry.example/app:latest", cachePlatformAmd64, CacheModeMin); !errors.Is(err, ErrInvalid) {
		t.Fatal("非法输出引用未拒绝")
	}
	if _, err := BuildCacheArgs(cacheOutputImage, "linux/386", CacheModeMax); !errors.Is(err, ErrInvalid) {
		t.Fatal("非法平台未拒绝")
	}
}

// appendCachePairFor replaces the platform opt and appends the matched
// import/export pair derived for one output image and mode ("" omits cache).
func appendCachePairFor(t *testing.T, args []string, outputImage, targetPlatform, mode string) []string {
	t.Helper()
	for i, arg := range args {
		if strings.HasPrefix(arg, "--opt=platform=") {
			args[i] = "--opt=platform=" + targetPlatform
		}
	}
	if mode == "" {
		return args
	}
	ref, err := RegistryCacheRef(outputImage, targetPlatform)
	if err != nil {
		t.Fatal(err)
	}
	return append(args, cacheImportTemplate+ref, cacheExportTemplate+ref+",mode="+mode)
}

// validDockerfileCacheArgs returns the fixed-layout Dockerfile args plus the
// optional import/export pair. ValidateBuildArgs only accepts fixed paths.
func validDockerfileCacheArgs(t *testing.T, targetPlatform, mode string) []string {
	t.Helper()
	return appendCachePairFor(t, append([]string(nil), validArgs(fixedPaths())...), cacheOutputImage, targetPlatform, mode)
}

// validRailpackCacheArgs returns the fixed-layout Railpack args plus the same
// optional cache pair.
func validRailpackCacheArgs(t *testing.T, targetPlatform, mode string) []string {
	t.Helper()
	p := fixedPaths()
	args := []string{"build", "--frontend=gateway.v0",
		"--metadata-file=" + p.metadata,
		"--local=context=" + p.workspace + "/source",
		"--local=dockerfile=" + p.plan,
		"--opt=source=ghcr.io/railwayapp/railpack-frontend:v0.99.0@sha256:" + strings.Repeat("a", 64),
		"--opt=filename=" + RailpackPlanFile,
		"--opt=platform=" + targetPlatform,
		"--opt=build-arg:secrets-hash=" + strings.Repeat("b", 64),
		"--opt=build-arg:cache-key=app_one",
		"--output=type=image,name=" + cacheOutputImage + ",push=true",
		"--secret=id=NPM_TOKEN,src=" + p.buildAuth + "/secret-0"}
	return appendCachePairFor(t, args, cacheOutputImage, targetPlatform, mode)
}

func TestValidatorsAcceptMatchedCachePair(t *testing.T) {
	for _, mode := range []string{CacheModeMin, CacheModeMax} {
		for _, targetPlatform := range []string{cachePlatformAmd64, cachePlatformArm64} {
			if err := ValidateBuildArgs(validDockerfileCacheArgs(t, targetPlatform, mode)); err != nil {
				t.Fatalf("Dockerfile %s/%s 被拒: %v", targetPlatform, mode, err)
			}
			if err := ValidateBuildArgs(validRailpackCacheArgs(t, targetPlatform, mode)); err != nil {
				t.Fatalf("Railpack %s/%s 被拒: %v", targetPlatform, mode, err)
			}
		}
	}
	// Both build shapes must also accept the matched cache pair under
	// per-attempt coordinates.
	p := testPaths(t)
	bp := attemptBuildPaths(p, "attempt-cache")
	for name, args := range map[string][]string{
		"dockerfile": appendCachePairFor(t, append([]string(nil), validDockerfileArgsAt(bp)...), cacheOutputImage, cachePlatformAmd64, CacheModeMin),
		"railpack":   appendCachePairFor(t, append([]string(nil), validRailpackArgsAt(bp)...), cacheOutputImage, cachePlatformAmd64, CacheModeMin),
	} {
		if err := ValidateBuildArgsAt(args, bp); err != nil {
			t.Fatalf("%s attempt坐标被拒: %v", name, err)
		}
	}
}

func TestValidatorsAcceptOmittedCacheArgs(t *testing.T) {
	if err := ValidateBuildArgs(validDockerfileCacheArgs(t, cachePlatformAmd64, "")); err != nil {
		t.Fatalf("无缓存参数被拒: %v", err)
	}
	if err := ValidateBuildArgs(validRailpackCacheArgs(t, cachePlatformAmd64, "")); err != nil {
		t.Fatalf("无缓存参数被拒: %v", err)
	}
}

// cacheForgeryCase describes one negative vector applied to both build shapes;
// mutate receives the fresh valid args for one shape and returns the tampered
// set.
type cacheForgeryCase struct {
	name   string
	mutate func(t *testing.T, args []string) []string
}

func cacheForgeryCases() []cacheForgeryCase {
	wantRef := cacheWantRefAmd64
	pairFor := func(importRef, exportValue string) []string {
		return []string{cacheImportTemplate + importRef, cacheExportTemplate + exportValue}
	}
	return []cacheForgeryCase{
		{"孤立import-cache", func(t *testing.T, args []string) []string {
			return append(args, cacheImportTemplate+wantRef)
		}},
		{"孤立export-cache", func(t *testing.T, args []string) []string {
			return append(args, cacheExportTemplate+wantRef+",mode="+CacheModeMin)
		}},
		{"重复import-cache", func(t *testing.T, args []string) []string {
			withPair := append(args, pairFor(wantRef, wantRef+",mode="+CacheModeMin)...)
			return append(withPair, cacheImportTemplate+wantRef)
		}},
		{"重复export-cache", func(t *testing.T, args []string) []string {
			withPair := append(args, pairFor(wantRef, wantRef+",mode="+CacheModeMin)...)
			return append(withPair, cacheExportTemplate+wantRef+",mode="+CacheModeMin)
		}},
		{"跨仓库ref", func(t *testing.T, args []string) []string {
			return append(args, pairFor("registry.evil/app:buildcache-amd64", wantRef+",mode="+CacheModeMin)...)
		}},
		{"两侧都是跨仓库ref", func(t *testing.T, args []string) []string {
			return append(args, pairFor("registry.evil/app:buildcache-amd64", "registry.evil/app:buildcache-amd64,mode="+CacheModeMin)...)
		}},
		{"错误架构标签", func(t *testing.T, args []string) []string {
			return append(args, pairFor(cacheWantRefArm64, cacheWantRefArm64+",mode="+CacheModeMin)...)
		}},
		{"digest钉住ref", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef+cacheDigestSuffix, wantRef+cacheDigestSuffix+",mode="+CacheModeMin)...)
		}},
		{"mode=off", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef, wantRef+",mode=off")...)
		}},
		{"mode=inline", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef, wantRef+",mode=inline")...)
		}},
		{"export额外参数ignore-error", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef, wantRef+",mode="+CacheModeMin+",ignore-error=true")...)
		}},
		{"import额外参数image-manifest", func(t *testing.T, args []string) []string {
			return append(args, cacheImportTemplate+wantRef+",image-manifest=true", cacheExportTemplate+wantRef+",mode="+CacheModeMin)
		}},
		{"非registry类型", func(t *testing.T, args []string) []string {
			return append(args, "--import-cache=type=local,src=/host", "--export-cache=type=local,dest=/host,mode="+CacheModeMin)
		}},
		{"空ref", func(t *testing.T, args []string) []string {
			return append(args, cacheImportTemplate, cacheExportTemplate+",mode="+CacheModeMin)
		}},
		{"ref前导空格", func(t *testing.T, args []string) []string {
			return append(args, pairFor(" "+wantRef, " "+wantRef+",mode="+CacheModeMin)...)
		}},
		{"ref内嵌空格", func(t *testing.T, args []string) []string {
			return append(args, pairFor("registry .example/app:buildcache-amd64", "registry .example/app:buildcache-amd64,mode="+CacheModeMin)...)
		}},
		{"ref换行注入", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef+"\nextra", wantRef+"\nextra,mode="+CacheModeMin)...)
		}},
		{"ref回车注入", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef+"\rextra", wantRef+"\rextra,mode="+CacheModeMin)...)
		}},
		{"ref空字节注入", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef+"\x00extra", wantRef+"\x00extra,mode="+CacheModeMin)...)
		}},
		{"ref逗号注入", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef+",ref=evil", wantRef+",ref=evil,mode="+CacheModeMin)...)
		}},
		{"ref分号注入", func(t *testing.T, args []string) []string {
			return append(args, pairFor(wantRef+";x", wantRef+";x,mode="+CacheModeMin)...)
		}},
		{"import与export不一致", func(t *testing.T, args []string) []string {
			return append(args, cacheImportTemplate+wantRef, cacheExportTemplate+cacheWantRefArm64+",mode="+CacheModeMin)
		}},
		{"export缺少mode段", func(t *testing.T, args []string) []string {
			return append(args, cacheImportTemplate+wantRef, cacheExportTemplate+wantRef)
		}},
		{"import缺少ref前缀", func(t *testing.T, args []string) []string {
			return append(args, "--import-cache=type=registry,"+wantRef, cacheExportTemplate+wantRef+",mode="+CacheModeMin)
		}},
		{"缓存ref与latest输出不匹配", func(t *testing.T, args []string) []string {
			out := append([]string(nil), args...)
			for i, arg := range out {
				if strings.HasPrefix(arg, "--output=") {
					out[i] = "--output=type=image,name=registry.example/app:latest,push=true"
				}
			}
			return append(out, pairFor(wantRef, wantRef+",mode="+CacheModeMin)...)
		}},
	}
}

func TestValidatorsRejectCacheForgeryVectors(t *testing.T) {
	for _, shape := range []struct {
		name string
		args func(t *testing.T, platform, mode string) []string
	}{
		{"dockerfile", validDockerfileCacheArgs},
		{"railpack", validRailpackCacheArgs},
	} {
		for _, test := range cacheForgeryCases() {
			t.Run(shape.name+"/"+test.name, func(t *testing.T) {
				// Forgery vectors are built on a cache-free valid baseline so
				// "lone flag" vectors are not masked by the pair already
				// present in the baseline.
				if err := ValidateBuildArgs(test.mutate(t, shape.args(t, cachePlatformAmd64, ""))); err == nil {
					t.Fatal("应拒绝伪造缓存参数")
				}
			})
		}
	}
}

func TestValidatorsRejectCachePairWithoutPlatform(t *testing.T) {
	// Without the platform opt the cache derivation has no basis: even a ref
	// that happens to equal the derived value must not pass.
	for _, shape := range []struct {
		name string
		args func(t *testing.T, platform, mode string) []string
	}{
		{"dockerfile", validDockerfileCacheArgs},
		{"railpack", validRailpackCacheArgs},
	} {
		args := shape.args(t, cachePlatformAmd64, CacheModeMin)
		kept := args[:0]
		for _, arg := range args {
			if !strings.HasPrefix(arg, "--opt=platform=") {
				kept = append(kept, arg)
			}
		}
		if err := ValidateBuildArgs(kept); err == nil {
			t.Fatalf("%s 缺少platform应拒绝", shape.name)
		}
	}
}
