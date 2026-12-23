package buildinfo

import (
	"strings"
	"testing"
)

func TestReleaseConstants(t *testing.T) {
	if DefaultPlatformImagePrefix != "ghcr.io/yumme-dev" {
		t.Fatalf("DefaultPlatformImagePrefix = %q", DefaultPlatformImagePrefix)
	}
	if DefaultReleasesAPIURL != "https://api.github.com/repos/yumme-dev/yumme/releases/latest" {
		t.Fatalf("DefaultReleasesAPIURL = %q", DefaultReleasesAPIURL)
	}
}

func TestValidReleaseTag(t *testing.T) {
	cases := []struct {
		name string
		tag  string
		want bool
	}{
		{"stable", "v0.3.0", true},
		{"rc one digit", "v0.3.0-rc.1", true},
		{"rc multi digit", "v1.12.3-rc.10", true},
		{"zero patch", "v1.0.0", true},
		{"empty", "", false},
		{"branch latest", "latest", false},
		{"branch main", "main", false},
		{"missing patch", "v0.3", false},
		{"missing minor and patch", "v0", false},
		{"beta prerelease", "v0.3.0-beta.1", false},
		{"rc without number", "v0.3.0-rc", false},
		{"rc non numeric", "v0.3.0-rc.x", false},
		{"double rc suffix", "v0.3.0-rc.1-rc.2", false},
		{"trailing space", "v0.3.0 ", false},
		{"leading space", " v0.3.0", false},
		{"trailing newline", "v0.3.0\n", false},
		{"surrounded", " v0.3.0-rc.1 ", false},
		{"contains slash", "v0.3.0/", false},
		{"digest reference", "sha256:abc123", false},
		{"image reference", "ghcr.io/yumme-dev/yumme-server:v0.3.0", false},
		{"missing v prefix", "0.3.0", false},
		{"uppercase V", "V0.3.0", false},
		{"extra segment", "v0.3.0.1", false},
		{"missing patch dot", "v0.30", false},
		{"empty minor", "v..0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidReleaseTag(tc.tag); got != tc.want {
				t.Fatalf("ValidReleaseTag(%q) = %v, want %v", tc.tag, got, tc.want)
			}
		})
	}
}

func TestValidImagePrefix(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		want   bool
	}{
		{"default prefix", "ghcr.io/yumme-dev", true},
		{"registry with port", "registry.example.com:5000/org/yumme", true},
		{"bare host", "ghcr.io", true},
		{"bare host with port", "localhost:5000", true},
		{"dotted host with port", "registry.example.com:5000", true},
		{"multi segment path", "my-org/sub_dir_1/repo.name", true},
		{"ip host with port", "10.0.0.1:5000/org", true},
		{"shortest repo path", "a/b", true},
		{"empty", "", false},
		{"single char", "a", false},
		{"too long", strings.Repeat("a", 129), false},
		{"exactly 128", strings.Repeat("a/", 63) + "aa", true},
		{"leading space", " a/b", false},
		{"trailing space", "a/b ", false},
		{"interior tab", "a\t/b", false},
		{"scheme", "https://ghcr.io/org", false},
		{"at sign digest", "ghcr.io/org@sha256:abc", false},
		{"double dot", "ghcr.io/a..b", false},
		{"leading slash", "/ghcr.io/org", false},
		{"trailing slash", "ghcr.io/org/", false},
		{"uppercase", "ghcr.io/Org", false},
		{"two colons", "host:5000/org:6000", false},
		{"colon after slash", "ghcr.io/org:5000", false},
		{"leading colon", ":5000/org", false},
		{"trailing colon", "ghcr.io:", false},
		{"leading dot", ".ghcr.io", false},
		{"trailing dash", "ghcr.io/org-", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidImagePrefix(tc.prefix); got != tc.want {
				t.Fatalf("ValidImagePrefix(%q) = %v, want %v", tc.prefix, got, tc.want)
			}
		})
	}
}

func TestPlatformImages(t *testing.T) {
	cases := []struct {
		name          string
		prefix        string
		targetVersion string
		serverImage   string
		workerImage   string
		ok            bool
	}{
		{
			name:          "default prefix stable release",
			prefix:        "ghcr.io/yumme-dev",
			targetVersion: "v0.3.0",
			serverImage:   "ghcr.io/yumme-dev/yumme-server:v0.3.0",
			workerImage:   "ghcr.io/yumme-dev/yumme-worker:v0.3.0",
			ok:            true,
		},
		{
			name:          "registry with port and rc release",
			prefix:        "registry.example.com:5000/org",
			targetVersion: "v1.2.3-rc.4",
			serverImage:   "registry.example.com:5000/org/yumme-server:v1.2.3-rc.4",
			workerImage:   "registry.example.com:5000/org/yumme-worker:v1.2.3-rc.4",
			ok:            true,
		},
		{name: "invalid prefix", prefix: "ghcr.io/org/", targetVersion: "v0.3.0", ok: false},
		{name: "empty prefix", prefix: "", targetVersion: "v0.3.0", ok: false},
		{name: "branch version", prefix: "ghcr.io/yumme-dev", targetVersion: "latest", ok: false},
		{name: "beta version", prefix: "ghcr.io/yumme-dev", targetVersion: "v0.3.0-beta.1", ok: false},
		{name: "empty version", prefix: "ghcr.io/yumme-dev", targetVersion: "", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, worker, ok := PlatformImages(tc.prefix, tc.targetVersion)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if server != tc.serverImage || worker != tc.workerImage {
				t.Fatalf("images = (%q, %q), want (%q, %q)", server, worker, tc.serverImage, tc.workerImage)
			}
		})
	}

	server, worker, ok := PlatformImages(DefaultPlatformImagePrefix, "v0.3.0")
	if !ok || server != "ghcr.io/yumme-dev/yumme-server:v0.3.0" || worker != "ghcr.io/yumme-dev/yumme-worker:v0.3.0" {
		t.Fatalf("default constant derivation failed: %q %q %v", server, worker, ok)
	}
}

func TestIsNewerRelease(t *testing.T) {
	cases := []struct {
		name    string
		current string
		latest  string
		want    bool
	}{
		{"stable to newer rc", "v0.2.0", "v0.3.0-rc.1", true},
		{"rc bump", "v0.3.0-rc.1", "v0.3.0-rc.2", true},
		{"rc to stable", "v0.3.0-rc.2", "v0.3.0", true},
		{"same stable", "v0.3.0", "v0.3.0", false},
		{"same rc", "v0.3.0-rc.2", "v0.3.0-rc.2", false},
		{"dev build never nags", "dev", "v0.3.0", false},
		{"dev vs invalid latest", "dev", "latest", false},
		{"invalid latest", "v0.3.0", "latest", false},
		{"empty latest", "v0.3.0", "", false},
		{"empty current", "", "v0.3.0", false},
		{"downgrade patch", "v0.3.0", "v0.2.9", false},
		{"downgrade minor", "v0.4.0", "v0.3.0", false},
		{"downgrade major", "v2.0.0", "v1.9.9", false},
		{"stable to older rc of same version", "v0.3.0", "v0.3.0-rc.2", false},
		{"rc regression", "v1.12.3-rc.10", "v1.12.3-rc.9", false},
		{"rc advance multi digit", "v1.12.3-rc.9", "v1.12.3-rc.10", true},
		{"numeric not lexicographic minor", "v0.2.9", "v0.10.0", true},
		{"numeric not lexicographic major", "v0.9.0", "v1.0.0", true},
		{"stable to newer rc of newer version", "v1.12.3", "v1.12.4-rc.1", true},
		{"newer rc of older version", "v1.12.4-rc.1", "v1.12.3", false},
		{"patch bump", "v1.2.3", "v1.2.4", true},
		{"minor bump", "v1.2.9", "v1.3.0", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsNewerRelease(tc.current, tc.latest); got != tc.want {
				t.Fatalf("IsNewerRelease(%q, %q) = %v, want %v", tc.current, tc.latest, got, tc.want)
			}
		})
	}
}
