package naming

import (
	"strings"
	"testing"
)

func TestArtifactTag(t *testing.T) {
	tests := []struct {
		name      string
		buildID   string
		branch    string
		commitSHA string
		want      string
	}{
		{name: "empty build id", buildID: "", branch: "main", commitSHA: "3e1e042abcdef", want: ""},
		{name: "plain snapshot without git", buildID: "42", branch: "", commitSHA: "", want: "42"},
		{name: "branch and commit", buildID: "42", branch: "main", commitSHA: "3e1e042abcdef", want: "main-3e1e042-b42"},
		{name: "branch with refs prefix slash and upper case", buildID: "42", branch: "refs/heads/Feature/Login_v2", commitSHA: "3E1E042ABCDEF", want: "feature-login_v2-3e1e042-b42"},
		{name: "non-ascii-only branch with commit", buildID: "42", branch: "功能/登录", commitSHA: "3e1e042abcdef", want: "git-3e1e042-b42"},
		{name: "non-ascii-only branch without commit", buildID: "42", branch: "功能/登录", commitSHA: "", want: "42"},
		{name: "detached head commit only", buildID: "42", branch: "", commitSHA: "3e1e042abcdef", want: "git-3e1e042-b42"},
		{name: "branch named latest never yields bare latest", buildID: "5", branch: "latest", commitSHA: "", want: "latest-b5"},
		{name: "invalid commit sha ignored", buildID: "7", branch: "main", commitSHA: "not-a-sha", want: "main-b7"},
		{name: "non-numeric build id", buildID: "build-1", branch: "main", commitSHA: "3e1e042abcdef", want: "main-3e1e042-build-1"},
		{name: "refs tags prefix stripped", buildID: "9", branch: "refs/tags/v1.2.3", commitSHA: "abcdef1234567", want: "v1.2.3-abcdef1-b9"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ArtifactTag(tc.buildID, tc.branch, tc.commitSHA)
			if got != tc.want {
				t.Fatalf("ArtifactTag(%q, %q, %q) = %q, want %q", tc.buildID, tc.branch, tc.commitSHA, got, tc.want)
			}
			if got != "" {
				if len(got) > 128 {
					t.Fatalf("tag exceeds 128 bytes: %d (%q)", len(got), got)
				}
				if got == "latest" || strings.HasPrefix(got, ".") || strings.HasPrefix(got, "-") {
					t.Fatalf("invalid OCI tag format: %q", got)
				}
				if strings.ContainsAny(got, " \t\r\n,@;:") {
					t.Fatalf("tag contains forbidden characters: %q", got)
				}
			}
		})
	}
}

func TestArtifactTagLongBranchTruncation(t *testing.T) {
	longBranch := "feature/" + strings.Repeat("segment-", 20) + "end"
	got := ArtifactTag("123456", longBranch, "abcdef0123456789")
	if len(got) > 128 {
		t.Fatalf("tag exceeds 128 bytes: len=%d tag=%q", len(got), got)
	}
	if !strings.HasSuffix(got, "-abcdef0-b123456") {
		t.Fatalf("tag lost commit/build suffix: %q", got)
	}
	if strings.Contains(got, "--") || strings.HasPrefix(got, "-") || strings.HasPrefix(got, ".") {
		t.Fatalf("tag has invalid dash/dot placement: %q", got)
	}

	// Ensure even a very long non-numeric build ID still keeps total length <= 128.
	longID := strings.Repeat("x", 110)
	gotLongID := ArtifactTag(longID, "feature/very-long-branch-name-that-must-be-trimmed", "abcdef0123456789")
	if len(gotLongID) > 128 {
		t.Fatalf("tag with long build ID exceeds 128 bytes: len=%d tag=%q", len(gotLongID), gotLongID)
	}
	if !strings.HasSuffix(gotLongID, "-abcdef0-"+longID) {
		t.Fatalf("tag with long build ID lost suffix: %q", gotLongID)
	}

	// Ensure oversized IDs on git-only and plain fallback paths also stay <= 128 bytes.
	hugeID := strings.Repeat("z", 160)
	for _, tc := range []struct {
		name   string
		branch string
		sha    string
	}{
		{name: "plain huge id", branch: "", sha: ""},
		{name: "git only huge id", branch: "", sha: "abcdef0123456789"},
		{name: "branch and commit huge id", branch: "main", sha: "abcdef0123456789"},
		{name: "branch only huge id", branch: "main", sha: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ArtifactTag(hugeID, tc.branch, tc.sha)
			if len(got) == 0 || len(got) > 128 {
				t.Fatalf("ArtifactTag length = %d (%q), want 1..128", len(got), got)
			}
			if got == "latest" || strings.HasPrefix(got, ".") || strings.HasPrefix(got, "-") {
				t.Fatalf("invalid OCI tag format: %q", got)
			}
		})
	}
}
