package naming

import (
	"strings"
	"testing"
)

func TestValidName(t *testing.T) {
	for _, slug := range []string{"a", "app", "team-a", "us-east-1"} {
		if !ValidName(slug) {
			t.Errorf("ValidName(%q) = false, want true", slug)
		}
	}
	for _, slug := range []string{"", "-dev", "dev-", "a--b", "Prod", "团队", "a_b", string(make([]byte, NameMaxLen+1))} {
		if ValidName(slug) {
			t.Errorf("ValidName(%q) = true, want false", slug)
		}
	}
}

func TestValidWorkspaceSlug(t *testing.T) {
	if !ValidWorkspaceSlug("default") {
		t.Error(`ValidWorkspaceSlug("default") = false, want true: "default" is deliberately allowed for workspaces`)
	}
	if ValidWorkspaceSlug("kube") {
		t.Error(`ValidWorkspaceSlug("kube") = true, want false`)
	}
}

func TestValidEnvironmentSlug(t *testing.T) {
	tests := []struct {
		slug string
		want bool
	}{
		{"prod", true},
		{"staging", true},
		{"dev", true},
		{"qa", true},
		{"us-east", true},
		{"canary-1", true},
		{"a", true},
		{strings.Repeat("a", EnvironmentSlugMaxLen), true},
		// Reserved environment slugs.
		{"default", false},
		{"build", false},
		{"kube", false},
		{"yumme", false},
		{"system", false},
		// Format violations.
		{"", false},
		{"Prod", false},
		{"a--b", false},
		{"-dev", false},
		{"dev-", false},
		{strings.Repeat("a", EnvironmentSlugMaxLen+1), false},
	}
	for _, tt := range tests {
		if got := ValidEnvironmentSlug(tt.slug); got != tt.want {
			t.Errorf("ValidEnvironmentSlug(%q) = %v, want %v", tt.slug, got, tt.want)
		}
	}
}

func TestRuntimeNamespace(t *testing.T) {
	tests := []struct {
		envSlug   string
		spaceSlug string
		want      string
	}{
		{"", "team-a", "prod-team-a"},
		{"prod", "team-a", "prod-team-a"},
		{"staging", "team-a", "staging-team-a"},
		{"canary-1", "default", "canary-1-default"},
	}
	for _, tt := range tests {
		if got := RuntimeNamespace(tt.envSlug, tt.spaceSlug); got != tt.want {
			t.Errorf("RuntimeNamespace(%q, %q) = %q, want %q", tt.envSlug, tt.spaceSlug, got, tt.want)
		}
	}
}

func TestValidDeploymentSlug(t *testing.T) {
	tests := []struct {
		slug string
		want bool
	}{
		{"default", true},
		{"worker", true},
		{"canary", true},
		{"us-west", true},
		{"a", true},
		{"canary-1", true},
		{strings.Repeat("a", DeploymentSlugMaxLen), true},
		// Format violations.
		{"", false},
		{"Prod", false},
		{"a--b", false},
		{"-dev", false},
		{"dev-", false},
		{"a_b", false},
		{strings.Repeat("a", DeploymentSlugMaxLen+1), false},
	}
	for _, tt := range tests {
		if got := ValidDeploymentSlug(tt.slug); got != tt.want {
			t.Errorf("ValidDeploymentSlug(%q) = %v, want %v", tt.slug, got, tt.want)
		}
	}
}

func TestNormalizeDeploymentSlug(t *testing.T) {
	tests := []struct {
		slug string
		want string
	}{
		{"", "default"},
		{"   ", "default"},
		{"\t\n", "default"},
		{"default", "default"},
		{"canary", "canary"},
		{" us-west ", "us-west"},
	}
	for _, tt := range tests {
		if got := NormalizeDeploymentSlug(tt.slug); got != tt.want {
			t.Errorf("NormalizeDeploymentSlug(%q) = %q, want %q", tt.slug, got, tt.want)
		}
	}
}
