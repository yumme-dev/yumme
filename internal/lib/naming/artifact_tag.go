package naming

import (
	"regexp"
	"strings"
)

const (
	maxOCITagLen      = 128
	maxArtifactBranch = 48
)

var (
	artifactGitCommitRE = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	artifactDigitsRE    = regexp.MustCompile(`^[0-9]+$`)
)

// ArtifactTag formats a deterministic, OCI-compliant image tag carrying optional
// Git branch and short commit provenance alongside the build ID. When neither
// branch nor commit SHA is provided, it returns buildID directly to preserve
// plain snapshot tags.
func ArtifactTag(buildID, gitBranch, gitCommitSHA string) string {
	id := strings.TrimSpace(buildID)
	if id == "" {
		return ""
	}
	branch := sanitizeArtifactBranch(gitBranch)
	shortSHA := sanitizeArtifactCommit(gitCommitSHA)
	if branch == "" && shortSHA == "" {
		return clampPlainID(id)
	}

	suffix := sanitizeArtifactID(id)
	if suffix == "" {
		suffix = "b"
	}

	switch {
	case branch != "" && shortSHA != "":
		reserved := len(shortSHA) + len(suffix) + 2
		branch = truncateArtifactBranch(branch, maxOCITagLen-reserved)
		if branch == "" {
			return gitOnlyTag(shortSHA, suffix)
		}
		return branch + "-" + shortSHA + "-" + suffix
	case branch != "":
		reserved := len(suffix) + 1
		branch = truncateArtifactBranch(branch, maxOCITagLen-reserved)
		if branch == "" {
			return clampPlainID(id)
		}
		return branch + "-" + suffix
	default:
		return gitOnlyTag(shortSHA, suffix)
	}
}

func clampPlainID(id string) string {
	if len(id) <= maxOCITagLen {
		return id
	}
	trimmed := strings.Trim(id[:maxOCITagLen], ".-")
	if trimmed == "" {
		return id[:maxOCITagLen]
	}
	return trimmed
}

func gitOnlyTag(shortSHA, suffix string) string {
	prefix := "git-" + shortSHA + "-"
	if len(prefix)+len(suffix) <= maxOCITagLen {
		return prefix + suffix
	}
	room := maxOCITagLen - len(prefix)
	if room <= 0 {
		return "git-" + shortSHA
	}
	trimmed := strings.Trim(suffix[:room], ".-")
	if trimmed == "" {
		return "git-" + shortSHA
	}
	return prefix + trimmed
}

func sanitizeArtifactBranch(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "refs/heads/")
	s = strings.TrimPrefix(s, "refs/tags/")
	s = strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(s))
	lastDash := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !isValid {
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
			continue
		}
		if c == '-' {
			if lastDash {
				continue
			}
			lastDash = true
		} else {
			lastDash = false
		}
		b.WriteByte(c)
	}
	return strings.Trim(b.String(), ".-")
}

func truncateArtifactBranch(branch string, maxLen int) string {
	limit := maxArtifactBranch
	if maxLen < limit {
		limit = maxLen
	}
	if limit <= 0 {
		return ""
	}
	if len(branch) > limit {
		branch = branch[:limit]
	}
	return strings.Trim(branch, ".-")
}

func sanitizeArtifactCommit(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if !artifactGitCommitRE.MatchString(s) {
		return ""
	}
	return s[:7]
}

func sanitizeArtifactID(id string) string {
	if artifactDigitsRE.MatchString(id) {
		return "b" + id
	}
	var b strings.Builder
	b.Grow(len(id))
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return id
	}
	return out
}
