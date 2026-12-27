// Package authscope defines the unified hierarchical permission scopes shared
// by personal access tokens (PAT), OAuth grants, control-plane services, and
// the CLI. Parent scopes grant every direct child scope beneath them.
package authscope

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	ScopeWorkspace      = "workspace"
	ScopeWorkspaceRead  = "workspace:read"
	ScopeWorkspaceWrite = "workspace:write"

	ScopeApp       = "app"
	ScopeAppRead   = "app:read"
	ScopeAppDeploy = "app:deploy"
	ScopeAppConfig = "app:config"
	ScopeAppSecret = "app:secret"
	ScopeAppManage = "app:manage"

	ScopePlatform      = "platform"
	ScopePlatformRead  = "platform:read"
	ScopePlatformWrite = "platform:write"

	ScopeOfflineAccess = "offline_access"
)

// ErrInvalidScope indicates an empty scope set or an unknown scope token.
var ErrInvalidScope = errors.New("无效的权限范围")

type scopeGroup struct {
	parent   string
	children []string
}

var groups = []scopeGroup{
	{
		parent:   ScopeWorkspace,
		children: []string{ScopeWorkspaceRead, ScopeWorkspaceWrite},
	},
	{
		parent: ScopeApp,
		children: []string{
			ScopeAppRead,
			ScopeAppDeploy,
			ScopeAppConfig,
			ScopeAppSecret,
			ScopeAppManage,
		},
	},
	{
		parent:   ScopePlatform,
		children: []string{ScopePlatformRead, ScopePlatformWrite},
	},
}

var allBusinessScopes = []string{
	ScopeWorkspace,
	ScopeWorkspaceRead,
	ScopeWorkspaceWrite,
	ScopeApp,
	ScopeAppRead,
	ScopeAppDeploy,
	ScopeAppConfig,
	ScopeAppSecret,
	ScopeAppManage,
	ScopePlatform,
	ScopePlatformRead,
	ScopePlatformWrite,
}

var validBusinessSet = func() map[string]bool {
	set := make(map[string]bool, len(allBusinessScopes))
	for _, scope := range allBusinessScopes {
		set[scope] = true
	}
	return set
}()

var scopeLabels = map[string]string{
	ScopeWorkspace:      "工作空间全部权限 · workspace",
	ScopeWorkspaceRead:  "查看工作空间 · workspace:read",
	ScopeWorkspaceWrite: "管理工作空间 · workspace:write",
	ScopeApp:            "应用全部权限 · app",
	ScopeAppRead:        "查看应用与观测 · app:read",
	ScopeAppDeploy:      "构建与部署 · app:deploy",
	ScopeAppConfig:      "运行与构建配置 · app:config",
	ScopeAppSecret:      "密钥与敏感数据 · app:secret",
	ScopeAppManage:      "管理应用与成员 · app:manage",
	ScopePlatform:       "平台全部权限 · platform",
	ScopePlatformRead:   "查看平台信息 · platform:read",
	ScopePlatformWrite:  "管理平台与创建空间 · platform:write",
	ScopeOfflineAccess:  "离线自动续期 · offline_access",
}

// AllBusinessScopes returns all supported business scopes in canonical order.
func AllBusinessScopes() []string {
	return slices.Clone(allBusinessScopes)
}

// OAuthSupportedScopes returns all business scopes plus offline_access.
func OAuthSupportedScopes() []string {
	out := make([]string, 0, len(allBusinessScopes)+1)
	out = append(out, allBusinessScopes...)
	out = append(out, ScopeOfflineAccess)
	return out
}

// DefaultReadOnlyScopes returns the default least-privilege read-only scopes.
func DefaultReadOnlyScopes() []string {
	return []string{ScopeWorkspaceRead, ScopeAppRead}
}

// DefaultCLIScopes returns the default scopes requested by yumme auth login.
func DefaultCLIScopes() []string {
	return []string{ScopeWorkspace, ScopeApp}
}

// IsBusinessScope reports whether s is a known business permission scope.
func IsBusinessScope(s string) bool {
	return validBusinessSet[s]
}

// IsPlatformScope reports whether s grants platform-level privileges.
func IsPlatformScope(s string) bool {
	return s == ScopePlatform || strings.HasPrefix(s, ScopePlatform+":")
}

// HasPlatformScope reports whether any entry in scopes is a platform scope.
func HasPlatformScope(scopes []string) bool {
	for _, s := range scopes {
		if IsPlatformScope(s) {
			return true
		}
	}
	return false
}

// Satisfies reports whether granted permits required via exact match or vertical
// parent-to-child prefix inheritance (for example, "app" satisfies "app:read").
func Satisfies(granted []string, required string) bool {
	if !IsBusinessScope(required) {
		return false
	}
	for _, g := range granted {
		if !IsBusinessScope(g) {
			continue
		}
		if g == required || strings.HasPrefix(required, g+":") {
			return true
		}
	}
	return false
}

// SatisfiesAll reports whether granted satisfies every scope in required.
func SatisfiesAll(granted, required []string) bool {
	if len(required) == 0 {
		return false
	}
	for _, req := range required {
		if !Satisfies(granted, req) {
			return false
		}
	}
	return true
}

// FositeScopeStrategy evaluates OAuth scope containment using vertical
// parent-to-child inheritance for business scopes and exact matching for
// offline_access.
func FositeScopeStrategy(haystack []string, needle string) bool {
	if needle == ScopeOfflineAccess {
		return slices.Contains(haystack, ScopeOfflineAccess)
	}
	return Satisfies(haystack, needle)
}

// Canonicalize validates a non-empty business scope list, removes duplicates,
// folds redundant children into their granted parent, folds complete direct
// child sets into their parent, and returns scopes in deterministic order.
func Canonicalize(scopes []string) ([]string, error) {
	if len(scopes) == 0 {
		return nil, fmt.Errorf("%w: 请至少选择一项权限", ErrInvalidScope)
	}
	present := make(map[string]bool, len(scopes))
	for _, raw := range scopes {
		if !IsBusinessScope(raw) {
			return nil, fmt.Errorf("%w: %q", ErrInvalidScope, raw)
		}
		present[raw] = true
	}
	// Promote parents whose complete direct child set is present.
	for _, g := range groups {
		if present[g.parent] {
			continue
		}
		allChildren := true
		for _, child := range g.children {
			if !present[child] {
				allChildren = false
				break
			}
		}
		if allChildren {
			present[g.parent] = true
		}
	}
	// Drop children already covered by an ancestor in canonical order.
	result := make([]string, 0, len(present))
	for _, candidate := range allBusinessScopes {
		if !present[candidate] {
			continue
		}
		if Satisfies(result, candidate) {
			continue
		}
		result = append(result, candidate)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("%w: 请至少选择一项权限", ErrInvalidScope)
	}
	return result, nil
}

// CanonicalizeOAuth validates and canonicalizes business scopes while keeping
// offline_access as the final protocol scope when present. At least one
// business scope is required.
func CanonicalizeOAuth(scopes []string) ([]string, error) {
	business := make([]string, 0, len(scopes))
	hasOffline := false
	for _, s := range scopes {
		if s == ScopeOfflineAccess {
			hasOffline = true
			continue
		}
		business = append(business, s)
	}
	canonical, err := Canonicalize(business)
	if err != nil {
		return nil, err
	}
	if hasOffline {
		canonical = append(canonical, ScopeOfflineAccess)
	}
	return canonical, nil
}

// BusinessScopes returns scopes with offline_access removed.
func BusinessScopes(scopes []string) []string {
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		if s == ScopeOfflineAccess {
			continue
		}
		out = append(out, s)
	}
	return out
}

// ReadOnlySubset narrows allowed to its read-only subset for safe defaults.
// It prefers workspace:read and app:read, falls back to platform:read when only
// platform access is allowed, and otherwise returns canonical allowed scopes.
func ReadOnlySubset(allowed []string) []string {
	preferred := make([]string, 0, 2)
	for _, candidate := range DefaultReadOnlyScopes() {
		if Satisfies(allowed, candidate) {
			preferred = append(preferred, candidate)
		}
	}
	if len(preferred) > 0 {
		return preferred
	}
	if Satisfies(allowed, ScopePlatformRead) {
		return []string{ScopePlatformRead}
	}
	if canonical, err := Canonicalize(allowed); err == nil {
		return canonical
	}
	return nil
}

// Label returns a human-readable Chinese name paired with the scope code.
func Label(scope string) string {
	if label, ok := scopeLabels[scope]; ok {
		return label
	}
	return scope
}
