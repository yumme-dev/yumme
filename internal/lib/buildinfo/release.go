// Release validation and version comparison helpers for the platform
// self-upgrade flow. This file is stdlib-only on purpose: package buildinfo
// is linked into the control plane, the worker and the user CLI binaries,
// and scripts/check-binary-deps.sh enforces that it stays dependency-free.
package buildinfo

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// DefaultPlatformImagePrefix is the registry repository prefix used to derive
// the default yumme-server / yumme-worker image references when no explicit
// image prefix is configured for the platform upgrade flow.
const DefaultPlatformImagePrefix = "ghcr.io/yumme-dev"

// DefaultReleasesAPIURL is the GitHub releases API endpoint queried to detect
// whether a newer published yumme release is available.
const DefaultReleasesAPIURL = "https://api.github.com/repos/yumme-dev/yumme/releases/latest"

// releaseTagRE matches a strict release tag: vMAJOR.MINOR.PATCH with an
// optional -rc.N pre-release suffix (e.g. v0.3.0, v0.3.0-rc.1). Everything
// else — "latest", "main", partial versions, non-rc pre-releases, digests —
// must be rejected before it can reach image references or upgrade logic.
var releaseTagRE = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`)

// imagePrefixRE limits a registry repository prefix to lowercase repository
// path characters; the first and last characters must be alphanumeric. The
// remaining structural checks live in ValidImagePrefix.
var imagePrefixRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*[a-z0-9]$`)

// ValidReleaseTag reports whether tag is a strict yumme release tag of the
// form vMAJOR.MINOR.PATCH with an optional -rc.N suffix (e.g. v0.3.0,
// v0.3.0-rc.1, v1.12.3-rc.10). It rejects branch names ("main", "latest"),
// partial versions ("v0.3"), non-rc pre-releases ("v0.3.0-beta.1"), values
// with surrounding whitespace, slashes, or digest references, and the empty
// string.
func ValidReleaseTag(tag string) bool {
	return releaseTagRE.MatchString(tag)
}

// ValidImagePrefix reports whether prefix is a clean registry repository
// prefix such as "ghcr.io/yumme-dev" or "registry.example.com:5000/org/yumme".
// A valid prefix:
//   - has an untrimmed length of 2..128 and contains no padding whitespace;
//   - carries no scheme ("://"), whitespace, "@", or ".." sequence;
//   - has no leading or trailing "/";
//   - consists only of lowercase alphanumeric repository-path characters
//     ([a-z0-9._:/-], bounded by [a-z0-9]);
//   - contains at most one ":", and only as an optional registry host port,
//     i.e. it must appear before the first "/" (a bare host with a port and
//     no repository path, like "localhost:5000", is accepted).
func ValidImagePrefix(prefix string) bool {
	if prefix != strings.TrimSpace(prefix) {
		return false
	}
	if len(prefix) < 2 || len(prefix) > 128 {
		return false
	}
	if strings.Contains(prefix, "://") {
		return false
	}
	if strings.IndexFunc(prefix, unicode.IsSpace) >= 0 {
		return false
	}
	if strings.Contains(prefix, "@") || strings.Contains(prefix, "..") {
		return false
	}
	if strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/") {
		return false
	}
	if !imagePrefixRE.MatchString(prefix) {
		return false
	}
	if strings.Count(prefix, ":") > 1 {
		return false
	}
	if colon := strings.Index(prefix, ":"); colon >= 0 {
		if slash := strings.Index(prefix, "/"); slash >= 0 && colon > slash {
			return false
		}
	}
	return true
}

// PlatformImages builds the yumme-server and yumme-worker image references
// for the given registry repository prefix and target release version, e.g.
// PlatformImages("ghcr.io/yumme-dev", "v0.3.0") returns
// ("ghcr.io/yumme-dev/yumme-server:v0.3.0", "ghcr.io/yumme-dev/yumme-worker:v0.3.0", true).
// It returns empty strings and ok=false when either input fails validation.
func PlatformImages(prefix, targetVersion string) (serverImage, workerImage string, ok bool) {
	if !ValidImagePrefix(prefix) || !ValidReleaseTag(targetVersion) {
		return "", "", false
	}
	return prefix + "/yumme-server:" + targetVersion,
		prefix + "/yumme-worker:" + targetVersion,
		true
}

// releaseVersion is the parsed numeric form of a valid release tag. rc == 0
// with hasRC == false denotes a stable release; hasRC == true denotes an
// -rc.N pre-release candidate.
type releaseVersion struct {
	major, minor, patch uint64
	hasRC               bool
	rc                  uint64
}

// parseReleaseTag converts a valid release tag into its numeric components.
// It returns ok=false for anything ValidReleaseTag rejects.
func parseReleaseTag(tag string) (releaseVersion, bool) {
	if !ValidReleaseTag(tag) {
		return releaseVersion{}, false
	}
	core := tag
	v := releaseVersion{}
	if i := strings.Index(tag, "-rc."); i >= 0 {
		core = tag[:i]
		rc, err := strconv.ParseUint(tag[i+len("-rc."):], 10, 64)
		if err != nil {
			return releaseVersion{}, false
		}
		v.hasRC = true
		v.rc = rc
	}
	parts := strings.Split(strings.TrimPrefix(core, "v"), ".")
	if len(parts) != 3 {
		return releaseVersion{}, false
	}
	nums := make([]uint64, 3)
	for j, p := range parts {
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return releaseVersion{}, false
		}
		nums[j] = n
	}
	v.major, v.minor, v.patch = nums[0], nums[1], nums[2]
	return v, true
}

// compareReleaseVersions returns -1 when a ranks older than b, 0 when they
// denote the same release, and 1 when a ranks newer. Numeric components are
// compared first; on a tie a stable release ranks above its pre-releases,
// and among pre-releases a higher rc number ranks newer.
func compareReleaseVersions(a, b releaseVersion) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	if a.hasRC != b.hasRC {
		if a.hasRC {
			return -1
		}
		return 1
	}
	if a.rc != b.rc {
		if a.rc < b.rc {
			return -1
		}
		return 1
	}
	return 0
}

// IsNewerRelease reports whether latest is a strictly newer release than
// current. Comparison is numeric on (major, minor, patch), then stable
// versus pre-release rank, then the rc number. When current is not a valid
// release tag (e.g. a "dev" build) it returns false so development builds
// never nag, and an invalid latest value is never treated as an upgrade.
func IsNewerRelease(current, latest string) bool {
	if !ValidReleaseTag(latest) {
		return false
	}
	cur, ok := parseReleaseTag(current)
	if !ok {
		return false
	}
	lat, ok := parseReleaseTag(latest)
	if !ok {
		return false
	}
	return compareReleaseVersions(cur, lat) < 0
}
