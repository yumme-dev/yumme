// Package buildrunner 是每个构建Job按需运行的固定准备/BuildKit助手，不是常驻服务或通用执行器。
package buildrunner

import (
	"errors"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var ErrInvalid = errors.New("固定构建runner参数无效")
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
var digestHexPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var identifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)

// BuildAuthDir 是构建凭据与构建密钥文件的固定目录，参数校验器只认这一个目录。
// Pod 内是只读 Secret 挂载；宿主构建由 worker 在同名路径创建 0700 私有目录，
// 密钥文件名固定为 secret-<序号>。
const BuildAuthDir = "/run/build-auth"

// 路径只在包内测试替换；生产CLI不能选择宿主路径、执行器或metadata结果位置。
type paths struct{ workspace, sourceToken, sourceAuth, buildAuth, runtime, metadata, result, script, plan string }

// BuildPaths describes the isolated workspace, auth, metadata, and Railpack
// plan paths for a single build attempt. Host builds run several attempts
// concurrently in one worker process, each confined to its own subtrees
// instead of the fixed Pod locations (/workspace, /run/build-auth).
type BuildPaths struct {
	Workspace string // e.g. "/workspace/attempt-123" (contains "source/" subdir)
	BuildAuth string // e.g. "/run/build-auth/attempt-123"
	Metadata  string // e.g. "/workspace/attempt-123/buildkit-metadata.json"
	Plan      string // e.g. "/workspace/attempt-123/railpack"
}

// resolve converts per-attempt paths into the internal path set used by the
// argument validator and planner. An empty Plan defaults to
// "<Workspace>/railpack". Every field must be a cleaned absolute path without
// traversal or control characters; fields the validator does not inspect keep
// their fixed Pod values.
func (bp BuildPaths) resolve() (paths, error) {
	p := fixedPaths()
	if bp.Workspace == "" || bp.BuildAuth == "" || bp.Metadata == "" {
		return paths{}, ErrInvalid
	}
	if bp.Plan == "" {
		bp.Plan = filepath.Join(bp.Workspace, "railpack")
	}
	for _, value := range []string{bp.Workspace, bp.BuildAuth, bp.Metadata, bp.Plan} {
		if !isolatedPathValid(value) {
			return paths{}, ErrInvalid
		}
	}
	p.workspace, p.buildAuth, p.metadata, p.plan = bp.Workspace, bp.BuildAuth, bp.Metadata, bp.Plan
	return p, nil
}

// isolatedPathValid reports whether value is a cleaned absolute path: relative
// paths and trailing separators are rejected, ".." (and ".") segments cannot
// survive Clean on an absolute path, and NUL/CR/LF never belong in a path.
func isolatedPathValid(value string) bool {
	return filepath.IsAbs(value) && filepath.Clean(value) == value && !strings.ContainsAny(value, "\x00\r\n")
}

func fixedPaths() paths {
	return paths{workspace: "/workspace", sourceToken: "/run/source-auth/source-token", sourceAuth: "/run/source-auth", buildAuth: BuildAuthDir, runtime: "/run/yumme-runtime", metadata: "/workspace/buildkit-metadata.json", result: "/dev/termination-log", script: "/usr/local/bin/buildctl-daemonless.sh", plan: RailpackPlanDir}
}
func safeRelative(value string) bool {
	return value != "" && !path.IsAbs(value) && path.Clean(value) == value && value != ".." && !strings.HasPrefix(value, "../") && !strings.ContainsAny(value, "\\\x00\r\n,")
}
