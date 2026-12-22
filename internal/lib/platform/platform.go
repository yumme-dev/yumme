// Package platform defines the execution platforms (os/arch pairs) supported
// by Yumme together with the small contract helpers shared by every layer.
// The package is intentionally zero-dependency (standard library only) so
// domains, infra, transport and assembly code can all import it without
// violating the layering rules enforced by scripts/check-binary-deps.sh.
package platform

import "strings"

const (
	// LinuxAMD64 is the x86-64 Linux execution platform.
	LinuxAMD64 = "linux/amd64"
	// LinuxARM64 is the arm64 Linux execution platform.
	LinuxARM64 = "linux/arm64"
	// Default is the platform assumed when none is specified.
	Default = LinuxAMD64
)

// supported is the canonical set of supported platform strings.
var supported = map[string]bool{
	LinuxAMD64: true,
	LinuxARM64: true,
}

// normalize canonicalizes a platform string: surrounding whitespace is
// trimmed and the remainder is lowercased.
func normalize(p string) string {
	return strings.ToLower(strings.TrimSpace(p))
}

// Supported reports whether p is an execution platform supported by Yumme.
// Matching is case-insensitive and tolerates surrounding whitespace.
func Supported(p string) bool {
	return supported[normalize(p)]
}

// Parse splits a supported "os/arch" platform into its OS and architecture.
// The returned values are canonical (lowercase, trimmed); ok is false for
// empty, unsupported or malformed values such as extra path segments
// ("linux/arm64/v8").
func Parse(p string) (osName, arch string, ok bool) {
	canonical := normalize(p)
	osName, arch, found := strings.Cut(canonical, "/")
	if !found || osName == "" || arch == "" || strings.Contains(arch, "/") || !supported[canonical] {
		return "", "", false
	}
	return osName, arch, true
}

// FromOSArch builds a canonical supported platform from OS and architecture
// strings (case-insensitive, trimmed). ok is false when the combination is
// not a supported platform.
func FromOSArch(osName, arch string) (string, bool) {
	candidate := strings.ToLower(strings.TrimSpace(osName)) + "/" + strings.ToLower(strings.TrimSpace(arch))
	if !supported[candidate] {
		return "", false
	}
	return candidate, true
}

// Effective returns the canonical p when it is a supported platform, or
// Default when p is empty (whitespace-only counts as empty). Unsupported
// non-empty values return ("", false).
func Effective(p string) (string, bool) {
	canonical := normalize(p)
	if canonical == "" {
		return Default, true
	}
	if !supported[canonical] {
		return "", false
	}
	return canonical, true
}
