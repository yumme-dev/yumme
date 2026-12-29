package buildrunner

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/yumme-dev/yumme/internal/lib/platform"
)

// ValidateBuildArgs限制buildctl的受支持子集；不允许用户注入addr/entitlement/cache/ssh/executor。
// 参数仍是数组，即使普通build-arg含空格/分号也不会作为Shell执行。
// 两种构建方式各有固定形态：dockerfile.v0 构建 Dockerfile，gateway.v0 只用于固定的 Railpack 前端。

// BuildKit registry cache modes: off/empty disables caching, min caches only
// the final stage, max caches every layer.
const (
	CacheModeOff = "off"
	CacheModeMin = "min"
	CacheModeMax = "max"
)

func ValidateBuildArgs(args []string) error { return validateBuildArgs(args, fixedPaths()) }

// RegistryCacheRef derives the BuildKit registry cache reference for one
// output image tag on one platform: the cache image shares the output
// repository and pins the architecture in the tag, e.g.
// registry.example/team/app:build-1 on linux/arm64 becomes
// registry.example/team/app:buildcache-arm64.
func RegistryCacheRef(imageRef, targetPlatform string) (string, error) {
	_, arch, ok := platform.Parse(targetPlatform)
	if !ok {
		return "", fmt.Errorf("%w: 缓存目标平台不受支持", ErrInvalid)
	}
	lastColon, lastSlash := strings.LastIndex(imageRef, ":"), strings.LastIndex(imageRef, "/")
	repo := ""
	if lastColon > lastSlash {
		repo = imageRef[:lastColon]
	}
	if imageRef == "" || strings.ContainsAny(imageRef, " \t\r\n,@;") || strings.ContainsFunc(imageRef, func(r rune) bool { return r < 0x20 || r == 0x7f }) ||
		lastColon <= lastSlash || strings.HasSuffix(imageRef, ":latest") || repo == "" || strings.HasSuffix(repo, "/") {
		return "", fmt.Errorf("%w: 输出镜像引用不能派生注册表缓存引用", ErrInvalid)
	}
	return repo + ":buildcache-" + arch, nil
}

// BuildCacheArgs returns the buildctl registry cache flags for the requested
// mode: nil for empty/off, otherwise a matched --import-cache/--export-cache
// pair pinned to the derived cache reference. Any other mode is rejected.
func BuildCacheArgs(imageRef, targetPlatform, cacheMode string) ([]string, error) {
	switch cacheMode {
	case "", CacheModeOff:
		return nil, nil
	case CacheModeMin, CacheModeMax:
		ref, err := RegistryCacheRef(imageRef, targetPlatform)
		if err != nil {
			return nil, err
		}
		return []string{
			"--import-cache=type=registry,ref=" + ref,
			"--export-cache=type=registry,ref=" + ref + ",mode=" + cacheMode,
		}, nil
	default:
		return nil, fmt.Errorf("%w: 不支持的缓存模式 %q", ErrInvalid, cacheMode)
	}
}

// parseImportCacheValue strictly parses a --import-cache value: it must be
// exactly the two-part form type=registry,ref=<ref> with no whitespace or @ in
// the ref; any other key (mode, ignore-error, ...) is rejected.
func parseImportCacheValue(value string) (string, bool) {
	parts := strings.Split(value, ",")
	if len(parts) != 2 || parts[0] != "type=registry" || !strings.HasPrefix(parts[1], "ref=") {
		return "", false
	}
	ref := strings.TrimPrefix(parts[1], "ref=")
	if ref == "" || strings.ContainsAny(ref, " \t\r\n\v\f@;") {
		return "", false
	}
	return ref, true
}

// parseExportCacheValue strictly parses a --export-cache value: it must be
// exactly the three-part form type=registry,ref=<ref>,mode=min|max; mode=off,
// mode=inline or any extra key is rejected.
func parseExportCacheValue(value string) (string, bool) {
	parts := strings.Split(value, ",")
	if len(parts) != 3 || parts[0] != "type=registry" || !strings.HasPrefix(parts[1], "ref=") || !strings.HasPrefix(parts[2], "mode=") {
		return "", false
	}
	ref := strings.TrimPrefix(parts[1], "ref=")
	mode := strings.TrimPrefix(parts[2], "mode=")
	if ref == "" || strings.ContainsAny(ref, " \t\r\n\v\f@;") || (mode != CacheModeMin && mode != CacheModeMax) {
		return "", false
	}
	return ref, true
}

// validateCachePair requires --import-cache/--export-cache to appear as a
// matched pair whose refs both equal the cache reference derived from this
// invocation's own --output image and --opt platform: cross-repo caches,
// wrong arch tags, @digest pins or any injected shape fail the equality and
// are rejected.
func validateCachePair(importRef, exportRef, outputImage, platformOpt string) error {
	if importRef == "" && exportRef == "" {
		return nil
	}
	wantRef, err := RegistryCacheRef(outputImage, platformOpt)
	if err != nil || importRef == "" || exportRef == "" || importRef != wantRef || exportRef != wantRef {
		return fmt.Errorf("%w: import/export 缓存必须成对且 ref 与输出镜像和平台派生的缓存引用一致", ErrInvalid)
	}
	return nil
}

// ValidateBuildArgsAt applies the same fixed buildctl subset to one build
// attempt with isolated locations: the build context must stay inside
// <Workspace>/source, secret files inside BuildAuth, the metadata file exactly
// at Metadata, and the Railpack plan directory exactly at Plan (default
// <Workspace>/railpack). Every other security invariant of ValidateBuildArgs
// (no arbitrary addr/entitlement/cache/ssh, digest-pinned frontend, fixed opt
// set) is preserved verbatim, so concurrently running attempts cannot reach
// each other's files.
func ValidateBuildArgsAt(args []string, bp BuildPaths) error {
	p, err := bp.resolve()
	if err != nil {
		return err
	}
	return validateBuildArgs(args, p)
}

func validateBuildArgs(args []string, p paths) error {
	if len(args) < 2 || len(args) > 256 || args[0] != "build" {
		return ErrInvalid
	}
	for _, arg := range args[1:] {
		if value, ok := strings.CutPrefix(arg, "--frontend="); ok {
			switch value {
			case "dockerfile.v0":
				return validateDockerfileBuildArgs(args, p)
			case "gateway.v0":
				return validateRailpackBuildArgs(args, p)
			}
			return ErrInvalid
		}
	}
	return ErrInvalid
}

// validateRailpackBuildArgs 只接受 Railpack 前端的固定形态：计划目录固定为 RailpackPlanDir，
// 前端镜像必须 digest 钉住，只允许 secrets-hash 与 cache-key 两个前端参数，不允许目标阶段或任意 build-arg。
func validateRailpackBuildArgs(args []string, p paths) error {
	unique := map[string]bool{}
	secrets := map[string]bool{}
	secretFiles := map[string]bool{}
	contextPath, planDir := "", ""
	importCacheRef, exportCacheRef, outputImage, platformOpt := "", "", "", ""
	for _, arg := range args[1:] {
		if len(arg) > 16384 || strings.ContainsRune(arg, 0) {
			return ErrInvalid
		}
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			return ErrInvalid
		}
		switch key {
		case "--frontend":
			if value != "gateway.v0" || unique[key] {
				return ErrInvalid
			}
			unique[key] = true
		case "--metadata-file":
			if value != p.metadata || unique[key] {
				return ErrInvalid
			}
			unique[key] = true
		case "--local":
			kind, path, ok := strings.Cut(value, "=")
			if !ok || (kind != "context" && kind != "dockerfile") || unique[key+kind] || strings.ContainsAny(path, "\x00\r\n") {
				return ErrInvalid
			}
			unique[key+kind] = true
			clean := filepath.Clean(path)
			source := filepath.Join(p.workspace, "source")
			if kind == "context" {
				if clean != source && !strings.HasPrefix(clean, source+string(filepath.Separator)) {
					return ErrInvalid
				}
				contextPath = clean
			} else {
				// 计划文件所在目录固定，不能指向源码或其他位置。
				if clean != p.plan {
					return ErrInvalid
				}
				planDir = clean
			}
		case "--opt":
			kind, val, ok := strings.Cut(value, "=")
			if !ok || unique[kind] {
				return ErrInvalid
			}
			switch kind {
			case "source":
				if !railpackImagePattern.MatchString(val) {
					return fmt.Errorf("%w: Railpack 前端镜像必须以 digest 钉住", ErrInvalid)
				}
			case "filename":
				if val != RailpackPlanFile {
					return ErrInvalid
				}
			case "platform":
				if !platform.Supported(val) {
					return ErrInvalid
				}
				platformOpt = val
			case "build-arg:secrets-hash":
				if !digestHexPattern.MatchString(val) {
					return ErrInvalid
				}
			case "build-arg:cache-key":
				if !cacheKeyPattern.MatchString(val) {
					return ErrInvalid
				}
			default:
				return fmt.Errorf("%w: 不允许的BuildKit opt", ErrInvalid)
			}
			unique[kind] = true
		case "--output":
			const prefix = "type=image,name="
			const suffix = ",push=true"
			if unique[key] || !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, suffix) {
				return ErrInvalid
			}
			unique[key] = true
			image := strings.TrimSuffix(strings.TrimPrefix(value, prefix), suffix)
			if strings.ContainsAny(image, " \t\r\n,@;") || strings.LastIndex(image, ":") <= strings.LastIndex(image, "/") || strings.HasSuffix(image, ":latest") {
				return ErrInvalid
			}
			outputImage = image
		case "--import-cache":
			ref, ok := parseImportCacheValue(value)
			if !ok || unique[key] {
				return ErrInvalid
			}
			unique[key] = true
			importCacheRef = ref
		case "--export-cache":
			ref, ok := parseExportCacheValue(value)
			if !ok || unique[key] {
				return ErrInvalid
			}
			unique[key] = true
			exportCacheRef = ref
		case "--secret":
			parts := strings.Split(value, ",")
			if len(parts) != 2 || !strings.HasPrefix(parts[0], "id=") || !strings.HasPrefix(parts[1], "src=") {
				return ErrInvalid
			}
			id := strings.TrimPrefix(parts[0], "id=")
			file := strings.TrimPrefix(parts[1], "src=")
			base := filepath.Base(file)
			if !railpackEnvName.MatchString(id) || secrets[id] || secretFiles[file] || filepath.Dir(file) != p.buildAuth || !validMountFile(base) {
				return ErrInvalid
			}
			secrets[id] = true
			secretFiles[file] = true
		default:
			return fmt.Errorf("%w: 不允许的BuildKit参数", ErrInvalid)
		}
	}
	for _, key := range []string{"--frontend", "--metadata-file", "--localcontext", "--localdockerfile", "source", "filename", "platform", "build-arg:secrets-hash", "build-arg:cache-key", "--output"} {
		if !unique[key] {
			return ErrInvalid
		}
	}
	if contextPath == "" || planDir == "" {
		return ErrInvalid
	}
	return validateCachePair(importCacheRef, exportCacheRef, outputImage, platformOpt)
}

// validMountFile 判断 Railpack 挂载文件名：构建密钥 secret-<序号>，非敏感构建参数 arg-<序号>。
func validMountFile(base string) bool {
	for _, prefix := range []string{"secret-", "arg-"} {
		if digits, ok := strings.CutPrefix(base, prefix); ok {
			index, err := strconv.Atoi(digits)
			return err == nil && index >= 0 && index < 100 && digits == strconv.Itoa(index)
		}
	}
	return false
}

func validateDockerfileBuildArgs(args []string, p paths) error {
	unique := map[string]bool{}
	buildArgs := map[string]bool{}
	secrets := map[string]bool{}
	secretFiles := map[string]bool{}
	contextPath, dockerfileDir, filename := "", "", ""
	importCacheRef, exportCacheRef, outputImage, platformOpt := "", "", "", ""
	for _, arg := range args[1:] {
		if len(arg) > 16384 || strings.ContainsRune(arg, 0) {
			return ErrInvalid
		}
		key, value, ok := strings.Cut(arg, "=")
		if !ok {
			return ErrInvalid
		}
		switch key {
		case "--frontend":
			if value != "dockerfile.v0" || unique[key] {
				return ErrInvalid
			}
			unique[key] = true
		case "--metadata-file":
			if value != p.metadata || unique[key] {
				return ErrInvalid
			}
			unique[key] = true
		case "--local":
			kind, path, ok := strings.Cut(value, "=")
			if !ok || (kind != "context" && kind != "dockerfile") || unique[key+kind] {
				return ErrInvalid
			}
			unique[key+kind] = true
			clean := filepath.Clean(path)
			source := filepath.Join(p.workspace, "source")
			if clean != source && !strings.HasPrefix(clean, source+string(filepath.Separator)) {
				return ErrInvalid
			}
			if strings.ContainsAny(path, "\x00\r\n") {
				return ErrInvalid
			}
			if kind == "context" {
				contextPath = clean
			} else {
				dockerfileDir = clean
			}
		case "--opt":
			kind, val, ok := strings.Cut(value, "=")
			if !ok {
				return ErrInvalid
			}
			switch {
			case kind == "filename":
				if !safeRelative(val) || strings.Contains(val, "/") || unique[kind] {
					return ErrInvalid
				}
				filename = val
				unique[kind] = true
			case kind == "platform":
				if !platform.Supported(val) || unique[kind] {
					return ErrInvalid
				}
				unique[kind] = true
				platformOpt = val
			case kind == "target":
				if !identifierPattern.MatchString(val) || unique[kind] {
					return ErrInvalid
				}
				unique[kind] = true
			case strings.HasPrefix(kind, "build-arg:"):
				name := strings.TrimPrefix(kind, "build-arg:")
				if !identifierPattern.MatchString(name) || buildArgs[name] || len(val) > 8192 {
					return ErrInvalid
				}
				buildArgs[name] = true
			default:
				return fmt.Errorf("%w: 不允许的BuildKit opt", ErrInvalid)
			}
		case "--output":
			const prefix = "type=image,name="
			const suffix = ",push=true"
			if unique[key] || !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, suffix) {
				return ErrInvalid
			}
			unique[key] = true
			image := strings.TrimSuffix(strings.TrimPrefix(value, prefix), suffix)
			if strings.ContainsAny(image, " \t\r\n,@;") || strings.LastIndex(image, ":") <= strings.LastIndex(image, "/") || strings.HasSuffix(image, ":latest") {
				return ErrInvalid
			}
			outputImage = image
		case "--import-cache":
			ref, ok := parseImportCacheValue(value)
			if !ok || unique[key] {
				return ErrInvalid
			}
			unique[key] = true
			importCacheRef = ref
		case "--export-cache":
			ref, ok := parseExportCacheValue(value)
			if !ok || unique[key] {
				return ErrInvalid
			}
			unique[key] = true
			exportCacheRef = ref
		case "--secret":
			parts := strings.Split(value, ",")
			if len(parts) != 2 || !strings.HasPrefix(parts[0], "id=") || !strings.HasPrefix(parts[1], "src=") {
				return ErrInvalid
			}
			id := strings.TrimPrefix(parts[0], "id=")
			file := strings.TrimPrefix(parts[1], "src=")
			base := filepath.Base(file)
			index, err := strconv.Atoi(strings.TrimPrefix(base, "secret-"))
			if !identifierPattern.MatchString(id) || secrets[id] || secretFiles[file] || filepath.Dir(file) != p.buildAuth || err != nil || index < 0 || index >= 50 || base != "secret-"+strconv.Itoa(index) {
				return ErrInvalid
			}
			secrets[id] = true
			secretFiles[file] = true
		default:
			return fmt.Errorf("%w: 不允许的BuildKit参数", ErrInvalid)
		}
	}
	for _, key := range []string{"--frontend", "--metadata-file", "--localcontext", "--localdockerfile", "filename", "platform", "--output"} {
		if !unique[key] {
			return ErrInvalid
		}
	}
	if contextPath == "" || dockerfileDir == "" || filename == "" || dockerfileDir != contextPath && !strings.HasPrefix(dockerfileDir, contextPath+string(filepath.Separator)) {
		return ErrInvalid
	}
	return validateCachePair(importCacheRef, exportCacheRef, outputImage, platformOpt)
}
